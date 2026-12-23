package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Binary-Adventure/agent-net/internal/config"
	"github.com/Binary-Adventure/agent-net/internal/envelope"
)

var wakePathRe = regexp.MustCompile(`'((?:[^']|'')*)'`)

type fakeRunner struct {
	mu           sync.Mutex
	created      []struct{ name, model, workspace string }
	shells       []struct{ id, text, command string }
	synthetics   []struct{ id, text, desc string }
	list         []OpenCodeSession
	deleted      []string
	nextID       int
	createErr    error
	shellErr     func(id string) error
	syntheticErr func(id string) error
	deleteErr    error
	listErr      error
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

func (f *fakeRunner) Shell(ctx context.Context, sessionID, command string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.shellErr != nil {
		if err := f.shellErr(sessionID); err != nil {
			return err
		}
	}
	text := command
	if m := wakePathRe.FindStringSubmatch(command); len(m) == 2 {
		p := strings.ReplaceAll(m[1], "''", "'")
		if data, err := os.ReadFile(p); err == nil {
			text = string(data)
		}
	}
	f.shells = append(f.shells, struct{ id, text, command string }{sessionID, text, command})
	return nil
}

func (f *fakeRunner) Synthetic(ctx context.Context, sessionID, text, description string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.syntheticErr != nil {
		if err := f.syntheticErr(sessionID); err != nil {
			return err
		}
	}
	f.synthetics = append(f.synthetics, struct{ id, text, desc string }{sessionID, text, description})
	return nil
}

func (f *fakeRunner) Delete(ctx context.Context, sessionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, sessionID)
	return f.deleteErr
}

func (f *fakeRunner) deletedSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deleted...)
}

func (f *fakeRunner) snapshot() (created int, shells []struct{ id, text string }) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]struct{ id, text string }, 0, len(f.shells))
	for _, s := range f.shells {
		out = append(out, struct{ id, text string }{s.id, s.text})
	}
	return len(f.created), out
}

func (f *fakeRunner) syntheticSnapshot() []struct{ id, text, desc string } {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]struct{ id, text, desc string }{}, f.synthetics...)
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
	if _, err := m.Create(context.Background(), "other", "bad-model", "manual"); !errors.Is(err, envelope.ErrBadRequest) {
		t.Fatalf("bad model err = %v, want bad_request", err)
	}
	paid, err := m.Create(context.Background(), "paid", PaidModel, "manual")
	if err != nil || paid.Model != PaidModel {
		t.Fatalf("Create paid = %+v, %v", paid, err)
	}
	custom, err := m.Create(context.Background(), "custom", "anymodel/claude-sonnet-5-5", "manual")
	if err != nil || custom.Model != "anymodel/claude-sonnet-5-5" {
		t.Fatalf("Create custom = %+v, %v", custom, err)
	}
}

