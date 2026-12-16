package sessions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

type openCodeService struct {
	URL      string `json:"url"`
	Password string `json:"password"`
	PID      int    `json:"pid"`
}

func readOpenCodeService() (openCodeService, bool) {
	var candidates []string
	if xdg := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); xdg != "" {
		candidates = append(candidates, filepath.Join(xdg, "opencode", "service.json"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, ".local", "state", "opencode", "service.json"))
	}
	for _, path := range candidates {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var svc openCodeService
		if json.Unmarshal(data, &svc) != nil {
			continue
		}
		svc.URL = strings.TrimRight(strings.TrimSpace(svc.URL), "/")
		if svc.URL == "" || svc.Password == "" {
			continue
		}
		return svc, true
	}
	return openCodeService{}, false
}

// tryServiceAPI talks to the local OpenCode service over HTTP instead of
// spawning the CLI for every call. It returns ok=false only when the service
// is unavailable, so callers can fall back to `opencode api`.
func (r *cliRunner) tryServiceAPI(ctx context.Context, method, path string, body any) ([]byte, error, bool) {
	if strings.TrimSpace(r.cmd) == "" {
		return nil, nil, false
	}
	svc, found := readOpenCodeService()
	if !found {
		return nil, nil, false
	}
	var rdr io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err, true
		}
		rdr = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, strings.ToUpper(method), svc.URL+path, rdr)
	if err != nil {
		return nil, err, true
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.SetBasicAuth("opencode", svc.Password)
	resp, err := r.hc.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, err, true
		}
		return nil, nil, false
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err, true
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, nil, false
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(data))
		if len(msg) > 600 {
			msg = msg[:600]
		}
		return nil, fmt.Errorf("opencode api %s %s: HTTP %d: %s", method, path, resp.StatusCode, msg), true
	}
	return data, nil, true
}
