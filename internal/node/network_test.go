package node_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Binary-Adventure/agent-net/internal/config"
	"github.com/Binary-Adventure/agent-net/internal/inbox"
	"github.com/Binary-Adventure/agent-net/internal/node"
	"github.com/Binary-Adventure/agent-net/internal/relay"
	"github.com/Binary-Adventure/agent-net/internal/testutil"
	"github.com/Binary-Adventure/agent-net/internal/tools"
)

func startRelayForTest(t *testing.T, token string) *relay.Server {
	t.Helper()
	cfg := &relay.Config{
		Listen:              "127.0.0.1:0",
		DataDir:             t.TempDir(),
		NetworkToken:        token,
		MessageTTLHours:     1,
		MaxEnvelopesPerNode: 100,
		MaxEnvelopeBytes:    1 << 20,
		PollWaitMaxS:        2,
	}
	srv, err := relay.NewServer(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("relay.NewServer: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("relay.Start: %v", err)
	}
	t.Cleanup(srv.Close)
	return srv
}

func startNetworkNode(t *testing.T, name string, srv *relay.Server, token string) (*node.Node, *config.Config) {
	t.Helper()
	addrs := testutil.FreeAddrs(t, 2)
	root := t.TempDir()
	share := filepath.Join(root, "share")
	if err := os.MkdirAll(share, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Name:        name,
		Listen:      addrs[0],
		LocalAPI:    addrs[1],
		DataDir:     filepath.Join(root, "data"),
		WaitMaxS:    120,
		IncomingDir: filepath.Join(root, "incoming"),
		ShareRoots:  []string{share},
		Network: &config.NetworkConfig{
			RelayURL:     "https://" + srv.Addr(),
			RelayID:      srv.ID(),
			NetworkToken: token,
			PollWaitS:    1,
		},
	}
	testutil.InitIdentity(t, cfg)
	return testutil.StartNode(t, cfg), cfg
}

func waitForResolve(t *testing.T, n *node.Node, name string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if p, ok := n.Resolve(name); ok && p.Addr == "" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("node %s did not learn network peer %q; peers=%+v", n.ID(), name, n.Peers())
}

func TestNetworkMessageRequestAndSessionsOverRelay(t *testing.T) {
	srv := startRelayForTest(t, "net-token")
	a, _ := startNetworkNode(t, "alpha", srv, "net-token")
	b, _ := startNetworkNode(t, "beta", srv, "net-token")
	waitForResolve(t, a, "beta")
	waitForResolve(t, b, "alpha")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Event from A to B over relay, then reply B to A.
	id, thread, err := a.SendMessage(ctx, "beta", tools.OutgoingMessage{Kind: "command", Text: "via relay"})
	if err != nil {
		t.Fatalf("SendMessage A->B via relay: %v", err)
	}
	msgs, err := b.Inbox().Wait(ctx, inbox.WaitOpts{Mailbox: "default", Max: 5, Timeout: 3 * time.Second})
	if err != nil || len(msgs) != 1 {
		t.Fatalf("B inbox after relay msg = %+v, %v", msgs, err)
	}
	if msgs[0].ID != id || msgs[0].Thread != thread || msgs[0].Text != "via relay" || msgs[0].From != a.ID() || msgs[0].FromName != "alpha" {
		t.Fatalf("relayed inbox message = %+v (want from %s)", msgs[0], a.ID())
	}
	if _, err := b.Inbox().Ack([]string{msgs[0].ID}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.SendMessage(ctx, "alpha", tools.OutgoingMessage{Kind: "reply", Thread: thread, ReplyTo: id, Text: "ack from beta"}); err != nil {
		t.Fatalf("SendMessage B->A via relay: %v", err)
	}
	msgs, err = a.Inbox().Wait(ctx, inbox.WaitOpts{Mailbox: "default", Max: 5, Timeout: 3 * time.Second})
	if err != nil || len(msgs) != 1 || msgs[0].Text != "ack from beta" || msgs[0].FromName != "beta" {
		t.Fatalf("A inbox after relay reply = %+v, %v", msgs, err)
	}

	// Synchronous request over relay.
	raw, err := a.Request(ctx, "beta", "sys.info", nil)
	if err != nil {
		t.Fatalf("Request sys.info via relay: %v", err)
	}
	if !strings.Contains(string(raw), `"id":"`+b.ID()) && !strings.Contains(string(raw), `"id": "`+b.ID()) {
		t.Fatalf("sys.info over relay = %s, want id %s", raw, b.ID())
	}
	lists, err := a.SessionsList(ctx, "beta")
	if err != nil {
		t.Fatalf("SessionsList via relay: %v", err)
	}
	if len(lists) != 1 || lists[0].Peer != "beta" || lists[0].Error != "" || len(lists[0].Sessions) != 0 {
		t.Fatalf("SessionsList via relay = %+v", lists)
	}
	peers := a.Peers()
	found := false
	for _, p := range peers {
		if p.Name == "beta" && p.ID == b.ID() && p.Addr == "" {
			found = true
		}
	}
	if !found {
		t.Fatalf("Peers() = %+v, want network peer beta with empty addr", peers)
	}
}

func TestNetworkOfflineSpoolDeliveredOnReconnect(t *testing.T) {
	srv := startRelayForTest(t, "net-token")
	a, _ := startNetworkNode(t, "alpha", srv, "net-token")
	b1, cfgB := startNetworkNode(t, "beta", srv, "net-token")
	waitForResolve(t, a, "beta")
	bID := b1.ID()
	b1.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, _, err := a.SendMessage(ctx, "beta", tools.OutgoingMessage{Kind: "command", Text: "offline hello"}); err != nil {
		t.Fatalf("SendMessage to offline relay node: %v", err)
	}

	// Restart the same node identity (same DataDir) on fresh loopback ports.
	addrs := testutil.FreeAddrs(t, 2)
	cfg2 := *cfgB
	cfg2.Listen = addrs[0]
	cfg2.LocalAPI = addrs[1]
	b2 := testutil.StartNode(t, &cfg2)
	if b2.ID() != bID {
		t.Fatalf("restarted node id = %s, want %s", b2.ID(), bID)
	}
	msgs, err := b2.Inbox().Wait(ctx, inbox.WaitOpts{Mailbox: "default", Max: 5, Timeout: 5 * time.Second})
	if err != nil || len(msgs) != 1 || msgs[0].Text != "offline hello" {
		t.Fatalf("restarted B inbox = %+v, %v; want spooled offline hello", msgs, err)
	}
}

func waitReceived(t *testing.T, n *node.Node, want int) []string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if recs := n.ReceivedDatasets(); len(recs) >= want {
			names := make([]string, 0, len(recs))
			for _, r := range recs {
				names = append(names, r.Name)
			}
			return names
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("receiver got %d datasets, want %d", len(n.ReceivedDatasets()), want)
	return nil
}

func TestNetworkDatasetFileAndDirOverRelay(t *testing.T) {
	srv := startRelayForTest(t, "net-token")
	a, cfgA := startNetworkNode(t, "alpha", srv, "net-token")
	b, cfgB := startNetworkNode(t, "beta", srv, "net-token")
	waitForResolve(t, a, "beta")
	waitForResolve(t, b, "alpha")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	fileContent := []byte("relay dataset payload\n")
	filePath := filepath.Join(cfgA.ShareRoots[0], "relay.txt")
	if err := os.WriteFile(filePath, fileContent, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(fileContent)
	wantSHA := hex.EncodeToString(sum[:])
	id, err := a.SendDataset(ctx, "beta", filePath, "default", "thread-ds", "relay note")
	if err != nil {
		t.Fatalf("SendDataset file over relay: %v", err)
	}
	st := waitTransfer(t, a, id)
	if st.State != "done" || st.Bytes != int64(len(fileContent)) || st.Total != int64(len(fileContent)) {
		t.Fatalf("sender file status = %+v", st)
	}
	waitReceived(t, b, 1)
	recs := b.ReceivedDatasets()
	rec := recs[0]
	if rec.Name != "relay.txt" || rec.SHA256 != wantSHA || rec.From != a.ID() || rec.FromName != "alpha" || rec.Note != "relay note" {
		t.Fatalf("received metadata = %+v", rec)
	}
	if got, err := os.ReadFile(rec.Path); err != nil || !bytes.Equal(got, fileContent) {
		t.Fatalf("received file = %q, %v", got, err)
	}
	if !strings.HasPrefix(rec.Path, cfgB.IncomingDir) {
		t.Fatalf("received path %s outside incoming dir %s", rec.Path, cfgB.IncomingDir)
	}
	msgs, err := b.Inbox().Wait(ctx, inbox.WaitOpts{Mailbox: "default", Thread: "thread-ds", Max: 5, Timeout: 2 * time.Second})
	if err != nil || len(msgs) != 1 || msgs[0].Kind != "dataset" || msgs[0].Dataset == nil || msgs[0].Dataset.Path != rec.Path || msgs[0].Dataset.SHA256 != wantSHA {
		t.Fatalf("relay dataset inbox message = %+v, %v", msgs, err)
	}

	// Directory packed as tar and extracted on the peer.
	dirSrc := filepath.Join(cfgA.ShareRoots[0], "relaydir")
	if err := os.MkdirAll(filepath.Join(dirSrc, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	wantFiles := map[string]string{"a.txt": "alpha", "sub/b.txt": "beta"}
	for rel, body := range wantFiles {
		if err := os.WriteFile(filepath.Join(dirSrc, filepath.FromSlash(rel)), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	id2, err := a.SendDataset(ctx, "beta", dirSrc, "data", "", "dir note")
	if err != nil {
		t.Fatalf("SendDataset dir over relay: %v", err)
	}
	if st := waitTransfer(t, a, id2); st.State != "done" {
		t.Fatalf("sender dir status = %+v", st)
	}
	waitReceived(t, b, 2)
	var dirRec *struct{ Path string }
	for _, r := range b.ReceivedDatasets() {
		if r.Name == "relaydir" {
			rr := r
			dirPath := rr.Path
			dirRec = &struct{ Path string }{dirPath}
		}
	}
	if dirRec == nil {
		t.Fatalf("relaydir not received: %+v", b.ReceivedDatasets())
	}
	for rel, want := range wantFiles {
		got, err := os.ReadFile(filepath.Join(dirRec.Path, filepath.FromSlash(rel)))
		if err != nil || string(got) != want {
			t.Fatalf("extracted %s = %q, %v; want %q", rel, got, err, want)
		}
	}
	msgs, err = b.Inbox().Wait(ctx, inbox.WaitOpts{Mailbox: "data", Max: 5, Timeout: 2 * time.Second})
	if err != nil || len(msgs) != 1 || msgs[0].Kind != "dataset" || msgs[0].Dataset == nil || msgs[0].Dataset.Path != dirRec.Path {
		t.Fatalf("relay dir inbox message = %+v, %v", msgs, err)
	}
}

func TestNetworkRequiresIdentity(t *testing.T) {
	srv := startRelayForTest(t, "net-token")
	cfg := &config.Config{
		Name:     "noident",
		Listen:   "127.0.0.1:0",
		LocalAPI: "127.0.0.1:0",
		DataDir:  t.TempDir(),
		Network: &config.NetworkConfig{
			RelayURL:     "https://" + srv.Addr(),
			RelayID:      srv.ID(),
			NetworkToken: "net-token",
		},
	}
	_, err := node.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "network requires a node identity") {
		t.Fatalf("node.New without identity err = %v, want network requires identity", err)
	}
}