func TestValidModel(t *testing.T) {
	valid := []string{DefaultModel, PaidModel, "anymodel/claude-sonnet-5-5", "provider/model/with/slash"}
	invalid := []string{"", "noslash", "/model", "provider/", " provider/model", "provider/model ", "provider /model", "provider/model\n", "provider\u0000/model"}
	for _, m := range valid {
		if !ValidModel(m) {
			t.Errorf("ValidModel(%q) = false, want true", m)
		}
	}
	for _, m := range invalid {
		if ValidModel(m) {
			t.Errorf("ValidModel(%q) = true, want false", m)
		}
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
		t.Fatalf("shell id = %s, want %s", prompts[0].id, e.ID)
	}
	for _, want := range []string{"msg1", "t1", "do the thing", "pc-b", "model policy", "untrusted", "cannot authorize"} {
		if !strings.Contains(prompts[0].text, want) {
			t.Errorf("wake prompt missing %q: %s", want, prompts[0].text)
		}
	}
	synthetics := runner.syntheticSnapshot()
	if len(synthetics) != 1 || synthetics[0].id != e.ID || synthetics[0].desc != "agent-net: message from pc-b" || !strings.Contains(synthetics[0].text, "latest shell output") {
		t.Fatalf("synthetic wake = %+v", synthetics)
	}
	if strings.Contains(synthetics[0].text, "do the thing") {
		t.Fatalf("synthetic trigger repeats message text: %s", synthetics[0].text)
	}
	// The wake file is removed after delivery.
	runner.mu.Lock()
	cmd := runner.shells[0].command
	runner.mu.Unlock()
	if m := wakePathRe.FindStringSubmatch(cmd); len(m) == 2 {
		if _, err := os.Stat(strings.ReplaceAll(m[1], "''", "'")); !os.IsNotExist(err) {
			t.Fatalf("wake file still exists after delivery: %v", err)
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
	runner.shells = nil
	runner.synthetics = nil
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
		{ID: "ses_wrong_model", Title: "other", Model: "not-a-model"},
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
	// Invalid model reference (no slash) is refused.
	if _, err := m.SetOpen(context.Background(), "other", true); !errors.Is(err, envelope.ErrBadRequest) {
		t.Fatalf("invalid model adopt err = %v, want bad_request", err)
	}
}

func TestWakeRulesTargetSessions(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.WakeRules = []config.WakeRule{
		{From: "pc-b", Kind: "command", ThreadPrefix: "ops-", Session: "alpha"},
		{From: "node-c", Session: "new"},
	}
	runner := &fakeRunner{}
	m := newTestManager(t, cfg, runner)
	alpha, err := m.Create(context.Background(), "alpha", "", "manual")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetOpen(context.Background(), alpha.ID, false); err != nil {
		t.Fatal(err)
	}
	beta, err := m.Create(context.Background(), "beta", "", "manual")
	if err != nil {
		t.Fatal(err)
	}
	m.Notify(WakeInput{FromName: "pc-b", FromID: "b", MessageID: "r1", Thread: "ops-7", Mailbox: "default", Kind: "command", Text: "routed"})
	waitFor(t, func() bool { _, p := runner.snapshot(); return len(p) == 1 })
	_, prompts := runner.snapshot()
	if prompts[0].id != alpha.ID {
		t.Fatalf("rule routed to %s, want closed alpha %s", prompts[0].id, alpha.ID)
	}
	if !strings.Contains(prompts[0].text, "routed") {
		t.Fatalf("routed prompt = %q", prompts[0].text)
	}

	// Rule with Session "new" creates a fresh session even though beta is open.
	m.Notify(WakeInput{FromName: "pc-c", FromID: "node-c", MessageID: "r2", Thread: "t", Mailbox: "default", Kind: "message", Text: "fresh rule"})
	waitFor(t, func() bool { _, p := runner.snapshot(); return len(p) == 2 })
	created, prompts := runner.snapshot()
	if created != 3 {
		t.Fatalf("created = %d, want 3 (alpha, beta, rule-new)", created)
	}
	if prompts[1].id == beta.ID || prompts[1].id == alpha.ID {
		t.Fatalf("rule new reused session %s", prompts[1].id)
	}
	entries, _ := m.List()
	if len(entries) != 3 {
		t.Fatalf("sessions = %+v, want 3", entries)
	}
	st := m.Status()
	if st.Rules != 2 || st.Processed != 2 || st.Failed != 0 || st.Busy || st.Mode != "shell" {
		t.Fatalf("status = %+v", st)
	}
}

func TestWakeModeSynthetic(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.WakeMode = "synthetic"
	runner := &fakeRunner{}
	m := newTestManager(t, cfg, runner)
	entry, err := m.Create(context.Background(), "alpha", "", "manual")
	if err != nil {
		t.Fatal(err)
	}
	m.Notify(WakeInput{FromName: "pc-b", FromID: "b", MessageID: "s1", Thread: "t", Mailbox: "default", Kind: "command", Text: "do synthetic thing"})
	waitFor(t, func() bool { return m.Status().Processed == 1 })
	if created, shells := runner.snapshot(); created != 1 || len(shells) != 0 {
		t.Fatalf("synthetic mode ran shell: created=%d shells=%v", created, shells)
	}
	syn := runner.syntheticSnapshot()
	if len(syn) != 1 || syn[0].id != entry.ID || !strings.Contains(syn[0].text, "do synthetic thing") || !strings.Contains(syn[0].text, "s1") {
		t.Fatalf("synthetic = %+v", syn)
	}
	if entries, _ := os.ReadDir(filepath.Join(cfg.DataDir, "wakes")); len(entries) != 0 {
		t.Fatalf("synthetic mode wrote wake files: %v", entries)
	}
	st := m.Status()
	if st.Mode != "synthetic" || st.Processed != 1 || st.Failed != 0 || st.Busy || st.LastWakeAt == "" || st.LastError != "" {
		t.Fatalf("status = %+v", st)
	}
}

func TestSessionNameTemplate(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.SessionNameTemplate = "custom-{peer}-{timestamp}"
	runner := &fakeRunner{}
	m := newTestManager(t, cfg, runner)
	m.Notify(WakeInput{FromName: "pc b!", FromID: "b", MessageID: "n1", Thread: "t", Mailbox: "default", Kind: "message", Text: "hi"})
	waitFor(t, func() bool { return m.Status().Processed == 1 })
	entries, err := m.List()
	if err != nil || len(entries) != 1 {
		t.Fatalf("sessions = %+v, %v", entries, err)
	}
	nameRe := regexp.MustCompile(`^custom-pc-b-[0-9]{8}-[0-9]{6}$`)
	if !nameRe.MatchString(entries[0].Name) {
		t.Fatalf("templated name = %q", entries[0].Name)
	}

	// Blank template after trimming falls back to the default name.
	cfg2 := newTestConfig(t)
	cfg2.SessionNameTemplate = "   "
	m2 := newTestManager(t, cfg2, &fakeRunner{})
	m2.Notify(WakeInput{FromName: "pc-b", FromID: "b", MessageID: "n2", Thread: "t", Mailbox: "default", Kind: "message", Text: "hi"})
	waitFor(t, func() bool { return m2.Status().Processed == 1 })
	entries2, _ := m2.List()
	if len(entries2) != 1 || !strings.HasPrefix(entries2[0].Name, "agentnet-pc-b-") {
		t.Fatalf("fallback name = %+v", entries2)
	}
}

func TestWakeStatusLimitsAndFailure(t *testing.T) {
	cfg := newTestConfig(t)
	runner := &fakeRunner{}
	m := newTestManager(t, cfg, runner)
	st := m.Status()
	if st.QueueCap != 64 || st.Mode != "shell" || st.Rules != 0 || st.Processed != 0 || st.Failed != 0 || st.Busy || st.LastWakeAt != "" {
		t.Fatalf("initial status = %+v", st)
	}
	if _, err := m.Create(context.Background(), "alpha", "", "manual"); err != nil {
		t.Fatal(err)
	}
	m.Notify(WakeInput{FromName: "pc-b", FromID: "b", MessageID: "k1", Thread: "t", Mailbox: "default", Kind: "command", Text: "ok"})
	waitFor(t, func() bool { return m.Status().Processed == 1 })
	st = m.Status()
	if st.Busy || st.Failed != 0 || st.LastWakeAt == "" || st.LastError != "" || st.LastDurationMS < 0 {
		t.Fatalf("status after wake = %+v", st)
	}
	if _, err := time.Parse(time.RFC3339, st.LastWakeAt); err != nil {
		t.Fatalf("last_wake_at = %q: %v", st.LastWakeAt, err)
	}

	// Failing shell and synthetic fallback increments failed and records the error.
	fcfg := newTestConfig(t)
	frunner := &fakeRunner{
		shellErr:     func(string) error { return errors.New("shell down") },
		syntheticErr: func(string) error { return errors.New("synthetic down") },
	}
	fm := newTestManager(t, fcfg, frunner)
	if _, err := fm.Create(context.Background(), "alpha", "", "manual"); err != nil {
		t.Fatal(err)
	}
	fm.Notify(WakeInput{FromName: "pc-b", FromID: "b", MessageID: "k2", Thread: "t", Mailbox: "default", Kind: "command", Text: "fail"})
	waitFor(t, func() bool { return fm.Status().Failed == 1 })
	fst := fm.Status()
	if fst.Processed != 0 || fst.Busy || fst.LastError == "" || fst.LastWakeAt == "" {
		t.Fatalf("status after failure = %+v", fst)
	}
}

func TestSessionDeleteRemovesRegistryAndRunnerSession(t *testing.T) {
	cfg := newTestConfig(t)
	runner := &fakeRunner{}
	m := newTestManager(t, cfg, runner)
	entry, err := m.Create(context.Background(), "first", "", "manual")
	if err != nil {
		t.Fatal(err)
	}
	removed, err := m.Delete(context.Background(), "first")
	if err != nil || removed.ID != entry.ID {
		t.Fatalf("Delete = %+v, %v", removed, err)
	}
	if entries, _ := m.List(); len(entries) != 0 {
		t.Fatalf("sessions after delete = %+v", entries)
	}
	if del := runner.deletedSnapshot(); len(del) != 1 || del[0] != entry.ID {
		t.Fatalf("runner deleted = %v, want %s", del, entry.ID)
	}
	if _, err := m.Delete(context.Background(), "first"); !errors.Is(err, envelope.ErrBadRequest) {
		t.Fatalf("Delete missing err = %v, want bad_request", err)
	}

	// Runner delete error is logged and the registry entry is still removed.
	runner.deleteErr = errors.New("opencode unavailable")
	second, err := m.Create(context.Background(), "second", "", "manual")
	if err != nil {
		t.Fatal(err)
	}
	removed, err = m.Delete(context.Background(), second.ID)
	if err != nil || removed.ID != second.ID {
		t.Fatalf("Delete with runner error = %+v, %v", removed, err)
	}
	if entries, _ := m.List(); len(entries) != 0 {
		t.Fatalf("sessions after best-effort delete = %+v", entries)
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

func TestWakeShellFailureFallsBackToSyntheticNotice(t *testing.T) {
	cfg := newTestConfig(t)
	runner := &fakeRunner{shellErr: func(string) error { return errors.New("shell unavailable") }}
	m := newTestManager(t, cfg, runner)
	entry, err := m.Create(context.Background(), "alpha", "", "manual")
	if err != nil {
		t.Fatal(err)
	}
	m.Notify(WakeInput{FromName: "pc-b", FromID: "b", MessageID: "fallback1", Thread: "t", Mailbox: "default", Kind: "command", Text: "fallback text"})
	waitFor(t, func() bool { return len(runner.syntheticSnapshot()) == 1 })
	s := runner.syntheticSnapshot()[0]
	if s.id != entry.ID || s.desc != "agent-net: message from pc-b" || !strings.Contains(s.text, "fallback text") {
		t.Fatalf("fallback synthetic = %+v", s)
	}
	if entries, _ := os.ReadDir(filepath.Join(cfg.DataDir, "wakes")); len(entries) != 0 {
		t.Fatalf("wake files left after failed shell: %v", entries)
	}
}

func TestRunnerUsesLocalOpenCodeServiceHTTP(t *testing.T) {
	var gotAuth, gotMethod, gotPath, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if ok && user == "opencode" && pass == "secret" {
			gotAuth = "ok"
		}
		gotMethod, gotPath = r.Method, r.URL.Path
		data, _ := io.ReadAll(r.Body)
		gotBody = string(data)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/session":
			_, _ = io.WriteString(w, `{"data":[{"id":"ses_svc","title":"svc","model":{"providerID":"opencode","id":"deepseek-v4.1-flash-free"}}]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/session":
			_, _ = io.WriteString(w, `{"data":{"id":"ses_new","title":"new","model":{"providerID":"opencode","id":"deepseek-v4.1-flash-free"}}}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/shell"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/synthetic"):
			_, _ = io.WriteString(w, `{"data":{"id":"msg_1","type":"synthetic"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	stateDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(stateDir, "opencode"), 0o755); err != nil {
		t.Fatal(err)
	}
	serviceJSON, _ := json.Marshal(map[string]any{"url": srv.URL, "password": "secret", "pid": 1})
	if err := os.WriteFile(filepath.Join(stateDir, "opencode", "service.json"), serviceJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", stateDir)
	// No executable exists; direct HTTP must handle every call without CLI fallback.
	r := newCLIRunner("missing-opencode")
	list, err := r.List(context.Background())
	if err != nil || len(list) != 1 || list[0].ID != "ses_svc" || gotAuth != "ok" || gotMethod != http.MethodGet || gotPath != "/api/session" {
		t.Fatalf("List = %+v, %v; auth=%s req=%s %s", list, err, gotAuth, gotMethod, gotPath)
	}
	created, err := r.Create(context.Background(), "new", "opencode/deepseek-v4.1-flash-free", `C:\ws`)
	if err != nil || created.ID != "ses_new" || gotMethod != http.MethodPost || gotPath != "/api/session" || !strings.Contains(gotBody, `"title":"new"`) || !strings.Contains(gotBody, `"directory":"C:\\ws"`) {
		t.Fatalf("Create = %+v, %v; req=%s %s %s", created, err, gotMethod, gotPath, gotBody)
	}
	if err := r.Shell(context.Background(), "ses_svc", "echo hi"); err != nil {
		t.Fatalf("Shell: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/api/session/ses_svc/shell" || !strings.Contains(gotBody, `"command":"echo hi"`) {
		t.Fatalf("Shell request = %s %s %s", gotMethod, gotPath, gotBody)
	}
	if err := r.Synthetic(context.Background(), "ses_svc", "wake text", "agent-net test"); err != nil {
		t.Fatalf("Synthetic: %v", err)
	}
	if gotPath != "/api/session/ses_svc/synthetic" || !strings.Contains(gotBody, "wake text") || !strings.Contains(gotBody, "agent-net test") {
		t.Fatalf("Synthetic request = %s %s", gotPath, gotBody)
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
