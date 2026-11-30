package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scaler-tech/toad/internal/agent"
	"github.com/scaler-tech/toad/internal/config"
	"github.com/scaler-tech/toad/internal/investigation"
	"github.com/scaler-tech/toad/internal/owner"
	islack "github.com/scaler-tech/toad/internal/slack"
	"github.com/scaler-tech/toad/internal/state"
	"github.com/scaler-tech/toad/internal/ticket"
)

const incidentFindings = `{"feasible":true,"title":"Checkout 500s on null cart","problem":"p","root_cause":"rc","proposed_solution":"Guard nil cart in checkout/handler.go before total()","impact":"120 users/hour","evidence":[{"kind":"file","ref":"checkout/handler.go:42","note":"nil deref"},{"kind":"file","ref":"checkout/cart.go:10-20","note":"cart load"},{"kind":"sentry","ref":"BILLING-42","note":"stack"}],"scope":["s"],"non_goals":[],"acceptance_criteria":["ac"],"confidence":0.9,"repo":"svc","sentry_issue_ids":["BILLING-42"],"issue_id":"","linear_team":"WRONG","files_found":["checkout/handler.go","checkout/util.go"],"reasoning":"Nil cart dereference in checkout."}`

const incidentLowConfidenceFindings = `{"feasible":false,"title":"Unclear spike","problem":"p","root_cause":"rc","evidence":[],"scope":[],"non_goals":[],"acceptance_criteria":[],"confidence":0.3,"repo":"svc","sentry_issue_ids":["BILLING-42"],"issue_id":"","files_found":[],"reasoning":"Could not pin the cause."}`

type fakePicker struct {
	mu     sync.Mutex
	inputs []owner.Input
	dec    owner.Decision
}

func (p *fakePicker) Pick(_ context.Context, in owner.Input) owner.Decision {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inputs = append(p.inputs, in)
	return p.dec
}

// blockingProvider wraps MockProvider and blocks each Run until release is
// closed, signaling started first.
type blockingProvider struct {
	*agent.MockProvider
	started chan struct{}
	release chan struct{}
}

func (b *blockingProvider) Run(ctx context.Context, opts agent.RunOpts) (*agent.RunResult, error) {
	b.started <- struct{}{}
	<-b.release
	return b.MockProvider.Run(ctx, opts)
}

var incidentCh = config.IncidentChannel{Team: "OPS", Project: "Incidents"}

func setupIncidentTest(t *testing.T, provider agent.Provider, mode string, maxPerHour int) (*state.DB, *ticketflowTrackerFake, *fakePicker, flowDeps) {
	t.Helper()
	db := newTestDB(t)
	tracker := &ticketflowTrackerFake{}
	picker := &fakePicker{dec: owner.Decision{Email: "ana@example.com", Method: owner.MethodCode, Reason: "code ownership: 80% of recent changes to handler.go"}}
	deps := flowDeps{
		stateManager:   newTestStateManager(t, db),
		tracker:        tracker,
		resolver:       newTestResolver(t),
		investRunner:   investigation.NewRunner(provider, "sonnet", "", nil, nil, nil),
		ticketEngine:   ticket.New(tracker, db, autoFileCfg(), nil),
		investigateSem: make(chan struct{}, 2),
		incidentSem:    make(chan struct{}, 1),
		incidentMemory: newIncidentMemory(time.Now),
		incident: config.IncidentConfig{
			Mode: mode, Model: "claude-fable-5-2", TimeoutMin: 15, MaxPerHour: maxPerHour,
			Channels: map[string]config.IncidentChannel{"incidents": incidentCh},
		},
		ownerPicker:   picker,
		incidentLimit: newRateLimiter(maxPerHour, time.Now),
	}
	return db, tracker, picker, deps
}

func incidentMsg(ts string) *islack.IncomingMessage {
	return &islack.IncomingMessage{
		Channel: "C_INC", Timestamp: ts, IsBot: true, BotID: "B_SENTRY",
		Text:       "TypeError: cart is nil\n" + billing42SentryLink,
		SentryRefs: []string{"BILLING-42"},
	}
}

