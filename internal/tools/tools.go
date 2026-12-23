package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/Binary-Adventure/agent-net/internal/config"
	"github.com/Binary-Adventure/agent-net/internal/envelope"
	"github.com/Binary-Adventure/agent-net/internal/inbox"
	"github.com/Binary-Adventure/agent-net/internal/sessions"
	"github.com/Binary-Adventure/agent-net/internal/update"
	"github.com/Binary-Adventure/agent-net/internal/xfer"
)

const maxAgentMsgBytes = 256 << 10

// OutgoingMessage is the tool-level view of an agent.msg event.
type OutgoingMessage struct {
	Kind     string
	Thread   string
	ReplyTo  string
	Mailbox  string
	Session  string
	Text     string
	Data     json.RawMessage
	Priority string
}

// Backend is the part of the node the tools need; *node.Node implements it.
type Backend interface {
	Peers() []config.Peer
	Resolve(to string) (config.Peer, bool)
	Request(ctx context.Context, to, method string, body any) (json.RawMessage, error)
	SendMessage(ctx context.Context, to string, m OutgoingMessage) (id, thread string, err error)
	Inbox() *inbox.Store
	WaitMax() time.Duration
	SendDataset(ctx context.Context, to, path, mailbox, thread, note string) (string, error)
	Transfers(id string) []xfer.Status
	ReceivedDatasets() []xfer.ReceivedDataset
	SessionsList(ctx context.Context, peer string) ([]sessions.PeerSessions, error)
	SessionCreate(ctx context.Context, to, name, model string) (string, sessions.Entry, error)
	SessionSetOpen(ctx context.Context, to, id string, open bool) (string, sessions.Entry, error)
	SessionDelete(ctx context.Context, to, id string) (string, sessions.Entry, error)
	UpdateStatus() update.Status
	WakeStatus() sessions.WakeStatus
	Groups() map[string][]string
}

type Handler func(ctx context.Context, args json.RawMessage) (any, error)

type Registry struct {
	b        Backend
	handlers map[string]Handler
}

func New(b Backend) *Registry {
	r := &Registry{b: b, handlers: map[string]Handler{}}
	r.handlers["peers_list"] = r.peersList
	r.handlers["msg_send"] = r.msgSend
	r.handlers["inbox_wait"] = r.inboxWait
	r.handlers["inbox_ack"] = r.inboxAck
	r.handlers["dataset_send"] = r.datasetSend
	r.handlers["transfer_status"] = r.transferStatus
	r.handlers["dataset_list"] = r.datasetList
	r.handlers["sessions_list"] = r.sessionsList
	r.handlers["session_create"] = r.sessionCreate
	r.handlers["session_open"] = r.sessionOpen
	r.handlers["session_close"] = r.sessionClose
	r.handlers["session_delete"] = r.sessionDelete
	r.handlers["update_status"] = r.updateStatus
	r.handlers["wake_status"] = r.wakeStatus
	r.handlers["inbox_search"] = r.inboxSearch
	r.handlers["thread_summary"] = r.threadSummary
	r.handlers["inbox_receipts"] = r.inboxReceipts
	r.handlers["group_send"] = r.groupSend
	return r
}

func (r *Registry) Call(ctx context.Context, name string, args json.RawMessage) (any, error) {
	h, ok := r.handlers[name]
	if !ok {
		return nil, envelope.NewError(envelope.CodeUnknownMethod, "unknown tool: "+name)
	}
	return h(ctx, args)
}

func decodeArgs(args json.RawMessage, dst any) error {
	if len(bytes.TrimSpace(args)) == 0 {
		return nil
	}
	if err := json.Unmarshal(args, dst); err != nil {
		return envelope.NewError(envelope.CodeBadRequest, "bad arguments: "+err.Error())
	}
	return nil
}

type peerStatus struct {
	Name    string `json:"name"`
	ID      string `json:"id,omitempty"`
	Addr    string `json:"addr"`
	Online  bool   `json:"online"`
	Version string `json:"version,omitempty"`
}

