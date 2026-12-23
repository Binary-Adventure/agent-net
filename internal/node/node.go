package node

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Binary-Adventure/agent-net/internal/audit"
	"github.com/Binary-Adventure/agent-net/internal/config"
	"github.com/Binary-Adventure/agent-net/internal/envelope"
	"github.com/Binary-Adventure/agent-net/internal/identity"
	"github.com/Binary-Adventure/agent-net/internal/inbox"
	"github.com/Binary-Adventure/agent-net/internal/localapi"
	"github.com/Binary-Adventure/agent-net/internal/metrics"
	"github.com/Binary-Adventure/agent-net/internal/relay"
	"github.com/Binary-Adventure/agent-net/internal/sessions"
	"github.com/Binary-Adventure/agent-net/internal/tools"
	"github.com/Binary-Adventure/agent-net/internal/update"
	"github.com/Binary-Adventure/agent-net/internal/xfer"
)

const (
	maxConcurrent    = 32
	maxAgentMsgBytes = 256 << 10
)

type Handler func(ctx context.Context, from string, body json.RawMessage) (any, error)

type envIDKey struct{}

type envFromKey struct{}

type Node struct {
	cfg       *config.Config
	inbox     *inbox.Store
	xfer      *xfer.Manager
	sessions  *sessions.Manager
	log       *slog.Logger
	token     string
	sem       chan struct{}
	client    *http.Client
	clients   map[string]*http.Client
	ident     *identity.Identity
	id        string
	tlsServer *tls.Config
	apiAddr   string
	addr      string
	metrics   *metrics.Registry

	netCfg     *config.NetworkConfig
	netClient  *relay.Client
	cancelBg   context.CancelFunc
	bgWG       sync.WaitGroup
	netMu      sync.Mutex
	netNodes   map[string]relay.NodeView
	netPending map[string]chan *envelope.Envelope

	mu        sync.Mutex
	handlers  map[string]Handler
	started   bool
	nodeLn    net.Listener
	apiLn     net.Listener
	nodeSrv   *http.Server
	apiSrv    *http.Server
	closed    chan struct{}
	closeOnce sync.Once

	audit  *audit.Logger
	seenMu sync.Mutex
	seen   map[string]time.Time

	inflightMu sync.Mutex
	inflight   map[string]context.CancelFunc
	progressMu sync.Mutex
	progress   map[string]func(json.RawMessage)
}

func New(cfg *config.Config, logger *slog.Logger) (*Node, error) {
	if cfg == nil {
		return nil, errors.New("nil config")
	}
	cp := *cfg
	if cfg.Network != nil {
		nc := *cfg.Network
		cp.Network = &nc
	}
	config.ApplyDefaults(&cp)
	if err := cp.Validate(); err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}
	ident, err := identity.Load(cp.DataDir)
	if err != nil {
		return nil, err
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.MaxIdleConnsPerHost = 8
	n := &Node{
		cfg:      &cp,
		inbox:    inbox.New(filepath.Join(cp.DataDir, "inbox")),
		log:      logger,
		sem:      make(chan struct{}, maxConcurrent),
		client:   &http.Client{Transport: tr},
		ident:    ident,
		handlers: map[string]Handler{},
		closed:   make(chan struct{}),
		metrics:  metrics.New(),
		audit:    audit.New(filepath.Join(cp.DataDir, "audit.log")),
		seen:     map[string]time.Time{},
		inflight: map[string]context.CancelFunc{},
		progress: map[string]func(json.RawMessage){},
	}
	if ident != nil {
		n.id = ident.ID
		trusted := make(map[string]struct{}, len(cp.Peers))
		n.clients = make(map[string]*http.Client, len(cp.Peers))
		for _, p := range cp.Peers {
			if !identity.ValidID(p.ID) {
				return nil, fmt.Errorf("config: peer %q needs a valid 26-char id in TLS mode", p.Name)
			}
			trusted[p.ID] = struct{}{}
			ctr := http.DefaultTransport.(*http.Transport).Clone()
			ctr.Proxy = nil
			tlsCfg := identity.ClientTLS(ident, p.ID)
			tlsCfg.ClientSessionCache = tls.NewLRUClientSessionCache(16)
			ctr.TLSClientConfig = tlsCfg
			ctr.MaxIdleConnsPerHost = 8
			n.clients[p.ID] = &http.Client{Transport: ctr}
		}
		n.tlsServer = identity.ServerTLS(ident, trusted)
	} else {
		n.id = cp.Name
		if err := checkLoopbackOnly(&cp); err != nil {
			return nil, fmt.Errorf("identity required for non-loopback addresses (run `agentnet init`): %w", err)
		}
	}
	if err := checkPeerSubnets(&cp); err != nil {
		return nil, err
	}
	if cp.Network != nil {
		if ident == nil {
			return nil, errors.New("config: network requires a node identity (run agentnet init)")
		}
		nc, err := relay.NewClient(cp.Network, n.id)
		if err != nil {
			return nil, err
		}
		n.netCfg = cp.Network
		n.netClient = nc
		n.netNodes = map[string]relay.NodeView{}
		n.netPending = map[string]chan *envelope.Envelope{}
	}
	mgr, err := xfer.New(&cp, n.inbox, n, logger)
	if err != nil {
		return nil, err
	}
	n.xfer = mgr
	n.sessions = sessions.NewManager(&cp, logger)
	n.handlers["sys.ping"] = func(ctx context.Context, from string, body json.RawMessage) (any, error) {
		return map[string]any{"pong": true}, nil
	}
	n.handlers["sys.info"] = n.handleInfo
	n.handlers["agent.msg"] = n.handleAgentMsg
	n.handlers["xfer.offer"] = n.handleOffer
	n.handlers["sessions.list"] = n.handleSessionsList
	n.handlers["sessions.create"] = n.handleSessionsCreate
	n.handlers["sessions.set_open"] = n.handleSessionsSetOpen
	n.handlers["sessions.delete"] = n.handleSessionsDelete
	n.handlers["xfer.blob"] = n.handleRelayBlob
	n.handlers["sys.cancel"] = n.handleCancel
	n.handlers["sys.progress"] = n.handleProgress
	return n, nil
}

func (n *Node) handleCancel(ctx context.Context, from string, body json.RawMessage) (any, error) {
	var a struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &a); err != nil {
		return nil, envelope.NewError(envelope.CodeBadRequest, "bad sys.cancel body: "+err.Error())
	}
	n.inflightMu.Lock()
	cancel := n.inflight[a.ID]
	n.inflightMu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil, nil
}

func (n *Node) handleProgress(ctx context.Context, from string, body json.RawMessage) (any, error) {
	var a struct {
		RequestID string          `json:"request_id"`
		Data      json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &a); err != nil {
		return nil, envelope.NewError(envelope.CodeBadRequest, "bad sys.progress body: "+err.Error())
	}
	n.deliverProgress(a.RequestID, a.Data)
	return nil, nil
}

func (n *Node) registerInflight(id string, cancel context.CancelFunc) {
	n.inflightMu.Lock()
	if n.inflight == nil {
		n.inflight = map[string]context.CancelFunc{}
	}
	n.inflight[id] = cancel
	n.inflightMu.Unlock()
}

func (n *Node) unregisterInflight(id string) {
	n.inflightMu.Lock()
	delete(n.inflight, id)
	n.inflightMu.Unlock()
}

func (n *Node) deliverProgress(requestID string, data json.RawMessage) {
	n.progressMu.Lock()
	cb := n.progress[requestID]
	n.progressMu.Unlock()
	if cb != nil {
		cb(append(json.RawMessage(nil), data...))
	}
}