func TestIncident_LiveFilesWithOwnerAndTeam(t *testing.T) {
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: incidentFindings}}
	db, tracker, picker, deps := setupIncidentTest(t, mp, "live", 12)

	out := runIncident(context.Background(), incidentMsg("100.1"), incidentCh, "incidents", deps, nil)
	if out == nil {
		t.Fatal("expected an outcome")
	}
	if len(tracker.createCalls) != 1 {
		t.Fatalf("expected 1 CreateIssue, got %d", len(tracker.createCalls))
	}
	opts := tracker.createCalls[0]
	if opts.Team != "OPS" || opts.Project != "Incidents" {
		t.Errorf("team/project = %q/%q, want OPS/Incidents", opts.Team, opts.Project)
	}
	if !reflect.DeepEqual(opts.Assignees, []string{"ana@example.com"}) {
		t.Errorf("assignees = %v", opts.Assignees)
	}
	if !strings.Contains(opts.Description, "## Proposed solution") {
		t.Errorf("body missing proposed solution: %s", opts.Description)
	}
	if !strings.Contains(opts.Description, "ana@example.com — code ownership: 80%") {
		t.Errorf("body missing owner note: %s", opts.Description)
	}
	if len(mp.RunCalls) != 1 || mp.RunCalls[0].Model != "claude-fable-5-2" {
		t.Fatalf("expected exactly one fable run (no triage), got %+v", mp.RunCalls)
	}
	if mp.RunCalls[0].Timeout != 15*time.Minute {
		t.Errorf("timeout = %v", mp.RunCalls[0].Timeout)
	}
	if !strings.HasPrefix(out.ReplyText, ":rotating_light: Filed https://linear.app/toad/issue/TOAD-1 — *") ||
		!strings.Contains(out.ReplyText, "_assigned to ana@example.com_") ||
		!strings.Contains(out.ReplyText, "\n_owner via code ownership: 80%") {
		t.Errorf("reply = %q", out.ReplyText)
	}
	if out.ShowCTA {
		t.Error("live filing must not show CTA")
	}
	// Owner input: file evidence with :line stripped first, then FilesFound,
	// deduped. (FilesFound also carries whatever the runner's raw-transcript
	// path extraction finds, so only order/dedup of the known paths is checked.)
	if len(picker.inputs) != 1 {
		t.Fatalf("picker inputs = %+v", picker.inputs)
	}
	got := picker.inputs[0].Files
	if len(got) < 3 || got[0] != "checkout/handler.go" || got[1] != "checkout/cart.go" || !slices.Contains(got, "checkout/util.go") {
		t.Errorf("picker files = %v", got)
	}
	if n := len(slices.DeleteFunc(slices.Clone(got), func(s string) bool { return s != "checkout/handler.go" })); n != 1 {
		t.Errorf("checkout/handler.go appears %d times in %v", n, got)
	}
	if picker.inputs[0].RepoPath == "" || picker.inputs[0].Title != "Checkout 500s on null cart" {
		t.Errorf("picker input = %+v", picker.inputs[0])
	}
	entry, _ := db.GetTicketIndex("sentry:BILLING-42")
	if entry == nil || entry.Source != string(ticket.SourceIncident) {
		t.Errorf("ticket index = %+v, want source incident", entry)
	}
	if rec, _ := db.GetInvestigationByThread("100.1"); rec == nil {
		t.Error("investigation record not persisted")
	}
}

func TestIncident_LowConfidenceStillFiles(t *testing.T) {
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: incidentLowConfidenceFindings}}
	_, tracker, _, deps := setupIncidentTest(t, mp, "live", 12)

	out := runIncident(context.Background(), incidentMsg("101.1"), incidentCh, "incidents", deps, nil)
	if len(tracker.createCalls) != 1 {
		t.Fatalf("expected 1 CreateIssue despite low confidence, got %d", len(tracker.createCalls))
	}
	if out == nil || out.ShowCTA {
		t.Errorf("expected filed outcome without CTA, got %+v", out)
	}
}

func TestIncident_NoOwnerFilesUnassigned(t *testing.T) {
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: incidentFindings}}
	_, tracker, picker, deps := setupIncidentTest(t, mp, "live", 12)
	picker.dec = owner.Decision{Method: owner.MethodNone, Reason: "no active roster member"}

	out := runIncident(context.Background(), incidentMsg("102.1"), incidentCh, "incidents", deps, nil)
	if len(tracker.createCalls) != 1 || len(tracker.createCalls[0].Assignees) != 0 {
		t.Fatalf("expected one unassigned CreateIssue, got %+v", tracker.createCalls)
	}
	if !strings.Contains(out.ReplyText, "_no owner: no active roster member_") {
		t.Errorf("reply = %q", out.ReplyText)
	}
}

func TestIncident_ShadowDoesNotFile(t *testing.T) {
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: incidentFindings}}
	db, tracker, _, deps := setupIncidentTest(t, mp, "shadow", 12)

	out := runIncident(context.Background(), incidentMsg("103.1"), incidentCh, "incidents", deps, nil)
	if len(tracker.createCalls) != 0 {
		t.Fatalf("shadow mode filed %d tickets", len(tracker.createCalls))
	}
	if out == nil || !strings.HasPrefix(out.ReplyText, ":mag: Shadow mode — not filed.\n\nNil cart dereference in checkout.") ||
		!strings.Contains(out.ReplyText, "*Would assign:* ana@example.com (code ownership") {
		t.Errorf("reply = %+v", out)
	}
	if rec, _ := db.GetInvestigationByThread("103.1"); rec == nil {
		t.Error("shadow mode must persist the investigation record")
	}
	if e, _ := db.GetTicketIndex("sentry:BILLING-42"); e != nil {
		t.Error("shadow mode must not index a ticket")
	}
}

