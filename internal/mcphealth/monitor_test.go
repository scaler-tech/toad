package mcphealth

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scaler-tech/toad/internal/agent"
)

type memStore struct {
	mu     sync.Mutex
	writes map[string][]string
}

func (s *memStore) SetSetting(key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writes == nil {
		s.writes = map[string][]string{}
	}
	s.writes[key] = append(s.writes[key], value)
	return nil
}

func (s *memStore) get(key string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.writes[key]...)
}

func TestMonitor_AlertsOnceOnTransition(t *testing.T) {
	seq := []bool{true, false, false, true}
	round := 0
	store := &memStore{}
	var alerts []string
	servers := map[string]agent.RenderedServer{"metabase": {Type: "http", URL: "http://x"}}
	m := NewMonitor(servers, map[string][]string{"metabase": {"query"}}, store, time.Hour, func(text string) {
		alerts = append(alerts, text)
	})
	m.probe = func(ctx context.Context, name string, s agent.RenderedServer, allowed []string, timeout time.Duration) Result {
		ok := seq[round]
		r := Result{Name: name, OK: ok, CheckedAt: time.Now()}
		if !ok {
			r.Detail = "HTTP 401: unauthorized"
		}
		return r
	}

	// Hysteresis: one failed probe is not enough; the second consecutive
	// failure turns the server red. One success recovers it at once.
	wantHealthy := []bool{true, true, false, true}
	for round = 0; round < len(seq); round++ {
		m.runOnce(context.Background())
		if got := m.Healthy()["metabase"]; got != wantHealthy[round] {
			t.Errorf("round %d: Healthy()[metabase] = %v, want %v", round, got, wantHealthy[round])
		}
	}

	if len(alerts) != 2 {
		t.Fatalf("expected 2 alerts, got %d: %q", len(alerts), alerts)
	}
	if want := ":red_circle: MCP server metabase is unhealthy: HTTP 401: unauthorized"; alerts[0] != want {
		t.Errorf("alert[0] = %q, want %q", alerts[0], want)
	}
	if want := ":large_green_circle: MCP server metabase recovered"; alerts[1] != want {
		t.Errorf("alert[1] = %q, want %q", alerts[1], want)
	}

	writes := store.get(SettingKey)
	if SettingKey != "mcp_health" {
		t.Errorf("SettingKey = %q", SettingKey)
	}
	if len(writes) != len(seq) {
		t.Fatalf("expected %d mcp_health writes, got %d", len(seq), len(writes))
	}
	for i, w := range writes {
		var results []Result
		if err := json.Unmarshal([]byte(w), &results); err != nil {
			t.Fatalf("write %d not JSON []Result: %v (%s)", i, err, w)
		}
		if len(results) != 1 || results[0].Name != "metabase" || results[0].OK != wantHealthy[i] {
			t.Errorf("write %d = %+v", i, results)
		}
	}
}

func TestMonitor_InvalidServersShowRed(t *testing.T) {
	store := &memStore{}
	var alerts []string
	m := NewMonitor(map[string]agent.RenderedServer{}, nil, store, time.Hour, func(text string) { alerts = append(alerts, text) })
	m.SetInvalid(map[string][]string{"posthog": {"POSTHOG_KEY", "POSTHOG_HOST"}})
	m.probe = func(context.Context, string, agent.RenderedServer, []string, time.Duration) Result {
		t.Fatal("invalid servers must not be probed")
		return Result{}
	}
	m.runOnce(context.Background())
	m.runOnce(context.Background())

	if ok, present := m.Healthy()["posthog"]; !present || ok {
		t.Errorf("Healthy()[posthog] = %v (present=%v), want false", ok, present)
	}
	if len(alerts) != 1 || !strings.Contains(alerts[0], "unset env: POSTHOG_KEY, POSTHOG_HOST") {
		t.Errorf("alerts = %q, want one unset-env alert", alerts)
	}
	writes := store.get(SettingKey)
	var results []Result
	_ = json.Unmarshal([]byte(writes[len(writes)-1]), &results)
	if len(results) != 1 || results[0].OK || results[0].Detail != "unset env: POSTHOG_KEY, POSTHOG_HOST" {
		t.Errorf("stored results = %+v", results)
	}
}

