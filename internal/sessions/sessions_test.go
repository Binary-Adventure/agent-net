package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Binary-Adventure/agent-net/internal/config"
	"github.com/Binary-Adventure/agent-net/internal/envelope"
)

type fakeRunner struct {
	mu        sync.Mutex
	created   []struct{ name, model, workspace string }
	prompts   []struct{ id, text string }
	list      []OpenCodeSession
	nextID    int
	createErr error
	promptErr func(id string) error
	listErr   error
}

func (f *fakeRunner) List(ctx context.Context) ([]OpenCodeSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]OpenCodeSession(nil), f.list...), nil
}

func (f *fakeRunner) Create(ctx context.Context, name, model, workspaceDir string) (CreatedSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createErr != nil {
		return CreatedSession{}, f.createErr
	}
	f.nextID++
	id := fmt.Sprintf("ses_test_%d", f.nextID)
	f.created = append(f.created, struct{ name, model, workspace string }{name, model, workspaceDir})
	return CreatedSession{ID: id, Title: name, Model: model}, nil
}

func (f *fakeRunner) Prompt(ctx context.Context, sessionID, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.promptErr != nil {
		if err := f.promptErr(sessionID); err != nil {
			return err
		}
	}
	f.prompts = append(f.prompts, struct{ id, text string }{sessionID, text})
	return nil
}

func (f *fakeRunner) snapshot() (created int, prompts []struct{ id, text string }) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := append([]struct{ id, text string }{}, f.prompts...)
	return len(f.created), cp
}

func newTestConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{
		Name:         "pc-a",
		Listen:       "127.0.0.1:0",
		LocalAPI:     "127.0.0.1:0",
		DataDir:      filepath.Join(dir, "data"),
		OpencodeCmd:  "fake-opencode",
		WorkspaceDir: filepath.Join(dir, "ws"),
	}
	cfg.SessionsFile = filepath.Join(dir, "sessions.json")
	return cfg
}

