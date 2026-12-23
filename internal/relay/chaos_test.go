package relay

import (
	"context"
	"io"
	"log/slog"
	"testing"
)

func TestRelayRestartPreservesSpool(t *testing.T) {
	dir := t.TempDir()
	cfg := &Config{
		Listen:          "127.0.0.1:0",
		DataDir:         dir,
		NetworkToken:    "test-token",
		MessageTTLHours: 1,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := NewServer(cfg, logger)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(srv.Close)
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	relayID := srv.ID()
	c := newClient(t, srv, relayID)
	base := "https://" + srv.Addr()
	for _, n := range []struct{ id, name string }{{nodeA, "alpha"}, {nodeB, "beta"}} {
		if status, out := doReq(t, c, "POST", base+"/v1/relay/join", "test-token", "", map[string]string{"id": n.id, "name": n.name}); status != 200 {
			t.Fatalf("join %s = %d %v", n.id, status, out)
		}
	}
	if status, out := doReq(t, c, "POST", base+"/v1/relay/send", "test-token", nodeA, makeEnvelope(nodeA, nodeB, envID)); status != 200 || out["queued"] != float64(1) {
		t.Fatalf("send = %d %v", status, out)
	}
	srv.Close()

	srv2, err := NewServer(cfg, logger)
	if err != nil {
		t.Fatalf("NewServer after restart: %v", err)
	}
	if srv2.ID() != relayID {
		t.Fatalf("relay id changed across restart: %s -> %s", relayID, srv2.ID())
	}
	if err := srv2.Start(context.Background()); err != nil {
		t.Fatalf("Start after restart: %v", err)
	}
	t.Cleanup(srv2.Close)
	c2 := newClient(t, srv2, srv2.ID())
	base2 := "https://" + srv2.Addr()

	status, out := doReq(t, c2, "GET", base2+"/v1/relay/poll?node="+nodeB+"&wait=0", "test-token", "", nil)
	if status != 200 {
		t.Fatalf("poll after restart = %d %v", status, out)
	}
	msgs := out["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("poll after restart messages = %v, want the spooled envelope", msgs)
	}
	got, _ := msgs[0].(map[string]any)
	if got["id"] != envID || got["from"] != nodeA || got["to"] != nodeB {
		t.Fatalf("spooled envelope after restart = %v", got)
	}
	if status, out := doReq(t, c2, "POST", base2+"/v1/relay/ack", "test-token", "", map[string]any{"node": nodeB, "ids": []string{envID}}); status != 200 || out["acked"] != float64(1) {
		t.Fatalf("ack after restart = %d %v", status, out)
	}
	if status, out := doReq(t, c2, "GET", base2+"/v1/relay/poll?node="+nodeB+"&wait=0", "test-token", "", nil); status != 200 || len(out["messages"].([]any)) != 0 {
		t.Fatalf("poll after ack = %d %v", status, out)
	}
}
