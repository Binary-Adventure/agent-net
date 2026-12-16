package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Binary-Adventure/agent-net/internal/config"
	"github.com/Binary-Adventure/agent-net/internal/envelope"
)

type Client struct {
	baseURL string
	relayID string
	token   string
	nodeID  string
	hc      *http.Client
}

func NewClient(cfg *config.NetworkConfig, nodeID string) (*Client, error) {
	if cfg == nil {
		return nil, errors.New("nil network config")
	}
	u, err := url.Parse(cfg.RelayURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("network.relay_url must be an https:// URL")
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.TLSClientConfig = PinnedTLSConfig(cfg.RelayID)
	return &Client{
		baseURL: strings.TrimRight(cfg.RelayURL, "/"),
		relayID: cfg.RelayID,
		token:   cfg.NetworkToken,
		nodeID:  nodeID,
		hc:      &http.Client{Transport: tr},
	}, nil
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
	var rdr io.Reader
	if body != nil {
		var data []byte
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
		rdr = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, rdr)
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
	resp, err := c.hc.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
			return envelope.NewError(envelope.CodeTimeout, err.Error())
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return ctx.Err()
		}
		return envelope.NewError(envelope.CodeInternal, "relay request: "+err.Error())
	}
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

func (c *Client) Join(ctx context.Context, name string) ([]NodeView, error) {
	var out struct {
		RelayID string     `json:"relay_id"`
		Nodes   []NodeView `json:"nodes"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/relay/join", map[string]string{"id": c.nodeID, "name": name}, &out); err != nil {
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

func (c *Client) Poll(ctx context.Context, waitS int) ([]json.RawMessage, error) {
	wctx := ctx
	cancel := func() {}
	if waitS >= 0 {
		wctx, cancel = context.WithTimeout(ctx, time.Duration(waitS+15)*time.Second)
	}
	defer cancel()
	path := "/v1/relay/poll?node=" + url.QueryEscape(c.nodeID) + "&wait=" + fmt.Sprint(waitS)
	var out struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if err := c.do(wctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	if out.Messages == nil {
		out.Messages = []json.RawMessage{}
	}
	return out.Messages, nil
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
