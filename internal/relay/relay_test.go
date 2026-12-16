package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

const (
	nodeA = "aaaaaaaaaaaaaaaaaaaaaaaaaa"
	nodeB = "bbbbbbbbbbbbbbbbbbbbbbbbbb"
	nodeC = "cccccccccccccccccccccccccc"
	envID = "0123456789abcdef0123456789abcdef"
)

func newTestServer(t *testing.T, mutate func(*Config)) *Server {
	t.Helper()
	cfg := &Config{
		Listen:          "127.0.0.1:0",
		DataDir:         t.TempDir(),
		NetworkToken:    "test-token",
		MessageTTLHours: 1,
	}
	if mutate != nil {
		mutate(cfg)
	}
	srv, err := NewServer(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(srv.Close)
	return srv
}

func newClient(t *testing.T, srv *Server, relayID string) *http.Client {
	t.Helper()
	tr := &http.Transport{TLSClientConfig: PinnedTLSConfig(relayID)}
	return &http.Client{Transport: tr, Timeout: 10 * time.Second}
}

func doReq(t *testing.T, c *http.Client, method, url, token, node string, body any) (int, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		switch b := body.(type) {
		case string:
			rdr = strings.NewReader(b)
		case []byte:
			rdr = bytes.NewReader(b)
		default:
			data, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			rdr = bytes.NewReader(data)
		}
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if node != "" {
		req.Header.Set("X-Agentnet-Node", node)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if len(data) > 0 {
		_ = json.Unmarshal(data, &out)
	}
	return resp.StatusCode, out
}

func makeEnvelope(from, to, id string) map[string]any {
	return map[string]any{
		"v": 1, "id": id, "type": "event", "from": from, "to": to,
		"method": "agent.msg", "ts": time.Now().UTC().Format(time.RFC3339),
		"body": map[string]any{"text": "hello " + to},
	}
}

func TestJoinSendPollAckBroadcast(t *testing.T) {
	srv := newTestServer(t, nil)
	c := newClient(t, srv, srv.ID())
	base := "https://" + srv.Addr()

	status, info := doReq(t, c, "GET", base+"/v1/relay/info", "", "", nil)
	if status != 200 || info["relay_id"] != srv.ID() {
		t.Fatalf("info = %d %v", status, info)
	}
	if status, _ := doReq(t, c, "POST", base+"/v1/relay/join", "wrong", "", map[string]string{"id": nodeA, "name": "A"}); status != 401 {
		t.Fatalf("wrong token status = %d, want 401", status)
	}
	if status, _ := doReq(t, c, "POST", base+"/v1/relay/join", "test-token", "", map[string]string{"id": "bad", "name": "A"}); status != 400 {
		t.Fatalf("bad node id status = %d, want 400", status)
	}
	for _, n := range []struct{ id, name string }{{nodeA, "alpha"}, {nodeB, "beta"}} {
		if status, out := doReq(t, c, "POST", base+"/v1/relay/join", "test-token", "", map[string]string{"id": n.id, "name": n.name}); status != 200 {
			t.Fatalf("join %s = %d %v", n.id, status, out)
		}
	}

	// Send from A to B; poll B gets it; ack removes it.
	if status, out := doReq(t, c, "POST", base+"/v1/relay/send", "test-token", nodeA, makeEnvelope(nodeA, nodeB, envID)); status != 200 || out["queued"] != float64(1) {
		t.Fatalf("send = %d %v", status, out)
	}
	// Duplicate id is not queued again.
	if status, out := doReq(t, c, "POST", base+"/v1/relay/send", "test-token", nodeA, makeEnvelope(nodeA, nodeB, envID)); status != 200 || out["duplicate"] != true {
		t.Fatalf("duplicate send = %d %v", status, out)
	}
	// A sees nothing; B long-poll gets message immediately.
	if status, out := doReq(t, c, "GET", base+"/v1/relay/poll?node="+nodeA+"&wait=0", "test-token", "", nil); status != 200 || len(out["messages"].([]any)) != 0 {
		t.Fatalf("poll A = %d %v", status, out)
	}
	status, out := doReq(t, c, "GET", base+"/v1/relay/poll?node="+nodeB+"&wait=2", "test-token", "", nil)
	if status != 200 {
		t.Fatalf("poll B status = %d", status)
	}
	msgs := out["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("poll B messages = %v", msgs)
	}
	got, _ := msgs[0].(map[string]any)
	if got["id"] != envID || got["from"] != nodeA || got["to"] != nodeB || got["method"] != "agent.msg" {
		t.Fatalf("polled envelope = %v", got)
	}
	// Unacked message is redelivered.
	if status, out := doReq(t, c, "GET", base+"/v1/relay/poll?node="+nodeB+"&wait=0", "test-token", "", nil); status != 200 || len(out["messages"].([]any)) != 1 {
		t.Fatalf("poll B before ack = %d %v", status, out)
	}
	if status, out := doReq(t, c, "POST", base+"/v1/relay/ack", "test-token", "", map[string]any{"node": nodeB, "ids": []string{envID}}); status != 200 || out["acked"] != float64(1) {
		t.Fatalf("ack = %d %v", status, out)
	}
	if status, out := doReq(t, c, "GET", base+"/v1/relay/poll?node="+nodeB+"&wait=0", "test-token", "", nil); status != 200 || len(out["messages"].([]any)) != 0 {
		t.Fatalf("poll B after ack = %d %v", status, out)
	}

	// Broadcast reaches all joined nodes except sender.
	if status, out := doReq(t, c, "POST", base+"/v1/relay/join", "test-token", "", map[string]string{"id": nodeC, "name": "gamma"}); status != 200 {
		t.Fatalf("join C = %d %v", status, out)
	}
	if status, out := doReq(t, c, "POST", base+"/v1/relay/send", "test-token", nodeA, makeEnvelope(nodeA, "*", "fedcba9876543210fedcba9876543210")); status != 200 || out["queued"] != float64(2) {
		t.Fatalf("broadcast send = %d %v", status, out)
	}
	for _, n := range []string{nodeB, nodeC} {
		status, out := doReq(t, c, "GET", base+"/v1/relay/poll?node="+n+"&wait=0", "test-token", "", nil)
		if status != 200 || len(out["messages"].([]any)) != 1 {
			t.Fatalf("poll %s after broadcast = %d %v", n, status, out)
		}
	}
	if status, out := doReq(t, c, "GET", base+"/v1/relay/poll?node="+nodeA+"&wait=0", "test-token", "", nil); status != 200 || len(out["messages"].([]any)) != 0 {
		t.Fatalf("poll A after broadcast = %d %v", status, out)
	}
	status, nodesOut := doReq(t, c, "GET", base+"/v1/relay/nodes", "test-token", "", nil)
	if status != 200 {
		t.Fatalf("nodes status = %d", status)
	}
	if list, ok := nodesOut["nodes"].([]any); !ok || len(list) != 3 {
		t.Fatalf("nodes = %v", nodesOut)
	}
}

func TestRelayAuthLimitsAndTTL(t *testing.T) {
	srv := newTestServer(t, func(c *Config) {
		c.MaxEnvelopesPerNode = 2
		c.MaxEnvelopeBytes = 512
		c.MessageTTLHours = 1
	})
	c := newClient(t, srv, srv.ID())
	base := "https://" + srv.Addr()
	doReq(t, c, "POST", base+"/v1/relay/join", "test-token", "", map[string]string{"id": nodeA, "name": "alpha"})
	doReq(t, c, "POST", base+"/v1/relay/join", "test-token", "", map[string]string{"id": nodeB, "name": "beta"})

	// Wrong auth on send/poll/nodes/ack.
	if status, _ := doReq(t, c, "POST", base+"/v1/relay/send", "bad", nodeA, makeEnvelope(nodeA, nodeB, envID)); status != 401 {
		t.Fatalf("send wrong token status = %d", status)
	}
	if status, _ := doReq(t, c, "GET", base+"/v1/relay/poll?node="+nodeB, "bad", "", nil); status != 401 {
		t.Fatalf("poll wrong token status = %d", status)
	}
	if status, _ := doReq(t, c, "GET", base+"/v1/relay/poll?node="+nodeC, "test-token", "", nil); status != 400 {
		t.Fatalf("poll unjoined node status = %d, want 400", status)
	}
	// From header mismatch.
	if status, _ := doReq(t, c, "POST", base+"/v1/relay/send", "test-token", nodeB, makeEnvelope(nodeA, nodeB, envID)); status != 400 {
		t.Fatalf("from mismatch status = %d, want 400", status)
	}
	// Oversize envelope.
	big := makeEnvelope(nodeA, nodeB, envID)
	big["body"] = map[string]string{"x": strings.Repeat("x", 400)}
	if status, _ := doReq(t, c, "POST", base+"/v1/relay/send", "test-token", nodeA, big); status != 413 {
		t.Fatalf("oversize status = %d, want 413", status)
	}
	// Quota: 2 envelopes allowed, third gets 429.
	ids := []string{
		"11111111111111111111111111111111",
		"22222222222222222222222222222222",
		"33333333333333333333333333333333",
	}
	for i := 0; i < 2; i++ {
		if status, out := doReq(t, c, "POST", base+"/v1/relay/send", "test-token", nodeA, makeEnvelope(nodeA, nodeB, ids[i])); status != 200 {
			t.Fatalf("send %d = %d %v", i, status, out)
		}
	}
	if status, out := doReq(t, c, "POST", base+"/v1/relay/send", "test-token", nodeA, makeEnvelope(nodeA, nodeB, ids[2])); status != 429 {
		t.Fatalf("quota send = %d %v, want 429", status, out)
	}
	// Advance clock past TTL; cleanup frees the queue and poll returns empty.
	srv.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	srv.cleanupExpired()
	if status, out := doReq(t, c, "GET", base+"/v1/relay/poll?node="+nodeB+"&wait=0", "test-token", "", nil); status != 200 || len(out["messages"].([]any)) != 0 {
		t.Fatalf("poll after TTL = %d %v", status, out)
	}
	if status, out := doReq(t, c, "POST", base+"/v1/relay/send", "test-token", nodeA, makeEnvelope(nodeA, nodeB, ids[2])); status != 200 {
		t.Fatalf("send after cleanup = %d %v", status, out)
	}
}

func TestPinnedTLSNeedsRelayID(t *testing.T) {
	srv := newTestServer(t, nil)
	tr := &http.Transport{TLSClientConfig: PinnedTLSConfig(nodeA)}
	c := &http.Client{Transport: tr, Timeout: 3 * time.Second}
	_, err := c.Get("https://" + srv.Addr() + "/v1/relay/info")
	if err == nil {
		t.Fatalf("client with wrong pinned relay id connected")
	}
	if !strings.Contains(err.Error(), "relay id mismatch") {
		t.Fatalf("wrong pin err = %v, want relay id mismatch", err)
	}
}

func TestLoadConfigDefaultsAndValidation(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/relay.json"
	if err := writeFile(path, `{"network_token":"tok"}`); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if c.Listen != "0.0.0.0:8443" || c.DataDir != "relay-data" || c.MessageTTLHours != 168 || c.MaxEnvelopesPerNode != 500 || c.MaxEnvelopeBytes != 1<<20 || c.PollWaitMaxS != 25 {
		t.Fatalf("defaults = %+v", c)
	}
	if err := writeFile(dir+"/bad.json", `{"listen":"bad"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(dir + "/bad.json"); err == nil {
		t.Fatalf("LoadConfig accepted invalid relay config")
	}
}

func writeFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o600)
}
