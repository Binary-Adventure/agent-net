package relay

import (
	"compress/gzip"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Binary-Adventure/agent-net/internal/envelope"
	"github.com/Binary-Adventure/agent-net/internal/identity"
)

const (
	DefaultMessageTTLHours     = 168
	DefaultMaxEnvelopesPerNode = 500
	DefaultMaxEnvelopeBytes    = 1 << 20
	DefaultPollWaitMaxS        = 25
	DefaultMaxBlobBytes        = int64(20) << 30
	DefaultMaxBlobStorageBytes = int64(40) << 30
	DefaultBlobTTLHours        = 168
	onlineWindow               = 45 * time.Second
)

type Config struct {
	Listen              string   `json:"listen"`
	DataDir             string   `json:"data_dir"`
	IdentityDir         string   `json:"identity_dir,omitempty"`
	NetworkToken        string   `json:"network_token"`
	PublicURL           string   `json:"public_url,omitempty"`
	MessageTTLHours     int      `json:"message_ttl_hours,omitempty"`
	MaxEnvelopesPerNode int      `json:"max_envelopes_per_node,omitempty"`
	MaxEnvelopeBytes    int      `json:"max_envelope_bytes,omitempty"`
	PollWaitMaxS        int      `json:"poll_wait_max_s,omitempty"`
	MaxBlobBytes        int64    `json:"max_blob_bytes,omitempty"`
	MaxBlobStorageBytes int64    `json:"max_blob_storage_bytes,omitempty"`
	BlobTTLHours        int      `json:"blob_ttl_hours,omitempty"`
	RequireSignatures   bool     `json:"require_signatures,omitempty"`
	PreviousTokens      []string `json:"previous_tokens,omitempty"`
}

func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read relay config: %w", err)
	}
	var c Config
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("parse relay config: %w", err)
	}
	c.ApplyDefaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) ApplyDefaults() {
	if c.Listen == "" {
		c.Listen = "0.0.0.0:8443"
	}
	if c.DataDir == "" {
		c.DataDir = "relay-data"
	}
	if c.IdentityDir == "" {
		c.IdentityDir = filepath.Join(c.DataDir, "identity")
	}
	if c.MessageTTLHours == 0 {
		c.MessageTTLHours = DefaultMessageTTLHours
	}
	if c.MaxEnvelopesPerNode == 0 {
		c.MaxEnvelopesPerNode = DefaultMaxEnvelopesPerNode
	}
	if c.MaxEnvelopeBytes == 0 {
		c.MaxEnvelopeBytes = DefaultMaxEnvelopeBytes
	}
	if c.PollWaitMaxS == 0 {
		c.PollWaitMaxS = DefaultPollWaitMaxS
	}
	if c.MaxBlobBytes <= 0 {
		c.MaxBlobBytes = DefaultMaxBlobBytes
	}
	if c.MaxBlobStorageBytes <= 0 {
		c.MaxBlobStorageBytes = DefaultMaxBlobStorageBytes
	}
	if c.BlobTTLHours <= 0 {
		c.BlobTTLHours = DefaultBlobTTLHours
	}
}

func (c *Config) Validate() error {
	if _, _, err := net.SplitHostPort(c.Listen); err != nil {
		return fmt.Errorf("relay config: invalid listen %q: %w", c.Listen, err)
	}
	if c.DataDir == "" {
		return errors.New("relay config: data_dir is required")
	}
	if strings.TrimSpace(c.NetworkToken) == "" {
		return errors.New("relay config: network_token is required")
	}
	for _, tok := range c.PreviousTokens {
		if strings.TrimSpace(tok) == "" {
			return errors.New("relay config: previous_tokens must not contain empty tokens")
		}
	}
	if c.PublicURL != "" {
		u, err := url.Parse(c.PublicURL)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return errors.New("relay config: public_url must be an https:// URL")
		}
	}
	if c.MessageTTLHours <= 0 || c.MaxEnvelopesPerNode <= 0 || c.MaxEnvelopeBytes <= 0 || c.PollWaitMaxS <= 0 ||
		c.MaxBlobBytes <= 0 || c.MaxBlobStorageBytes <= 0 || c.BlobTTLHours <= 0 {
		return errors.New("relay config: limits must be positive")
	}
	return nil
}

