package xfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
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
	"github.com/Binary-Adventure/agent-net/internal/inbox"
)

const (
	DefaultMaxDatasetBytes = int64(20) << 30
	MaxConcurrent          = 2
	PartialRetention       = 24 * time.Hour
	readChunk              = 1 << 20
	readIdleDeadline       = 60 * time.Second
	maxNoteBytes           = 1024
)

type Offer struct {
	Tid     string `json:"tid"`
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
	Mailbox string `json:"mailbox,omitempty"`
	Thread  string `json:"thread,omitempty"`
	Note    string `json:"note,omitempty"`
}

type OfferReply struct {
	Accept bool  `json:"accept"`
	Offset int64 `json:"offset"`
}

type Status struct {
	ID        string `json:"id"`
	Direction string `json:"direction"`
	Peer      string `json:"peer"`
	Name      string `json:"name"`
	Bytes     int64  `json:"bytes"`
	Total     int64  `json:"total"`
	State     string `json:"state"`
	Error     string `json:"error,omitempty"`
}

type ReceivedDataset struct {
	Tid        string    `json:"tid"`
	Name       string    `json:"name"`
	From       string    `json:"from"`
	FromName   string    `json:"from_name,omitempty"`
	Path       string    `json:"path"`
	Size       int64     `json:"size"`
	SHA256     string    `json:"sha256"`
	ReceivedAt time.Time `json:"received_at"`
	Note       string    `json:"note,omitempty"`
}

type Remote interface {
	TransferOffer(ctx context.Context, peer config.Peer, offer Offer) (OfferReply, error)
	TransferPut(ctx context.Context, peer config.Peer, tid string, offset, size int64, body io.Reader) error
}

type RelayRemote interface {
	RelaySend(ctx context.Context, peer config.Peer, offer Offer, open func(offset int64) (io.ReadCloser, error), progress func(int64)) error
	RelayOpenBlob(ctx context.Context, tid string, offset int64) (io.ReadCloser, error)
	RelayDeleteBlob(ctx context.Context, tid string) error
}

type peerResolver interface {
	ResolvePeer(to string) (config.Peer, bool)
}

type incomingState struct {
	PeerID   string
	PeerName string
	Offer    Offer
}

type Manager struct {
	cfg         *config.Config
	inbox       *inbox.Store
	remote      Remote
	log         *slog.Logger
	incomingDir string
	shareRoots  []string
	maxBytes    int64
	backoff     []time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	outgoingSem chan struct{}
	incomingSem chan struct{}

	mu          sync.Mutex
	statuses    map[string]*Status
	statusOrder []string
	received    map[string]ReceivedDataset

	incMu       sync.Mutex
	offers      map[string]*incomingState
	relayActive map[string]bool
}

func New(cfg *config.Config, box *inbox.Store, remote Remote, logger *slog.Logger) (*Manager, error) {
	if cfg == nil {
		return nil, errors.New("nil config")
	}
	if logger == nil {
		logger = slog.Default()
	}
	incoming := cfg.IncomingDir
	if incoming == "" {
		incoming = filepath.Join(cfg.DataDir, "incoming")
	}
	absIncoming, err := filepath.Abs(incoming)
	if err != nil {
		return nil, fmt.Errorf("incoming_dir: %w", err)
	}
	absIncoming = filepath.Clean(absIncoming)
	maxBytes := cfg.MaxDatasetBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxDatasetBytes
	}
	roots := make([]string, 0, len(cfg.ShareRoots))
	for _, r := range cfg.ShareRoots {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		abs, err := filepath.Abs(r)
		if err != nil {
			return nil, fmt.Errorf("share_root %q: %w", r, err)
		}
		roots = append(roots, filepath.Clean(abs))
	}
	if err := os.MkdirAll(filepath.Join(absIncoming, ".partial"), 0o700); err != nil {
		return nil, fmt.Errorf("create incoming_dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(absIncoming, ".meta"), 0o700); err != nil {
		return nil, fmt.Errorf("create incoming meta dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(cfg.DataDir, "staging"), 0o700); err != nil {
		return nil, fmt.Errorf("create staging dir: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		cfg:         cfg,
		inbox:       box,
		remote:      remote,
		log:         logger,
		incomingDir: absIncoming,
		shareRoots:  roots,
		maxBytes:    maxBytes,
		backoff:     []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second},
		ctx:         ctx,
		cancel:      cancel,
		outgoingSem: make(chan struct{}, MaxConcurrent),
		incomingSem: make(chan struct{}, MaxConcurrent),
		statuses:    map[string]*Status{},
		received:    map[string]ReceivedDataset{},
		offers:      map[string]*incomingState{},
		relayActive: map[string]bool{},
	}
	m.loadReceived()
	m.cleanupPartials()
	return m, nil
}

func (m *Manager) Close() {
	m.cancel()
	m.wg.Wait()
}

func (m *Manager) loadReceived() {
	dir := filepath.Join(m.incomingDir, ".meta")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, ent.Name()))
		if err != nil {
			continue
		}
		var rec ReceivedDataset
		if json.Unmarshal(data, &rec) != nil || rec.Tid == "" {
			continue
		}
		m.received[rec.Tid] = rec
	}
}

