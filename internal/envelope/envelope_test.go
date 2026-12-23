package envelope

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func validRequest() Envelope {
	return Envelope{
		V:      1,
		ID:     "0123456789abcdef0123456789abcdef",
		Type:   TypeRequest,
		From:   "a",
		To:     "b",
		Method: "sys.ping",
		TS:     time.Now().UTC(),
		Body:   json.RawMessage(`{}`),
	}
}

func TestValidateTable(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(*Envelope)
		wantCode Code
		wantOK   bool
	}{
		{name: "valid request", mutate: func(e *Envelope) {}, wantOK: true},
		{name: "valid event", mutate: func(e *Envelope) {
			e.Type = TypeEvent
			e.Method = "agent.msg"
		}, wantOK: true},
		{name: "valid response", mutate: func(e *Envelope) {
			e.Type = TypeResponse
			e.ReplyTo = "fedcba9876543210fedcba9876543210"
			e.Body = json.RawMessage(`{"pong":true}`)
		}, wantOK: true},
		{name: "valid response with error", mutate: func(e *Envelope) {
			e.Type = TypeResponse
			e.ReplyTo = "fedcba9876543210fedcba9876543210"
			e.Body = nil
			e.Error = NewError(CodeInternal, "boom")
		}, wantOK: true},
		{name: "max timeout ok", mutate: func(e *Envelope) { e.TimeoutMS = MaxTimeoutMS }, wantOK: true},
		{name: "bad version", mutate: func(e *Envelope) { e.V = 2 }, wantCode: CodeBadRequest},
		{name: "bad id", mutate: func(e *Envelope) { e.ID = "xyz" }, wantCode: CodeBadRequest},
		{name: "uppercase id", mutate: func(e *Envelope) { e.ID = "0123456789ABCDEF0123456789abcdef" }, wantCode: CodeBadRequest},
		{name: "bad type", mutate: func(e *Envelope) { e.Type = "foo" }, wantCode: CodeBadRequest},
		{name: "missing from", mutate: func(e *Envelope) { e.From = "" }, wantCode: CodeBadRequest},
		{name: "missing to", mutate: func(e *Envelope) { e.To = "" }, wantCode: CodeBadRequest},
		{name: "zero ts", mutate: func(e *Envelope) { e.TS = time.Time{} }, wantCode: CodeBadRequest},
		{name: "bad method no dot", mutate: func(e *Envelope) { e.Method = "ping" }, wantCode: CodeBadRequest},
		{name: "bad method uppercase", mutate: func(e *Envelope) { e.Method = "Sys.Ping" }, wantCode: CodeBadRequest},
		{name: "negative timeout", mutate: func(e *Envelope) { e.TimeoutMS = -1 }, wantCode: CodeBadRequest},
		{name: "timeout too large", mutate: func(e *Envelope) { e.TimeoutMS = MaxTimeoutMS + 1 }, wantCode: CodeBadRequest},
		{name: "request with reply_to", mutate: func(e *Envelope) {
			e.ReplyTo = "fedcba9876543210fedcba9876543210"
		}, wantCode: CodeBadRequest},
		{name: "request with error", mutate: func(e *Envelope) {
			e.Error = NewError(CodeInternal, "x")
		}, wantCode: CodeBadRequest},
		{name: "event with reply_to", mutate: func(e *Envelope) {
			e.Type = TypeEvent
			e.Method = "agent.msg"
			e.ReplyTo = "fedcba9876543210fedcba9876543210"
		}, wantCode: CodeBadRequest},
		{name: "response missing reply_to", mutate: func(e *Envelope) {
			e.Type = TypeResponse
		}, wantCode: CodeBadRequest},
		{name: "response bad reply_to", mutate: func(e *Envelope) {
			e.Type = TypeResponse
			e.ReplyTo = "short"
		}, wantCode: CodeBadRequest},
		{name: "cert without sig", mutate: func(e *Envelope) { e.Cert = "abc" }, wantCode: CodeBadRequest},
		{name: "sig without cert", mutate: func(e *Envelope) { e.Sig = "abc" }, wantCode: CodeBadRequest},
		{name: "cert and sig set together", mutate: func(e *Envelope) { e.Cert = "abc"; e.Sig = "def" }, wantOK: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := validRequest()
			tc.mutate(&e)
			err := e.Validate()
			if tc.wantOK {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Validate() = nil, want code %s", tc.wantCode)
			}
			if !errors.Is(err, NewError(tc.wantCode, "")) {
				t.Fatalf("Validate() = %v, want code %s", err, tc.wantCode)
			}
		})
	}
}

func TestNewID(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		id := NewID()
		if !idRe.MatchString(id) {
			t.Fatalf("NewID() = %q, not 32 lowercase hex chars", id)
		}
		if seen[id] {
			t.Fatalf("duplicate id %q", id)
		}
		seen[id] = true
	}
}

func TestErrorIsAndStatus(t *testing.T) {
	err := NewError(CodeTimeout, "slow")
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("errors.Is(timeout, ErrTimeout) = false")
	}
	if errors.Is(err, ErrBusy) {
		t.Fatalf("errors.Is(timeout, ErrBusy) = true")
	}
	statuses := map[Code]int{
		CodeBadRequest:       400,
		CodeUnauthorized:     403,
		CodeUnknownMethod:    404,
		CodeConflict:         409,
		CodeTooLarge:         413,
		CodeChecksumMismatch: 422,
		CodeQuotaExceeded:    429,
		CodeBusy:             503,
		CodeTimeout:          504,
		CodeInternal:         500,
		CodeHandlerError:     200,
	}
	for code, want := range statuses {
		if got := HTTPStatus(code); got != want {
			t.Errorf("HTTPStatus(%s) = %d, want %d", code, got, want)
		}
	}
}
