// Integration tests load the actual plugin through CPA. Only the upstream
// executor is fake, so no API keys, network listeners or remote calls are needed.
package host_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"gopkg.in/yaml.v3"
)

const pluginID = "provider-rate-limiter"

func loadHost(t *testing.T) *pluginhost.Host {
	t.Helper()
	name := pluginID + pluginhost.PluginExtension(runtime.GOOS)
	path := os.Getenv("CPA_PLUGIN")
	if path == "" {
		path = filepath.Join("..", "..", "build", name)
	}
	binary, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg config.Config
	if err := yaml.Unmarshal([]byte(`
enabled: true
configs:
  provider-rate-limiter:
    enabled: true
    default_rpm: 10
    providers: {single: 1}
    auths: {unlimited: 0}
`), &cfg.Plugins); err != nil {
		t.Fatal(err)
	}
	cfg.Plugins.Dir = t.TempDir()
	// Windows keeps a loaded Go DLL mapped until exit. Force CPA to use its
	// fallback shadow cache so the temporary plugin directory can be removed.
	if runtime.GOOS == "windows" {
		if err := os.WriteFile(filepath.Join(cfg.Plugins.Dir, ".shadow"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(cfg.Plugins.Dir, name), binary, 0600); err != nil {
		t.Fatal(err)
	}
	host := pluginhost.New()
	t.Cleanup(host.ShutdownAll)
	host.ApplyConfig(t.Context(), &cfg)
	plugins := host.RegisteredPlugins()
	if len(plugins) != 1 || plugins[0].ID != pluginID || plugins[0].Fused ||
		plugins[0].ArtifactSHA256 != fmt.Sprintf("%x", sha256.Sum256(binary)) || !host.HasRequestInterceptors() {
		t.Fatalf("plugin not active or loaded wrong artifact: %+v", plugins)
	}
	t.Logf("loaded %s v%s SHA256 %s", pluginID, plugins[0].Metadata.Version, plugins[0].ArtifactSHA256)
	return host
}

type upstream struct {
	provider string
	mu       sync.Mutex
	hits     map[string]int
}

func (u *upstream) Identifier() string { return u.provider }

func (u *upstream) Execute(_ context.Context, a *auth.Auth, _ executor.Request, _ executor.Options) (executor.Response, error) {
	u.mu.Lock()
	u.hits[a.ID]++
	u.mu.Unlock()
	return executor.Response{Payload: []byte(a.ID)}, nil
}

func (u *upstream) CountTokens(ctx context.Context, a *auth.Auth, req executor.Request, opts executor.Options) (executor.Response, error) {
	return u.Execute(ctx, a, req, opts)
}

func (u *upstream) ExecuteStream(ctx context.Context, a *auth.Auth, req executor.Request, opts executor.Options) (*executor.StreamResult, error) {
	resp, _ := u.Execute(ctx, a, req, opts)
	chunks := make(chan executor.StreamChunk, 1)
	chunks <- executor.StreamChunk{Payload: resp.Payload}
	close(chunks)
	return &executor.StreamResult{Chunks: chunks}, nil
}

func (*upstream) Refresh(context.Context, *auth.Auth) (*auth.Auth, error) {
	panic("unexpected auth refresh")
}

func (*upstream) HttpRequest(context.Context, *auth.Auth, *http.Request) (*http.Response, error) {
	panic("unexpected HTTP request")
}

type account struct {
	id               string
	priority, weight int
}

func pool(t *testing.T, host *pluginhost.Host, provider string, accounts ...account) (*upstream, *handlers.BaseAPIHandler) {
	t.Helper()
	sel := auth.NewSessionAffinitySelector(&auth.WeightedRoundRobinSelector{})
	t.Cleanup(sel.Stop)
	manager := auth.NewManager(nil, sel, nil)
	manager.SetRetryConfig(0, 0, 0)
	u := &upstream{provider: provider, hits: make(map[string]int)}
	manager.RegisterExecutor(u)
	for _, a := range accounts {
		registry.GetGlobalRegistry().RegisterClient(a.id, provider, []*registry.ModelInfo{{ID: "probe"}, {ID: "second"}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.id) })
		_, err := manager.Register(t.Context(), &auth.Auth{
			ID: a.id, Provider: provider, Status: auth.StatusActive,
			Attributes: map[string]string{"priority": strconv.Itoa(a.priority), auth.AttributeWeight: strconv.Itoa(a.weight), "runtime_only": "true"},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	h := handlers.NewBaseAPIHandlers(&config.SDKConfig{}, manager)
	if host != nil {
		host.SetAuthManager(manager)
		manager.SetPluginScheduler(host)
		h.SetPluginHost(host)
	}
	return u, h
}

func request(t *testing.T, h *handlers.BaseAPIHandler, mode string, session int) string {
	t.Helper()
	payload := []byte(fmt.Sprintf(`{"model":"probe","messages":[{"role":"user","content":"prompt-%d"}]}`, session))
	ctx := handlers.EnrichContextWithSessionHierarchy(t.Context(), http.Header{"X-Session-Id": {strconv.Itoa(session)}}, payload, nil)
	var result []byte
	var failure *interfaces.ErrorMessage
	switch mode {
	case "execute":
		result, _, failure = h.ExecuteWithAuthManager(ctx, "openai", "probe", payload, "")
	case "count":
		result, _, failure = h.ExecuteCountWithAuthManager(ctx, "openai", "probe", payload, "")
	case "stream":
		chunks, _, failures := h.ExecuteStreamWithAuthManager(ctx, "openai", "probe", payload, "")
		if chunks != nil {
			for chunk := range chunks {
				result = append(result, chunk...)
			}
		}
		failure = <-failures
	}
	if failure == nil {
		return string(result)
	}
	retry, _ := strconv.Atoi(failure.Headers.Get("Retry-After"))
	if failure.StatusCode != 429 || retry < 1 || retry > 60 || !strings.Contains(string(failure.Body), "provider_rate_limit_exceeded") {
		t.Errorf("unexpected failure: %+v (%s)", failure, failure.Body)
	}
	return "429"
}

func TestNativeRouting(t *testing.T) {
	host := loadHost(t)
	for _, mode := range []string{"execute", "stream", "count"} {
		t.Run(mode, func(t *testing.T) {
			a, b := mode+"-A", mode+"-B"
			u, h := pool(t, host, "single", account{a, 1, 1}, account{b, 0, 1})
			for i, want := range []string{a, b, "429"} {
				if got := request(t, h, mode, 1); got != want {
					t.Fatalf("turn %d: got %q, want %q", i+1, got, want)
				}
			}
			if !maps.Equal(u.hits, map[string]int{a: 1, b: 1}) {
				t.Fatalf("unexpected executor calls: %v", u.hits)
			}
			for _, id := range []string{a, b} {
				cred, ok := h.AuthManager.GetByID(id)
				if !ok || cred.Failed != 0 || cred.Unavailable || !cred.NextRetryAfter.IsZero() {
					t.Fatalf("plugin refusal marked %q as failed or unavailable", id)
				}
			}
		})
	}
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("weighted/plugin=%t", enabled), func(t *testing.T) {
			var active *pluginhost.Host
			if enabled {
				active = host
			}
			u, h := pool(t, active, "weighted", account{"heavy", 0, 3}, account{"light", 0, 1})
			for i := range 8 {
				request(t, h, "execute", i)
			}
			if !maps.Equal(u.hits, map[string]int{"heavy": 6, "light": 2}) {
				t.Fatalf("unexpected weighted hits: %v", u.hits)
			}
		})
	}
	t.Run("priority", func(t *testing.T) {
		u, h := pool(t, host, "tiered", account{"A", 1, 150}, account{"B", 1, 60},
			account{"C", 1, 20}, account{"D", 1, 50}, account{"E", 0, 10}, account{"zero", 2, 0})
		for i := range 40 {
			request(t, h, "execute", i)
		}
		if !maps.Equal(u.hits, map[string]int{"A": 10, "B": 10, "C": 10, "D": 10}) {
			t.Fatalf("hits after 40 requests: %v", u.hits)
		}
		for i := 41; i <= 50; i++ {
			if got := request(t, h, "execute", i); got != "E" {
				t.Fatalf("request %d: got %q, want E", i, got)
			}
		}
		if got := request(t, h, "execute", 51); got != "429" || u.hits["E"] != 10 {
			t.Fatalf("request 51: got %q, hits %v", got, u.hits)
		}
	})
	t.Run("mixedCalls", func(t *testing.T) {
		u, h := pool(t, host, "single", account{"mixed-mode", 0, 1})
		if got := request(t, h, "count", 1); got != "mixed-mode" {
			t.Fatalf("count: got %q", got)
		}
		if got := request(t, h, "execute", 2); got != "429" || u.hits["mixed-mode"] != 1 {
			t.Fatalf("execute after count: got %q, hits %v", got, u.hits)
		}
	})
	t.Run("affinity", func(t *testing.T) {
		_, h := pool(t, host, "sticky", account{"sticky-A", 0, 1}, account{"sticky-B", 0, 1})
		bound := request(t, h, "execute", 1)
		for i := range 9 {
			if got := request(t, h, "execute", 1); got != bound {
				t.Fatalf("turn %d: got %q, expected bound auth %q", i+2, got, bound)
			}
		}
		if got := request(t, h, "execute", 1); got == bound || got == "429" {
			t.Fatalf("after limit got %q, expected failover from %q", got, bound)
		}
	})
	t.Run("override", func(t *testing.T) {
		u, h := pool(t, host, "single", account{"unlimited", 0, 1})
		for i := range 12 {
			request(t, h, "execute", i)
		}
		if u.hits["unlimited"] != 12 {
			t.Fatalf("unexpected hits: %v", u.hits)
		}
	})
	t.Run("concurrency", func(t *testing.T) {
		u, h := pool(t, host, "parallel", account{"parallel-A", 0, 1})
		var wg sync.WaitGroup
		for i := range 12 {
			wg.Go(func() { request(t, h, "execute", i) })
		}
		wg.Wait()
		if u.hits["parallel-A"] != 10 {
			t.Fatalf("unexpected hits: %v", u.hits)
		}
	})
	t.Run("management", func(t *testing.T) {
		host.RegisterManagementRoutes(t.Context(), nil)
		rec := httptest.NewRecorder()
		menu := httptest.NewRequest("GET", "/v0/resource/plugins/"+pluginID+"/menu", nil)
		if !host.ServeResourceHTTP(rec, menu) || rec.Code != 200 || !strings.Contains(rec.Body.String(), "<title>Provider Rate Limiter</title>") {
			t.Fatalf("plugin menu unavailable: status %d", rec.Code)
		}
		settings := func(method, data string, status int) string {
			t.Helper()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(method, "/v0/management/plugins/"+pluginID+"/settings", strings.NewReader(data))
			if !host.ServeManagementHTTP(rec, req) || rec.Code != status {
				t.Fatalf("%s settings: status %d, body %s", method, rec.Code, rec.Body)
			}
			return rec.Body.String()
		}
		initial := settings("GET", "", 200)
		if !strings.Contains(initial, `"default_rpm":10`) {
			t.Fatalf("initial config: %s", initial)
		}
		u, h := pool(t, host, "hot", account{"reload", 0, 1})
		if got := request(t, h, "execute", 1); got != "reload" {
			t.Fatalf("initial request: %s", got)
		}
		settings("PUT", `{"default_rpm":1}`, 200)
		settings("PUT", `{"default_rpm":-1}`, 400)
		if got := request(t, h, "execute", 2); got != "429" {
			t.Fatalf("after lowering limit: %s", got)
		}
		settings("PUT", initial, 200)
		if got := request(t, h, "execute", 3); got != "reload" || u.hits["reload"] != 2 {
			t.Fatalf("after restoring limit: %s, hits %v", got, u.hits)
		}
	})
}
