package node_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Binary-Adventure/agent-net/internal/envelope"
	"github.com/Binary-Adventure/agent-net/internal/inbox"
	"github.com/Binary-Adventure/agent-net/internal/localapi"
	"github.com/Binary-Adventure/agent-net/internal/sessions"
)

func TestSessionsRegistryRPCAndTools(t *testing.T) {
	e := startTransferEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	sessionsPathB := filepath.Join(filepath.Dir(e.cfgB.DataDir), "sessions.json")
	now := time.Now().UTC()
	seed := sessions.Entry{
		ID:        "ses_alpha_test",
		Name:      "alpha",
		Model:     sessions.DefaultModel,
		Open:      true,
		CreatedAt: now,
		LastUsed:  now,
		CreatedBy: "manual",
	}
	data, _ := json.MarshalIndent(map[string]any{"sessions": []sessions.Entry{seed}}, "", "  ")
	if err := os.WriteFile(sessionsPathB, data, 0o600); err != nil {
		t.Fatal(err)
	}

	// Remote RPC: sessions.list and sessions.set_open.
	raw, err := e.a.Request(ctx, "b", "sessions.list", nil)
	if err != nil {
		t.Fatalf("sessions.list: %v", err)
	}
	var listReply struct {
		Sessions []sessions.Entry `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &listReply); err != nil || len(listReply.Sessions) != 1 || listReply.Sessions[0].ID != seed.ID {
		t.Fatalf("sessions.list reply = %s, %v", raw, err)
	}
	raw, err = e.a.Request(ctx, "b", "sessions.set_open", map[string]any{"id": "alpha", "open": false})
	if err != nil {
		t.Fatalf("sessions.set_open: %v", err)
	}
	var updated sessions.Entry
	if err := json.Unmarshal(raw, &updated); err != nil || updated.Open {
		t.Fatalf("sessions.set_open reply = %s, %v", raw, err)
	}

	tokenA, err := localapi.LoadToken(e.cfgA.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	clientA := localapi.NewClient("http://"+e.a.LocalAPIAddr(), tokenA)
	raw, err = clientA.Call(ctx, "sessions_list", map[string]string{"peer": "b"})
	if err != nil {
		t.Fatalf("sessions_list tool: %v", err)
	}
	var peerLists []sessions.PeerSessions
	if err := json.Unmarshal(raw, &peerLists); err != nil || len(peerLists) != 1 || peerLists[0].Peer != "b" || len(peerLists[0].Sessions) != 1 || peerLists[0].Sessions[0].Open {
		t.Fatalf("sessions_list tool = %s, %v", raw, err)
	}
	// Local listing includes local (empty) + remote peer.
	raw, err = clientA.Call(ctx, "sessions_list", nil)
	if err != nil {
		t.Fatalf("sessions_list all: %v", err)
	}
	if err := json.Unmarshal(raw, &peerLists); err != nil || len(peerLists) != 2 || peerLists[0].Peer != "local" || peerLists[1].Peer != "b" {
		t.Fatalf("sessions_list all = %s, %v", raw, err)
	}

	tokenB, err := localapi.LoadToken(e.cfgB.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	clientB := localapi.NewClient("http://"+e.b.LocalAPIAddr(), tokenB)

	// session_open remote via tool.
	raw, err = clientA.Call(ctx, "session_open", map[string]string{"to": "b", "id": "alpha"})
	if err != nil {
		t.Fatalf("session_open tool: %v", err)
	}
	var openRes struct {
		Peer    string         `json:"peer"`
		Session sessions.Entry `json:"session"`
	}
	if err := json.Unmarshal(raw, &openRes); err != nil || openRes.Peer != "b" || !openRes.Session.Open {
		t.Fatalf("session_open tool = %s, %v", raw, err)
	}
	// Local close/open via B's own local API.
	raw, err = clientB.Call(ctx, "session_close", map[string]string{"id": "alpha"})
	if err != nil {
		t.Fatalf("session_close local tool: %v", err)
	}
	if err := json.Unmarshal(raw, &openRes); err != nil || openRes.Peer != "local" || openRes.Session.Open {
		t.Fatalf("session_close local = %s, %v", raw, err)
	}
	if raw, err = clientB.Call(ctx, "session_open", map[string]string{"id": seed.ID}); err != nil {
		t.Fatalf("session_open on B: %v", err)
	}
	if err := json.Unmarshal(raw, &openRes); err != nil || !openRes.Session.Open || openRes.Session.ID != seed.ID {
		t.Fatalf("session_open on B = %s, %v", raw, err)
	}

	// session_create without opencode_cmd fails clearly.
	_, err = clientA.Call(ctx, "session_create", map[string]string{"to": "b", "name": "new-one"})
	if err == nil || !strings.Contains(err.Error(), "opencode_cmd") {
		t.Fatalf("session_create without opencode_cmd err = %v, want opencode_cmd error", err)
	}

	// msg_send passes the session target through to the delivered message.
	raw, err = clientA.Call(ctx, "msg_send", map[string]string{"to": "b", "text": "for beta", "session": "beta"})
	if err != nil {
		t.Fatalf("msg_send with session: %v", err)
	}
	msgs, err := e.b.Inbox().Wait(ctx, inbox.WaitOpts{Mailbox: "default", Max: 5, Timeout: 50 * time.Millisecond})
	if err != nil || len(msgs) != 1 || msgs[0].Session != "beta" || msgs[0].Text != "for beta" {
		t.Fatalf("delivered message = %+v, %v", msgs, err)
	}

	// Unknown local session target errors.
	if _, err := e.a.Request(ctx, "b", "sessions.set_open", map[string]any{"id": "nope", "open": true}); !errors.Is(err, envelope.ErrBadRequest) {
		t.Fatalf("unknown session set_open err = %v, want bad_request", err)
	}
}
