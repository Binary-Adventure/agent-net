package inbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func id(n int) string {
	const hex = "0123456789abcdef"
	b := make([]byte, 32)
	for i := 0; i < 32; i++ {
		b[i] = '0'
	}
	// 32 hex chars encoding n in the last 8 positions.
	for i := 0; i < 8; i++ {
		b[31-i] = hex[(n>>(4*i))&0xf]
	}
	return string(b)
}

func msg(n int, mailbox, thread, text string) Message {
	return Message{
		ID:         id(n),
		From:       "a",
		FromName:   "a",
		Kind:       "message",
		Thread:     thread,
		Text:       text,
		ReceivedAt: time.Unix(1700000000+int64(n), 0).UTC(),
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("condition not met in time")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestLeaseHidesAndExpires(t *testing.T) {
	s := New(t.TempDir())
	now := time.Unix(1000, 0)
	s.now = func() time.Time { return now }
	if err := s.Deliver("default", msg(1, "default", "t1", "hello")); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	opt := WaitOpts{Mailbox: "default", Max: 5, Timeout: 30 * time.Millisecond}

	got, err := s.Wait(ctx, opt)
	if err != nil || len(got) != 1 || got[0].Text != "hello" {
		t.Fatalf("first wait = %v, %v; want 1 hello", got, err)
	}
	got, err = s.Wait(ctx, opt)
	if err != nil || len(got) != 0 {
		t.Fatalf("wait while leased = %v, %v; want empty", got, err)
	}
	now = now.Add(DefaultLease + time.Second)
	got, err = s.Wait(ctx, opt)
	if err != nil || len(got) != 1 {
		t.Fatalf("wait after lease expiry = %v, %v; want redelivered", got, err)
	}
}

func TestAckDeletesFile(t *testing.T) {
	root := t.TempDir()
	s := New(root)
	if err := s.Deliver("default", msg(2, "default", "t", "x")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Wait(context.Background(), WaitOpts{Mailbox: "default", Timeout: 30 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	acked, err := s.Ack([]string{id(2)})
	if err != nil || acked != 1 {
		t.Fatalf("Ack = %d, %v; want 1", acked, err)
	}
	if _, err := os.Stat(filepath.Join(root, "default", id(2)+".json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file still exists after ack: %v", err)
	}
	got, err := s.Wait(context.Background(), WaitOpts{Mailbox: "default", Timeout: 30 * time.Millisecond})
	if err != nil || len(got) != 0 {
		t.Fatalf("wait after ack = %v, %v; want empty", got, err)
	}
	acked, err = s.Ack([]string{id(99)})
	if err != nil || acked != 0 {
		t.Fatalf("Ack missing = %d, %v; want 0", acked, err)
	}
}

func TestRestartRedeliversUnacked(t *testing.T) {
	root := t.TempDir()
	s1 := New(root)
	if err := s1.Deliver("default", msg(3, "default", "t", "persist")); err != nil {
		t.Fatal(err)
	}
	got, err := s1.Wait(context.Background(), WaitOpts{Mailbox: "default", Timeout: 30 * time.Millisecond})
	if err != nil || len(got) != 1 {
		t.Fatalf("first store wait = %v, %v", got, err)
	}
	// Leased and unacked in s1; a fresh store has empty in-memory leases.
	s2 := New(root)
	got, err = s2.Wait(context.Background(), WaitOpts{Mailbox: "default", Timeout: 30 * time.Millisecond})
	if err != nil || len(got) != 1 || got[0].Text != "persist" {
		t.Fatalf("restarted store wait = %v, %v; want redelivered", got, err)
	}
}

func TestDuplicateIDIgnored(t *testing.T) {
	root := t.TempDir()
	s := New(root)
	if err := s.Deliver("default", msg(4, "default", "t", "first")); err != nil {
		t.Fatal(err)
	}
	if err := s.Deliver("default", msg(4, "default", "t", "second")); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(root, "default"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("files = %d, want 1", len(entries))
	}
	got, err := s.Wait(context.Background(), WaitOpts{Mailbox: "default", Timeout: 30 * time.Millisecond})
	if err != nil || len(got) != 1 || got[0].Text != "first" {
		t.Fatalf("wait = %v, %v; want first only", got, err)
	}
}

func TestWaitWakesOnArrival(t *testing.T) {
	s := New(t.TempDir())
	type result struct {
		msgs []Message
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		msgs, err := s.Wait(context.Background(), WaitOpts{Mailbox: "default", Timeout: 2 * time.Second})
		ch <- result{msgs, err}
	}()
	waitFor(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.waiters) == 1
	})
	if err := s.Deliver("default", msg(5, "default", "t", "wake")); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-ch:
		if res.err != nil || len(res.msgs) != 1 || res.msgs[0].Text != "wake" {
			t.Fatalf("wait result = %v, %v", res.msgs, res.err)
		}
	case <-time.After(time.Second):
		t.Fatalf("wait did not wake on arrival")
	}
	waitFor(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.waiters) == 0
	})
}

