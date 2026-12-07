package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/scaler-tech/toad/internal/agent"
	"github.com/scaler-tech/toad/internal/config"
	"github.com/scaler-tech/toad/internal/digest"
	"github.com/scaler-tech/toad/internal/investigation"
	"github.com/scaler-tech/toad/internal/issuetracker"
	"github.com/scaler-tech/toad/internal/responder"
	islack "github.com/scaler-tech/toad/internal/slack"
	"github.com/scaler-tech/toad/internal/state"
	"github.com/scaler-tech/toad/internal/ticket"
	"github.com/scaler-tech/toad/internal/triage"
)

// ticketflowTrackerFake is a small hand-written issuetracker.Tracker fake —
// same spirit as internal/ticket/ticket_test.go's fakeTracker — that counts
// CreateIssue/PostComment calls so tests can assert which path fired without
// a live Linear API.
type ticketflowTrackerFake struct {
	issuetracker.NoopTracker
	createCalls  []issuetracker.CreateIssueOpts
	commentCalls int
	nextID       string
	// createErr, when set, is returned by CreateIssue instead of a ref —
	// exercises the FileOrUpdate create-failure path surfacing through
	// runTriggeredInvestigation as outcomeFilingFailed.
	createErr error
	// postErr, when set, is returned by PostComment instead of nil —
	// exercises preInvestigationTicketCheck's re-observation comment failing
	// without crashing the flow (it's logged and swallowed).
	postErr error
	// comments records every PostComment body, in order.
	comments []string
	// status, when set, is what GetIssueStatus returns (delegate, state).
	status *issuetracker.IssueStatus

	// refs and detailsByID, when set, make ExtractAllIssueRefs/GetIssueDetails
	// behave like a real tracker instead of the embedded NoopTracker's
	// always-nil — used by the double-fetch regression test (item 12):
	// getIssueDetailsCalls counts invocations so a test can assert
	// buildTicketContextBlock reuses enrichWithIssueDetails' already-fetched
	// details instead of independently re-extracting refs and re-fetching them.
	refs                 []*issuetracker.IssueRef
	detailsByID          map[string]*issuetracker.IssueDetails
	getIssueDetailsCalls int
}

// ShouldCreateIssues overrides the embedded NoopTracker's false — every test
// in this file exercises a tracker meant to be capable of filing.
func (f *ticketflowTrackerFake) ShouldCreateIssues() bool { return true }

func (f *ticketflowTrackerFake) ExtractAllIssueRefs(string) []*issuetracker.IssueRef {
	return f.refs
}

func (f *ticketflowTrackerFake) GetIssueDetails(_ context.Context, ref *issuetracker.IssueRef) (*issuetracker.IssueDetails, error) {
	f.getIssueDetailsCalls++
	if d, ok := f.detailsByID[ref.ID]; ok {
		return d, nil
	}
	return nil, nil
}

func (f *ticketflowTrackerFake) CreateIssue(_ context.Context, opts issuetracker.CreateIssueOpts) (*issuetracker.IssueRef, error) {
	if f.createErr != nil {
		return nil, f.createErr
	}
	f.createCalls = append(f.createCalls, opts)
	id := f.nextID
	if id == "" {
		id = "TOAD-1"
	}
	ref := &issuetracker.IssueRef{Provider: "linear", ID: id, URL: "https://linear.app/toad/issue/" + id, Title: opts.Title}
	// Simulate LinearTracker.CreateIssue's human-vs-agent routing (first
	// resolved human -> assignee, first resolved agent -> delegate) well
	// enough for tests to assert on the resulting reply text: "biome" is
	// this fake's one stand-in for an app/agent user, everything else is
	// treated as human. Real agent detection (the email-suffix/app-field
	// signals) is exercised directly against LinearTracker in
	// internal/issuetracker/linear_test.go — this fake doesn't reimplement it.
	for _, name := range opts.Assignees {
		if strings.EqualFold(name, "biome") {
			if ref.DelegatedTo == "" {
				ref.DelegatedTo = name
			}
			continue
		}
		if ref.AssignedTo == "" {
			ref.AssignedTo = name
		}
	}
	return ref, nil
}

func (f *ticketflowTrackerFake) PostComment(_ context.Context, _ *issuetracker.IssueRef, body string) error {
	f.commentCalls++
	f.comments = append(f.comments, body)
	if f.postErr != nil {
		return f.postErr
	}
	return nil
}