func (m *Manager) cleanupPartials() {
	dir := filepath.Join(m.incomingDir, ".partial")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-PartialRetention)
	for _, ent := range entries {
		info, err := ent.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			_ = os.RemoveAll(filepath.Join(dir, ent.Name()))
		}
	}
}

func ValidTid(tid string) bool {
	if len(tid) != 32 {
		return false
	}
	for _, c := range tid {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// TransferID is the wire id: hex of the first 16 bytes of
// SHA-256(content sha256 || receiver id || name).
func TransferID(contentSHA256, receiverID, name string) string {
	h := sha256.New()
	h.Write([]byte(contentSHA256))
	h.Write([]byte(receiverID))
	h.Write([]byte(name))
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:16])
}

func safeName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\:`) || strings.ContainsRune(name, 0) {
		return false
	}
	return filepath.Base(name) == name && filepath.IsLocal(name)
}

func (m *Manager) checkSharePath(absPath string) error {
	resolved, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return envelope.NewError(envelope.CodeBadRequest, "path: "+err.Error())
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return envelope.NewError(envelope.CodeBadRequest, "path: "+err.Error())
	}
	resolved = filepath.Clean(resolved)
	for _, root := range m.shareRoots {
		resolvedRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		resolvedRoot, err = filepath.Abs(resolvedRoot)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(filepath.Clean(resolvedRoot), resolved)
		if err != nil {
			continue
		}
		if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel)) {
			return nil
		}
	}
	return envelope.NewError(envelope.CodeUnauthorized, "path is outside share_roots")
}

// Send validates the peer and path, queues the transfer and returns a status id
// immediately. Packing, hashing and uploading happen in the background.
func (m *Manager) Send(ctx context.Context, to, path, mailbox, thread, note string) (string, error) {
	_ = ctx
	peer, ok := m.cfg.Resolve(to)
	if !ok {
		if pr, ok2 := m.remote.(peerResolver); ok2 {
			peer, ok = pr.ResolvePeer(to)
		}
	}
	if !ok {
		return "", envelope.NewError(envelope.CodeBadRequest, "unknown peer: "+to)
	}
	if mailbox == "" {
		mailbox = "default"
	}
	if !inbox.ValidMailbox(mailbox) {
		return "", envelope.NewError(envelope.CodeBadRequest, "invalid mailbox")
	}
	if len(note) > maxNoteBytes {
		return "", envelope.NewError(envelope.CodeBadRequest, "note is too long")
	}
	if path == "" {
		return "", envelope.NewError(envelope.CodeBadRequest, "path is required")
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", envelope.NewError(envelope.CodeBadRequest, "path: "+err.Error())
	}
	if err := m.checkSharePath(absPath); err != nil {
		return "", err
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return "", envelope.NewError(envelope.CodeBadRequest, "stat path: "+err.Error())
	}
	kind := "file"
	if info.IsDir() {
		kind = "tar"
	} else if !info.Mode().IsRegular() {
		return "", envelope.NewError(envelope.CodeBadRequest, "only regular files and directories can be sent")
	}
	name := filepath.Base(absPath)
	if !safeName(name) {
		return "", envelope.NewError(envelope.CodeBadRequest, "invalid dataset name: "+name)
	}
	statusID := envelope.NewID()
	m.mu.Lock()
	if len(m.statusOrder) >= 500 {
		drop := m.statusOrder[0]
		m.statusOrder = m.statusOrder[1:]
		delete(m.statuses, drop)
	}
	m.statuses[statusID] = &Status{ID: statusID, Direction: "out", Peer: peer.Name, Name: name, State: "queued"}
	m.statusOrder = append(m.statusOrder, statusID)
	m.mu.Unlock()

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.runOutgoing(statusID, peer, absPath, name, kind, mailbox, thread, note)
	}()
	return statusID, nil
}

func (m *Manager) updateStatus(id string, fn func(*Status)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st, ok := m.statuses[id]; ok {
		fn(st)
	}
}

func (m *Manager) failStatus(id string, msg string) {
	m.updateStatus(id, func(s *Status) {
		s.State = "failed"
		s.Error = msg
	})
}

func (m *Manager) setIncomingStatus(tid string, st *incomingState, state string, bytesRead, total int64, errMsg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.statuses[tid]
	if !ok {
		s = &Status{ID: tid, Direction: "in", Peer: st.PeerName, Name: st.Offer.Name}
		if len(m.statusOrder) >= 500 {
			drop := m.statusOrder[0]
			m.statusOrder = m.statusOrder[1:]
			delete(m.statuses, drop)
		}
		m.statuses[tid] = s
		m.statusOrder = append(m.statusOrder, tid)
	}
	s.State = state
	s.Bytes = bytesRead
	s.Total = total
	s.Error = errMsg
}

func (m *Manager) updateIncomingBytes(tid string, bytesRead int64) {
	m.updateStatus(tid, func(s *Status) {
		if bytesRead > s.Bytes {
			s.Bytes = bytesRead
		}
	})
}

type progressReader struct {
	r      io.Reader
	base   int64
	read   int64
	onRead func(int64)
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.read += int64(n)
		if p.onRead != nil {
			p.onRead(p.base + p.read)
		}
	}
	return n, err
}

func fatalTransferError(err error) bool {
	var ee *envelope.Error
	if errors.As(err, &ee) {
		switch ee.Code {
		case envelope.CodeUnauthorized, envelope.CodeTooLarge, envelope.CodeChecksumMismatch, envelope.CodeBadRequest, envelope.CodeUnknownMethod, envelope.Code("not_found"):
			return true
		}
	}
	return false
}

func (m *Manager) runOutgoing(statusID string, peer config.Peer, srcPath, name, kind, mailbox, thread, note string) {
	select {
	case m.outgoingSem <- struct{}{}:
	case <-m.ctx.Done():
		m.failStatus(statusID, "canceled")
		return
	}
	defer func() { <-m.outgoingSem }()

	uploadPath := srcPath
	if kind == "tar" {
		staging := filepath.Join(m.cfg.DataDir, "staging", statusID+".tar")
		defer os.Remove(staging)
		if err := packDir(m.ctx, srcPath, staging); err != nil {
			m.failStatus(statusID, "pack: "+err.Error())
			return
		}
		uploadPath = staging
	}
	contentSHA, size, err := hashFileCtx(m.ctx, uploadPath)
	if err != nil {
		m.failStatus(statusID, "hash: "+err.Error())
		return
	}
	if size > m.maxBytes {
		m.failStatus(statusID, "too_large: dataset exceeds max_dataset_bytes")
		return
	}
	receiverID := peer.ID
	if receiverID == "" {
		receiverID = peer.Name
	}
	tid := TransferID(contentSHA, receiverID, name)
	offer := Offer{Tid: tid, Name: name, Kind: kind, Size: size, SHA256: contentSHA, Mailbox: mailbox, Thread: thread, Note: note}
	m.updateStatus(statusID, func(s *Status) {
		s.Total = size
		s.State = "sending"
	})

	if peer.Addr == "" {
		rr, ok := m.remote.(RelayRemote)
		if !ok {
			m.failStatus(statusID, "relay transfer is not supported")
			return
		}
		m.runRelayOutgoing(statusID, peer, offer, uploadPath, rr)
		return
	}

	var lastErr error
	attempts := len(m.backoff) + 1
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(m.backoff[attempt-1])
			select {
			case <-timer.C:
			case <-m.ctx.Done():
				timer.Stop()
				m.failStatus(statusID, "canceled")
				return
			}
		}
		if m.ctx.Err() != nil {
			m.failStatus(statusID, "canceled")
			return
		}
		reply, err := m.remote.TransferOffer(m.ctx, peer, offer)
		if err != nil {
			lastErr = err
			if fatalTransferError(err) {
				m.failStatus(statusID, err.Error())
				return
			}
			continue
		}
		if !reply.Accept {
			m.failStatus(statusID, "offer rejected by peer")
			return
		}
		if reply.Offset < 0 || reply.Offset > size {
			m.failStatus(statusID, fmt.Sprintf("peer returned invalid offset %d", reply.Offset))
			return
		}
		offset := reply.Offset
		m.updateStatus(statusID, func(s *Status) {
			s.Bytes = offset
			s.State = "sending"
		})
		f, err := os.Open(uploadPath)
		if err != nil {
			m.failStatus(statusID, "open staging: "+err.Error())
			return
		}
		if offset > 0 {
			if _, err := f.Seek(offset, io.SeekStart); err != nil {
				f.Close()
				m.failStatus(statusID, "seek: "+err.Error())
				return
			}
		}
		pr := &progressReader{r: f, base: offset, onRead: func(n int64) {
			m.updateStatus(statusID, func(s *Status) {
				if n > s.Bytes {
					s.Bytes = n
				}
			})
		}}
		err = m.remote.TransferPut(m.ctx, peer, tid, offset, size, pr)
		f.Close()
		if err == nil {
			m.updateStatus(statusID, func(s *Status) {
				s.Bytes = size
				s.State = "done"
				s.Error = ""
			})
			return
		}
		lastErr = err
		if m.ctx.Err() != nil {
			m.failStatus(statusID, "canceled")
			return
		}
		if fatalTransferError(err) {
			m.failStatus(statusID, err.Error())
			return
		}
	}
	if lastErr == nil {
		lastErr = errors.New("transfer failed")
	}
	m.failStatus(statusID, lastErr.Error())
}

func (m *Manager) runRelayOutgoing(statusID string, peer config.Peer, offer Offer, uploadPath string, rr RelayRemote) {
	open := func(offset int64) (io.ReadCloser, error) {
		f, err := os.Open(uploadPath)
		if err != nil {
			return nil, err
		}
		if offset > 0 {
			if _, err := f.Seek(offset, io.SeekStart); err != nil {
				f.Close()
				return nil, err
			}
		}
		return f, nil
	}
	progress := func(n int64) {
		m.updateStatus(statusID, func(s *Status) {
			if n > s.Bytes {
				s.Bytes = n
			}
		})
	}
	attempts := len(m.backoff) + 1
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(m.backoff[attempt-1])
			select {
			case <-timer.C:
			case <-m.ctx.Done():
				timer.Stop()
				m.failStatus(statusID, "canceled")
				return
			}
		}
		if m.ctx.Err() != nil {
			m.failStatus(statusID, "canceled")
			return
		}
		err := rr.RelaySend(m.ctx, peer, offer, open, progress)
		if err == nil {
			m.updateStatus(statusID, func(s *Status) {
				s.Bytes = offer.Size
				s.State = "done"
				s.Error = ""
			})
			return
		}
		lastErr = err
		if fatalTransferError(err) {
			m.failStatus(statusID, err.Error())
			return
		}
	}
	if lastErr == nil {
		lastErr = errors.New("relay transfer failed")
	}
	m.failStatus(statusID, lastErr.Error())
}

func (m *Manager) deleteRelayBlob(rr RelayRemote, tid string) {
	dctx, cancel := context.WithTimeout(m.ctx, 15*time.Second)
	defer cancel()
	if err := rr.RelayDeleteBlob(dctx, tid); err != nil {
		m.log.Warn("relay blob delete failed", "tid", tid, "err", err)
	}
}

// StartBlobDownload handles an xfer.blob event from a network peer: validates
// the offer, queues a background download from the relay and returns promptly.
func (m *Manager) StartBlobDownload(fromID, fromName string, body json.RawMessage) error {
	var offer Offer
	if err := json.Unmarshal(body, &offer); err != nil {
		return envelope.NewError(envelope.CodeBadRequest, "bad blob offer body: "+err.Error())
	}
	if err := validateOffer(&offer, m.maxBytes); err != nil {
		return err
	}
	rr, ok := m.remote.(RelayRemote)
	if !ok {
		return envelope.NewError(envelope.CodeBadRequest, "relay download is not supported")
	}
	m.mu.Lock()
	_, done := m.received[offer.Tid]
	m.mu.Unlock()
	if done {
		return nil
	}
	m.incMu.Lock()
	if m.relayActive[offer.Tid] {
		m.incMu.Unlock()
		return nil
	}
	m.relayActive[offer.Tid] = true
	m.incMu.Unlock()
	st := &incomingState{PeerID: fromID, PeerName: fromName, Offer: offer}
	m.setIncomingStatus(offer.Tid, st, "receiving", 0, offer.Size, "")
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer func() {
			m.incMu.Lock()
			delete(m.relayActive, offer.Tid)
			m.incMu.Unlock()
		}()
		m.runBlobDownload(rr, fromID, fromName, offer, st)
	}()
	return nil
}

func (m *Manager) runBlobDownload(rr RelayRemote, fromID, fromName string, offer Offer, st *incomingState) {
	select {
	case m.incomingSem <- struct{}{}:
		defer func() { <-m.incomingSem }()
	case <-m.ctx.Done():
		m.setIncomingStatus(offer.Tid, st, "failed", 0, offer.Size, "canceled")
		return
	}
	partialPath := filepath.Join(m.incomingDir, ".partial", offer.Tid)
	cur := int64(0)
	if info, err := os.Stat(partialPath); err == nil {
		cur = info.Size()
		if cur > offer.Size {
			_ = os.Remove(partialPath)
			cur = 0
		}
	}
	attempts := len(m.backoff) + 1
	var lastErr error
	complete := false
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(m.backoff[attempt-1])
			select {
			case <-timer.C:
			case <-m.ctx.Done():
				timer.Stop()
				m.setIncomingStatus(offer.Tid, st, "failed", cur, offer.Size, "canceled")
				return
			}
		}
		if m.ctx.Err() != nil {
			m.setIncomingStatus(offer.Tid, st, "failed", cur, offer.Size, "canceled")
			return
		}
		rc, err := rr.RelayOpenBlob(m.ctx, offer.Tid, cur)
		if err != nil {
			lastErr = err
			if fatalTransferError(err) {
				break
			}
			continue
		}
		f, err := os.OpenFile(partialPath, os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			rc.Close()
			lastErr = err
			continue
		}
		if _, err := f.Seek(cur, io.SeekStart); err != nil {
			f.Close()
			rc.Close()
			lastErr = err
			continue
		}
		buf := make([]byte, readChunk)
		var readErr error
		for {
			n, rerr := rc.Read(buf)
			if n > 0 {
				if _, werr := f.Write(buf[:n]); werr != nil {
					readErr = werr
					break
				}
				cur += int64(n)
				m.updateIncomingBytes(offer.Tid, cur)
			}
			if errors.Is(rerr, io.EOF) {
				break
			}
			if rerr != nil {
				readErr = rerr
				break
			}
		}
		rc.Close()
		f.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		complete = true
		break
	}
	if !complete {
		if lastErr == nil {
			lastErr = errors.New("relay download failed")
		}
		m.setIncomingStatus(offer.Tid, st, "failed", cur, offer.Size, lastErr.Error())
		if fatalTransferError(lastErr) {
			m.deleteRelayBlob(rr, offer.Tid)
		}
		return
	}
	m.setIncomingStatus(offer.Tid, st, "verifying", offer.Size, offer.Size, "")
	sum, sz, err := hashFileCtx(m.ctx, partialPath)
	if err != nil {
		m.setIncomingStatus(offer.Tid, st, "failed", offer.Size, offer.Size, "verify: "+err.Error())
		return
	}
	if sz != offer.Size || sum != offer.SHA256 {
		_ = os.Remove(partialPath)
		m.deleteRelayBlob(rr, offer.Tid)
		m.setIncomingStatus(offer.Tid, st, "failed", offer.Size, offer.Size, "checksum mismatch")
		return
	}
	destPath, err := m.finalize(st, partialPath)
	if err != nil {
		e := envelope.AsError(err)
		m.deleteRelayBlob(rr, offer.Tid)
		m.setIncomingStatus(offer.Tid, st, "failed", offer.Size, offer.Size, e.Error())
		return
	}
	rec := ReceivedDataset{
		Tid:        offer.Tid,
		Name:       offer.Name,
		From:       fromID,
		FromName:   fromName,
		Path:       destPath,
		Size:       offer.Size,
		SHA256:     offer.SHA256,
		ReceivedAt: time.Now().UTC(),
		Note:       offer.Note,
	}
	if err := m.saveReceived(rec); err != nil {
		m.log.Warn("save received metadata", "tid", offer.Tid, "err", err)
	}
	m.setIncomingStatus(offer.Tid, st, "done", offer.Size, offer.Size, "")
	m.deleteRelayBlob(rr, offer.Tid)
	m.deliverDataset(rec, offer)
}

func hashFileCtx(ctx context.Context, path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, readChunk)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return "", 0, err
		}
		n, err := f.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
			total += int64(n)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", 0, err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), total, nil
}

func validateOffer(o *Offer, maxBytes int64) error {
	if !ValidTid(o.Tid) {
		return envelope.NewError(envelope.CodeBadRequest, "invalid tid")
	}
	if !safeName(o.Name) {
		return envelope.NewError(envelope.CodeBadRequest, "invalid dataset name")
	}
	switch o.Kind {
	case "file", "tar":
	default:
		return envelope.NewError(envelope.CodeBadRequest, "invalid kind")
	}
	if o.Size < 0 {
		return envelope.NewError(envelope.CodeBadRequest, "invalid size")
	}
	if o.Size > maxBytes {
		return envelope.NewError(envelope.CodeTooLarge, fmt.Sprintf("dataset size %d exceeds max_dataset_bytes %d", o.Size, maxBytes))
	}
	if len(o.SHA256) != 64 {
		return envelope.NewError(envelope.CodeBadRequest, "invalid sha256")
	}
	for _, c := range o.SHA256 {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return envelope.NewError(envelope.CodeBadRequest, "invalid sha256")
		}
	}
	if o.Mailbox == "" {
		o.Mailbox = "default"
	}
	if !inbox.ValidMailbox(o.Mailbox) {
		return envelope.NewError(envelope.CodeBadRequest, "invalid mailbox")
	}
	if len(o.Note) > maxNoteBytes {
		return envelope.NewError(envelope.CodeBadRequest, "note is too long")
	}
	return nil
}

// HandleOffer processes xfer.offer on the receiving side.
func (m *Manager) HandleOffer(ctx context.Context, fromID, fromName string, body json.RawMessage) (OfferReply, error) {
	_ = ctx
	var offer Offer
	if err := json.Unmarshal(body, &offer); err != nil {
		return OfferReply{}, envelope.NewError(envelope.CodeBadRequest, "bad offer body: "+err.Error())
	}
	if err := validateOffer(&offer, m.maxBytes); err != nil {
		return OfferReply{}, err
	}
	m.mu.Lock()
	rec, done := m.received[offer.Tid]
	m.mu.Unlock()
	if done {
		if rec.SHA256 != offer.SHA256 || rec.Name != offer.Name || rec.From != fromID || rec.Size != offer.Size {
			return OfferReply{}, envelope.NewError(envelope.CodeConflict, "tid already received with different metadata")
		}
		return OfferReply{Accept: true, Offset: offer.Size}, nil
	}
	m.incMu.Lock()
	st, exists := m.offers[offer.Tid]
	if exists {
		if st.PeerID != fromID || st.Offer.SHA256 != offer.SHA256 || st.Offer.Size != offer.Size || st.Offer.Name != offer.Name || st.Offer.Kind != offer.Kind {
			m.incMu.Unlock()
			return OfferReply{}, envelope.NewError(envelope.CodeConflict, "tid is already pending with different metadata")
		}
		m.incMu.Unlock()
	} else {
		st = &incomingState{PeerID: fromID, PeerName: fromName, Offer: offer}
		m.offers[offer.Tid] = st
		m.incMu.Unlock()
	}
	partial := filepath.Join(m.incomingDir, ".partial", offer.Tid)
	offset := int64(0)
	if info, err := os.Stat(partial); err == nil {
		offset = info.Size()
		if offset > offer.Size {
			_ = os.Remove(partial)
			offset = 0
		}
	} else if !os.IsNotExist(err) {
		return OfferReply{}, envelope.NewError(envelope.CodeInternal, "stat partial: "+err.Error())
	}
	return OfferReply{Accept: true, Offset: offset}, nil
}

func (m *Manager) clearOffer(tid string) {
	m.incMu.Lock()
	delete(m.offers, tid)
	m.incMu.Unlock()
}

func writePutError(w http.ResponseWriter, status int, e *envelope.Error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(envelope.Envelope{Error: e})
}

// ServePut handles PUT /v1/xfer/{tid} on the receiver.
func (m *Manager) ServePut(w http.ResponseWriter, r *http.Request, tid, fromID, fromName string) {
	if !ValidTid(tid) {
		writePutError(w, http.StatusBadRequest, envelope.NewError(envelope.CodeBadRequest, "invalid transfer id"))
		return
	}
	offsetStr := r.Header.Get("X-Offset")
	if offsetStr == "" {
		writePutError(w, http.StatusBadRequest, envelope.NewError(envelope.CodeBadRequest, "X-Offset header required"))
		return
	}
	offset, err := strconv.ParseInt(offsetStr, 10, 64)
	if err != nil || offset < 0 {
		writePutError(w, http.StatusBadRequest, envelope.NewError(envelope.CodeBadRequest, "invalid X-Offset"))
		return
	}
	m.mu.Lock()
	rec, received := m.received[tid]
	m.mu.Unlock()
	if received {
		if rec.From != fromID {
			writePutError(w, http.StatusForbidden, envelope.NewError(envelope.CodeUnauthorized, "transfer belongs to another peer"))
			return
		}
		if offset == rec.Size && r.ContentLength <= 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		w.Header().Set("X-Offset", strconv.FormatInt(rec.Size, 10))
		writePutError(w, http.StatusConflict, envelope.NewError(envelope.CodeConflict, "transfer already complete"))
		return
	}
	m.incMu.Lock()
	st, ok := m.offers[tid]
	m.incMu.Unlock()
	if !ok {
		writePutError(w, http.StatusBadRequest, envelope.NewError(envelope.CodeBadRequest, "no offer for transfer"))
		return
	}
	if st.PeerID != fromID {
		writePutError(w, http.StatusForbidden, envelope.NewError(envelope.CodeUnauthorized, "transfer belongs to another peer"))
		return
	}
	offer := st.Offer
	if offset > offer.Size {
		writePutError(w, http.StatusBadRequest, envelope.NewError(envelope.CodeBadRequest, "offset beyond size"))
		return
	}
	select {
	case m.incomingSem <- struct{}{}:
		defer func() { <-m.incomingSem }()
	default:
		writePutError(w, http.StatusServiceUnavailable, envelope.NewError(envelope.CodeBusy, "too many incoming transfers"))
		return
	}

	partialDir := filepath.Join(m.incomingDir, ".partial")
	partialPath := filepath.Join(partialDir, tid)
	cur := int64(0)
	if info, err := os.Stat(partialPath); err == nil {
		cur = info.Size()
		if cur > offer.Size {
			_ = os.Remove(partialPath)
			cur = 0
		}
	} else if !os.IsNotExist(err) {
		writePutError(w, http.StatusInternalServerError, envelope.NewError(envelope.CodeInternal, "stat partial: "+err.Error()))
		return
	}
	if offset != cur {
		w.Header().Set("X-Offset", strconv.FormatInt(cur, 10))
		writePutError(w, http.StatusConflict, envelope.NewError(envelope.CodeConflict, "offset mismatch"))
		return
	}
	remaining := offer.Size - offset
	if r.ContentLength >= 0 && r.ContentLength != remaining {
		writePutError(w, http.StatusBadRequest, envelope.NewError(envelope.CodeBadRequest, "content length does not match remaining size"))
		return
	}
	f, err := os.OpenFile(partialPath, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		writePutError(w, http.StatusInternalServerError, envelope.NewError(envelope.CodeInternal, "open partial: "+err.Error()))
		return
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		f.Close()
		writePutError(w, http.StatusInternalServerError, envelope.NewError(envelope.CodeInternal, "seek partial: "+err.Error()))
		return
	}
	m.setIncomingStatus(tid, st, "receiving", offset, offer.Size, "")

	rc := http.NewResponseController(w)
	buf := make([]byte, readChunk)
	var got int64
	var readErr error
	for got < remaining {
		_ = rc.SetReadDeadline(time.Now().Add(readIdleDeadline))
		want := remaining - got
		if want > readChunk {
			want = readChunk
		}
		n, err := r.Body.Read(buf[:want])
		if n > 0 {
			if _, werr := f.Write(buf[:n]); werr != nil {
				f.Close()
				m.setIncomingStatus(tid, st, "failed", offset+got, offer.Size, "write partial: "+werr.Error())
				writePutError(w, http.StatusInternalServerError, envelope.NewError(envelope.CodeInternal, "write partial: "+werr.Error()))
				return
			}
			got += int64(n)
			m.updateIncomingBytes(tid, offset+got)
		}
		if got >= remaining {
			break
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				readErr = io.ErrUnexpectedEOF
			} else {
				readErr = err
			}
			break
		}
	}
	f.Close()
	if readErr != nil {
		m.setIncomingStatus(tid, st, "failed", offset+got, offer.Size, "upload interrupted: "+readErr.Error())
		writePutError(w, http.StatusBadRequest, envelope.NewError(envelope.CodeBadRequest, "upload interrupted: "+readErr.Error()))
		return
	}
	m.setIncomingStatus(tid, st, "verifying", offer.Size, offer.Size, "")
	sum, sz, err := hashFileCtx(m.ctx, partialPath)
	if err != nil {
		m.setIncomingStatus(tid, st, "failed", offer.Size, offer.Size, "verify: "+err.Error())
		writePutError(w, http.StatusInternalServerError, envelope.NewError(envelope.CodeInternal, "verify: "+err.Error()))
		return
	}
	if sz != offer.Size || sum != offer.SHA256 {
		_ = os.Remove(partialPath)
		m.clearOffer(tid)
		m.setIncomingStatus(tid, st, "failed", offer.Size, offer.Size, "checksum mismatch")
		writePutError(w, http.StatusUnprocessableEntity, envelope.NewError(envelope.CodeChecksumMismatch, "checksum mismatch"))
		return
	}
	destPath, err := m.finalize(st, partialPath)
	if err != nil {
		e := envelope.AsError(err)
		if e.Code != envelope.CodeInternal {
			m.clearOffer(tid)
		}
		m.setIncomingStatus(tid, st, "failed", offer.Size, offer.Size, e.Error())
		if e.Code == envelope.CodeInternal {
			// keep partial when the final move failed for an I/O reason?
			// tar extract already removed it; finalize cleans up on unsafe input.
		}
		writePutError(w, envelope.HTTPStatus(e.Code), e)
		return
	}
	rec = ReceivedDataset{
		Tid:        tid,
		Name:       offer.Name,
		From:       fromID,
		FromName:   st.PeerName,
		Path:       destPath,
		Size:       offer.Size,
		SHA256:     offer.SHA256,
		ReceivedAt: time.Now().UTC(),
		Note:       offer.Note,
	}
	if err := m.saveReceived(rec); err != nil {
		m.log.Warn("save received metadata", "tid", tid, "err", err)
	}
	m.setIncomingStatus(tid, st, "done", offer.Size, offer.Size, "")
	m.clearOffer(tid)
	m.deliverDataset(rec, offer)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"ok":true}`))
}