func (r *Registry) peersList(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct{}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	out := make([]peerStatus, 0, len(r.b.Peers()))
	for _, p := range r.b.Peers() {
		st := peerStatus{Name: p.Name, ID: p.ID, Addr: p.Addr}
		cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		raw, err := r.b.Request(cctx, p.Name, "sys.info", nil)
		cancel()
		if err == nil {
			st.Online = true
			var info struct {
				Version string `json:"version"`
			}
			if json.Unmarshal(raw, &info) == nil {
				st.Version = info.Version
			}
		}
		out = append(out, st)
	}
	return out, nil
}

type msgSendArgs struct {
	To       string          `json:"to"`
	Text     string          `json:"text"`
	Kind     string          `json:"kind"`
	Mailbox  string          `json:"mailbox"`
	Thread   string          `json:"thread"`
	ReplyTo  string          `json:"reply_to"`
	Session  string          `json:"session"`
	Data     json.RawMessage `json:"data"`
	Priority string          `json:"priority"`
}

func (r *Registry) msgSend(ctx context.Context, args json.RawMessage) (any, error) {
	var a msgSendArgs
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if a.To == "" {
		return nil, envelope.NewError(envelope.CodeBadRequest, "to is required")
	}
	if _, ok := r.b.Resolve(a.To); !ok {
		return nil, envelope.NewError(envelope.CodeBadRequest, "unknown peer: "+a.To)
	}
	if err := validateMessage(&a.Kind, &a.Mailbox, a.Text, a.Data); err != nil {
		return nil, err
	}
	if len(a.Session) > 256 || strings.ContainsAny(a.Session, "\r\n") {
		return nil, envelope.NewError(envelope.CodeBadRequest, "invalid session target (max 256 chars, single line)")
	}
	if err := validatePriority(&a.Priority); err != nil {
		return nil, err
	}
	id, thread, err := r.b.SendMessage(ctx, a.To, OutgoingMessage{
		Kind:     a.Kind,
		Thread:   a.Thread,
		ReplyTo:  a.ReplyTo,
		Mailbox:  a.Mailbox,
		Session:  a.Session,
		Text:     a.Text,
		Data:     a.Data,
		Priority: a.Priority,
	})
	if err != nil {
		return nil, err
	}
	return map[string]string{"id": id, "thread": thread}, nil
}

func validateMessage(kind, mailbox *string, text string, data json.RawMessage) error {
	if *kind == "" {
		*kind = "message"
	}
	switch *kind {
	case "message", "command", "reply":
	default:
		return envelope.NewError(envelope.CodeBadRequest, "invalid kind: "+*kind)
	}
	if *mailbox == "" {
		*mailbox = "default"
	}
	if !inbox.ValidMailbox(*mailbox) {
		return envelope.NewError(envelope.CodeBadRequest, "invalid mailbox")
	}
	if text == "" && len(data) == 0 {
		return envelope.NewError(envelope.CodeBadRequest, "text or data is required")
	}
	if len(data) > 0 && !json.Valid(data) {
		return envelope.NewError(envelope.CodeBadRequest, "data must be valid JSON")
	}
	if len(text)+len(data) > maxAgentMsgBytes {
		return envelope.NewError(envelope.CodeTooLarge, "text + data exceeds 256 KiB")
	}
	return nil
}

func validatePriority(priority *string) error {
	if *priority == "" {
		*priority = "normal"
	}
	switch *priority {
	case "low", "normal", "high":
		return nil
	}
	return envelope.NewError(envelope.CodeBadRequest, "invalid priority")
}

type inboxWaitArgs struct {
	Mailbox  string `json:"mailbox"`
	Thread   string `json:"thread"`
	TimeoutS int    `json:"timeout_s"`
	Max      int    `json:"max"`
}