func TestIncident_OpenTicketShortCircuits(t *testing.T) {
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: incidentFindings}}
	db, tracker, _, deps := setupIncidentTest(t, mp, "live", 12)
	if err := db.UpsertTicketIndex(&state.TicketIndexEntry{
		ExternalKey: "sentry:BILLING-42", IssueID: "TOAD-9", IssueURL: "https://linear.app/toad/issue/TOAD-9",
		// Last seen 2h ago: past the 1h re-observation comment throttle.
		Source: "auto", CreatedAt: time.Now().Add(-2 * time.Hour), LastSeenAt: time.Now().Add(-2 * time.Hour),
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	out := runIncident(context.Background(), incidentMsg("104.1"), incidentCh, "incidents", deps, nil)
	if len(mp.RunCalls) != 0 {
		t.Errorf("expected no investigation, got %d runs", len(mp.RunCalls))
	}
	if out == nil || out.ReplyText != ":repeat: Already tracked: https://linear.app/toad/issue/TOAD-9" {
		t.Errorf("reply = %+v", out)
	}
	if len(tracker.createCalls) != 0 || tracker.commentCalls != 1 {
		t.Errorf("creates=%d comments=%d, want 0/1", len(tracker.createCalls), tracker.commentCalls)
	}
}

func TestIncident_ConcurrentSameSentryIssue_OneInvestigation(t *testing.T) {
	bp := &blockingProvider{
		MockProvider: &agent.MockProvider{RunResult: &agent.RunResult{Result: incidentFindings}},
		started:      make(chan struct{}, 2),
		release:      make(chan struct{}),
	}
	_, tracker, _, deps := setupIncidentTest(t, bp, "live", 12)

	var wg sync.WaitGroup
	outs := make([]*incidentOutcome, 2)
	wg.Add(1)
	go func() {
		defer wg.Done()
		outs[0] = runIncident(context.Background(), incidentMsg("105.1"), incidentCh, "incidents", deps, nil)
	}()
	<-bp.started // first alert is mid-investigation
	wg.Add(1)
	go func() {
		defer wg.Done()
		outs[1] = runIncident(context.Background(), incidentMsg("105.2"), incidentCh, "incidents", deps, nil)
	}()

	// Give the second alert time to reach the provider if the guard failed.
	select {
	case <-bp.started:
		t.Error("second alert for the same Sentry issue started an investigation")
	case <-time.After(200 * time.Millisecond):
	}
	close(bp.release)
	wg.Wait()

	if n := len(bp.RunCalls); n != 1 {
		t.Errorf("provider calls = %d, want 1", n)
	}
	if len(tracker.createCalls) != 1 {
		t.Errorf("CreateIssue calls = %d, want 1", len(tracker.createCalls))
	}
	if outs[1] != nil {
		t.Errorf("concurrent duplicate should be silent, got %+v", outs[1])
	}

	// A later post after filing replies "already tracked".
	out := runIncident(context.Background(), incidentMsg("105.3"), incidentCh, "incidents", deps, nil)
	if out == nil || !strings.HasPrefix(out.ReplyText, ":repeat: Already tracked:") {
		t.Errorf("later post reply = %+v", out)
	}
}

func TestIncident_RateLimited(t *testing.T) {
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: incidentFindings}}
	db, _, _, deps := setupIncidentTest(t, mp, "live", 1)

	first := incidentMsg("106.1")
	first.SentryRefs = []string{"BILLING-1"}
	runIncident(context.Background(), first, incidentCh, "incidents", deps, nil)
	second := incidentMsg("106.2")
	second.SentryRefs = []string{"BILLING-2"}
	out := runIncident(context.Background(), second, incidentCh, "incidents", deps, nil)

	if len(mp.RunCalls) != 1 {
		t.Errorf("provider calls = %d, want 1", len(mp.RunCalls))
	}
	if out == nil || out.ReplyText != ":warning: Too many alerts this hour — I did not investigate this one. Mention me to investigate it." {
		t.Errorf("reply = %+v", out)
	}
	if got := metricSum(t, db, "incident_rate_limited"); got != 1 {
		t.Errorf("incident_rate_limited = %d, want 1", got)
	}
}

func TestIncident_UnavailableSourcesCaveated(t *testing.T) {
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: incidentFindings}}
	_, tracker, _, deps := setupIncidentTest(t, mp, "live", 12)
	deps.dataSources = func() ([]investigation.DataSource, []string) {
		return []investigation.DataSource{{Name: "sentry", Hint: "errors"}}, []string{"metabase"}
	}

	runIncident(context.Background(), incidentMsg("107.1"), incidentCh, "incidents", deps, nil)
	if len(mp.RunCalls) != 1 {
		t.Fatalf("provider calls = %d", len(mp.RunCalls))
	}
	if !strings.Contains(mp.RunCalls[0].Prompt, "Unavailable right now: metabase") {
		t.Errorf("prompt does not carry Unavailable == [metabase]:\n%s", mp.RunCalls[0].Prompt)
	}
	if len(tracker.createCalls) != 1 {
		t.Fatalf("CreateIssue calls = %d", len(tracker.createCalls))
	}
	if !strings.Contains(tracker.createCalls[0].Description, "_Data sources unavailable during this investigation: metabase._") {
		t.Errorf("ticket body does not note the unavailable source:\n%s", tracker.createCalls[0].Description)
	}
}

