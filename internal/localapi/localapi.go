package localapi

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/Binary-Adventure/agent-net/internal/config"
	"github.com/Binary-Adventure/agent-net/internal/envelope"
)

type CallFunc func(ctx context.Context, tool string, args json.RawMessage) (any, error)

// Handler serves POST /local/v1/call/{tool} on the loopback local API.
// hostAddr is the exact host:port the listener is bound to; requests with any
// other Host header are rejected (DNS rebinding guard).
func Handler(hostAddr, token string, call CallFunc) http.Handler {
	return HandlerWithStatus(hostAddr, token, call, nil)
}

// HandlerWithStatus also serves GET /local/v1/health. When health is nil the
// endpoint returns {"ok":true}.
func HandlerWithStatus(hostAddr, token string, call CallFunc, health func() map[string]any) http.Handler {
	return HandlerWithMetrics(hostAddr, token, call, health, nil)
}

// HandlerWithMetrics also serves GET /local/v1/metrics. When metrics is nil
// the endpoint returns {}.
func HandlerWithMetrics(hostAddr, token string, call CallFunc, health func() map[string]any, metrics func() map[string]any) http.Handler {
	mux := http.NewServeMux()
	authorize := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Host != hostAddr {
			writeErr(w, http.StatusForbidden, envelope.NewError(envelope.CodeUnauthorized, "bad host"))
			return false
		}
		got := r.Header.Get("Authorization")
		if subtle.ConstantTimeCompare([]byte(got), []byte("Bearer "+token)) != 1 {
			writeErr(w, http.StatusForbidden, envelope.NewError(envelope.CodeUnauthorized, "missing or bad token"))
			return false
		}
		return true
	}
	mux.HandleFunc("GET /local/v1/health", func(w http.ResponseWriter, r *http.Request) {
		if !authorize(w, r) {
			return
		}
		payload := map[string]any{"ok": true}
		if health != nil {
			payload = health()
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(payload)
	})
	mux.HandleFunc("GET /local/v1/metrics", func(w http.ResponseWriter, r *http.Request) {
		if !authorize(w, r) {
			return
		}
		payload := map[string]any{}
		if metrics != nil {
			payload = metrics()
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(payload)
	})
	mux.HandleFunc("POST /local/v1/call/{tool}", func(w http.ResponseWriter, r *http.Request) {
		if !authorize(w, r) {
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, envelope.MaxSize))
		if err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				writeErr(w, http.StatusRequestEntityTooLarge, envelope.NewError(envelope.CodeTooLarge, "arguments too large"))
				return
			}
			writeErr(w, http.StatusBadRequest, envelope.NewError(envelope.CodeBadRequest, err.Error()))
			return
		}
		if len(bytes.TrimSpace(body)) == 0 {
			body = []byte("{}")
		}
		res, err := call(r.Context(), r.PathValue("tool"), json.RawMessage(body))
		if err != nil {
			e := envelope.AsError(err)
			status := envelope.HTTPStatus(e.Code)
			if status < 400 {
				status = http.StatusBadRequest
			}
			writeErr(w, status, e)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(res)
	})
	return mux
}

func writeErr(w http.ResponseWriter, status int, e *envelope.Error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": e})
}

func TokenPath(dataDir string) string {
	return config.TokenPath(dataDir)
}

func LoadToken(dataDir string) (string, error) {
	data, err := os.ReadFile(TokenPath(dataDir))
	if err != nil {
		return "", fmt.Errorf("read local token: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("empty local token")
	}
	return token, nil
}

type Client struct {
	BaseURL string
	Token   string
	hc      *http.Client
}

func NewClient(baseURL, token string) *Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	return &Client{BaseURL: strings.TrimRight(baseURL, "/"), Token: token, hc: &http.Client{Transport: tr}}
}

// Call invokes a local tool. args may be nil, json.RawMessage, or any value
// that marshals to JSON.
func (c *Client) Call(ctx context.Context, tool string, args any) (json.RawMessage, error) {
	var payload []byte
	switch a := args.(type) {
	case nil:
		payload = []byte("{}")
	case json.RawMessage:
		if len(bytes.TrimSpace(a)) == 0 {
			payload = []byte("{}")
		} else {
			payload = a
		}
	default:
		b, err := json.Marshal(a)
		if err != nil {
			return nil, envelope.NewError(envelope.CodeBadRequest, "encode args: "+err.Error())
		}
		payload = b
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/local/v1/call/"+url.PathEscape(tool), bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4*envelope.MaxSize))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		var er struct {
			Error *envelope.Error `json:"error"`
		}
		if json.Unmarshal(data, &er) == nil && er.Error != nil {
			return nil, envelope.NewError(er.Error.Code, er.Error.Message)
		}
		return nil, fmt.Errorf("local api HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return json.RawMessage(data), nil
}
