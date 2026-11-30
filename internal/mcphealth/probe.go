// Package mcphealth checks that the MCP servers toad hands to the Claude CLI
// actually answer: it speaks the MCP handshake (initialize ->
// notifications/initialized -> tools/list) against exactly the rendered
// server entries written to mcp-config.json, and a Monitor repeats that on an
// interval, publishes the results to the settings table for the dashboard,
// and alerts once per health transition.
package mcphealth

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/scaler-tech/toad/internal/agent"
)

// ProtocolVersion is the MCP protocol revision the probe announces.
const ProtocolVersion = "2025-06-18"

// maxDetail bounds Result.Detail so a server's HTML error page or a chatty
// stderr can't bloat the settings row or a Slack alert.
const maxDetail = 300

// maxToolPages bounds tools/list pagination against a misbehaving server.
const maxToolPages = 20

// Result is one probe outcome for one server.
type Result struct {
	Name         string    `json:"name"`
	OK           bool      `json:"ok"`
	Detail       string    `json:"detail"` // error text, never secrets
	Tools        []string  `json:"tools"`
	MissingTools []string  `json:"missing_tools"` // allowed_tools not offered by the server
	CheckedAt    time.Time `json:"checked_at"`
}

// Probe speaks MCP: initialize -> notifications/initialized -> tools/list.
// HTTP: JSON-RPC POST, accepts application/json or text/event-stream replies,
// carries Mcp-Session-Id. stdio: spawn command with args/env, newline-delimited
// JSON-RPC, kill after reply or timeout. A missing allowed tool makes the
// server OK=false. Detail never contains header or env values.
func Probe(ctx context.Context, name string, s agent.RenderedServer, allowed []string, timeout time.Duration) Result {
	res := Result{Name: name}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var (
		tools []string
		err   error
	)
	switch {
	case s.Command != "":
		tools, err = probeStdio(ctx, s)
	case s.URL != "":
		tools, err = probeHTTP(ctx, s)
	default:
		err = errors.New("server has neither url nor command")
	}
	res.CheckedAt = time.Now()
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			err = fmt.Errorf("timed out after %s: %w", timeout, err)
		}
		res.Detail = sanitize(err.Error(), s)
		return res
	}

	sort.Strings(tools)
	res.Tools = tools
	offered := make(map[string]bool, len(tools))
	for _, t := range tools {
		offered[t] = true
	}
	for _, a := range allowed {
		if !offered[a] {
			res.MissingTools = append(res.MissingTools, a)
		}
	}
	if len(res.MissingTools) > 0 {
		res.Detail = sanitize("allowed tools not offered by server: "+strings.Join(res.MissingTools, ", "), s)
		return res
	}
	res.OK = true
	return res
}

// sanitize removes every header and env value of s from text (they may be
// credentials a server echoed back) and truncates it.
func sanitize(text string, s agent.RenderedServer) string {
	var secrets []string
	for _, v := range s.Headers {
		secrets = append(secrets, v)
		// "Bearer <tok>": also scrub the bare token.
		if _, tok, ok := strings.Cut(v, " "); ok {
			secrets = append(secrets, tok)
		}
	}
	for _, v := range s.Env {
		secrets = append(secrets, v)
	}
	// Longest first so a value containing another is scrubbed whole.
	sort.Slice(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })
	for _, v := range secrets {
		if len(v) >= 4 { // skip trivially short values that would mangle text
			text = strings.ReplaceAll(text, v, "[redacted]")
		}
	}
	text = strings.Join(strings.Fields(text), " ")
	if len(text) > maxDetail {
		text = text[:maxDetail] + "…"
	}
	return text
}