func TestWaitTimeoutEmpty(t *testing.T) {
	s := New(t.TempDir())
	got, err := s.Wait(context.Background(), WaitOpts{Mailbox: "default", Timeout: 30 * time.Millisecond})
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("Wait = %v, want empty", got)
	}
}

func TestCancelCleansWaiter(t *testing.T) {
	s := New(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan error, 1)
	go func() {
		_, err := s.Wait(ctx, WaitOpts{Mailbox: "default", Timeout: 5 * time.Second})
		ch <- err
	}()
	waitFor(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.waiters) == 1
	})
	cancel()
	select {
	case err := <-ch:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Wait err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatalf("Wait did not return after cancel")
	}
	waitFor(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.waiters) == 0
	})
}

func TestMailboxAndThreadFilter(t *testing.T) {
	s := New(t.TempDir())
	if err := s.Deliver("work", msg(6, "work", "t1", "for t1")); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	got, err := s.Wait(ctx, WaitOpts{Mailbox: "other", Timeout: 20 * time.Millisecond})
	if err != nil || len(got) != 0 {
		t.Fatalf("other mailbox = %v, %v", got, err)
	}
	got, err = s.Wait(ctx, WaitOpts{Mailbox: "work", Thread: "t2", Timeout: 20 * time.Millisecond})
	if err != nil || len(got) != 0 {
		t.Fatalf("other thread = %v, %v", got, err)
	}
	got, err = s.Wait(ctx, WaitOpts{Mailbox: "work", Thread: "t1", Timeout: 20 * time.Millisecond})
	if err != nil || len(got) != 1 || got[0].Text != "for t1" {
		t.Fatalf("matching thread = %v, %v", got, err)
	}
}

