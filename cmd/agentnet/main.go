package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Binary-Adventure/agent-net/internal/config"
	"github.com/Binary-Adventure/agent-net/internal/envelope"
	"github.com/Binary-Adventure/agent-net/internal/identity"
	"github.com/Binary-Adventure/agent-net/internal/localapi"
	"github.com/Binary-Adventure/agent-net/internal/mcp"
	"github.com/Binary-Adventure/agent-net/internal/node"
	"github.com/Binary-Adventure/agent-net/internal/relay"
	"github.com/Binary-Adventure/agent-net/internal/update"
)

func cmdVersion() int {
	fmt.Printf("agentnet %s %s/%s\n", envelope.Version, runtime.GOOS, runtime.GOARCH)
	return 0
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var code int
	switch os.Args[1] {
	case "version":
		code = cmdVersion()
	case "init":
		code = cmdInit(os.Args[2:])
	case "info":
		code = cmdInfo(os.Args[2:])
	case "trust":
		code = cmdTrust(os.Args[2:])
	case "run":
		code = cmdRun(os.Args[2:])
	case "mcp":
		code = cmdMCP(os.Args[2:])
	case "relay":
		code = cmdRelay(os.Args[2:])
	case "join":
		code = cmdJoin(os.Args[2:])
	case "update":
		code = cmdUpdate(os.Args[2:])
	case "doctor":
		code = cmdDoctor(os.Args[2:])
	case "send":
		code = cmdSend(os.Args[2:])
	case "wait":
		code = cmdWait(os.Args[2:])
	default:
		usage()
		code = 2
	}
	os.Exit(code)
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: agentnet <version|init|info|trust|run|mcp|relay|join|update|doctor|send|wait> [flags]")
}

func cmdUpdate(args []string) int {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	check := fs.Bool("check", false, "only print current/latest version")
	version := fs.String("version", "", "target release tag (default: latest GitHub release)")
	repo := fs.String("repo", update.DefaultRepo, "GitHub repo owner/name")
	force := fs.Bool("force", false, "reinstall even when already up to date")
	restart := fs.Bool("restart", true, "restart the agentnet daemon task after update")
	noRestart := fs.Bool("no-restart", false, "do not restart the daemon")
	dir := fs.String("dir", "", "install directory (default: directory of this executable)")
	cfgPath := fs.String("c", "", "config file for update.channel/update.public_key defaults")
	channel := fs.String("channel", "", "release channel: stable or beta")
	rollback := fs.Bool("rollback", false, "restore the newest previous version backup")
	pubkey := fs.String("pubkey", os.Getenv("AGENTNET_UPDATE_PUBKEY"), "Ed25519 public key (base64 or hex) to verify SHA256SUMS.sig")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	channelVal, pubkeyVal := *channel, *pubkey
	if channelVal == "" || pubkeyVal == "" {
		path := *cfgPath
		if path == "" {
			if runtime.GOOS == "windows" {
				if lad := os.Getenv("LOCALAPPDATA"); lad != "" {
					path = filepath.Join(lad, "agentnet", "config.json")
				}
			} else if home, err := os.UserHomeDir(); err == nil {
				path = filepath.Join(home, ".config", "agentnet", "config.json")
			}
		}
		if path != "" {
			if cfg, err := config.Load(path); err == nil && cfg.Update != nil {
				if channelVal == "" {
					channelVal = cfg.Update.Channel
				}
				if pubkeyVal == "" {
					pubkeyVal = cfg.Update.PublicKey
				}
			}
		}
	}
	installDir := *dir
	if installDir == "" {
		exe, err := os.Executable()
		if err != nil {
			fmt.Fprintln(os.Stderr, "update: locate executable:", err)
			return 1
		}
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		installDir = filepath.Dir(exe)
	}
	if *rollback {
		name, err := update.Rollback(installDir)
		if err != nil {
			fmt.Fprintln(os.Stderr, "update:", err)
			return 1
		}
		fmt.Printf("rolled back to %s\n", name)
		if *restart && !*noRestart {
			if restarted, err := update.RestartDaemon(); err != nil {
				fmt.Fprintln(os.Stderr, "update: restart failed:", err)
			} else if restarted {
				fmt.Println("daemon restarted")
			}
		}
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	res, err := update.Update(ctx, update.Options{
		Repo:           *repo,
		CurrentVersion: envelope.Version,
		Version:        *version,
		Channel:        channelVal,
		InstallDir:     installDir,
		CheckOnly:      *check,
		Force:          *force,
		Restart:        *restart && !*noRestart,
		PublicKey:      pubkeyVal,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "update:", err)
		return 1
	}
	if *check {
		fmt.Printf("current=%s latest=%s update_available=%t\n", res.Current, res.Latest, res.UpdateAvailable)
		return 0
	}
	fmt.Printf("%s: current=%s latest=%s\n", res.Message, res.Current, res.Latest)
	if res.Updated {
		fmt.Printf("exe: %s restarted=%t\n", res.ExePath, res.Restarted)
	}
	return 0
}

func deriveRelayURL(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "https://" + listen
	}
	if ip := net.ParseIP(host); host != "" && (ip == nil || !ip.IsUnspecified()) {
		return "https://" + net.JoinHostPort(host, port)
	}
	addrs, err := net.InterfaceAddrs()
	if err == nil {
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok {
				if ip4 := ipn.IP.To4(); ip4 != nil && !ip4.IsLoopback() {
					return "https://" + net.JoinHostPort(ip4.String(), port)
				}
			}
		}
	}
	return "https://" + net.JoinHostPort("127.0.0.1", port)
}