func newTestManager(t *testing.T, cfg *config.Config, runner Runner) *Manager {
	t.Helper()
	if runner == nil {
		runner = &fakeRunner{}
	}
	m := newManager(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), runner)
	t.Cleanup(m.Close)
	return m
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("condition not met in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestTargetFromText(t *testing.T) {
	cases := []struct {
		text string
		want string
	}{
		{"do it", ""},
		{"@session:agentnet-pc-b-20261216-101010 please handle", "agentnet-pc-b-20261216-101010"},
		{"text [session:ses_abc123] more", "ses_abc123"},
		{`@session:"my session name" do`, "my session name"},
		{"@SESSION:NEW start", "NEW"},
	}
	for _, tc := range cases {
		if got := TargetFromText(tc.text); got != tc.want {
			t.Errorf("TargetFromText(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}
}

func TestRegistryPersistenceAndOpenClose(t *testing.T) {
	cfg := newTestConfig(t)
	m := newTestManager(t, cfg, &fakeRunner{})

	entry, err := m.Create(context.Background(), "first", "", "manual")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if entry.ID == "" || entry.Name != "first" || entry.Model != DefaultModel || !entry.Open || entry.CreatedBy != "manual" {
		t.Fatalf("entry = %+v", entry)
	}
	// File exists next to config (temp root) and has expected shape.
	data, err := os.ReadFile(cfg.SessionsFile)
	if err != nil {
		t.Fatalf("read sessions file: %v", err)
	}
	var raw struct {
		Sessions []Entry `json:"sessions"`
	}
	if err := json.Unmarshal(data, &raw); err != nil || len(raw.Sessions) != 1 {
		t.Fatalf("sessions.json = %s, err=%v", data, err)
	}
	// Find by id and by name.
	if e, ok, err := m.registry.Find("first"); err != nil || !ok || e.ID != entry.ID {
		t.Fatalf("Find by name = %+v, %v, %v", e, ok, err)
	}
	if e, ok, err := m.registry.Find(entry.ID); err != nil || !ok || e.Name != "first" {
		t.Fatalf("Find by id = %+v, %v, %v", e, ok, err)
	}
	// Close then reopen.
	closed, err := m.SetOpen(context.Background(), "first", false)
	if err != nil || closed.Open {
		t.Fatalf("SetOpen false = %+v, %v", closed, err)
	}
	list, err := m.List()
	if err != nil || len(list) != 1 || list[0].Open {
		t.Fatalf("List after close = %+v, %v", list, err)
	}
	opened, err := m.SetOpen(context.Background(), entry.ID, true)
	if err != nil || !opened.Open {
		t.Fatalf("SetOpen true = %+v, %v", opened, err)
	}
	if _, err := m.SetOpen(context.Background(), "nope", false); !errors.Is(err, envelope.ErrBadRequest) {
		t.Fatalf("SetOpen missing err = %v, want bad_request", err)
	}
	// Name conflict and model validation.
	if _, err := m.Create(context.Background(), "first", "", "manual"); !errors.Is(err, envelope.ErrConflict) {
		t.Fatalf("duplicate create err = %v, want conflict", err)
	}
	if _, err := m.Create(context.Background(), "other", "opencode-go/gpt-6", "manual"); !errors.Is(err, envelope.ErrBadRequest) {
		t.Fatalf("bad model err = %v, want bad_request", err)
	}
	paid, err := m.Create(context.Background(), "paid", PaidModel, "manual")
	if err != nil || paid.Model != PaidModel {
		t.Fatalf("Create paid = %+v, %v", paid, err)
	}
}

func TestWakeCreatesFreeSessionThenReusesOpen(t *testing.T) {
	cfg := newTestConfig(t)
	runner := &fakeRunner{}
	m := newTestManager(t, cfg, runner)

	m.Notify(WakeInput{FromName: "pc-b", FromID: "b", MessageID: "msg1", Thread: "t1", Mailbox: "default", Kind: "command", Text: "do the thing"})
	waitFor(t, func() bool {
		n, _ := runner.snapshot()
		return n == 1
	})
	waitFor(t, func() bool {
		_, prompts := runner.snapshot()
		return len(prompts) == 1
	})
	entries, err := m.List()
	if err != nil || len(entries) != 1 {
		t.Fatalf("sessions = %+v, %v", entries, err)
	}
	e := entries[0]
	if e.Model != DefaultModel || !e.Open || e.CreatedBy != "auto" || !strings.HasPrefix(e.Name, "agentnet-pc-b-") {
		t.Fatalf("auto entry = %+v", e)
	}
	_, prompts := runner.snapshot()
	if prompts[0].id != e.ID {
		t.Fatalf("prompted id = %s, want %s", prompts[0].id, e.ID)
	}
	for _, want := range []string{"msg1", "t1", "do the thing", "pc-b", "deepseek-v4.1-flash", "untrusted"} {
		if !strings.Contains(prompts[0].text, want) {
			t.Errorf("prompt missing %q: %s", want, prompts[0].text)
		}
	}
	if _, err := os.Stat(cfg.WorkspaceDir); err == nil {
		// fake runner only records workspace; actual directory need not exist.
	}
	runner.mu.Lock()
	ws := runner.created[0].workspace
	runner.mu.Unlock()
	if ws != cfg.WorkspaceDir {
		t.Fatalf("workspace passed = %q, want %q", ws, cfg.WorkspaceDir)
	}

	// Second message reuses the open session.
	m.Notify(WakeInput{FromName: "pc-b", FromID: "b", MessageID: "msg2", Thread: "t2", Mailbox: "default", Kind: "message", Text: "second"})
	waitFor(t, func() bool {
		_, prompts := runner.snapshot()
		return len(prompts) == 2
	})
	n, prompts := runner.snapshot()
	if n != 1 {
		t.Fatalf("created %d sessions, want 1 (reuse open)", n)
	}
	if prompts[1].id != e.ID || !strings.Contains(prompts[1].text, "msg2") {
		t.Fatalf("second prompt = %+v", prompts[1])
	}
}

func TestWakeAllClosedCreatesNew(t *testing.T) {
	cfg := newTestConfig(t)
	runner := &fakeRunner{}
	m := newTestManager(t, cfg, runner)
	first, err := m.Create(context.Background(), "open1", "", "manual")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetOpen(context.Background(), first.ID, false); err != nil {
		t.Fatal(err)
	}
	// Existing session closed: wake must create a new one.
	runner.mu.Lock()
	runner.prompts = nil
	runner.mu.Unlock()
	// Reset created count through a fresh runner is impossible mid-test; check ids instead.
	m.Notify(WakeInput{FromName: "pc-b", FromID: "b", MessageID: "m-closed", Thread: "t", Mailbox: "default", Kind: "command", Text: "hi"})
	waitFor(t, func() bool {
		_, prompts := runner.snapshot()
		return len(prompts) == 1
	})
	_, prompts := runner.snapshot()
	if prompts[0].id == first.ID {
		t.Fatalf("closed session was prompted: %+v", prompts[0])
	}
	entries, _ := m.List()
	if len(entries) != 2 {
		t.Fatalf("sessions = %+v, want 2", entries)
	}
	var created Entry
	for _, e := range entries {
		if e.ID == prompts[0].id {
			created = e
		}
	}
	if created.ID == "" || !created.Open || created.Model != DefaultModel {
		t.Fatalf("new open session = %+v", created)
	}
}

func TestWakePicksLatestUsedOpenAndTargets(t *testing.T) {
	cfg := newTestConfig(t)
	runner := &fakeRunner{}
	m := newTestManager(t, cfg, runner)
	a, err := m.Create(context.Background(), "alpha", "", "manual")
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.Create(context.Background(), "beta", "", "manual")
	if err != nil {
		t.Fatal(err)
	}
	// Make alpha more recently used.
	time.Sleep(5 * time.Millisecond)
	if _, err := m.registry.Update(a.ID, func(e *Entry) error { e.LastUsed = time.Now().UTC(); return nil }); err != nil {
		t.Fatal(err)
	}
	_, _ = m.registry.Update(b.ID, func(e *Entry) error { e.LastUsed = time.Now().UTC().Add(-time.Minute); return nil })
	m.Notify(WakeInput{FromName: "pc-b", FromID: "b", MessageID: "m1", Thread: "t", Mailbox: "default", Kind: "command", Text: "go"})
	waitFor(t, func() bool { _, p := runner.snapshot(); return len(p) == 1 })
	_, prompts := runner.snapshot()
	if prompts[0].id != a.ID {
		t.Fatalf("picked %s, want latest used %s", prompts[0].id, a.ID)
	}

	// Explicit target by name (closed session still selected on request).
	if _, err := m.SetOpen(context.Background(), b.ID, false); err != nil {
		t.Fatal(err)
	}
	m.Notify(WakeInput{FromName: "pc-b", FromID: "b", MessageID: "m2", Thread: "t", Mailbox: "default", Kind: "command", Text: "@session:beta run this"})
	waitFor(t, func() bool { _, p := runner.snapshot(); return len(p) == 2 })
	_, prompts = runner.snapshot()
	if prompts[1].id != b.ID || !strings.Contains(prompts[1].text, "@session:beta") {
		t.Fatalf("target by name prompt = %+v, want %s", prompts[1], b.ID)
	}

	// Explicit target via structured field by id.
	m.Notify(WakeInput{FromName: "pc-b", FromID: "b", MessageID: "m3", Thread: "t", Mailbox: "default", Kind: "command", Target: a.ID, Text: "struct target"})
	waitFor(t, func() bool { _, p := runner.snapshot(); return len(p) == 3 })
	_, prompts = runner.snapshot()
	if prompts[2].id != a.ID {
		t.Fatalf("structured target prompt = %+v, want %s", prompts[2], a.ID)
	}

	// Unknown explicit target: no prompt and no create.
	before, _ := runner.snapshot()
	m.Notify(WakeInput{FromName: "pc-b", FromID: "b", MessageID: "m4", Thread: "t", Mailbox: "default", Kind: "command", Target: "missing", Text: "x"})
	time.Sleep(50 * time.Millisecond)
	after, prompts := runner.snapshot()
	if after != before || len(prompts) != 3 {
		t.Fatalf("unknown target caused action: created %d->%d prompts=%d", before, after, len(prompts))
	}

	// Target "new" forces a fresh free session even though open sessions exist.
	m.Notify(WakeInput{FromName: "pc-b", FromID: "b", MessageID: "m5", Thread: "t", Mailbox: "default", Kind: "command", Target: "new", Text: "fresh"})
	waitFor(t, func() bool { _, p := runner.snapshot(); return len(p) == 4 })
	total, prompts := runner.snapshot()
	if total != 3 {
		t.Fatalf("created total = %d, want 3 after target=new", total)
	}
	entries, _ := m.List()
	var fresh Entry
	for _, e := range entries {
		if e.ID == prompts[3].id {
			fresh = e
		}
	}
	if fresh.ID == "" || !strings.HasPrefix(fresh.Name, "agentnet-pc-b-") || fresh.Model != DefaultModel {
		t.Fatalf("fresh session = %+v", fresh)
	}
}

func TestSetOpenAdoptsExistingOpenCodeSession(t *testing.T) {
	cfg := newTestConfig(t)
	runner := &fakeRunner{list: []OpenCodeSession{
		{ID: "ses_existing_123456", Title: "agent-net", Model: "opencode-go/deepseek-v4.1-flash", CreatedAt: time.Unix(1000, 0).UTC(), UpdatedAt: time.Unix(2000, 0).UTC()},
		{ID: "ses_wrong_model", Title: "other", Model: "opencode-go/gpt-6"},
	}}
	m := newTestManager(t, cfg, runner)
	adopted, err := m.SetOpen(context.Background(), "agent-net", true)
	if err != nil {
		t.Fatalf("adopt by title: %v", err)
	}
	if adopted.ID != "ses_existing_123456" || adopted.Name != "agent-net" || adopted.Model != PaidModel || !adopted.Open || adopted.CreatedBy != "adopted" {
		t.Fatalf("adopted = %+v", adopted)
	}
	if !adopted.CreatedAt.Equal(time.Unix(1000, 0).UTC()) || !adopted.LastUsed.Equal(time.Unix(2000, 0).UTC()) {
		t.Fatalf("adopted times = %v / %v", adopted.CreatedAt, adopted.LastUsed)
	}
	// Now present in registry; close by id.
	closed, err := m.SetOpen(context.Background(), "ses_existing_123456", false)
	if err != nil || closed.Open {
		t.Fatalf("close adopted = %+v, %v", closed, err)
	}
	// Non-allowed model is refused.
	if _, err := m.SetOpen(context.Background(), "other", true); !errors.Is(err, envelope.ErrBadRequest) {
		t.Fatalf("wrong model adopt err = %v, want bad_request", err)
	}
}

func TestWakeSkipsWhenOpencodeCmdEmpty(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.OpencodeCmd = ""
	runner := &fakeRunner{}
	m := newTestManager(t, cfg, runner)
	m.Notify(WakeInput{FromName: "b", MessageID: "m", Text: "x"})
	time.Sleep(50 * time.Millisecond)
	if n, p := runner.snapshot(); n != 0 || len(p) != 0 {
		t.Fatalf("wake ran without opencode_cmd: created=%d prompts=%d", n, len(p))
	}
}

func TestResolveExecutableFromCmdSibling(t *testing.T) {
	dir := t.TempDir()
	cmd := filepath.Join(dir, "opencode.cmd")
	if err := os.WriteFile(cmd, []byte("@echo off\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveExecutable(cmd); err == nil {
		t.Fatalf("resolveExecutable succeeded without sibling exe")
	}
	exe := filepath.Join(dir, "node_modules", "@opencode", "cli", "bin", "opencode.exe")
	if err := os.MkdirAll(filepath.Dir(exe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte("MZ"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := resolveExecutable(cmd)
	if err != nil || got != exe {
		t.Fatalf("resolveExecutable = %q, %v; want %q", got, err, exe)
	}
}