func TestListFiltersAndOrder(t *testing.T) {
	s := New(t.TempDir())
	deliver := func(m Message) {
		t.Helper()
		if err := s.Deliver("work", m); err != nil {
			t.Fatal(err)
		}
	}
	mk := func(n int, from, fromName, kind, thread, text string, at int64) Message {
		return Message{ID: id(n), From: from, FromName: fromName, Kind: kind, Thread: thread, Text: text, ReceivedAt: time.Unix(at, 0).UTC()}
	}
	deliver(mk(1, "a", "Alice", "message", "t1", "hello world", 100))
	deliver(mk(2, "b", "Bob", "command", "t2", "second", 300))
	deliver(mk(3, "a", "Alice", "message", "t1", "latest", 200))

	ids := func(msgs []Message) []string {
		out := make([]string, len(msgs))
		for i, m := range msgs {
			out[i] = m.ID
		}
		return out
	}
	eq := func(name string, got []Message, want ...string) {
		t.Helper()
		g := ids(got)
		if len(g) != len(want) {
			t.Fatalf("%s = %v, want %v", name, g, want)
		}
		for i := range want {
			if g[i] != want[i] {
				t.Fatalf("%s = %v, want %v", name, g, want)
			}
		}
	}

	got, err := s.List(ListOpts{Mailbox: "work"})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	eq("all newest first", got, id(2), id(3), id(1))

	got, _ = s.List(ListOpts{Mailbox: "work", Thread: "t1"})
	eq("thread", got, id(3), id(1))

	got, _ = s.List(ListOpts{Mailbox: "work", From: "a"})
	eq("from id exact", got, id(3), id(1))
	got, _ = s.List(ListOpts{Mailbox: "work", From: "alice"})
	eq("from name fold", got, id(3), id(1))
	got, _ = s.List(ListOpts{Mailbox: "work", From: "bob"})
	eq("from other name", got, id(2))

	got, _ = s.List(ListOpts{Mailbox: "work", Kind: "command"})
	eq("kind", got, id(2))

	got, _ = s.List(ListOpts{Mailbox: "work", Query: "WORLD"})
	eq("query text", got, id(1))
	got, _ = s.List(ListOpts{Mailbox: "work", Query: "t2"})
	eq("query thread", got, id(2))
	got, _ = s.List(ListOpts{Mailbox: "work", Query: "ALICE"})
	eq("query sender", got, id(3), id(1))

	got, _ = s.List(ListOpts{Mailbox: "work", Limit: 2})
	eq("limit", got, id(2), id(3))

	empty, err := s.List(ListOpts{Mailbox: "missing"})
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty mailbox = %v, %v; want non-nil empty", empty, err)
	}
	if _, err := s.List(ListOpts{Mailbox: "../x"}); err == nil {
		t.Fatalf("invalid mailbox accepted")
	}

	// List does not lease: Wait still gets every message.
	wait, err := s.Wait(context.Background(), WaitOpts{Mailbox: "work", Max: 10, Timeout: 50 * time.Millisecond})
	if err != nil || len(wait) != 3 {
		t.Fatalf("Wait after List = %d messages, %v; want 3", len(wait), err)
	}
	eq("wait order oldest first", wait, id(1), id(3), id(2))
}

