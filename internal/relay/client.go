package relay

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Binary-Adventure/agent-net/internal/config"
	"github.com/Binary-Adventure/agent-net/internal/envelope"
)

type endpoint struct {
	baseURL string
	relayID string
	hc      *http.Client
}

type Client struct {
	token     string
	nodeID    string
	endpoints []endpoint
	mu        sync.Mutex
	active    int
}

func newEndpoint(relayURL, relayID string) (endpoint, error) {
	u, err := url.Parse(relayURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return endpoint{}, fmt.Errorf("network.relay_url must be an https:// URL")
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.TLSClientConfig = PinnedTLSConfig(relayID)
	tr.TLSClientConfig.ClientSessionCache = tls.NewLRUClientSessionCache(16)
	tr.ForceAttemptHTTP2 = true
	tr.MaxIdleConnsPerHost = 8
	return endpoint{
		baseURL: strings.TrimRight(relayURL, "/"),
		relayID: relayID,
		hc:      &http.Client{Transport: tr},
	}, nil
}

func NewClient(cfg *config.NetworkConfig, nodeID string) (*Client, error) {
	if cfg == nil {
		return nil, errors.New("nil network config")
	}
	primary, err := newEndpoint(cfg.RelayURL, cfg.RelayID)
	if err != nil {
		return nil, err
	}
	endpoints := []endpoint{primary}
	for i, fb := range cfg.Fallbacks {
		ep, err := newEndpoint(fb.RelayURL, fb.RelayID)
		if err != nil {
			return nil, fmt.Errorf("network.fallbacks[%d]: %w", i, err)
		}
		endpoints = append(endpoints, ep)
	}
	return &Client{
		token:     cfg.NetworkToken,
		nodeID:    nodeID,
		endpoints: endpoints,
	}, nil
}

func (c *Client) currentEndpoint() endpoint {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.endpoints[c.active]
}

type relayAPIError struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *relayAPIError) Error() string {
	return e.Code + ": " + e.Message
}

func (c *Client) do(ctx context.Context, method, path string, body any, out any) error {
	var data []byte
	if body != nil {
		switch b := body.(type) {
		case json.RawMessage:
			data = b
		case []byte:
			data = b
		default:
			var err error
			data, err = json.Marshal(body)
			if err != nil {
				return err
			}
		}
	}
	c.mu.Lock()
	start := c.active
	c.mu.Unlock()
	var lastErr error
	for i := range c.endpoints {
		idx := (start + i) % len(c.endpoints)
		ep := c.endpoints[idx]
		var rdr io.Reader
		if body != nil {
			rdr = bytes.NewReader(data)
		}
		req, err := http.NewRequestWithContext(ctx, method, ep.baseURL+path, rdr)
		if err != nil {
			return err
		}
		if c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
		if c.nodeID != "" {
			req.Header.Set("X-Agentnet-Node", c.nodeID)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := ep.hc.Do(req)
		if err != nil {
			if mapped := mapTransportError(ctx, err); mapped != nil {
				return mapped
			}
			lastErr = err
			continue
		}
		if idx != start {
			c.mu.Lock()
			c.active = idx
			c.mu.Unlock()
		}
		return c.handleResponse(resp, out)
	}
	if mapped := mapTransportError(ctx, lastErr); mapped != nil {
		return mapped
	}
	return envelope.NewError(envelope.CodeInternal, "relay request: "+lastErr.Error())
}

func mapTransportError(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return envelope.NewError(envelope.CodeTimeout, err.Error())
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	return nil
}

func (c *Client) handleResponse(resp *http.Response, out any) error {
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4*envelope.MaxSize))
	if err != nil {
		return envelope.NewError(envelope.CodeInternal, "relay response: "+err.Error())
	}
	if resp.StatusCode != http.StatusOK {
		var er struct {
			Error *relayAPIError `json:"error"`
		}
		_ = json.Unmarshal(data, &er)
		if er.Error != nil {
			code := er.Error.Code
			switch er.Error.Code {
			case "unauthorized":
				code = string(envelope.CodeUnauthorized)
			case "bad_request":
				code = string(envelope.CodeBadRequest)
			case "too_large":
				code = string(envelope.CodeTooLarge)
			case "quota_exceeded":
				code = string(envelope.CodeQuotaExceeded)
			}
			return envelope.NewError(envelope.Code(code), er.Error.Message)
		}
		return envelope.NewError(envelope.CodeInternal, fmt.Sprintf("relay HTTP %d", resp.StatusCode))
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return envelope.NewError(envelope.CodeInternal, "decode relay response: "+err.Error())
		}
	}
	return nil
}

type InfoResponse struct {
	RelayID string `json:"relay_id"`
	Version string `json:"version"`
	Proto   int    `json:"proto"`
}

func (c *Client) Info(ctx context.Context) (InfoResponse, error) {
	var out InfoResponse
	err := c.do(ctx, http.MethodGet, "/v1/relay/info", nil, &out)
	return out, err
}

func (c *Client) Join(ctx context.Context, name string, inviteID ...string) ([]NodeView, error) {
	var out struct {
		RelayID string     `json:"relay_id"`
		Nodes   []NodeView `json:"nodes"`
	}
	body := map[string]string{"id": c.nodeID, "name": name}
	if len(inviteID) > 0 && inviteID[0] != "" {
		body["invite_id"] = inviteID[0]
	}
	if err := c.do(ctx, http.MethodPost, "/v1/relay/join", body, &out); err != nil {
		return nil, err
	}
	if out.Nodes == nil {
		out.Nodes = []NodeView{}
	}
	return out.Nodes, nil
}

