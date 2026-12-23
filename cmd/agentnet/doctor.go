package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Binary-Adventure/agent-net/internal/config"
	"github.com/Binary-Adventure/agent-net/internal/envelope"
	"github.com/Binary-Adventure/agent-net/internal/identity"
	"github.com/Binary-Adventure/agent-net/internal/localapi"
	"github.com/Binary-Adventure/agent-net/internal/relay"
	"github.com/Binary-Adventure/agent-net/internal/update"
)

func cmdDoctor(args []string) int {
	return runDoctor(args, os.Stdout)
}

func runDoctor(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	cfgPath := fs.String("c", "", "config file")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *cfgPath == "" {
		fmt.Fprintln(os.Stderr, "doctor: -c config.json required")
		return 2
	}
	failed := false
	report := func(level, check, detail string) {
		fmt.Fprintf(out, "%s %s: %s\n", level, check, detail)
		if level == "FAIL" {
			failed = true
		}
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		report("FAIL", "config", err.Error())
		return 1
	}
	ident, err := identity.Load(cfg.DataDir)
	if err != nil {
		report("FAIL", "identity", err.Error())
		return 1
	}
	if ident == nil {
		report("FAIL", "identity", "no identity in data_dir; run `agentnet init -c <config>`")
		return 1
	}
	report("OK", "config", fmt.Sprintf("name=%s id=%s", cfg.Name, ident.ID))

	if st, err := update.ReadStatus(cfg.DataDir); err == nil && st.Checked {
		report("OK", "update", fmt.Sprintf("version=%s latest=%s update_available=%t checked_at=%s", envelope.Version, st.Latest, st.UpdateAvailable, st.CheckedAt))
	} else {
		report("WARN", "update", "no background check result yet")
	}

	if token, err := localapi.LoadToken(cfg.DataDir); err != nil {
		report("WARN", "local_api", "daemon not running: "+err.Error())
	} else {
		url := "http://" + cfg.LocalAPI + "/local/v1/health"
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			report("WARN", "local_api", err.Error())
		} else {
			req.Header.Set("Authorization", "Bearer "+token)
			hc := &http.Client{Timeout: 2 * time.Second}
			resp, err := hc.Do(req)
			if err != nil {
				report("WARN", "local_api", "unreachable: "+err.Error())
			} else {
				data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
				resp.Body.Close()
				var health struct {
					OK bool `json:"ok"`
				}
				if resp.StatusCode != http.StatusOK || json.Unmarshal(data, &health) != nil || !health.OK {
					report("WARN", "local_api", fmt.Sprintf("unexpected health response: HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(data))))
				} else {
					report("OK", "local_api", "healthy at "+cfg.LocalAPI)
				}
			}
		}
	}

	if conn, err := net.DialTimeout("tcp", cfg.Listen, 500*time.Millisecond); err != nil {
		report("WARN", "listen", "not listening on "+cfg.Listen)
	} else {
		conn.Close()
		report("OK", "listen", "listening on "+cfg.Listen)
	}

	if cfg.OpencodeCmd == "" {
		report("WARN", "opencode_cmd", "opencode_cmd not configured")
	} else {
		found := false
		if info, err := os.Stat(cfg.OpencodeCmd); err == nil && !info.IsDir() {
			found = true
		} else if !strings.ContainsAny(cfg.OpencodeCmd, `/\`) {
			if _, err := exec.LookPath(cfg.OpencodeCmd); err == nil {
				found = true
			}
		}
		if found {
			report("OK", "opencode_cmd", cfg.OpencodeCmd)
		} else {
			report("WARN", "opencode_cmd", "not found: "+cfg.OpencodeCmd)
		}
	}
	stateFile := ""
	if xdg := os.Getenv("XDG_STATE_HOME"); xdg != "" {
		stateFile = filepath.Join(xdg, "opencode", "service.json")
	} else if home, err := os.UserHomeDir(); err == nil {
		stateFile = filepath.Join(home, ".local", "state", "opencode", "service.json")
	}
	if stateFile == "" {
		report("WARN", "opencode_service", "cannot determine state dir")
	} else if _, err := os.Stat(stateFile); err == nil {
		report("OK", "opencode_service", stateFile)
	} else {
		report("WARN", "opencode_service", "not found: "+stateFile)
	}

	if cfg.Network == nil {
		report("OK", "relay", "LAN only (no network config)")
	} else if client, err := relay.NewClient(cfg.Network, ident.ID); err != nil {
		report("WARN", "relay", err.Error())
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		info, err := client.Info(ctx)
		cancel()
		if err != nil {
			report("WARN", "relay", "unreachable: "+err.Error())
		} else if info.RelayID != cfg.Network.RelayID {
			report("WARN", "relay", fmt.Sprintf("relay_id mismatch: got %s want %s", info.RelayID, cfg.Network.RelayID))
		} else {
			report("OK", "relay", fmt.Sprintf("relay_id=%s version=%s", info.RelayID, info.Version))
		}
	}

	if runtime.GOOS == "windows" {
		for _, task := range []string{"agentnet", "agentnet-update"} {
			if err := exec.Command("schtasks", "/Query", "/TN", task).Run(); err != nil {
				report("WARN", "task", task+" not registered")
			} else {
				report("OK", "task", task+" registered")
			}
		}
	}

	logPath := filepath.Join(filepath.Dir(*cfgPath), "agentnet.log")
	if _, err := os.Stat(logPath); err == nil {
		report("OK", "log", logPath)
	} else {
		report("WARN", "log", "no log file at "+logPath)
	}

	if failed {
		return 1
	}
	return 0
}