func TestPriorityOrderInTake(t *testing.T) {
	s := New(t.TempDir())
	mk := func(n int, priority string, at int64) Message {
		return Message{ID: id(n), From: "a", Kind: "message", Thread: "t", Priority: priority, Text: "x", ReceivedAt: time.Unix(at, 0).UTC()}
	}
	for _, m := range []Message{
		mk(1, "", 10),
		mk(2, "low", 1),
		mk(3, "high", 20),
		mk(4, "high", 5),
		mk(5, "normal", 15),
		mk(6, "bogus", 12),
	} {
		if err := s.Deliver("default", m); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	first, err := s.Wait(ctx, WaitOpts{Mailbox: "default", Max: 3, Timeout: 50 * time.Millisecond})
	if err != nil || len(first) != 3 {
		t.Fatalf("first Wait = %v, %v; want 3", first, err)
	}
	wantFirst := []string{id(4), id(3), id(1)}
	for i, want := range wantFirst {
		if first[i].ID != want {
			t.Fatalf("first Wait[%d] = %s, want %s (all %v)", i, first[i].ID, want, first)
		}
	}
	rest, err := s.Wait(ctx, WaitOpts{Mailbox: "default", Max: 10, Timeout: 50 * time.Millisecond})
	if err != nil || len(rest) != 3 {
		t.Fatalf("second Wait = %v, %v; want 3", rest, err)
	}
	wantRest := []string{id(6), id(5), id(2)}
	for i, want := range wantRest {
		if rest[i].ID != want {
			t.Fatalf("second Wait[%d] = %s, want %s (all %v)", i, rest[i].ID, want, rest)
		}
	}
}

func TestThreadSummary(t *testing.T) {
	s := New(t.TempDir())
	for _, m := range []Message{
		{ID: id(1), From: "a", FromName: "Alice", Kind: "message", Thread: "tx", Text: "one", ReceivedAt: time.Unix(100, 0).UTC()},
		{ID: id(2), From: "b", Kind: "message", Thread: "tx", Text: "zero", ReceivedAt: time.Unix(50, 0).UTC()},
		{ID: id(3), From: "a", FromName: "Alice", Kind: "message", Thread: "tx", Text: "two", ReceivedAt: time.Unix(200, 0).UTC()},
		{ID: id(4), From: "c", FromName: "Carol", Kind: "message", Thread: "ty", Text: "other", ReceivedAt: time.Unix(300, 0).UTC()},
	} {
		if err := s.Deliver("default", m); err != nil {
			t.Fatal(err)
		}
	}
	sum, err := s.ThreadSummary("default", "tx")
	if err != nil {
		t.Fatalf("ThreadSummary: %v", err)
	}
	if sum.Mailbox != "default" || sum.Thread != "tx" || sum.Count != 3 {
		t.Fatalf("summary = %+v", sum)
	}
	if len(sum.Participants) != 2 || sum.Participants[0] != "Alice" || sum.Participants[1] != "b" {
		t.Fatalf("participants = %v, want [Alice b]", sum.Participants)
	}
	if !sum.FirstAt.Equal(time.Unix(50, 0).UTC()) || !sum.LastAt.Equal(time.Unix(200, 0).UTC()) {
		t.Fatalf("times = %v..%v", sum.FirstAt, sum.LastAt)
	}
	if sum.LastID != id(3) || sum.LastText != "two" {
		t.Fatalf("last = %q %q, want %q two", sum.LastID, sum.LastText, id(3))
	}
	empty, err := s.ThreadSummary("default", "missing")
	if err != nil || empty.Count != 0 || empty.Participants == nil || len(empty.Participants) != 0 || empty.LastID != "" {
		t.Fatalf("empty summary = %+v, %v", empty, err)
	}
	if _, err := s.ThreadSummary("../x", "tx"); err == nil {
		t.Fatalf("invalid mailbox accepted")
	}
}

func TestReceiptsLifecycle(t *testing.T) {
	root := t.TempDir()
	s := New(root)
	if err := s.Deliver("default", msg(1, "default", "t", "one")); err != nil {
		t.Fatal(err)
	}
	if err := s.Deliver("other", msg(2, "other", "t", "two")); err != nil {
		t.Fatal(err)
	}
	all := s.Receipts(nil)
	if len(all) != 2 || all[id(1)].Status != "delivered" || all[id(1)].Mailbox != "default" || all[id(2)].Mailbox != "other" {
		t.Fatalf("receipts after deliver = %+v", all)
	}
	if all[id(1)].At.IsZero() {
		t.Fatalf("delivered receipt has zero time: %+v", all[id(1)])
	}
	if _, err := s.Wait(context.Background(), WaitOpts{Mailbox: "default", Max: 1, Timeout: 50 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	if r := s.Receipts([]string{id(1)}); len(r) != 1 || r[id(1)].Status != "leased" {
		t.Fatalf("receipts after lease = %+v", r)
	}
	if _, err := s.Ack([]string{id(1)}); err != nil {
		t.Fatal(err)
	}
	r := s.Receipts([]string{id(1)})
	if len(r) != 1 || r[id(1)].Status != "acked" || r[id(1)].Mailbox != "default" {
		t.Fatalf("receipts after ack = %+v", r)
	}
	if got := s.Receipts([]string{id(99)}); got == nil || len(got) != 0 {
		t.Fatalf("receipts unknown = %v, want non-nil empty", got)
	}
	if got := s.Receipts(nil); len(got) != 2 || got[id(2)].Status != "delivered" {
		t.Fatalf("receipts all after ack = %+v", got)
	}
}

func TestValidators(t *testing.T) {
	if ValidMailbox("") || ValidMailbox(".") || ValidMailbox("..") || ValidMailbox("a/b") || ValidMailbox(`a\b`) || ValidMailbox("c:") {
		t.Fatalf("unsafe mailbox accepted")
	}
	if !ValidMailbox("default") || !ValidMailbox("team-1") {
		t.Fatalf("valid mailbox rejected")
	}
	if ValidID("short") || ValidID("0123456789ABCDEF0123456789abcdef") || !ValidID(id(7)) {
		t.Fatalf("ValidID wrong")
	}
}