type NodeInfo struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	LastSeen time.Time `json:"last_seen"`
}

type NodeView struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Online   bool      `json:"online"`
	LastSeen time.Time `json:"last_seen"`
}

type spooled struct {
	ID        string          `json:"id"`
	From      string          `json:"from"`
	To        string          `json:"to"`
	QueuedAt  time.Time       `json:"queued_at"`
	ExpiresAt time.Time       `json:"expires_at"`
	Envelope  json.RawMessage `json:"envelope"`
}

type Server struct {
	cfg     *Config
	id      *identity.Identity
	log     *slog.Logger
	spool   string
	blobs   string
	nodes   string
	now     func() time.Time
	tlsConf *tls.Config

	mu          sync.Mutex
	nodeInfo    map[string]NodeInfo
	nodeWaiters map[string]chan struct{}

	invitesPath string
	invitesMu   sync.Mutex
	invites     map[string]InviteRecord

	srv       *http.Server
	ln        net.Listener
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closeOnce sync.Once
}

func NewServer(cfg *Config, logger *slog.Logger) (*Server, error) {
	if cfg == nil {
		return nil, errors.New("nil relay config")
	}
	cp := *cfg
	cp.ApplyDefaults()
	if err := cp.Validate(); err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}
	id, err := identity.Load(cp.IdentityDir)
	if err != nil {
		return nil, err
	}
	if id == nil {
		id, err = identity.Init(cp.IdentityDir)
		if err != nil {
			return nil, fmt.Errorf("init relay identity: %w", err)
		}
	}
	spoolDir := filepath.Join(cp.DataDir, "spool")
	if err := os.MkdirAll(spoolDir, 0o700); err != nil {
		return nil, fmt.Errorf("create spool: %w", err)
	}
	blobDir := filepath.Join(cp.DataDir, "blobs")
	if err := os.MkdirAll(blobDir, 0o700); err != nil {
		return nil, fmt.Errorf("create blobs dir: %w", err)
	}
	cert := tls.Certificate{Certificate: [][]byte{id.Cert.Raw}, PrivateKey: id.Key, Leaf: id.Cert}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:         &cp,
		id:          id,
		log:         logger,
		spool:       spoolDir,
		blobs:       blobDir,
		nodes:       filepath.Join(cp.DataDir, "nodes.json"),
		now:         time.Now,
		tlsConf:     &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}},
		nodeInfo:    map[string]NodeInfo{},
		nodeWaiters: map[string]chan struct{}{},
		invitesPath: filepath.Join(cp.DataDir, "invites.json"),
		invites:     map[string]InviteRecord{},
		ctx:         ctx,
		cancel:      cancel,
	}
	s.loadNodes()
	s.loadInvites()
	s.cleanupExpired()
	return s, nil
}

func (s *Server) ID() string { return s.id.ID }

func (s *Server) Addr() string {
	if s.ln != nil {
		return s.ln.Addr().String()
	}
	return s.cfg.Listen
}

// PinnedTLSConfig trusts only the relay identity (self-signed, no domain needed).
func PinnedTLSConfig(relayID string) *tls.Config {
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, // trust is the pinned relay ID below
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 {
				return errors.New("relay certificate missing")
			}
			cert, err := x509.ParseCertificate(rawCerts[0])
			if err != nil {
				return fmt.Errorf("parse relay certificate: %w", err)
			}
			got := identity.IDFromCert(cert)
			if got != relayID {
				return fmt.Errorf("relay id mismatch: got %s, want %s", got, relayID)
			}
			return nil
		},
	}
}

func (s *Server) loadNodes() {
	data, err := os.ReadFile(s.nodes)
	if err != nil {
		return
	}
	var f struct {
		Nodes []NodeInfo `json:"nodes"`
	}
	if json.Unmarshal(data, &f) != nil {
		return
	}
	for _, n := range f.Nodes {
		if n.ID != "" {
			s.nodeInfo[n.ID] = n
		}
	}
}

func (s *Server) saveNodesLocked() error {
	list := make([]NodeInfo, 0, len(s.nodeInfo))
	for _, n := range s.nodeInfo {
		list = append(list, n)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	data, err := json.MarshalIndent(map[string]any{"nodes": list}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.nodes), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.nodes), "nodes-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	return os.Rename(name, s.nodes)
}