// The filing key must equal the guard/pre-check key even when the model
// omits sentry_issue_ids: otherwise the next alert misses LookupOpen and
// files a duplicate.
func TestIncident_ModelOmitsSentryIDs_KeyStillSentry(t *testing.T) {
	noIDs := strings.Replace(incidentFindings, `"sentry_issue_ids":["BILLING-42"]`, `"sentry_issue_ids":[]`, 1)
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: noIDs}}
	db, tracker, _, deps := setupIncidentTest(t, mp, "live", 12)

	runIncident(context.Background(), incidentMsg("109.1"), incidentCh, "incidents", deps, nil)
	if e, _ := db.GetTicketIndex("sentry:BILLING-42"); e == nil {
		t.Fatal("expected index key sentry:BILLING-42")
	}
	out := runIncident(context.Background(), incidentMsg("109.2"), incidentCh, "incidents", deps, nil)
	if out == nil || !strings.HasPrefix(out.ReplyText, ":repeat: Already tracked:") {
		t.Errorf("second alert reply = %+v", out)
	}
	if len(mp.RunCalls) != 1 || len(tracker.createCalls) != 1 {
		t.Errorf("runs=%d creates=%d, want 1/1", len(mp.RunCalls), len(tracker.createCalls))
	}
}

func TestIncident_ModelReordersSentryIDs_KeyFollowsAlert(t *testing.T) {
	reversed := strings.Replace(incidentFindings, `"sentry_issue_ids":["BILLING-42"]`, `"sentry_issue_ids":["BILLING-43","BILLING-42"]`, 1)
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: reversed}}
	db, tracker, _, deps := setupIncidentTest(t, mp, "live", 12)
	alert := func(ts string) *islack.IncomingMessage {
		m := incidentMsg(ts)
		m.SentryRefs = []string{"BILLING-42", "BILLING-43"}
		return m
	}

	runIncident(context.Background(), alert("110.1"), incidentCh, "incidents", deps, nil)
	if e, _ := db.GetTicketIndex("sentry:BILLING-42"); e == nil {
		t.Fatal("expected index key sentry:BILLING-42 (alert order), not the model's order")
	}
	out := runIncident(context.Background(), alert("110.2"), incidentCh, "incidents", deps, nil)
	if out == nil || !strings.HasPrefix(out.ReplyText, ":repeat: Already tracked:") {
		t.Errorf("second alert reply = %+v", out)
	}
	if len(mp.RunCalls) != 1 || len(tracker.createCalls) != 1 {
		t.Errorf("runs=%d creates=%d, want 1/1", len(mp.RunCalls), len(tracker.createCalls))
	}
}

func TestIncident_InvestigationErrorShowsCTA(t *testing.T) {
	mp := &agent.MockProvider{RunErr: errors.New("claude cli exited 1")}
	_, tracker, _, deps := setupIncidentTest(t, mp, "live", 12)
	msg := incidentMsg("108.1")

	out := runIncident(context.Background(), msg, incidentCh, "incidents", deps, nil)
	if out == nil || !out.ShowCTA || out.ReplyText != incidentInvestigationFailedReply {
		t.Errorf("outcome = %+v, want the generic failure reply with CTA", out)
	}
	if strings.Contains(out.ReplyText, "claude cli exited 1") {
		t.Errorf("reply leaks the raw error: %q", out.ReplyText)
	}
	if len(tracker.createCalls) != 0 {
		t.Error("errored investigation must not file")
	}
	// Guard released on the error path.
	if !deps.stateManager.ClaimScoped("sentry:BILLING-42", "incident") {
		t.Error("incident guard not released")
	}
}

func TestRateLimiter_SlidingWindow(t *testing.T) {
	now := time.Unix(1000, 0)
	r := newRateLimiter(2, func() time.Time { return now })
	first, second, third := r.Allow(), r.Allow(), r.Allow()
	if !first || !second || third {
		t.Fatal("expected 2 allowed then denied")
	}
	now = now.Add(61 * time.Minute)
	if !r.Allow() {
		t.Error("expected allow after the window slid")
	}
	var nilLimiter *rateLimiter
	if !nilLimiter.Allow() || !newRateLimiter(0, nil).Allow() {
		t.Error("nil or zero limit must be unlimited")
	}
}

func TestIncidentFiles(t *testing.T) {
	f := &investigation.Findings{
		Evidence: []investigation.Evidence{
			{Kind: "file", Ref: "a/b.go:12"}, {Kind: "commit", Ref: "abc"},
			{Kind: "file", Ref: "a/c.go:3-9"}, {Kind: "file", Ref: "a/b.go"},
		},
		FilesFound: []string{"a/d.go", "a/c.go"},
	}
	want := []string{"a/b.go", "a/c.go", "a/d.go"}
	if got := incidentFiles(f); !reflect.DeepEqual(got, want) {
		t.Errorf("incidentFiles = %v, want %v", got, want)
	}
}

