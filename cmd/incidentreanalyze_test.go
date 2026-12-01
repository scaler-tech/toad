package cmd

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/scaler-tech/toad/internal/agent"
	"github.com/scaler-tech/toad/internal/config"
	"github.com/scaler-tech/toad/internal/investigation"
	"github.com/scaler-tech/toad/internal/issuetracker"
	islack "github.com/scaler-tech/toad/internal/slack"
	"github.com/scaler-tech/toad/internal/ticket"
)

// reanalyzeTracker adds UpdateIssue capture and a live status (assignee)
// to the shared ticketflow fake.
type reanalyzeTracker struct {
	*ticketflowTrackerFake
	updates []issuetracker.UpdateIssueOpts
	status  *issuetracker.IssueStatus
}

func (r *reanalyzeTracker) UpdateIssue(_ context.Context, _ *issuetracker.IssueRef, opts issuetracker.UpdateIssueOpts) error {
	r.updates = append(r.updates, opts)
	return nil
}

func (r *reanalyzeTracker) GetIssueStatus(context.Context, *issuetracker.IssueRef) (*issuetracker.IssueStatus, error) {
	return r.status, nil
}

// setupReanalyzeTest files a fallback ticket for an alert in thread 150.1
// (the investigation fails), then makes the provider succeed.
func setupReanalyzeTest(t *testing.T) (*agent.MockProvider, *reanalyzeTracker, flowDeps) {
	t.Helper()
	mp := &agent.MockProvider{RunErr: errors.New("claude failed: exit status 1")}
	db, inner, _, deps := setupIncidentTest(t, mp, "live", 12)
	tracker := &reanalyzeTracker{
		ticketflowTrackerFake: inner,
		status:                &issuetracker.IssueStatus{State: "Todo", AssigneeEmail: "dejan@example.com"},
	}
	deps.tracker = tracker
	deps.ticketEngine = ticket.New(tracker, db, autoFileCfg(), nil)
	deps.incident.Delegate = config.DelegateConfig{Enabled: true, Agent: "Biome", MinConfidence: 0.8}
	seedIncidentRepo(t, deps)

	out := runIncident(context.Background(), incidentMsg("150.1"), incidentCh, "incidents", deps, nil, nil)
	if out == nil || !strings.HasPrefix(out.ReplyText, incidentFallbackReplyPrefix) || len(inner.createCalls) != 1 {
		t.Fatalf("setup: want a fallback ticket, got %+v (creates %d)", out, len(inner.createCalls))
	}
	mp.RunErr = nil
	mp.RunResult = &agent.RunResult{Result: incidentFindings}
	return mp, tracker, deps
}

func mentionIn(thread string) *islack.IncomingMessage {
	return &islack.IncomingMessage{Channel: "C_INC", Timestamp: "150.9", ThreadTimestamp: thread, User: "U1", IsMention: true}
}

func TestReanalysis_RewritesFallbackTicket(t *testing.T) {
	mp, tracker, deps := setupReanalyzeTest(t)

	msg := mentionIn("150.1")
	ch, prev, entry, ok := incidentReanalysisTarget(msg, "incidents", deps)
	if !ok || entry.IssueID != "TOAD-1" || !prev.Fallback {
		t.Fatalf("target = %v %+v, want the fallback ticket TOAD-1", ok, entry)
	}
	out := rerunIncident(context.Background(), msg, prev, entry, ch, "incidents", deps)
	if out == nil || !strings.HasPrefix(out.ReplyText, incidentReanalyzeHeader+" https://linear.app/toad/issue/TOAD-1") {
		t.Fatalf("reply = %+v", out)
	}
	if !strings.Contains(out.ReplyText, ":robot_face: Delegated to Biome") {
		t.Errorf("reply lacks the delegation line: %q", out.ReplyText)
	}
	if len(tracker.updates) != 1 || len(tracker.createCalls) != 1 {
		t.Fatalf("updates = %d, creates = %d; want one update of the existing ticket", len(tracker.updates), len(tracker.createCalls))
	}
	u := tracker.updates[0]
	if u.Title != "Checkout 500s on null cart" || u.Delegate != "Biome" {
		t.Errorf("update = %+v", u)
	}
	if strings.Contains(u.Description, incidentFallbackBlockerPrefix) || !strings.Contains(u.Description, "dejan@example.com") {
		t.Errorf("body should be the new analysis with the kept owner:\n%s", u.Description)
	}
	last := mp.RunCalls[len(mp.RunCalls)-1]
	if last.Model != "claude-fable-5-2" || !strings.Contains(last.Prompt, "TypeError: cart is nil") {
		t.Errorf("re-run did not use the incident model and the alert text: model %q", last.Model)
	}
	if got := metricSum(t, deps.stateManager.DB(), "incident_reanalyzed"); got != 1 {
		t.Errorf("incident_reanalyzed = %d, want 1", got)
	}

	// The thread now holds an analysis: a second mention is a normal mention.
	if _, _, _, ok := incidentReanalysisTarget(msg, "incidents", deps); ok {
		t.Error("an analyzed ticket must not be re-analyzed again")
	}
}

