package envelope

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"
)

const (
	Proto            = 1
	MaxSize          = 1 << 20
	DefaultTimeoutMS = 30000
	MaxTimeoutMS     = 60000
)

// Version is overridden at release build time with -ldflags -X.
var Version = "0.1.0-dev"

type Type string

const (
	TypeRequest  Type = "request"
	TypeResponse Type = "response"
	TypeEvent    Type = "event"
)

type Code string

const (
	CodeBadRequest       Code = "bad_request"
	CodeUnauthorized     Code = "unauthorized"
	CodeUnknownMethod    Code = "unknown_method"
	CodeConflict         Code = "conflict"
	CodeTooLarge         Code = "too_large"
	CodeChecksumMismatch Code = "checksum_mismatch"
	CodeQuotaExceeded    Code = "quota_exceeded"
	CodeBusy             Code = "busy"
	CodeTimeout          Code = "timeout"
	CodeInternal         Code = "internal"
	CodeHandlerError     Code = "handler_error"
)

type Error struct {
	Code    Code   `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string {
	if e.Message == "" {
		return string(e.Code)
	}
	return string(e.Code) + ": " + e.Message
}

func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t != nil && e.Code == t.Code
}

func NewError(code Code, msg string) *Error {
	return &Error{Code: code, Message: msg}
}

var (
	ErrBadRequest       = &Error{Code: CodeBadRequest}
	ErrUnauthorized     = &Error{Code: CodeUnauthorized}
	ErrUnknownMethod    = &Error{Code: CodeUnknownMethod}
	ErrConflict         = &Error{Code: CodeConflict}
	ErrTooLarge         = &Error{Code: CodeTooLarge}
	ErrChecksumMismatch = &Error{Code: CodeChecksumMismatch}
	ErrBusy             = &Error{Code: CodeBusy}
	ErrTimeout          = &Error{Code: CodeTimeout}
	ErrInternal         = &Error{Code: CodeInternal}
)

func HTTPStatus(code Code) int {
	switch code {
	case CodeBadRequest:
		return 400
	case CodeUnauthorized:
		return 403
	case CodeUnknownMethod:
		return 404
	case CodeConflict:
		return 409
	case CodeTooLarge:
		return 413
	case CodeChecksumMismatch:
		return 422
	case CodeQuotaExceeded:
		return 429
	case CodeBusy:
		return 503
	case CodeTimeout:
		return 504
	case CodeHandlerError:
		return 200
	default:
		return 500
	}
}

// AsError converts any error into a protocol Error: known errors pass through,
// a handler deadline becomes timeout, everything else handler_error.
func AsError(err error) *Error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return NewError(CodeTimeout, err.Error())
	}
	return NewError(CodeHandlerError, err.Error())
}

type Envelope struct {
	V         int             `json:"v"`
	ID        string          `json:"id"`
	Type      Type            `json:"type"`
	From      string          `json:"from"`
	To        string          `json:"to"`
	Method    string          `json:"method,omitempty"`
	ReplyTo   string          `json:"reply_to,omitempty"`
	TS        time.Time       `json:"ts"`
	TimeoutMS int             `json:"timeout_ms,omitempty"`
	Body      json.RawMessage `json:"body,omitempty"`
	Error     *Error          `json:"error,omitempty"`
	Cert      string          `json:"cert,omitempty"`
	Sig       string          `json:"sig,omitempty"`
}

var (
	idRe     = regexp.MustCompile(`^[0-9a-f]{32}$`)
	methodRe = regexp.MustCompile(`^[a-z][a-z0-9_]*\.[a-z][a-z0-9_]*$`)
)

func ValidMethod(method string) bool {
	return methodRe.MatchString(method)
}

func (e *Envelope) Validate() error {
	if e.V != 1 {
		return NewError(CodeBadRequest, fmt.Sprintf("unsupported version %d", e.V))
	}
	if !idRe.MatchString(e.ID) {
		return NewError(CodeBadRequest, "invalid id")
	}
	switch e.Type {
	case TypeRequest, TypeResponse, TypeEvent:
	default:
		return NewError(CodeBadRequest, fmt.Sprintf("invalid type %q", e.Type))
	}
	if e.From == "" {
		return NewError(CodeBadRequest, "missing from")
	}
	if e.To == "" {
		return NewError(CodeBadRequest, "missing to")
	}
	if e.TS.IsZero() {
		return NewError(CodeBadRequest, "missing ts")
	}
	if e.TimeoutMS < 0 || e.TimeoutMS > MaxTimeoutMS {
		return NewError(CodeBadRequest, "invalid timeout_ms")
	}
	if (e.Cert == "") != (e.Sig == "") {
		return NewError(CodeBadRequest, "cert and sig must be set together")
	}
	if e.Type == TypeResponse {
		if !idRe.MatchString(e.ReplyTo) {
			return NewError(CodeBadRequest, "invalid or missing reply_to")
		}
		if e.Method != "" && !ValidMethod(e.Method) {
			return NewError(CodeBadRequest, "invalid method")
		}
		return nil
	}
	if !ValidMethod(e.Method) {
		return NewError(CodeBadRequest, "invalid method")
	}
	if e.ReplyTo != "" {
		return NewError(CodeBadRequest, "reply_to is only valid on responses")
	}
	if e.Error != nil {
		return NewError(CodeBadRequest, "error is only valid on responses")
	}
	return nil
}

func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}