// metricSum returns a named metric's count in the current hourly bucket.
func metricSum(t *testing.T, db *state.DB, name string) int {
	t.Helper()
	return db.MetricSeries(name, 1, time.Now())[0]
}

// writeRepoFile creates rel (and its parents) under root.
func writeRepoFile(t *testing.T, root, rel string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("package x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// seedIncidentRepo creates the files incidentFindings cites as evidence in
// the test resolver's repo, so delegation's stat check can pass.
func seedIncidentRepo(t *testing.T, deps flowDeps) {
	t.Helper()
	repo := deps.resolver.Resolve("svc", nil)
	writeRepoFile(t, repo.Path, "checkout/handler.go")
	writeRepoFile(t, repo.Path, "checkout/cart.go")
}

func TestDelegateEligible(t *testing.T) {
	cfg := config.DelegateConfig{Enabled: true, Agent: "Biome", MinConfidence: 0.8}
	repoPath := t.TempDir()
	writeRepoFile(t, repoPath, "a.go")
	good := func() investigation.Findings {
		return investigation.Findings{
			Feasible: true, Confidence: 0.9, SentryIssueIDs: []string{"BILLING-42"},
			Evidence:         []investigation.Evidence{{Kind: "sentry", Ref: "BILLING-42"}, {Kind: "file", Ref: "a.go:1"}},
			ProposedSolution: "Guard nil cart",
		}
	}
	if !delegateEligible(good(), cfg, repoPath) {
		t.Fatal("all conditions true must be eligible")
	}
	off := cfg
	off.Enabled = false
	if delegateEligible(good(), off, repoPath) {
		t.Error("disabled must not be eligible")
	}
	cases := map[string]func(f *investigation.Findings){
		"uncorroborated": func(f *investigation.Findings) { f.SentryIssueIDs = nil },
		"infeasible":     func(f *investigation.Findings) { f.Feasible = false },
		"low confidence": func(f *investigation.Findings) { f.Confidence = 0.79 },
		"no file evidence": func(f *investigation.Findings) {
			f.Evidence = []investigation.Evidence{{Kind: "sentry", Ref: "BILLING-42"}}
		},
		"blank solution": func(f *investigation.Findings) { f.ProposedSolution = "  \n" },
	}
	for name, mut := range cases {
		f := good()
		mut(&f)
		if delegateEligible(f, cfg, repoPath) {
			t.Errorf("%s: must not be eligible", name)
		}
	}
}

// TestDelegateEligible_FileEvidenceMustExistInRepo: the model-reported file
// evidence must name a real regular file inside the resolved repo — a
// missing file, a directory, a ../ escape, an absolute path outside, or a
// symlink pointing outside the repo all fail the check.
func TestDelegateEligible_FileEvidenceMustExistInRepo(t *testing.T) {
	cfg := config.DelegateConfig{Enabled: true, Agent: "Biome", MinConfidence: 0.8}
	outside := t.TempDir()
	writeRepoFile(t, outside, "secret.go")
	repoPath := t.TempDir()
	writeRepoFile(t, repoPath, "pkg/real.go")
	writeRepoFile(t, filepath.Dir(repoPath), "sibling.go")
	if err := os.Symlink(filepath.Join(outside, "secret.go"), filepath.Join(repoPath, "link.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(repoPath, "pkg/real.go"), filepath.Join(repoPath, "inlink.go")); err != nil {
		t.Fatal(err)
	}

	withRefs := func(refs ...string) investigation.Findings {
		f := investigation.Findings{
			Feasible: true, Confidence: 0.9, SentryIssueIDs: []string{"BILLING-42"}, ProposedSolution: "fix",
		}
		for _, r := range refs {
			f.Evidence = append(f.Evidence, investigation.Evidence{Kind: "file", Ref: r})
		}
		return f
	}
	tests := []struct {
		name string
		refs []string
		want bool
	}{
		{"existing file with line", []string{"pkg/real.go:42"}, true},
		{"existing file with range", []string{"pkg/real.go:10-20"}, true},
		{"one good among bad", []string{"nope.go:1", "pkg/real.go"}, true},
		{"absolute path inside repo", []string{filepath.Join(repoPath, "pkg/real.go")}, true},
		{"symlink inside repo", []string{"inlink.go"}, true},
		{"missing file", []string{"pkg/missing.go:3"}, false},
		{"directory", []string{"pkg"}, false},
		{"dotdot escape", []string{"../sibling.go"}, false},
		{"dotdot escape via subdir", []string{"pkg/../../sibling.go:1"}, false},
		{"absolute path outside", []string{filepath.Join(outside, "secret.go")}, false},
		{"symlink escape", []string{"link.go"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := delegateEligible(withRefs(tt.refs...), cfg, repoPath); got != tt.want {
				t.Errorf("delegateEligible(%v) = %v, want %v", tt.refs, got, tt.want)
			}
		})
	}
	if delegateEligible(withRefs("pkg/real.go"), cfg, "") {
		t.Error("no resolved repo path must not be eligible")
	}
}

func TestIncident_NoDelegateWhenEvidenceFileMissing(t *testing.T) {
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: incidentFindings}}
	_, tracker, _, deps := setupIncidentTest(t, mp, "live", 12)
	deps.incident.Delegate = config.DelegateConfig{Enabled: true, Agent: "Biome", MinConfidence: 0.8}
	// No seedIncidentRepo: the cited checkout/*.go files do not exist.

	runIncident(context.Background(), incidentMsg("124.1"), incidentCh, "incidents", deps, nil)
	if len(tracker.createCalls) != 1 {
		t.Fatalf("expected 1 CreateIssue, got %d", len(tracker.createCalls))
	}
	if got := tracker.createCalls[0].Assignees; !reflect.DeepEqual(got, []string{"ana@example.com"}) {
		t.Errorf("assignees = %v, want owner only (evidence not in repo)", got)
	}
}

func TestIncident_DelegatesWhenEligible(t *testing.T) {
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: incidentFindings}}
	_, tracker, _, deps := setupIncidentTest(t, mp, "live", 12)
	deps.incident.Delegate = config.DelegateConfig{Enabled: true, Agent: "Biome", MinConfidence: 0.8}
	seedIncidentRepo(t, deps)

	out := runIncident(context.Background(), incidentMsg("120.1"), incidentCh, "incidents", deps, nil)
	if len(tracker.createCalls) != 1 {
		t.Fatalf("expected 1 CreateIssue, got %d", len(tracker.createCalls))
	}
	if got := tracker.createCalls[0].Assignees; !reflect.DeepEqual(got, []string{"ana@example.com", "Biome"}) {
		t.Errorf("assignees = %v", got)
	}
	if out == nil || !strings.Contains(out.ReplyText, "Biome") {
		t.Errorf("reply = %+v", out)
	}
}