func TestMonitor_RunProbesImmediatelyAndStopsOnCancel(t *testing.T) {
	store := &memStore{}
	m := NewMonitor(map[string]agent.RenderedServer{"s": {URL: "http://x"}}, nil, store, 10*time.Millisecond, nil)
	var mu sync.Mutex
	calls := 0
	m.probe = func(_ context.Context, name string, _ agent.RenderedServer, _ []string, _ time.Duration) Result {
		mu.Lock()
		calls++
		mu.Unlock()
		return Result{Name: name, OK: true}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		c := calls
		mu.Unlock()
		if c >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected repeated probes, got %d", c)
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	if !m.Healthy()["s"] {
		t.Error("expected s healthy")
	}
}

// TestMonitor_SingleBlipNoAlert: one failed probe between successes never
// turns the server red and never alerts.
func TestMonitor_SingleBlipNoAlert(t *testing.T) {
	seq := []bool{true, false, true, false, true}
	round := 0
	var alerts []string
	m := NewMonitor(map[string]agent.RenderedServer{"sentry": {URL: "http://x"}}, nil, &memStore{}, time.Hour,
		func(text string) { alerts = append(alerts, text) })
	m.probe = func(_ context.Context, name string, _ agent.RenderedServer, _ []string, _ time.Duration) Result {
		r := Result{Name: name, OK: seq[round]}
		if !r.OK {
			r.Detail = "timeout"
		}
		return r
	}
	for round = 0; round < len(seq); round++ {
		m.runOnce(context.Background())
		if !m.Healthy()["sentry"] {
			t.Errorf("round %d: Healthy()[sentry] = false after a single blip", round)
		}
	}
	if len(alerts) != 0 {
		t.Errorf("alerts = %q, want none for single blips", alerts)
	}
}

// TestMonitor_RetriesFailedServerSoon: after a first failure, Run re-probes
// just that server after the short retry delay (not the full interval); the
// second failure turns it red and alerts once.
func TestMonitor_RetriesFailedServerSoon(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]int{}
	var alerts []string
	servers := map[string]agent.RenderedServer{"bad": {URL: "http://x"}, "good": {URL: "http://y"}}
	m := NewMonitor(servers, nil, &memStore{}, time.Hour, func(text string) {
		mu.Lock()
		alerts = append(alerts, text)
		mu.Unlock()
	})
	m.retryDelay = 10 * time.Millisecond
	m.probe = func(_ context.Context, name string, _ agent.RenderedServer, _ []string, _ time.Duration) Result {
		mu.Lock()
		calls[name]++
		mu.Unlock()
		if name == "bad" {
			return Result{Name: name, Detail: "HTTP 500"}
		}
		return Result{Name: name, OK: true}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		n := len(alerts)
		mu.Unlock()
		if n >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no alert: failed server was not re-probed after the retry delay")
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // no further retries once red
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if calls["bad"] != 2 || calls["good"] != 1 {
		t.Errorf("probe calls = %v, want bad=2 (retried once) good=1 (not retried)", calls)
	}
	if len(alerts) != 1 || !strings.Contains(alerts[0], "MCP server bad is unhealthy: HTTP 500") {
		t.Errorf("alerts = %q", alerts)
	}
	if h := m.Healthy(); h["bad"] || !h["good"] {
		t.Errorf("Healthy() = %v, want bad=false good=true", h)
	}
}

// TestMonitor_ExtraCheck pins that an AddCheck check is run each round,
// stored next to the servers, and alerted with its own label after the same
// two-failure hysteresis.
func TestMonitor_ExtraCheck(t *testing.T) {
	seq := []bool{false, false, true}
	round := 0
	store := &memStore{}
	var alerts []string
	m := NewMonitor(nil, nil, store, time.Hour, func(text string) { alerts = append(alerts, text) })
	m.AddCheck("model:claude-fable-5-2", "Claude model claude-fable-5-2", func(ctx context.Context) (bool, string) {
		if seq[round] {
			return true, ""
		}
		return false, "needs a newer CLI"
	})
	for round = 0; round < len(seq); round++ {
		m.runOnce(context.Background())
	}
	want := []string{
		":red_circle: Claude model claude-fable-5-2 is unhealthy: needs a newer CLI",
		":large_green_circle: Claude model claude-fable-5-2 recovered",
	}
	if len(alerts) != 2 || alerts[0] != want[0] || alerts[1] != want[1] {
		t.Fatalf("alerts = %q, want %q", alerts, want)
	}
	writes := store.get(SettingKey)
	var results []Result
	if err := json.Unmarshal([]byte(writes[len(writes)-1]), &results); err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Name != "model:claude-fable-5-2" || !results[0].OK {
		t.Errorf("stored = %+v", results)
	}
	if got := m.pendingRetry(); len(got) != 0 {
		t.Errorf("pendingRetry = %v, want none after recovery", got)
	}
}
