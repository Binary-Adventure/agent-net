package node_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Binary-Adventure/agent-net/internal/config"
	"github.com/Binary-Adventure/agent-net/internal/envelope"
	"github.com/Binary-Adventure/agent-net/internal/identity"
	"github.com/Binary-Adventure/agent-net/internal/inbox"
	"github.com/Binary-Adventure/agent-net/internal/localapi"
	"github.com/Binary-Adventure/agent-net/internal/node"
	"github.com/Binary-Adventure/agent-net/internal/sessions"
	"github.com/Binary-Adventure/agent-net/internal/testutil"
	"github.com/Binary-Adventure/agent-net/internal/tools"
	"github.com/Binary-Adventure/agent-net/internal/update"
)

func startPair(t *testing.T) (a, b *node.Node, cfgB *config.Config) {
	t.Helper()
	addrs := testutil.FreeAddrs(t, 4)
	cfgA := &config.Config{
		Name:     "a",
		Listen:   addrs[0],
		LocalAPI: addrs[1],
		DataDir:  t.TempDir(),
		WaitMaxS: 120,
		Peers:    []config.Peer{{Name: "b", Addr: addrs[2]}},
	}
	cfgB = &config.Config{
		Name:     "b",
		Listen:   addrs[2],
		LocalAPI: addrs[3],
		DataDir:  t.TempDir(),
		WaitMaxS: 120,
		Peers:    []config.Peer{{Name: "a", Addr: addrs[0]}},
	}
	return testutil.StartNode(t, cfgA), testutil.StartNode(t, cfgB), cfgB
}

func startTLSPair(t *testing.T) (a, b *node.Node, cfgA, cfgB *config.Config, idA, idB *identity.Identity) {
	t.Helper()
	addrs := testutil.FreeAddrs(t, 4)
	cfgA = &config.Config{
		Name:     "a",
		Listen:   addrs[0],
		LocalAPI: addrs[1],
		DataDir:  t.TempDir(),
		WaitMaxS: 120,
	}
	cfgB = &config.Config{
		Name:     "b",
		Listen:   addrs[2],
		LocalAPI: addrs[3],
		DataDir:  t.TempDir(),
		WaitMaxS: 120,
	}
	idA = testutil.InitIdentity(t, cfgA)
	idB = testutil.InitIdentity(t, cfgB)
	cfgA.Peers = []config.Peer{{Name: "b", ID: idB.ID, Addr: addrs[2]}}
	cfgB.Peers = []config.Peer{{Name: "a", ID: idA.ID, Addr: addrs[0]}}
	return testutil.StartNode(t, cfgA), testutil.StartNode(t, cfgB), cfgA, cfgB, idA, idB
}

func TestTLSComms(t *testing.T) {
	a, b, _, _, idA, idB := startTLSPair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	raw, err := a.Request(ctx, "b", "sys.ping", nil)
	if err != nil {
		t.Fatalf("a->b ping over TLS: %v", err)
	}
	var pong map[string]bool
	if err := json.Unmarshal(raw, &pong); err != nil || !pong["pong"] {
		t.Fatalf("ping body = %s, %v", raw, err)
	}
	if _, err := b.Request(ctx, "a", "sys.ping", nil); err != nil {
		t.Fatalf("b->a ping over TLS: %v", err)
	}

	raw, err = a.Request(ctx, "b", "sys.info", nil)
	if err != nil {
		t.Fatalf("sys.info over TLS: %v", err)
	}
	var info struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatal(err)
	}
	if info.ID != idB.ID || info.Name != "b" {
		t.Fatalf("sys.info = %+v, want id %s name b", info, idB.ID)
	}

	id, thread, err := a.SendMessage(ctx, "b", tools.OutgoingMessage{Kind: "command", Text: "hello tls"})
	if err != nil {
		t.Fatalf("SendMessage over TLS: %v", err)
	}
	msgs, err := b.Inbox().Wait(ctx, inbox.WaitOpts{Mailbox: "default", Timeout: time.Second, Max: 5})
	if err != nil || len(msgs) != 1 {
		t.Fatalf("inbox after TLS message = %v, %v", msgs, err)
	}
	m := msgs[0]
	if m.ID != id || m.Thread != thread || m.From != idA.ID || m.FromName != "a" || m.Text != "hello tls" {
		t.Fatalf("delivered message = %+v (want from %s)", m, idA.ID)
	}
}

