package mcphealth

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scaler-tech/toad/internal/agent"
)

// TestMain lets the test binary double as a stdio MCP server: when
// GO_WANT_HELPER_PROCESS=1 it speaks newline-delimited JSON-RPC on
// stdin/stdout instead of running tests.
func TestMain(m *testing.M) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") == "1" {
		runHelperStdioServer()
		os.Exit(0)
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	os.Exit(m.Run())
}

func runHelperStdioServer() {
	// Optionally spawn a grandchild that ignores stdin (like the real server
	// behind an npx/uvx wrapper) and report its pid, so tests can assert the
	// probe kills the whole process tree.
	if pidFile := os.Getenv("HELPER_GRANDCHILD_PID_FILE"); pidFile != "" {
		gc := exec.Command("sleep", "30")
		if err := gc.Start(); err == nil {
			_ = os.WriteFile(pidFile, []byte(strconv.Itoa(gc.Process.Pid)), 0o600)
		}
	}
	sc := bufio.NewScanner(os.Stdin)
	out := json.NewEncoder(os.Stdout)
	for sc.Scan() {
		var req rpcTestRequest
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			continue
		}
		if req.ID == nil {
			continue // notification
		}
		// Emit an unrelated server notification first to prove the client
		// skips messages that are not the awaited response.
		_ = out.Encode(map[string]any{"jsonrpc": "2.0", "method": "notifications/message", "params": map[string]any{}})
		_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": testResult(req.Method, []string{"a", "b"})})
	}
}

type rpcTestRequest struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id"`
	Method  string           `json:"method"`
}

func testResult(method string, tools []string) any {
	switch method {
	case "initialize":
		return map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "fake", "version": "1"},
		}
	case "tools/list":
		list := make([]map[string]any, 0, len(tools))
		for _, t := range tools {
			list = append(list, map[string]any{"name": t, "inputSchema": map[string]any{"type": "object"}})
		}
		return map[string]any{"tools": list}
	}
	return map[string]any{}
}

// fakeHTTPServer is a minimal streamable-HTTP MCP server. sse selects the
// reply content type. It records the Authorization header of every request
// and checks that post-initialize requests carry the session id.
type fakeHTTPServer struct {
	sse   bool
	tools []string

	mu         sync.Mutex
	auths      []string
	sessionErr string
	methods    []string
}

func (f *fakeHTTPServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.auths = append(f.auths, r.Header.Get("Authorization"))
	f.mu.Unlock()
	if r.Method == http.MethodDelete {
		w.WriteHeader(http.StatusOK)
		return
	}
	body, _ := io.ReadAll(r.Body)
	var req rpcTestRequest
	_ = json.Unmarshal(body, &req)
	f.mu.Lock()
	f.methods = append(f.methods, req.Method)
	if req.Method != "initialize" && r.Header.Get("Mcp-Session-Id") != "sess-123" {
		f.sessionErr = fmt.Sprintf("%s missing session id", req.Method)
	}
	f.mu.Unlock()
	if !strings.Contains(r.Header.Get("Accept"), "text/event-stream") || !strings.Contains(r.Header.Get("Accept"), "application/json") {
		http.Error(w, "bad accept", http.StatusNotAcceptable)
		return
	}
	if req.Method == "initialize" {
		w.Header().Set("Mcp-Session-Id", "sess-123")
	}
	if req.ID == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": testResult(req.Method, f.tools)})
	if f.sse {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n")
		fmt.Fprintf(w, "event: message\ndata: %s\n\n", resp)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(resp)
}

func runHTTPProbe(t *testing.T, sse bool) {
	t.Helper()
	fake := &fakeHTTPServer{sse: sse, tools: []string{"a", "b"}}
	srv := httptest.NewServer(fake)
	defer srv.Close()

	s := agent.RenderedServer{Type: "http", URL: srv.URL, Headers: map[string]string{"Authorization": "Bearer s3cret"}}
	r := Probe(context.Background(), "sentry", s, []string{"a"}, 5*time.Second)
	if !r.OK {
		t.Fatalf("expected OK, got %+v", r)
	}
	if !reflect.DeepEqual(r.Tools, []string{"a", "b"}) {
		t.Errorf("Tools = %v, want [a b]", r.Tools)
	}
	if r.Name != "sentry" || r.CheckedAt.IsZero() {
		t.Errorf("name/checked_at not set: %+v", r)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.auths) == 0 {
		t.Fatal("no requests recorded")
	}
	for _, a := range fake.auths {
		if a != "Bearer s3cret" {
			t.Errorf("request carried Authorization %q, want configured header", a)
		}
	}
	if fake.sessionErr != "" {
		t.Error(fake.sessionErr)
	}
	want := []string{"initialize", "notifications/initialized", "tools/list"}
	if !reflect.DeepEqual(fake.methods, want) {
		t.Errorf("methods = %v, want %v", fake.methods, want)
	}
}

func TestProbe_HTTP_JSON(t *testing.T) { runHTTPProbe(t, false) }
func TestProbe_HTTP_SSE(t *testing.T)  { runHTTPProbe(t, true) }

func TestProbe_HTTP_401(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A careless server echoing the credential back must not leak it.
		http.Error(w, "invalid token "+r.Header.Get("Authorization"), http.StatusUnauthorized)
	}))
	defer srv.Close()

	s := agent.RenderedServer{Type: "http", URL: srv.URL, Headers: map[string]string{"Authorization": "Bearer s3cret-tok"}}
	r := Probe(context.Background(), "metabase", s, nil, 5*time.Second)
	if r.OK {
		t.Fatalf("expected failure, got %+v", r)
	}
	if !strings.Contains(r.Detail, "401") {
		t.Errorf("Detail %q does not mention 401", r.Detail)
	}
	if strings.Contains(r.Detail, "s3cret-tok") {
		t.Errorf("Detail leaks the token: %q", r.Detail)
	}
}