func (s *Server) nodeViews() []NodeView {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	out := make([]NodeView, 0, len(s.nodeInfo))
	for _, n := range s.nodeInfo {
		out = append(out, NodeView{
			ID:       n.ID,
			Name:     n.Name,
			Online:   now.Sub(n.LastSeen) <= onlineWindow,
			LastSeen: n.LastSeen,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (s *Server) waiterChan(node string) chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch, ok := s.nodeWaiters[node]
	if !ok {
		ch = make(chan struct{}, 1)
		s.nodeWaiters[node] = ch
	}
	return ch
}

func (s *Server) notify(node string) {
	s.mu.Lock()
	ch := s.nodeWaiters[node]
	s.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (s *Server) nodeDir(node string) string {
	return filepath.Join(s.spool, node)
}

func validHexID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, c := range id {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func (s *Server) cleanupExpired() {
	now := s.now()
	dirs, err := os.ReadDir(s.spool)
	if err != nil {
		return
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		dir := filepath.Join(s.spool, d.Name())
		files, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
				continue
			}
			path := filepath.Join(dir, f.Name())
			data, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			var m spooled
			if json.Unmarshal(data, &m) != nil || (!m.ExpiresAt.IsZero() && now.After(m.ExpiresAt)) {
				_ = os.Remove(path)
			}
		}
	}
	blobEntries, err := os.ReadDir(s.blobs)
	if err == nil {
		cutoff := now.Add(-time.Duration(s.cfg.BlobTTLHours) * time.Hour)
		for _, ent := range blobEntries {
			if ent.IsDir() {
				continue
			}
			info, err := ent.Info()
			if err != nil {
				continue
			}
			if info.ModTime().Before(cutoff) {
				_ = os.Remove(filepath.Join(s.blobs, ent.Name()))
			}
		}
	}
}

func (s *Server) queueEnvelope(to, from string, raw json.RawMessage, id string) (bool, error) {
	dir := s.nodeDir(to)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	path := filepath.Join(dir, id+".json")
	if _, err := os.Stat(path); err == nil {
		return true, nil // duplicate id already queued
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	count := 0
	now := s.now()
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		p := filepath.Join(dir, ent.Name())
		if data, err := os.ReadFile(p); err == nil {
			var m spooled
			if json.Unmarshal(data, &m) == nil && !m.ExpiresAt.IsZero() && now.After(m.ExpiresAt) {
				_ = os.Remove(p)
				continue
			}
		}
		count++
	}
	if count >= s.cfg.MaxEnvelopesPerNode {
		return false, errQuota
	}
	msg := spooled{
		ID:        id,
		From:      from,
		To:        to,
		QueuedAt:  now.UTC(),
		ExpiresAt: now.Add(time.Duration(s.cfg.MessageTTLHours) * time.Hour).UTC(),
		Envelope:  raw,
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(dir, id+".tmp-*")
	if err != nil {
		return false, err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(name)
		return false, err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return false, err
	}
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return false, err
	}
	return false, nil
}

var errQuota = errors.New("quota exceeded")

func (s *Server) readSpool(node string) ([]json.RawMessage, error) {
	dir := s.nodeDir(node)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	now := s.now()
	type item struct {
		queued time.Time
		raw    json.RawMessage
	}
	var items []item
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, ent.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var m spooled
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		if !m.ExpiresAt.IsZero() && now.After(m.ExpiresAt) {
			_ = os.Remove(path)
			continue
		}
		items = append(items, item{queued: m.QueuedAt, raw: m.Envelope})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].queued.Before(items[j].queued) })
	out := make([]json.RawMessage, 0, len(items))
	for _, it := range items {
		out = append(out, it.raw)
	}
	return out, nil
}

