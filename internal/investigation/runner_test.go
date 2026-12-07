package investigation

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/scaler-tech/toad/internal/agent"
	"github.com/scaler-tech/toad/internal/config"
)

func testRepo() *config.RepoConfig {
	return &config.RepoConfig{Name: "billing-service", Path: "/repos/billing-service"}
}

func validFindingsJSON() string {
	return `{"feasible": true, "title": "t", "problem": "p", "root_cause": "r", ` +
		`"evidence": [{"kind":"file","ref":"a.go:1","note":"n"}], "scope": ["s"], ` +
		`"non_goals": ["n"], "acceptance_criteria": ["ac"], "confidence": 0.7, ` +
		`"repo": "billing-service", "sentry_issue_ids": [], "issue_id": "", ` +
		`"files_found": [], "reasoning": "because b.go:2 was involved too"}`
}

// recordingProvider wraps agent.MockProvider so tests can observe ordering
// between a RepoSyncer call and the agent.Run call.
type recordingProvider struct {
	*agent.MockProvider
	order *[]string
}

func (r *recordingProvider) Run(ctx context.Context, opts agent.RunOpts) (*agent.RunResult, error) {
	*r.order = append(*r.order, "run")
	return r.MockProvider.Run(ctx, opts)
}

func TestRun_RepoRequired(t *testing.T) {
	mock := &agent.MockProvider{}
	r := NewRunner(mock, "claude-x", "", nil, nil, nil)

	_, err := r.Run(context.Background(), Request{Text: "hi"})
	if err == nil {
		t.Fatal("expected error when req.Repo is nil")
	}
	if len(mock.RunCalls) != 0 {
		t.Error("expected agent not to be called when repo is missing")
	}
}

