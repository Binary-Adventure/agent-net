package testutil

import (
	"context"
	"io"
	"log/slog"
	"net"
	"testing"

	"github.com/Binary-Adventure/agent-net/internal/config"
	"github.com/Binary-Adventure/agent-net/internal/identity"
	"github.com/Binary-Adventure/agent-net/internal/node"
)

// InitIdentity creates a node identity in cfg.DataDir.
func InitIdentity(t *testing.T, cfg *config.Config) *identity.Identity {
	t.Helper()
	id, err := identity.Init(cfg.DataDir)
	if err != nil {
		t.Fatalf("identity.Init: %v", err)
	}
	return id
}

// FreeAddrs reserves n loopback addresses on ephemeral ports and releases them
// for the caller to bind.
func FreeAddrs(t *testing.T, n int) []string {
	t.Helper()
	lns := make([]net.Listener, n)
	addrs := make([]string, n)
	for i := 0; i < n; i++ {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			for j := 0; j < i; j++ {
				lns[j].Close()
			}
			t.Fatalf("reserve port: %v", err)
		}
		lns[i] = ln
		addrs[i] = ln.Addr().String()
	}
	for _, ln := range lns {
		ln.Close()
	}
	return addrs
}

// StartNode starts a node with a discard logger and closes it on test cleanup.
func StartNode(t *testing.T, cfg *config.Config) *node.Node {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	n, err := node.New(cfg, logger)
	if err != nil {
		t.Fatalf("node.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := n.Start(ctx); err != nil {
		cancel()
		t.Fatalf("node.Start: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		n.Close()
	})
	return n
}
