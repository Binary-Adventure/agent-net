package node_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Binary-Adventure/agent-net/internal/inbox"
	"github.com/Binary-Adventure/agent-net/internal/tools"
)

func TestLANLoad(t *testing.T) {
	a, b, _ := startPair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	const total = 50
	start := time.Now()
	want := make(map[string]bool, total)
	for i := 0; i < total; i++ {
		id, _, err := a.SendMessage(ctx, "b", tools.OutgoingMessage{
			Kind:    "command",
			Mailbox: "default",
			Text:    fmt.Sprintf("load message %d", i),
		})
		if err != nil {
			t.Fatalf("SendMessage %d: %v", i, err)
		}
		want[id] = true
	}
	msgs, err := b.Inbox().Wait(ctx, inbox.WaitOpts{Mailbox: "default", Max: 100, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Inbox.Wait: %v", err)
	}
	if len(msgs) != total {
		t.Fatalf("received %d messages, want %d", len(msgs), total)
	}
	ids := make([]string, 0, total)
	seen := make(map[string]bool, total)
	for _, m := range msgs {
		if !want[m.ID] {
			t.Fatalf("unexpected message id %q", m.ID)
		}
		if seen[m.ID] {
			t.Fatalf("duplicate message id %q", m.ID)
		}
		seen[m.ID] = true
		ids = append(ids, m.ID)
	}
	acked, err := b.Inbox().Ack(ids)
	if err != nil {
		t.Fatalf("Inbox.Ack: %v", err)
	}
	if acked != total {
		t.Fatalf("acked %d messages, want %d", acked, total)
	}
	left, err := b.Inbox().Wait(ctx, inbox.WaitOpts{Mailbox: "default", Timeout: 20 * time.Millisecond})
	if err != nil || len(left) != 0 {
		t.Fatalf("inbox after ack = %v, %v; want empty", left, err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("load test took %s, want < 5s", elapsed)
	}
}
