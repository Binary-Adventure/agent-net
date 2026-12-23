package relay

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Binary-Adventure/agent-net/internal/config"
	"github.com/Binary-Adventure/agent-net/internal/envelope"
	"github.com/Binary-Adventure/agent-net/internal/identity"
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
	if nodes, ok := out["nodes"].([]any); !ok || len(nodes) != 2 {
		t.Fatalf("poll B nodes = %v", out["nodes"])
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

func TestInviteEncodeParse(t *testing.T) {
	inv := Invite{V: 1, RelayURL: "https://192.0.2.10:8443", RelayID: nodeA, NetworkToken: "secret-token", Name: "friends"}
	code, err := EncodeInvite(inv)
	if err != nil {
		t.Fatalf("EncodeInvite: %v", err)
	}
	if !strings.HasPrefix(code, "agentnet://join/") {
		t.Fatalf("invite code prefix = %q", code)
	}
	got, err := ParseInvite(code)
	if err != nil {
		t.Fatalf("ParseInvite: %v", err)
	}
	if got != inv {
		t.Fatalf("parsed invite = %+v, want %+v", got, inv)
	}
	if _, err := ParseInvite("invite:" + code); err != nil {
		t.Fatalf("ParseInvite prefixed: %v", err)
	}
	for _, bad := range []string{"", "garbage", "agentnet://join/!!!", "agentnet://join/eyJ2IjoyfQ"} {
		if _, err := ParseInvite(bad); err == nil {
			t.Errorf("ParseInvite(%q) succeeded, want error", bad)
		}
	}
	badInv := inv
	badInv.NetworkToken = ""
	if _, err := EncodeInvite(badInv); err == nil {
		t.Fatalf("EncodeInvite accepted empty token")
	}
	badInv = inv
	badInv.RelayURL = "http://relay:8443"
	if _, err := EncodeInvite(badInv); err == nil {
		t.Fatalf("EncodeInvite accepted http relay url")
	}
}

func TestBlobUploadResumeDownloadQuotaCleanup(t *testing.T) {
	srv := newTestServer(t, func(c *Config) {
		c.MaxBlobBytes = 100
		c.MaxBlobStorageBytes = 150
		c.BlobTTLHours = 1
	})
	c := newClient(t, srv, srv.ID())
	base := "https://" + srv.Addr()
	tid := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1"
	content := bytes.Repeat([]byte("0123456789"), 4) // 40 bytes

	putReq := func(tid string, offset int64, body []byte, fullLen int64) (*http.Response, error) {
		req, err := http.NewRequest(http.MethodPut, base+"/v1/relay/blob/"+tid, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.ContentLength = fullLen
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("X-Offset", strconv.FormatInt(offset, 10))
		return c.Do(req)
	}
	// Wrong token.
	req, _ := http.NewRequest(http.MethodPut, base+"/v1/relay/blob/"+tid, bytes.NewReader(content))
	req.ContentLength = int64(len(content))
	resp, err := c.Do(req)
	if err == nil {
		if resp.StatusCode != 401 {
			t.Fatalf("blob PUT without token status = %d, want 401", resp.StatusCode)
		}
		resp.Body.Close()
	}

	// Truncated upload keeps partial for resume (raw TLS request cut mid-body).
	conn, err := tls.Dial("tcp", srv.Addr(), PinnedTLSConfig(srv.ID()))
	if err != nil {
		t.Fatalf("raw TLS dial: %v", err)
	}
	head := fmt.Sprintf("PUT /v1/relay/blob/%s HTTP/1.1\r\nHost: relay\r\nAuthorization: Bearer test-token\r\nX-Offset: 0\r\nContent-Length: %d\r\n\r\n", tid, len(content))
	if _, err := conn.Write([]byte(head)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(content[:20]); err != nil {
		t.Fatal(err)
	}
	conn.Close()
	partPath := filepath.Join(srv.blobs, tid+".part")
	deadline := time.Now().Add(2 * time.Second)
	for {
		info, statErr := os.Stat(partPath)
		if statErr == nil && info.Size() == 20 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("partial blob not persisted with 20 bytes: %v", statErr)
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Offset 0 on existing partial returns 409 with X-Offset 20.
	resp, err = putReq(tid, 0, content, int64(len(content)))
	if err != nil {
		t.Fatalf("conflict PUT: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 409 || resp.Header.Get("X-Offset") != "20" {
		t.Fatalf("conflict PUT status=%d X-Offset=%q, want 409 with 20", resp.StatusCode, resp.Header.Get("X-Offset"))
	}
	// Resume from 20.
	resp, err = putReq(tid, 20, content[20:], int64(len(content)-20))
	if err != nil {
		t.Fatalf("resume PUT: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("resume PUT status = %d", resp.StatusCode)
	}
	// Download full and from offset.
	req, _ = http.NewRequest(http.MethodGet, base+"/v1/relay/blob/"+tid, nil)
	req.Header.Set("Authorization", "Bearer test-token")
	resp, err = c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !bytes.Equal(got, content) {
		t.Fatalf("GET blob = %d %q", resp.StatusCode, got)
	}
	req, _ = http.NewRequest(http.MethodGet, base+"/v1/relay/blob/"+tid, nil)
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("X-Offset", "15")
	resp, err = c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !bytes.Equal(got, content[15:]) {
		t.Fatalf("GET blob offset = %d %q", resp.StatusCode, got)
	}

	// Oversize per blob.
	bigTid := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa2"
	resp, err = putReq(bigTid, 0, bytes.Repeat([]byte("x"), 101), 101)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 413 {
		t.Fatalf("oversize blob status = %d, want 413", resp.StatusCode)
	}
	// Fill storage quota: tid 40 + second 100 = 140 <= 150; third 20 exceeds.
	secondTid := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa3"
	resp, err = putReq(secondTid, 0, bytes.Repeat([]byte("y"), 100), 100)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("second blob status = %d", resp.StatusCode)
	}
	thirdTid := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa4"
	resp, err = putReq(thirdTid, 0, bytes.Repeat([]byte("z"), 20), 20)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 429 {
		t.Fatalf("quota blob status = %d, want 429", resp.StatusCode)
	}
	// Delete frees quota and GET returns 404.
	req, _ = http.NewRequest(http.MethodDelete, base+"/v1/relay/blob/"+secondTid, nil)
	req.Header.Set("Authorization", "Bearer test-token")
	resp, err = c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("delete blob status = %d", resp.StatusCode)
	}
	req, _ = http.NewRequest(http.MethodGet, base+"/v1/relay/blob/"+secondTid, nil)
	req.Header.Set("Authorization", "Bearer test-token")
	resp, err = c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("GET deleted blob status = %d, want 404", resp.StatusCode)
	}
	// TTL cleanup removes remaining blobs.
	srv.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	srv.cleanupExpired()
	req, _ = http.NewRequest(http.MethodGet, base+"/v1/relay/blob/"+tid, nil)
	req.Header.Set("Authorization", "Bearer test-token")
	resp, err = c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("GET expired blob status = %d, want 404", resp.StatusCode)
	}
}
func TestGzipResponses(t *testing.T) {
	srv := newTestServer(t, nil)
	base := "https://" + srv.Addr()
	raw := &http.Client{
		Transport: &http.Transport{TLSClientConfig: PinnedTLSConfig(srv.ID()), DisableCompression: true},
		Timeout:   10 * time.Second,
	}

	// JSON endpoint compressed when Accept-Encoding: gzip is sent.
	req, _ := http.NewRequest(http.MethodGet, base+"/v1/relay/info", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := raw.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("info Content-Encoding = %q, want gzip", resp.Header.Get("Content-Encoding"))
	}
	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	var info map[string]any
	if err := json.NewDecoder(zr).Decode(&info); err != nil {
		t.Fatalf("decode gzip info: %v", err)
	}
	zr.Close()
	if info["relay_id"] != srv.ID() {
		t.Fatalf("info = %v", info)
	}

	// Normal Go client (auto gzip) can call info and poll.
	c := newClient(t, srv, srv.ID())
	if status, out := doReq(t, c, "GET", base+"/v1/relay/info", "", "", nil); status != 200 || out["relay_id"] != srv.ID() {
		t.Fatalf("auto gzip info = %d %v", status, out)
	}
	if status, _ := doReq(t, c, "POST", base+"/v1/relay/join", "test-token", "", map[string]string{"id": nodeA, "name": "alpha"}); status != 200 {
		t.Fatalf("join status = %d", status)
	}
	if status, out := doReq(t, c, "GET", base+"/v1/relay/poll?node="+nodeA+"&wait=0", "test-token", "", nil); status != 200 || out["messages"] == nil {
		t.Fatalf("auto gzip poll = %d %v", status, out)
	}

	// Blob endpoints are not compressed.
	tid := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1"
	content := []byte("plain blob bytes")
	putReq, _ := http.NewRequest(http.MethodPut, base+"/v1/relay/blob/"+tid, bytes.NewReader(content))
	putReq.Header.Set("Authorization", "Bearer test-token")
	putReq.Header.Set("X-Offset", "0")
	putReq.Header.Set("Accept-Encoding", "gzip")
	putResp, err := raw.Do(putReq)
	if err != nil {
		t.Fatal(err)
	}
	putResp.Body.Close()
	if putResp.StatusCode != 200 || putResp.Header.Get("Content-Encoding") == "gzip" {
		t.Fatalf("blob PUT status=%d Content-Encoding=%q", putResp.StatusCode, putResp.Header.Get("Content-Encoding"))
	}
	getReq, _ := http.NewRequest(http.MethodGet, base+"/v1/relay/blob/"+tid, nil)
	getReq.Header.Set("Authorization", "Bearer test-token")
	getReq.Header.Set("Accept-Encoding", "gzip")
	getResp, err := raw.Do(getReq)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(getResp.Body)
	getResp.Body.Close()
	if getResp.StatusCode != 200 || getResp.Header.Get("Content-Encoding") == "gzip" || !bytes.Equal(got, content) {
		t.Fatalf("blob GET status=%d Content-Encoding=%q body=%q", getResp.StatusCode, getResp.Header.Get("Content-Encoding"), got)
	}
}

func TestRelayHTTP2(t *testing.T) {
	srv := newTestServer(t, nil)
	base := "https://" + srv.Addr()
	tr := &http.Transport{TLSClientConfig: PinnedTLSConfig(srv.ID()), ForceAttemptHTTP2: true}
	c := &http.Client{Transport: tr, Timeout: 10 * time.Second}
	resp, err := c.Get(base + "/v1/relay/info")
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.ProtoMajor != 2 {
		t.Fatalf("proto = %s, want HTTP/2", resp.Proto)
	}

	// The relay client works over the negotiated HTTP/2 connection.
	nc, err := NewClient(&config.NetworkConfig{RelayURL: base, RelayID: srv.ID(), NetworkToken: "test-token"}, nodeA)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	info, err := nc.Info(ctx)
	if err != nil || info.RelayID != srv.ID() {
		t.Fatalf("Info = %+v, %v", info, err)
	}
	if _, err := nc.Join(ctx, "alpha"); err != nil {
		t.Fatalf("Join: %v", err)
	}
	if _, _, err := nc.Poll(ctx, 0); err != nil {
		t.Fatalf("Poll: %v", err)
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

func TestRelayPreviousTokenRotation(t *testing.T) {
	srv := newTestServer(t, func(c *Config) {
		c.PreviousTokens = []string{"old-token"}
	})
	c := newClient(t, srv, srv.ID())
	base := "https://" + srv.Addr()

	if status, out := doReq(t, c, "POST", base+"/v1/relay/join", "old-token", "", map[string]string{"id": nodeA, "name": "alpha"}); status != 200 {
		t.Fatalf("join with previous token = %d %v, want 200", status, out)
	}
	if status, out := doReq(t, c, "GET", base+"/v1/relay/nodes", "old-token", "", nil); status != 200 {
		t.Fatalf("nodes with previous token = %d %v, want 200", status, out)
	}
	if status, _ := doReq(t, c, "GET", base+"/v1/relay/nodes", "test-token", "", nil); status != 200 {
		t.Fatalf("nodes with current token = %d, want 200", status)
	}
	if status, _ := doReq(t, c, "GET", base+"/v1/relay/nodes", "wrong-token", "", nil); status != 401 {
		t.Fatalf("nodes with wrong token = %d, want 401", status)
	}

	badCfg := &Config{Listen: "127.0.0.1:0", DataDir: t.TempDir(), NetworkToken: "tok", PreviousTokens: []string{"  "}}
	if _, err := NewServer(badCfg, nil); err == nil {
		t.Fatalf("NewServer accepted blank previous token")
	}
}

func TestRelayOneTimeInvite(t *testing.T) {
	var dir string
	srv := newTestServer(t, func(c *Config) { dir = c.DataDir })
	netCfg := func() *config.NetworkConfig {
		return &config.NetworkConfig{RelayURL: "https://" + srv.Addr(), RelayID: srv.ID(), NetworkToken: "test-token"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	invID := NewInviteID()
	if err := RegisterInvite(dir, invID, time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatalf("RegisterInvite: %v", err)
	}
	ncA, err := NewClient(netCfg(), nodeA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ncA.Join(ctx, "alpha", invID); err != nil {
		t.Fatalf("Join with one-time invite: %v", err)
	}
	ncB, err := NewClient(netCfg(), nodeB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ncB.Join(ctx, "beta", invID); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Fatalf("second Join with same invite = %v, want already used", err)
	}
	if _, err := ncB.Join(ctx, "beta", NewInviteID()); err == nil || !strings.Contains(err.Error(), "invalid invite") {
		t.Fatalf("Join with unknown invite = %v, want invalid invite", err)
	}
	expiredID := NewInviteID()
	if err := RegisterInvite(dir, expiredID, time.Now().Add(-time.Hour).Unix()); err != nil {
		t.Fatalf("RegisterInvite expired: %v", err)
	}
	if _, err := ncB.Join(ctx, "beta", expiredID); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("Join with expired invite = %v, want expired", err)
	}
	if _, err := ncB.Join(ctx, "beta"); err != nil {
		t.Fatalf("Join without invite after failures: %v", err)
	}
}

func TestRelayRequireSignatures(t *testing.T) {
	srv := newTestServer(t, func(c *Config) { c.RequireSignatures = true })
	c := newClient(t, srv, srv.ID())
	base := "https://" + srv.Addr()

	idA, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	idB, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []struct{ id, name string }{{idA.ID, "alpha"}, {idB.ID, "beta"}} {
		if status, out := doReq(t, c, "POST", base+"/v1/relay/join", "test-token", "", map[string]string{"id": n.id, "name": n.name}); status != 200 {
			t.Fatalf("join %s = %d %v", n.id, status, out)
		}
	}

	unsigned := makeEnvelope(idA.ID, idB.ID, envID)
	status, out := doReq(t, c, "POST", base+"/v1/relay/send", "test-token", idA.ID, unsigned)
	if status != 403 {
		t.Fatalf("unsigned send status = %d %v, want 403", status, out)
	}
	errObj, _ := out["error"].(map[string]any)
	if errObj["code"] != "unauthorized" || errObj["message"] != "signature required" {
		t.Fatalf("unsigned send error = %v", out["error"])
	}

	env := envelope.Envelope{
		V:      1,
		ID:     "11111111111111111111111111111111",
		Type:   envelope.TypeEvent,
		From:   idA.ID,
		To:     idB.ID,
		Method: "agent.msg",
		TS:     time.Now().UTC(),
		Body:   json.RawMessage(`{"text":"hi"}`),
	}
	if err := identity.SignEnvelope(idA, &env); err != nil {
		t.Fatal(err)
	}
	signed, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	if status, out := doReq(t, c, "POST", base+"/v1/relay/send", "test-token", idA.ID, signed); status != 200 || out["queued"] != float64(1) {
		t.Fatalf("signed send = %d %v, want 200 queued 1", status, out)
	}

	tampered := env
	tampered.Body = json.RawMessage(`{"text":"changed"}`)
	rawTampered, _ := json.Marshal(tampered)
	status, out = doReq(t, c, "POST", base+"/v1/relay/send", "test-token", idA.ID, rawTampered)
	if status != 403 {
		t.Fatalf("tampered signed send status = %d %v, want 403", status, out)
	}
	errObj, _ = out["error"].(map[string]any)
	if errObj["message"] != "invalid envelope signature" {
		t.Fatalf("tampered send error = %v", out["error"])
	}
}

func writeFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o600)
}