func TestIncident_NoDelegateWithoutSentry(t *testing.T) {
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: incidentFindings}}
	_, tracker, _, deps := setupIncidentTest(t, mp, "live", 12)
	deps.incident.Delegate = config.DelegateConfig{Enabled: true, Agent: "Biome", MinConfidence: 0.8}

	msg := incidentMsg("121.1")
	msg.Text = "Downtime alert: checkout is unreachable"
	msg.SentryRefs = nil
	runIncident(context.Background(), msg, incidentCh, "incidents", deps, nil)
	if len(tracker.createCalls) != 1 {
		t.Fatalf("expected 1 CreateIssue, got %d", len(tracker.createCalls))
	}
	if got := tracker.createCalls[0].Assignees; !reflect.DeepEqual(got, []string{"ana@example.com"}) {
		t.Errorf("assignees = %v, want owner only", got)
	}
}

func TestIncident_DelegatesWithoutHumanOwner(t *testing.T) {
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: incidentFindings}}
	_, tracker, picker, deps := setupIncidentTest(t, mp, "live", 12)
	deps.incident.Delegate = config.DelegateConfig{Enabled: true, Agent: "Biome", MinConfidence: 0.8}
	seedIncidentRepo(t, deps)
	picker.dec = owner.Decision{Method: owner.MethodNone, Reason: "no active roster member"}

	runIncident(context.Background(), incidentMsg("122.1"), incidentCh, "incidents", deps, nil)
	if got := tracker.createCalls[0].Assignees; !reflect.DeepEqual(got, []string{"Biome"}) {
		t.Errorf("assignees = %v, want [Biome]", got)
	}
}

func TestIncident_ShadowShowsWouldDelegate(t *testing.T) {
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: incidentFindings}}
	_, tracker, _, deps := setupIncidentTest(t, mp, "shadow", 12)
	deps.incident.Delegate = config.DelegateConfig{Enabled: true, Agent: "Biome", MinConfidence: 0.8}
	seedIncidentRepo(t, deps)

	out := runIncident(context.Background(), incidentMsg("123.1"), incidentCh, "incidents", deps, nil)
	if len(tracker.createCalls) != 0 {
		t.Fatal("shadow mode filed a ticket")
	}
	if out == nil || !strings.Contains(out.ReplyText, "*Would delegate:* Biome") {
		t.Errorf("reply = %+v", out)
	}
}

// sentryAlert is a Sentry-corroborated incident alert for issue id.
func sentryAlert(ts, id string) *islack.IncomingMessage {
	m := incidentMsg(ts)
	m.SentryRefs = []string{id}
	return m
}

// plainAlert is a non-Sentry monitoring alert (e.g. an uptime bot).
func plainAlert(ts, botID, text string) *islack.IncomingMessage {
	return &islack.IncomingMessage{Channel: "C_INC", Timestamp: ts, IsBot: true, BotID: botID, Text: text}
}