func cmdRelay(args []string) int {
	fs := flag.NewFlagSet("relay", flag.ContinueOnError)
	cfgPath := fs.String("c", "", "relay config file")
	printID := fs.Bool("print-id", false, "initialize identity if needed, print relay id and exit")
	printInvite := fs.Bool("invite", false, "print an invite code for nodes and exit")
	inviteURL := fs.String("url", "", "relay public URL for -invite (overrides config public_url)")
	ttlHours := fs.Int("ttl-hours", 0, "invite lifetime in hours for -invite (0 = never expires)")
	oneTime := fs.Bool("one-time", false, "invite can be used only once")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *cfgPath == "" {
		fmt.Fprintln(os.Stderr, "relay: -c relay.json required")
		return 2
	}
	if *ttlHours < 0 {
		fmt.Fprintln(os.Stderr, "relay: -ttl-hours must not be negative")
		return 2
	}
	cfg, err := relay.LoadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "relay config:", err)
		return 1
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	srv, err := relay.NewServer(cfg, logger)
	if err != nil {
		fmt.Fprintln(os.Stderr, "relay:", err)
		return 1
	}
	if *printID {
		fmt.Println(srv.ID())
		srv.Close()
		return 0
	}
	if *printInvite {
		relayURL := *inviteURL
		if relayURL == "" {
			relayURL = cfg.PublicURL
		}
		if relayURL == "" {
			relayURL = deriveRelayURL(cfg.Listen)
		}
		inv := relay.Invite{V: 1, RelayURL: relayURL, RelayID: srv.ID(), NetworkToken: cfg.NetworkToken}
		if *ttlHours > 0 {
			inv.ExpiresAt = time.Now().Add(time.Duration(*ttlHours) * time.Hour).Unix()
		}
		if *oneTime {
			inv.OneTime = true
			inv.ID = relay.NewInviteID()
		}
		if inv.OneTime {
			if err := relay.RegisterInvite(cfg.DataDir, inv.ID, inv.ExpiresAt); err != nil {
				srv.Close()
				fmt.Fprintln(os.Stderr, "relay invite:", err)
				return 1
			}
		}
		code, err := relay.EncodeInvite(inv)
		srv.Close()
		if err != nil {
			fmt.Fprintln(os.Stderr, "relay invite:", err)
			return 1
		}
		fmt.Println(code)
		return 0
	}
	fmt.Printf("relay_id: %s\n", srv.ID())
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := srv.Start(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "relay:", err)
		return 1
	}
	logger.Info("agentnet relay running", "id", srv.ID(), "listen", srv.Addr(), "ttl_hours", cfg.MessageTTLHours, "max_envelopes", cfg.MaxEnvelopesPerNode, "max_bytes", cfg.MaxEnvelopeBytes)
	<-ctx.Done()
	srv.Close()
	return 0
}

func defaultConfigPath() string {
	if runtime.GOOS == "windows" {
		if la := os.Getenv("LOCALAPPDATA"); la != "" {
			return filepath.Join(la, "agentnet", "config.json")
		}
	}
	if dir, err := os.UserConfigDir(); err == nil {
		return filepath.Join(dir, "agentnet", "config.json")
	}
	return "config.json"
}