// ReportProgress sends best-effort progress for the request envelope in ctx.
func (n *Node) ReportProgress(ctx context.Context, data any) error {
	id, _ := ctx.Value(envIDKey{}).(string)
	from, _ := ctx.Value(envFromKey{}).(string)
	if id == "" || from == "" {
		return nil
	}
	var payload any
	if data != nil {
		raw, err := encodeBody(data)
		if err != nil {
			return err
		}
		payload = raw
	}
	body := map[string]any{"request_id": id, "data": payload}
	return n.emit(ctx, envelope.NewID(), from, "sys.progress", body)
}

func (n *Node) handleRelayBlob(ctx context.Context, from string, body json.RawMessage) (any, error) {
	if err := n.xfer.StartBlobDownload(from, n.PeerName(from), body); err != nil {
		return nil, err
	}
	return nil, nil
}

func (n *Node) handleSessionsList(ctx context.Context, from string, body json.RawMessage) (any, error) {
	entries, err := n.sessions.List()
	if err != nil {
		return nil, err
	}
	return map[string]any{"sessions": entries}, nil
}

func (n *Node) handleSessionsCreate(ctx context.Context, from string, body json.RawMessage) (any, error) {
	var a struct {
		Name  string `json:"name"`
		Model string `json:"model"`
	}
	if len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, &a); err != nil {
			return nil, envelope.NewError(envelope.CodeBadRequest, "bad sessions.create body: "+err.Error())
		}
	}
	return n.sessions.Create(ctx, a.Name, a.Model, "manual")
}

func (n *Node) handleSessionsSetOpen(ctx context.Context, from string, body json.RawMessage) (any, error) {
	var a struct {
		ID   string `json:"id"`
		Open bool   `json:"open"`
	}
	if err := json.Unmarshal(body, &a); err != nil {
		return nil, envelope.NewError(envelope.CodeBadRequest, "bad sessions.set_open body: "+err.Error())
	}
	if strings.TrimSpace(a.ID) == "" {
		return nil, envelope.NewError(envelope.CodeBadRequest, "id is required")
	}
	return n.sessions.SetOpen(ctx, a.ID, a.Open)
}

func (n *Node) handleSessionsDelete(ctx context.Context, from string, body json.RawMessage) (any, error) {
	var a struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &a); err != nil {
		return nil, envelope.NewError(envelope.CodeBadRequest, "bad sessions.delete body: "+err.Error())
	}
	if strings.TrimSpace(a.ID) == "" {
		return nil, envelope.NewError(envelope.CodeBadRequest, "id is required")
	}
	entry, err := n.sessions.Delete(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"session": entry}, nil
}

func (n *Node) handleOffer(ctx context.Context, from string, body json.RawMessage) (any, error) {
	peer, ok := n.Resolve(from)
	if !ok {
		return nil, envelope.NewError(envelope.CodeUnauthorized, "unknown sender")
	}
	return n.xfer.HandleOffer(ctx, from, peer.Name, body)
}

func (n *Node) updateNetNodes(list []relay.NodeView) {
	m := make(map[string]relay.NodeView, len(list))
	for _, v := range list {
		if v.ID != n.id {
			m[v.ID] = v
		}
	}
	n.netMu.Lock()
	n.netNodes = m
	n.netMu.Unlock()
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (n *Node) networkLoop(ctx context.Context) {
	if n.netClient == nil {
		return
	}
	pollWait := n.netCfg.PollWaitS
	joined := false
	for {
		if ctx.Err() != nil {
			return
		}
		if !joined {
			jctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			nodes, err := n.netClient.Join(jctx, n.cfg.Name)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				n.log.Warn("relay join failed", "relay", n.netCfg.RelayURL, "err", err)
				if !sleepCtx(ctx, 2*time.Second) {
					return
				}
				continue
			}
			n.updateNetNodes(nodes)
			joined = true
			n.log.Info("relay joined", "relay", n.netCfg.RelayURL, "nodes", len(nodes))
		}
		pollStart := time.Now()
		msgs, nodes, err := n.netClient.Poll(ctx, pollWait)
		n.metrics.Observe("relay.poll.duration_ms", time.Since(pollStart))
		if err != nil {
			n.metrics.Inc("relay.poll.errors")
			if ctx.Err() != nil {
				return
			}
			n.log.Warn("relay poll failed", "relay", n.netCfg.RelayURL, "err", err)
			joined = false
			if !sleepCtx(ctx, 2*time.Second) {
				return
			}
			continue
		}
		if nodes != nil {
			n.updateNetNodes(nodes)
		}
		if len(msgs) > 0 {
			n.metrics.Add("relay.envelopes_received", int64(len(msgs)))
		}
		var ackIDs []string
		for _, raw := range msgs {
			envStart := time.Now()
			ok, id := n.handleRelayEnvelope(ctx, raw)
			n.metrics.Observe("relay.envelope.duration_ms", time.Since(envStart))
			if ok && id != "" {
				ackIDs = append(ackIDs, id)
			}
		}
		if len(ackIDs) > 0 {
			actx, cancel := context.WithTimeout(ctx, 10*time.Second)
			ackStart := time.Now()
			_, err := n.netClient.Ack(actx, ackIDs)
			n.metrics.Observe("relay.ack.duration_ms", time.Since(ackStart))
			if err != nil {
				n.metrics.Inc("relay.ack.errors")
				n.log.Warn("relay ack failed", "err", err)
			}
			cancel()
		}
		if nodes == nil {
			// Older relays do not include nodes in the poll response.
			rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			if nodes, err := n.netClient.Nodes(rctx); err == nil {
				n.updateNetNodes(nodes)
			} else if ctx.Err() == nil {
				n.log.Warn("relay nodes refresh failed", "err", err)
			}
			cancel()
		}
	}
}

func (n *Node) deliverNetResponse(env *envelope.Envelope) {
	n.netMu.Lock()
	ch := n.netPending[env.ReplyTo]
	n.netMu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- env:
	default:
	}
}