func TestIncident_ShadowRepeatWithin24hNotReinvestigated(t *testing.T) {
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: incidentFindings}}
	_, _, _, deps := setupIncidentTest(t, mp, "shadow", 12)
	clock := time.Date(2026, 11, 26, 9, 0, 0, 0, time.UTC)
	deps.incidentMemory = newIncidentMemory(func() time.Time { return clock })

	runIncident(context.Background(), sentryAlert("130.1", "BILLING-42"), incidentCh, "incidents", deps, nil)
	clock = clock.Add(23 * time.Hour)
	out := runIncident(context.Background(), sentryAlert("130.2", "BILLING-42"), incidentCh, "incidents", deps, nil)
	if out == nil || out.ReplyText != incidentShadowRepeatReply {
		t.Errorf("repeat reply = %+v", out)
	}
	if len(mp.RunCalls) != 1 {
		t.Fatalf("provider calls = %d, want 1 (repeat not re-investigated)", len(mp.RunCalls))
	}
	// A different Sentry issue is not affected.
	runIncident(context.Background(), sentryAlert("130.3", "BILLING-43"), incidentCh, "incidents", deps, nil)
	if len(mp.RunCalls) != 2 {
		t.Fatalf("provider calls = %d, want 2 (other issue investigated)", len(mp.RunCalls))
	}
	// After 24h the same issue is analyzed again.
	clock = clock.Add(2 * time.Hour)
	runIncident(context.Background(), sentryAlert("130.4", "BILLING-42"), incidentCh, "incidents", deps, nil)
	if len(mp.RunCalls) != 3 {
		t.Errorf("provider calls = %d, want 3 (memory expired after 24h)", len(mp.RunCalls))
	}
}

func TestIncident_ShadowNonSentryRepeatNotReinvestigated(t *testing.T) {
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: incidentFindings}}
	_, _, _, deps := setupIncidentTest(t, mp, "shadow", 12)

	runIncident(context.Background(), plainAlert("131.1", "B_UPTIME", "Checkout DOWN (3 checks failed)"), incidentCh, "incidents", deps, nil)
	out := runIncident(context.Background(), plainAlert("131.2", "B_UPTIME", "Checkout DOWN (5 checks failed)"), incidentCh, "incidents", deps, nil)
	if out == nil || out.ReplyText != incidentShadowRepeatReply {
		t.Errorf("repeat reply = %+v", out)
	}
	if len(mp.RunCalls) != 1 {
		t.Errorf("provider calls = %d, want 1", len(mp.RunCalls))
	}
}

func TestIncident_NonSentryLiveRepeatWithin6hNotRefiled(t *testing.T) {
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: incidentFindings}}
	_, tracker, _, deps := setupIncidentTest(t, mp, "live", 12)
	clock := time.Date(2026, 11, 26, 9, 0, 0, 0, time.UTC)
	deps.incidentMemory = newIncidentMemory(func() time.Time { return clock })

	first := runIncident(context.Background(), plainAlert("132.1", "B_UPTIME", "Checkout DOWN (3 checks failed)\ndetails"), incidentCh, "incidents", deps, nil)
	if first == nil || !strings.HasPrefix(first.ReplyText, ":rotating_light: Filed https://linear.app/toad/issue/TOAD-1") {
		t.Fatalf("first reply = %+v", first)
	}
	clock = clock.Add(5 * time.Hour)
	out := runIncident(context.Background(), plainAlert("132.2", "B_UPTIME", "checkout   down (12 checks failed)"), incidentCh, "incidents", deps, nil)
	if out == nil || out.ReplyText != ":repeat: Already filed https://linear.app/toad/issue/TOAD-1 in the last 6h." {
		t.Errorf("repeat reply = %+v", out)
	}
	if len(mp.RunCalls) != 1 || len(tracker.createCalls) != 1 {
		t.Fatalf("runs=%d creates=%d, want 1/1", len(mp.RunCalls), len(tracker.createCalls))
	}
	// Same text from a different bot is a different alert.
	runIncident(context.Background(), plainAlert("132.3", "B_OTHER", "Checkout DOWN (3 checks failed)"), incidentCh, "incidents", deps, nil)
	if len(mp.RunCalls) != 2 {
		t.Errorf("provider calls = %d, want 2 (other bot not deduped)", len(mp.RunCalls))
	}
	// After 6h the alert is investigated and filed again.
	clock = clock.Add(2 * time.Hour)
	runIncident(context.Background(), plainAlert("132.4", "B_UPTIME", "Checkout DOWN (3 checks failed)"), incidentCh, "incidents", deps, nil)
	if len(mp.RunCalls) != 3 || len(tracker.createCalls) != 3 {
		t.Errorf("runs=%d creates=%d, want 3/3 (memory expired after 6h)", len(mp.RunCalls), len(tracker.createCalls))
	}
}