func sanitizeNodeName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		default:
			return '-'
		}
	}, s)
	s = strings.Trim(s, "-")
	if s == "" {
		return "node"
	}
	if len(s) > 32 {
		s = s[:32]
	}
	return s
}

func cmdJoin(args []string) int {
	fs := flag.NewFlagSet("join", flag.ContinueOnError)
	cfgPath := fs.String("c", "", "config file (default: per-user agentnet config path)")
	name := fs.String("name", "", "node name for a new config (default: hostname)")
	listen := fs.String("listen", "127.0.0.1:7420", "listen address for a new config")
	dataDir := fs.String("data-dir", "", "data dir for a new config")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "join: usage: agentnet join [-c config.json] [-name name] <invite>")
		return 2
	}
	inv, err := relay.ParseInvite(fs.Arg(0))
	if err != nil {
		fmt.Fprintln(os.Stderr, "join:", err)
		return 1
	}
	path := *cfgPath
	if path == "" {
		path = defaultConfigPath()
	}
	var cfg *config.Config
	if _, statErr := os.Stat(path); statErr == nil {
		cfg, err = config.Load(path)
		if err != nil {
			fmt.Fprintln(os.Stderr, "config:", err)
			return 1
		}
		if *name != "" {
			cfg.Name = sanitizeNodeName(*name)
			if cfg.Name != *name {
				fmt.Fprintf(os.Stderr, "join: using sanitized node name %q\n", cfg.Name)
			}
		}
	} else if os.IsNotExist(statErr) {
		n := *name
		if n == "" {
			if h, herr := os.Hostname(); herr == nil {
				n = h
			}
		}
		n = sanitizeNodeName(n)
		dir := filepath.Dir(path)
		dd := *dataDir
		if dd == "" {
			dd = filepath.Join(dir, "data")
		}
		cfg = &config.Config{
			Name:     n,
			Listen:   *listen,
			LocalAPI: "127.0.0.1:7422",
			DataDir:  dd,
			WaitMaxS: 120,
			Peers:    []config.Peer{},
		}
	} else {
		fmt.Fprintln(os.Stderr, "config:", statErr)
		return 1
	}
	cfg.Network = &config.NetworkConfig{
		RelayURL:     inv.RelayURL,
		RelayID:      inv.RelayID,
		NetworkToken: inv.NetworkToken,
		PollWaitS:    25,
	}
	config.ApplyDefaults(cfg)
	if err := cfg.Validate(); err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		return 1
	}
	ident, err := identity.Load(cfg.DataDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "identity:", err)
		return 1
	}
	if ident == nil {
		ident, err = identity.Init(cfg.DataDir)
		if err != nil {
			fmt.Fprintln(os.Stderr, "identity init:", err)
			return 1
		}
	}
	client, err := relay.NewClient(cfg.Network, ident.ID)
	if err != nil {
		fmt.Fprintln(os.Stderr, "join:", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	info, err := client.Info(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "join: relay unreachable or wrong relay_id:", err)
		return 1
	}
	if info.RelayID != inv.RelayID {
		fmt.Fprintf(os.Stderr, "join: relay id mismatch: got %s, want %s\n", info.RelayID, inv.RelayID)
		return 1
	}
	var nodes []relay.NodeView
	if inv.ID != "" {
		nodes, err = client.Join(ctx, cfg.Name, inv.ID)
	} else {
		nodes, err = client.Join(ctx, cfg.Name)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "join: relay rejected join:", err)
		return 1
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		fmt.Fprintln(os.Stderr, "join: create config dir:", err)
		return 1
	}
	if err := config.Save(path, cfg); err != nil {
		fmt.Fprintln(os.Stderr, "join: save config:", err)
		return 1
	}
	fmt.Printf("joined: name=%s id=%s\n", cfg.Name, ident.ID)
	fmt.Printf("relay: %s id=%s nodes=%d\n", inv.RelayURL, inv.RelayID, len(nodes))
	fmt.Printf("config: %s\n", path)
	if cfg.OpencodeCmd == "" {
		fmt.Fprintln(os.Stderr, "warning: opencode_cmd is empty; incoming agent-net messages will not wake an OpenCode session until opencode_cmd and workspace_dir are configured")
	}
	fmt.Printf("next: agentnet run -c %q\n", path)
	return 0
}