func (n *Node) handleRelayEnvelope(ctx context.Context, raw json.RawMessage) (bool, string) {
	var env envelope.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		n.log.Warn("relay bad envelope", "err", err)
		return true, ""
	}
	if env.Validate() != nil {
		return true, ""
	}
	if env.Cert != "" || env.Sig != "" {
		if err := identity.VerifyEnvelope(&env); err != nil {
			n.log.Warn("relay invalid envelope signature", "from", env.From, "id", env.ID, "err", err)
			return true, env.ID
		}
	} else if n.cfg.RequireSignatures {
		n.log.Warn("relay unsigned envelope rejected", "from", env.From, "id", env.ID)
		return true, env.ID
	}
	if env.To != n.id || env.From == n.id || !identity.ValidID(env.From) {
		return true, env.ID
	}
	if !n.peerAllowed(env.From, n.PeerName(env.From)) {
		n.log.Warn("relay envelope from disallowed peer", "from", env.From, "id", env.ID)
		return true, env.ID
	}
	if env.Type != envelope.TypeResponse && n.seenBefore(env.ID) {
		n.log.Warn("relay duplicate envelope dropped", "from", env.From, "id", env.ID)
		return true, env.ID
	}
	switch env.Type {
	case envelope.TypeResponse:
		n.deliverNetResponse(&env)
		return true, env.ID
	case envelope.TypeEvent:
		_, err := n.executeEnvelope(ctx, env)
		if err != nil {
			e := envelope.AsError(err)
			if e.Code == envelope.CodeInternal || e.Code == envelope.CodeBusy || e.Code == envelope.CodeTimeout {
				n.log.Warn("relay event failed, will retry", "from", env.From, "method", env.Method, "err", e.Error())
				return false, env.ID
			}
			n.log.Warn("relay event rejected", "from", env.From, "method", env.Method, "err", e.Error())
		}
		n.markSeen(env.ID)
		return true, env.ID
	case envelope.TypeRequest:
		// Run asynchronously so the poll loop keeps receiving sys.cancel and
		// sys.progress events while the handler works. The request is acked
		// immediately; the response is sent separately once it finishes.
		n.markSeen(env.ID)
		reqCtx, cancel := context.WithCancel(ctx)
		n.registerInflight(env.ID, cancel)
		reqEnv := env
		n.bgWG.Add(1)
		go func() {
			defer n.bgWG.Done()
			defer func() {
				n.unregisterInflight(reqEnv.ID)
				cancel()
			}()
			res, err := n.executeEnvelope(reqCtx, reqEnv)
			resp := envelope.Envelope{
				V:       1,
				ID:      envelope.NewID(),
				Type:    envelope.TypeResponse,
				From:    n.id,
				To:      reqEnv.From,
				Method:  reqEnv.Method,
				ReplyTo: reqEnv.ID,
				TS:      time.Now().UTC(),
			}
			if err != nil {
				resp.Error = envelope.AsError(err)
			} else if res != nil {
				b, merr := json.Marshal(res)
				if merr != nil {
					resp.Error = envelope.NewError(envelope.CodeInternal, "encode result: "+merr.Error())
				} else {
					resp.Body = b
				}
			}
			if n.ident != nil {
				if err := identity.SignEnvelope(n.ident, &resp); err != nil {
					n.log.Warn("relay response sign failed", "to", reqEnv.From, "err", err)
					return
				}
			}
			rawResp, merr := json.Marshal(resp)
			if merr != nil {
				n.log.Warn("relay response encode failed", "to", reqEnv.From, "err", merr)
				return
			}
			sctx, cancelSend := context.WithTimeout(ctx, 15*time.Second)
			err = n.netSend(sctx, rawResp)
			cancelSend()
			if err != nil {
				n.log.Warn("relay response send failed", "to", reqEnv.From, "err", err)
			}
		}()
		return true, env.ID
	default:
		return true, env.ID
	}
}

func checkLoopbackOnly(c *config.Config) error {
	check := func(addr string) error {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return err
		}
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return fmt.Errorf("non-loopback address %q", addr)
		}
		return nil
	}
	if err := check(c.Listen); err != nil {
		return err
	}
	for _, p := range c.Peers {
		if err := check(p.Addr); err != nil {
			return err
		}
	}
	return nil
}

func checkPeerSubnets(c *config.Config) error {
	host, _, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	listenIP := net.ParseIP(host)
	if listenIP == nil {
		return fmt.Errorf("listen host must be an IP address, got %q", host)
	}
	subnet, err := subnetForIP(listenIP)
	if err != nil {
		return err
	}
	for _, p := range c.Peers {
		phost, _, err := net.SplitHostPort(p.Addr)
		if err != nil {
			return fmt.Errorf("peer %q addr: %w", p.Name, err)
		}
		ip := net.ParseIP(phost)
		if ip == nil {
			return fmt.Errorf("peer %q addr host must be an IP address, got %q", p.Name, phost)
		}
		if !subnet.Contains(ip) {
			return fmt.Errorf("peer %q addr %s is outside listen subnet %s", p.Name, p.Addr, subnet)
		}
	}
	return nil
}

func subnetForIP(ip net.IP) (*net.IPNet, error) {
	if ip.IsLoopback() {
		if ip.To4() != nil {
			_, n, _ := net.ParseCIDR("127.0.0.0/8")
			return n, nil
		}
		_, n, _ := net.ParseCIDR("::1/128")
		return n, nil
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && ipn.IP.Equal(ip) {
			return ipn, nil
		}
	}
	return nil, fmt.Errorf("listen IP %s is not assigned to any interface", ip)
}

func (n *Node) Handle(method string, h Handler) error {
	if !envelope.ValidMethod(method) {
		return fmt.Errorf("invalid method name %q", method)
	}
	if h == nil {
		return errors.New("nil handler")
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.handlers[method] = h
	return nil
}

func (n *Node) methods() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]string, 0, len(n.handlers))
	for m := range n.handlers {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

func (n *Node) handleInfo(ctx context.Context, from string, body json.RawMessage) (any, error) {
	return map[string]any{
		"id":      n.id,
		"name":    n.cfg.Name,
		"version": envelope.Version,
		"proto":   envelope.Proto,
		"methods": n.methods(),
		"features": []string{
			"signed-envelopes", "gzip", "http2", "metrics", "wake_status",
			"session_delete", "inbox_search", "inbox_receipts", "thread_summary", "group_send",
		},
	}, nil
}

type agentMsgBody struct {
	Mailbox  string          `json:"mailbox,omitempty"`
	Kind     string          `json:"kind,omitempty"`
	Thread   string          `json:"thread,omitempty"`
	ReplyTo  string          `json:"reply_to,omitempty"`
	Session  string          `json:"session,omitempty"`
	Text     string          `json:"text,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`
	Priority string          `json:"priority,omitempty"`
}

func (n *Node) handleAgentMsg(ctx context.Context, from string, body json.RawMessage) (any, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, envelope.NewError(envelope.CodeBadRequest, "empty agent.msg body")
	}
	var m agentMsgBody
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, envelope.NewError(envelope.CodeBadRequest, "bad agent.msg body: "+err.Error())
	}
	if m.Mailbox == "" {
		m.Mailbox = "default"
	}
	if !inbox.ValidMailbox(m.Mailbox) {
		return nil, envelope.NewError(envelope.CodeBadRequest, "invalid mailbox")
	}
	if m.Kind == "" {
		m.Kind = "message"
	}
	switch m.Kind {
	case "message", "command", "reply":
	default:
		return nil, envelope.NewError(envelope.CodeBadRequest, "invalid kind: "+m.Kind)
	}
	if m.Priority == "" {
		m.Priority = "normal"
	}
	switch m.Priority {
	case "low", "normal", "high":
	default:
		return nil, envelope.NewError(envelope.CodeBadRequest, "invalid priority")
	}
	if len(m.Text)+len(m.Data) > maxAgentMsgBytes {
		return nil, envelope.NewError(envelope.CodeTooLarge, "text + data exceeds 256 KiB")
	}
	if len(m.Session) > 256 || strings.ContainsAny(m.Session, "\r\n") {
		return nil, envelope.NewError(envelope.CodeBadRequest, "invalid session target")
	}
	envID, _ := ctx.Value(envIDKey{}).(string)
	thread := m.Thread
	if thread == "" {
		thread = envID
	}
	msg := inbox.Message{
		ID:         envID,
		From:       from,
		FromName:   n.PeerName(from),
		Kind:       m.Kind,
		Thread:     thread,
		ReplyTo:    m.ReplyTo,
		Session:    m.Session,
		Text:       m.Text,
		Data:       m.Data,
		Priority:   m.Priority,
		ReceivedAt: time.Now().UTC(),
	}
	deliverStart := time.Now()
	err := n.inbox.Deliver(m.Mailbox, msg)
	n.metrics.Observe("inbox.deliver.duration_ms", time.Since(deliverStart))
	if err != nil {
		n.audit.Log(audit.Event{Event: "receive", From: from, To: n.id, ID: envID, Thread: thread, Kind: m.Kind, Status: "error", Detail: err.Error()})
		return nil, envelope.NewError(envelope.CodeInternal, err.Error())
	}
	n.audit.Log(audit.Event{Event: "receive", From: from, To: n.id, ID: envID, Thread: thread, Kind: m.Kind, Status: "ok"})
	n.metrics.Inc("messages_received")
	n.log.Info("agent.msg received", "id", msg.ID, "from", from, "kind", msg.Kind, "thread", msg.Thread, "mailbox", m.Mailbox, "session", m.Session, "text", msg.Text)
	n.sessions.Notify(sessions.WakeInput{
		Mailbox:   m.Mailbox,
		FromID:    from,
		FromName:  n.PeerName(from),
		MessageID: envID,
		Thread:    thread,
		Kind:      m.Kind,
		Text:      m.Text,
		Data:      m.Data,
		Target:    m.Session,
	})
	return nil, nil
}

