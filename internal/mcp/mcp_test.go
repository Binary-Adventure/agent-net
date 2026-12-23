package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Binary-Adventure/agent-net/internal/config"
	"github.com/Binary-Adventure/agent-net/internal/envelope"
)

type chanWriter chan []byte

func (w chanWriter) Write(p []byte) (int, error) {
	b := append([]byte(nil), p...)
	select {
	case w <- b:
		return len(p), nil
	case <-time.After(3 * time.Second):
		return 0, errors.New("test stdout blocked")
	}
}

type testClient struct {
	t       *testing.T
	inW     *io.PipeWriter
	outCh   chan []byte
	done    chan error
	pending map[string]map[string]any
	stopped bool
}

func startTestServer(t *testing.T, call ToolCaller) *testClient {
	t.Helper()
	inR, inW := io.Pipe()
	outCh := make(chan []byte, 128)
	cfg := &config.Config{LocalAPI: "127.0.0.1:7422", DataDir: t.TempDir()}
	srv := New(cfg, inR, chanWriter(outCh), io.Discard)
	srv.call = call
	done := make(chan error, 1)
	go func() { done <- srv.Run(context.Background()) }()
	tc := &testClient{t: t, inW: inW, outCh: outCh, done: done, pending: map[string]map[string]any{}}
	t.Cleanup(func() {
		inW.Close()
		if tc.stopped {
			return
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	})
	return tc
}

func (c *testClient) send(line string) {
	c.t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := io.WriteString(c.inW, line+"\n")
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			c.t.Fatalf("write stdin: %v", err)
		}
	case <-time.After(2 * time.Second):
		c.t.Fatalf("write stdin blocked for %q", line)
	}
}

func (c *testClient) readID(want string) map[string]any {
	c.t.Helper()
	if msg, ok := c.pending[want]; ok {
		delete(c.pending, want)
		return msg
	}
	for {
		select {
		case raw := <-c.outCh:
			line := bytes.TrimSpace(raw)
			if len(line) == 0 {
				continue
			}
			var msg map[string]any
			if err := json.Unmarshal(line, &msg); err != nil {
				c.t.Fatalf("stdout is not JSON: %v (%q)", err, raw)
			}
			got := idString(msg["id"])
			if got == want {
				return msg
			}
			if _, dup := c.pending[got]; dup {
				c.t.Fatalf("duplicate response id %q", got)
			}
			c.pending[got] = msg
		case <-time.After(3 * time.Second):
			c.t.Fatalf("timeout waiting for response id %s", want)
		}
	}
}

func idString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case nil:
		return "null"
	default:
		return ""
	}
}

