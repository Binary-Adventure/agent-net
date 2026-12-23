package relay

import (
	"context"
	"testing"
	"time"

	"github.com/Binary-Adventure/agent-net/internal/config"
)

func TestRelayFailover(t *testing.T) {
	srv1 := newTestServer(t, nil)
	srv2 := newTestServer(t, nil)
	if srv1.ID() == srv2.ID() {
		t.Fatalf("test relays share an identity")
	}
	cfg := &config.NetworkConfig{
		RelayURL:     "https://" + srv1.Addr(),
		RelayID:      srv1.ID(),
		NetworkToken: "test-token",
		Fallbacks: []config.RelayFallback{
			{RelayURL: "https://" + srv2.Addr(), RelayID: srv2.ID()},
		},
	}
	nc, err := NewClient(cfg, nodeA)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Both relays up: the primary is used.
	info, err := nc.Info(ctx)
	if err != nil || info.RelayID != srv1.ID() {
		t.Fatalf("Info with both up = %+v, %v, want relay %s", info, err, srv1.ID())
	}
	// A client-side auth error is not failed over.
	bad, err := NewClient(&config.NetworkConfig{
		RelayURL:     cfg.RelayURL,
		RelayID:      cfg.RelayID,
		NetworkToken: "wrong-token",
		Fallbacks:    cfg.Fallbacks,
	}, nodeB)
	if err != nil {
		t.Fatalf("NewClient wrong token: %v", err)
	}
	if _, err := bad.Nodes(ctx); err == nil {
		t.Fatalf("Nodes with wrong token succeeded, want unauthorized")
	}

	srv1.Close()

	// Once the primary is down, calls fail over to the fallback.
	info, err = nc.Info(ctx)
	if err != nil || info.RelayID != srv2.ID() {
		t.Fatalf("Info after primary closed = %+v, %v, want relay %s", info, err, srv2.ID())
	}
	if _, err := nc.Join(ctx, "alpha"); err != nil {
		t.Fatalf("Join via fallback: %v", err)
	}
	nodes, err := nc.Nodes(ctx)
	if err != nil || len(nodes) != 1 || nodes[0].ID != nodeA {
		t.Fatalf("Nodes via fallback = %+v, %v", nodes, err)
	}
	if _, _, err := nc.Poll(ctx, 0); err != nil {
		t.Fatalf("Poll via fallback: %v", err)
	}

	// Invalid fallback URL is rejected when building the client.
	badCfg := *cfg
	badCfg.Fallbacks = []config.RelayFallback{{RelayURL: "http://relay2:8443", RelayID: srv2.ID()}}
	if _, err := NewClient(&badCfg, nodeA); err == nil {
		t.Fatalf("NewClient accepted http fallback url")
	}
}
