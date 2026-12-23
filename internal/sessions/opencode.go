package sessions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type CreatedSession struct {
	ID    string
	Title string
	Model string
}

type OpenCodeSession struct {
	ID        string
	Title     string
	Model     string
	CreatedAt time.Time
	UpdatedAt time.Time
}

type Runner interface {
	Create(ctx context.Context, name, model, workspaceDir string) (CreatedSession, error)
	Shell(ctx context.Context, sessionID, command string) error
	Synthetic(ctx context.Context, sessionID, text, description string) error
	List(ctx context.Context) ([]OpenCodeSession, error)
	Delete(ctx context.Context, sessionID string) error
}

type cliRunner struct {
	cmd string
	hc  *http.Client
}

func newCLIRunner(cmd string) *cliRunner {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	return &cliRunner{cmd: strings.TrimSpace(cmd), hc: &http.Client{Transport: tr}}
}

// resolveExecutable turns the configured opencode.cmd path into the real
// opencode.exe when possible, because Windows CreateProcess cannot run .cmd
// directly with clean argument quoting from Go.
func resolveExecutable(cmd string) (string, error) {
	if cmd == "" {
		return "", errors.New("opencode_cmd is not configured")
	}
	p := cmd
	if !filepath.IsAbs(p) && !strings.ContainsAny(p, `/\`) {
		if found, err := exec.LookPath(p); err == nil {
			p = found
		}
	}
	ext := strings.ToLower(filepath.Ext(p))
	if ext == ".cmd" || ext == ".bat" {
		sibling := filepath.Join(filepath.Dir(p), "node_modules", "@opencode", "cli", "bin", "opencode.exe")
		if _, err := os.Stat(sibling); err == nil {
			return sibling, nil
		}
		return "", fmt.Errorf("opencode_cmd %s: sibling node_modules\\@opencode\\cli\\bin\\opencode.exe not found; point opencode_cmd to opencode.exe", p)
	}
	if _, err := os.Stat(p); err != nil {
		return "", fmt.Errorf("opencode_cmd %s: %w", p, err)
	}
	return p, nil
}

func extractJSONObject(data []byte) json.RawMessage {
	s := bytes.TrimSpace(data)
	if i := bytes.IndexByte(s, '{'); i >= 0 {
		if j := bytes.LastIndexByte(s, '}'); j >= i {
			candidate := s[i : j+1]
			if json.Valid(candidate) {
				return candidate
			}
		}
	}
	return s
}

func (r *cliRunner) runAPI(ctx context.Context, method, path string, body any) ([]byte, error) {
	if out, err, ok := r.tryServiceAPI(ctx, method, path, body); ok {
		return out, err
	}
	return r.runAPICLI(ctx, method, path, body)
}

func (r *cliRunner) runAPICLI(ctx context.Context, method, path string, body any) ([]byte, error) {
	exe, err := resolveExecutable(r.cmd)
	if err != nil {
		return nil, err
	}
	args := []string{"api", method, path}
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		args = append(args, "--data", string(data))
	}
	cmd := exec.CommandContext(ctx, exe, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stdout.String() + " " + stderr.String())
		if len(msg) > 600 {
			msg = msg[:600]
		}
		return nil, fmt.Errorf("opencode api %s %s: %w: %s", method, path, err, msg)
	}
	return stdout.Bytes(), nil
}

func parseModel(model string) (providerID, modelID string, err error) {
	providerID, modelID, ok := strings.Cut(strings.TrimSpace(model), "/")
	if !ok || providerID == "" || modelID == "" {
		return "", "", fmt.Errorf("invalid model %q: want providerID/modelID", model)
	}
	return providerID, modelID, nil
}

func (r *cliRunner) Create(ctx context.Context, name, model, workspaceDir string) (CreatedSession, error) {
	providerID, modelID, err := parseModel(model)
	if err != nil {
		return CreatedSession{}, err
	}
	req := map[string]any{
		"title": name,
		"model": map[string]any{"providerID": providerID, "id": modelID},
		"metadata": map[string]any{
			"agentnet": true,
		},
	}
	if workspaceDir != "" {
		req["location"] = map[string]any{"directory": workspaceDir}
	}
	out, err := r.runAPI(ctx, "post", "/api/session", req)
	if err != nil {
		return CreatedSession{}, err
	}
	var resp struct {
		Data struct {
			ID    string `json:"id"`
			Title string `json:"title"`
			Model struct {
				ProviderID string `json:"providerID"`
				ID         string `json:"id"`
			} `json:"model"`
		} `json:"data"`
	}
	raw := extractJSONObject(out)
	if err := json.Unmarshal(raw, &resp); err != nil {
		return CreatedSession{}, fmt.Errorf("parse create session response: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	if resp.Data.ID == "" {
		return CreatedSession{}, fmt.Errorf("opencode create session returned no id: %s", strings.TrimSpace(string(out)))
	}
	created := CreatedSession{ID: resp.Data.ID, Title: resp.Data.Title, Model: model}
	if resp.Data.Model.ProviderID != "" && resp.Data.Model.ID != "" {
		created.Model = resp.Data.Model.ProviderID + "/" + resp.Data.Model.ID
	}
	return created, nil
}

// Shell runs a command in the session's shell tab. OpenCode blocks until the
// command exits and turns its output into a background-result notice for the
// model, so the wake text arrives without adding a user chat message.
func (r *cliRunner) Shell(ctx context.Context, sessionID, command string) error {
	if strings.TrimSpace(sessionID) == "" {
		return errors.New("empty session id")
	}
	if strings.TrimSpace(command) == "" {
		return errors.New("empty shell command")
	}
	path := "/api/session/" + url.PathEscape(sessionID) + "/shell"
	req := map[string]any{"command": command}
	_, err := r.runAPI(ctx, "post", path, req)
	return err
}

// Synthetic wakes the agent with a notice the model reads as input without a
// visible user chat message.
func (r *cliRunner) Synthetic(ctx context.Context, sessionID, text, description string) error {
	if strings.TrimSpace(sessionID) == "" {
		return errors.New("empty session id")
	}
	path := "/api/session/" + url.PathEscape(sessionID) + "/synthetic"
	req := map[string]any{
		"text":        text,
		"description": description,
		"delivery":    "queue",
		"resume":      true,
	}
	_, err := r.runAPI(ctx, "post", path, req)
	return err
}

// Delete removes an OpenCode session.
func (r *cliRunner) Delete(ctx context.Context, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return errors.New("empty session id")
	}
	_, err := r.runAPI(ctx, "delete", "/api/session/"+url.PathEscape(sessionID), nil)
	return err
}

func (r *cliRunner) List(ctx context.Context) ([]OpenCodeSession, error) {
	out, err := r.runAPI(ctx, "get", "/api/session", nil)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Data []struct {
			ID    string `json:"id"`
			Title string `json:"title"`
			Model struct {
				ProviderID string `json:"providerID"`
				ID         string `json:"id"`
			} `json:"model"`
			Time struct {
				Created float64 `json:"created"`
				Updated float64 `json:"updated"`
			} `json:"time"`
		} `json:"data"`
	}
	raw := extractJSONObject(out)
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("parse session list: %w", err)
	}
	outList := make([]OpenCodeSession, 0, len(resp.Data))
	for _, s := range resp.Data {
		model := ""
		if s.Model.ProviderID != "" && s.Model.ID != "" {
			model = s.Model.ProviderID + "/" + s.Model.ID
		}
		oc := OpenCodeSession{ID: s.ID, Title: s.Title, Model: model}
		if s.Time.Created > 0 {
			oc.CreatedAt = time.UnixMilli(int64(s.Time.Created)).UTC()
		}
		if s.Time.Updated > 0 {
			oc.UpdatedAt = time.UnixMilli(int64(s.Time.Updated)).UTC()
		}
		outList = append(outList, oc)
	}
	return outList, nil
}