func (s *Server) Start(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return err
	}
	s.ln = ln
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/relay/info", s.handleInfo)
	mux.HandleFunc("POST /v1/relay/join", s.handleJoin)
	mux.HandleFunc("GET /v1/relay/nodes", s.handleNodes)
	mux.HandleFunc("POST /v1/relay/send", s.handleSend)
	mux.HandleFunc("GET /v1/relay/poll", s.handlePoll)
	mux.HandleFunc("POST /v1/relay/ack", s.handleAck)
	mux.HandleFunc("PUT /v1/relay/blob/{tid}", s.handleBlobPut)
	mux.HandleFunc("GET /v1/relay/blob/{tid}", s.handleBlobGet)
	mux.HandleFunc("DELETE /v1/relay/blob/{tid}", s.handleBlobDelete)
	s.srv = &http.Server{Handler: gzipJSON(mux), ReadHeaderTimeout: 5 * time.Second, TLSConfig: s.tlsConf}
	go func() {
		if err := s.srv.ServeTLS(ln, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.Error("relay server stopped", "err", err)
		}
	}()
	s.wg.Add(1)
	go s.cleanupLoop()
	go func() {
		select {
		case <-ctx.Done():
			s.Close()
		case <-s.ctx.Done():
		}
	}()
	return nil
}

func (s *Server) cleanupLoop() {
	defer s.wg.Done()
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			s.cleanupExpired()
		}
	}
}

func (s *Server) Close() {
	s.closeOnce.Do(func() {
		s.cancel()
		if s.srv != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = s.srv.Shutdown(ctx)
		}
		s.wg.Wait()
		s.mu.Lock()
		_ = s.saveNodesLocked()
		s.mu.Unlock()
	})
}

func (s *Server) authed(r *http.Request) bool {
	got := []byte(r.Header.Get("Authorization"))
	if subtle.ConstantTimeCompare(got, []byte("Bearer "+s.cfg.NetworkToken)) == 1 {
		return true
	}
	for _, tok := range s.cfg.PreviousTokens {
		if subtle.ConstantTimeCompare(got, []byte("Bearer "+tok)) == 1 {
			return true
		}
	}
	return false
}

// gzipJSON compresses relay JSON responses when the client accepts gzip.
// Blob endpoints stream raw bytes and are passed through untouched.
func gzipJSON(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/relay/blob/") || !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding")
		gz := gzip.NewWriter(w)
		next.ServeHTTP(&gzipResponseWriter{ResponseWriter: w, w: gz}, r)
		_ = gz.Close()
	})
}

type gzipResponseWriter struct {
	http.ResponseWriter
	w io.Writer
}

func (g *gzipResponseWriter) Write(b []byte) (int, error) {
	return g.w.Write(b)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"relay_id": s.ID(),
		"version":  envelope.Version,
		"proto":    envelope.Proto,
	})
}

func (s *Server) handleJoin(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "bad network token")
		return
	}
	var a struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		InviteID string `json:"invite_id,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&a); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return
	}
	if !identity.ValidID(a.ID) {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid node id")
		return
	}
	a.Name = strings.TrimSpace(a.Name)
	if a.Name == "" || len(a.Name) > 64 || strings.ContainsAny(a.Name, "\r\n") {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid node name")
		return
	}
	if a.InviteID != "" {
		if err := s.consumeInvite(a.InviteID); err != nil {
			writeErr(w, http.StatusForbidden, "unauthorized", err.Error())
			return
		}
	}
	s.mu.Lock()
	s.nodeInfo[a.ID] = NodeInfo{ID: a.ID, Name: a.Name, LastSeen: s.now().UTC()}
	err := s.saveNodesLocked()
	s.mu.Unlock()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"relay_id": s.ID(), "nodes": s.nodeViews()})
}

func (s *Server) handleNodes(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "bad network token")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"relay_id": s.ID(), "nodes": s.nodeViews()})
}

func (s *Server) handleSend(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "bad network token")
		return
	}
	limit := int64(s.cfg.MaxEnvelopeBytes) + 64<<10
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeErr(w, http.StatusRequestEntityTooLarge, "too_large", "envelope too large")
			return
		}
		writeErr(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if len(body) > s.cfg.MaxEnvelopeBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "too_large", "envelope too large")
		return
	}
	var env struct {
		V    int    `json:"v"`
		ID   string `json:"id"`
		Type string `json:"type"`
		From string `json:"from"`
		To   string `json:"to"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid envelope JSON")
		return
	}
	if env.V != 1 || !validHexID(env.ID) || env.From == "" || env.To == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid envelope fields")
		return
	}
	if env.Type != "request" && env.Type != "response" && env.Type != "event" {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid envelope type")
		return
	}
	if !identity.ValidID(env.From) {
		writeErr(w, http.StatusBadRequest, "bad_request", "from must be a 26-character node id")
		return
	}
	headerNode := strings.TrimSpace(r.Header.Get("X-Agentnet-Node"))
	if headerNode != "" && headerNode != env.From {
		writeErr(w, http.StatusBadRequest, "bad_request", "from does not match X-Agentnet-Node")
		return
	}
	var full envelope.Envelope
	if err := json.Unmarshal(body, &full); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid envelope JSON")
		return
	}
	if full.Cert != "" || full.Sig != "" {
		if err := identity.VerifyEnvelope(&full); err != nil {
			writeErr(w, http.StatusForbidden, "unauthorized", "invalid envelope signature")
			return
		}
	} else if s.cfg.RequireSignatures {
		writeErr(w, http.StatusForbidden, "unauthorized", "signature required")
		return
	}
	targets := []string{}
	if env.To == "*" {
		s.mu.Lock()
		for id := range s.nodeInfo {
			if id != env.From {
				targets = append(targets, id)
			}
		}
		s.mu.Unlock()
		sort.Strings(targets)
	} else {
		if !identity.ValidID(env.To) {
			writeErr(w, http.StatusBadRequest, "bad_request", "to must be a 26-character node id or *")
			return
		}
		targets = []string{env.To}
	}
	queued := 0
	duplicate := false
	for _, to := range targets {
		dup, err := s.queueEnvelope(to, env.From, json.RawMessage(body), env.ID)
		if errors.Is(err, errQuota) {
			writeErr(w, http.StatusTooManyRequests, "quota_exceeded", "recipient queue is full")
			return
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "internal", err.Error())
			return
		}
		if dup {
			duplicate = true
		} else {
			queued++
			s.notify(to)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"queued": queued, "duplicate": duplicate})
}