func (n *Node) PeerName(id string) string {
	for _, p := range n.cfg.Peers {
		if p.Name == id || (p.ID != "" && p.ID == id) {
			return p.Name
		}
	}
	n.netMu.Lock()
	v, ok := n.netNodes[id]
	n.netMu.Unlock()
	if ok && v.Name != "" {
		return v.Name
	}
	return id
}

func (n *Node) Peers() []config.Peer {
	out := make([]config.Peer, len(n.cfg.Peers))
	copy(out, n.cfg.Peers)
	seen := map[string]bool{}
	for _, p := range out {
		if p.ID != "" {
			seen[p.ID] = true
		}
	}
	n.netMu.Lock()
	netPeers := make([]config.Peer, 0, len(n.netNodes))
	for id, v := range n.netNodes {
		if seen[id] || id == n.id {
			continue
		}
		netPeers = append(netPeers, config.Peer{Name: v.Name, ID: id})
	}
	n.netMu.Unlock()
	sort.Slice(netPeers, func(i, j int) bool {
		if netPeers[i].Name == netPeers[j].Name {
			return netPeers[i].ID < netPeers[j].ID
		}
		return netPeers[i].Name < netPeers[j].Name
	})
	return append(out, netPeers...)
}

func (n *Node) Resolve(to string) (config.Peer, bool) {
	if p, ok := n.cfg.Resolve(to); ok {
		return p, true
	}
	n.netMu.Lock()
	defer n.netMu.Unlock()
	for id, v := range n.netNodes {
		if id == to {
			return config.Peer{Name: v.Name, ID: id}, true
		}
	}
	for id, v := range n.netNodes {
		if v.Name == to {
			return config.Peer{Name: v.Name, ID: id}, true
		}
	}
	for id, v := range n.netNodes {
		if strings.EqualFold(v.Name, to) {
			return config.Peer{Name: v.Name, ID: id}, true
		}
	}
	return config.Peer{}, false
}

func (n *Node) Inbox() *inbox.Store {
	return n.inbox
}

// Groups returns a deep copy of the configured named peer groups.
func (n *Node) Groups() map[string][]string {
	out := make(map[string][]string, len(n.cfg.Groups))
	for name, members := range n.cfg.Groups {
		out[name] = append([]string(nil), members...)
	}
	return out
}

func (n *Node) WaitMax() time.Duration {
	return time.Duration(n.cfg.WaitMaxS) * time.Second
}

func (n *Node) Addr() string {
	return n.addr
}

func (n *Node) ID() string {
	return n.id
}

func (n *Node) peerID(p config.Peer) string {
	if n.ident != nil {
		return p.ID
	}
	return p.Name
}

func (n *Node) LocalAPIAddr() string {
	return n.apiAddr
}

func (n *Node) SendDataset(ctx context.Context, to, path, mailbox, thread, note string) (string, error) {
	return n.xfer.Send(ctx, to, path, mailbox, thread, note)
}

func (n *Node) ResolvePeer(to string) (config.Peer, bool) {
	return n.Resolve(to)
}

type offsetProgressReader struct {
	r    io.Reader
	base int64
	read int64
	cb   func(int64)
}

func (p *offsetProgressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.read += int64(n)
		p.cb(p.base + p.read)
	}
	return n, err
}

func (n *Node) RelaySend(ctx context.Context, peer config.Peer, offer xfer.Offer, open func(offset int64) (io.ReadCloser, error), progress func(int64)) error {
	if n.netClient == nil {
		return envelope.NewError(envelope.CodeInternal, "relay client is not configured")
	}
	offset := int64(0)
	for {
		rc, err := open(offset)
		if err != nil {
			return envelope.NewError(envelope.CodeInternal, "open dataset: "+err.Error())
		}
		var body io.Reader = rc
		if progress != nil {
			body = &offsetProgressReader{r: rc, base: offset, cb: progress}
		}
		err = n.netClient.PutBlob(ctx, offer.Tid, offset, offer.Size, body)
		rc.Close()
		if err == nil {
			break
		}
		var oc *relay.OffsetConflictError
		if errors.As(err, &oc) {
			if oc.Offset < 0 || oc.Offset > offer.Size {
				return envelope.NewError(envelope.CodeInternal, fmt.Sprintf("relay returned invalid blob offset %d", oc.Offset))
			}
			offset = oc.Offset
			if progress != nil {
				progress(offset)
			}
			continue
		}
		return err
	}
	if progress != nil {
		progress(offer.Size)
	}
	body, err := json.Marshal(offer)
	if err != nil {
		return envelope.NewError(envelope.CodeInternal, err.Error())
	}
	env := envelope.Envelope{
		V:         1,
		ID:        offer.Tid,
		Type:      envelope.TypeEvent,
		From:      n.id,
		To:        peer.ID,
		Method:    "xfer.blob",
		TS:        time.Now().UTC(),
		TimeoutMS: envelope.DefaultTimeoutMS,
		Body:      body,
	}
	if n.ident != nil {
		if err := identity.SignEnvelope(n.ident, &env); err != nil {
			return envelope.NewError(envelope.CodeInternal, "sign envelope: "+err.Error())
		}
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return envelope.NewError(envelope.CodeInternal, err.Error())
	}
	return n.netSend(ctx, raw)
}

func (n *Node) RelayOpenBlob(ctx context.Context, tid string, offset int64) (io.ReadCloser, error) {
	if n.netClient == nil {
		return nil, envelope.NewError(envelope.CodeInternal, "relay client is not configured")
	}
	rc, _, err := n.netClient.GetBlob(ctx, tid, offset)
	return rc, err
}

func (n *Node) RelayDeleteBlob(ctx context.Context, tid string) error {
	if n.netClient == nil {
		return nil
	}
	return n.netClient.DeleteBlob(ctx, tid)
}

func (n *Node) Transfers(id string) []xfer.Status {
	return n.xfer.Status(id)
}

func (n *Node) ReceivedDatasets() []xfer.ReceivedDataset {
	return n.xfer.Received()
}

func (n *Node) UpdateStatus() update.Status {
	st, err := update.ReadStatus(n.cfg.DataDir)
	if err != nil || !st.Checked {
		return update.Status{Current: envelope.Version, Repo: update.DefaultRepo}
	}
	if st.Current == "" {
		st.Current = envelope.Version
	}
	if st.Repo == "" {
		st.Repo = update.DefaultRepo
	}
	return st
}

