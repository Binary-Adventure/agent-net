package relay

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

type InviteRecord struct {
	ID        string `json:"id"`
	ExpiresAt int64  `json:"expires_at,omitempty"`
	Used      bool   `json:"used,omitempty"`
}

func readInviteRecords(path string) ([]InviteRecord, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, nil
	}
	var recs []InviteRecord
	if err := json.Unmarshal(data, &recs); err != nil {
		return nil, err
	}
	return recs, nil
}

func writeInviteRecords(path string, recs []InviteRecord) error {
	if recs == nil {
		recs = []InviteRecord{}
	}
	data, err := json.MarshalIndent(recs, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "invites-*.tmp")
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
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

// RegisterInvite records a server-side invite id in <dataDir>/invites.json.
func RegisterInvite(dataDir, id string, expiresAt int64) error {
	if !validHexID(id) {
		return errors.New("invite id must be 32 lowercase hex characters")
	}
	if expiresAt < 0 {
		return errors.New("invite expires_at must not be negative")
	}
	path := filepath.Join(dataDir, "invites.json")
	recs, err := readInviteRecords(path)
	if err != nil {
		return err
	}
	rec := InviteRecord{ID: id, ExpiresAt: expiresAt}
	found := false
	for i := range recs {
		if recs[i].ID == id {
			recs[i] = rec
			found = true
			break
		}
	}
	if !found {
		recs = append(recs, rec)
	}
	return writeInviteRecords(path, recs)
}

func (s *Server) loadInvites() {
	recs, err := readInviteRecords(s.invitesPath)
	if err != nil {
		return
	}
	m := make(map[string]InviteRecord, len(recs))
	for _, r := range recs {
		if r.ID != "" {
			m[r.ID] = r
		}
	}
	s.invitesMu.Lock()
	s.invites = m
	s.invitesMu.Unlock()
}

// consumeInvite marks a registered one-time invite as used. The file is
// re-read under the lock so invites registered by another process while the
// relay is running are picked up.
func (s *Server) consumeInvite(id string) error {
	if !validHexID(id) {
		return errors.New("invalid invite")
	}
	s.invitesMu.Lock()
	defer s.invitesMu.Unlock()
	recs, err := readInviteRecords(s.invitesPath)
	if err != nil {
		return err
	}
	idx := -1
	for i := range recs {
		if recs[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return errors.New("invalid invite")
	}
	rec := recs[idx]
	if rec.Used {
		return errors.New("invite already used")
	}
	if rec.ExpiresAt > 0 && time.Now().Unix() > rec.ExpiresAt {
		return errors.New("invite expired")
	}
	rec.Used = true
	recs[idx] = rec
	if err := writeInviteRecords(s.invitesPath, recs); err != nil {
		return err
	}
	if s.invites == nil {
		s.invites = map[string]InviteRecord{}
	}
	s.invites[id] = rec
	return nil
}