func (r *Registry) inboxWait(ctx context.Context, args json.RawMessage) (any, error) {
	var a inboxWaitArgs
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if a.Mailbox == "" {
		a.Mailbox = "default"
	}
	if !inbox.ValidMailbox(a.Mailbox) {
		return nil, envelope.NewError(envelope.CodeBadRequest, "invalid mailbox")
	}
	if a.TimeoutS < 0 {
		return nil, envelope.NewError(envelope.CodeBadRequest, "timeout_s must not be negative")
	}
	if a.TimeoutS == 0 {
		a.TimeoutS = 60
	}
	if capS := int(r.b.WaitMax().Seconds()); capS > 0 && a.TimeoutS > capS {
		a.TimeoutS = capS
	}
	if a.Max < 0 {
		return nil, envelope.NewError(envelope.CodeBadRequest, "max must not be negative")
	}
	if a.Max == 0 {
		a.Max = 10
	}
	if a.Max > 100 {
		a.Max = 100
	}
	msgs, err := r.b.Inbox().Wait(ctx, inbox.WaitOpts{
		Mailbox: a.Mailbox,
		Thread:  a.Thread,
		Max:     a.Max,
		Timeout: time.Duration(a.TimeoutS) * time.Second,
	})
	if err != nil {
		return nil, err
	}
	if msgs == nil {
		msgs = []inbox.Message{}
	}
	return msgs, nil
}

func (r *Registry) inboxAck(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		IDs []string `json:"ids"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if len(a.IDs) == 0 {
		return nil, envelope.NewError(envelope.CodeBadRequest, "ids is required")
	}
	for _, id := range a.IDs {
		if !inbox.ValidID(id) {
			return nil, envelope.NewError(envelope.CodeBadRequest, "invalid id: "+id)
		}
	}
	acked, err := r.b.Inbox().Ack(a.IDs)
	if err != nil {
		return nil, err
	}
	return map[string]int{"acked": acked}, nil
}

func (r *Registry) inboxSearch(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		Mailbox string `json:"mailbox"`
		Thread  string `json:"thread"`
		From    string `json:"from"`
		Kind    string `json:"kind"`
		Query   string `json:"query"`
		Limit   int    `json:"limit"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if a.Mailbox == "" {
		a.Mailbox = "default"
	}
	if !inbox.ValidMailbox(a.Mailbox) {
		return nil, envelope.NewError(envelope.CodeBadRequest, "invalid mailbox")
	}
	if a.Limit < 0 {
		return nil, envelope.NewError(envelope.CodeBadRequest, "limit must not be negative")
	}
	msgs, err := r.b.Inbox().List(inbox.ListOpts{
		Mailbox: a.Mailbox,
		Thread:  a.Thread,
		From:    a.From,
		Kind:    a.Kind,
		Query:   a.Query,
		Limit:   a.Limit,
	})
	if err != nil {
		return nil, err
	}
	if msgs == nil {
		msgs = []inbox.Message{}
	}
	return msgs, nil
}

func (r *Registry) threadSummary(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		Mailbox string `json:"mailbox"`
		Thread  string `json:"thread"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if strings.TrimSpace(a.Thread) == "" {
		return nil, envelope.NewError(envelope.CodeBadRequest, "thread is required")
	}
	if a.Mailbox == "" {
		a.Mailbox = "default"
	}
	if !inbox.ValidMailbox(a.Mailbox) {
		return nil, envelope.NewError(envelope.CodeBadRequest, "invalid mailbox")
	}
	sum, err := r.b.Inbox().ThreadSummary(a.Mailbox, a.Thread)
	if err != nil {
		return nil, err
	}
	if sum.Participants == nil {
		sum.Participants = []string{}
	}
	return sum, nil
}

func (r *Registry) inboxReceipts(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		IDs []string `json:"ids"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	return r.b.Inbox().Receipts(a.IDs), nil
}