func (n *Node) isLocalSessionTarget(to string) bool {
	return to == "" || to == "local" || to == n.cfg.Name || to == n.id
}

func (n *Node) queryPeerSessions(ctx context.Context, p config.Peer) sessions.PeerSessions {
	res := sessions.PeerSessions{Peer: p.Name, Sessions: []sessions.Entry{}}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	raw, err := n.Request(cctx, p.Name, "sessions.list", nil)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	var reply struct {
		Sessions []sessions.Entry `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		res.Error = "bad sessions.list reply: " + err.Error()
		return res
	}
	if reply.Sessions != nil {
		res.Sessions = reply.Sessions
	}
	return res
}

func (n *Node) SessionsList(ctx context.Context, peer string) ([]sessions.PeerSessions, error) {
	peer = strings.TrimSpace(peer)
	if peer != "" && !n.isLocalSessionTarget(peer) {
		p, ok := n.Resolve(peer)
		if !ok {
			return nil, envelope.NewError(envelope.CodeBadRequest, "unknown peer: "+peer)
		}
		return []sessions.PeerSessions{n.queryPeerSessions(ctx, p)}, nil
	}
	entries, err := n.sessions.List()
	if err != nil {
		return nil, err
	}
	local := sessions.PeerSessions{Peer: "local", Sessions: entries}
	if peer != "" {
		return []sessions.PeerSessions{local}, nil
	}
	out := []sessions.PeerSessions{local}
	for _, p := range n.Peers() {
		if p.ID == n.id {
			continue
		}
		out = append(out, n.queryPeerSessions(ctx, p))
	}
	return out, nil
}

func (n *Node) SessionCreate(ctx context.Context, to, name, model string) (string, sessions.Entry, error) {
	if n.isLocalSessionTarget(to) {
		e, err := n.sessions.Create(ctx, name, model, "manual")
		return "local", e, err
	}
	p, ok := n.Resolve(to)
	if !ok {
		return "", sessions.Entry{}, envelope.NewError(envelope.CodeBadRequest, "unknown peer: "+to)
	}
	raw, err := n.Request(ctx, p.Name, "sessions.create", map[string]string{"name": name, "model": model})
	if err != nil {
		return "", sessions.Entry{}, err
	}
	var e sessions.Entry
	if err := json.Unmarshal(raw, &e); err != nil {
		return "", sessions.Entry{}, envelope.NewError(envelope.CodeInternal, "decode session: "+err.Error())
	}
	return p.Name, e, nil
}

func (n *Node) SessionSetOpen(ctx context.Context, to, id string, open bool) (string, sessions.Entry, error) {
	if n.isLocalSessionTarget(to) {
		e, err := n.sessions.SetOpen(ctx, id, open)
		return "local", e, err
	}
	p, ok := n.Resolve(to)
	if !ok {
		return "", sessions.Entry{}, envelope.NewError(envelope.CodeBadRequest, "unknown peer: "+to)
	}
	raw, err := n.Request(ctx, p.Name, "sessions.set_open", map[string]any{"id": id, "open": open})
	if err != nil {
		return "", sessions.Entry{}, err
	}
	var e sessions.Entry
	if err := json.Unmarshal(raw, &e); err != nil {
		return "", sessions.Entry{}, envelope.NewError(envelope.CodeInternal, "decode session: "+err.Error())
	}
	return p.Name, e, nil
}

func (n *Node) SessionDelete(ctx context.Context, to, id string) (string, sessions.Entry, error) {
	if n.isLocalSessionTarget(to) {
		e, err := n.sessions.Delete(ctx, id)
		return "local", e, err
	}
	p, ok := n.Resolve(to)
	if !ok {
		return "", sessions.Entry{}, envelope.NewError(envelope.CodeBadRequest, "unknown peer: "+to)
	}
	raw, err := n.Request(ctx, p.Name, "sessions.delete", map[string]string{"id": id})
	if err != nil {
		return "", sessions.Entry{}, err
	}
	var reply struct {
		Session sessions.Entry `json:"session"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return "", sessions.Entry{}, envelope.NewError(envelope.CodeInternal, "decode session: "+err.Error())
	}
	return p.Name, reply.Session, nil
}

func (n *Node) WakeStatus() sessions.WakeStatus {
	return n.sessions.Status()
}

// TransferOffer implements xfer.Remote: send xfer.offer as a request envelope.
func (n *Node) TransferOffer(ctx context.Context, peer config.Peer, offer xfer.Offer) (xfer.OfferReply, error) {
	raw, err := n.Request(ctx, peer.Name, "xfer.offer", offer)
	if err != nil {
		return xfer.OfferReply{}, err
	}
	var reply xfer.OfferReply
	if err := json.Unmarshal(raw, &reply); err != nil {
		return xfer.OfferReply{}, envelope.NewError(envelope.CodeInternal, "decode offer reply: "+err.Error())
	}
	return reply, nil
}

