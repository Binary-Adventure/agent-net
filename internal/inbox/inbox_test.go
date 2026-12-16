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
