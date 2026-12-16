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

	"github.com/Binary-Adventure/agent-net/internal/config"
	"github.com/Binary-Adventure/agent-net/internal/envelope"
	"github.com/Binary-Adventure/agent-net/internal/identity"
	"github.com/Binary-Adventure/agent-net/internal/inbox"
	"github.com/Binary-Adventure/agent-net/internal/localapi"
	"github.com/Binary-Adventure/agent-net/internal/sessions"
	"github.com/Binary-Adventure/agent-net/internal/tools"
	"github.com/Binary-Adventure/agent-net/internal/xfer"
)

const (
	maxConcurrent    = 32
	maxAgentMsgBytes = 256 << 10
)

type Handler func(ctx context.Context, from string, body json.RawMessage) (any, error)

type envIDKey struct{}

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

	mu        sync.Mutex
	handlers  map[string]Handler
	started   bool
	nodeLn    net.Listener
	apiLn     net.Listener
	nodeSrv   *http.Server
	apiSrv    *http.Server
	closed    chan struct{}
	closeOnce sync.Once
}

func New(cfg *config.Config, logger *slog.Logger) (*Node, error) {
	if cfg == nil {
		return nil, errors.New("nil config")
	}
	cp := *cfg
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
	n := &Node{
		cfg:      &cp,
		inbox:    inbox.New(filepath.Join(cp.DataDir, "inbox")),
		log:      logger,
		sem:      make(chan struct{}, maxConcurrent),
		client:   &http.Client{Transport: tr},
		ident:    ident,
		handlers: map[string]Handler{},
		closed:   make(chan struct{}),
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
			ctr.TLSClientConfig = identity.ClientTLS(ident, p.ID)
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
	return n, nil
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

func (n *Node) handleOffer(ctx context.Context, from string, body json.RawMessage) (any, error) {
	peer, ok := n.Resolve(from)
	if !ok {
		return nil, envelope.NewError(envelope.CodeUnauthorized, "unknown sender")
	}
	return n.xfer.HandleOffer(ctx, from, peer.Name, body)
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
	}, nil
}

type agentMsgBody struct {
	Mailbox string          `json:"mailbox,omitempty"`
	Kind    string          `json:"kind,omitempty"`
	Thread  string          `json:"thread,omitempty"`
	ReplyTo string          `json:"reply_to,omitempty"`
	Session string          `json:"session,omitempty"`
	Text    string          `json:"text,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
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
		ReceivedAt: time.Now().UTC(),
	}
	if err := n.inbox.Deliver(m.Mailbox, msg); err != nil {
		return nil, envelope.NewError(envelope.CodeInternal, err.Error())
	}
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
	return id
}

func (n *Node) Peers() []config.Peer {
	out := make([]config.Peer, len(n.cfg.Peers))
	copy(out, n.cfg.Peers)
	return out
}

func (n *Node) Resolve(to string) (config.Peer, bool) {
	return n.cfg.Resolve(to)
}

func (n *Node) Inbox() *inbox.Store {
	return n.inbox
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

func (n *Node) Transfers(id string) []xfer.Status {
	return n.xfer.Status(id)
}

func (n *Node) ReceivedDatasets() []xfer.ReceivedDataset {
	return n.xfer.Received()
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
	for _, p := range n.cfg.Peers {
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
		Mailbox: mailbox,
		Kind:    kind,
		Thread:  thread,
		ReplyTo: m.ReplyTo,
		Session: m.Session,
		Text:    m.Text,
		Data:    m.Data,
	}
	if err := n.emit(ctx, id, to, "agent.msg", body); err != nil {
		return "", "", err
	}
	return id, thread, nil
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
	out, status, err := n.do(ctx, peer, env)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, envelope.NewError(envelope.CodeInternal, fmt.Sprintf("peer returned HTTP %d for request", status))
	}
	return out.Body, nil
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
	if _, ok := n.Resolve(env.From); !ok {
		writeJSON(w, http.StatusForbidden, envelope.Envelope{Error: envelope.NewError(envelope.CodeUnauthorized, "unknown sender")})
		return
	}
	n.mu.Lock()
	h, ok := n.handlers[env.Method]
	n.mu.Unlock()
	if !ok {
		n.writeHandlerError(w, env, envelope.NewError(envelope.CodeUnknownMethod, "unknown method: "+env.Method))
		return
	}
	select {
	case n.sem <- struct{}{}:
		defer func() { <-n.sem }()
	default:
		n.writeHandlerError(w, env, envelope.NewError(envelope.CodeBusy, "too many concurrent handlers"))
		return
	}
	timeout := envelope.DefaultTimeoutMS
	if env.TimeoutMS > 0 {
		timeout = env.TimeoutMS
	}
	if timeout > envelope.MaxTimeoutMS {
		timeout = envelope.MaxTimeoutMS
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(timeout)*time.Millisecond)
	defer cancel()
	ctx = context.WithValue(ctx, envIDKey{}, env.ID)
	res, err := invoke(h, ctx, env.From, env.Body)
	if err != nil {
		n.writeHandlerError(w, env, envelope.AsError(err))
		return
	}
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
	writeJSON(w, status, env)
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
	apiSrv := &http.Server{Handler: localapi.Handler(apiLn.Addr().String(), token, tools.New(n).Call), ReadHeaderTimeout: 5 * time.Second}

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
		n.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if nodeSrv != nil {
			_ = nodeSrv.Shutdown(ctx)
		}
		if apiSrv != nil {
			_ = apiSrv.Shutdown(ctx)
		}
		if n.xfer != nil {
			n.xfer.Close()
		}
		if n.sessions != nil {
			n.sessions.Close()
		}
	})
}