func TestProbe_HTTP_Timeout(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(block)

	start := time.Now()
	r := Probe(context.Background(), "slow", agent.RenderedServer{Type: "http", URL: srv.URL}, nil, 200*time.Millisecond)
	if r.OK {
		t.Fatal("expected failure on timeout")
	}
	if time.Since(start) > 3*time.Second {
		t.Errorf("probe did not honor timeout: took %v", time.Since(start))
	}
}

func helperStdioServer(t *testing.T) agent.RenderedServer {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return agent.RenderedServer{
		Command: exe,
		Args:    []string{"-test.run=^$"},
		Env:     map[string]string{"GO_WANT_HELPER_PROCESS": "1"},
	}
}

func TestProbe_Stdio(t *testing.T) {
	r := Probe(context.Background(), "cloudwatch", helperStdioServer(t), []string{"a", "b"}, 10*time.Second)
	if !r.OK {
		t.Fatalf("expected OK, got %+v", r)
	}
	if !reflect.DeepEqual(r.Tools, []string{"a", "b"}) {
		t.Errorf("Tools = %v, want [a b]", r.Tools)
	}
}

func TestProbe_StdioCommandMissing(t *testing.T) {
	s := agent.RenderedServer{Command: "/nonexistent/mcp-server-binary", Env: map[string]string{"API_KEY": "topsecret"}}
	r := Probe(context.Background(), "x", s, nil, 2*time.Second)
	if r.OK {
		t.Fatal("expected failure")
	}
	if strings.Contains(r.Detail, "topsecret") {
		t.Errorf("Detail leaks env value: %q", r.Detail)
	}
}

func TestProbe_StdioTimeoutKillsChild(t *testing.T) {
	// `sleep` never answers; the probe must time out and reap it promptly.
	s := agent.RenderedServer{Command: "sleep", Args: []string{"30"}}
	start := time.Now()
	r := Probe(context.Background(), "x", s, nil, 300*time.Millisecond)
	if r.OK {
		t.Fatal("expected failure")
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("probe did not kill the child on timeout: took %v", time.Since(start))
	}
	if !strings.Contains(r.Detail, "timed out") {
		t.Errorf("Detail %q does not mention timeout", r.Detail)
	}
}

func TestProbe_MissingAllowedTool(t *testing.T) {
	fake := &fakeHTTPServer{tools: []string{"a"}}
	srv := httptest.NewServer(fake)
	defer srv.Close()

	r := Probe(context.Background(), "posthog", agent.RenderedServer{Type: "http", URL: srv.URL}, []string{"a", "z"}, 5*time.Second)
	if r.OK {
		t.Fatalf("expected !OK, got %+v", r)
	}
	if !reflect.DeepEqual(r.MissingTools, []string{"z"}) {
		t.Errorf("MissingTools = %v, want [z]", r.MissingTools)
	}
	if !strings.Contains(r.Detail, "z") {
		t.Errorf("Detail %q should name the missing tool", r.Detail)
	}
	if !reflect.DeepEqual(r.Tools, []string{"a"}) {
		t.Errorf("Tools = %v, want [a] even when allowed tools are missing", r.Tools)
	}
}

func TestProbe_NoTransport(t *testing.T) {
	r := Probe(context.Background(), "x", agent.RenderedServer{}, nil, time.Second)
	if r.OK || r.Detail == "" {
		t.Fatalf("expected failure with detail, got %+v", r)
	}
}
