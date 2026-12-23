package config

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testPeerID = "aaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestValidate(t *testing.T) {
	base := func() *Config {
		return &Config{
			Name:     "a",
			Listen:   "127.0.0.1:0",
			LocalAPI: "127.0.0.1:0",
			DataDir:  t.TempDir(),
			WaitMaxS: 120,
			Peers:    []Peer{{Name: "b", Addr: "127.0.0.1:7420"}},
		}
	}
	if err := base().Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}

	// IPv6 loopback listen and local_api are accepted.
	v6 := base()
	v6.Listen = "[::1]:7420"
	v6.LocalAPI = "[::1]:7422"
	if err := v6.Validate(); err != nil {
		t.Fatalf("IPv6 loopback config rejected: %v", err)
	}

	// Valid relay fallback entries are accepted.
	fb := base()
	fb.Network = &NetworkConfig{
		RelayURL:     "https://relay1:8443",
		RelayID:      testPeerID,
		NetworkToken: "t",
		Fallbacks: []RelayFallback{
			{RelayURL: "https://relay2:8443", RelayID: "bbbbbbbbbbbbbbbbbbbbbbbbbb"},
			{RelayURL: "https://[2001:db8::1]:8443", RelayID: "cccccccccccccccccccccccccc"},
		},
	}
	if err := fb.Validate(); err != nil {
		t.Fatalf("valid relay fallback config rejected: %v", err)
	}
	for name, bad := range map[string]RelayFallback{
		"http fallback url":     {RelayURL: "http://relay2:8443", RelayID: testPeerID},
		"fallback missing host": {RelayURL: "https://", RelayID: testPeerID},
		"fallback url garbage":  {RelayURL: "://bad", RelayID: testPeerID},
		"short fallback id":     {RelayURL: "https://relay2:8443", RelayID: "short"},
		"uppercase fallback id": {RelayURL: "https://relay2:8443", RelayID: "BBBBBBBBBBBBBBBBBBBBBBBBBB"},
		"missing fallback id":   {RelayURL: "https://relay2:8443"},
	} {
		c := base()
		c.Network = &NetworkConfig{
			RelayURL:     "https://relay1:8443",
			RelayID:      testPeerID,
			NetworkToken: "t",
			Fallbacks:    []RelayFallback{bad},
		}
		if err := c.Validate(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}

	// LAN listen and peer with a valid ID are syntactically valid; TLS is
	// enforced in node.New.
	lan := base()
	lan.Listen = "192.168.1.10:7420"
	lan.Peers[0] = Peer{Name: "b", ID: testPeerID, Addr: "192.168.1.11:7420"}
	lan.Groups = map[string][]string{"team": {"b", testPeerID}}
	if err := lan.Validate(); err != nil {
		t.Fatalf("LAN config rejected by Validate: %v", err)
	}

	cases := []struct {
		name string
		edit func(*Config)
	}{
		{"non-loopback local api", func(c *Config) { c.LocalAPI = "192.168.1.10:7422" }},
		{"zero local api host", func(c *Config) { c.LocalAPI = "0.0.0.0:7422" }},
		{"invalid listen", func(c *Config) { c.Listen = "127.0.0.1" }},
		{"invalid peer addr", func(c *Config) { c.Peers[0].Addr = "127.0.0.1" }},
		{"invalid peer id", func(c *Config) { c.Peers[0].ID = "peerid" }},
		{"uppercase peer id", func(c *Config) { c.Peers[0].ID = "AAAAAAAAAAAAAAAAAAAAAAAAAA" }},
		{"empty name", func(c *Config) { c.Name = "" }},
		{"name with space", func(c *Config) { c.Name = "a b" }},
		{"missing data dir", func(c *Config) { c.DataDir = "" }},
		{"duplicate peer", func(c *Config) { c.Peers = append(c.Peers, c.Peers[0]) }},
		{"negative wait max", func(c *Config) { c.WaitMaxS = -1 }},
		{"bad relay url", func(c *Config) {
			c.Network = &NetworkConfig{RelayURL: "http://relay:8443", RelayID: testPeerID, NetworkToken: "t"}
		}},
		{"bad relay id", func(c *Config) {
			c.Network = &NetworkConfig{RelayURL: "https://relay:8443", RelayID: "bad", NetworkToken: "t"}
		}},
		{"missing relay token", func(c *Config) {
			c.Network = &NetworkConfig{RelayURL: "https://relay:8443", RelayID: testPeerID}
		}},
		{"relay poll wait too big", func(c *Config) {
			c.Network = &NetworkConfig{RelayURL: "https://relay:8443", RelayID: testPeerID, NetworkToken: "t", PollWaitS: 60}
		}},
		{"empty allow peer", func(c *Config) { c.AllowPeers = []string{""} }},
		{"allow peer with space", func(c *Config) { c.AllowPeers = []string{"a b"} }},
		{"deny peer with control char", func(c *Config) { c.DenyPeers = []string{"a\nb"} }},
		{"empty deny peer", func(c *Config) { c.DenyPeers = []string{""} }},
		{"empty group name", func(c *Config) { c.Groups = map[string][]string{"": {"b"}} }},
		{"group name with space", func(c *Config) { c.Groups = map[string][]string{"a b": {"b"}} }},
		{"group name with control char", func(c *Config) { c.Groups = map[string][]string{"a\nb": {"b"}} }},
		{"group without members", func(c *Config) { c.Groups = map[string][]string{"team": {}} }},
		{"group empty member", func(c *Config) { c.Groups = map[string][]string{"team": {"b", ""}} }},
		{"group member with space", func(c *Config) { c.Groups = map[string][]string{"team": {"b c"}} }},
		{"group member with control char", func(c *Config) { c.Groups = map[string][]string{"team": {"b\tc"}} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := base()
			tc.edit(c)
			if err := c.Validate(); err == nil {
				t.Fatalf("Validate() = nil, want error")
			}
		})
	}
}

