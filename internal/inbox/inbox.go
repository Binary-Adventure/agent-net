package inbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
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
	Priority   string          `json:"priority,omitempty"`
	ReceivedAt time.Time       `json:"received_at"`
}

type Receipt struct {
	ID      string    `json:"id"`
	Mailbox string    `json:"mailbox"`
	Status  string    `json:"status"`
	At      time.Time `json:"at"`
}

type ListOpts struct {
	Mailbox string
	Thread  string
	From    string
	Kind    string
	Query   string
	Limit   int
}

type ThreadSummary struct {
	Mailbox      string    `json:"mailbox"`
	Thread       string    `json:"thread"`
	Count        int       `json:"count"`
	Participants []string  `json:"participants"`
	FirstAt      time.Time `json:"first_at"`
	LastAt       time.Time `json:"last_at"`
	LastText     string    `json:"last_text,omitempty"`
	LastID       string    `json:"last_id,omitempty"`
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

	receiptMu sync.Mutex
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
	s.appendReceipt(mailbox, msg.ID, "delivered")
	s.notify(mailbox, msg.Thread)
	return nil
}

func (s *Store) receiptsPath() string {
	return filepath.Join(s.root, ".receipts.jsonl")
}

func (s *Store) appendReceipt(mailbox, id, status string) {
	s.receiptMu.Lock()
	defer s.receiptMu.Unlock()
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		return
	}
	f, err := os.OpenFile(s.receiptsPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	data, err := json.Marshal(Receipt{ID: id, Mailbox: mailbox, Status: status, At: s.now().UTC()})
	if err != nil {
		return
	}
	_, _ = f.Write(append(data, '\n'))
}

// Receipts returns the latest receipt per message id in file order; a non-empty
// ids filter restricts the result to those ids.
func (s *Store) Receipts(ids []string) map[string]Receipt {
	s.receiptMu.Lock()
	data, err := os.ReadFile(s.receiptsPath())
	s.receiptMu.Unlock()
	out := map[string]Receipt{}
	if err != nil {
		return out
	}
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var r Receipt
		if json.Unmarshal(line, &r) != nil || r.ID == "" {
			continue
		}
		if len(want) > 0 && !want[r.ID] {
			continue
		}
		out[r.ID] = r
	}
	return out
}

func priorityRank(p string) int {
	switch p {
	case "high":
		return 0
	case "low":
		return 2
	default:
		return 1
	}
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
	var cands []Message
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
		cands = append(cands, m)
	}
	sort.Slice(cands, func(i, j int) bool {
		ri, rj := priorityRank(cands[i].Priority), priorityRank(cands[j].Priority)
		if ri != rj {
			return ri < rj
		}
		if !cands[i].ReceivedAt.Equal(cands[j].ReceivedAt) {
			return cands[i].ReceivedAt.Before(cands[j].ReceivedAt)
		}
		return cands[i].ID < cands[j].ID
	})
	if opt.Max <= 0 {
		opt.Max = defaultMax
	}
	out := make([]Message, 0, opt.Max)
	for _, m := range cands {
		if len(out) >= opt.Max {
			break
		}
		s.leases[m.ID] = now.Add(s.lease)
		out = append(out, m)
		s.appendReceipt(opt.Mailbox, m.ID, "leased")
	}
	return out, nil
}

// List scans a mailbox without leasing and returns unacked messages matching
// the filters, newest first (tie: id ascending). Limit defaults to 50, cap 500.
func (s *Store) List(opt ListOpts) ([]Message, error) {
	if !ValidMailbox(opt.Mailbox) {
		return nil, errors.New("invalid mailbox")
	}
	if opt.Limit <= 0 {
		opt.Limit = 50
	}
	if opt.Limit > 500 {
		opt.Limit = 500
	}
	all, err := s.scanMailbox(opt.Mailbox)
	if err != nil {
		return nil, err
	}
	query := strings.ToLower(opt.Query)
	out := make([]Message, 0, opt.Limit)
	for _, m := range all {
		if opt.Thread != "" && m.Thread != opt.Thread {
			continue
		}
		if opt.From != "" && m.From != opt.From && !strings.EqualFold(m.FromName, opt.From) {
			continue
		}
		if opt.Kind != "" && m.Kind != opt.Kind {
			continue
		}
		if query != "" &&
			!strings.Contains(strings.ToLower(m.ID), query) &&
			!strings.Contains(strings.ToLower(m.Text), query) &&
			!strings.Contains(strings.ToLower(m.FromName), query) &&
			!strings.Contains(strings.ToLower(m.Thread), query) {
			continue
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ReceivedAt.Equal(out[j].ReceivedAt) {
			return out[i].ReceivedAt.After(out[j].ReceivedAt)
		}
		return out[i].ID < out[j].ID
	})
	if len(out) > opt.Limit {
		out = out[:opt.Limit]
	}
	return out, nil
}

func (s *Store) scanMailbox(mailbox string) ([]Message, error) {
	dir := s.mailboxDir(mailbox)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return []Message{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]Message, 0, len(entries))
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if !strings.HasSuffix(name, ".json") || !ValidID(strings.TrimSuffix(name, ".json")) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		var m Message
		if err := json.Unmarshal(data, &m); err != nil {
			continue
		}
		out = append(out, m)
	}
	return out, nil
}

// ThreadSummary aggregates unacked messages of one thread in a mailbox.
// Participants are unique sender names (falling back to id) sorted ascending.
func (s *Store) ThreadSummary(mailbox, thread string) (ThreadSummary, error) {
	sum := ThreadSummary{Mailbox: mailbox, Thread: thread, Participants: []string{}}
	if !ValidMailbox(mailbox) {
		return sum, errors.New("invalid mailbox")
	}
	all, err := s.scanMailbox(mailbox)
	if err != nil {
		return sum, err
	}
	seen := map[string]bool{}
	var latest Message
	for _, m := range all {
		if m.Thread != thread {
			continue
		}
		sum.Count++
		p := m.FromName
		if p == "" {
			p = m.From
		}
		if p != "" && !seen[p] {
			seen[p] = true
			sum.Participants = append(sum.Participants, p)
		}
		if sum.FirstAt.IsZero() || m.ReceivedAt.Before(sum.FirstAt) {
			sum.FirstAt = m.ReceivedAt
		}
		if sum.LastAt.IsZero() || m.ReceivedAt.After(sum.LastAt) ||
			(m.ReceivedAt.Equal(sum.LastAt) && m.ID > latest.ID) {
			sum.LastAt = m.ReceivedAt
			latest = m
		}
	}
	if sum.Count > 0 {
		sum.LastText = latest.Text
		sum.LastID = latest.ID
	}
	sort.Strings(sum.Participants)
	return sum, nil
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
				s.appendReceipt(d.Name(), id, "acked")
			}
		}
	}
	return acked, nil
}
