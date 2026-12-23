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
