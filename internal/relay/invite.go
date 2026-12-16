package relay

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/Binary-Adventure/agent-net/internal/identity"
)

const invitePrefix = "agentnet://join/"

type Invite struct {
	V            int    `json:"v"`
	RelayURL     string `json:"relay_url"`
	RelayID      string `json:"relay_id"`
	NetworkToken string `json:"network_token"`
	Name         string `json:"name,omitempty"`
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
	return inv, nil
}
