package main

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

var windows sync.Map // AuthID -> *window, shared across callers and models

type window struct {
	mu   sync.Mutex
	hits []time.Time
}

// admit returns zero on success, or the time until another admission is possible.
func (w *window) admit(rpm int, clock func() time.Time) time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	// Sample under the lock so concurrent admissions stay ordered.
	now := clock()
	cutoff := now.Add(-time.Minute)
	for len(w.hits) > 0 && !w.hits[0].After(cutoff) {
		w.hits = w.hits[1:]
	}
	if n := len(w.hits); n >= rpm {
		// A hot reload may have lowered the limit below the current count.
		return w.hits[n-rpm].Add(time.Minute).Sub(now)
	}
	w.hits = append(w.hits, now)
	return 0
}

type authLookup func(string) (pluginapi.HostAuthFileEntry, error)

func (cfg pluginConfig) limitFor(id, index string, lookup authLookup) (int, bool) {
	if rpm, ok := cfg.Auths[id]; ok {
		return rpm, true
	}
	if len(cfg.Providers) != 0 {
		if index == "" {
			return 0, false
		}
		auth, err := lookup(index)
		provider := strings.ToLower(strings.TrimSpace(auth.Provider))
		if err != nil || auth.ID != id || auth.AuthIndex != index || provider == "" {
			return 0, false
		}
		if rpm, ok := cfg.Providers[provider]; ok {
			return rpm, true
		}
	}
	return cfg.DefaultRPM, true
}

func interceptAfter(raw []byte, lookup authLookup) pluginapi.RequestInterceptResponse {
	// Decode only the selected credential. Protocol, model and caller do not
	// identify the provider and must never become part of the window key.
	var req struct {
		Metadata struct {
			ID    *string `json:"selected_auth_id"`
			Index string  `json:"selected_auth_index"`
		}
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return unavailable()
	}
	var pass pluginapi.RequestInterceptResponse
	if req.Metadata.ID == nil && req.Metadata.Index == "" {
		// Direct plugin executor routes can run without CPA auth selection.
		return pass
	}
	if req.Metadata.ID == nil || strings.TrimSpace(*req.Metadata.ID) == "" {
		return unavailable()
	}
	id := strings.TrimSpace(*req.Metadata.ID)
	rpm, ok := loaded().limitFor(id, strings.TrimSpace(req.Metadata.Index), lookup)
	if !ok {
		return unavailable()
	}
	if rpm == 0 {
		return pass
	}
	v, ok := windows.Load(id)
	if !ok {
		v, _ = windows.LoadOrStore(id, &window{})
	}
	wait := v.(*window).admit(rpm, time.Now)
	if wait == 0 {
		return pass
	}
	headers := jsonHeaders()
	headers.Set("Retry-After", strconv.Itoa(int((wait+time.Second-1)/time.Second)))
	return pluginapi.RequestInterceptResponse{
		Terminate: true, TerminateScope: "credential",
		StatusCode: http.StatusTooManyRequests, ResponseHeaders: headers,
		ResponseBody: []byte(`{"error":{"code":"provider_rate_limit_exceeded","type":"rate_limit_error","message":"Credential RPM limit reached."}}`),
	}
}

// A lookup failure is not an exhausted window. Return an interception response
// because the host skips interceptors that report an RPC error.
func unavailable() pluginapi.RequestInterceptResponse {
	return pluginapi.RequestInterceptResponse{
		Terminate: true, TerminateScope: "credential",
		StatusCode: http.StatusServiceUnavailable, ResponseHeaders: jsonHeaders(),
		ResponseBody: []byte(`{"error":{"code":"provider_rate_limit_unavailable","message":"Cannot resolve the selected credential."}}`),
	}
}