func TestTLSRejectsUntrustedClient(t *testing.T) {
	_, b, _, cfgB, _, idB := startTLSPair(t)
	addrs := testutil.FreeAddrs(t, 4)
	cfgC := &config.Config{
		Name:     "c",
		Listen:   addrs[0],
		LocalAPI: addrs[1],
		DataDir:  t.TempDir(),
		WaitMaxS: 120,
	}
	idC := testutil.InitIdentity(t, cfgC)
	cfgC.Peers = []config.Peer{{Name: "b", ID: idB.ID, Addr: cfgB.Listen}}
	c := testutil.StartNode(t, cfgC)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := c.Request(ctx, "b", "sys.ping", nil)
	if err == nil {
		t.Fatalf("untrusted node C pinged B over TLS")
	}
	if errors.Is(err, envelope.ErrTimeout) {
		t.Fatalf("C->B failed with timeout instead of handshake rejection: %v", err)
	}
	if !strings.Contains(err.Error(), "untrusted peer") && !strings.Contains(err.Error(), "tls:") && !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("C->B error = %v, want TLS handshake rejection", err)
	}
	_ = idC
	_ = b
}

func TestTLSPinsExpectedPeerID(t *testing.T) {
	a, _, _, cfgB, _, idB := startTLSPair(t)
	// A-like node D knows B's address but trusts a wrong ID for it.
	other, err := identity.Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	addrs := testutil.FreeAddrs(t, 4)
	cfgD := &config.Config{
		Name:     "d",
		Listen:   addrs[0],
		LocalAPI: addrs[1],
		DataDir:  t.TempDir(),
		WaitMaxS: 120,
	}
	testutil.InitIdentity(t, cfgD)
	cfgD.Peers = []config.Peer{{Name: "b", ID: other.ID, Addr: cfgB.Listen}}
	d := testutil.StartNode(t, cfgD)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = d.Request(ctx, "b", "sys.ping", nil)
	if err == nil || !strings.Contains(err.Error(), "unexpected peer id") {
		t.Fatalf("D->B with wrong pinned ID err = %v, want unexpected peer id", err)
	}
	if _, err := a.Request(ctx, "b", "sys.ping", nil); err != nil {
		t.Fatalf("legit A->B broke: %v", err)
	}
	_ = idB
}

func TestSpoofedFromUnauthorized(t *testing.T) {
	_, b, _, cfgB, idA, idB := startTLSPair(t)
	other, err := identity.Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env := envelope.Envelope{
		V:         1,
		ID:        envelope.NewID(),
		Type:      envelope.TypeRequest,
		From:      other.ID, // claims to be another trusted/known node
		To:        idB.ID,
		Method:    "sys.ping",
		TS:        time.Now().UTC(),
		TimeoutMS: 5000,
	}
	payload, _ := json.Marshal(env)
	tr := &http.Transport{TLSClientConfig: identity.ClientTLS(idA, idB.ID)}
	hc := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	resp, err := hc.Post("https://"+b.Addr()+"/v1/msg", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("raw spoofed request: %v", err)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("spoofed from status = %d, want 403 (body %s)", resp.StatusCode, data)
	}
	var out envelope.Envelope
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("decode spoofed response: %v", err)
	}
	if out.Error == nil || out.Error.Code != envelope.CodeUnauthorized {
		t.Fatalf("spoofed from error = %+v, want unauthorized", out.Error)
	}
	_ = cfgB
}