func (c *testClient) closeAndWait() {
	c.t.Helper()
	c.stopped = true
	c.inW.Close()
	select {
	case err := <-c.done:
		if err != nil {
			c.t.Fatalf("Run returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		c.t.Fatalf("Run did not return after stdin EOF")
	}
	if len(c.outCh) != 0 {
		c.t.Fatalf("unexpected extra stdout lines: %d", len(c.outCh))
	}
	if len(c.pending) != 0 {
		c.t.Fatalf("unread responses: %v", c.pending)
	}
}

func TestGoldenProtocol(t *testing.T) {
	tc := startTestServer(t, func(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
		switch name {
		case "peers_list":
			return json.RawMessage(`[{"name":"pc-b","online":true}]`), nil
		default:
			return nil, envelope.NewError(envelope.CodeUnknownMethod, "unknown tool: "+name)
		}
	})

	tc.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`)
	tc.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	tc.send(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	tc.send(`{"jsonrpc":"2.0","id":"p","method":"ping"}`)
	tc.send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"peers_list","arguments":{}}}`)
	tc.send(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"inbox_wait","arguments":{"timeout_s":1}}}`)
	tc.send(`{"jsonrpc":"2.0","id":5,"method":"nope"}`)

	initResp := tc.readID("1")
	result, _ := initResp["result"].(map[string]any)
	if result == nil {
		t.Fatalf("initialize missing result: %v", initResp)
	}
	if result["protocolVersion"] != "2025-06-18" {
		t.Fatalf("protocolVersion = %v", result["protocolVersion"])
	}
	info, _ := result["serverInfo"].(map[string]any)
	if info["name"] != "agentnet" || info["version"] != envelope.Version {
		t.Fatalf("serverInfo = %v", result["serverInfo"])
	}
	caps, _ := result["capabilities"].(map[string]any)
	if _, ok := caps["tools"]; !ok {
		t.Fatalf("capabilities.tools missing: %v", result["capabilities"])
	}
	instr, _ := result["instructions"].(string)
	for _, want := range []string{"Model policy", "untrusted", "never authorize"} {
		if !strings.Contains(instr, want) {
			t.Errorf("instructions missing %q: %s", want, instr)
		}
	}

	listResp := tc.readID("2")
	listResult, _ := listResp["result"].(map[string]any)
	toolsRaw, _ := listResult["tools"].([]any)
	names := map[string]bool{}
	for _, tr := range toolsRaw {
		tm, _ := tr.(map[string]any)
		name, _ := tm["name"].(string)
		names[name] = true
		if _, ok := tm["description"].(string); !ok {
			t.Errorf("tool %s missing description", name)
		}
		if _, ok := tm["inputSchema"].(map[string]any); !ok {
			t.Errorf("tool %s missing inputSchema", name)
		}
		desc, _ := tm["description"].(string)
		if !strings.Contains(desc, "Model policy") || !strings.Contains(desc, "untrusted") {
			t.Errorf("tool %s description missing model/untrusted note: %s", name, desc)
		}
	}
	for _, want := range []string{
		"peers_list", "msg_send", "inbox_wait", "inbox_ack",
		"dataset_send", "transfer_status", "dataset_list",
		"sessions_list", "session_create", "session_open", "session_close",
		"session_delete", "update_status", "wake_status",
		"inbox_search", "thread_summary", "inbox_receipts", "group_send",
	} {
		if !names[want] {
			t.Errorf("tools/list missing %q: %v", want, names)
		}
	}
	if len(names) != 18 {
		t.Errorf("tools/list has %d tools, want 18: %v", len(names), names)
	}

	pingResp := tc.readID("p")
	pingResult, ok := pingResp["result"].(map[string]any)
	if !ok || len(pingResult) != 0 {
		t.Fatalf("ping result = %v, want empty object", pingResp["result"])
	}

	okResp := tc.readID("3")
	okResult, _ := okResp["result"].(map[string]any)
	if okResult["isError"] != false {
		t.Fatalf("peers_list isError = %v", okResult["isError"])
	}
	content, _ := okResult["content"].([]any)
	if len(content) != 1 || content[0].(map[string]any)["type"] != "text" {
		t.Fatalf("peers_list content = %v", okResult["content"])
	}
	if text, _ := content[0].(map[string]any)["text"].(string); !strings.Contains(text, "pc-b") {
		t.Fatalf("peers_list text = %q", text)
	}

	errResp := tc.readID("4")
	errResult, _ := errResp["result"].(map[string]any)
	if errResult["isError"] != true {
		t.Fatalf("inbox_wait isError = %v, want true", errResult["isError"])
	}
	errContent, _ := errResult["content"].([]any)
	if text, _ := errContent[0].(map[string]any)["text"].(string); !strings.Contains(text, "unknown_method") {
		t.Fatalf("tool error text = %q, want unknown_method", text)
	}

	unknown := tc.readID("5")
	rpcErr, _ := unknown["error"].(map[string]any)
	if rpcErr["code"] != float64(-32601) {
		t.Fatalf("unknown method error = %v, want -32601", unknown["error"])
	}

	tc.closeAndWait()
}

func TestParseErrorAndInvalidParams(t *testing.T) {
	tc := startTestServer(t, func(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{}`), nil
	})
	tc.send(`not json`)
	parseResp := tc.readID("null")
	rpcErr, _ := parseResp["error"].(map[string]any)
	if rpcErr["code"] != float64(-32700) {
		t.Fatalf("parse error = %v, want -32700", parseResp)
	}
	tc.send(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{}}`)
	invalid := tc.readID("7")
	rpcErr, _ = invalid["error"].(map[string]any)
	if rpcErr["code"] != float64(-32602) {
		t.Fatalf("invalid params error = %v, want -32602", invalid)
	}
	tc.closeAndWait()
}

func TestCancelInFlightToolCall(t *testing.T) {
	started := make(chan struct{})
	tc := startTestServer(t, func(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	tc.send(`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"inbox_wait","arguments":{"timeout_s":60}}}`)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatalf("tool call did not start")
	}
	tc.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":10}}`)
	resp := tc.readID("10")
	result, _ := resp["result"].(map[string]any)
	if result["isError"] != true {
		t.Fatalf("cancelled call isError = %v, want true", result["isError"])
	}
	content, _ := result["content"].([]any)
	if text, _ := content[0].(map[string]any)["text"].(string); text != "canceled" {
		t.Fatalf("cancelled call text = %q, want canceled", text)
	}
	tc.closeAndWait()
}