func TestIncident_RecoveryPostIgnored(t *testing.T) {
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: incidentFindings}}
	_, tracker, _, deps := setupIncidentTest(t, mp, "live", 1)

	for i, text := range []string{
		"RESOLVED: Checkout DOWN",
		"[Recovered] checkout is reachable again",
		"✅ OK - checkout responds",
		"*Resolved* BILLING-42",
	} {
		msg := plainAlert(fmt.Sprintf("133.%d", i), "B_UPTIME", text+"\nmore detail")
		if out := runIncident(context.Background(), msg, incidentCh, "incidents", deps, nil); out != nil {
			t.Errorf("%q: outcome = %+v, want nil (ignored silently)", text, out)
		}
	}
	if len(mp.RunCalls) != 0 || len(tracker.createCalls) != 0 {
		t.Fatalf("runs=%d creates=%d, want 0/0", len(mp.RunCalls), len(tracker.createCalls))
	}
	// No rate-limit budget spent: the single slot is still available.
	out := runIncident(context.Background(), plainAlert("133.9", "B_UPTIME", "Checkout DOWN"), incidentCh, "incidents", deps, nil)
	if out == nil || out.ReplyText == incidentRateLimitedReply || len(mp.RunCalls) != 1 {
		t.Errorf("real alert after recoveries: out=%+v runs=%d", out, len(mp.RunCalls))
	}
	// Words that merely start with "ok"/"resolved" are not recovery posts.
	if incidentRecoveryRe.MatchString("Okta login failures spiking") || incidentRecoveryRe.MatchString("Resolver timeout") {
		t.Error("recovery regex matched a non-recovery alert")
	}
}

func TestIncidentAlertKey(t *testing.T) {
	got := incidentAlertKey("B1", "  Disk 93%   FULL\ton host-12  \nsecond line")
	if want := "alert:B1:disk % full on host-"; got != want {
		t.Errorf("incidentAlertKey = %q, want %q", got, want)
	}
	long := incidentAlertKey("B1", strings.Repeat("abcdef ", 40))
	if n := len(strings.TrimPrefix(long, "alert:B1:")); n != 120 {
		t.Errorf("normalised line length = %d, want 120", n)
	}
	if incidentAlertKey("B1", "Checkout DOWN (3)") != incidentAlertKey("B1", "checkout down (45)") {
		t.Error("digits/case/whitespace differences must normalise to the same key")
	}
}

func TestIncidentMemory_TTLAndPrune(t *testing.T) {
	clock := time.Unix(1000, 0)
	m := newIncidentMemory(func() time.Time { return clock })
	m.Remember("a", "https://x/1", time.Hour)
	m.Remember("b", "", 3*time.Hour)
	if e, ok := m.Recall("a"); !ok || e.URL != "https://x/1" || !e.At.Equal(clock) {
		t.Errorf("Recall(a) = %+v, %v", e, ok)
	}
	clock = clock.Add(2 * time.Hour)
	if _, ok := m.Recall("a"); ok {
		t.Error("a must have expired after 1h")
	}
	if _, ok := m.Recall("b"); !ok {
		t.Error("b must still be remembered")
	}
	m.mu.Lock()
	n := len(m.entries)
	m.mu.Unlock()
	if n != 1 {
		t.Errorf("entries = %d after access, want expired entry pruned (1)", n)
	}
	var nilMem *incidentMemory
	nilMem.Remember("x", "", time.Hour)
	if _, ok := nilMem.Recall("x"); ok {
		t.Error("nil memory must remember nothing")
	}
}

func TestIncidentMemory_ConcurrentUse(t *testing.T) {
	m := newIncidentMemory(time.Now)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			k := fmt.Sprintf("k%d", i%3)
			m.Remember(k, "u", time.Hour)
			m.Recall(k)
		}()
	}
	wg.Wait()
}

// TestIncident_DoesNotUseInvestigateSem: incident runs have their own
// capacity-1 semaphore, so a saturated investigateSem never blocks them (and
// they never take a slot from triggered/digest investigations).
func TestIncident_DoesNotUseInvestigateSem(t *testing.T) {
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: incidentFindings}}
	_, tracker, _, deps := setupIncidentTest(t, mp, "live", 12)
	deps.investigateSem = make(chan struct{}, 1)
	deps.investigateSem <- struct{}{} // saturated

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	runIncident(ctx, incidentMsg("134.1"), incidentCh, "incidents", deps, nil)
	if len(mp.RunCalls) != 1 || len(tracker.createCalls) != 1 {
		t.Fatalf("runs=%d creates=%d, want 1/1 (incident must not wait on investigateSem)", len(mp.RunCalls), len(tracker.createCalls))
	}
	if len(deps.investigateSem) != 1 || len(deps.incidentSem) != 0 {
		t.Errorf("investigateSem len=%d incidentSem len=%d, want 1/0 (incident slot released)", len(deps.investigateSem), len(deps.incidentSem))
	}

	// And a held incident slot blocks the next incident run.
	deps.incidentSem <- struct{}{}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel2()
	out := runIncident(ctx2, sentryAlert("134.2", "BILLING-77"), incidentCh, "incidents", deps, nil)
	if len(mp.RunCalls) != 1 {
		t.Errorf("provider calls = %d, want 1 (second run must wait on incidentSem)", len(mp.RunCalls))
	}
	if out == nil || out.ReplyText != incidentInvestigationFailedReply {
		t.Errorf("blocked run reply = %+v", out)
	}
}