// --- JSON-RPC -------------------------------------------------------------

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      *int   `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

func (r *rpcResponse) matches(id int) bool {
	return len(r.ID) > 0 && strings.TrimSpace(string(r.ID)) == fmt.Sprint(id)
}

func initializeParams() map[string]any {
	return map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "toad-health", "version": "1"},
	}
}

type toolsListResult struct {
	Tools []struct {
		Name string `json:"name"`
	} `json:"tools"`
	NextCursor string `json:"nextCursor"`
}

// transport is one MCP connection: call sends a request and waits for its
// response; notify sends a notification.
type transport interface {
	call(ctx context.Context, id int, method string, params any) (json.RawMessage, error)
	notify(ctx context.Context, method string) error
}

// handshake runs the MCP probe sequence over t and returns the tool names.
func handshake(ctx context.Context, t transport) ([]string, error) {
	if _, err := t.call(ctx, 1, "initialize", initializeParams()); err != nil {
		return nil, fmt.Errorf("initialize: %w", err)
	}
	if err := t.notify(ctx, "notifications/initialized"); err != nil {
		return nil, fmt.Errorf("notifications/initialized: %w", err)
	}
	tools := []string{}
	cursor := ""
	for page := 0; page < maxToolPages; page++ {
		var params any
		if cursor != "" {
			params = map[string]any{"cursor": cursor}
		}
		raw, err := t.call(ctx, 2+page, "tools/list", params)
		if err != nil {
			return nil, fmt.Errorf("tools/list: %w", err)
		}
		var res toolsListResult
		if err := json.Unmarshal(raw, &res); err != nil {
			return nil, fmt.Errorf("tools/list: decoding result: %w", err)
		}
		for _, tl := range res.Tools {
			tools = append(tools, tl.Name)
		}
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	return tools, nil
}

func resultOf(resp *rpcResponse) (json.RawMessage, error) {
	if resp.Error != nil {
		return nil, fmt.Errorf("rpc error %d: %s", resp.Error.Code, resp.Error.Message)
	}
	return resp.Result, nil
}

// --- streamable HTTP ------------------------------------------------------

type httpTransport struct {
	s         agent.RenderedServer
	client    *http.Client
	sessionID string
}

func probeHTTP(ctx context.Context, s agent.RenderedServer) ([]string, error) {
	t := &httpTransport{s: s, client: &http.Client{}}
	tools, err := handshake(ctx, t)
	t.closeSession()
	return tools, err
}

func (t *httpTransport) post(ctx context.Context, req rpcRequest) (*http.Response, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, t.s.URL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	t.setHeaders(hreq)
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := t.client.Do(hreq)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	return resp, nil
}

func (t *httpTransport) setHeaders(r *http.Request) {
	for k, v := range t.s.Headers {
		r.Header.Set(k, v)
	}
	if t.sessionID != "" {
		r.Header.Set("Mcp-Session-Id", t.sessionID)
		r.Header.Set("MCP-Protocol-Version", ProtocolVersion)
	}
}

func (t *httpTransport) call(ctx context.Context, id int, method string, params any) (json.RawMessage, error) {
	resp, err := t.post(ctx, rpcRequest{JSONRPC: "2.0", ID: &id, Method: method, Params: params})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
		t.sessionID = sid
	}
	var r *rpcResponse
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		r, err = readSSE(resp.Body, id)
	} else {
		r = &rpcResponse{}
		err = json.NewDecoder(io.LimitReader(resp.Body, 10<<20)).Decode(r)
		if err == nil && !r.matches(id) {
			err = errors.New("response id does not match request")
		}
	}
	if err != nil {
		return nil, err
	}
	return resultOf(r)
}

// readSSE scans an event stream for the JSON-RPC response with the given id,
// skipping notifications and other events.
func readSSE(body io.Reader, id int) (*rpcResponse, error) {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 64*1024), 10<<20)
	var data strings.Builder
	flush := func() *rpcResponse {
		defer data.Reset()
		if data.Len() == 0 {
			return nil
		}
		var r rpcResponse
		if json.Unmarshal([]byte(data.String()), &r) == nil && r.matches(id) {
			return &r
		}
		return nil
	}
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			if r := flush(); r != nil {
				return r, nil
			}
			continue
		}
		if v, ok := strings.CutPrefix(line, "data:"); ok {
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(v, " "))
		}
	}
	if r := flush(); r != nil {
		return r, nil
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("reading event stream: %w", err)
	}
	return nil, errors.New("event stream ended without a response")
}

func (t *httpTransport) notify(ctx context.Context, method string) error {
	resp, err := t.post(ctx, rpcRequest{JSONRPC: "2.0", Method: method})
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	resp.Body.Close()
	return nil
}

// closeSession best-effort terminates the server-side session so periodic
// probes don't accumulate sessions on the server.
func (t *httpTransport) closeSession() {
	if t.sessionID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, t.s.URL, nil)
	if err != nil {
		return
	}
	t.setHeaders(req)
	if resp, err := t.client.Do(req); err == nil {
		resp.Body.Close()
	}
}

// --- stdio ----------------------------------------------------------------

type stdioTransport struct {
	stdin  io.Writer
	lines  <-chan []byte
	stderr *limitedBuffer
}

// limitedBuffer keeps the first n bytes written to it (stderr capture).
type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	n   int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := b.n - b.buf.Len(); room > 0 {
		if len(p) > room {
			b.buf.Write(p[:room])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(b.buf.String())
}

func probeStdio(ctx context.Context, s agent.RenderedServer) (tools []string, err error) {
	cmd := exec.Command(s.Command, s.Args...)
	cmd.Env = os.Environ()
	for k, v := range s.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	stderr := &limitedBuffer{n: 2048}
	cmd.Stderr = stderr
	// Bound Wait if a grandchild keeps stderr open after the child dies.
	cmd.WaitDelay = 2 * time.Second
	setProcessGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting %s: %w", s.Command, err)
	}

	done := make(chan struct{})
	lines := make(chan []byte)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64*1024), 10<<20)
		for sc.Scan() {
			b := append([]byte(nil), sc.Bytes()...)
			select {
			case lines <- b:
			case <-done:
				return
			}
		}
	}()

	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait() // closes stdout, unblocking the reader
		close(exited)
	}()

	// Teardown on every path (success, error, timeout): close stdin so
	// well-behaved servers exit on EOF, give it a moment, then SIGKILL the
	// whole process group — wrappers like npx/uvx leave the real server as a
	// grandchild that would otherwise be orphaned every round — and always
	// wait for the direct child to be reaped.
	defer func() {
		close(done)
		_ = stdin.Close()
		select {
		case <-exited:
		case <-time.After(500 * time.Millisecond):
		}
		killProcessTree(cmd)
		<-exited
	}()

	t := &stdioTransport{stdin: stdin, lines: lines, stderr: stderr}
	tools, err = handshake(ctx, t)
	if err != nil {
		if msg := stderr.String(); msg != "" {
			err = fmt.Errorf("%w (stderr: %s)", err, msg)
		}
	}
	return tools, err
}

func (t *stdioTransport) write(req rpcRequest) error {
	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	_, err = t.stdin.Write(append(b, '\n'))
	return err
}

func (t *stdioTransport) call(ctx context.Context, id int, method string, params any) (json.RawMessage, error) {
	if err := t.write(rpcRequest{JSONRPC: "2.0", ID: &id, Method: method, Params: params}); err != nil {
		return nil, fmt.Errorf("writing request: %w", err)
	}
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case line, ok := <-t.lines:
			if !ok {
				return nil, errors.New("server exited before responding")
			}
			var r rpcResponse
			if json.Unmarshal(line, &r) != nil || !r.matches(id) {
				continue // log line, notification, or server request
			}
			return resultOf(&r)
		}
	}
}

func (t *stdioTransport) notify(_ context.Context, method string) error {
	return t.write(rpcRequest{JSONRPC: "2.0", Method: method})
}
