package main

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestWindowSlidingLimit(t *testing.T) {
	var w window
	start := time.Unix(1000, 0)
	now := start
	clock := func() time.Time { return now }
	for _, tc := range []struct {
		elapsed time.Duration
		rpm     int
		wait    time.Duration
	}{
		{0, 3, 0},
		{time.Second, 3, 0},
		{2 * time.Second, 3, 0},
		{3 * time.Second, 1, 59 * time.Second}, // lowering the limit needs all three hits to expire
		{time.Minute - time.Millisecond, 3, time.Millisecond},
		{time.Minute, 3, 0},
		{time.Minute, 3, time.Second},
		{time.Minute + time.Second, 3, 0},
		{time.Minute + time.Second, 4, 0},
		{3 * time.Minute, 1, 0},
	} {
		now = start.Add(tc.elapsed)
		if got := w.admit(tc.rpm, clock); got != tc.wait {
			t.Fatalf("t=%v rpm=%d: wait=%v, want %v", tc.elapsed, tc.rpm, got, tc.wait)
		}
	}
}

func TestLimitPrecedence(t *testing.T) {
	cfg := pluginConfig{DefaultRPM: 10, Providers: map[string]int{"codex": 20, "free": 0}, Auths: map[string]int{"A": 30, "other": 0}}
	for _, tc := range []struct {
		id       string
		provider string
		want     int
	}{
		{"A", "codex", 30}, {"a", " Codex ", 20}, {"b", "openai", 10}, {"other", "codex", 0}, {"c", "free", 0},
	} {
		got, ok := cfg.limitFor(tc.id, "i", func(index string) (pluginapi.HostAuthFileEntry, error) {
			if _, override := cfg.Auths[tc.id]; override {
				t.Fatal("unexpected lookup for account override")
			}
			return pluginapi.HostAuthFileEntry{ID: tc.id, AuthIndex: index, Provider: tc.provider}, nil
		})
		if !ok || got != tc.want {
			t.Fatalf("account %q: got %d %v, want %d", tc.id, got, ok, tc.want)
		}
	}
}

func TestConfigureRejectsNegativeLimits(t *testing.T) {
	raw, err := json.Marshal(lifecycleRequest{ConfigYAML: []byte("default_rpm: -1\n")})
	if err != nil {
		t.Fatal(err)
	}
	if err := configure(raw); err == nil {
		t.Fatal("negative default_rpm was accepted")
	}
}

func TestConfigureNormalizesProviderKeysWithoutMutatingWhileRanging(t *testing.T) {
	raw, err := json.Marshal(lifecycleRequest{ConfigYAML: []byte("providers:\n  Codex: 10\nauths:\n  account-1: 20\n")})
	if err != nil {
		t.Fatal(err)
	}
	if err := configure(raw); err != nil {
		t.Fatal(err)
	}
	cfg := loaded()
	if cfg.Providers["codex"] != 10 || len(cfg.Providers) != 1 {
		t.Fatalf("providers = %#v", cfg.Providers)
	}
}

func callRPC(t *testing.T, method string, payload, result any) {
	t.Helper()
	b, err := handleMethod(method, testJSON(payload))
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	if err := json.Unmarshal(b, &env); err != nil || !env.OK || env.Error != nil {
		t.Fatalf("RPC %s failed: %s, %v", method, b, err)
	}
	if err := json.Unmarshal(env.Result, result); err != nil {
		t.Fatalf("%s: %v", method, err)
	}
}

