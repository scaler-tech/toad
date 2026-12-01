package mcphealth

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/scaler-tech/toad/internal/agent"
)

// SettingKey is the settings-table key holding the latest JSON []Result,
// read by the dashboard (`toad status`).
const SettingKey = "mcp_health"

// DefaultInterval is the default time between probe rounds.
const DefaultInterval = 15 * time.Minute

// DefaultRetryDelay is how soon a server is re-probed after its first
// failed probe (instead of waiting a full interval).
const DefaultRetryDelay = 60 * time.Second

// failThreshold is how many consecutive failed probes turn a server red.
// One failure is treated as a blip: the server stays healthy and is
// re-probed after the retry delay.
const failThreshold = 2

// DefaultProbeTimeout bounds one server's probe. Generous because stdio
// servers launched via npx/uvx may need to fetch packages on first start.
const DefaultProbeTimeout = 30 * time.Second

// Store persists the results for the dashboard. *state.DB satisfies it.
type Store interface{ SetSetting(key, value string) error }

type probeFunc func(ctx context.Context, name string, s agent.RenderedServer, allowed []string, timeout time.Duration) Result

// CheckFunc is a non-MCP health check run each round next to the servers
// (e.g. "can the CLI run the incident model"). It returns ok=false with a
// short detail on failure. It gets the probe timeout as its deadline.
type CheckFunc func(ctx context.Context) (ok bool, detail string)

// Monitor probes every configured MCP server on an interval, stores the
// results under SettingKey, and alerts once per health transition.
//
// Hysteresis: a server turns unhealthy (Healthy()==false, stored OK=false,
// alert fired) only after failThreshold consecutive failed probes; after a
// first failure it is re-probed after retryDelay rather than a full
// interval. Recovery is immediate on one success. Servers with unset
// variables (SetInvalid) are red at once.
type Monitor struct {
	servers  map[string]agent.RenderedServer
	allowed  map[string][]string
	invalid  map[string][]string
	store    Store
	interval time.Duration
	// retryDelay is the re-probe delay after a server's first failure.
	retryDelay time.Duration
	timeout    time.Duration
	alert      func(text string)
	probe      probeFunc // injectable for tests
	// checks are extra named health checks (AddCheck), stored and alerted
	// like servers; labels is their alert label.
	checks map[string]CheckFunc
	labels map[string]string

	mu    sync.RWMutex
	last  map[string]Result
	fails map[string]int // consecutive failed probes per server
}

// NewMonitor builds a monitor. allowed maps server name -> bare allowed tool
// names. alert may be nil (no alerts).
func NewMonitor(servers map[string]agent.RenderedServer, allowed map[string][]string, store Store, interval time.Duration, alert func(string)) *Monitor {
	if interval <= 0 {
		interval = DefaultInterval
	}
	return &Monitor{
		servers:    servers,
		allowed:    allowed,
		store:      store,
		interval:   interval,
		retryDelay: DefaultRetryDelay,
		timeout:    DefaultProbeTimeout,
		alert:      alert,
		probe:      Probe,
		last:       map[string]Result{},
		fails:      map[string]int{},
	}
}

// AddCheck registers an extra health check under name (shown on the
// dashboard next to the MCP servers); label names it in alerts, e.g.
// "Claude model claude-fable-5-2". Same hysteresis and alerts as a server.
// Call before Run.
func (m *Monitor) AddCheck(name, label string, fn CheckFunc) {
	if m.checks == nil {
		m.checks = map[string]CheckFunc{}
		m.labels = map[string]string{}
	}
	m.checks[name] = fn
	m.labels[name] = label
}

// alertLabel is how alerts name a server or check.
func (m *Monitor) alertLabel(name string) string {
	if l, ok := m.labels[name]; ok {
		return l
	}
	return "MCP server " + name
}

// SetInvalid registers servers that could not be rendered (server -> unset
// variable names). They are never probed; each round reports them as a
// failed Result "unset env: A, B" so they show red. Call before Run.
func (m *Monitor) SetInvalid(invalid map[string][]string) {
	m.invalid = invalid
}

// Run probes now, then every interval, until ctx is canceled. A server
// whose last probe was its first failure is re-probed after retryDelay.
func (m *Monitor) Run(ctx context.Context) {
	m.runOnce(ctx)
	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()
	var retry *time.Timer
	var retryC <-chan time.Time
	defer func() {
		if retry != nil {
			retry.Stop()
		}
	}()
	for {
		if retryC == nil && len(m.pendingRetry()) > 0 {
			retry = time.NewTimer(m.retryDelay)
			retryC = retry.C
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.runOnce(ctx)
		case <-retryC:
			retryC = nil
			if names := m.pendingRetry(); len(names) > 0 {
				m.probeRound(ctx, names, false)
			}
		}
	}
}