func (c *Client) Nodes(ctx context.Context) ([]NodeView, error) {
	var out struct {
		Nodes []NodeView `json:"nodes"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/relay/nodes", nil, &out); err != nil {
		return nil, err
	}
	if out.Nodes == nil {
		out.Nodes = []NodeView{}
	}
	return out.Nodes, nil
}

func (c *Client) Send(ctx context.Context, env json.RawMessage) (queued int, duplicate bool, err error) {
	var out struct {
		Queued    int  `json:"queued"`
		Duplicate bool `json:"duplicate"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/relay/send", env, &out); err != nil {
		return 0, false, err
	}
	return out.Queued, out.Duplicate, nil
}

func (c *Client) Poll(ctx context.Context, waitS int) ([]json.RawMessage, []NodeView, error) {
	wctx := ctx
	cancel := func() {}
	if waitS >= 0 {
		wctx, cancel = context.WithTimeout(ctx, time.Duration(waitS+15)*time.Second)
	}
	defer cancel()
	path := "/v1/relay/poll?node=" + url.QueryEscape(c.nodeID) + "&wait=" + fmt.Sprint(waitS)
	var out struct {
		Messages []json.RawMessage `json:"messages"`
		Nodes    []NodeView        `json:"nodes"`
	}
	if err := c.do(wctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, nil, err
	}
	if out.Messages == nil {
		out.Messages = []json.RawMessage{}
	}
	return out.Messages, out.Nodes, nil
}

func (c *Client) Ack(ctx context.Context, ids []string) (int, error) {
	var out struct {
		Acked int `json:"acked"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/relay/ack", map[string]any{"node": c.nodeID, "ids": ids}, &out); err != nil {
		return 0, err
	}
	return out.Acked, nil
}

type OffsetConflictError struct {
	Offset int64
}

func (e *OffsetConflictError) Error() string {
	return fmt.Sprintf("relay blob offset conflict: current offset %d", e.Offset)
}

func (c *Client) authReq(ep endpoint, ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, ep.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if c.nodeID != "" {
		req.Header.Set("X-Agentnet-Node", c.nodeID)
	}
	return req, nil
}

// PutBlob uploads bytes [offset, totalSize) of blob tid. On an offset
// mismatch it returns *OffsetConflictError with the receiver's current offset.
func (c *Client) PutBlob(ctx context.Context, tid string, offset, totalSize int64, body io.Reader) error {
	path := "/v1/relay/blob/" + url.PathEscape(tid)
	ep := c.currentEndpoint()
	req, err := c.authReq(ep, ctx, http.MethodPut, path, body)
	if err != nil {
		return err
	}
	req.ContentLength = totalSize - offset
	req.Header.Set("X-Offset", strconv.FormatInt(offset, 10))
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := ep.hc.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
			return envelope.NewError(envelope.CodeTimeout, err.Error())
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return ctx.Err()
		}
		return envelope.NewError(envelope.CodeInternal, "relay blob upload: "+err.Error())
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	if resp.StatusCode == http.StatusConflict {
		if raw := resp.Header.Get("X-Offset"); raw != "" {
			if off, err := strconv.ParseInt(raw, 10, 64); err == nil {
				return &OffsetConflictError{Offset: off}
			}
		}
	}
	return parseBlobError(resp.StatusCode, data)
}

func parseBlobError(status int, data []byte) error {
	var er struct {
		Error *relayAPIError `json:"error"`
	}
	_ = json.Unmarshal(data, &er)
	if er.Error != nil {
		code := er.Error.Code
		switch er.Error.Code {
		case "unauthorized":
			code = string(envelope.CodeUnauthorized)
		case "bad_request":
			code = string(envelope.CodeBadRequest)
		case "too_large":
			code = string(envelope.CodeTooLarge)
		case "quota_exceeded":
			code = string(envelope.CodeQuotaExceeded)
		}
		return envelope.NewError(envelope.Code(code), er.Error.Message)
	}
	return envelope.NewError(envelope.CodeInternal, fmt.Sprintf("relay blob HTTP %d", status))
}

// GetBlob opens blob tid starting at offset; caller closes the body.
func (c *Client) GetBlob(ctx context.Context, tid string, offset int64) (io.ReadCloser, int64, error) {
	path := "/v1/relay/blob/" + url.PathEscape(tid)
	ep := c.currentEndpoint()
	req, err := c.authReq(ep, ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("X-Offset", strconv.FormatInt(offset, 10))
	resp, err := ep.hc.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, 0, ctx.Err()
		}
		return nil, 0, envelope.NewError(envelope.CodeInternal, "relay blob download: "+err.Error())
	}
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		return nil, 0, parseBlobError(resp.StatusCode, data)
	}
	return resp.Body, resp.ContentLength, nil
}

func (c *Client) DeleteBlob(ctx context.Context, tid string) error {
	path := "/v1/relay/blob/" + url.PathEscape(tid)
	ep := c.currentEndpoint()
	req, err := c.authReq(ep, ctx, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	resp, err := ep.hc.Do(req)
	if err != nil {
		return envelope.NewError(envelope.CodeInternal, "relay blob delete: "+err.Error())
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return parseBlobError(resp.StatusCode, data)
}