func (s *Server) handlePoll(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "bad network token")
		return
	}
	node := strings.TrimSpace(r.URL.Query().Get("node"))
	if !identity.ValidID(node) {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid node id")
		return
	}
	s.mu.Lock()
	n, ok := s.nodeInfo[node]
	if ok {
		n.LastSeen = s.now().UTC()
		s.nodeInfo[node] = n
	}
	s.mu.Unlock()
	if !ok {
		writeErr(w, http.StatusBadRequest, "bad_request", "node is not joined")
		return
	}
	waitS := s.cfg.PollWaitMaxS
	if raw := r.URL.Query().Get("wait"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 0 {
			writeErr(w, http.StatusBadRequest, "bad_request", "invalid wait")
			return
		}
		waitS = v
		if waitS > s.cfg.PollWaitMaxS {
			waitS = s.cfg.PollWaitMaxS
		}
	}
	ch := s.waiterChan(node)
	deadline := time.Now().Add(time.Duration(waitS) * time.Second)
	for {
		msgs, err := s.readSpool(node)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "internal", err.Error())
			return
		}
		if len(msgs) > 0 {
			s.writePoll(w, msgs)
			return
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			s.writePoll(w, nil)
			return
		}
		timer := time.NewTimer(remaining)
		select {
		case <-r.Context().Done():
			timer.Stop()
			return
		case <-s.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			timer.Stop()
			s.writePoll(w, nil)
			return
		case <-ch:
			timer.Stop()
		}
	}
}

// writePoll includes the node list so clients do not need a second round trip
// after every poll.
func (s *Server) writePoll(w http.ResponseWriter, msgs []json.RawMessage) {
	if msgs == nil {
		msgs = []json.RawMessage{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs, "nodes": s.nodeViews()})
}