func TestRegistrationAndAdmissionRPC(t *testing.T) {
	windows.Clear()
	var reg registration
	callRPC(t, pluginabi.MethodPluginRegister, lifecycleRequest{ConfigYAML: []byte("default_rpm: 1\n")}, &reg)
	if reg.SchemaVersion != pluginabi.SchemaVersion || !reg.Capabilities.RequestInterceptor ||
		!reg.Capabilities.OmitBodyBefore || !reg.Capabilities.OmitBodyAfter || !reg.Capabilities.ManagementAPI ||
		strings.Contains(string(testJSON(reg)), `"scheduler":true`) {
		t.Fatalf("unexpected registration: %s", testJSON(reg))
	}
	req := pluginapi.RequestInterceptRequest{RequestID: "turn", Model: "model-one", Body: []byte("original"),
		Metadata: map[string]any{"selected_auth_id": "A", "caller_scope": "first", "_count_tokens_operation": true}}
	check := func(method string, want429 bool) {
		t.Helper()
		var r pluginapi.RequestInterceptResponse
		callRPC(t, method, req, &r)
		if !want429 {
			if !reflect.DeepEqual(r, pluginapi.RequestInterceptResponse{}) {
				t.Fatalf("unexpected rewrite or rejection: %+v", r)
			}
			return
		}
		retry, _ := strconv.Atoi(r.ResponseHeaders.Get("Retry-After"))
		if !r.Terminate || r.TerminateScope != "credential" || r.StatusCode != 429 || retry < 1 || retry > 60 ||
			!json.Valid(r.ResponseBody) || !strings.Contains(string(r.ResponseBody), "provider_rate_limit_exceeded") {
			t.Fatalf("unexpected rejection: %+v", r)
		}
	}
	check(pluginabi.MethodRequestInterceptBefore, false)
	check(pluginabi.MethodRequestInterceptAfter, false)
	req.Metadata["caller_scope"] = "second"
	delete(req.Metadata, "_count_tokens_operation")
	req.Model = "model-two"
	check(pluginabi.MethodRequestInterceptAfter, true)
	req.Metadata["selected_auth_id"] = "B"
	check(pluginabi.MethodRequestInterceptAfter, false)
	req.Metadata["_count_tokens_operation"] = true
	check(pluginabi.MethodRequestInterceptAfter, true)
}

func TestProviderLookupAndMissingMetadata(t *testing.T) {
	windows.Clear()
	if err := setConfig(pluginConfig{Providers: map[string]int{"mock": 1}}); err != nil {
		t.Fatal(err)
	}
	const current = `{"SourceFormat":"other","Metadata":{"selected_auth_id":"x","selected_auth_index":"i"}}`
	entry := pluginapi.HostAuthFileEntry{ID: "x", AuthIndex: "i", Provider: "Mock"}
	lookup := func(index string) (pluginapi.HostAuthFileEntry, error) {
		if index != "i" {
			t.Fatalf("index %q", index)
		}
		return entry, nil
	}
	for _, raw := range []string{`not-json`, `{"Metadata":{"selected_auth_id":"x"}}`, `{"Metadata":{"selected_auth_index":"i"}}`, `{"Metadata":{"selected_auth_id":" "}}`, current} {
		if r := interceptAfter([]byte(raw), runtimeAuth); !r.Terminate || r.StatusCode != 503 {
			t.Fatalf("should reject unresolved provider: %+v", r)
		}
	}
	if r := interceptAfter([]byte(`{"Metadata":{"request_path":"/direct"}}`), nil); r.Terminate {
		t.Fatal("blocked an unselected route")
	}
	for _, bad := range []pluginapi.HostAuthFileEntry{{ID: "y", AuthIndex: "i", Provider: "Mock"}, {ID: "x", AuthIndex: "j", Provider: "Mock"}, {ID: "x", AuthIndex: "i"}} {
		if r := interceptAfter([]byte(current), func(string) (pluginapi.HostAuthFileEntry, error) { return bad, nil }); r.StatusCode != 503 {
			t.Fatal("inconsistent runtime metadata admitted")
		}
	}
	if r := interceptAfter([]byte(current), lookup); r.Terminate {
		t.Fatal("first admission rejected")
	}
	if r := interceptAfter([]byte(current), lookup); r.StatusCode != 429 {
		t.Fatal("provider override missed")
	}
	entry.Provider = "other"
	if r := interceptAfter([]byte(current), lookup); r.Terminate {
		t.Fatal("cached stale provider")
	}
}