func (m *Manager) finalize(st *incomingState, partialPath string) (string, error) {
	offer := st.Offer
	peerDir := st.PeerName
	if !safeName(peerDir) {
		peerDir = st.PeerID
	}
	if !safeName(peerDir) {
		peerDir = "peer-" + offer.Tid[:8]
	}
	peerDirPath := filepath.Join(m.incomingDir, peerDir)
	if err := os.MkdirAll(peerDirPath, 0o700); err != nil {
		return "", envelope.NewError(envelope.CodeInternal, "create peer dir: "+err.Error())
	}
	if offer.Kind == "file" {
		dest, err := uniquePath(peerDirPath, offer.Name, offer.Tid)
		if err != nil {
			return "", envelope.NewError(envelope.CodeInternal, err.Error())
		}
		if err := os.Rename(partialPath, dest); err != nil {
			return "", envelope.NewError(envelope.CodeInternal, "move dataset: "+err.Error())
		}
		return dest, nil
	}
	extractDir := filepath.Join(m.incomingDir, ".partial", offer.Tid+".extract")
	_ = os.RemoveAll(extractDir)
	if err := extractTar(m.ctx, partialPath, extractDir, offer.Size); err != nil {
		_ = os.RemoveAll(extractDir)
		_ = os.Remove(partialPath)
		return "", envelope.NewError(envelope.CodeBadRequest, "unsafe or invalid tar: "+err.Error())
	}
	dest, err := uniquePath(peerDirPath, offer.Name, offer.Tid)
	if err != nil {
		_ = os.RemoveAll(extractDir)
		_ = os.Remove(partialPath)
		return "", envelope.NewError(envelope.CodeInternal, err.Error())
	}
	if err := os.Rename(extractDir, dest); err != nil {
		_ = os.RemoveAll(extractDir)
		_ = os.Remove(partialPath)
		return "", envelope.NewError(envelope.CodeInternal, "move dataset dir: "+err.Error())
	}
	_ = os.Remove(partialPath)
	return dest, nil
}