func (s *Server) handleAck(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "bad network token")
		return
	}
	var a struct {
		Node string   `json:"node"`
		IDs  []string `json:"ids"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&a); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return
	}
	if !identity.ValidID(a.Node) {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid node id")
		return
	}
	acked := 0
	dir := s.nodeDir(a.Node)
	for _, id := range a.IDs {
		if !validHexID(id) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, id+".json")); err == nil {
			acked++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"acked": acked})
}

func (s *Server) blobStorageUsed(skipTid string) int64 {
	entries, err := os.ReadDir(s.blobs)
	if err != nil {
		return 0
	}
	var total int64
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if name == skipTid || name == skipTid+".part" {
			continue
		}
		if info, err := ent.Info(); err == nil {
			total += info.Size()
		}
	}
	return total
}

func (s *Server) handleBlobPut(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "bad network token")
		return
	}
	tid := r.PathValue("tid")
	if !validHexID(tid) {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid blob id")
		return
	}
	offset := int64(0)
	if raw := r.Header.Get("X-Offset"); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 0 {
			writeErr(w, http.StatusBadRequest, "bad_request", "invalid X-Offset")
			return
		}
		offset = v
	}
	if r.ContentLength < 0 {
		writeErr(w, http.StatusBadRequest, "bad_request", "Content-Length required")
		return
	}
	finalPath := filepath.Join(s.blobs, tid)
	partPath := finalPath + ".part"
	if info, err := os.Stat(finalPath); err == nil {
		size := info.Size()
		if offset == size && r.ContentLength == 0 {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "size": size})
			return
		}
		w.Header().Set("X-Offset", strconv.FormatInt(size, 10))
		writeErr(w, http.StatusConflict, "conflict", "blob already exists")
		return
	} else if !os.IsNotExist(err) {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	cur := int64(0)
	if info, err := os.Stat(partPath); err == nil {
		cur = info.Size()
	} else if !os.IsNotExist(err) {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if offset != cur {
		w.Header().Set("X-Offset", strconv.FormatInt(cur, 10))
		writeErr(w, http.StatusConflict, "conflict", "offset mismatch")
		return
	}
	if offset+r.ContentLength > s.cfg.MaxBlobBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "too_large", "blob exceeds max_blob_bytes")
		return
	}
	if s.blobStorageUsed(tid)+cur+r.ContentLength > s.cfg.MaxBlobStorageBytes {
		writeErr(w, http.StatusTooManyRequests, "quota_exceeded", "blob storage quota exceeded")
		return
	}
	f, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		f.Close()
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	remaining := r.ContentLength
	buf := make([]byte, 1<<20)
	var got int64
	var readErr error
	for got < remaining {
		want := remaining - got
		if want > int64(len(buf)) {
			want = int64(len(buf))
		}
		n, err := r.Body.Read(buf[:want])
		if n > 0 {
			if _, werr := f.Write(buf[:n]); werr != nil {
				f.Close()
				writeErr(w, http.StatusInternalServerError, "internal", "write blob: "+werr.Error())
				return
			}
			got += int64(n)
		}
		if got >= remaining {
			break
		}
		if err != nil {
			readErr = err
			break
		}
	}
	closeErr := f.Close()
	if readErr != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "upload interrupted: "+readErr.Error())
		return
	}
	if closeErr != nil {
		writeErr(w, http.StatusInternalServerError, "internal", closeErr.Error())
		return
	}
	if err := os.Rename(partPath, finalPath); err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "size": offset + got})
}

func (s *Server) handleBlobGet(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "bad network token")
		return
	}
	tid := r.PathValue("tid")
	if !validHexID(tid) {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid blob id")
		return
	}
	offset := int64(0)
	if raw := r.Header.Get("X-Offset"); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 0 {
			writeErr(w, http.StatusBadRequest, "bad_request", "invalid X-Offset")
			return
		}
		offset = v
	}
	path := filepath.Join(s.blobs, tid)
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		writeErr(w, http.StatusNotFound, "not_found", "blob not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if offset > info.Size() {
		writeErr(w, http.StatusBadRequest, "bad_request", "offset beyond blob size")
		return
	}
	f, err := os.Open(path)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	defer f.Close()
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			writeErr(w, http.StatusInternalServerError, "internal", err.Error())
			return
		}
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size()-offset, 10))
	w.Header().Set("X-Offset", strconv.FormatInt(offset, 10))
	w.WriteHeader(http.StatusOK)
	_, _ = io.CopyN(w, f, info.Size()-offset)
}

func (s *Server) handleBlobDelete(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "bad network token")
		return
	}
	tid := r.PathValue("tid")
	if !validHexID(tid) {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid blob id")
		return
	}
	deleted := false
	for _, p := range []string{filepath.Join(s.blobs, tid), filepath.Join(s.blobs, tid+".part")} {
		if err := os.Remove(p); err == nil {
			deleted = true
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": deleted})
}