func TestConcurrentAdmission(t *testing.T) {
	windows.Clear()
	if err := setConfig(pluginConfig{DefaultRPM: 10}); err != nil {
		t.Fatal(err)
	}
	const raw = `{"Metadata":{"selected_auth_id":"shared"}}`
	start := make(chan struct{})
	results := make(chan int, 12)
	for range 12 {
		go func() { <-start; results <- interceptAfter([]byte(raw), nil).StatusCode }()
	}
	// Atomically replace the policy as the requests arrive. Both snapshots
	// allow 10 hits, but mixing their fields would change the quota.
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-start
		for range 12 {
			if err := setConfig(pluginConfig{DefaultRPM: 1, Auths: map[string]int{"shared": 10}}); err != nil {
				t.Error(err)
			}
			if err := setConfig(pluginConfig{DefaultRPM: 10}); err != nil {
				t.Error(err)
			}
		}
	}()
	close(start)
	counts := map[int]int{}
	for range 12 {
		counts[<-results]++
	}
	<-done
	if counts[0] != 10 || counts[429] != 2 {
		t.Fatalf("admissions: %v", counts)
	}
}

func TestReconfigureKeepsWindow(t *testing.T) {
	windows.Clear()
	const raw = `{"Metadata":{"selected_auth_id":"shared"}}`
	for _, tc := range []struct {
		yaml   string
		status int
	}{
		{"default_rpm: 1", 0},
		{"default_rpm: 1", 429},
		{"default_rpm: 1\nauths: {shared: 0}", 0},
		{"default_rpm: 2", 0},
		{"default_rpm: 2", 429},
	} {
		var reg registration
		callRPC(t, pluginabi.MethodPluginReconfigure, lifecycleRequest{ConfigYAML: []byte(tc.yaml)}, &reg)
		if got := interceptAfter([]byte(raw), nil).StatusCode; got != tc.status {
			t.Fatalf("%q status %d, want %d", tc.yaml, got, tc.status)
		}
	}
	for _, raw := range []string{"default_rpm: -1", "auths: {x: -1}", "providers: {codex: -2}", "providers: {codex: 1, Codex: 2}"} {
		if err := configure(testJSON(lifecycleRequest{ConfigYAML: []byte(raw)})); err == nil || loaded().DefaultRPM != 2 {
			t.Fatalf("invalid config replaced active settings: %s", raw)
		}
	}
}

func TestManagementRegistrationExposesMenuAndProtectedSettingsRoutes(t *testing.T) {
	raw, err := handleMethod(pluginabi.MethodManagementRegister, nil)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{"/menu", "Provider Rate Limiter", "GET", "PUT", "/plugins/provider-rate-limiter/settings"} {
		if !strings.Contains(text, want) {
			t.Fatalf("management registration missing %q: %s", want, text)
		}
	}
}

func TestManagementMenuProvidesAccountSelectorUI(t *testing.T) {
	html := menuHTML()
	for _, want := range []string{"/v0/management/auth-files", "/v0/management/plugins/provider-rate-limiter/config", "accountRows", "auth-limit", "providerFilter", "Save runtime settings"} {
		if !strings.Contains(html, want) {
			t.Fatalf("management menu missing %q", want)
		}
	}
}

func TestManagementSettingsCanUpdateRuntimeConfig(t *testing.T) {
	body := testJSON(pluginConfig{DefaultRPM: 77, Providers: map[string]int{"Codex": 88}, Auths: map[string]int{"account-a": 99}})
	raw, err := testJSONBytes(managementRequest{Method: "PUT", Path: "/v0/management/plugins/provider-rate-limiter/settings", Body: body})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handleManagement(raw); err != nil {
		t.Fatal(err)
	}
	got := loaded()
	if got.DefaultRPM != 77 || got.Providers["codex"] != 88 || got.Auths["account-a"] != 99 {
		t.Fatalf("runtime config = %#v", got)
	}
	for _, invalid := range []string{`null`, `{"default_rpm":-1}`, `{"providers":{"x":-1}}`, `{"auths":{"A":-1}}`} {
		var response pluginapi.ManagementResponse
		callRPC(t, pluginabi.MethodManagementHandle, managementRequest{Method: "PUT", Path: "/settings", Body: []byte(invalid)}, &response)
		if response.StatusCode != 400 || !reflect.DeepEqual(got, loaded()) {
			t.Fatalf("invalid settings %s: status=%d, config=%+v", invalid, response.StatusCode, loaded())
		}
	}
}

func testJSON(v any) []byte {
	raw, err := testJSONBytes(v)
	if err != nil {
		panic(err)
	}
	return raw
}

func testJSONBytes(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return raw, nil
}
