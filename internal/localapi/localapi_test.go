package localapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func noCall(ctx context.Context, tool string, args json.RawMessage) (any, error) {
	return map[string]any{"tool": tool}, nil
}

func TestHealthEndpoint(t *testing.T) {
	const host = "127.0.0.1:7422"
	const token = "secret"
	h := HandlerWithStatus(host, token, noCall, func() map[string]any {
		return map[string]any{"ok": true, "name": "a", "version": "v0.8.0"}
	})

	req := httptest.NewRequest(http.MethodGet, "http://"+host+"/local/v1/health", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("health status = %d body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("health body: %v", err)
	}
	if body["ok"] != true || body["name"] != "a" || body["version"] != "v0.8.0" {
		t.Fatalf("health body = %v", body)
	}

	// Bad host rejected even with a valid token.
	req = httptest.NewRequest(http.MethodGet, "http://evil.example/local/v1/health", nil)
	req.Host = "evil.example"
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("bad host status = %d", rec.Code)
	}

	// Missing or wrong token rejected.
	for _, auth := range []string{"", "Bearer wrong", token} {
		req = httptest.NewRequest(http.MethodGet, "http://"+host+"/local/v1/health", nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("auth %q status = %d", auth, rec.Code)
		}
	}
}

func TestHandlerDefaultHealthAndCall(t *testing.T) {
	const host = "127.0.0.1:7422"
	const token = "secret"
	h := Handler(host, token, noCall)

	req := httptest.NewRequest(http.MethodGet, "http://"+host+"/local/v1/health", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "{\"ok\":true}\n" {
		t.Fatalf("default health = %d %q", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "http://"+host+"/local/v1/call/sys.ping", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "{\"tool\":\"sys.ping\"}\n" {
		t.Fatalf("call = %d %q", rec.Code, rec.Body.String())
	}
}

func TestMetricsEndpoint(t *testing.T) {
	const host = "127.0.0.1:7422"
	const token = "secret"
	h := HandlerWithMetrics(host, token, noCall, nil, func() map[string]any {
		return map[string]any{"counters": map[string]int64{"messages_sent": 2}}
	})

	req := httptest.NewRequest(http.MethodGet, "http://"+host+"/local/v1/metrics", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics status = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != "{\"counters\":{\"messages_sent\":2}}\n" {
		t.Fatalf("metrics body = %q", rec.Body.String())
	}

	// Health still works with the metrics handler.
	req = httptest.NewRequest(http.MethodGet, "http://"+host+"/local/v1/health", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "{\"ok\":true}\n" {
		t.Fatalf("health = %d %q", rec.Code, rec.Body.String())
	}

	// Bad host and token rejected.
	req = httptest.NewRequest(http.MethodGet, "http://evil.example/local/v1/metrics", nil)
	req.Host = "evil.example"
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("bad host status = %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "http://"+host+"/local/v1/metrics", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("bad token status = %d", rec.Code)
	}

	// Nil metrics function returns an empty object.
	h = HandlerWithStatus(host, token, noCall, nil)
	req = httptest.NewRequest(http.MethodGet, "http://"+host+"/local/v1/metrics", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "{}\n" {
		t.Fatalf("nil metrics = %d %q", rec.Code, rec.Body.String())
	}
}