// TransferPut implements xfer.Remote: stream dataset bytes from offset to size.
func (n *Node) TransferPut(ctx context.Context, peer config.Peer, tid string, offset, size int64, body io.Reader) error {
	scheme := "http"
	hc := n.client
	if n.ident != nil {
		scheme = "https"
		hc = n.clients[peer.ID]
		if hc == nil {
			return envelope.NewError(envelope.CodeInternal, "no TLS client for peer "+peer.Name)
		}
	}
	remaining := size - offset
	if remaining < 0 {
		return envelope.NewError(envelope.CodeBadRequest, "negative remaining size")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, scheme+"://"+peer.Addr+"/v1/xfer/"+tid, body)
	if err != nil {
		return envelope.NewError(envelope.CodeInternal, err.Error())
	}
	req.ContentLength = remaining
	req.Header.Set("X-Offset", strconv.FormatInt(offset, 10))
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := hc.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return envelope.NewError(envelope.CodeTimeout, err.Error())
		}
		if errors.Is(err, context.Canceled) {
			return err
		}
		return envelope.NewError(envelope.CodeInternal, err.Error())
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	var out envelope.Envelope
	if len(bytes.TrimSpace(data)) > 0 && json.Unmarshal(data, &out) == nil && out.Error != nil {
		return envelope.NewError(out.Error.Code, out.Error.Message)
	}
	return envelope.NewError(envelope.CodeInternal, fmt.Sprintf("xfer PUT HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data))))
}

func (n *Node) SendMessage(ctx context.Context, to string, m tools.OutgoingMessage) (string, string, error) {
	id := envelope.NewID()
	thread := m.Thread
	if thread == "" {
		thread = id
	}
	mailbox := m.Mailbox
	if mailbox == "" {
		mailbox = "default"
	}
	kind := m.Kind
	if kind == "" {
		kind = "message"
	}
	body := agentMsgBody{
		Mailbox:  mailbox,
		Kind:     kind,
		Thread:   thread,
		ReplyTo:  m.ReplyTo,
		Session:  m.Session,
		Text:     m.Text,
		Data:     m.Data,
		Priority: m.Priority,
	}
	toLabel := to
	if p, ok := n.Resolve(to); ok {
		toLabel = p.Name
	}
	sendStart := time.Now()
	err := n.emit(ctx, id, to, "agent.msg", body)
	n.metrics.Observe("send.duration_ms", time.Since(sendStart))
	if err != nil {
		n.metrics.Inc("send.errors")
		n.audit.Log(audit.Event{Event: "send", From: n.id, To: toLabel, ID: id, Thread: thread, Kind: kind, Status: "error", Detail: err.Error()})
		return "", "", err
	}
	n.metrics.Inc("messages_sent")
	n.audit.Log(audit.Event{Event: "send", From: n.id, To: toLabel, ID: id, Thread: thread, Kind: kind, Status: "ok"})
	return id, thread, nil
}

// Metrics returns the node's counters and timing stats plus wake status.
func (n *Node) Metrics() map[string]any {
	s := n.metrics.Snapshot()
	out := map[string]any{
		"counters": s.Counters,
		"timings":  s.Timings,
	}
	if n.sessions != nil {
		out["wake"] = n.sessions.Status()
	}
	return out
}

// Emit sends an event envelope. It returns nil only when the peer answered 202.
func (n *Node) Emit(ctx context.Context, to, method string, body any) error {
	return n.emit(ctx, envelope.NewID(), to, method, body)
}

func (n *Node) emit(ctx context.Context, id, to, method string, body any) error {
	peer, ok := n.Resolve(to)
	if !ok {
		return envelope.NewError(envelope.CodeBadRequest, "unknown peer: "+to)
	}
	rawBody, err := encodeBody(body)
	if err != nil {
		return envelope.NewError(envelope.CodeBadRequest, "encode body: "+err.Error())
	}
	env := envelope.Envelope{
		V:         1,
		ID:        id,
		Type:      envelope.TypeEvent,
		From:      n.id,
		To:        n.peerID(peer),
		Method:    method,
		TS:        time.Now().UTC(),
		TimeoutMS: timeoutMS(ctx),
		Body:      rawBody,
	}
	if n.ident != nil {
		if err := identity.SignEnvelope(n.ident, &env); err != nil {
			return envelope.NewError(envelope.CodeInternal, "sign envelope: "+err.Error())
		}
	}
	if peer.Addr == "" && n.netClient != nil {
		raw, err := json.Marshal(env)
		if err != nil {
			return envelope.NewError(envelope.CodeInternal, err.Error())
		}
		return n.netSend(ctx, raw)
	}
	_, status, err := n.do(ctx, peer, env)
	if err != nil {
		return err
	}
	if status != http.StatusAccepted {
		return envelope.NewError(envelope.CodeInternal, fmt.Sprintf("peer returned HTTP %d for event", status))
	}
	return nil
}

func (n *Node) Request(ctx context.Context, to, method string, body any) (json.RawMessage, error) {
	return n.requestWithProgress(ctx, to, method, body, nil)
}

// RequestWithProgress is Request with a callback for sys.progress events sent
// by the handler while the request is running.
func (n *Node) RequestWithProgress(ctx context.Context, to, method string, body any, onProgress func(json.RawMessage)) (json.RawMessage, error) {
	return n.requestWithProgress(ctx, to, method, body, onProgress)
}

func (n *Node) requestWithProgress(ctx context.Context, to, method string, body any, onProgress func(json.RawMessage)) (json.RawMessage, error) {
	peer, ok := n.Resolve(to)
	if !ok {
		return nil, envelope.NewError(envelope.CodeBadRequest, "unknown peer: "+to)
	}
	rawBody, err := encodeBody(body)
	if err != nil {
		return nil, envelope.NewError(envelope.CodeBadRequest, "encode body: "+err.Error())
	}
	env := envelope.Envelope{
		V:         1,
		ID:        envelope.NewID(),
		Type:      envelope.TypeRequest,
		From:      n.id,
		To:        n.peerID(peer),
		Method:    method,
		TS:        time.Now().UTC(),
		TimeoutMS: timeoutMS(ctx),
		Body:      rawBody,
	}
	if onProgress != nil {
		n.progressMu.Lock()
		if n.progress == nil {
			n.progress = map[string]func(json.RawMessage){}
		}
		n.progress[env.ID] = onProgress
		n.progressMu.Unlock()
		defer func() {
			n.progressMu.Lock()
			delete(n.progress, env.ID)
			n.progressMu.Unlock()
		}()
	}
	if n.ident != nil {
		if err := identity.SignEnvelope(n.ident, &env); err != nil {
			return nil, envelope.NewError(envelope.CodeInternal, "sign envelope: "+err.Error())
		}
	}
	if peer.Addr == "" && n.netClient != nil {
		return n.requestNetwork(ctx, env)
	}
	done := make(chan struct{})
	if ctx.Done() != nil {
		go func() {
			select {
			case <-ctx.Done():
				cctx, ccancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = n.emit(cctx, envelope.NewID(), env.To, "sys.cancel", map[string]string{"id": env.ID})
				ccancel()
			case <-done:
			}
		}()
	}
	out, status, err := n.do(ctx, peer, env)
	close(done)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, envelope.NewError(envelope.CodeInternal, fmt.Sprintf("peer returned HTTP %d for request", status))
	}
	return out.Body, nil
}

func (n *Node) netSend(ctx context.Context, raw json.RawMessage) error {
	if n.netClient == nil {
		return envelope.NewError(envelope.CodeInternal, "relay client is not configured")
	}
	sctx, cancel := ctx, context.CancelFunc(func() {})
	if _, ok := ctx.Deadline(); !ok {
		sctx, cancel = context.WithTimeout(ctx, 15*time.Second)
	}
	defer cancel()
	queued, dup, err := n.netClient.Send(sctx, raw)
	if err != nil {
		return err
	}
	if queued == 0 && !dup {
		return envelope.NewError(envelope.CodeInternal, "relay queued 0 envelopes")
	}
	return nil
}

func (n *Node) requestNetwork(ctx context.Context, env envelope.Envelope) (json.RawMessage, error) {
	waitCtx := ctx
	cancel := context.CancelFunc(func() {})
	if _, ok := ctx.Deadline(); !ok {
		waitCtx, cancel = context.WithTimeout(ctx, time.Duration(env.TimeoutMS)*time.Millisecond)
	}
	defer cancel()
	ch := make(chan *envelope.Envelope, 1)
	n.netMu.Lock()
	n.netPending[env.ID] = ch
	n.netMu.Unlock()
	defer func() {
		n.netMu.Lock()
		delete(n.netPending, env.ID)
		n.netMu.Unlock()
	}()
	raw, err := json.Marshal(env)
	if err != nil {
		return nil, envelope.NewError(envelope.CodeInternal, err.Error())
	}
	if err := n.netSend(ctx, raw); err != nil {
		return nil, err
	}
	select {
	case resp := <-ch:
		if resp.Error != nil {
			return nil, envelope.NewError(resp.Error.Code, resp.Error.Message)
		}
		return resp.Body, nil
	case <-waitCtx.Done():
		if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
			return nil, envelope.NewError(envelope.CodeTimeout, "relay request timeout")
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			// Parent canceled, not the request deadline: ask the peer to stop.
			cctx, ccancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = n.emit(cctx, envelope.NewID(), env.To, "sys.cancel", map[string]string{"id": env.ID})
			ccancel()
		}
		return nil, waitCtx.Err()
	}
}

