package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Binary-Adventure/agent-net/internal/config"
	"github.com/Binary-Adventure/agent-net/internal/identity"
	"github.com/Binary-Adventure/agent-net/internal/relay"
)

func startTestRelay(t *testing.T, token string) *relay.Server {
	t.Helper()
	srv, err := relay.NewServer(&relay.Config{
		Listen:          "127.0.0.1:0",
		DataDir:         t.TempDir(),
		NetworkToken:    token,
		MessageTTLHours: 1,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("relay.NewServer: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("relay.Start: %v", err)
	}
	t.Cleanup(srv.Close)
	return srv
}

func TestJoinCreatesAndUpdatesConfig(t *testing.T) {
	srv := startTestRelay(t, "join-token")
	code, err := relay.EncodeInvite(relay.Invite{
		V:            1,
		RelayURL:     "https://" + srv.Addr(),
		RelayID:      srv.ID(),
		NetworkToken: "join-token",
		Name:         "friends",
	})
	if err != nil {
		t.Fatalf("EncodeInvite: %v", err)
	}
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "nested", "config.json")
	if rc := cmdJoin([]string{"-c", cfgPath, "-name", "friend", "-listen", "127.0.0.1:0", code}); rc != 0 {
		t.Fatalf("cmdJoin new config exit = %d", rc)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("Load joined config: %v", err)
	}
	if cfg.Name != "friend" || cfg.Network == nil || cfg.Network.RelayURL != "https://"+srv.Addr() ||
		cfg.Network.RelayID != srv.ID() || cfg.Network.NetworkToken != "join-token" {
		t.Fatalf("joined config = %+v network=%+v", cfg, cfg.Network)
	}
	if cfg.Listen != "127.0.0.1:0" || cfg.LocalAPI != "127.0.0.1:7422" || cfg.WaitMaxS != 120 || len(cfg.Peers) != 0 {
		t.Fatalf("new config defaults = %+v", cfg)
	}
	if id, err := identity.Load(cfg.DataDir); err != nil || id == nil || !identity.ValidID(id.ID) {
		t.Fatalf("identity after join = %v, %v", id, err)
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, identity.KeyFile)); err != nil {
		t.Fatalf("identity key file missing: %v", err)
	}

	// Existing config keeps its custom fields; join only updates the network block.
	cfg.OpencodeCmd = `C:\custom\opencode.exe`
	cfg.WorkspaceDir = `C:\custom\workspace`
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	if rc := cmdJoin([]string{"-c", cfgPath, code}); rc != 0 {
		t.Fatalf("cmdJoin existing config exit = %d", rc)
	}
	cfg2, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.OpencodeCmd != cfg.OpencodeCmd || cfg2.WorkspaceDir != cfg.WorkspaceDir || cfg2.Name != "friend" || cfg2.Network == nil || cfg2.Network.RelayID != srv.ID() {
		t.Fatalf("existing config after rejoin = %+v", cfg2)
	}
}

func TestJoinRejectsBadInviteAndWrongRelay(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if rc := cmdJoin([]string{"-c", cfgPath, "not-an-invite"}); rc == 0 {
		t.Fatalf("cmdJoin accepted bad invite")
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatalf("bad invite created config file: %v", err)
	}
	srv := startTestRelay(t, "real-token")
	code, err := relay.EncodeInvite(relay.Invite{V: 1, RelayURL: "https://" + srv.Addr(), RelayID: srv.ID(), NetworkToken: "wrong-token"})
	if err != nil {
		t.Fatal(err)
	}
	if rc := cmdJoin([]string{"-c", cfgPath, "-name", "friend", code}); rc == 0 {
		t.Fatalf("cmdJoin with wrong network token succeeded")
	}
}

func TestDeriveRelayURL(t *testing.T) {
	if got := deriveRelayURL("10.1.2.3:8443"); got != "https://10.1.2.3:8443" {
		t.Fatalf("deriveRelayURL explicit = %q", got)
	}
	if got := deriveRelayURL("127.0.0.1:8443"); got != "https://127.0.0.1:8443" {
		t.Fatalf("deriveRelayURL loopback = %q", got)
	}
}

func TestRelayInviteCommand(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "relay.json")
	if err := os.WriteFile(cfgPath, []byte(`{"listen":"127.0.0.1:0","data_dir":"`+filepath.ToSlash(filepath.Join(dir, "data"))+`","network_token":"tok","public_url":"https://203.0.113.5:8443"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if rc := cmdRelay([]string{"-c", cfgPath, "-invite"}); rc != 0 {
		t.Fatalf("cmdRelay -invite exit = %d", rc)
	}
}

func captureStdout(t *testing.T, fn func() int) (string, int) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	code := fn()
	w.Close()
	os.Stdout = old
	data, _ := io.ReadAll(r)
	r.Close()
	return string(data), code
}

func TestRelayInviteOneTimeFlag(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	cfgPath := filepath.Join(dir, "relay.json")
	if err := os.WriteFile(cfgPath, []byte(`{"listen":"127.0.0.1:0","data_dir":"`+filepath.ToSlash(dataDir)+`","network_token":"tok","public_url":"https://203.0.113.5:8443"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out, rc := captureStdout(t, func() int {
		return cmdRelay([]string{"-c", cfgPath, "-invite", "-one-time", "-ttl-hours", "1"})
	})
	if rc != 0 {
		t.Fatalf("cmdRelay -invite -one-time exit = %d", rc)
	}
	inv, err := relay.ParseInvite(strings.TrimSpace(out))
	if err != nil {
		t.Fatalf("ParseInvite(%q): %v", out, err)
	}
	if !inv.OneTime || len(inv.ID) != 32 || inv.ExpiresAt <= time.Now().Unix() {
		t.Fatalf("one-time invite = %+v", inv)
	}
	records, err := os.ReadFile(filepath.Join(dataDir, "invites.json"))
	if err != nil || !strings.Contains(string(records), inv.ID) {
		t.Fatalf("invites.json = %q, %v; want id %s", records, err, inv.ID)
	}
}