func TestRun_CallsSyncerBeforeAgent(t *testing.T) {
	var order []string
	sync := func(ctx context.Context, repo config.RepoConfig) error {
		order = append(order, "sync")
		if repo.Name != "billing-service" {
			t.Errorf("expected syncer to receive resolved repo, got %q", repo.Name)
		}
		return nil
	}

	mock := &agent.MockProvider{RunResult: &agent.RunResult{Result: validFindingsJSON()}}
	rec := &recordingProvider{MockProvider: mock, order: &order}
	r := NewRunner(rec, "claude-x", "", nil, sync, nil)

	if _, err := r.Run(context.Background(), Request{Text: "hi", Repo: testRepo()}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(order) != 2 || order[0] != "sync" || order[1] != "run" {
		t.Fatalf("expected [sync run], got %v", order)
	}
}

func TestRun_NilSyncerSkipsSyncWithoutError(t *testing.T) {
	mock := &agent.MockProvider{RunResult: &agent.RunResult{Result: validFindingsJSON()}}
	r := NewRunner(mock, "claude-x", "", nil, nil, nil)

	if _, err := r.Run(context.Background(), Request{Text: "hi", Repo: testRepo()}); err != nil {
		t.Fatalf("unexpected error with nil syncer: %v", err)
	}
	if len(mock.RunCalls) != 1 {
		t.Fatalf("expected agent to run once, got %d calls", len(mock.RunCalls))
	}
}

func TestRun_BuildsExpectedRunOpts(t *testing.T) {
	mock := &agent.MockProvider{RunResult: &agent.RunResult{Result: validFindingsJSON()}}
	repoPaths := map[string]string{
		"/repos/billing-service": "billing-service",
		"/repos/web-app":         "web-app",
	}
	r := NewRunner(mock, "claude-x", "/tmp/mcp-config.json", []string{"mcp__sentry__*"}, nil, repoPaths)

	req := Request{
		Text:    "investigate this",
		Repo:    testRepo(),
		Timeout: 4 * time.Minute,
	}
	if _, err := r.Run(context.Background(), req); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	opts := mock.LastRunOpts()

	if opts.Permissions != agent.PermissionReadOnly {
		t.Errorf("expected PermissionReadOnly, got %v", opts.Permissions)
	}
	if opts.WorkDir != testRepo().Path {
		t.Errorf("expected WorkDir %q, got %q", testRepo().Path, opts.WorkDir)
	}
	if opts.Timeout != 4*time.Minute {
		t.Errorf("expected Timeout 4m, got %v", opts.Timeout)
	}
	if opts.MCPConfigPath != "/tmp/mcp-config.json" {
		t.Errorf("expected MCPConfigPath passed through, got %q", opts.MCPConfigPath)
	}
	if len(opts.AllowedMCPTools) != 1 || opts.AllowedMCPTools[0] != "mcp__sentry__*" {
		t.Errorf("expected AllowedMCPTools passed through, got %v", opts.AllowedMCPTools)
	}

	// Read-only git history: allowed by prefix, with the flags that write a
	// file (--output) or read an arbitrary file (blame --contents) denied.
	for _, c := range []string{"git log", "git show", "git blame"} {
		if !slices.Contains(opts.AllowedBashCommands, c) {
			t.Errorf("AllowedBashCommands = %v, want it to contain %q", opts.AllowedBashCommands, c)
		}
	}
	for _, p := range []string{"git * --output*", "git * --contents*"} {
		if !slices.Contains(opts.DeniedBashPatterns, p) {
			t.Errorf("DeniedBashPatterns = %v, want it to contain %q", opts.DeniedBashPatterns, p)
		}
	}

	wantDirs := map[string]bool{"/repos/billing-service": true, "/repos/web-app": true}
	if len(opts.AdditionalDirs) != len(wantDirs) {
		t.Fatalf("expected %d additional dirs, got %v", len(wantDirs), opts.AdditionalDirs)
	}
	for _, d := range opts.AdditionalDirs {
		if !wantDirs[d] {
			t.Errorf("unexpected additional dir %q", d)
		}
	}
}

func TestBuildPrompt_SentryBlockGatedOnRefs(t *testing.T) {
	withRefs := buildPrompt(Request{Text: "x", SentryRefs: []string{"PROJ-123"}})
	if !strings.Contains(withRefs, "sentry MCP tools") {
		t.Error("expected sentry MCP instruction present when SentryRefs is non-empty")
	}
	if !strings.Contains(withRefs, "PROJ-123") {
		t.Error("expected sentry ref value included in the prompt")
	}

	withoutRefs := buildPrompt(Request{Text: "x"})
	if strings.Contains(withoutRefs, "sentry MCP tools") {
		t.Error("expected no sentry MCP instruction when SentryRefs is empty")
	}
	if strings.Contains(withoutRefs, "<sentry_refs>") {
		t.Error("expected no sentry_refs section when SentryRefs is empty")
	}
}

func TestBuildPrompt_MatchesFindingsSchema(t *testing.T) {
	prompt := buildPrompt(Request{Text: "x"})
	for _, tag := range []string{
		`"feasible"`, `"title"`, `"problem"`, `"root_cause"`, `"evidence"`,
		`"kind"`, `"ref"`, `"note"`, `"scope"`, `"non_goals"`,
		`"acceptance_criteria"`, `"confidence"`, `"repo"`, `"sentry_issue_ids"`,
		`"issue_id"`, `"files_found"`, `"reasoning"`,
	} {
		if !strings.Contains(prompt, tag) {
			t.Errorf("expected prompt schema to mention %s", tag)
		}
	}
}

func TestRun_ParsesFindingsFromAgentResult(t *testing.T) {
	mock := &agent.MockProvider{RunResult: &agent.RunResult{Result: validFindingsJSON()}}
	r := NewRunner(mock, "claude-x", "", nil, nil, nil)

	findings, err := r.Run(context.Background(), Request{Text: "investigate", Repo: testRepo()})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if findings == nil {
		t.Fatal("expected non-nil findings")
		return
	}
	if !findings.Feasible {
		t.Error("expected feasible=true")
	}
	if findings.Title != "t" {
		t.Errorf("expected title 't', got %q", findings.Title)
	}
}

func TestRun_DefaultsRepoNameWhenModelOmitsIt(t *testing.T) {
	result := `{"feasible": true, "title": "t", "problem": "p", "root_cause": "r", ` +
		`"evidence": [], "scope": [], "non_goals": [], "acceptance_criteria": [], ` +
		`"confidence": 0.5, "repo": "", "sentry_issue_ids": [], "issue_id": "", ` +
		`"files_found": [], "reasoning": "r"}`
	mock := &agent.MockProvider{RunResult: &agent.RunResult{Result: result}}
	r := NewRunner(mock, "claude-x", "", nil, nil, nil)

	findings, err := r.Run(context.Background(), Request{Text: "investigate", Repo: testRepo()})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if findings.Repo != "billing-service" {
		t.Errorf("expected repo defaulted to %q, got %q", "billing-service", findings.Repo)
	}
}

func TestRun_FilesFoundUnionsExtractedPathsFromFullResult(t *testing.T) {
	// "billing/export/aggregate.py" appears twice in the full transcript: once
	// in exploration prose (outside the JSON entirely, so ParseFindings never
	// sees it) and once in root_cause (inside the JSON, so ParseFindings's own
	// extraction from Problem/RootCause/Reasoning already finds it there).
	// The union must still dedupe down to a single entry.
	result := `Exploring the repo, I found billing/export/aggregate.py handles this.
{"feasible": true, "title": "t", "problem": "p", "root_cause": "billing/export/aggregate.py is the culprit", ` +
		`"evidence": [], "scope": [], "non_goals": [], "acceptance_criteria": [], ` +
		`"confidence": 0.5, "repo": "billing-service", "sentry_issue_ids": [], "issue_id": "", ` +
		`"files_found": [], "reasoning": "see above"}`
	mock := &agent.MockProvider{RunResult: &agent.RunResult{Result: result}}
	r := NewRunner(mock, "claude-x", "", nil, nil, nil)

	findings, err := r.Run(context.Background(), Request{Text: "investigate", Repo: testRepo()})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	count := 0
	for _, f := range findings.FilesFound {
		if f == "billing/export/aggregate.py" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("expected billing/export/aggregate.py exactly once in FilesFound (deduped), got %d occurrences in %v", count, findings.FilesFound)
	}
}

func TestRun_ParseFailureWrapsError(t *testing.T) {
	mock := &agent.MockProvider{RunResult: &agent.RunResult{Result: "not json at all"}}
	r := NewRunner(mock, "claude-x", "", nil, nil, nil)

	_, err := r.Run(context.Background(), Request{Text: "investigate", Repo: testRepo()})
	if err == nil {
		t.Fatal("expected error when agent result has no parseable findings")
	}
}

// TestRun_AgentFailureWrapsError covers the other Run error path: the agent
// provider itself failing (process error, CLI failure, etc.), as opposed to
// TestRun_ParseFailureWrapsError's successful-but-unparseable result. The
// underlying error must be preserved (via %w) and identifiable via
// errors.Is/errors.Unwrap, not just swallowed into an opaque message.
func TestRun_AgentFailureWrapsError(t *testing.T) {
	underlying := errors.New("claude cli exited 1")
	mock := &agent.MockProvider{RunErr: underlying}
	r := NewRunner(mock, "claude-x", "", nil, nil, nil)

	_, err := r.Run(context.Background(), Request{Text: "investigate", Repo: testRepo()})
	if err == nil {
		t.Fatal("expected error when the agent provider itself fails")
	}
	if !errors.Is(err, underlying) {
		t.Errorf("expected wrapped error to unwrap to the underlying agent error, got %v", err)
	}
	if !strings.Contains(err.Error(), "investigation agent run failed") {
		t.Errorf("expected error message to describe the failure point, got %q", err.Error())
	}
}

func TestPrompt_ListsDataSources(t *testing.T) {
	p := buildPrompt(Request{Text: "x", DataSources: []DataSource{{"sentry", "errors and traces"}, {"posthog", "product analytics"}}})
	for _, want := range []string{"<data_sources>", "sentry", "errors and traces", "posthog", "product analytics"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
	if strings.Contains(buildPrompt(Request{Text: "x"}), "<data_sources>") {
		t.Error("data_sources block should be omitted when empty")
	}
}

func TestPrompt_UnavailableCaveat(t *testing.T) {
	p := buildPrompt(Request{Text: "x", Unavailable: []string{"metabase"}})
	if !strings.Contains(p, "metabase data source was unavailable") || !strings.Contains(p, `"reasoning"`) {
		t.Error("expected unavailable caveat naming metabase and reasoning")
	}
}

// TestPrompt_UnavailableCaveatSoftened: an unavailable source is stated, but
// confidence drops only when that source would have mattered.
func TestPrompt_UnavailableCaveatSoftened(t *testing.T) {
	p := buildPrompt(Request{Text: "x", Unavailable: []string{"metabase"}})
	if !strings.Contains(p, "lower confidence only if that source would have been relevant to this investigation") {
		t.Errorf("unavailable rule not softened:\n%s", p)
	}
	if strings.Contains(p, "lower confidence accordingly") {
		t.Error("old unconditional lower-confidence wording still present")
	}
}

// TestPrompt_SentryRuleOmittedWhenSentryUnavailable: the "use the sentry MCP
// tools BEFORE concluding" rule must not order the model to use a server
// that is down.
func TestPrompt_SentryRuleOmittedWhenSentryUnavailable(t *testing.T) {
	refs := []string{"BILLING-42"}
	if p := buildPrompt(Request{Text: "x", SentryRefs: refs, Unavailable: []string{"metabase"}}); !strings.Contains(p, "sentry MCP tools") {
		t.Error("sentry rule must stay when only another source is unavailable")
	}
	p := buildPrompt(Request{Text: "x", SentryRefs: refs, Unavailable: []string{"sentry"}})
	if strings.Contains(p, "sentry MCP tools") {
		t.Errorf("sentry rule emitted while sentry is unavailable:\n%s", p)
	}
	if !strings.Contains(p, "sentry data source was unavailable") {
		t.Error("unavailable caveat for sentry missing")
	}
}

func TestPrompt_DataRule(t *testing.T) {
	p := buildPrompt(Request{Text: "x"})
	if !strings.Contains(p, "Never copy raw rows, names, emails or other personal data into your findings; cite counts, IDs and query shapes instead.") {
		t.Error("data rule missing")
	}
}

func TestRunner_RequestModelOverride(t *testing.T) {
	mock := &agent.MockProvider{RunResult: &agent.RunResult{Result: validFindingsJSON()}}
	r := NewRunner(mock, "claude-x", "", nil, nil, nil)

	if _, err := r.Run(context.Background(), Request{Text: "x", Repo: testRepo(), Model: "claude-fable-5-2", Incident: true}); err != nil {
		t.Fatal(err)
	}
	if got := mock.LastRunOpts().Model; got != "claude-fable-5-2" {
		t.Errorf("override: got model %q", got)
	}
	if _, err := r.Run(context.Background(), Request{Text: "x", Repo: testRepo()}); err != nil {
		t.Fatal(err)
	}
	if got := mock.LastRunOpts().Model; got != "claude-x" {
		t.Errorf("default: got model %q", got)
	}
}

func TestRunner_AttachesTraceAndSetsTraceTools(t *testing.T) {
	mock := &agent.MockProvider{RunResult: &agent.RunResult{
		Result:    validFindingsJSON(),
		CostUSD:   0.5,
		Duration:  10 * time.Second,
		ToolCalls: []agent.ToolCall{{Name: "Read"}, {Name: "mcp__sentry__get_issue_details", IsError: true}},
	}}
	r := NewRunner(mock, "claude-x", "", nil, nil, nil)
	f, err := r.Run(context.Background(), Request{Text: "x", Repo: testRepo()})
	if err != nil {
		t.Fatal(err)
	}
	if !mock.LastRunOpts().TraceTools {
		t.Error("TraceTools must be set")
	}
	if f.Trace == nil || f.Trace.ToolCalls != 2 || f.Trace.ToolErrors != 1 || f.Trace.Model != "claude-x" {
		t.Errorf("trace: %+v", f.Trace)
	}
}

func TestBuildPrompt_IncidentRequiresSolutionAndBlockers(t *testing.T) {
	p := buildPrompt(Request{Text: "x", Incident: true})
	for _, s := range []string{
		`"blockers"`,
		"always fill proposed_solution",
		"fill blockers",
		"kind log (log group", "metric (namespace/metric)", "query (Metabase", "analytics (PostHog",
		`"kind": "log"`,
	} {
		if !strings.Contains(p, s) {
			t.Errorf("incident prompt missing %q", s)
		}
	}
}

func TestBuildPrompt_NoSeerRule(t *testing.T) {
	for _, inc := range []bool{false, true} {
		p := buildPrompt(Request{Text: "x", SentryRefs: []string{"PROJ-1"}, Incident: inc})
		if strings.Contains(p, "Seer") {
			t.Errorf("prompt (incident=%v) mentions Seer", inc)
		}
	}
}

func TestBuildPrompt_GitHistoryRule(t *testing.T) {
	p := buildPrompt(Request{Text: "x", Repo: testRepo()})
	if !strings.Contains(p, `"git log", "git show" and "git blame"`) || !strings.Contains(p, `no "git -C"`) {
		t.Errorf("prompt must tell the agent how to run git history commands:\n%s", p)
	}
}