func cmdMCP(args []string) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	cfgPath := fs.String("c", "", "config file")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *cfgPath == "" {
		fmt.Fprintln(os.Stderr, "mcp: -c config.json required")
		return 2
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		return 1
	}
	srv := mcp.New(cfg, os.Stdin, os.Stdout, os.Stderr)
	if err := srv.Run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "mcp:", err)
		return 1
	}
	return 0
}

func cmdInit(args []string) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	cfgPath := fs.String("c", "", "config file")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *cfgPath == "" {
		fmt.Fprintln(os.Stderr, "init: -c config.json required")
		return 2
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		return 1
	}
	id, err := identity.Init(cfg.DataDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "init:", err)
		return 1
	}
	fmt.Printf("id: %s\n", id.ID)
	fmt.Printf("name: %s\n", cfg.Name)
	fmt.Printf("data_dir: %s\n", cfg.DataDir)
	return 0
}

func cmdInfo(args []string) int {
	fs := flag.NewFlagSet("info", flag.ContinueOnError)
	cfgPath := fs.String("c", "", "config file")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *cfgPath == "" {
		fmt.Fprintln(os.Stderr, "info: -c config.json required")
		return 2
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		return 1
	}
	id, err := identity.Load(cfg.DataDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "identity:", err)
		return 1
	}
	if id == nil {
		fmt.Fprintln(os.Stderr, "info: no identity in data_dir; run `agentnet init -c <config>` first")
		return 1
	}
	fmt.Printf("id: %s\n", id.ID)
	fmt.Printf("name: %s\n", cfg.Name)
	fmt.Printf("listen: %s\n", cfg.Listen)
	fmt.Printf("local_api: %s\n", cfg.LocalAPI)
	fmt.Printf("data_dir: %s\n", cfg.DataDir)
	fmt.Printf("version: %s\n", envelope.Version)
	if st, err := update.ReadStatus(cfg.DataDir); err == nil && st.Checked {
		fmt.Printf("latest: %s\n", st.Latest)
		fmt.Printf("update_available: %t\n", st.UpdateAvailable)
		fmt.Printf("update_checked_at: %s\n", st.CheckedAt)
	} else {
		fmt.Println("update_check: no background check result yet")
	}
	for _, p := range cfg.Peers {
		fmt.Printf("peer: %s id=%s addr=%s\n", p.Name, p.ID, p.Addr)
	}
	return 0
}

func cmdTrust(args []string) int {
	fs := flag.NewFlagSet("trust", flag.ContinueOnError)
	cfgPath := fs.String("c", "", "config file")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *cfgPath == "" || fs.NArg() != 3 {
		fmt.Fprintln(os.Stderr, "trust: usage: agentnet trust -c config.json <peer-id> <name> <addr>")
		return 2
	}
	peerID, name, addr := fs.Arg(0), fs.Arg(1), fs.Arg(2)
	if !identity.ValidID(peerID) {
		fmt.Fprintln(os.Stderr, "trust: invalid peer id (want 26 lowercase base32 chars)")
		return 2
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		fmt.Fprintln(os.Stderr, "trust: invalid addr:", err)
		return 2
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		return 1
	}
	updated := false
	for i, p := range cfg.Peers {
		if p.ID == peerID && p.Name != name {
			fmt.Fprintf(os.Stderr, "trust: id is already trusted as %q\n", p.Name)
			return 1
		}
		if p.Name == name {
			cfg.Peers[i].ID = peerID
			cfg.Peers[i].Addr = addr
			updated = true
		}
	}
	if !updated {
		cfg.Peers = append(cfg.Peers, config.Peer{Name: name, ID: peerID, Addr: addr})
	}
	if err := cfg.Validate(); err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		return 1
	}
	if err := config.Save(*cfgPath, cfg); err != nil {
		fmt.Fprintln(os.Stderr, "save config:", err)
		return 1
	}
	fmt.Printf("trusted: %s id=%s addr=%s\n", name, peerID, addr)
	return 0
}