func (r *Registry) groupSend(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		Group    string          `json:"group"`
		Text     string          `json:"text"`
		Kind     string          `json:"kind"`
		Mailbox  string          `json:"mailbox"`
		Thread   string          `json:"thread"`
		Priority string          `json:"priority"`
		Data     json.RawMessage `json:"data"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if a.Group == "" {
		return nil, envelope.NewError(envelope.CodeBadRequest, "group is required")
	}
	members, ok := r.b.Groups()[a.Group]
	if !ok {
		return nil, envelope.NewError(envelope.CodeBadRequest, "unknown group: "+a.Group)
	}
	if err := validateMessage(&a.Kind, &a.Mailbox, a.Text, a.Data); err != nil {
		return nil, err
	}
	if err := validatePriority(&a.Priority); err != nil {
		return nil, err
	}
	sent := make([]map[string]any, 0, len(members))
	errs := make([]map[string]any, 0)
	for _, member := range members {
		id, thread, err := r.b.SendMessage(ctx, member, OutgoingMessage{
			Kind:     a.Kind,
			Thread:   a.Thread,
			Mailbox:  a.Mailbox,
			Text:     a.Text,
			Data:     a.Data,
			Priority: a.Priority,
		})
		if err != nil {
			errs = append(errs, map[string]any{"to": member, "error": err.Error()})
			continue
		}
		sent = append(sent, map[string]any{"to": member, "id": id, "thread": thread})
	}
	return map[string]any{"group": a.Group, "sent": sent, "errors": errs}, nil
}

type datasetSendArgs struct {
	To      string `json:"to"`
	Path    string `json:"path"`
	Mailbox string `json:"mailbox"`
	Thread  string `json:"thread"`
	Note    string `json:"note"`
}

func (r *Registry) datasetSend(ctx context.Context, args json.RawMessage) (any, error) {
	var a datasetSendArgs
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if a.To == "" {
		return nil, envelope.NewError(envelope.CodeBadRequest, "to is required")
	}
	if a.Path == "" {
		return nil, envelope.NewError(envelope.CodeBadRequest, "path is required")
	}
	if a.Mailbox == "" {
		a.Mailbox = "default"
	}
	if !inbox.ValidMailbox(a.Mailbox) {
		return nil, envelope.NewError(envelope.CodeBadRequest, "invalid mailbox")
	}
	id, err := r.b.SendDataset(ctx, a.To, a.Path, a.Mailbox, a.Thread, a.Note)
	if err != nil {
		return nil, err
	}
	return map[string]string{"transfer_id": id}, nil
}

func (r *Registry) transferStatus(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		TransferID string `json:"transfer_id"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	st := r.b.Transfers(a.TransferID)
	if st == nil {
		st = []xfer.Status{}
	}
	return st, nil
}

func (r *Registry) datasetList(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct{}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	rec := r.b.ReceivedDatasets()
	if rec == nil {
		rec = []xfer.ReceivedDataset{}
	}
	return rec, nil
}

func (r *Registry) sessionsList(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		Peer string `json:"peer"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	out, err := r.b.SessionsList(ctx, a.Peer)
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []sessions.PeerSessions{}
	}
	return out, nil
}

func (r *Registry) sessionCreate(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		To    string `json:"to"`
		Name  string `json:"name"`
		Model string `json:"model"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if a.Model == "" {
		a.Model = sessions.DefaultModel
	}
	if !sessions.ValidModel(a.Model) {
		return nil, envelope.NewError(envelope.CodeBadRequest, "model must be a provider/model reference")
	}
	peer, entry, err := r.b.SessionCreate(ctx, a.To, a.Name, a.Model)
	if err != nil {
		return nil, err
	}
	return map[string]any{"peer": peer, "session": entry}, nil
}

func (r *Registry) sessionOpen(ctx context.Context, args json.RawMessage) (any, error) {
	return r.sessionSetOpen(ctx, args, true)
}

func (r *Registry) sessionClose(ctx context.Context, args json.RawMessage) (any, error) {
	return r.sessionSetOpen(ctx, args, false)
}

func (r *Registry) updateStatus(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct{}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	return r.b.UpdateStatus(), nil
}

func (r *Registry) wakeStatus(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct{}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	return r.b.WakeStatus(), nil
}

func (r *Registry) sessionDelete(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		ID string `json:"id"`
		To string `json:"to"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if strings.TrimSpace(a.ID) == "" {
		return nil, envelope.NewError(envelope.CodeBadRequest, "id is required")
	}
	peer, entry, err := r.b.SessionDelete(ctx, a.To, a.ID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"peer": peer, "session": entry}, nil
}

func (r *Registry) sessionSetOpen(ctx context.Context, args json.RawMessage, open bool) (any, error) {
	var a struct {
		ID string `json:"id"`
		To string `json:"to"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if strings.TrimSpace(a.ID) == "" {
		return nil, envelope.NewError(envelope.CodeBadRequest, "id is required")
	}
	peer, entry, err := r.b.SessionSetOpen(ctx, a.To, a.ID, open)
	if err != nil {
		return nil, err
	}
	return map[string]any{"peer": peer, "session": entry}, nil
}
