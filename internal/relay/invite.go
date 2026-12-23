package relay

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/Binary-Adventure/agent-net/internal/identity"
)

const invitePrefix = "agentnet://join/"

type Invite struct {
	V            int    `json:"v"`
	RelayURL     string `json:"relay_url"`
	RelayID      string `json:"relay_id"`
	NetworkToken string `json:"network_token"`
	Name         string `json:"name,omitempty"`
	ExpiresAt    int64  `json:"expires_at,omitempty"`
	OneTime      bool   `json:"one_time,omitempty"`
	ID           string `json:"id,omitempty"`
}

// NewInviteID returns a random 32-hex id for one-time invites.
func NewInviteID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

func (inv Invite) Validate() error {
	if inv.V != 1 {
		return fmt.Errorf("unsupported invite version %d", inv.V)
	}
	u, err := url.Parse(inv.RelayURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("invite relay_url must be an https:// URL")
	}
	if !identity.ValidID(inv.RelayID) {
		return errors.New("invite relay_id must be a 26-character relay id")
	}
	if strings.TrimSpace(inv.NetworkToken) == "" {
		return errors.New("invite network_token is empty")
	}
	if inv.ExpiresAt < 0 {
		return errors.New("invite expires_at must not be negative")
	}
	if inv.ID != "" && !validHexID(inv.ID) {
		return errors.New("invite id must be 32 lowercase hex characters")
	}
	if inv.OneTime && inv.ID == "" {
		return errors.New("one-time invite requires an id")
	}
	return nil
}

func EncodeInvite(inv Invite) (string, error) {
	if err := inv.Validate(); err != nil {
		return "", err
	}
	data, err := json.Marshal(inv)
	if err != nil {
		return "", err
	}
	return invitePrefix + base64.RawURLEncoding.EncodeToString(data), nil
}

func ParseInvite(code string) (Invite, error) {
	code = strings.TrimSpace(code)
	code = strings.TrimPrefix(code, "invite:")
	code = strings.TrimSpace(code)
	if !strings.HasPrefix(code, invitePrefix) {
		return Invite{}, errors.New("invalid invite: must start with agentnet://join/")
	}
	payload := strings.TrimPrefix(code, invitePrefix)
	data, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return Invite{}, fmt.Errorf("invalid invite encoding: %w", err)
	}
	var inv Invite
	if err := json.Unmarshal(data, &inv); err != nil {
		return Invite{}, fmt.Errorf("invalid invite JSON: %w", err)
	}
	if err := inv.Validate(); err != nil {
		return Invite{}, err
	}
	if inv.ExpiresAt > 0 && time.Now().Unix() > inv.ExpiresAt {
		return Invite{}, errors.New("invite expired")
	}
	return inv, nil
}