func (n *Node) do(ctx context.Context, peer config.Peer, env envelope.Envelope) (*envelope.Envelope, int, error) {
	payload, err := json.Marshal(env)
	if err != nil {
		return nil, 0, envelope.NewError(envelope.CodeInternal, err.Error())
	}
	scheme := "http"
	hc := n.client
	if n.ident != nil {
		scheme = "https"
		hc = n.clients[peer.ID]
		if hc == nil {
			return nil, 0, envelope.NewError(envelope.CodeInternal, "no TLS client for peer "+peer.Name)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, scheme+"://"+peer.Addr+"/v1/msg", bytes.NewReader(payload))
	if err != nil {
		return nil, 0, envelope.NewError(envelope.CodeInternal, err.Error())
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, 0, envelope.NewError(envelope.CodeTimeout, err.Error())
		}
		if errors.Is(err, context.Canceled) {
			return nil, 0, err
		}
		return nil, 0, envelope.NewError(envelope.CodeInternal, err.Error())
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2*envelope.MaxSize))
	if err != nil {
		return nil, resp.StatusCode, envelope.NewError(envelope.CodeInternal, "read response: "+err.Error())
	}
	var out envelope.Envelope
	if len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &out); err != nil {
			if resp.StatusCode == http.StatusOK {
				return nil, resp.StatusCode, envelope.NewError(envelope.CodeInternal, "bad response: "+err.Error())
			}
			return nil, resp.StatusCode, envelope.NewError(envelope.CodeInternal, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(data)))
		}
	}
	if out.Error != nil {
		return &out, resp.StatusCode, envelope.NewError(out.Error.Code, out.Error.Message)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return &out, resp.StatusCode, envelope.NewError(envelope.CodeInternal, fmt.Sprintf("peer returned HTTP %d", resp.StatusCode))
	}
	return &out, resp.StatusCode, nil
}

func encodeBody(body any) (json.RawMessage, error) {
	if body == nil {
		return nil, nil
	}
	switch b := body.(type) {
	case json.RawMessage:
		if len(bytes.TrimSpace(b)) == 0 {
			return nil, nil
		}
		return b, nil
	default:
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		return data, nil
	}
}

func timeoutMS(ctx context.Context) int {
	ms := envelope.DefaultTimeoutMS
	if dl, ok := ctx.Deadline(); ok {
		d := time.Until(dl)
		if d <= 0 {
			return 1
		}
		ms = int(d / time.Millisecond)
		if ms < 1 {
			ms = 1
		}
	}
	if ms > envelope.MaxTimeoutMS {
		ms = envelope.MaxTimeoutMS
	}
	return ms
}

func (n *Node) handleMsg(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, envelope.MaxSize))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeJSON(w, http.StatusRequestEntityTooLarge, envelope.Envelope{Error: envelope.NewError(envelope.CodeTooLarge, "envelope exceeds 1 MiB")})
			return
		}
		writeJSON(w, http.StatusBadRequest, envelope.Envelope{Error: envelope.NewError(envelope.CodeBadRequest, err.Error())})
		return
	}
	var env envelope.Envelope
	if len(bytes.TrimSpace(body)) == 0 {
		writeJSON(w, http.StatusBadRequest, envelope.Envelope{Error: envelope.NewError(envelope.CodeBadRequest, "empty request body")})
		return
	}
	if err := json.Unmarshal(body, &env); err != nil {
		writeJSON(w, http.StatusBadRequest, envelope.Envelope{Error: envelope.NewError(envelope.CodeBadRequest, "invalid json: "+err.Error())})
		return
	}
	if err := env.Validate(); err != nil {
		e := envelope.AsError(err)
		writeJSON(w, envelope.HTTPStatus(e.Code), envelope.Envelope{Error: e})
		return
	}
	if env.Cert != "" || env.Sig != "" {
		if err := identity.VerifyEnvelope(&env); err != nil {
			writeJSON(w, http.StatusForbidden, envelope.Envelope{Error: envelope.NewError(envelope.CodeUnauthorized, "invalid envelope signature")})
			return
		}
	} else if n.cfg.RequireSignatures {
		writeJSON(w, http.StatusForbidden, envelope.Envelope{Error: envelope.NewError(envelope.CodeUnauthorized, "signature required")})
		return
	}
	if env.Type == envelope.TypeResponse {
		writeJSON(w, http.StatusBadRequest, envelope.Envelope{Error: envelope.NewError(envelope.CodeBadRequest, "server does not accept response envelopes")})
		return
	}
	if env.To != n.id {
		writeJSON(w, http.StatusForbidden, envelope.Envelope{Error: envelope.NewError(envelope.CodeUnauthorized, "wrong recipient")})
		return
	}
	if n.ident != nil {
		authID, ok := identity.PeerIDFromTLS(r.TLS)
		if !ok || env.From != authID {
			writeJSON(w, http.StatusForbidden, envelope.Envelope{Error: envelope.NewError(envelope.CodeUnauthorized, "sender does not match TLS peer")})
			return
		}
	}
	peer, ok := n.Resolve(env.From)
	if !ok {
		writeJSON(w, http.StatusForbidden, envelope.Envelope{Error: envelope.NewError(envelope.CodeUnauthorized, "unknown sender")})
		return
	}
	if !n.peerAllowed(env.From, peer.Name) {
		writeJSON(w, http.StatusForbidden, envelope.Envelope{Error: envelope.NewError(envelope.CodeUnauthorized, "sender not allowed")})
		return
	}
	if env.Type != envelope.TypeResponse && n.seenBefore(env.ID) {
		if env.Type == envelope.TypeEvent {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		n.writeHandlerError(w, env, envelope.NewError(envelope.CodeConflict, "duplicate envelope id"))
		return
	}
	execCtx := r.Context()
	if env.Type == envelope.TypeRequest {
		reqCtx, cancel := context.WithCancel(execCtx)
		defer cancel()
		execCtx = reqCtx
		n.registerInflight(env.ID, cancel)
		defer n.unregisterInflight(env.ID)
	}
	res, err := n.executeEnvelope(execCtx, env)
	if err != nil {
		n.writeHandlerError(w, env, envelope.AsError(err))
		return
	}
	n.markSeen(env.ID)
	if env.Type == envelope.TypeEvent {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	var resBody json.RawMessage
	if res != nil {
		b, err := json.Marshal(res)
		if err != nil {
			n.writeHandlerError(w, env, envelope.NewError(envelope.CodeInternal, "encode result: "+err.Error()))
			return
		}
		resBody = b
	}
	n.writeResponse(w, http.StatusOK, envelope.Envelope{
		V:       1,
		ID:      envelope.NewID(),
		Type:    envelope.TypeResponse,
		From:    n.id,
		To:      env.From,
		Method:  env.Method,
		ReplyTo: env.ID,
		TS:      time.Now().UTC(),
		Body:    resBody,
	})
}

func (n *Node) executeEnvelope(parent context.Context, env envelope.Envelope) (any, error) {
	n.mu.Lock()
	h, ok := n.handlers[env.Method]
	n.mu.Unlock()
	if !ok {
		return nil, envelope.NewError(envelope.CodeUnknownMethod, "unknown method: "+env.Method)
	}
	select {
	case n.sem <- struct{}{}:
		defer func() { <-n.sem }()
	default:
		return nil, envelope.NewError(envelope.CodeBusy, "too many concurrent handlers")
	}
	timeout := envelope.DefaultTimeoutMS
	if env.TimeoutMS > 0 {
		timeout = env.TimeoutMS
	}
	if timeout > envelope.MaxTimeoutMS {
		timeout = envelope.MaxTimeoutMS
	}
	ctx, cancel := context.WithTimeout(parent, time.Duration(timeout)*time.Millisecond)
	defer cancel()
	ctx = context.WithValue(ctx, envIDKey{}, env.ID)
	ctx = context.WithValue(ctx, envFromKey{}, env.From)
	return invoke(h, ctx, env.From, env.Body)
}

func (n *Node) writeHandlerError(w http.ResponseWriter, req envelope.Envelope, e *envelope.Error) {
	if req.Type == envelope.TypeEvent {
		writeJSON(w, envelope.HTTPStatus(e.Code), envelope.Envelope{Error: e})
		return
	}
	n.writeResponse(w, envelope.HTTPStatus(e.Code), envelope.Envelope{
		V:       1,
		ID:      envelope.NewID(),
		Type:    envelope.TypeResponse,
		From:    n.id,
		To:      req.From,
		Method:  req.Method,
		ReplyTo: req.ID,
		TS:      time.Now().UTC(),
		Error:   e,
	})
}

func (n *Node) writeResponse(w http.ResponseWriter, status int, env envelope.Envelope) {
	if n.ident != nil {
		if err := identity.SignEnvelope(n.ident, &env); err != nil {
			n.log.Warn("sign response failed", "err", err)
		}
	}
	writeJSON(w, status, env)
}

// peerAllowed applies deny_peers (wins) then allow_peers to a sender, matching
// by exact node id or case-insensitive peer name.
func (n *Node) peerAllowed(id, name string) bool {
	match := func(list []string) bool {
		for _, rule := range list {
			if rule == id || (name != "" && strings.EqualFold(rule, name)) {
				return true
			}
		}
		return false
	}
	if match(n.cfg.DenyPeers) {
		return false
	}
	if len(n.cfg.AllowPeers) > 0 {
		return match(n.cfg.AllowPeers)
	}
	return true
}

// seenBefore reports whether id was handled within the last 24h and prunes
// older entries.
func (n *Node) seenBefore(id string) bool {
	n.seenMu.Lock()
	defer n.seenMu.Unlock()
	now := time.Now()
	for k, t := range n.seen {
		if now.Sub(t) > 24*time.Hour {
			delete(n.seen, k)
		}
	}
	t, ok := n.seen[id]
	return ok && now.Sub(t) <= 24*time.Hour
}

func (n *Node) markSeen(id string) {
	n.seenMu.Lock()
	defer n.seenMu.Unlock()
	if n.seen == nil {
		n.seen = map[string]time.Time{}
	}
	n.seen[id] = time.Now()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func invoke(h Handler, ctx context.Context, from string, body json.RawMessage) (res any, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = envelope.NewError(envelope.CodeInternal, fmt.Sprintf("handler panic: %v", rec))
		}
	}()
	return h(ctx, from, body)
}

func newToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func (n *Node) Start(ctx context.Context) error {
	n.mu.Lock()
	if n.started {
		n.mu.Unlock()
		return errors.New("node already started")
	}
	n.mu.Unlock()

	if err := os.MkdirAll(n.cfg.DataDir, 0o700); err != nil {
		return fmt.Errorf("create data_dir: %w", err)
	}
	token, err := newToken()
	if err != nil {
		return fmt.Errorf("generate local token: %w", err)
	}
	if err := os.WriteFile(localapi.TokenPath(n.cfg.DataDir), []byte(token), 0o600); err != nil {
		return fmt.Errorf("write local token: %w", err)
	}
	nodeLn, err := net.Listen("tcp", n.cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", n.cfg.Listen, err)
	}
	if n.ident != nil {
		nodeLn = tls.NewListener(nodeLn, n.tlsServer)
	}
	apiLn, err := net.Listen("tcp", n.cfg.LocalAPI)
	if err != nil {
		nodeLn.Close()
		return fmt.Errorf("listen local api %s: %w", n.cfg.LocalAPI, err)
	}
	n.logPeerPaths()
	nodeSrv := &http.Server{Handler: n.nodeHandler(), ReadHeaderTimeout: 5 * time.Second}
	apiSrv := &http.Server{Handler: localapi.HandlerWithMetrics(apiLn.Addr().String(), token, tools.New(n).Call, func() map[string]any {
		return map[string]any{"ok": true, "name": n.cfg.Name, "version": envelope.Version}
	}, n.Metrics), ReadHeaderTimeout: 5 * time.Second}

	n.mu.Lock()
	n.token = token
	n.nodeLn = nodeLn
	n.apiLn = apiLn
	n.addr = nodeLn.Addr().String()
	n.apiAddr = apiLn.Addr().String()
	n.nodeSrv = nodeSrv
	n.apiSrv = apiSrv
	n.started = true
	n.mu.Unlock()

	go func() {
		if err := nodeSrv.Serve(nodeLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			n.log.Error("node server stopped", "err", err)
		}
	}()
	go func() {
		if err := apiSrv.Serve(apiLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			n.log.Error("local api stopped", "err", err)
		}
	}()
	if n.netClient != nil {
		bgCtx, cancel := context.WithCancel(ctx)
		n.mu.Lock()
		n.cancelBg = cancel
		n.mu.Unlock()
		n.bgWG.Add(1)
		go func() {
			defer n.bgWG.Done()
			n.networkLoop(bgCtx)
		}()
	}
	go func() {
		select {
		case <-ctx.Done():
			n.Close()
		case <-n.closed:
		}
	}()
	return nil
}

func (n *Node) nodeHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/msg", n.handleMsg)
	mux.HandleFunc("PUT /v1/xfer/{tid}", n.handleXferPut)
	return mux
}

func (n *Node) handleXferPut(w http.ResponseWriter, r *http.Request) {
	if n.ident == nil {
		writeJSON(w, http.StatusForbidden, envelope.Envelope{Error: envelope.NewError(envelope.CodeUnauthorized, "dataset transfer requires a TLS identity")})
		return
	}
	authID, ok := identity.PeerIDFromTLS(r.TLS)
	if !ok {
		writeJSON(w, http.StatusForbidden, envelope.Envelope{Error: envelope.NewError(envelope.CodeUnauthorized, "missing TLS peer")})
		return
	}
	peer, ok := n.Resolve(authID)
	if !ok {
		writeJSON(w, http.StatusForbidden, envelope.Envelope{Error: envelope.NewError(envelope.CodeUnauthorized, "unknown sender")})
		return
	}
	n.xfer.ServePut(w, r, r.PathValue("tid"), authID, peer.Name)
}

func (n *Node) logPeerPaths() {
	host, _, _ := net.SplitHostPort(n.cfg.Listen)
	for _, p := range n.cfg.Peers {
		conn, err := net.Dial("udp", p.Addr)
		if err != nil {
			n.log.Warn("peer route check failed", "peer", p.Name, "addr", p.Addr, "err", err)
			continue
		}
		localIP := ""
		if ua, ok := conn.LocalAddr().(*net.UDPAddr); ok {
			localIP = ua.IP.String()
		}
		conn.Close()
		if localIP != host {
			n.log.Warn("peer traffic uses a different source ip", "peer", p.Name, "addr", p.Addr, "source_ip", localIP, "listen_ip", host)
		} else {
			n.log.Info("peer route", "peer", p.Name, "addr", p.Addr, "source_ip", localIP)
		}
	}
}

func (n *Node) Close() {
	n.closeOnce.Do(func() {
		close(n.closed)
		n.mu.Lock()
		nodeSrv := n.nodeSrv
		apiSrv := n.apiSrv
		cancelBg := n.cancelBg
		n.mu.Unlock()
		if cancelBg != nil {
			cancelBg()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if nodeSrv != nil {
			_ = nodeSrv.Shutdown(ctx)
		}
		if apiSrv != nil {
			_ = apiSrv.Shutdown(ctx)
		}
		n.bgWG.Wait()
		if n.xfer != nil {
			n.xfer.Close()
		}
		if n.sessions != nil {
			n.sessions.Close()
		}
	})
}
