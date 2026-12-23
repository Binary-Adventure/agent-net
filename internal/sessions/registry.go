package sessions

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type Entry struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Model     string    `json:"model"`
	Open      bool      `json:"open"`
	CreatedAt time.Time `json:"created_at"`
	LastUsed  time.Time `json:"last_used"`
	CreatedBy string    `json:"created_by"`
}

type PeerSessions struct {
	Peer     string  `json:"peer"`
	Sessions []Entry `json:"sessions"`
	Error    string  `json:"error,omitempty"`
}

type registryFile struct {
	Sessions []Entry `json:"sessions"`
}

// Registry is the on-disk sessions.json store (one per machine, next to
// config.json). Every operation reloads the file so manual edits are seen.
type Registry struct {
	mu   sync.Mutex
	path string
}

func NewRegistry(path string) *Registry {
	return &Registry{path: path}
}

func (r *Registry) Path() string {
	return r.path
}

func (r *Registry) readLocked() ([]Entry, error) {
	data, err := os.ReadFile(r.path)
	if errors.Is(err, os.ErrNotExist) {
		return []Entry{}, nil
	}
	if err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return []Entry{}, nil
	}
	var f registryFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("parse %s: %w", r.path, err)
	}
	if f.Sessions == nil {
		f.Sessions = []Entry{}
	}
	return f.Sessions, nil
}

func (r *Registry) writeLocked(entries []Entry) error {
	if entries == nil {
		entries = []Entry{}
	}
	data, err := json.MarshalIndent(registryFile{Sessions: entries}, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(r.path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(r.path), "sessions-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	return os.Rename(name, r.path)
}

func (r *Registry) List() ([]Entry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.readLocked()
}

func findIndex(entries []Entry, target string) int {
	target = strings.TrimSpace(target)
	if target == "" {
		return -1
	}
	for i, e := range entries {
		if e.ID == target {
			return i
		}
	}
	for i, e := range entries {
		if e.Name == target {
			return i
		}
	}
	for i, e := range entries {
		if strings.EqualFold(e.Name, target) {
			return i
		}
	}
	return -1
}

func (r *Registry) Find(target string) (Entry, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entries, err := r.readLocked()
	if err != nil {
		return Entry{}, false, err
	}
	idx := findIndex(entries, target)
	if idx < 0 {
		return Entry{}, false, nil
	}
	return entries[idx], true, nil
}

func (r *Registry) Add(e Entry) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	entries, err := r.readLocked()
	if err != nil {
		return err
	}
	for _, old := range entries {
		if old.ID == e.ID {
			return fmt.Errorf("session %s already registered", e.ID)
		}
	}
	entries = append(entries, e)
	return r.writeLocked(entries)
}

func (r *Registry) Update(target string, fn func(*Entry) error) (Entry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entries, err := r.readLocked()
	if err != nil {
		return Entry{}, err
	}
	idx := findIndex(entries, target)
	if idx < 0 {
		return Entry{}, os.ErrNotExist
	}
	if err := fn(&entries[idx]); err != nil {
		return Entry{}, err
	}
	updated := entries[idx]
	if err := r.writeLocked(entries); err != nil {
		return Entry{}, err
	}
	return updated, nil
}

func (r *Registry) Remove(target string) (Entry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entries, err := r.readLocked()
	if err != nil {
		return Entry{}, err
	}
	idx := findIndex(entries, target)
	if idx < 0 {
		return Entry{}, os.ErrNotExist
	}
	removed := entries[idx]
	entries = append(entries[:idx], entries[idx+1:]...)
	if err := r.writeLocked(entries); err != nil {
		return Entry{}, err
	}
	return removed, nil
}

func (r *Registry) NameExists(name string) (bool, error) {
	entries, err := r.List()
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if strings.EqualFold(e.Name, name) {
			return true, nil
		}
	}
	return false, nil
}
