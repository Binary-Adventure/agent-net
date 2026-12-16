package inbox

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	DefaultLease = 10 * time.Minute
	defaultMax   = 10
	defaultWait  = 60 * time.Second
)

type DatasetRef struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	From   string `json:"from"`
	Note   string `json:"note,omitempty"`
}

type Message struct {
	ID         string          `json:"id"`
	From       string          `json:"from"`
	FromName   string          `json:"from_name,omitempty"`
	Kind       string          `json:"kind"`
	Thread     string          `json:"thread"`
	ReplyTo    string          `json:"reply_to,omitempty"`
	Session    string          `json:"session,omitempty"`
	Text       string          `json:"text,omitempty"`
	Data       json.RawMessage `json:"data,omitempty"`
	Dataset    *DatasetRef     `json:"dataset,omitempty"`
	ReceivedAt time.Time       `json:"received_at"`
}

type WaitOpts struct {
	Mailbox string
	Thread  string
	Max     int
	Timeout time.Duration
}

type waiter struct {
	mailbox string
	thread  string
	ch      chan struct{}
}

type Store struct {
	root  string
	lease time.Duration
	now   func() time.Time

	mu      sync.Mutex
	leases  map[string]time.Time
	waiters map[*waiter]struct{}
}

func New(root string) *Store {
	return &Store{
		root:    root,
		lease:   DefaultLease,
		now:     time.Now,
		leases:  map[string]time.Time{},
		waiters: map[*waiter]struct{}{},
	}
}

func ValidMailbox(mb string) bool {
	if mb == "" || mb == "." || mb == ".." {
		return false
	}
	if strings.ContainsAny(mb, `/\:`) || strings.ContainsRune(mb, 0) {
		return false
	}
	return filepath.Base(mb) == mb
}

func ValidID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, c := range id {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func (s *Store) mailboxDir(mailbox string) string {
	return filepath.Join(s.root, mailbox)
}

// Deliver stores msg in mailbox. A duplicate id is ignored (at-most-once inbox
// keyed by envelope id). It wakes waiters only after the file is on disk.
func (s *Store) Deliver(mailbox string, msg Message) error {
	if !ValidMailbox(mailbox) {
		return errors.New("invalid mailbox")
	}
	if !ValidID(msg.ID) {
		return errors.New("invalid message id")
	}
	dir := s.mailboxDir(mailbox)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(dir, msg.ID+".json")
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, msg.ID+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	s.notify(mailbox, msg.Thread)
	return nil
}

func (s *Store) notify(mailbox, thread string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for w := range s.waiters {
		if w.mailbox != mailbox {
			continue
		}
		if w.thread != "" && w.thread != thread {
			continue
		}
		select {
		case w.ch <- struct{}{}:
		default:
		}
	}
}

// Wait returns up to Max unleased messages, leasing them. It blocks until a
// matching message arrives, Timeout passes (returns an empty slice), or ctx is
// cancelled.
func (s *Store) Wait(ctx context.Context, opt WaitOpts) ([]Message, error) {
	if !ValidMailbox(opt.Mailbox) {
		return nil, errors.New("invalid mailbox")
	}
	if opt.Max <= 0 {
		opt.Max = defaultMax
	}
	if opt.Timeout <= 0 {
		opt.Timeout = defaultWait
	}
	w := &waiter{mailbox: opt.Mailbox, thread: opt.Thread, ch: make(chan struct{}, 1)}
	s.mu.Lock()
	s.waiters[w] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.waiters, w)
		s.mu.Unlock()
	}()

	timer := time.NewTimer(opt.Timeout)
	defer timer.Stop()
	for {
		msgs, err := s.take(opt)
		if err != nil {
			return nil, err
		}
		if len(msgs) > 0 {
			return msgs, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return []Message{}, nil
		case <-w.ch:
		}
	}
}

func (s *Store) take(opt WaitOpts) ([]Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dir := s.mailboxDir(opt.Mailbox)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	now := s.now()
	out := make([]Message, 0, opt.Max)
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		if !ValidID(id) {
			continue
		}
		if until, ok := s.leases[id]; ok {
			if now.Before(until) {
				continue
			}
			delete(s.leases, id)
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		var m Message
		if err := json.Unmarshal(data, &m); err != nil {
			continue
		}
		if opt.Thread != "" && m.Thread != opt.Thread {
			continue
		}
		s.leases[id] = now.Add(s.lease)
		out = append(out, m)
		if len(out) >= opt.Max {
			break
		}
	}
	return out, nil
}

// Ack deletes the given message files from any mailbox and drops their leases.
func (s *Store) Ack(ids []string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dirs, err := os.ReadDir(s.root)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	acked := 0
	for _, id := range ids {
		if !ValidID(id) {
			continue
		}
		delete(s.leases, id)
		for _, d := range dirs {
			if !d.IsDir() {
				continue
			}
			path := filepath.Join(s.root, d.Name(), id+".json")
			if err := os.Remove(path); err == nil {
				acked++
			}
		}
	}
	return acked, nil
}