func uniquePath(dir, name, tid string) (string, error) {
	candidate := filepath.Join(dir, name)
	if _, err := os.Lstat(candidate); os.IsNotExist(err) {
		return candidate, nil
	} else if err != nil {
		return "", err
	}
	base := name + "-" + tid[:8]
	candidate = filepath.Join(dir, base)
	for i := 2; ; i++ {
		if _, err := os.Lstat(candidate); os.IsNotExist(err) {
			return candidate, nil
		} else if err != nil {
			return "", err
		}
		candidate = filepath.Join(dir, fmt.Sprintf("%s-%d", base, i))
	}
}

func (m *Manager) saveReceived(rec ReceivedDataset) error {
	m.mu.Lock()
	m.received[rec.Tid] = rec
	m.mu.Unlock()
	dir := filepath.Join(m.incomingDir, ".meta")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, rec.Tid+".tmp-*")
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
	return os.Rename(name, filepath.Join(dir, rec.Tid+".json"))
}

func (m *Manager) deliverDataset(rec ReceivedDataset, offer Offer) {
	if m.inbox == nil {
		return
	}
	id := envelope.NewID()
	thread := offer.Thread
	if thread == "" {
		thread = id
	}
	msg := inbox.Message{
		ID:       id,
		From:     rec.From,
		FromName: rec.FromName,
		Kind:     "dataset",
		Thread:   thread,
		Text:     "dataset received: " + rec.Name,
		Dataset: &inbox.DatasetRef{
			Path:   rec.Path,
			Size:   rec.Size,
			SHA256: rec.SHA256,
			From:   rec.From,
			Note:   offer.Note,
		},
		ReceivedAt: rec.ReceivedAt,
	}
	if err := m.inbox.Deliver(offer.Mailbox, msg); err != nil {
		m.log.Warn("deliver dataset inbox", "err", err)
	}
}

// Status returns transfers matching id, or all transfers when id is empty.
func (m *Manager) Status(id string) []Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Status, 0)
	for _, sid := range m.statusOrder {
		if id != "" && sid != id {
			continue
		}
		if st, ok := m.statuses[sid]; ok {
			out = append(out, *st)
		}
	}
	return out
}

// Received returns metadata of successfully received datasets.
func (m *Manager) Received() []ReceivedDataset {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ReceivedDataset, 0, len(m.received))
	for _, rec := range m.received {
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ReceivedAt.Equal(out[j].ReceivedAt) {
			return out[i].Tid < out[j].Tid
		}
		return out[i].ReceivedAt.Before(out[j].ReceivedAt)
	})
	return out
}