func TestReanalysis_FailureLeavesTicketUnchanged(t *testing.T) {
	mp, tracker, deps := setupReanalyzeTest(t)
	mp.RunErr = errors.New("claude failed again")

	msg := mentionIn("150.1")
	ch, prev, entry, ok := incidentReanalysisTarget(msg, "incidents", deps)
	if !ok {
		t.Fatal("no target")
	}
	out := rerunIncident(context.Background(), msg, prev, entry, ch, "incidents", deps)
	if out == nil || !strings.HasPrefix(out.ReplyText, incidentReanalyzeFailedPrefix+"the investigation failed") {
		t.Fatalf("reply = %+v", out)
	}
	if strings.Contains(out.ReplyText, "claude failed again") {
		t.Errorf("reply leaks the raw error: %q", out.ReplyText)
	}
	if len(tracker.updates) != 0 {
		t.Errorf("a failed re-analysis must not touch the ticket, got %+v", tracker.updates)
	}
	if _, _, _, ok := incidentReanalysisTarget(msg, "incidents", deps); !ok {
		t.Error("the ticket is still a fallback: a later mention must try again")
	}
}

func TestReanalysis_ClosedTicketNotAnalyzed(t *testing.T) {
	mp, tracker, deps := setupReanalyzeTest(t)
	tracker.status = &issuetracker.IssueStatus{State: "Done", StateType: "completed"}

	msg := mentionIn("150.1")
	ch, prev, entry, ok := incidentReanalysisTarget(msg, "incidents", deps)
	if !ok {
		t.Fatal("no target")
	}
	calls := len(mp.RunCalls)
	out := rerunIncident(context.Background(), msg, prev, entry, ch, "incidents", deps)
	if out == nil || !strings.HasSuffix(out.ReplyText, incidentReanalyzeClosedSuffix) || len(mp.RunCalls) != calls {
		t.Errorf("reply = %+v, runs %d -> %d", out, calls, len(mp.RunCalls))
	}
}

func TestReanalysisTarget_OnlyMentionsInLiveIncidentFallbackThreads(t *testing.T) {
	_, _, deps := setupReanalyzeTest(t)
	cases := map[string]func() (*islack.IncomingMessage, string, flowDeps){
		"not a mention": func() (*islack.IncomingMessage, string, flowDeps) {
			m := mentionIn("150.1")
			m.IsMention = false
			return m, "incidents", deps
		},
		"top-level": func() (*islack.IncomingMessage, string, flowDeps) {
			m := mentionIn("")
			return m, "incidents", deps
		},
		"bot": func() (*islack.IncomingMessage, string, flowDeps) {
			m := mentionIn("150.1")
			m.IsBot = true
			return m, "incidents", deps
		},
		"other channel": func() (*islack.IncomingMessage, string, flowDeps) {
			return mentionIn("150.1"), "general", deps
		},
		"shadow mode": func() (*islack.IncomingMessage, string, flowDeps) {
			d := deps
			d.incident.Mode = "shadow"
			return mentionIn("150.1"), "incidents", d
		},
		"thread without fallback": func() (*islack.IncomingMessage, string, flowDeps) {
			return mentionIn("999.1"), "incidents", deps
		},
	}
	for name, mk := range cases {
		m, chName, d := mk()
		if _, _, _, ok := incidentReanalysisTarget(m, chName, d); ok {
			t.Errorf("%s: routed to re-analysis", name)
		}
	}
}

func TestIsFallbackFindings_LegacyRecord(t *testing.T) {
	legacy := investigation.Findings{Blockers: []string{incidentFallbackBlockerPrefix + "the investigation failed. Check the alert and the logs manually."}}
	if !isFallbackFindings(legacy) {
		t.Error("a fallback saved before the flag must still count")
	}
	analyzed := investigation.Findings{Feasible: true, Blockers: []string{"x"}}
	if isFallbackFindings(analyzed) {
		t.Error("an analysis is not a fallback")
	}
}
