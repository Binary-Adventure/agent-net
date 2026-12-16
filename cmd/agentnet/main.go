package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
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
	fmt.Fprintln(os.Stderr, "usage: agentnet <version|init|info|trust|run|mcp|relay|send|wait> [flags]")
}

func cmdRelay(args []string) int {
	fs := flag.NewFlagSet("relay", flag.ContinueOnError)
	cfgPath := fs.String("c", "", "relay config file")
	printID := fs.Bool("print-id", false, "initialize identity if needed, print relay id and exit")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *cfgPath == "" {
		fmt.Fprintln(os.Stderr, "relay: -c relay.json required")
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
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *cfgPath == "" {
		fmt.Fprintln(os.Stderr, "run: -c config.json required")
		return 2
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		return 1
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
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