func TestValidateUpdate(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.StdEncoding.EncodeToString(pub)
	hexKey := hex.EncodeToString(pub)
	base := func() *Config {
		return &Config{
			Name:     "a",
			Listen:   "127.0.0.1:0",
			LocalAPI: "127.0.0.1:0",
			DataDir:  t.TempDir(),
			WaitMaxS: 120,
			Peers:    []Peer{},
		}
	}
	valid := []UpdateConfig{
		{},
		{Channel: "stable", CheckIntervalHours: 1, PublicKey: b64},
		{Channel: "beta", CheckIntervalHours: 168, PublicKey: "  " + hexKey + " "},
	}
	for i, u := range valid {
		c := base()
		u := u
		c.Update = &u
		if err := c.Validate(); err != nil {
			t.Errorf("valid update config %d rejected: %v", i, err)
		}
	}
	invalid := []UpdateConfig{
		{Channel: "nightly"},
		{CheckIntervalHours: -1},
		{CheckIntervalHours: 169},
		{PublicKey: "not-a-key"},
		{PublicKey: base64.StdEncoding.EncodeToString([]byte("short"))},
		{PublicKey: hexKey[:62]},
	}
	for i, u := range invalid {
		c := base()
		u := u
		c.Update = &u
		if err := c.Validate(); err == nil {
			t.Errorf("invalid update config %d accepted: %+v", i, u)
		}
	}
}

func TestValidateWakeConfig(t *testing.T) {
	base := func() *Config {
		return &Config{
			Name:     "a",
			Listen:   "127.0.0.1:0",
			LocalAPI: "127.0.0.1:0",
			DataDir:  t.TempDir(),
			WaitMaxS: 120,
			Peers:    []Peer{},
		}
	}
	valid := []func(*Config){
		func(c *Config) { c.WakeMode = "" },
		func(c *Config) { c.WakeMode = "shell" },
		func(c *Config) { c.WakeMode = "synthetic" },
		func(c *Config) {
			c.WakeRules = []WakeRule{
				{Session: "new"},
				{From: "pc-b", Kind: "command", ThreadPrefix: "t-", Session: "alpha"},
			}
		},
		func(c *Config) { c.SessionNameTemplate = "agentnet-{peer}-{timestamp}" },
	}
	for i, edit := range valid {
		c := base()
		edit(c)
		if err := c.Validate(); err != nil {
			t.Errorf("valid wake config %d rejected: %v", i, err)
		}
	}
	invalid := []func(*Config){
		func(c *Config) { c.WakeMode = "other" },
		func(c *Config) { c.WakeRules = []WakeRule{{From: "pc-b"}} },
		func(c *Config) { c.WakeRules = []WakeRule{{Session: "   "}} },
		func(c *Config) { c.WakeRules = []WakeRule{{Kind: "dataset", Session: "new"}} },
		func(c *Config) { c.SessionNameTemplate = "line\nbreak" },
		func(c *Config) { c.SessionNameTemplate = strings.Repeat("x", 121) },
	}
	for i, edit := range invalid {
		c := base()
		edit(c)
		if err := c.Validate(); err == nil {
			t.Errorf("invalid wake config %d accepted", i)
		}
	}
}

func TestLoadDefaultsAndResolve(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	dataDir := filepath.Join(dir, "data")
	quoted, err := json.Marshal(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	raw := `{"name":"a","listen":"127.0.0.1:0","data_dir":` + string(quoted) + `,"peers":[{"name":"b","id":"` + testPeerID + `","addr":"127.0.0.1:7420"}]}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.LocalAPI != "127.0.0.1:7422" {
		t.Errorf("LocalAPI default = %q", c.LocalAPI)
	}
	if c.WaitMaxS != 120 {
		t.Errorf("WaitMaxS default = %d", c.WaitMaxS)
	}
	if p, ok := c.Resolve("b"); !ok || p.Name != "b" {
		t.Errorf("Resolve(name) = %v, %v", p, ok)
	}
	if p, ok := c.Resolve(testPeerID); !ok || p.Name != "b" {
		t.Errorf("Resolve(id) = %v, %v", p, ok)
	}
	if _, ok := c.Resolve("nope"); ok {
		t.Errorf("Resolve(nope) succeeded")
	}
}