func cmdRun(args []string) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	cfgPath := fs.String("c", "", "config file")
	logFormat := fs.String("log-format", "text", "log format: text or json")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *cfgPath == "" {
		fmt.Fprintln(os.Stderr, "run: -c config.json required")
		return 2
	}
	var handler slog.Handler
	switch *logFormat {
	case "text", "":
		handler = slog.NewTextHandler(os.Stderr, nil)
	case "json":
		handler = slog.NewJSONHandler(os.Stderr, nil)
	default:
		fmt.Fprintln(os.Stderr, "run: -log-format must be text or json")
		return 2
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		return 1
	}
	logger := slog.New(handler)
	n, err := node.New(cfg, logger)
	if err != nil {
		fmt.Fprintln(os.Stderr, "node:", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := n.Start(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "start:", err)
		return 1
	}
	logger.Info("agentnet running", "name", cfg.Name, "listen", n.Addr(), "local_api", n.LocalAPIAddr())
	checker := &update.Checker{Logger: logger, CurrentVersion: envelope.Version, StatusPath: update.StatusPath(cfg.DataDir)}
	if cfg.Update != nil {
		if cfg.Update.CheckIntervalHours > 0 {
			checker.Interval = time.Duration(cfg.Update.CheckIntervalHours) * time.Hour
		}
		checker.Channel = cfg.Update.Channel
	}
	go checker.Run(ctx)
	<-ctx.Done()
	n.Close()
	return 0
}

func cmdSend(args []string) int {
	fs := flag.NewFlagSet("send", flag.ContinueOnError)
	cfgPath := fs.String("c", "", "config file")
	to := fs.String("to", "", "peer name or id")
	kind := fs.String("kind", "message", "message|command|reply")
	mailbox := fs.String("mailbox", "default", "mailbox")
	thread := fs.String("thread", "", "thread id")
	replyTo := fs.String("reply-to", "", "message id being replied to")
	method := fs.String("method", "", "call a remote method as a request (e.g. sys.ping)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *cfgPath == "" || *to == "" {
		fmt.Fprintln(os.Stderr, "send: -c config.json and -to peer required")
		return 2
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		return 1
	}
	if *method != "" {
		n, err := node.New(cfg, nil)
		if err != nil {
			fmt.Fprintln(os.Stderr, "node:", err)
			return 1
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		raw, err := n.Request(ctx, *to, *method, nil)
		if err != nil {
			fmt.Fprintln(os.Stderr, "send:", err)
			return 1
		}
		fmt.Println(string(raw))
		return 0
	}
	text := strings.Join(fs.Args(), " ")
	if text == "" {
		fmt.Fprintln(os.Stderr, "send: message text required")
		return 2
	}
	token, err := localapi.LoadToken(cfg.DataDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "send: daemon not running?", err)
		return 1
	}
	client := localapi.NewClient("http://"+cfg.LocalAPI, token)
	payload := map[string]any{
		"to":      *to,
		"text":    text,
		"kind":    *kind,
		"mailbox": *mailbox,
	}
	if *thread != "" {
		payload["thread"] = *thread
	}
	if *replyTo != "" {
		payload["reply_to"] = *replyTo
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	raw, err := client.Call(ctx, "msg_send", payload)
	if err != nil {
		fmt.Fprintln(os.Stderr, "send:", err)
		return 1
	}
	fmt.Println(string(raw))
	return 0
}

func cmdWait(args []string) int {
	fs := flag.NewFlagSet("wait", flag.ContinueOnError)
	cfgPath := fs.String("c", "", "config file")
	mailbox := fs.String("mailbox", "default", "mailbox")
	thread := fs.String("thread", "", "thread id filter")
	timeoutS := fs.Int("timeout", 60, "wait timeout in seconds")
	max := fs.Int("max", 10, "max messages")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *cfgPath == "" {
		fmt.Fprintln(os.Stderr, "wait: -c config.json required")
		return 2
	}
	if *timeoutS <= 0 {
		fmt.Fprintln(os.Stderr, "wait: -timeout must be positive")
		return 2
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		return 1
	}
	token, err := localapi.LoadToken(cfg.DataDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "wait: daemon not running?", err)
		return 1
	}
	client := localapi.NewClient("http://"+cfg.LocalAPI, token)
	payload := map[string]any{
		"mailbox":   *mailbox,
		"timeout_s": *timeoutS,
		"max":       *max,
	}
	if *thread != "" {
		payload["thread"] = *thread
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(*timeoutS+10)*time.Second)
	defer cancel()
	raw, err := client.Call(ctx, "inbox_wait", payload)
	if err != nil {
		fmt.Fprintln(os.Stderr, "wait:", err)
		return 1
	}
	fmt.Println(string(raw))
	return 0
}
