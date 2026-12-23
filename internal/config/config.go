package config

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/Binary-Adventure/agent-net/internal/identity"
)

type Peer struct {
	Name string `json:"name"`
	ID   string `json:"id,omitempty"`
	Addr string `json:"addr"`
}

type RelayFallback struct {
	RelayURL string `json:"relay_url"`
	RelayID  string `json:"relay_id"`
}

type NetworkConfig struct {
	RelayURL     string          `json:"relay_url"`
	RelayID      string          `json:"relay_id"`
	Fallbacks    []RelayFallback `json:"fallbacks,omitempty"`
	NetworkToken string          `json:"network_token"`
	PollWaitS    int             `json:"poll_wait_s,omitempty"`
}

type UpdateConfig struct {
	CheckIntervalHours int    `json:"check_interval_hours,omitempty"`
	Channel            string `json:"channel,omitempty"`
	PublicKey          string `json:"public_key,omitempty"`
}

type WakeRule struct {
	From         string `json:"from,omitempty"`
	Kind         string `json:"kind,omitempty"`
	ThreadPrefix string `json:"thread_prefix,omitempty"`
	Session      string `json:"session"`
}

type Config struct {
	Name                string              `json:"name"`
	Listen              string              `json:"listen"`
	LocalAPI            string              `json:"local_api"`
	DataDir             string              `json:"data_dir"`
	IncomingDir         string              `json:"incoming_dir,omitempty"`
	ShareRoots          []string            `json:"share_roots,omitempty"`
	MaxDatasetBytes     int64               `json:"max_dataset_bytes,omitempty"`
	OpencodeCmd         string              `json:"opencode_cmd,omitempty"`
	WorkspaceDir        string              `json:"workspace_dir,omitempty"`
	SessionsFile        string              `json:"sessions_file,omitempty"`
	WakeMode            string              `json:"wake_mode,omitempty"`
	WakeRules           []WakeRule          `json:"wake_rules,omitempty"`
	SessionNameTemplate string              `json:"session_name_template,omitempty"`
	Network             *NetworkConfig      `json:"network,omitempty"`
	Update              *UpdateConfig       `json:"update,omitempty"`
	WaitMaxS            int                 `json:"wait_max_s,omitempty"`
	Peers               []Peer              `json:"peers"`
	RequireSignatures   bool                `json:"require_signatures,omitempty"`
	AllowPeers          []string            `json:"allow_peers,omitempty"`
	DenyPeers           []string            `json:"deny_peers,omitempty"`
	Groups              map[string][]string `json:"groups,omitempty"`
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var c Config
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if c.LocalAPI == "" {
		c.LocalAPI = "127.0.0.1:7422"
	}
	if c.WaitMaxS == 0 {
		c.WaitMaxS = 120
	}
	ApplyDefaults(&c)
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func ApplyDefaults(c *Config) {
	if c.LocalAPI == "" {
		c.LocalAPI = "127.0.0.1:7422"
	}
	if c.WaitMaxS == 0 {
		c.WaitMaxS = 120
	}
	if c.IncomingDir == "" && c.DataDir != "" {
		c.IncomingDir = filepath.Join(c.DataDir, "incoming")
	}
	if c.MaxDatasetBytes <= 0 {
		c.MaxDatasetBytes = int64(20) << 30
	}
	if c.SessionsFile == "" && c.DataDir != "" {
		c.SessionsFile = filepath.Join(filepath.Dir(c.DataDir), "sessions.json")
	}
	if c.Network != nil && c.Network.PollWaitS == 0 {
		c.Network.PollWaitS = 25
	}
}

func Save(path string, c *Config) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (c *Config) Validate() error {
	if c.Name == "" || strings.ContainsAny(c.Name, " \t\r\n") {
		return fmt.Errorf("config: invalid name %q", c.Name)
	}
	if c.DataDir == "" {
		return fmt.Errorf("config: data_dir is required")
	}
	if _, _, err := net.SplitHostPort(c.Listen); err != nil {
		return fmt.Errorf("config: invalid listen %q: %w", c.Listen, err)
	}
	if err := requireLoopback("local_api", c.LocalAPI); err != nil {
		return err
	}
	if c.WaitMaxS < 0 {
		return fmt.Errorf("config: wait_max_s must not be negative")
	}
	if c.MaxDatasetBytes < 0 {
		return fmt.Errorf("config: max_dataset_bytes must not be negative")
	}
	if c.Network != nil {
		u, err := url.Parse(c.Network.RelayURL)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("config: network.relay_url must be an https:// URL")
		}
		if !identity.ValidID(c.Network.RelayID) {
			return fmt.Errorf("config: network.relay_id must be a 26-character relay id")
		}
		for i, fb := range c.Network.Fallbacks {
			fu, err := url.Parse(fb.RelayURL)
			if err != nil || fu.Scheme != "https" || fu.Host == "" {
				return fmt.Errorf("config: network.fallbacks[%d].relay_url must be an https:// URL", i)
			}
			if !identity.ValidID(fb.RelayID) {
				return fmt.Errorf("config: network.fallbacks[%d].relay_id must be a 26-character relay id", i)
			}
		}
		if strings.TrimSpace(c.Network.NetworkToken) == "" {
			return fmt.Errorf("config: network.network_token is required")
		}
		if c.Network.PollWaitS < 0 || c.Network.PollWaitS > 25 {
			return fmt.Errorf("config: network.poll_wait_s must be between 0 and 25")
		}
	}
	if c.Update != nil {
		if ch := c.Update.Channel; ch != "" && ch != "stable" && ch != "beta" {
			return fmt.Errorf("config: update.channel must be stable or beta, got %q", ch)
		}
		if c.Update.CheckIntervalHours < 0 || c.Update.CheckIntervalHours > 168 {
			return fmt.Errorf("config: update.check_interval_hours must be between 0 and 168")
		}
		if c.Update.PublicKey != "" && !validUpdatePublicKey(c.Update.PublicKey) {
			return fmt.Errorf("config: update.public_key must be a base64 or hex-encoded 32-byte Ed25519 key")
		}
	}
	for _, r := range c.ShareRoots {
		if r == "" {
			return fmt.Errorf("config: share_roots must not contain an empty path")
		}
	}
	if c.WakeMode != "" && c.WakeMode != "shell" && c.WakeMode != "synthetic" {
		return fmt.Errorf("config: wake_mode must be shell or synthetic, got %q", c.WakeMode)
	}
	for _, r := range c.WakeRules {
		if strings.TrimSpace(r.Session) == "" {
			return fmt.Errorf("config: wake_rules[].session is required")
		}
		if r.Kind != "" && r.Kind != "message" && r.Kind != "command" && r.Kind != "reply" {
			return fmt.Errorf("config: wake_rules[].kind must be message, command or reply, got %q", r.Kind)
		}
	}
	if tpl := c.SessionNameTemplate; tpl != "" {
		if len(tpl) > 120 {
			return fmt.Errorf("config: session_name_template exceeds 120 characters")
		}
		if strings.IndexFunc(tpl, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
			return fmt.Errorf("config: session_name_template must not contain control characters")
		}
	}
	for _, p := range c.AllowPeers {
		if !validPeerListEntry(p) {
			return fmt.Errorf("config: invalid allow_peers entry %q", p)
		}
	}
	for _, p := range c.DenyPeers {
		if !validPeerListEntry(p) {
			return fmt.Errorf("config: invalid deny_peers entry %q", p)
		}
	}
	for group, members := range c.Groups {
		if !validPeerListEntry(group) {
			return fmt.Errorf("config: invalid group name %q", group)
		}
		if len(members) == 0 {
			return fmt.Errorf("config: group %q must have at least one member", group)
		}
		for _, m := range members {
			if !validPeerListEntry(m) {
				return fmt.Errorf("config: invalid member %q in group %q", m, group)
			}
		}
	}
	seen := map[string]bool{}
	for _, p := range c.Peers {
		if p.Name == "" || strings.ContainsAny(p.Name, " \t\r\n") {
			return fmt.Errorf("config: invalid peer name %q", p.Name)
		}
		if seen[p.Name] {
			return fmt.Errorf("config: duplicate peer name %q", p.Name)
		}
		seen[p.Name] = true
		if _, _, err := net.SplitHostPort(p.Addr); err != nil {
			return fmt.Errorf("config: invalid peer addr %q: %w", p.Addr, err)
		}
		if p.ID != "" && !identity.ValidID(p.ID) {
			return fmt.Errorf("config: invalid peer id %q for %q", p.ID, p.Name)
		}
	}
	return nil
}

func validPeerListEntry(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func validUpdatePublicKey(s string) bool {
	s = strings.TrimSpace(s)
	if b, err := base64.StdEncoding.DecodeString(s); err == nil && len(b) == ed25519.PublicKeySize {
		return true
	}
	if len(s) == 2*ed25519.PublicKeySize {
		if b, err := hex.DecodeString(s); err == nil && len(b) == ed25519.PublicKeySize {
			return true
		}
	}
	return false
}

func requireLoopback(field, addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("config: invalid %s %q: %w", field, addr, err)
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("config: %s must be a loopback address, got %q", field, addr)
	}
	return nil
}

// Resolve finds a peer by label or ID.
func (c *Config) Resolve(to string) (Peer, bool) {
	for _, p := range c.Peers {
		if p.Name == to || (p.ID != "" && p.ID == to) {
			return p, true
		}
	}
	return Peer{}, false
}

func TokenPath(dataDir string) string {
	return filepath.Join(dataDir, "local.token")
}