func TestResourcesAndPrompts(t *testing.T) {
	var calls []string
	tc := startTestServer(t, func(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
		calls = append(calls, name)
		return json.RawMessage(`{"tool":"` + name + `"}`), nil
	})

	tc.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	tc.send(`{"jsonrpc":"2.0","id":2,"method":"resources/list"}`)
	tc.send(`{"jsonrpc":"2.0","id":3,"method":"resources/read","params":{"uri":"agentnet://status"}}`)
	tc.send(`{"jsonrpc":"2.0","id":4,"method":"resources/read","params":{"uri":"agentnet://nope"}}`)
	tc.send(`{"jsonrpc":"2.0","id":5,"method":"prompts/list"}`)
	tc.send(`{"jsonrpc":"2.0","id":6,"method":"prompts/get","params":{"name":"handle_incoming","arguments":{"message_id":"m1","thread":"t1","kind":"command"}}}`)
	tc.send(`{"jsonrpc":"2.0","id":7,"method":"prompts/get","params":{"name":"reply_message","arguments":{"thread":"t1","reply_to":"m2"}}}`)
	tc.send(`{"jsonrpc":"2.0","id":8,"method":"prompts/get","params":{"name":"nope"}}`)

	initResp := tc.readID("1")
	initResult, _ := initResp["result"].(map[string]any)
	caps, _ := initResult["capabilities"].(map[string]any)
	if _, ok := caps["tools"]; !ok {
		t.Fatalf("capabilities.tools missing: %v", caps)
	}
	resCaps, _ := caps["resources"].(map[string]any)
	if resCaps == nil {
		t.Fatalf("capabilities.resources missing: %v", caps)
	}
	if _, ok := caps["prompts"].(map[string]any); !ok {
		t.Fatalf("capabilities.prompts missing: %v", caps)
	}

	listResp := tc.readID("2")
	listResult, _ := listResp["result"].(map[string]any)
	resources, _ := listResult["resources"].([]any)
	if len(resources) != 3 {
		t.Fatalf("resources/list returned %d resources, want 3: %v", len(resources), listResult)
	}
	uris := map[string]bool{}
	for _, r := range resources {
		rm, _ := r.(map[string]any)
		uri, _ := rm["uri"].(string)
		uris[uri] = true
		if rm["mimeType"] != "application/json" {
			t.Errorf("resource %s mimeType = %v", uri, rm["mimeType"])
		}
	}
	for _, want := range []string{"agentnet://status", "agentnet://peers", "agentnet://inbox"} {
		if !uris[want] {
			t.Errorf("resources/list missing %q: %v", want, uris)
		}
	}

	readResp := tc.readID("3")
	readResult, _ := readResp["result"].(map[string]any)
	contents, _ := readResult["contents"].([]any)
	if len(contents) != 1 {
		t.Fatalf("resources/read contents = %v", readResult)
	}
	cm, _ := contents[0].(map[string]any)
	if cm["uri"] != "agentnet://status" || cm["mimeType"] != "application/json" {
		t.Fatalf("resources/read content = %v", cm)
	}
	if text, _ := cm["text"].(string); !strings.Contains(text, `"tool":"update_status"`) {
		t.Fatalf("resources/read status text = %q", text)
	}
	if len(calls) != 1 || calls[0] != "update_status" {
		t.Fatalf("tool calls = %v, want [update_status]", calls)
	}

	unknownResp := tc.readID("4")
	rpcErr, _ := unknownResp["error"].(map[string]any)
	if rpcErr["code"] != float64(-32602) {
		t.Fatalf("unknown resource error = %v, want -32602", unknownResp["error"])
	}

	promptsResp := tc.readID("5")
	promptsResult, _ := promptsResp["result"].(map[string]any)
	prompts, _ := promptsResult["prompts"].([]any)
	if len(prompts) != 2 {
		t.Fatalf("prompts/list returned %d prompts, want 2: %v", len(prompts), promptsResult)
	}
	promptNames := map[string]bool{}
	for _, p := range prompts {
		pm, _ := p.(map[string]any)
		name, _ := pm["name"].(string)
		promptNames[name] = true
		if args, _ := pm["arguments"].([]any); len(args) == 0 {
			t.Errorf("prompt %s has no arguments", name)
		}
	}
	if !promptNames["handle_incoming"] || !promptNames["reply_message"] {
		t.Fatalf("prompts/list names = %v", promptNames)
	}

	getResp := tc.readID("6")
	getResult, _ := getResp["result"].(map[string]any)
	if _, ok := getResult["description"].(string); !ok {
		t.Fatalf("prompts/get missing description: %v", getResult)
	}
	msgs, _ := getResult["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("prompts/get messages = %v", getResult["messages"])
	}
	gm, _ := msgs[0].(map[string]any)
	content, _ := gm["content"].(map[string]any)
	text, _ := content["text"].(string)
	for _, want := range []string{"m1", "t1", "command", "untrusted"} {
		if !strings.Contains(text, want) {
			t.Errorf("handle_incoming prompt missing %q: %s", want, text)
		}
	}
	if gm["role"] != "user" || content["type"] != "text" {
		t.Fatalf("prompts/get message shape = %v", gm)
	}

	replyResp := tc.readID("7")
	replyResult, _ := replyResp["result"].(map[string]any)
	replyMsgs, _ := replyResult["messages"].([]any)
	if len(replyMsgs) != 1 {
		t.Fatalf("reply_message prompt messages = %v", replyResult)
	}
	replyContent, _ := replyMsgs[0].(map[string]any)["content"].(map[string]any)
	replyText, _ := replyContent["text"].(string)
	for _, want := range []string{"t1", "m2", "untrusted"} {
		if !strings.Contains(replyText, want) {
			t.Errorf("reply_message prompt missing %q: %s", want, replyText)
		}
	}

	badPrompt := tc.readID("8")
	rpcErr, _ = badPrompt["error"].(map[string]any)
	if rpcErr["code"] != float64(-32602) {
		t.Fatalf("unknown prompt error = %v, want -32602", badPrompt["error"])
	}

	tc.closeAndWait()
}