func TestRequireSignaturesRejectsUnsigned(t *testing.T) {
	addrs := testutil.FreeAddrs(t, 4)
	cfgA := &config.Config{
		Name:     "a",
		Listen:   addrs[0],
		LocalAPI: addrs[1],
		DataDir:  t.TempDir(),
		WaitMaxS: 120,
	}
	cfgB := &config.Config{
		Name:              "b",
		Listen:            addrs[2],
		LocalAPI:          addrs[3],
		DataDir:           t.TempDir(),
		WaitMaxS:          120,
		RequireSignatures: true,
	}
	idA := testutil.InitIdentity(t, cfgA)
	idB := testutil.InitIdentity(t, cfgB)
	cfgA.Peers = []config.Peer{{Name: "b", ID: idB.ID, Addr: addrs[2]}}
	cfgB.Peers = []config.Peer{{Name: "a", ID: idA.ID, Addr: addrs[0]}}
	a := testutil.StartNode(t, cfgA)
	b := testutil.StartNode(t, cfgB)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Terminal nodes with identities sign automatically.
	if _, err := a.Request(ctx, "b", "sys.ping", nil); err != nil {
		t.Fatalf("signed request a->b: %v", err)
	}
	if _, _, err := a.SendMessage(ctx, "b", tools.OutgoingMessage{Text: "signed hello"}); err != nil {
		t.Fatalf("signed SendMessage a->b: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(cfgA.DataDir, "audit.log")); err != nil || !strings.Contains(string(data), `"event":"send"`) {
		t.Fatalf("A audit log = %q, %v; want send event", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(cfgB.DataDir, "audit.log")); err != nil || !strings.Contains(string(data), `"event":"receive"`) {
		t.Fatalf("B audit log = %q, %v; want receive event", data, err)
	}

	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: identity.ClientTLS(idA, idB.ID)}, Timeout: 5 * time.Second}
	post := func(env envelope.Envelope) (int, *envelope.Error) {
		t.Helper()
		payload, err := json.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := hc.Post("https://"+b.Addr()+"/v1/msg", "application/json", bytes.NewReader(payload))
		if err != nil {
			t.Fatalf("raw post to b: %v", err)
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		var out envelope.Envelope
		_ = json.Unmarshal(data, &out)
		return resp.StatusCode, out.Error
	}

	base := envelope.Envelope{
		V:         1,
		ID:        envelope.NewID(),
		Type:      envelope.TypeRequest,
		From:      idA.ID,
		To:        idB.ID,
		Method:    "sys.ping",
		TS:        time.Now().UTC(),
		TimeoutMS: 5000,
	}
	status, envErr := post(base)
	if status != http.StatusForbidden || envErr == nil || envErr.Code != envelope.CodeUnauthorized || envErr.Message != "signature required" {
		t.Fatalf("unsigned status=%d err=%+v, want 403 signature required", status, envErr)
	}

	signed := base
	signed.ID = envelope.NewID()
	if err := identity.SignEnvelope(idA, &signed); err != nil {
		t.Fatal(err)
	}
	signed.Body = json.RawMessage(`{"tampered":true}`)
	status, envErr = post(signed)
	if status != http.StatusForbidden || envErr == nil || envErr.Message != "invalid envelope signature" {
		t.Fatalf("tampered signed status=%d err=%+v, want 403 invalid envelope signature", status, envErr)
	}
}

func TestNonLoopbackNeedsIdentity(t *testing.T) {
	cfg := &config.Config{
		Name:     "a",
		Listen:   "192.168.1.10:7420",
		LocalAPI: "127.0.0.1:7422",
		DataDir:  t.TempDir(),
		Peers:    []config.Peer{{Name: "b", Addr: "127.0.0.1:7420"}},
	}
	_, err := node.New(cfg, nil)
	if err == nil || !strings.Contains(err.Error(), "identity required") {
		t.Fatalf("non-loopback without identity err = %v, want identity required", err)
	}
}

func TestPeerOutsideSubnetRejected(t *testing.T) {
	addrs := testutil.FreeAddrs(t, 2)
	cfg := &config.Config{
		Name:     "a",
		Listen:   addrs[0],
		LocalAPI: addrs[1],
		DataDir:  t.TempDir(),
		WaitMaxS: 120,
	}
	testutil.InitIdentity(t, cfg)
	other, err := identity.Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Peers = []config.Peer{{Name: "far", ID: other.ID, Addr: "10.1.2.3:7420"}}
	_, err = node.New(cfg, nil)
	if err == nil || !strings.Contains(err.Error(), "outside listen subnet") {
		t.Fatalf("outside-subnet peer err = %v, want outside listen subnet", err)
	}
}

func TestPingInfoUnknownMethod(t *testing.T) {
	a, b, _ := startPair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	raw, err := a.Request(ctx, "b", "sys.ping", nil)
	if err != nil {
		t.Fatalf("sys.ping: %v", err)
	}
	var pong map[string]bool
	if err := json.Unmarshal(raw, &pong); err != nil || !pong["pong"] {
		t.Fatalf("sys.ping body = %s, %v; want pong true", raw, err)
	}

	raw, err = a.Request(ctx, "b", "sys.info", nil)
	if err != nil {
		t.Fatalf("sys.info: %v", err)
	}
	var info struct {
		ID      string   `json:"id"`
		Name    string   `json:"name"`
		Version string   `json:"version"`
		Proto   int      `json:"proto"`
		Methods []string `json:"methods"`
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatalf("decode sys.info: %v", err)
	}
	if info.ID != "b" || info.Name != "b" || info.Proto != 1 || info.Version != envelope.Version {
		t.Fatalf("sys.info = %+v", info)
	}
	methods := map[string]bool{}
	for _, m := range info.Methods {
		methods[m] = true
	}
	for _, want := range []string{"sys.ping", "sys.info", "agent.msg"} {
		if !methods[want] {
			t.Errorf("sys.info missing method %q: %v", want, info.Methods)
		}
	}

	_, err = a.Request(ctx, "b", "test.nope", nil)
	if !errors.Is(err, envelope.ErrUnknownMethod) {
		t.Fatalf("unknown method err = %v, want ErrUnknownMethod", err)
	}

	if _, err := b.Inbox().Wait(ctx, inbox.WaitOpts{Mailbox: "default", Timeout: 10 * time.Millisecond}); err != nil {
		t.Fatalf("inbox wait: %v", err)
	}
}

func TestAgentMsgDialogAndLocalAPI(t *testing.T) {
	a, b, cfgB := startPair(t)
	token, err := localapi.LoadToken(cfgB.DataDir)
	if err != nil {
		t.Fatalf("load token: %v", err)
	}
	clientB := localapi.NewClient("http://"+b.LocalAPIAddr(), token)

	type waitResult struct {
		raw json.RawMessage
		err error
	}
	waitCh := make(chan waitResult, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		raw, err := clientB.Call(ctx, "inbox_wait", map[string]any{"timeout_s": 5})
		waitCh <- waitResult{raw, err}
	}()
	// Give the waiter time to register before sending.
	time.Sleep(100 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id, thread, err := a.SendMessage(ctx, "b", tools.OutgoingMessage{
		Kind:    "command",
		Mailbox: "default",
		Text:    "hi from a",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if thread != id {
		t.Fatalf("default thread = %q, want id %q", thread, id)
	}

	var res waitResult
	select {
	case res = <-waitCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("inbox_wait did not wake on message")
	}
	if res.err != nil {
		t.Fatalf("inbox_wait: %v", res.err)
	}
	var msgs []inbox.Message
	if err := json.Unmarshal(res.raw, &msgs); err != nil {
		t.Fatalf("decode inbox_wait: %v (%s)", err, res.raw)
	}
	if len(msgs) != 1 {
		t.Fatalf("inbox_wait returned %d messages, want 1", len(msgs))
	}
	m := msgs[0]
	if m.ID != id || m.Thread != thread || m.Kind != "command" || m.Text != "hi from a" || m.From != "a" || m.FromName != "a" {
		t.Fatalf("message = %+v", m)
	}
	auditData, err := os.ReadFile(filepath.Join(cfgB.DataDir, "audit.log"))
	if err != nil || !strings.Contains(string(auditData), `"event":"receive"`) {
		t.Fatalf("audit log = %q, %v; want receive event", auditData, err)
	}

	raw, err := clientB.Call(ctx, "inbox_ack", map[string]any{"ids": []string{id}})
	if err != nil {
		t.Fatalf("inbox_ack: %v", err)
	}
	var ack struct {
		Acked int `json:"acked"`
	}
	if err := json.Unmarshal(raw, &ack); err != nil || ack.Acked != 1 {
		t.Fatalf("inbox_ack = %s, %v; want acked 1", raw, err)
	}
	left, err := b.Inbox().Wait(ctx, inbox.WaitOpts{Mailbox: "default", Timeout: 20 * time.Millisecond})
	if err != nil || len(left) != 0 {
		t.Fatalf("inbox after ack = %v, %v; want empty", left, err)
	}

	// peers_list goes through sys.info on peer a.
	raw, err = clientB.Call(ctx, "peers_list", nil)
	if err != nil {
		t.Fatalf("peers_list: %v", err)
	}
	var peers []struct {
		Name    string `json:"name"`
		Addr    string `json:"addr"`
		Online  bool   `json:"online"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &peers); err != nil {
		t.Fatalf("decode peers_list: %v", err)
	}
	if len(peers) != 1 || peers[0].Name != "a" || !peers[0].Online || peers[0].Version != envelope.Version {
		t.Fatalf("peers_list = %+v", peers)
	}
}

func TestUpdateStatusTool(t *testing.T) {
	_, b, cfgB := startPair(t)
	token, err := localapi.LoadToken(cfgB.DataDir)
	if err != nil {
		t.Fatalf("load token: %v", err)
	}
	clientB := localapi.NewClient("http://"+b.LocalAPIAddr(), token)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	raw, err := clientB.Call(ctx, "update_status", nil)
	if err != nil {
		t.Fatalf("update_status: %v", err)
	}
	var st update.Status
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("decode update_status: %v (%s)", err, raw)
	}
	if st.Checked || st.Current != envelope.Version || st.Repo != update.DefaultRepo {
		t.Fatalf("update_status before check = %+v, want current %s and unchecked", st, envelope.Version)
	}

	saved := update.Status{
		Checked:         true,
		Current:         "v0.7.1",
		Latest:          "v9.9.9",
		UpdateAvailable: true,
		CheckedAt:       "2026-12-23T00:00:00Z",
		Repo:            update.DefaultRepo,
	}
	data, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(update.StatusPath(cfgB.DataDir), data, 0o600); err != nil {
		t.Fatalf("write status: %v", err)
	}
	raw, err = clientB.Call(ctx, "update_status", nil)
	if err != nil {
		t.Fatalf("update_status after check: %v", err)
	}
	st = update.Status{}
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("decode update_status: %v (%s)", err, raw)
	}
	if !st.Checked || st.Current != "v0.7.1" || st.Latest != "v9.9.9" || !st.UpdateAvailable || st.CheckedAt != saved.CheckedAt {
		t.Fatalf("update_status after check = %+v", st)
	}
}

func TestWakeStatusAndSessionDeleteTools(t *testing.T) {
	_, b, cfgB := startPair(t)
	token, err := localapi.LoadToken(cfgB.DataDir)
	if err != nil {
		t.Fatalf("load token: %v", err)
	}
	clientB := localapi.NewClient("http://"+b.LocalAPIAddr(), token)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	raw, err := clientB.Call(ctx, "wake_status", nil)
	if err != nil {
		t.Fatalf("wake_status: %v", err)
	}
	var st sessions.WakeStatus
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("decode wake_status: %v (%s)", err, raw)
	}
	if st.QueueCap != 64 || st.Mode != "shell" || st.Rules != 0 || st.Busy || st.Processed != 0 || st.Failed != 0 || st.QueueLen < 0 {
		t.Fatalf("wake_status = %+v", st)
	}

	if _, err := clientB.Call(ctx, "session_delete", json.RawMessage(`{"id":"missing"}`)); err == nil {
		t.Fatalf("session_delete unknown id succeeded")
	}
	if _, err := clientB.Call(ctx, "session_delete", json.RawMessage(`{}`)); err == nil {
		t.Fatalf("session_delete without id succeeded")
	}
}

func TestInboxSearchSummaryReceiptsAndGroups(t *testing.T) {
	addrs := testutil.FreeAddrs(t, 4)
	cfgA := &config.Config{
		Name:     "a",
		Listen:   addrs[0],
		LocalAPI: addrs[1],
		DataDir:  t.TempDir(),
		WaitMaxS: 120,
		Peers:    []config.Peer{{Name: "b", Addr: addrs[2]}},
	}
	cfgB := &config.Config{
		Name:     "b",
		Listen:   addrs[2],
		LocalAPI: addrs[3],
		DataDir:  t.TempDir(),
		WaitMaxS: 120,
		Peers:    []config.Peer{{Name: "a", Addr: addrs[0]}},
		Groups:   map[string][]string{"team": {"a", "ghost"}},
	}
	a := testutil.StartNode(t, cfgA)
	b := testutil.StartNode(t, cfgB)
	token, err := localapi.LoadToken(cfgB.DataDir)
	if err != nil {
		t.Fatalf("load token: %v", err)
	}
	clientB := localapi.NewClient("http://"+b.LocalAPIAddr(), token)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	g := b.Groups()
	if len(g["team"]) != 2 || g["team"][0] != "a" || g["team"][1] != "ghost" {
		t.Fatalf("Groups() = %v", g)
	}
	g["team"][0] = "mutated"
	if got := b.Groups()["team"][0]; got != "a" {
		t.Fatalf("Groups() shares memory: got %q, want a", got)
	}

	raw, err := a.Request(ctx, "b", "sys.info", nil)
	if err != nil {
		t.Fatalf("sys.info: %v", err)
	}
	var info struct {
		Features []string `json:"features"`
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatalf("decode sys.info: %v", err)
	}
	feats := map[string]bool{}
	for _, f := range info.Features {
		feats[f] = true
	}
	for _, want := range []string{"inbox_search", "inbox_receipts", "thread_summary", "group_send"} {
		if !feats[want] {
			t.Errorf("sys.info features missing %q: %v", want, info.Features)
		}
	}

	id, thread, err := a.SendMessage(ctx, "b", tools.OutgoingMessage{Thread: "th1", Text: "hello search", Priority: "high"})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if thread != "th1" {
		t.Fatalf("thread = %q, want th1", thread)
	}

	raw, err = clientB.Call(ctx, "inbox_search", map[string]any{"thread": "th1", "query": "SEARCH"})
	if err != nil {
		t.Fatalf("inbox_search: %v", err)
	}
	var found []inbox.Message
	if err := json.Unmarshal(raw, &found); err != nil {
		t.Fatalf("decode inbox_search: %v (%s)", err, raw)
	}
	if len(found) != 1 || found[0].ID != id || found[0].Priority != "high" || found[0].Text != "hello search" {
		t.Fatalf("inbox_search = %+v, want message %s", found, id)
	}
	raw, err = clientB.Call(ctx, "inbox_search", map[string]any{"thread": "none"})
	if err != nil || string(bytes.TrimSpace(raw)) != "[]" {
		t.Fatalf("empty inbox_search = %s, %v; want []", raw, err)
	}

	raw, err = clientB.Call(ctx, "thread_summary", map[string]any{"thread": "th1"})
	if err != nil {
		t.Fatalf("thread_summary: %v", err)
	}
	var sum inbox.ThreadSummary
	if err := json.Unmarshal(raw, &sum); err != nil {
		t.Fatalf("decode thread_summary: %v (%s)", err, raw)
	}
	if sum.Count != 1 || sum.LastID != id || sum.LastText != "hello search" || len(sum.Participants) != 1 || sum.Participants[0] != "a" {
		t.Fatalf("thread_summary = %+v", sum)
	}
	if _, err := clientB.Call(ctx, "thread_summary", map[string]any{}); err == nil {
		t.Fatalf("thread_summary without thread succeeded")
	}

	receipts := func() map[string]inbox.Receipt {
		t.Helper()
		raw, err := clientB.Call(ctx, "inbox_receipts", map[string]any{"ids": []string{id}})
		if err != nil {
			t.Fatalf("inbox_receipts: %v", err)
		}
		var out map[string]inbox.Receipt
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode inbox_receipts: %v (%s)", err, raw)
		}
		return out
	}
	if r := receipts(); len(r) != 1 || r[id].Status != "delivered" || r[id].Mailbox != "default" {
		t.Fatalf("receipts after send = %+v, want delivered", r)
	}
	if _, err := clientB.Call(ctx, "inbox_wait", map[string]any{"thread": "th1", "max": 1, "timeout_s": 1}); err != nil {
		t.Fatalf("inbox_wait: %v", err)
	}
	if r := receipts(); len(r) != 1 || r[id].Status != "leased" {
		t.Fatalf("receipts after wait = %+v, want leased", r)
	}
	if _, err := clientB.Call(ctx, "inbox_ack", map[string]any{"ids": []string{id}}); err != nil {
		t.Fatalf("inbox_ack: %v", err)
	}
	if r := receipts(); len(r) != 1 || r[id].Status != "acked" || r[id].Mailbox != "default" {
		t.Fatalf("receipts after ack = %+v, want acked", r)
	}

	raw, err = clientB.Call(ctx, "group_send", map[string]any{"group": "team", "text": "broadcast", "priority": "low"})
	if err != nil {
		t.Fatalf("group_send: %v", err)
	}
	var gr struct {
		Group string `json:"group"`
		Sent  []struct {
			To     string `json:"to"`
			ID     string `json:"id"`
			Thread string `json:"thread"`
		} `json:"sent"`
		Errors []struct {
			To    string `json:"to"`
			Error string `json:"error"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &gr); err != nil {
		t.Fatalf("decode group_send: %v (%s)", err, raw)
	}
	if gr.Group != "team" || len(gr.Sent) != 1 || gr.Sent[0].To != "a" || gr.Sent[0].ID == "" {
		t.Fatalf("group_send sent = %+v", gr)
	}
	if len(gr.Errors) != 1 || gr.Errors[0].To != "ghost" || gr.Errors[0].Error == "" {
		t.Fatalf("group_send errors = %+v", gr.Errors)
	}
	delivered, err := a.Inbox().List(inbox.ListOpts{Mailbox: "default", Thread: gr.Sent[0].Thread})
	if err != nil || len(delivered) != 1 || delivered[0].Text != "broadcast" || delivered[0].Priority != "low" {
		t.Fatalf("group broadcast on a = %+v, %v", delivered, err)
	}
	if _, err := clientB.Call(ctx, "group_send", map[string]any{"group": "nope", "text": "x"}); err == nil || !strings.Contains(err.Error(), "unknown group") {
		t.Fatalf("group_send unknown group err = %v, want unknown group", err)
	}
	if _, err := clientB.Call(ctx, "msg_send", map[string]any{"to": "a", "text": "x", "priority": "urgent"}); err == nil || !strings.Contains(err.Error(), "invalid priority") {
		t.Fatalf("msg_send invalid priority err = %v, want invalid priority", err)
	}
	if err := a.Emit(ctx, "b", "agent.msg", map[string]any{"text": "x", "priority": "urgent"}); err == nil || !strings.Contains(err.Error(), "invalid priority") {
		t.Fatalf("agent.msg invalid priority err = %v, want invalid priority", err)
	}
}

func TestLocalAPIAuth(t *testing.T) {
	_, b, cfgB := startPair(t)
	url := "http://" + b.LocalAPIAddr() + "/local/v1/call/peers_list"

	// wrong Host with valid-looking request: no token needed to reach Host check
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader("{}"))
	req.Host = "evil.example"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("bad host request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad host status = %d, want 403", resp.StatusCode)
	}

	// right Host, missing token
	req, _ = http.NewRequest(http.MethodPost, url, strings.NewReader("{}"))
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("missing token request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("missing token status = %d, want 403", resp.StatusCode)
	}

	// wrong token
	req, _ = http.NewRequest(http.MethodPost, url, strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer wrong")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("wrong token request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong token status = %d, want 403", resp.StatusCode)
	}

	// unknown tool with valid token -> 404
	token, err := localapi.LoadToken(cfgB.DataDir)
	if err != nil {
		t.Fatalf("token: %v", err)
	}
	req, _ = http.NewRequest(http.MethodPost, "http://"+b.LocalAPIAddr()+"/local/v1/call/nope", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("unknown tool request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown tool status = %d, want 404", resp.StatusCode)
	}
}
func TestTooLarge(t *testing.T) {
	a, _, _ := startPair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := a.Request(ctx, "b", "sys.ping", map[string]string{"x": strings.Repeat("x", envelope.MaxSize+64)})
	if !errors.Is(err, envelope.ErrTooLarge) {
		t.Fatalf("oversize envelope err = %v, want ErrTooLarge", err)
	}
	_, _, err = a.SendMessage(ctx, "b", tools.OutgoingMessage{
		Kind:    "message",
		Mailbox: "default",
		Text:    strings.Repeat("y", 300<<10),
	})
	if !errors.Is(err, envelope.ErrTooLarge) {
		t.Fatalf("oversize agent.msg err = %v, want ErrTooLarge", err)
	}
}

func TestSlowHandlerTimeout(t *testing.T) {
	a, b, _ := startPair(t)
	err := b.Handle("test.slow", func(ctx context.Context, from string, body json.RawMessage) (any, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}

	// Server-side handler timeout: request envelope asks for 60 ms, client waits longer.
	env := envelope.Envelope{
		V:         1,
		ID:        envelope.NewID(),
		Type:      envelope.TypeRequest,
		From:      "a",
		To:        "b",
		Method:    "test.slow",
		TS:        time.Now().UTC(),
		TimeoutMS: 60,
	}
	payload, _ := json.Marshal(env)
	hc := &http.Client{Timeout: 5 * time.Second}
	resp, err := hc.Post("http://"+b.Addr()+"/v1/msg", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("raw slow request: %v", err)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("slow handler HTTP %d, want 504 (body %s)", resp.StatusCode, data)
	}
	var out envelope.Envelope
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("decode slow response: %v", err)
	}
	if out.Error == nil || out.Error.Code != envelope.CodeTimeout {
		t.Fatalf("slow response error = %+v, want timeout", out.Error)
	}

	// Client-side deadline also maps to timeout.
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	_, err = a.Request(ctx, "b", "test.slow", nil)
	if !errors.Is(err, envelope.ErrTimeout) {
		t.Fatalf("client timeout err = %v, want ErrTimeout", err)
	}
}

func TestBusyWhenSemaphoreFull(t *testing.T) {
	a, b, _ := startPair(t)
	release := make(chan struct{})
	entered := make(chan struct{}, 32)
	err := b.Handle("test.block", func(ctx context.Context, from string, body json.RawMessage) (any, error) {
		entered <- struct{}{}
		select {
		case <-release:
			return "ok", nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}

	var wg sync.WaitGroup
	results := make(chan error, 32)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_, err := a.Request(ctx, "b", "test.block", nil)
			results <- err
		}()
	}
	for i := 0; i < 32; i++ {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatalf("only %d handlers entered", i)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_, err = a.Request(ctx, "b", "test.block", nil)
	cancel()
	if !errors.Is(err, envelope.ErrBusy) {
		close(release)
		t.Fatalf("33rd request err = %v, want ErrBusy", err)
	}

	close(release)
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Errorf("blocked request failed: %v", err)
		}
	}
}

func TestRequestProgressAndCancel(t *testing.T) {
	a, b, _ := startPair(t)
	canceled := make(chan struct{}, 2)
	err := b.Handle("test.work", func(ctx context.Context, from string, body json.RawMessage) (any, error) {
		if err := b.ReportProgress(ctx, map[string]any{"step": 1}); err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			canceled <- struct{}{}
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
			return map[string]any{"ok": true}, nil
		}
	})
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}

	// Progress callback receives the handler's ReportProgress payload.
	ctx, cancel := context.WithCancel(context.Background())
	progress := make(chan json.RawMessage, 1)
	result := make(chan error, 1)
	go func() {
		_, err := a.RequestWithProgress(ctx, "b", "test.work", nil, func(raw json.RawMessage) {
			select {
			case progress <- append(json.RawMessage(nil), raw...):
			default:
			}
		})
		result <- err
	}()
	select {
	case raw := <-progress:
		var p map[string]any
		if err := json.Unmarshal(raw, &p); err != nil || p["step"] != float64(1) {
			t.Fatalf("progress = %s, %v; want step 1", raw, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no progress callback received")
	}
	cancel()
	select {
	case <-result:
	case <-time.After(3 * time.Second):
		t.Fatal("first request did not return after cancel")
	}
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("b handler did not observe cancel on first request")
	}

	// Canceling the caller's context cancels the remote handler too.
	ctx2, cancel2 := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := a.RequestWithProgress(ctx2, "b", "test.work", nil, nil)
		errCh <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel2()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("canceled request returned nil error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("canceled request did not return")
	}
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("b handler did not observe ctx.Done after cancel")
	}
}
