package node_test

import (
	"context"
	"io"
	"log/slog"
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
	cfg := &config.Config{
		Name:        name,
		Listen:      addrs[0],
		LocalAPI:    addrs[1],
		DataDir:     filepath.Join(root, "data"),
		WaitMaxS:    120,
		IncomingDir: filepath.Join(root, "incoming"),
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