// Healthy returns the last result per server (true = healthy). Servers not
// yet probed are absent. Safe for concurrent use.
func (m *Monitor) Healthy() map[string]bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]bool, len(m.last))
	for name, r := range m.last {
		out[name] = r.OK
	}
	return out
}

// pendingRetry lists the probed servers whose last probe was a first
// failure (still reported healthy, awaiting the confirming re-probe).
func (m *Monitor) pendingRetry() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []string
	for name, n := range m.fails {
		if n > 0 && n < failThreshold {
			_, isServer := m.servers[name]
			_, isCheck := m.checks[name]
			if isServer || isCheck {
				out = append(out, name)
			}
		}
	}
	sort.Strings(out)
	return out
}

// runOnce performs one full probe round: every renderable server plus the
// invalid ones.
func (m *Monitor) runOnce(ctx context.Context) {
	names := make([]string, 0, len(m.servers)+len(m.checks))
	for name := range m.servers {
		names = append(names, name)
	}
	for name := range m.checks {
		names = append(names, name)
	}
	m.probeRound(ctx, names, true)
}

// probeRound probes the named servers concurrently (and, when
// includeInvalid, reports the invalid servers red), applies hysteresis,
// stores the full current state and fires transition alerts.
func (m *Monitor) probeRound(ctx context.Context, names []string, includeInvalid bool) {
	results := make([]Result, 0, len(names)+len(m.invalid))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, name := range names {
		s := m.servers[name]
		check := m.checks[name]
		wg.Add(1)
		go func() {
			defer wg.Done()
			var r Result
			if check != nil {
				r = m.runCheck(ctx, check)
			} else {
				r = m.probe(ctx, name, s, m.allowed[name], m.timeout)
			}
			r.Name = name
			mu.Lock()
			results = append(results, r)
			mu.Unlock()
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return // shutting down: don't record or alert on canceled probes
	}
	now := time.Now()
	invalid := map[string]bool{}
	if includeInvalid {
		for name, vars := range m.invalid {
			invalid[name] = true
			results = append(results, Result{
				Name:      name,
				Detail:    "unset env: " + strings.Join(vars, ", "),
				CheckedAt: now,
			})
		}
	}
	sort.Slice(results, func(i, j int) bool { return results[i].Name < results[j].Name })

	m.mu.Lock()
	var alerts []string
	for _, r := range results {
		if r.OK || invalid[r.Name] {
			m.fails[r.Name] = 0
		} else {
			m.fails[r.Name]++
		}
		if !r.OK {
			slog.Warn("mcp server probe failed", "server", r.Name, "detail", r.Detail,
				"consecutive_failures", m.fails[r.Name])
		}
		reported := r
		if !r.OK && !invalid[r.Name] && m.fails[r.Name] < failThreshold {
			// First failure: a blip until confirmed by the re-probe.
			reported.OK = true
			reported.Detail = "probe failed once, re-checking: " + r.Detail
		}
		prev, seen := m.last[r.Name]
		wasOK := !seen || prev.OK // unknown prior state counts as healthy
		switch {
		case wasOK && !reported.OK:
			alerts = append(alerts, fmt.Sprintf(":red_circle: %s is unhealthy: %s", m.alertLabel(r.Name), r.Detail))
		case !wasOK && reported.OK:
			alerts = append(alerts, fmt.Sprintf(":large_green_circle: %s recovered", m.alertLabel(r.Name)))
		}
		m.last[r.Name] = reported
	}
	stored := make([]Result, 0, len(m.last))
	for _, r := range m.last {
		stored = append(stored, r)
	}
	m.mu.Unlock()
	sort.Slice(stored, func(i, j int) bool { return stored[i].Name < stored[j].Name })

	if m.store != nil {
		if data, err := json.Marshal(stored); err == nil {
			if err := m.store.SetSetting(SettingKey, string(data)); err != nil {
				slog.Warn("mcp health: storing results failed", "error", err)
			}
		}
	}
	if m.alert != nil {
		for _, a := range alerts {
			m.alert(a)
		}
	}
}

// runCheck runs one extra check bounded by the probe timeout.
func (m *Monitor) runCheck(ctx context.Context, fn CheckFunc) Result {
	cctx, cancel := context.WithTimeout(ctx, m.timeout)
	defer cancel()
	ok, detail := fn(cctx)
	return Result{OK: ok, Detail: detail, CheckedAt: time.Now()}
}
