//go:build keyscope

package host_test

import (
	"fmt"
	"maps"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/keyscope"
)

// The fork attaches these rules at ingress. Exercise its real selection checks
// without storing a secret or starting the server.
func TestKeyScope(t *testing.T) {
	host := loadHost(t)
	u, h := pool(t, host, "single", account{"a", 3, 1}, account{"b", 2, 1}, account{"c", 1, 1}, account{"reserve", 0, 1})
	check := func(key, model, want string, allowed ...string) {
		t.Helper()
		rule := &keyscope.Rule{ID: key, Enabled: true}
		for _, id := range allowed {
			rule.Accounts = append(rule.Accounts, keyscope.AccountID("single", id))
		}
		ctx := keyscope.With(t.Context(), rule)
		data, _, failure := h.ExecuteWithAuthManager(ctx, "openai", model, []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}]}`, model, key)), "")
		if want == "429" {
			if failure == nil || failure.StatusCode != 429 {
				t.Fatalf("%s: got %q, %+v, want 429", key, data, failure)
			}
		} else if failure != nil || string(data) != want {
			t.Fatalf("%s: got %q, %+v, want %s", key, data, failure, want)
		}
	}
	check("k1", "probe", "a", "a", "b")
	check("k2", "second", "429", "a")
	check("k1", "probe", "b", "a", "b")
	check("k3", "second", "c", "b", "c")
	check("k3", "probe", "429", "b", "c")
	if !maps.Equal(u.hits, map[string]int{"a": 1, "b": 1, "c": 1}) {
		t.Fatalf("unexpected scoped hits: %v", u.hits)
	}
	check("k4", "probe", "reserve", "reserve")
}

func TestRestrictedPool(t *testing.T) {
	host := loadHost(t)
	u, h := pool(t, host, "scoped", account{"a1", 1, 150}, account{"b1", 1, 60}, account{"c1", 1, 20}, account{"d1", 1, 50}, account{"e1", 0, 10})
	rule := &keyscope.Rule{ID: "primary-only", Enabled: true}
	for _, id := range []string{"a1", "b1", "c1", "d1"} {
		rule.Accounts = append(rule.Accounts, keyscope.AccountID("scoped", id))
	}
	ctx := keyscope.With(t.Context(), rule)
	for i := 1; i <= 41; i++ {
		body := []byte(fmt.Sprintf(`{"model":"probe","messages":[{"role":"user","content":"scope-%d"}]}`, i))
		_, _, failure := h.ExecuteWithAuthManager(ctx, "openai", "probe", body, "")
		if i <= 40 && failure != nil || i == 41 && (failure == nil || failure.StatusCode != 429) {
			t.Fatalf("request %d: unexpected response %+v", i, failure)
		}
	}
	if !maps.Equal(u.hits, map[string]int{"a1": 10, "b1": 10, "c1": 10, "d1": 10}) {
		t.Fatalf("restricted hits: %v", u.hits)
	}
}