func newTestDB(t *testing.T) *state.DB {
	t.Helper()
	db, err := state.OpenDBAt(":memory:")
	if err != nil {
		t.Fatalf("opening in-memory db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func newTestStateManager(t *testing.T, db *state.DB) *state.Manager {
	t.Helper()
	m, err := state.NewPersistentManager(db)
	if err != nil {
		t.Fatalf("creating persistent manager: %v", err)
	}
	return m
}

func newTestResolver(t *testing.T) *config.Resolver {
	t.Helper()
	repo := config.RepoConfig{Name: "svc", Path: t.TempDir(), DefaultBranch: "main"}
	return config.NewResolver(nil, []config.RepoConfig{repo})
}

// setupTriggeredTest wires a minimal, fully in-memory/fake environment for
// exercising runTriggeredInvestigation directly — no live Slack client and
// no live issue tracker, per Task 6's precedent that this package has no
// Slack test double and the decision logic in ticketflow.go is deliberately
// kept Slack-client-free so it can be tested this way. Returns the
// individual pieces tests assert on directly (db, stateManager, tracker,
// mockProvider) plus a flowDeps bundling all six of runTriggeredInvestigation
// (and friends)'s shared dependencies for a single call-site argument.
func setupTriggeredTest(t *testing.T, findingsJSON string, cfg config.TicketConfig) (
	*state.DB, *state.Manager, *ticketflowTrackerFake, *agent.MockProvider, flowDeps,
) {
	t.Helper()
	db := newTestDB(t)
	stateManager := newTestStateManager(t, db)
	tracker := &ticketflowTrackerFake{}
	mockProvider := &agent.MockProvider{RunResult: &agent.RunResult{Result: findingsJSON}}
	investRunner := investigation.NewRunner(mockProvider, "sonnet", "", nil, nil, nil)
	ticketEngine := ticket.New(tracker, db, cfg, nil)
	investigateSem := make(chan struct{}, 2)
	deps := flowDeps{
		stateManager:   stateManager,
		tracker:        tracker,
		resolver:       newTestResolver(t),
		investRunner:   investRunner,
		ticketEngine:   ticketEngine,
		investigateSem: investigateSem,
	}
	return db, stateManager, tracker, mockProvider, deps
}

const highConfidenceSentryFindings = `{"feasible":true,"title":"Refund export double-counts partial refunds","problem":"p","root_cause":"rc","evidence":[],"scope":["s"],"non_goals":[],"acceptance_criteria":["ac"],"confidence":0.92,"repo":"svc","sentry_issue_ids":["BILLING-42"],"issue_id":"","files_found":[],"reasoning":"Found the root cause via Sentry stack trace."}`

const lowConfidenceSentryFindings = `{"feasible":true,"title":"Maybe a bug","problem":"p","root_cause":"rc","evidence":[],"scope":["s"],"non_goals":[],"acceptance_criteria":["ac"],"confidence":0.5,"repo":"svc","sentry_issue_ids":["BILLING-42"],"issue_id":"","files_found":[],"reasoning":"Not fully confident this is the root cause."}`

// infeasibleFindings is a fresh investigation's finding that found no
// concrete fix — used by I1's regression test to verify an explicit ticket
// request (runTicketRequest) does not file a ticket from it.
const infeasibleFindings = `{"feasible":false,"title":"","problem":"","root_cause":"","evidence":[],"scope":[],"non_goals":[],"acceptance_criteria":[],"confidence":0.2,"repo":"svc","sentry_issue_ids":[],"issue_id":"","files_found":[],"reasoning":"Could not reproduce the reported behavior or find a matching code path."}`

// twoSentryIDsFindings is highConfidenceSentryFindings but with the model
// emitting TWO sentry_issue_ids instead of one — used by Fix 2's ref-scoping
// tests, where only one of the two actually appears in the corroborating
// message's own extracted refs (msg.SentryRefs/trustedRefs) and the other
// must not survive enforceCorroboration's intersection even though the whole
// finding is otherwise corroborated.
const twoSentryIDsFindings = `{"feasible":true,"title":"Refund export double-counts partial refunds","problem":"p","root_cause":"rc","evidence":[],"scope":["s"],"non_goals":[],"acceptance_criteria":["ac"],"confidence":0.92,"repo":"svc","sentry_issue_ids":["BILLING-42","BILLING-43"],"issue_id":"","files_found":[],"reasoning":"Found the root cause via Sentry stack trace."}`

func autoFileCfg() config.TicketConfig {
	return config.TicketConfig{AutoFile: true, AutoFileConfidence: 0.85}
}

// billing42SentryLink is a realistic Sentry-link-wrapped mrkdwn reference to
// "BILLING-42" — the same shape internal/slack/sentry_test.go exercises for
// ExtractSentryRefs. Digest fixtures below use this (rather than plain text
// like "double refunds") wherever a test needs islack.ExtractSentryRefs to
// actually find "BILLING-42" in a digest.Message's Text — Fix 2's ref-scoping
// intersects findings.SentryIssueIDs against exactly these extracted refs, so
// a corroborated finding whose message text doesn't literally contain the ID
// no longer survives just because BotID is allowlisted.
const billing42SentryLink = "<https://acme.sentry.io/issues/5566778899|BILLING-42>"

// TestComposeFiledReply_AlreadyExistedUsesLinkedWording exercises
// composeFiledReply directly (no investigation/state/tracker scaffolding
// needed): when FileResult.AlreadyExisted is true, the reply must say
// "Already tracked as", not "Filed" — wording it as a fresh filing would be
// misleading for a re-observation of a ticket that already tracked this
// exact problem (see the function's doc comment).
func TestComposeFiledReply_AlreadyExistedUsesLinkedWording(t *testing.T) {
	findings := investigation.Findings{Title: "Refund export double-counts partial refunds", Reasoning: "root cause confirmed"}
	fileResult := &ticket.FileResult{
		Ref:            &issuetracker.IssueRef{Provider: "linear", ID: "TOAD-EXISTING", URL: "https://linear.app/toad/issue/TOAD-EXISTING", Title: "Refund export double-counts partial refunds"},
		AlreadyExisted: true,
	}

	got := composeFiledReply(findings, fileResult)

	if !strings.Contains(got, "Already tracked as") {
		t.Errorf("expected reply to use the linked-existing wording, got %q", got)
	}
	if strings.Contains(got, "Filed ") {
		t.Errorf("expected reply NOT to say 'Filed' for an already-existing ticket, got %q", got)
	}
	if !strings.Contains(got, "https://linear.app/toad/issue/TOAD-EXISTING") {
		t.Errorf("expected reply to contain the existing ticket URL, got %q", got)
	}
}

// (a) sentry-corroborated (allowlisted-bot-sourced), high-confidence finding
// -> auto-file, ticket_index row created, and the composed Slack reply text
// contains the ticket URL. Fix 2 (security): corroboration requires the
// report to have arrived from an allowlisted monitoring bot — msg carries
// IsBot/BotID and sentryCorroborated=true reflects that a caller already
// checked BotID against cfg.Intake.BotAllowlist.
func TestRunTriggeredInvestigation_AutoFilesHighConfidenceSentryFinding(t *testing.T) {
	db, stateManager, tracker, _, deps := setupTriggeredTest(t, highConfidenceSentryFindings, autoFileCfg())

	msg := &islack.IncomingMessage{Channel: "C1", Timestamp: "100.1", SentryRefs: []string{"BILLING-42"}, Text: "users report double refunds", IsBot: true, BotID: "B_SENTRY"}
	result := &triage.Result{Category: "bug", Confidence: 0.9, Summary: "double refunds", Actionable: true}

	if !stateManager.Claim(msg.ThreadTS()) {
		t.Fatal("expected claim to succeed on a fresh thread")
	}

	outcome := runTriggeredInvestigation(context.Background(), msg, result, "eng-alerts", msg.ThreadTS(),
		deps, nil, true /* sentryCorroborated */)

	if outcome.Kind != outcomeFiled {
		t.Fatalf("expected outcomeFiled, got %v (reply: %q)", outcome.Kind, outcome.ReplyText)
	}
	if !strings.Contains(outcome.ReplyText, "https://linear.app/toad/issue/TOAD-1") {
		t.Errorf("expected reply to contain the filed ticket URL, got %q", outcome.ReplyText)
	}
	if len(tracker.createCalls) != 1 {
		t.Fatalf("expected exactly 1 CreateIssue call, got %d", len(tracker.createCalls))
	}

	entry, err := db.GetTicketIndex("sentry:BILLING-42")
	if err != nil {
		t.Fatalf("GetTicketIndex: %v", err)
	}
	if entry == nil {
		t.Fatal("expected a ticket_index row for sentry:BILLING-42, got none")
	}
	if entry.IssueID != "TOAD-1" {
		t.Errorf("expected ticket_index.issue_id = TOAD-1, got %q", entry.IssueID)
	}
	if entry.Source != string(ticket.SourceAuto) {
		t.Errorf("expected ticket_index.source = %q for the triggered auto-file path, got %q", ticket.SourceAuto, entry.Source)
	}

	// Claim must be released on the filed-and-replied path.
	if !stateManager.Claim(msg.ThreadTS()) {
		t.Error("expected claim to be released after a filed outcome")
	}
}

// Item 12 (perf) regression: handleTriggered/handleBotIntake enrich a
// message's thread context by fetching linked-ticket details via
// enrichWithIssueDetails, then used to pass the (already-enriched) text back
// into buildTicketContextBlock, which independently re-extracted the same
// refs and re-fetched their details a second time — up to 2 GetIssueDetails
// calls per ticket per flow. buildTicketContextBlock now takes the
// caller's already-fetched issuetracker.IssueDetails directly instead, so
// this exercises runTriggeredInvestigation exactly as handleTriggered calls
// it (enrich once, thread the result through) and asserts GetIssueDetails is
// called exactly once per ref — and that the investigation prompt still
// carries the linked ticket's title, i.e. same final prompt content, fewer
// HTTP calls.
func TestRunTriggeredInvestigation_TicketContextReusesEnrichedDetailsNoDoubleFetch(t *testing.T) {
	_, stateManager, tracker, mockProvider, deps := setupTriggeredTest(t, highConfidenceSentryFindings, autoFileCfg())
	tracker.refs = []*issuetracker.IssueRef{{Provider: "linear", ID: "TOAD-9"}}
	tracker.detailsByID = map[string]*issuetracker.IssueDetails{
		"TOAD-9": {ID: "TOAD-9", Title: "Linked ticket title", Description: "Linked ticket description"},
	}

	msg := &islack.IncomingMessage{Channel: "C15", Timestamp: "1500.1", Text: "see TOAD-9 for context, users report double refunds"}
	result := &triage.Result{Category: "bug", Confidence: 0.9, Summary: "double refunds", Actionable: true}

	// Mirrors handleTriggered: enrich once, thread the fetched details
	// through to runTriggeredInvestigation as its own parameter.
	threadContext, issueDetails := enrichWithIssueDetails(context.Background(), tracker, msg.Text, msg.ThreadContext)
	msg.ThreadContext = threadContext

	if !stateManager.Claim(msg.ThreadTS()) {
		t.Fatal("expected claim to succeed on a fresh thread")
	}

	runTriggeredInvestigation(context.Background(), msg, result, "eng-alerts", msg.ThreadTS(),
		deps, issueDetails, true /* sentryCorroborated */)

	if tracker.getIssueDetailsCalls != 1 {
		t.Errorf("expected exactly 1 GetIssueDetails call (no independent re-fetch by buildTicketContextBlock), got %d", tracker.getIssueDetailsCalls)
	}
	if len(mockProvider.RunCalls) != 1 {
		t.Fatalf("expected exactly 1 investigation agent Run call, got %d", len(mockProvider.RunCalls))
	}
	prompt := mockProvider.RunCalls[0].Prompt
	if !strings.Contains(prompt, "TOAD-9") || !strings.Contains(prompt, "Linked ticket title") {
		t.Errorf("expected the investigation prompt to carry the linked ticket's title, got %q", prompt)
	}
}

// (b) low-confidence finding -> proposed to a human, with TicketBlocks
// producing real Slack blocks for the composed reply.
func TestRunTriggeredInvestigation_ProposesLowConfidenceFinding(t *testing.T) {
	_, stateManager, tracker, _, deps := setupTriggeredTest(t, lowConfidenceSentryFindings, autoFileCfg())

	msg := &islack.IncomingMessage{Channel: "C2", Timestamp: "200.1", SentryRefs: []string{"BILLING-42"}, Text: "maybe a bug?"}
	result := &triage.Result{Category: "bug", Confidence: 0.9, Summary: "maybe a bug", Actionable: true}

	if !stateManager.Claim(msg.ThreadTS()) {
		t.Fatal("expected claim to succeed on a fresh thread")
	}

	outcome := runTriggeredInvestigation(context.Background(), msg, result, "eng-alerts", msg.ThreadTS(),
		deps, nil, false /* sentryCorroborated */)

	if outcome.Kind != outcomeProposed {
		t.Fatalf("expected outcomeProposed, got %v (reply: %q)", outcome.Kind, outcome.ReplyText)
	}
	if len(tracker.createCalls) != 0 {
		t.Errorf("expected no CreateIssue call on a proposed outcome, got %d", len(tracker.createCalls))
	}
	// TicketBlocks always renders a fixed 2-block layout regardless of input,
	// so asserting len(blocks) != 0 on it is vacuous — assert the actual
	// reply text (what the propose path is responsible for composing).
	if outcome.ReplyText != "Not fully confident this is the root cause." {
		t.Errorf("expected reply text to be the finding's Reasoning, got %q", outcome.ReplyText)
	}
}

// (c) a duplicate sentry key already tracked in the ticket index short-
// circuits before any investigation runs: no second (or first) agent Run
// call, a re-observation comment is posted, and the reply links the
// existing ticket. Requires bot corroboration (Fix 2): the sentry-key
// idempotency pre-check is only trusted for an allowlisted-bot-sourced
// report — see TestRunTriggeredInvestigation_HumanPastedSentryIDSkipsIdempotencyPreCheck
// for the non-corroborated case.
func TestRunTriggeredInvestigation_DuplicateSentryKeySkipsInvestigation(t *testing.T) {
	db, stateManager, tracker, mockProvider, deps := setupTriggeredTest(t, highConfidenceSentryFindings, autoFileCfg())

	if err := db.UpsertTicketIndex(&state.TicketIndexEntry{
		ExternalKey: "sentry:BILLING-42",
		IssueID:     "TOAD-EXISTING",
		IssueURL:    "https://linear.app/toad/issue/TOAD-EXISTING",
		Source:      "auto",
		CreatedAt:   time.Now().Add(-2 * time.Hour),
		LastSeenAt:  time.Now().Add(-2 * time.Hour), // past the 1h comment limit
	}); err != nil {
		t.Fatalf("seeding ticket index: %v", err)
	}

	msg := &islack.IncomingMessage{Channel: "C3", Timestamp: "300.1", SentryRefs: []string{"BILLING-42"}, Text: "same issue again", IsBot: true, BotID: "B_SENTRY"}
	result := &triage.Result{Category: "bug", Confidence: 0.9, Summary: "same issue again", Actionable: true}

	if !stateManager.Claim(msg.ThreadTS()) {
		t.Fatal("expected claim to succeed on a fresh thread")
	}

	outcome := runTriggeredInvestigation(context.Background(), msg, result, "eng-alerts", msg.ThreadTS(),
		deps, nil, true /* sentryCorroborated */)

	if outcome.Kind != outcomeIdempotentHit {
		t.Fatalf("expected outcomeIdempotentHit, got %v (reply: %q)", outcome.Kind, outcome.ReplyText)
	}
	if !strings.Contains(outcome.ReplyText, "TOAD-EXISTING") {
		t.Errorf("expected reply to link the existing ticket, got %q", outcome.ReplyText)
	}
	if len(mockProvider.RunCalls) != 0 {
		t.Errorf("expected no investigation agent Run call on an idempotency hit, got %d", len(mockProvider.RunCalls))
	}
	if tracker.commentCalls != 1 {
		t.Errorf("expected exactly 1 re-observation PostComment call, got %d", tracker.commentCalls)
	}
	if len(tracker.createCalls) != 0 {
		t.Errorf("expected no CreateIssue call on an idempotency hit, got %d", len(tracker.createCalls))
	}

	if !stateManager.Claim(msg.ThreadTS()) {
		t.Error("expected claim to be released after an idempotent-hit outcome")
	}
}

// An investigation agent failure (agent.MockProvider.RunErr, surfaced by
// investigation.Runner.Run as a wrapped error — see
// TestRun_AgentFailureWrapsError in internal/investigation) must make
// runTriggeredInvestigation fall through to the ribbit path rather than
// erroring out or crashing: no ticket filed, no reply composed here (the
// caller's ribbit path takes over), and the thread claim still released.
func TestRunTriggeredInvestigation_FallsThroughToRibbitOnInvestigationError(t *testing.T) {
	db := newTestDB(t)
	stateManager := newTestStateManager(t, db)
	tracker := &ticketflowTrackerFake{}
	mockProvider := &agent.MockProvider{RunErr: errors.New("claude cli exited 1")}
	investRunner := investigation.NewRunner(mockProvider, "sonnet", "", nil, nil, nil)
	ticketEngine := ticket.New(tracker, db, autoFileCfg(), nil)
	investigateSem := make(chan struct{}, 2)
	deps := flowDeps{
		stateManager:   stateManager,
		tracker:        tracker,
		resolver:       newTestResolver(t),
		investRunner:   investRunner,
		ticketEngine:   ticketEngine,
		investigateSem: investigateSem,
	}

	msg := &islack.IncomingMessage{Channel: "C13", Timestamp: "1300.1", Text: "something broke"}
	result := &triage.Result{Category: "bug", Confidence: 0.9, Summary: "something broke", Actionable: true}

	if !stateManager.Claim(msg.ThreadTS()) {
		t.Fatal("expected claim to succeed on a fresh thread")
	}

	outcome := runTriggeredInvestigation(context.Background(), msg, result, "eng-alerts", msg.ThreadTS(),
		deps, nil, false /* sentryCorroborated */)

	if outcome.Kind != outcomeFallThrough {
		t.Fatalf("expected outcomeFallThrough on an investigation agent error, got %v (reply: %q)", outcome.Kind, outcome.ReplyText)
	}
	if len(tracker.createCalls) != 0 {
		t.Errorf("expected no CreateIssue call when the investigation itself errored, got %d", len(tracker.createCalls))
	}
	if !stateManager.Claim(msg.ThreadTS()) {
		t.Error("expected claim to be released after a fall-through outcome")
	}
}

// (d) FileOrUpdate's CreateIssue failure must surface as outcomeFilingFailed
// with a user-facing ":x: ... couldn't file" reply that carries both the
// underlying error and the investigation's own reasoning — not a crash and
// not a silently-dropped report.
func TestRunTriggeredInvestigation_CreateIssueErrorSurfacesAsFilingFailed(t *testing.T) {
	_, stateManager, tracker, _, deps := setupTriggeredTest(t, highConfidenceSentryFindings, autoFileCfg())
	tracker.createErr = errors.New("linear api unavailable")

	msg := &islack.IncomingMessage{Channel: "C11", Timestamp: "1100.1", SentryRefs: []string{"BILLING-42"}, Text: "users report double refunds", IsBot: true, BotID: "B_SENTRY"}
	result := &triage.Result{Category: "bug", Confidence: 0.9, Summary: "double refunds", Actionable: true}

	if !stateManager.Claim(msg.ThreadTS()) {
		t.Fatal("expected claim to succeed on a fresh thread")
	}

	outcome := runTriggeredInvestigation(context.Background(), msg, result, "eng-alerts", msg.ThreadTS(),
		deps, nil, true /* sentryCorroborated */)

	if outcome.Kind != outcomeFilingFailed {
		t.Fatalf("expected outcomeFilingFailed, got %v (reply: %q)", outcome.Kind, outcome.ReplyText)
	}
	if !strings.Contains(outcome.ReplyText, ":x:") || !strings.Contains(outcome.ReplyText, "couldn't file a ticket") {
		t.Errorf("expected a user-facing filing-failure reply, got %q", outcome.ReplyText)
	}
	if !strings.Contains(outcome.ReplyText, "linear api unavailable") {
		t.Errorf("expected the reply to surface the underlying error, got %q", outcome.ReplyText)
	}
	if !strings.Contains(outcome.ReplyText, "Found the root cause via Sentry stack trace.") {
		t.Errorf("expected the reply to still carry the investigation's reasoning, got %q", outcome.ReplyText)
	}
	if outcome.Findings == nil {
		t.Error("expected Findings to be populated on a filing-failed outcome")
	}

	// Claim must still be released even though filing failed.
	if !stateManager.Claim(msg.ThreadTS()) {
		t.Error("expected claim to be released after a filing-failed outcome")
	}
}

// (e) A PostComment failure during the idempotency pre-check's re-observation
// comment must not crash or otherwise derail the flow — preInvestigationTicketCheck
// only logs it and still returns the existing entry, so the caller must still
// report an idempotent hit linking the existing ticket.
func TestRunTriggeredInvestigation_ReObservationPostCommentErrorDoesNotCrashFlow(t *testing.T) {
	db, stateManager, tracker, mockProvider, deps := setupTriggeredTest(t, highConfidenceSentryFindings, autoFileCfg())
	tracker.postErr = errors.New("linear comment api unavailable")

	if err := db.UpsertTicketIndex(&state.TicketIndexEntry{
		ExternalKey: "sentry:BILLING-42",
		IssueID:     "TOAD-EXISTING",
		IssueURL:    "https://linear.app/toad/issue/TOAD-EXISTING",
		Source:      "auto",
		CreatedAt:   time.Now().Add(-2 * time.Hour),
		LastSeenAt:  time.Now().Add(-2 * time.Hour), // past the 1h comment limit
	}); err != nil {
		t.Fatalf("seeding ticket index: %v", err)
	}

	msg := &islack.IncomingMessage{Channel: "C12", Timestamp: "1200.1", SentryRefs: []string{"BILLING-42"}, Text: "same issue again", IsBot: true, BotID: "B_SENTRY"}
	result := &triage.Result{Category: "bug", Confidence: 0.9, Summary: "same issue again", Actionable: true}

	if !stateManager.Claim(msg.ThreadTS()) {
		t.Fatal("expected claim to succeed on a fresh thread")
	}

	outcome := runTriggeredInvestigation(context.Background(), msg, result, "eng-alerts", msg.ThreadTS(),
		deps, nil, true /* sentryCorroborated */)

	if outcome.Kind != outcomeIdempotentHit {
		t.Fatalf("expected outcomeIdempotentHit despite the PostComment error, got %v (reply: %q)", outcome.Kind, outcome.ReplyText)
	}
	if !strings.Contains(outcome.ReplyText, "TOAD-EXISTING") {
		t.Errorf("expected reply to still link the existing ticket, got %q", outcome.ReplyText)
	}
	if len(mockProvider.RunCalls) != 0 {
		t.Errorf("expected no investigation agent Run call on an idempotency hit, got %d", len(mockProvider.RunCalls))
	}

	if !stateManager.Claim(msg.ThreadTS()) {
		t.Error("expected claim to be released even though the re-observation comment failed")
	}
}

// Fix 2 (security) regression: a plain human message that happens to
// mention/paste a Sentry-looking reference — with an investigation whose
// Findings.SentryIssueIDs the model populated the same way a genuinely
// corroborated run would — must NOT be treated as externally corroborated.
// A human user must not be able to use toad as a ticket-existence oracle by
// guessing/pasting a Sentry key (the idempotency pre-check must skip the
// sentry-key path entirely), and a subsequent explicit human filing (CTA)
// of the resulting proposal must dedup-key on the Slack thread, never on
// the unverified Sentry ID.
func TestRunTriggeredInvestigation_HumanPastedSentryIDDoesNotAutoFile(t *testing.T) {
	db, stateManager, tracker, _, deps := setupTriggeredTest(t, highConfidenceSentryFindings, autoFileCfg())

	msg := &islack.IncomingMessage{Channel: "C10", Timestamp: "1000.1", SentryRefs: []string{"BILLING-42"}, Text: "hey saw BILLING-42 again, users report double refunds"}
	result := &triage.Result{Category: "bug", Confidence: 0.9, Summary: "double refunds", Actionable: true}

	if !stateManager.Claim(msg.ThreadTS()) {
		t.Fatal("expected claim to succeed on a fresh thread")
	}

	outcome := runTriggeredInvestigation(context.Background(), msg, result, "eng-alerts", msg.ThreadTS(),
		deps, nil, false /* sentryCorroborated */)

	if outcome.Kind != outcomeProposed {
		t.Fatalf("expected outcomeProposed for a non-corroborated Sentry ID, got %v (reply: %q)", outcome.Kind, outcome.ReplyText)
	}
	if len(tracker.createCalls) != 0 {
		t.Errorf("expected no CreateIssue call for a non-corroborated finding, got %d", len(tracker.createCalls))
	}

	// A human later explicitly files it via the CTA, reusing the saved
	// finding — must dedup-key on the thread, not the unverified sentry ID.
	outcome2 := runTicketRequest(context.Background(), msg, nil, deps, nil, "eng-alerts", msg.ThreadTS(), ticket.SourceCTA, false /* sentryCorroborated */)
	if outcome2.Err != nil {
		t.Fatalf("unexpected error filing via CTA: %v", outcome2.Err)
	}

	if entry, err := db.GetTicketIndex("sentry:BILLING-42"); err != nil {
		t.Fatalf("GetTicketIndex: %v", err)
	} else if entry != nil {
		t.Errorf("expected no ticket_index row keyed by the unverified sentry ID, got %+v", entry)
	}

	threadKey := "thread:" + msg.Channel + ":" + msg.ThreadTS()
	entry, err := db.GetTicketIndex(threadKey)
	if err != nil {
		t.Fatalf("GetTicketIndex: %v", err)
	}
	if entry == nil {
		t.Fatalf("expected a ticket_index row keyed by thread %q, got none", threadKey)
	}
}

// Task 9's carried finding: investigation.Runner only slog.Warns on a repo
// sync failure and otherwise proceeds silently against a possibly-stale
// checkout. Runner.Run is supposed to surface that via the returned
// Findings.RepoSyncFailed so runInvestigation can append a one-line
// staleness caveat to the findings text posted to Slack — this exercises
// the real SyncRepoNow against a real (non-git) temp dir, so its "git fetch"
// genuinely fails rather than faking the syncer.
func TestRunInvestigation_AppendsStalenessCaveatOnSyncFailure(t *testing.T) {
	mockProvider := &agent.MockProvider{RunResult: &agent.RunResult{Result: highConfidenceSentryFindings}}
	investRunner := investigation.NewRunner(mockProvider, "sonnet", "", nil, SyncRepoNow, nil)
	investigateSem := make(chan struct{}, 1)
	repo := config.RepoConfig{Name: "svc", Path: t.TempDir(), DefaultBranch: "main"} // not a git repo -> fetch fails
	req := investigation.Request{Text: "x", Repo: &repo, Timeout: time.Minute}

	findings, err := runInvestigation(context.Background(), investRunner, investigateSem, req)
	if err != nil {
		t.Fatalf("runInvestigation: %v", err)
	}
	if !findings.RepoSyncFailed {
		t.Errorf("expected findings.RepoSyncFailed to be true after a failed sync")
	}
	if !strings.Contains(findings.Reasoning, "repo sync failed before this investigation") {
		t.Errorf("expected staleness caveat appended to Reasoning, got %q", findings.Reasoning)
	}
}

// (a) A CTA click that reuses a previously-saved, non-corroborated finding
// (one that would have been DecisionPropose under the auto-file gate) must
// still file a ticket directly — the click itself is the human sign-off, so
// runTicketRequest must NOT re-run Decide (review Critical finding: routing
// this through Decide made the button a permanent no-op for any finding
// that wasn't already Sentry-corroborated and high-confidence).
func TestRunTicketRequest_FilesDirectlyForPreviouslyProposedFinding(t *testing.T) {
	db, _, tracker, mockProvider, deps := setupTriggeredTest(t, "", autoFileCfg())

	findings := &investigation.Findings{
		Feasible: true, Title: "Some bug", Problem: "p", RootCause: "rc",
		Confidence: 0.5, Repo: "svc", Reasoning: "root cause found, no Sentry corroboration",
	}
	msg := &islack.IncomingMessage{Channel: "C5", Timestamp: "500.1", Text: "please file a ticket for this"}
	saveInvestigationRecord(db, "invest-test-1", msg.ThreadTS(), msg.Channel, findings)

	outcome := runTicketRequest(context.Background(), msg, nil, deps, nil, "eng-alerts", msg.ThreadTS(), ticket.SourceCTA, false /* sentryCorroborated */)

	if outcome.Err != nil {
		t.Fatalf("unexpected error: %v", outcome.Err)
	}
	if outcome.Conflict {
		t.Fatal("did not expect a claim conflict on a fresh thread")
	}
	if len(tracker.createCalls) != 1 {
		t.Fatalf("expected exactly 1 CreateIssue call, got %d", len(tracker.createCalls))
	}
	if !strings.Contains(outcome.ReplyText, "https://linear.app/toad/issue/TOAD-1") {
		t.Errorf("expected reply to contain the filed ticket URL, got %q", outcome.ReplyText)
	}
	// The saved (reused) finding was used directly — no fresh investigation
	// agent run.
	if len(mockProvider.RunCalls) != 0 {
		t.Errorf("expected no investigation agent Run call when reusing a saved finding, got %d", len(mockProvider.RunCalls))
	}

	entry, err := db.GetTicketIndex("thread:" + msg.Channel + ":" + msg.ThreadTS())
	if err != nil {
		t.Fatalf("GetTicketIndex: %v", err)
	}
	if entry == nil {
		t.Fatal("expected a ticket_index row for the filed ticket")
	}
	if entry.Source != string(ticket.SourceCTA) {
		t.Errorf("expected ticket_index.source = %q for the CTA path, got %q", ticket.SourceCTA, entry.Source)
	}
}

// (b) An escalation (or CTA) request on a thread that's already claimed
// (a concurrent investigation/ticket-request in flight) must conflict
// immediately — no investigation run, no ticket filed.
func TestRunTicketRequest_ConflictWhenThreadAlreadyClaimed(t *testing.T) {
	_, stateManager, tracker, mockProvider, deps := setupTriggeredTest(t, highConfidenceSentryFindings, autoFileCfg())

	msg := &islack.IncomingMessage{Channel: "C6", Timestamp: "600.1", Text: "escalate this"}
	threadTS := msg.ThreadTS()
	if !stateManager.Claim(threadTS) {
		t.Fatal("expected initial claim to succeed")
	}
	// Deliberately not unclaiming, to simulate a concurrent flow already
	// holding this thread's claim.

	outcome := runTicketRequest(context.Background(), msg, nil, deps, nil, "eng-alerts", threadTS, ticket.SourceEscalation, false /* sentryCorroborated */)

	if !outcome.Conflict {
		t.Fatalf("expected Conflict outcome, got %+v", outcome)
	}
	if len(mockProvider.RunCalls) != 0 {
		t.Errorf("expected no investigation agent Run call on a claim conflict, got %d", len(mockProvider.RunCalls))
	}
	if len(tracker.createCalls) != 0 {
		t.Errorf("expected no CreateIssue call on a claim conflict, got %d", len(tracker.createCalls))
	}
}

// Important fix (I1): an explicit ticket request (CTA click, escalation, or
// the phrase backstop — this all funnels through runTicketRequest) whose
// FRESH investigation comes back infeasible must NOT file a ticket from it.
// No CreateIssue call, and the reply must clearly say no ticket was filed
// rather than silently filing an empty/low-quality ticket just because the
// request was explicit.
func TestRunTicketRequest_FreshInfeasibleFindingDoesNotFile(t *testing.T) {
	_, stateManager, tracker, mockProvider, deps := setupTriggeredTest(t, infeasibleFindings, autoFileCfg())

	msg := &islack.IncomingMessage{Channel: "C21", Timestamp: "2100.1", Text: "please file a ticket for the weird flicker"}
	threadTS := msg.ThreadTS()

	outcome := runTicketRequest(context.Background(), msg, nil, deps, nil, "eng-alerts", threadTS, ticket.SourceCTA, false /* sentryCorroborated */)

	if outcome.Conflict {
		t.Fatal("did not expect a claim conflict on a fresh thread")
	}
	if outcome.Err != nil {
		t.Fatalf("expected no error outcome (infeasible is a normal reply, not a failure), got: %v", outcome.Err)
	}
	if len(mockProvider.RunCalls) != 1 {
		t.Errorf("expected exactly 1 investigation agent Run call, got %d", len(mockProvider.RunCalls))
	}
	if len(tracker.createCalls) != 0 {
		t.Errorf("expected NO CreateIssue call for an infeasible fresh finding, got %d", len(tracker.createCalls))
	}
	if !strings.Contains(outcome.ReplyText, "No ticket filed") {
		t.Errorf("expected the reply to clearly state no ticket was filed, got %q", outcome.ReplyText)
	}
	if !strings.Contains(outcome.ReplyText, "Could not reproduce the reported behavior") {
		t.Errorf("expected the reply to include the investigation's reasoning, got %q", outcome.ReplyText)
	}

	// Claim must still be released even on this non-filing outcome.
	if !stateManager.Claim(threadTS) {
		t.Error("expected claim to be released after an infeasible-finding outcome")
	}
}

// (f) The success path for allowlisted-bot intake: an actionable bug,
// triaged above the confidence floor, with a bot-corroborated Sentry
// reference, must run the investigate-and-file flow end to end — a single
// investigation agent Run call, an auto-filed ticket, and a sentry-keyed
// ticket_index row (not just a thread-keyed one, since this report IS
// externally corroborated).
func TestRunBotIntake_ActionableCorroboratedBugAutoFiles(t *testing.T) {
	db, _, tracker, mockProvider, deps := setupTriggeredTest(t, highConfidenceSentryFindings, autoFileCfg())

	triageProvider := &agent.MockProvider{RunResult: &agent.RunResult{
		Result: `{"actionable":true,"confidence":0.9,"summary":"double refunds","category":"bug","estimated_size":"small"}`,
	}}
	triageEngine := triage.New(triageProvider, "haiku", nil)

	msg := &islack.IncomingMessage{Channel: "C14", Timestamp: "1400.1", SentryRefs: []string{"BILLING-42"}, Text: "users report double refunds", IsBot: true, BotID: "B_SENTRY"}

	outcome := runBotIntake(context.Background(), msg, triageEngine, "eng-alerts", deps, nil, true /* sentryCorroborated */)

	if outcome == nil {
		t.Fatal("expected a non-nil outcome for an actionable, corroborated bug")
	}
	if outcome.Kind != outcomeFiled {
		t.Fatalf("expected outcomeFiled, got %v (reply: %q)", outcome.Kind, outcome.ReplyText)
	}
	if len(mockProvider.RunCalls) != 1 {
		t.Errorf("expected exactly 1 investigation agent Run call, got %d", len(mockProvider.RunCalls))
	}
	if len(tracker.createCalls) != 1 {
		t.Fatalf("expected exactly 1 CreateIssue call, got %d", len(tracker.createCalls))
	}

	entry, err := db.GetTicketIndex("sentry:BILLING-42")
	if err != nil {
		t.Fatalf("GetTicketIndex: %v", err)
	}
	if entry == nil {
		t.Fatal("expected a sentry-keyed ticket_index row for a corroborated bot-intake filing, got none")
	}
	if entry.Source != string(ticket.SourceAuto) {
		t.Errorf("expected ticket_index.source = %q for bot-intake auto-filing, got %q", ticket.SourceAuto, entry.Source)
	}
}

// (c) An allowlisted bot message that triages as "question" (not bug/
// feature) must be silently dropped: no investigation run.
func TestRunBotIntake_DropsQuestionCategoryNoInvestigation(t *testing.T) {
	_, _, tracker, mockProvider, deps := setupTriggeredTest(t, highConfidenceSentryFindings, autoFileCfg())

	triageProvider := &agent.MockProvider{RunResult: &agent.RunResult{
		Result: `{"actionable":true,"confidence":0.9,"summary":"just curious","category":"question","estimated_size":"small"}`,
	}}
	triageEngine := triage.New(triageProvider, "haiku", nil)

	msg := &islack.IncomingMessage{Channel: "C7", Timestamp: "700.1", BotID: "B123", IsBot: true, Text: "what's the deploy status?"}

	outcome := runBotIntake(context.Background(), msg, triageEngine, "eng-alerts", deps, nil, true /* sentryCorroborated */)

	if outcome != nil {
		t.Fatalf("expected nil outcome (dropped) for a question-triaged bot message, got %+v", outcome)
	}
	if len(mockProvider.RunCalls) != 0 {
		t.Errorf("expected no investigation agent Run call for a dropped bot message, got %d", len(mockProvider.RunCalls))
	}
	if len(tracker.createCalls) != 0 {
		t.Errorf("expected no CreateIssue call for a dropped bot message, got %d", len(tracker.createCalls))
	}
}

// reuseRecentInvestigation must not resurrect an infeasible saved finding —
// a CTA click after an infeasible fallthrough must trigger a fresh
// investigation instead of filing a ticket from a "no real fix found here"
// verdict (review Critical finding, second half).
func TestReuseRecentInvestigation_SkipsInfeasibleFindings(t *testing.T) {
	db := newTestDB(t)
	findings := &investigation.Findings{Feasible: false, Reasoning: "could not find a root cause"}
	saveInvestigationRecord(db, "invest-infeasible-1", "800.1", "C8", findings)

	f, id := reuseRecentInvestigation(db, "800.1")
	if f != nil || id != "" {
		t.Fatalf("expected an infeasible saved finding to be skipped, got findings=%+v id=%q", f, id)
	}
}

// TestReuseRecentInvestigation_SkipsEnvelopeShadowingOlderFindings is Fix
// 4's carried finding: the newest row on a thread often belongs to a
// responder follow-up (a conversational reply, persisted as a
// responder.Envelope — see Fix 1), not a fresh investigation. Before this
// fix, that envelope row was treated as "an infeasible/unparseable
// investigation" and the whole lookup gave up, forcing a fresh investigation
// on the very next CTA click even though an older, perfectly reusable
// Findings row already existed on the same thread.
func TestReuseRecentInvestigation_SkipsEnvelopeShadowingOlderFindings(t *testing.T) {
	db := newTestDB(t)

	old := investigation.Findings{Feasible: true, Reasoning: "root cause found", Repo: "svc"}
	oj, _ := json.Marshal(old)
	if err := db.SaveInvestigation(&state.InvestigationRecord{
		ID: "invest-old-findings", ThreadTS: "900.1", Channel: "C9",
		FindingsJSON: string(oj), CreatedAt: time.Now().Add(-2 * time.Hour),
	}); err != nil {
		t.Fatalf("SaveInvestigation (findings): %v", err)
	}

	env := responder.Envelope{Reply: "sure, here's an update", DidInvestigate: true, FindingsSummary: "looked around"}
	ej, _ := json.Marshal(env)
	if err := db.SaveInvestigation(&state.InvestigationRecord{
		ID: "linv-followup-1", ThreadTS: "900.1", Channel: "C9",
		FindingsJSON: string(ej), CreatedAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatalf("SaveInvestigation (envelope): %v", err)
	}

	f, id := reuseRecentInvestigation(db, "900.1")
	if f == nil || id != "invest-old-findings" {
		t.Fatalf("expected the older Findings row to be reused past the newer envelope row, got findings=%+v id=%q", f, id)
	}
	if f.Reasoning != "root cause found" {
		t.Errorf("unexpected findings reused: %+v", f)
	}
}

// digestPostCall records a single invocation of a fake digestPostFunc, so
// tests can assert on what proposeFromDigest posted without a live Slack
// client.
type digestPostCall struct {
	channel, threadTS, text string
	showCTA                 bool
}

// (a) A sentry-corroborated, high-confidence finding must auto-file (via
// ticketEngine.FileOrUpdate with source digest) and post a plain thread
// notice containing the filed ticket's URL — no TicketBlocks, since there's
// no human decision left to make. Fix 2 (security): corroboration requires
// msg.BotID to be an allowlisted monitoring bot — the caller (root.go)
// computes sentryCorroborated from that, passed here as true.
func TestProposeFromDigest_AutoFilesSentryCorroboratedFinding(t *testing.T) {
	db := newTestDB(t)
	tracker := &ticketflowTrackerFake{}
	ticketEngine := ticket.New(tracker, db, autoFileCfg(), nil)

	f := investigation.Findings{
		Feasible:       true,
		Title:          "Refund export double-counts partial refunds",
		Problem:        "p",
		RootCause:      "rc",
		Confidence:     0.92,
		Repo:           "svc",
		SentryIssueIDs: []string{"BILLING-42"},
		Reasoning:      "Found the root cause via Sentry stack trace.",
	}
	msg := digest.Message{Channel: "C1", ThreadTS: "100.1", Text: "double refunds " + billing42SentryLink, BotID: "B_SENTRY"}

	var calls []digestPostCall
	post := func(channel, threadTS, text string, showCTA bool) (string, error) {
		calls = append(calls, digestPostCall{channel, threadTS, text, showCTA})
		return "999.1", nil
	}

	if err := proposeFromDigest(context.Background(), ticketEngine, db, post, f, msg, true /* sentryCorroborated */); err != nil {
		t.Fatalf("proposeFromDigest: %v", err)
	}

	if len(tracker.createCalls) != 1 {
		t.Fatalf("expected exactly 1 CreateIssue call, got %d", len(tracker.createCalls))
	}
	if len(calls) != 1 {
		t.Fatalf("expected exactly 1 posted notice, got %d", len(calls))
	}
	if !strings.Contains(calls[0].text, "https://linear.app/toad/issue/TOAD-1") {
		t.Errorf("expected posted notice to contain the filed ticket URL, got %q", calls[0].text)
	}
	if calls[0].showCTA {
		t.Errorf("expected a plain reply (no TicketBlocks/CTA) for an auto-filed notice")
	}

	entry, err := db.GetTicketIndex("sentry:BILLING-42")
	if err != nil {
		t.Fatalf("GetTicketIndex: %v", err)
	}
	if entry == nil {
		t.Fatal("expected a ticket_index row for sentry:BILLING-42, got none")
	}
	if entry.Source != string(ticket.SourceDigest) {
		t.Errorf("expected ticket_index.source = %q for the digest auto-file path, got %q", ticket.SourceDigest, entry.Source)
	}
}

// (b) A non-corroborated (no Sentry IDs, or below the confidence floor)
// finding must NOT auto-file: no CreateIssue call, and the posted notice
// carries TicketBlocks (the CTA button) with digest-appropriate "spotted
// while monitoring" copy — the v1 ":crown:" spawn-announcement text this
// replaces described a tadpole being spawned, which no longer happens here.
func TestProposeFromDigest_ProposesNonCorroboratedFinding(t *testing.T) {
	db := newTestDB(t)
	tracker := &ticketflowTrackerFake{}
	ticketEngine := ticket.New(tracker, db, autoFileCfg(), nil)

	f := investigation.Findings{
		Feasible:   true,
		Title:      "Maybe a bug",
		Problem:    "p",
		RootCause:  "rc",
		Confidence: 0.5,
		Repo:       "svc",
		Reasoning:  "Not fully confident this is the root cause.",
	}
	msg := digest.Message{Channel: "C2", ThreadTS: "200.1", Text: "maybe a bug?"}

	var calls []digestPostCall
	post := func(channel, threadTS, text string, showCTA bool) (string, error) {
		calls = append(calls, digestPostCall{channel, threadTS, text, showCTA})
		return "999.2", nil
	}

	if err := proposeFromDigest(context.Background(), ticketEngine, db, post, f, msg, false /* sentryCorroborated */); err != nil {
		t.Fatalf("proposeFromDigest: %v", err)
	}

	if len(tracker.createCalls) != 0 {
		t.Errorf("expected no CreateIssue call for a non-corroborated finding, got %d", len(tracker.createCalls))
	}
	if len(calls) != 1 {
		t.Fatalf("expected exactly 1 posted notice, got %d", len(calls))
	}
	if !calls[0].showCTA {
		t.Error("expected TicketBlocks/CTA to be attached to the proposed notice")
	}
	if !strings.Contains(calls[0].text, "Spotted while monitoring") {
		t.Errorf("expected digest-appropriate copy replacing the v1 :crown: spawn announcement, got %q", calls[0].text)
	}
	if !strings.Contains(calls[0].text, "Not fully confident this is the root cause.") {
		t.Errorf("expected the finding's reasoning in the posted text, got %q", calls[0].text)
	}
}

// (c) The digest Investigate closure must resolve a repo before ever
// running the investigation agent — an unresolvable repo (no configured
// repos) returns an error, with zero agent Run calls, mirroring
// runTicketRequest's identical "could not resolve a repo" guard for the
// CTA path.
func TestInvestigateFromDigest_UnresolvableRepoReturnsError(t *testing.T) {
	resolver := config.NewResolver(nil, nil) // no repos configured at all
	mockProvider := &agent.MockProvider{RunResult: &agent.RunResult{Result: highConfidenceSentryFindings}}
	investRunner := investigation.NewRunner(mockProvider, "sonnet", "", nil, nil, nil)
	investigateSem := make(chan struct{}, 1)

	opp := digest.Opportunity{Summary: "fix it", Category: "bug", Confidence: 0.9}
	msg := digest.Message{Channel: "C3", ThreadTS: "300.1", Text: "something broke"}

	findings, err := investigateFromDigest(context.Background(), resolver, investRunner, investigateSem, nil, 600, opp, msg, nil, nil, nil)
	if err == nil {
		t.Fatal("expected an error for an unresolvable repo")
	}
	if findings != nil {
		t.Errorf("expected nil findings on error, got %+v", findings)
	}
	if len(mockProvider.RunCalls) != 0 {
		t.Errorf("expected no investigation agent Run call when the repo can't be resolved, got %d", len(mockProvider.RunCalls))
	}
}

// Review round 2 finding: a ticket_index row filed from the digest
// auto-file path previously carried no investigation backlink at all
// (proposeFromDigest hard-coded investigationID=""), unlike every
// Slack-thread-originated ticket — silently degrading
// FindInvestigationByTicket (and the upcoming MCP investigations tool) for
// the digest path. This exercises investigateFromDigest and
// proposeFromDigest together, sharing one db and thread, and asserts the
// filed ticket's investigation_id is non-empty and resolves back to the
// investigation that produced it.
func TestDigestFlow_AutoFiledTicketBacklinksInvestigation(t *testing.T) {
	db := newTestDB(t)
	tracker := &ticketflowTrackerFake{}
	ticketEngine := ticket.New(tracker, db, autoFileCfg(), nil)
	resolver := newTestResolver(t)

	mockProvider := &agent.MockProvider{RunResult: &agent.RunResult{Result: highConfidenceSentryFindings}}
	investRunner := investigation.NewRunner(mockProvider, "sonnet", "", nil, nil, nil)
	investigateSem := make(chan struct{}, 1)

	opp := digest.Opportunity{Summary: "fix refunds", Category: "bug", Confidence: 0.99, Repo: "svc"}
	msg := digest.Message{Channel: "C9", ThreadTS: "900.1", ChannelName: "errors", Text: "users report double refunds " + billing42SentryLink, BotID: "B_SENTRY"}

	// B_SENTRY is allowlisted, so investigateFromDigest must NOT clear
	// findings.SentryIssueIDs before saving the InvestigationRecord.
	findings, err := investigateFromDigest(context.Background(), resolver, investRunner, investigateSem, db, 600, opp, msg, nil, []string{"B_SENTRY"}, nil)
	if err != nil {
		t.Fatalf("investigateFromDigest: %v", err)
	}

	var calls []digestPostCall
	post := func(channel, threadTS, text string, showCTA bool) (string, error) {
		calls = append(calls, digestPostCall{channel, threadTS, text, showCTA})
		return "999.9", nil
	}

	// sentryCorroborated=true: msg.BotID is the allowlisted monitoring bot
	// that produced this report (Fix 2).
	if err := proposeFromDigest(context.Background(), ticketEngine, db, post, *findings, msg, true /* sentryCorroborated */); err != nil {
		t.Fatalf("proposeFromDigest: %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("expected exactly 1 posted notice, got %d", len(calls))
	}
	if len(tracker.createCalls) != 1 {
		t.Fatalf("expected exactly 1 CreateIssue call, got %d", len(tracker.createCalls))
	}

	entry, err := db.GetTicketIndex("sentry:BILLING-42")
	if err != nil {
		t.Fatalf("GetTicketIndex: %v", err)
	}
	if entry == nil {
		t.Fatal("expected a ticket_index row for sentry:BILLING-42, got none")
	}
	if entry.InvestigationID == "" {
		t.Fatal("expected ticket_index.investigation_id to be non-empty for a digest-filed ticket")
	}

	rec, err := db.FindInvestigationByTicket(entry.IssueID)
	if err != nil {
		t.Fatalf("FindInvestigationByTicket: %v", err)
	}
	if rec == nil {
		t.Fatal("expected FindInvestigationByTicket to resolve the investigation behind the filed ticket, got nil")
	}
	if rec.ThreadTS != msg.ThreadTS {
		t.Errorf("expected the resolved investigation's ThreadTS = %q, got %q", msg.ThreadTS, rec.ThreadTS)
	}
}

// Fix 2 defense-in-depth regression (re-review finding: "live resurrection
// gap"): a digest-batched, non-bot message that happens to reference a
// Sentry ID must not have that ID survive from investigateFromDigest's
// saved InvestigationRecord through to a later CTA click. Two layers are
// exercised end to end here: (1) investigateFromDigest must clear
// findings.SentryIssueIDs before saveInvestigationRecord when the digest
// message isn't bot-corroborated, and (2) runTicketRequest must re-apply
// the clear on a REUSED record regardless (a record could predate/bypass
// layer 1, or arrive from a differently-gated path) — this test exercises
// both by not disabling either layer, so a regression in just one would
// still be caught by the other, but the assertions target the final
// observable outcome: no sentry-keyed ticket_index row, only a thread-keyed
// one.
func TestDigestSaveThenCTAReuse_NonCorroboratedClearsSentryID(t *testing.T) {
	db := newTestDB(t)
	tracker := &ticketflowTrackerFake{}
	ticketEngine := ticket.New(tracker, db, autoFileCfg(), nil)
	resolver := newTestResolver(t)
	investigateSem := make(chan struct{}, 1)

	mockProvider := &agent.MockProvider{RunResult: &agent.RunResult{Result: highConfidenceSentryFindings}}
	investRunner := investigation.NewRunner(mockProvider, "sonnet", "", nil, nil, nil)

	opp := digest.Opportunity{Summary: "double refunds", Category: "bug", Confidence: 0.99, Repo: "svc"}
	// No BotID: a human message the digest batched, not an allowlisted-bot
	// report — even though its text pastes a Sentry-looking reference and
	// the investigation's Findings (highConfidenceSentryFindings) surfaces
	// sentry_issue_ids the same way a genuinely corroborated run would.
	digestMsg := digest.Message{Channel: "C20", ThreadTS: "2000.1", ChannelName: "eng-alerts", Text: "hey saw BILLING-42 again, users report double refunds"}

	// B_SENTRY is allowlisted, but digestMsg.BotID is empty, so this report
	// stays non-corroborated regardless.
	findings, err := investigateFromDigest(context.Background(), resolver, investRunner, investigateSem, db, 600, opp, digestMsg, nil, []string{"B_SENTRY"}, nil)
	if err != nil {
		t.Fatalf("investigateFromDigest: %v", err)
	}
	if findings.SentryIssueIDs != nil {
		t.Fatalf("expected investigateFromDigest to clear SentryIssueIDs for a non-corroborated digest message, got %+v", findings.SentryIssueIDs)
	}
	if len(mockProvider.RunCalls) != 1 {
		t.Fatalf("expected exactly 1 investigation agent Run call from investigateFromDigest, got %d", len(mockProvider.RunCalls))
	}

	// A human later clicks the CTA on the same thread; reuseRecentInvestigation
	// (inside runTicketRequest) picks up the record investigateFromDigest just
	// saved instead of running a fresh investigation.
	ctaMsg := &islack.IncomingMessage{Channel: digestMsg.Channel, Timestamp: digestMsg.ThreadTS}
	deps := flowDeps{
		stateManager:   newTestStateManager(t, db),
		tracker:        tracker,
		resolver:       resolver,
		investRunner:   investRunner,
		ticketEngine:   ticketEngine,
		investigateSem: investigateSem,
	}
	outcome := runTicketRequest(context.Background(), ctaMsg, nil, deps, nil, "eng-alerts", ctaMsg.ThreadTS(), ticket.SourceCTA, false /* sentryCorroborated */)
	if outcome.Err != nil {
		t.Fatalf("unexpected error filing via CTA: %v", outcome.Err)
	}
	if len(mockProvider.RunCalls) != 1 {
		t.Errorf("expected the CTA click to reuse the saved investigation (no second Run call), got %d total", len(mockProvider.RunCalls))
	}

	if entry, err := db.GetTicketIndex("sentry:BILLING-42"); err != nil {
		t.Fatalf("GetTicketIndex: %v", err)
	} else if entry != nil {
		t.Errorf("expected no ticket_index row keyed by the unverified sentry ID, got %+v", entry)
	}

	threadKey := "thread:" + ctaMsg.Channel + ":" + ctaMsg.ThreadTS()
	entry, err := db.GetTicketIndex(threadKey)
	if err != nil {
		t.Fatalf("GetTicketIndex: %v", err)
	}
	if entry == nil {
		t.Fatalf("expected a ticket_index row keyed by thread %q, got none", threadKey)
	}
}

// Inverse of the above: an allowlisted-bot-sourced digest message's Sentry
// ID DOES survive into the saved record (layer 1 keeps it), and DOES drive
// a sentry-keyed ticket when later filed via a corroborated CTA request
// (layer 2 doesn't strip what's genuinely corroborated).
func TestDigestSaveThenCTAReuse_CorroboratedKeepsSentryID(t *testing.T) {
	db := newTestDB(t)
	tracker := &ticketflowTrackerFake{}
	ticketEngine := ticket.New(tracker, db, autoFileCfg(), nil)
	resolver := newTestResolver(t)
	investigateSem := make(chan struct{}, 1)

	mockProvider := &agent.MockProvider{RunResult: &agent.RunResult{Result: highConfidenceSentryFindings}}
	investRunner := investigation.NewRunner(mockProvider, "sonnet", "", nil, nil, nil)

	opp := digest.Opportunity{Summary: "double refunds", Category: "bug", Confidence: 0.99, Repo: "svc"}
	digestMsg := digest.Message{Channel: "C21", ThreadTS: "2100.1", ChannelName: "eng-alerts", Text: "double refunds " + billing42SentryLink, BotID: "B_SENTRY"}

	findings, err := investigateFromDigest(context.Background(), resolver, investRunner, investigateSem, db, 600, opp, digestMsg, nil, []string{"B_SENTRY"}, nil)
	if err != nil {
		t.Fatalf("investigateFromDigest: %v", err)
	}
	if len(findings.SentryIssueIDs) == 0 {
		t.Fatal("expected investigateFromDigest to keep SentryIssueIDs for an allowlisted-bot-sourced message")
	}

	// ctaMsg.SentryRefs mirrors what a real button click would carry: the
	// button path's FetchMessage (internal/slack/interactive.go) re-extracts
	// SentryRefs from the fetched anchor message's own text, so the CURRENT
	// request's trusted refs are populated here too, not left empty — an
	// empty SentryRefs would (correctly, per Fix 2's ref-scoping) intersect
	// down to nothing regardless of corroboration.
	ctaMsg := &islack.IncomingMessage{Channel: digestMsg.Channel, Timestamp: digestMsg.ThreadTS, IsBot: true, BotID: "B_SENTRY", SentryRefs: []string{"BILLING-42"}}
	deps := flowDeps{
		stateManager:   newTestStateManager(t, db),
		tracker:        tracker,
		resolver:       resolver,
		investRunner:   investRunner,
		ticketEngine:   ticketEngine,
		investigateSem: investigateSem,
	}
	outcome := runTicketRequest(context.Background(), ctaMsg, nil, deps, nil, "eng-alerts", ctaMsg.ThreadTS(), ticket.SourceCTA, true /* sentryCorroborated */)
	if outcome.Err != nil {
		t.Fatalf("unexpected error filing via CTA: %v", outcome.Err)
	}

	entry, err := db.GetTicketIndex("sentry:BILLING-42")
	if err != nil {
		t.Fatalf("GetTicketIndex: %v", err)
	}
	if entry == nil {
		t.Fatal("expected a ticket_index row keyed sentry:BILLING-42 for a corroborated report, got none")
	}
}

// Fix 2 (security, follow-up): ref-scoping. Before this fix,
// enforceCorroboration kept f.SentryIssueIDs verbatim whenever corroborated
// was true — but SentryIssueIDs is model output influenced by the WHOLE
// thread, including any human-pasted text, not just the corroborating bot
// message. A thread rooted by an allowlisted monitoring bot's message (which
// only ever mentions BILLING-99) could still have a human reply paste an
// unrelated "BILLING-42", and the model might surface BILLING-42 in its
// findings — that must not steer ticket identity onto BILLING-42 merely
// because the THREAD as a whole is bot-corroborated. This exercises case (a)
// from the review: the model-emitted ID is NOT among the refs extracted from
// the corroborating message itself, so it must be dropped entirely and
// ExternalKey must fall back to the thread key.
func TestRunTriggeredInvestigation_ModelEmittedSentryIDNotInBotMessageDropsIt(t *testing.T) {
	db, stateManager, tracker, _, deps := setupTriggeredTest(t, highConfidenceSentryFindings, autoFileCfg())

	// The bot's own message only ever mentioned BILLING-99 — msg.SentryRefs
	// is the trusted set. The mock investigation (highConfidenceSentryFindings)
	// emits BILLING-42 instead, simulating a model surfacing a DIFFERENT
	// Sentry ID than the one the corroborating bot message actually carried
	// (e.g. inferred from human-pasted text elsewhere in the thread).
	msg := &islack.IncomingMessage{Channel: "C30", Timestamp: "3000.1", SentryRefs: []string{"BILLING-99"}, Text: "users report double refunds", IsBot: true, BotID: "B_SENTRY"}
	result := &triage.Result{Category: "bug", Confidence: 0.9, Summary: "double refunds", Actionable: true}

	if !stateManager.Claim(msg.ThreadTS()) {
		t.Fatal("expected claim to succeed on a fresh thread")
	}

	outcome := runTriggeredInvestigation(context.Background(), msg, result, "eng-alerts", msg.ThreadTS(),
		deps, nil, true /* sentryCorroborated */)

	// With SentryIssueIDs dropped entirely, ticketEngine.Decide's auto-file
	// gate (which requires a non-blank Sentry ID) no longer clears — this
	// falls back to a human-gated propose, not a silent auto-file, which is
	// itself part of what ref-scoping is meant to enforce: an unverified ID
	// must not be able to buy its way into auto-file just because the THREAD
	// happens to be bot-corroborated.
	if outcome.Kind != outcomeProposed {
		t.Fatalf("expected outcomeProposed once the untrusted sentry ID is dropped, got %v (reply: %q)", outcome.Kind, outcome.ReplyText)
	}
	if outcome.Findings == nil || len(outcome.Findings.SentryIssueIDs) != 0 {
		t.Errorf("expected the model-emitted BILLING-42 to be dropped (not in trusted refs), got %+v", outcome.Findings)
	}
	if len(tracker.createCalls) != 0 {
		t.Errorf("expected no CreateIssue call once auto-file's sentry-ID gate no longer clears, got %d", len(tracker.createCalls))
	}

	// ExternalKey would have fallen back to the thread key had this been
	// filed at all — confirmed here as a negative: no ticket_index row of any
	// kind exists yet, sentry- or thread-keyed, since nothing was filed.
	if entry, err := db.GetTicketIndex("sentry:BILLING-42"); err != nil {
		t.Fatalf("GetTicketIndex: %v", err)
	} else if entry != nil {
		t.Errorf("expected no ticket_index row keyed by the untrusted sentry ID, got %+v", entry)
	}
	threadKey := "thread:" + msg.Channel + ":" + msg.ThreadTS()
	if entry, err := db.GetTicketIndex(threadKey); err != nil {
		t.Fatalf("GetTicketIndex: %v", err)
	} else if entry != nil {
		t.Errorf("expected no ticket_index row at all (propose path doesn't file), got %+v", entry)
	}
}

// Fix 2 (security, follow-up), case (b): the corroborating bot message's own
// text only carries ONE of the two Sentry IDs the model emitted — only that
// one may survive enforceCorroboration's intersection, not both.
func TestRunTriggeredInvestigation_ModelEmittedExtraSentryIDIntersectedOut(t *testing.T) {
	db, stateManager, tracker, _, deps := setupTriggeredTest(t, twoSentryIDsFindings, autoFileCfg())

	// The bot message itself only mentions BILLING-42 (msg.SentryRefs); the
	// model's findings (twoSentryIDsFindings) additionally emit BILLING-43.
	msg := &islack.IncomingMessage{Channel: "C31", Timestamp: "3100.1", SentryRefs: []string{"BILLING-42"}, Text: "users report double refunds", IsBot: true, BotID: "B_SENTRY"}
	result := &triage.Result{Category: "bug", Confidence: 0.9, Summary: "double refunds", Actionable: true}

	if !stateManager.Claim(msg.ThreadTS()) {
		t.Fatal("expected claim to succeed on a fresh thread")
	}

	outcome := runTriggeredInvestigation(context.Background(), msg, result, "eng-alerts", msg.ThreadTS(),
		deps, nil, true /* sentryCorroborated */)

	if outcome.Kind != outcomeFiled {
		t.Fatalf("expected outcomeFiled, got %v (reply: %q)", outcome.Kind, outcome.ReplyText)
	}
	if outcome.Findings == nil || len(outcome.Findings.SentryIssueIDs) != 1 || outcome.Findings.SentryIssueIDs[0] != "BILLING-42" {
		t.Errorf("expected only BILLING-42 to survive the intersection, got %+v", outcome.Findings)
	}

	if entry, err := db.GetTicketIndex("sentry:BILLING-43"); err != nil {
		t.Fatalf("GetTicketIndex: %v", err)
	} else if entry != nil {
		t.Errorf("expected no ticket_index row keyed by the untrusted extra sentry ID BILLING-43, got %+v", entry)
	}

	entry, err := db.GetTicketIndex("sentry:BILLING-42")
	if err != nil {
		t.Fatalf("GetTicketIndex: %v", err)
	}
	if entry == nil {
		t.Fatal("expected a ticket_index row keyed by the one trusted sentry ID BILLING-42, got none")
	}
	if len(tracker.createCalls) != 1 {
		t.Fatalf("expected exactly 1 CreateIssue call, got %d", len(tracker.createCalls))
	}
}

// Fix 2 (security, follow-up), case (c): a non-corroborated report (no
// allowlisted bot involved at all) must still clear SentryIssueIDs entirely,
// regardless of trustedRefs — this is the pre-existing behavior
// (enforceCorroboration's corroborated==false branch), asserted directly
// here for completeness alongside the new ref-scoping cases above. Even
// though msg.SentryRefs here matches the model's emitted ID exactly, an
// unauthenticated/non-bot source must still yield nothing.
func TestRunTriggeredInvestigation_NonCorroboratedClearsSentryIDsEvenIfRefsMatch(t *testing.T) {
	db, stateManager, tracker, _, deps := setupTriggeredTest(t, highConfidenceSentryFindings, autoFileCfg())

	msg := &islack.IncomingMessage{Channel: "C32", Timestamp: "3200.1", SentryRefs: []string{"BILLING-42"}, Text: "users report double refunds"}
	result := &triage.Result{Category: "bug", Confidence: 0.9, Summary: "double refunds", Actionable: true}

	if !stateManager.Claim(msg.ThreadTS()) {
		t.Fatal("expected claim to succeed on a fresh thread")
	}

	outcome := runTriggeredInvestigation(context.Background(), msg, result, "eng-alerts", msg.ThreadTS(),
		deps, nil, false /* sentryCorroborated */)

	if outcome.Kind != outcomeProposed {
		t.Fatalf("expected outcomeProposed for a non-corroborated report, got %v (reply: %q)", outcome.Kind, outcome.ReplyText)
	}
	if outcome.Findings == nil || len(outcome.Findings.SentryIssueIDs) != 0 {
		t.Errorf("expected SentryIssueIDs cleared entirely for a non-corroborated report, got %+v", outcome.Findings)
	}
	if len(tracker.createCalls) != 0 {
		t.Errorf("expected no CreateIssue call for a non-corroborated finding, got %d", len(tracker.createCalls))
	}
	if entry, err := db.GetTicketIndex("sentry:BILLING-42"); err != nil {
		t.Fatalf("GetTicketIndex: %v", err)
	} else if entry != nil {
		t.Errorf("expected no ticket_index row keyed by sentry ID for a non-corroborated report, got %+v", entry)
	}
}

// Fix 2 (security, follow-up), case (d): the reuse path. A saved investigation
// record can carry SentryIssueIDs that were never scoped to any particular
// request's trusted refs (e.g. saved before this fix, or by a differently-
// gated path) — runTicketRequest's unconditional re-apply of
// enforceCorroboration on reuse must intersect against the CURRENT request's
// own trustedRefs (msg.SentryRefs), not just check the corroborated flag.
// Here the saved record carries two IDs; the current CTA request's message
// only corroborates one of them.
func TestRunTicketRequest_ReuseIntersectsAgainstCurrentRequestTrustedRefs(t *testing.T) {
	db, _, tracker, mockProvider, deps := setupTriggeredTest(t, "", autoFileCfg())

	findings := &investigation.Findings{
		Feasible: true, Title: "Refund export double-counts partial refunds", Problem: "p", RootCause: "rc",
		Confidence: 0.92, Repo: "svc", Reasoning: "root cause found via sentry",
		SentryIssueIDs: []string{"BILLING-42", "BILLING-99"}, // saved un-scoped, predating/bypassing this fix
	}
	msg := &islack.IncomingMessage{Channel: "C33", Timestamp: "3300.1", Text: "please file a ticket for this", SentryRefs: []string{"BILLING-42"}, IsBot: true, BotID: "B_SENTRY"}
	saveInvestigationRecord(db, "invest-test-reuse-1", msg.ThreadTS(), msg.Channel, findings)

	outcome := runTicketRequest(context.Background(), msg, nil, deps, nil, "eng-alerts", msg.ThreadTS(), ticket.SourceCTA, true /* sentryCorroborated */)

	if outcome.Err != nil {
		t.Fatalf("unexpected error: %v", outcome.Err)
	}
	if len(tracker.createCalls) != 1 {
		t.Fatalf("expected exactly 1 CreateIssue call, got %d", len(tracker.createCalls))
	}
	// The saved (reused) finding was used directly — no fresh investigation.
	if len(mockProvider.RunCalls) != 0 {
		t.Errorf("expected no investigation agent Run call when reusing a saved finding, got %d", len(mockProvider.RunCalls))
	}

	if entry, err := db.GetTicketIndex("sentry:BILLING-99"); err != nil {
		t.Fatalf("GetTicketIndex: %v", err)
	} else if entry != nil {
		t.Errorf("expected no ticket_index row keyed by BILLING-99 (not in the current request's trusted refs), got %+v", entry)
	}

	entry, err := db.GetTicketIndex("sentry:BILLING-42")
	if err != nil {
		t.Fatalf("GetTicketIndex: %v", err)
	}
	if entry == nil {
		t.Fatal("expected a ticket_index row keyed by BILLING-42 (the current request's trusted ref), got none")
	}
}

func TestIsExplicitTicketRequest(t *testing.T) {
	yes := []string{
		"<@U0AGUL34M17> add a ticket to biome project, the usage card is broken",
		"create a linear issue in the Biome project for this",
		"please make a ticket for the export bug",
		"can you file an issue under the ANA team",
		"open a ticket about the flaky login",
		"Add tickets for both of these",
	}
	no := []string{
		"what version are you",
		"I added a ticket yesterday for this",
		"he created a fix and shipped it",
		"the issue is that the cache is stale",
		"this ticket is already in progress",
		"the file an engineer touched last is gone",
	}
	for _, s := range yes {
		if !isExplicitTicketRequest(s) {
			t.Errorf("isExplicitTicketRequest(%q) = false, want true", s)
		}
	}
	for _, s := range no {
		if isExplicitTicketRequest(s) {
			t.Errorf("isExplicitTicketRequest(%q) = true, want false", s)
		}
	}
}

// Critical fix (C2): an @toad mention or keyword trigger on a BOT message
// whose text happens to match the explicit ticket-request phrasing (e.g.
// bot boilerplate like "...create an issue to track...") must never force
// SourceEscalation — only an explicit HUMAN request is the filing sign-off
// the backstop assumes. Human-authored text with the same phrasing must
// still force escalate when triage's own flag missed it (e.g. a timeout).
func TestShouldForceEscalateForTicketRequest(t *testing.T) {
	humanMsg := &islack.IncomingMessage{Text: "please open a ticket for this bug", IsBot: false}
	if !shouldForceEscalateForTicketRequest(humanMsg, false) {
		t.Error("expected a human explicit ticket request with escalate=false to force escalate")
	}

	botMsg := &islack.IncomingMessage{Text: "please open a ticket for this bug", IsBot: true, BotID: "B_SOME_BOT"}
	if shouldForceEscalateForTicketRequest(botMsg, false) {
		t.Error("expected a bot-authored message to NEVER force escalate via the phrase backstop, even with matching phrasing")
	}

	// Bot messages whose BotID isn't set (e.g. some construction paths) but
	// IsBot is true must still be excluded — the guard is on IsBot, not BotID.
	botMsgNoID := &islack.IncomingMessage{Text: "create an issue to track this", IsBot: true}
	if shouldForceEscalateForTicketRequest(botMsgNoID, false) {
		t.Error("expected IsBot alone (regardless of BotID) to suppress the backstop")
	}

	// Already-true escalate must not matter either way — the function is only
	// meaningful when escalate is currently false, but a bot message should
	// still report false regardless of the escalate argument's value, since
	// the caller only calls this when !result.Escalate anyway; this just
	// confirms the bot guard is unconditional.
	if shouldForceEscalateForTicketRequest(botMsg, true) {
		t.Error("expected bot-authored messages to never force escalate regardless of the escalate argument")
	}

	humanNoMatch := &islack.IncomingMessage{Text: "just chatting about tickets in general", IsBot: false}
	if shouldForceEscalateForTicketRequest(humanNoMatch, false) {
		t.Error("expected non-matching human text not to force escalate")
	}
}

// Critical fix (C3): a triage failure for an allowlisted-bot message must
// not be an automatic silent drop when the message carries Sentry refs —
// those are external corroboration that this is a real signal. runBotIntake
// retries Classify once (both calls fail here, via a MockProvider configured
// with RunErr), then proceeds with a synthetic triage result instead of
// dropping. The synthetic result's confidence (0.55) clears runBotIntake's
// own 0.5 gate, so the flow proceeds into the same investigate-and-file path
// as a normal actionable bug — this test's investigation agent (a separate
// MockProvider, via setupTriggeredTest) returns a high-confidence finding
// that auto-files.
func TestRunBotIntake_TriageFailsTwiceWithSentryRefsProceedsToInvestigation(t *testing.T) {
	_, _, tracker, mockProvider, deps := setupTriggeredTest(t, highConfidenceSentryFindings, autoFileCfg())

	triageProvider := &agent.MockProvider{RunErr: errors.New("triage model unavailable")}
	triageEngine := triage.New(triageProvider, "haiku", nil)

	msg := &islack.IncomingMessage{
		Channel: "C16", Timestamp: "1600.1", Text: "users report double refunds",
		IsBot: true, BotID: "B_SENTRY", SentryRefs: []string{"BILLING-42"},
	}

	outcome := runBotIntake(context.Background(), msg, triageEngine, "eng-alerts", deps, nil, true /* sentryCorroborated */)

	if len(triageProvider.RunCalls) != 2 {
		t.Fatalf("expected triage to be retried exactly once (2 total calls), got %d", len(triageProvider.RunCalls))
	}
	if outcome == nil {
		t.Fatal("expected a non-nil outcome — a Sentry-corroborated message must fail toward investigation, not drop")
	}
	if outcome.Kind != outcomeFiled {
		t.Fatalf("expected outcomeFiled from the synthetic-result investigation path, got %v (reply: %q)", outcome.Kind, outcome.ReplyText)
	}
	if len(mockProvider.RunCalls) != 1 {
		t.Errorf("expected exactly 1 investigation agent Run call, got %d", len(mockProvider.RunCalls))
	}
	if len(tracker.createCalls) != 1 {
		t.Errorf("expected exactly 1 CreateIssue call, got %d", len(tracker.createCalls))
	}
}

// Critical fix (C3), the other half: a triage failure (twice) for an
// allowlisted-bot message with NO Sentry refs still drops — there's no
// external corroboration to fail toward investigating on. This must not
// crash and must not run the investigation agent.
func TestRunBotIntake_TriageFailsTwiceNoSentryRefsDrops(t *testing.T) {
	_, _, tracker, mockProvider, deps := setupTriggeredTest(t, highConfidenceSentryFindings, autoFileCfg())

	triageProvider := &agent.MockProvider{RunErr: errors.New("triage model unavailable")}
	triageEngine := triage.New(triageProvider, "haiku", nil)

	msg := &islack.IncomingMessage{
		Channel: "C17", Timestamp: "1700.1", Text: "some bot message with no sentry refs",
		IsBot: true, BotID: "B_SENTRY",
	}

	outcome := runBotIntake(context.Background(), msg, triageEngine, "eng-alerts", deps, nil, true /* sentryCorroborated */)

	if len(triageProvider.RunCalls) != 2 {
		t.Fatalf("expected triage to be retried exactly once (2 total calls), got %d", len(triageProvider.RunCalls))
	}
	if outcome != nil {
		t.Fatalf("expected nil outcome (dropped) when triage fails twice with no Sentry refs, got %+v", outcome)
	}
	if len(mockProvider.RunCalls) != 0 {
		t.Errorf("expected no investigation agent Run call when the message is dropped, got %d", len(mockProvider.RunCalls))
	}
	if len(tracker.createCalls) != 0 {
		t.Errorf("expected no CreateIssue call when the message is dropped, got %d", len(tracker.createCalls))
	}
}

// --- mapLinearAssignees / applyLinearAssigneeMapping (pure mapping helper) ---
//
// Both functions do ONLY requester substitution now — deciding whether a
// resolved name becomes the issue's assignee or its native Linear delegate
// (human vs. app/agent user, e.g. Biome) is issuetracker.LinearTracker.
// CreateIssue's job, exercised directly in
// internal/issuetracker/linear_test.go (TestCreateIssue_HumanAndAgentBothSet
// etc.) — a Linear concept this package deliberately doesn't reimplement.

func TestMapLinearAssignees_RequesterSubstitution(t *testing.T) {
	got := mapLinearAssignees([]string{"requester"}, "alice@example.com")
	want := []string{"alice@example.com"}
	if len(got) != len(want) || got[0] != want[0] {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestMapLinearAssignees_RequesterWithNoIdentityDrops(t *testing.T) {
	got := mapLinearAssignees([]string{"requester"}, "")
	if len(got) != 0 {
		t.Errorf("got %v, want empty when requester identity is unavailable", got)
	}
}

// TestMapLinearAssignees_OrderPreservedNonRequesterNamesPassThrough mirrors
// the live incident this feature exists for: "assign to me and biome" —
// "requester" substitutes to the reporter's identity, "biome" passes through
// verbatim (CreateIssue resolves it to Biome's Linear user and routes it to
// delegateId since it's an app/agent user), and order is preserved so
// CreateIssue's first-human/first-agent routing sees them in request order.
func TestMapLinearAssignees_OrderPreservedNonRequesterNamesPassThrough(t *testing.T) {
	got := mapLinearAssignees([]string{"requester", "biome"}, "alice@example.com")
	want := []string{"alice@example.com", "biome"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i, w := range want {
		if got[i] != w {
			t.Errorf("got[%d] = %q, want %q", i, got[i], w)
		}
	}
}

func TestMapLinearAssignees_BlankAndWhitespaceEntriesDropped(t *testing.T) {
	got := mapLinearAssignees([]string{"", "  ", "dejan"}, "")
	want := []string{"dejan"}
	if len(got) != len(want) || got[0] != want[0] {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestMapLinearAssignees_EmptyInputIsNoop(t *testing.T) {
	got := mapLinearAssignees(nil, "alice@example.com")
	if len(got) != 0 {
		t.Errorf("got %v, want empty for no requested names", got)
	}
}

func TestApplyLinearAssigneeMapping_SetsResolvedField(t *testing.T) {
	f := &investigation.Findings{LinearAssignees: []string{"requester", "biome"}}
	applyLinearAssigneeMapping(f, "U123",
		func(userID string) string {
			if userID != "U123" {
				t.Errorf("resolveIdentity called with %q, want U123", userID)
			}
			return "alice@example.com"
		})
	want := []string{"alice@example.com", "biome"}
	if len(f.LinearResolvedAssignees) != len(want) {
		t.Fatalf("LinearResolvedAssignees = %v, want %v", f.LinearResolvedAssignees, want)
	}
	for i, w := range want {
		if f.LinearResolvedAssignees[i] != w {
			t.Errorf("LinearResolvedAssignees[%d] = %q, want %q", i, f.LinearResolvedAssignees[i], w)
		}
	}
}

func TestApplyLinearAssigneeMapping_NoRequestedAssigneesIsNoop(t *testing.T) {
	f := &investigation.Findings{}
	applyLinearAssigneeMapping(f, "U123",
		func(string) string {
			t.Fatal("resolveIdentity must not be called when LinearAssignees is empty")
			return ""
		})
	if len(f.LinearResolvedAssignees) != 0 {
		t.Errorf("expected no resolved field set, got %v", f.LinearResolvedAssignees)
	}
}

func TestApplyLinearAssigneeMapping_NilResolverDropsRequester(t *testing.T) {
	f := &investigation.Findings{LinearAssignees: []string{"requester"}}
	applyLinearAssigneeMapping(f, "", nil) // digest paths: no requester ID, no resolver
	if len(f.LinearResolvedAssignees) != 0 {
		t.Errorf("LinearResolvedAssignees = %v, want empty when there's no requester to resolve", f.LinearResolvedAssignees)
	}
}

// --- composeFiledReply's assignee/delegation reply suffix ---

func TestComposeFiledReply_AssignedSuffix(t *testing.T) {
	findings := investigation.Findings{Title: "t", Reasoning: "r"}
	fileResult := &ticket.FileResult{Ref: &issuetracker.IssueRef{ID: "TOAD-1", URL: "https://linear.app/toad/issue/TOAD-1", AssignedTo: "alice@example.com"}}

	got := composeFiledReply(findings, fileResult)
	if !strings.Contains(got, `assigned to alice@example.com`) {
		t.Errorf("expected reply to mention the assignee, got %q", got)
	}
}

func TestComposeFiledReply_DelegatedSuffix(t *testing.T) {
	findings := investigation.Findings{Title: "t", Reasoning: "r"}
	fileResult := &ticket.FileResult{Ref: &issuetracker.IssueRef{ID: "TOAD-1", URL: "https://linear.app/toad/issue/TOAD-1", DelegatedTo: "biome"}}

	got := composeFiledReply(findings, fileResult)
	if !strings.Contains(got, `delegated to biome`) {
		t.Errorf("expected reply to mention the delegate, got %q", got)
	}
}

func TestComposeFiledReply_UnresolvedNameSaysSo(t *testing.T) {
	findings := investigation.Findings{Title: "t", Reasoning: "r"}
	fileResult := &ticket.FileResult{Ref: &issuetracker.IssueRef{ID: "TOAD-1", URL: "https://linear.app/toad/issue/TOAD-1", UnresolvedAssignees: []string{"nobody"}}}

	got := composeFiledReply(findings, fileResult)
	if !strings.Contains(got, `couldn't resolve "nobody"`) {
		t.Errorf("expected reply to say the name couldn't be resolved, got %q", got)
	}
	if strings.Contains(got, "assigned to nobody") {
		t.Errorf("must not claim an assignment that didn't happen, got %q", got)
	}
}

func TestComposeFiledReply_NoAssigneeSuffixWhenAlreadyExisted(t *testing.T) {
	// A re-observed (AlreadyExisted) ticket never actually applies an
	// assignee/delegate — reobserve only posts a comment — so even if the
	// filed IssueRef somehow carried AssignedTo (it won't, in practice,
	// since reobserve never calls CreateIssue), the reply must not claim an
	// assignment that never happened.
	findings := investigation.Findings{Title: "t", Reasoning: "r"}
	fileResult := &ticket.FileResult{
		Ref:            &issuetracker.IssueRef{ID: "TOAD-1", URL: "https://linear.app/toad/issue/TOAD-1", AssignedTo: "alice@example.com"},
		AlreadyExisted: true,
	}

	got := composeFiledReply(findings, fileResult)
	if strings.Contains(got, "assigned to") {
		t.Errorf("must not mention assignment for an already-existing ticket, got %q", got)
	}
}

// --- end-to-end: runTriggeredInvestigation applies the requester mapping ---

// requesterAssigneeFindings is highConfidenceSentryFindings with the model
// asking to assign the ticket to "requester" and delegate to "biome" — the
// exact live-incident shape ("assign to me and biome").
const requesterAssigneeFindings = `{"feasible":true,"title":"Add user changes to audit logs","problem":"p","root_cause":"rc","evidence":[],"scope":["s"],"non_goals":[],"acceptance_criteria":["ac"],"confidence":0.92,"repo":"svc","sentry_issue_ids":["BILLING-42"],"issue_id":"","linear_assignees":["requester","biome"],"files_found":[],"reasoning":"Found the root cause via Sentry stack trace."}`

func TestRunTriggeredInvestigation_AppliesRequesterAssigneeAndDelegate(t *testing.T) {
	db, stateManager, tracker, _, deps := setupTriggeredTest(t, requesterAssigneeFindings, autoFileCfg())
	deps.resolveRequesterIdentity = func(userID string) string {
		if userID != "U_REPORTER" {
			t.Errorf("resolveRequesterIdentity called with %q, want U_REPORTER", userID)
		}
		return "alice@example.com"
	}

	msg := &islack.IncomingMessage{
		Channel: "C1", Timestamp: "100.1", User: "U_REPORTER",
		SentryRefs: []string{"BILLING-42"}, Text: "users report double refunds, assign to me and biome",
		IsBot: true, BotID: "B_SENTRY",
	}
	result := &triage.Result{Category: "bug", Confidence: 0.9, Summary: "double refunds", Actionable: true}

	if !stateManager.Claim(msg.ThreadTS()) {
		t.Fatal("expected claim to succeed on a fresh thread")
	}

	outcome := runTriggeredInvestigation(context.Background(), msg, result, "eng-alerts", msg.ThreadTS(),
		deps, nil, true /* sentryCorroborated */)

	if outcome.Kind != outcomeFiled {
		t.Fatalf("expected outcomeFiled, got %v (reply: %q)", outcome.Kind, outcome.ReplyText)
	}
	if len(tracker.createCalls) != 1 {
		t.Fatalf("expected exactly 1 CreateIssue call, got %d", len(tracker.createCalls))
	}
	created := tracker.createCalls[0]
	want := []string{"alice@example.com", "biome"}
	if len(created.Assignees) != len(want) {
		t.Fatalf("Assignees = %v, want %v", created.Assignees, want)
	}
	for i, w := range want {
		if created.Assignees[i] != w {
			t.Errorf("Assignees[%d] = %q, want %q", i, created.Assignees[i], w)
		}
	}
	// ticketflowTrackerFake.CreateIssue simulates human-vs-agent routing
	// (see its doc comment) well enough to prove the reply text is wired up
	// end to end; the real routing decision is tested directly against
	// LinearTracker in internal/issuetracker/linear_test.go.
	if !strings.Contains(outcome.ReplyText, "assigned to alice@example.com") {
		t.Errorf("expected reply to mention the assignee, got %q", outcome.ReplyText)
	}
	if !strings.Contains(outcome.ReplyText, "delegated to biome") {
		t.Errorf("expected reply to mention the delegation, got %q", outcome.ReplyText)
	}

	entry, err := db.GetTicketIndex("sentry:BILLING-42")
	if err != nil {
		t.Fatalf("GetTicketIndex: %v", err)
	}
	if entry == nil {
		t.Fatal("expected a ticket_index row, got none")
	}
}

func TestDigestThreadTS_FallbackToOwnTimestamp(t *testing.T) {
	if got := digestThreadTS(digest.Message{ThreadTS: "111.1", Timestamp: "222.2"}); got != "111.1" {
		t.Errorf("existing thread: got %q, want the original ThreadTS", got)
	}
	if got := digestThreadTS(digest.Message{ThreadTS: "", Timestamp: "222.2"}); got != "222.2" {
		t.Errorf("top-level message: got %q, want its own Timestamp as thread anchor", got)
	}
}

// PLF-3717 regression: a digest reply for a fresh TOP-LEVEL alert (empty
// ThreadTS) must post into the alert's own thread (thread_ts = the alert's
// Timestamp) — an empty thread_ts makes Slack create a new top-level
// message — and the ticket-index external key must anchor on that same
// timestamp, not collapse onto the degenerate "thread:<channel>:" key every
// other top-level alert in the channel would share.
func TestProposeFromDigest_TopLevelAlertAnchorsOwnThread(t *testing.T) {
	db := newTestDB(t)
	tracker := &ticketflowTrackerFake{}
	ticketEngine := ticket.New(tracker, db, autoFileCfg(), nil)

	f := investigation.Findings{
		Feasible:   true,
		Title:      "Top-level alert bug",
		Problem:    "p",
		RootCause:  "rc",
		Confidence: 0.5,
		Repo:       "svc",
		Reasoning:  "reasoning",
	}
	msg := digest.Message{Channel: "C3", ThreadTS: "", Timestamp: "300.7", Text: "an alert"}

	var calls []digestPostCall
	post := func(channel, threadTS, text string, showCTA bool) (string, error) {
		calls = append(calls, digestPostCall{channel, threadTS, text, showCTA})
		return "999.3", nil
	}

	if err := proposeFromDigest(context.Background(), ticketEngine, db, post, f, msg, false); err != nil {
		t.Fatalf("proposeFromDigest: %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("expected exactly 1 posted notice, got %d", len(calls))
	}
	if calls[0].threadTS != "300.7" {
		t.Errorf("posted thread_ts = %q, want the alert's own Timestamp %q", calls[0].threadTS, "300.7")
	}
}

func TestProposeFromDigest_ExistingThreadTSUnchanged(t *testing.T) {
	db := newTestDB(t)
	tracker := &ticketflowTrackerFake{}
	ticketEngine := ticket.New(tracker, db, autoFileCfg(), nil)

	f := investigation.Findings{Feasible: true, Title: "t", Problem: "p", RootCause: "rc", Confidence: 0.5, Repo: "svc", Reasoning: "r"}
	msg := digest.Message{Channel: "C4", ThreadTS: "400.1", Timestamp: "400.9", Text: "reply in thread"}

	var calls []digestPostCall
	post := func(channel, threadTS, text string, showCTA bool) (string, error) {
		calls = append(calls, digestPostCall{channel, threadTS, text, showCTA})
		return "999.4", nil
	}

	if err := proposeFromDigest(context.Background(), ticketEngine, db, post, f, msg, false); err != nil {
		t.Fatalf("proposeFromDigest: %v", err)
	}
	if len(calls) != 1 || calls[0].threadTS != "400.1" {
		t.Fatalf("expected reply anchored on existing ThreadTS 400.1, got %+v", calls)
	}
}

func TestEnforceExplicitDestinations(t *testing.T) {
	f := investigation.Findings{
		LinearTeam:      "Integrations team",
		LinearProject:   "Biome",
		LinearAssignees: []string{"requester", "dejan", "biome"},
	}
	// Request names the Biome project and dejan, but never the team; the
	// model's inferred team must drop, everything explicitly named stays,
	// and "requester" always survives (cmd-substituted, never model-invented).
	enforceExplicitDestinations(&f, "create a ticket in the biome project and assign to me and Dejan")
	if f.LinearTeam != "" {
		t.Errorf("inferred team survived: %q", f.LinearTeam)
	}
	if f.LinearProject != "Biome" {
		t.Errorf("explicitly named project dropped: %q", f.LinearProject)
	}
	want := []string{"requester", "dejan", "biome"}
	if len(f.LinearAssignees) != 3 || f.LinearAssignees[0] != want[0] || f.LinearAssignees[1] != want[1] || f.LinearAssignees[2] != want[2] {
		t.Errorf("assignees = %v, want %v", f.LinearAssignees, want)
	}

	f2 := investigation.Findings{LinearTeam: "Growth Platform", LinearAssignees: []string{"alice"}}
	enforceExplicitDestinations(&f2, "jobs stuck in queued state for >1hr")
	if f2.LinearTeam != "" || len(f2.LinearAssignees) != 0 {
		t.Errorf("monitor-alert text must clear all inferred destinations, got team=%q assignees=%v", f2.LinearTeam, f2.LinearAssignees)
	}
}

func TestIssueReferencedByHumans(t *testing.T) {
	// A real LinearTracker (no credentials — ExtractAllIssueRefs is pure
	// regex and needs none) so the table exercises the actual extraction
	// logic, not a hand-rolled stand-in for it.
	real := issuetracker.NewLinearTracker(config.IssueTrackerConfig{})

	cases := []struct {
		name    string
		tracker issuetracker.Tracker
		texts   []string
		issue   string
		want    bool
	}{
		{
			name:    "issue named in the triggering message",
			tracker: real,
			texts:   []string{"can you update PLF-3125 with a summary?"},
			issue:   "PLF-3125",
			want:    true,
		},
		{
			name:    "issue named only in thread context",
			tracker: real,
			texts:   []string{"seems related", "we filed https://linear.app/acme/issue/PLF-42/some-slug earlier"},
			issue:   "PLF-42",
			want:    true,
		},
		{
			name:    "issue case-insensitive match",
			tracker: real,
			texts:   []string{"see PLF-99 for context"},
			issue:   "plf-99",
			want:    true,
		},
		{
			name:    "issue nobody referenced is rejected",
			tracker: real,
			texts:   []string{"can you update PLF-3125 with a summary?"},
			issue:   "PLF-9999",
			want:    false,
		},
		{
			name:    "no texts at all",
			tracker: real,
			texts:   nil,
			issue:   "PLF-1",
			want:    false,
		},
		{
			name:    "empty issue never matches",
			tracker: real,
			texts:   []string{"PLF-1 is broken"},
			issue:   "",
			want:    false,
		},
		{
			name:    "nil tracker never matches",
			tracker: nil,
			texts:   []string{"PLF-1 is broken"},
			issue:   "PLF-1",
			want:    false,
		},
		{
			name:    "tracker with no extraction support (NoopTracker) never matches",
			tracker: issuetracker.NoopTracker{},
			texts:   []string{"PLF-1 is broken"},
			issue:   "PLF-1",
			want:    false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := issueReferencedByHumans(c.tracker, c.texts, c.issue); got != c.want {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestSplitDataSources(t *testing.T) {
	servers := map[string]config.MCPServerConfig{
		"sentry":   {Hint: "errors"},
		"metabase": {Hint: "sql"},
		"posthog":  {Hint: "analytics"},
	}
	ds, un := splitDataSources(servers, map[string]bool{"metabase": false, "sentry": true})
	if len(un) != 1 || un[0] != "metabase" {
		t.Fatalf("unavailable = %v", un)
	}
	if len(ds) != 2 || ds[0].Name != "posthog" || ds[1].Name != "sentry" || ds[1].Hint != "errors" {
		t.Fatalf("data sources = %+v", ds)
	}
	if d, u := (flowDeps{}).sources(); d != nil || u != nil {
		t.Fatal("nil dataSources must yield nil, nil")
	}
}

func (f *ticketflowTrackerFake) GetIssueStatus(context.Context, *issuetracker.IssueRef) (*issuetracker.IssueStatus, error) {
	return f.status, nil
}

// seedExisting indexes TOAD-EXISTING under sentry:BILLING-42, last seen at
// lastSeen.
func seedExisting(t *testing.T, db *state.DB, lastSeen time.Time) {
	t.Helper()
	if err := db.UpsertTicketIndex(&state.TicketIndexEntry{
		ExternalKey: "sentry:BILLING-42",
		IssueID:     "TOAD-EXISTING",
		IssueURL:    "https://linear.app/toad/issue/TOAD-EXISTING",
		Source:      "auto",
		CreatedAt:   lastSeen,
		LastSeenAt:  lastSeen,
	}); err != nil {
		t.Fatalf("seeding ticket index: %v", err)
	}
}

func runPrecheck(t *testing.T, sm *state.Manager, deps flowDeps) triggeredOutcome {
	t.Helper()
	msg := &islack.IncomingMessage{Channel: "C12", Timestamp: "1300.5", SentryRefs: []string{"BILLING-42"},
		Text: "same issue again", IsBot: true, BotID: "B_SENTRY"}
	result := &triage.Result{Category: "bug", Confidence: 0.9, Summary: "same issue again", Actionable: true}
	if !sm.Claim(msg.ThreadTS()) {
		t.Fatal("claim")
	}
	return runTriggeredInvestigation(context.Background(), msg, result, "eng-alerts", msg.ThreadTS(), deps, nil, true)
}

// The pre-check's re-observation comment links the NEW report's Slack
// message — not the ticket it is posted on (it used to say "see <itself>").
func TestPrecheck_CommentLinksNewReport(t *testing.T) {
	db, sm, tracker, provider, deps := setupTriggeredTest(t, highConfidenceSentryFindings, autoFileCfg())
	deps.ticketEngine = ticket.New(tracker, db, autoFileCfg(), func(ch, ts string) (string, error) {
		return "https://slack.example/" + ch + "/" + ts, nil
	})
	seedExisting(t, db, time.Now().Add(-2*time.Hour))

	out := runPrecheck(t, sm, deps)
	if out.Kind != outcomeIdempotentHit || len(provider.RunCalls) != 0 {
		t.Fatalf("want an idempotent hit with no investigation, got %v (runs=%d)", out.Kind, len(provider.RunCalls))
	}
	if len(tracker.comments) != 1 {
		t.Fatalf("want 1 comment, got %d", len(tracker.comments))
	}
	c := tracker.comments[0]
	if !strings.Contains(c, "https://slack.example/C12/1300.5") || strings.Contains(c, "see TOAD-EXISTING") {
		t.Errorf("comment must link the new report, not the ticket itself:\n%s", c)
	}
}

// Same rules as every other re-observation: no comment on a ticket
// delegated to an agent, none within an hour of the last observation.
func TestPrecheck_CommentRules(t *testing.T) {
	t.Run("delegated", func(t *testing.T) {
		db, sm, tracker, _, deps := setupTriggeredTest(t, highConfidenceSentryFindings, autoFileCfg())
		tracker.status = &issuetracker.IssueStatus{State: "In Progress", StateType: "started", DelegateName: "Biome"}
		seedExisting(t, db, time.Now().Add(-2*time.Hour))
		if out := runPrecheck(t, sm, deps); out.Kind != outcomeIdempotentHit {
			t.Fatalf("want idempotent hit, got %v", out.Kind)
		}
		if len(tracker.comments) != 0 {
			t.Errorf("must not comment on a delegated ticket, got %q", tracker.comments)
		}
	})
	t.Run("within an hour", func(t *testing.T) {
		db, sm, tracker, _, deps := setupTriggeredTest(t, highConfidenceSentryFindings, autoFileCfg())
		seedExisting(t, db, time.Now().Add(-10*time.Minute))
		if out := runPrecheck(t, sm, deps); out.Kind != outcomeIdempotentHit {
			t.Fatalf("want idempotent hit, got %v", out.Kind)
		}
		if len(tracker.comments) != 0 {
			t.Errorf("must not comment within the hour, got %q", tracker.comments)
		}
	})
}

// A completed ticket does not count as tracked: the report is investigated
// again so the filing path can open a regression ticket.
func TestPrecheck_CompletedTicketIsNotAHit(t *testing.T) {
	db, sm, tracker, provider, deps := setupTriggeredTest(t, highConfidenceSentryFindings, autoFileCfg())
	tracker.status = &issuetracker.IssueStatus{State: "Done", StateType: "completed"}
	seedExisting(t, db, time.Now().Add(-48*time.Hour))
	out := runPrecheck(t, sm, deps)
	if out.Kind == outcomeIdempotentHit {
		t.Fatalf("a completed ticket must not short-circuit the investigation (reply %q)", out.ReplyText)
	}
	if len(provider.RunCalls) != 1 {
		t.Errorf("want a fresh investigation, got %d runs", len(provider.RunCalls))
	}
}
