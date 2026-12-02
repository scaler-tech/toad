package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/scaler-tech/toad/internal/agent"
	"github.com/scaler-tech/toad/internal/config"
	"github.com/scaler-tech/toad/internal/owner"
	"github.com/scaler-tech/toad/internal/sentryassign"
)

type fakeSentryAssigner struct {
	calls []string
	err   error
}

func (f *fakeSentryAssigner) Assign(_ context.Context, issueID, email string) error {
	f.calls = append(f.calls, issueID+" "+email)
	return f.err
}

func TestIncident_AssignsSentryIssueToOwner(t *testing.T) {
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: incidentFindings}}
	_, _, _, deps := setupIncidentTest(t, mp, "live", 12)
	fa := &fakeSentryAssigner{}
	deps.sentryAssigner = fa

	out := runIncident(context.Background(), incidentMsg("160.1"), incidentCh, "incidents", deps, nil, nil)
	if len(fa.calls) != 1 || fa.calls[0] != "BILLING-42 ana@example.com" {
		t.Fatalf("assign calls = %q", fa.calls)
	}
	ownerAt := strings.Index(out.ReplyText, "_owner via ")
	sentryAt := strings.Index(out.ReplyText, "_Sentry issue assigned to ana@example.com_")
	if ownerAt < 0 || sentryAt < ownerAt || strings.Index(out.ReplyText, "Nil cart dereference") < sentryAt {
		t.Errorf("Sentry line must sit under the owner line, before the analysis:\n%s", out.ReplyText)
	}

	// A repeat alert for the same issue is already tracked: no second assign.
	runIncident(context.Background(), incidentMsg("160.2"), incidentCh, "incidents", deps, nil, nil)
	if len(fa.calls) != 1 {
		t.Errorf("assign calls after repeat = %q, want 1", fa.calls)
	}
}

func TestIncident_SentryAssignFailureStillFiles(t *testing.T) {
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: incidentFindings}}
	_, tracker, _, deps := setupIncidentTest(t, mp, "live", 12)
	deps.sentryAssigner = &fakeSentryAssigner{err: sentryassign.ErrNotMember}

	out := runIncident(context.Background(), incidentMsg("161.1"), incidentCh, "incidents", deps, nil, nil)
	if len(tracker.createCalls) != 1 || out == nil || strings.Contains(out.ReplyText, "Sentry issue assigned") {
		t.Errorf("filing must succeed without a Sentry line: %+v", out)
	}
}

func TestIncident_NoSentryAssignWithoutOwnerOrRef(t *testing.T) {
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: incidentFindings}}
	_, _, picker, deps := setupIncidentTest(t, mp, "live", 12)
	fa := &fakeSentryAssigner{}
	deps.sentryAssigner = fa

	picker.dec = owner.Decision{Method: owner.MethodNone, Reason: "no active roster member"}
	runIncident(context.Background(), incidentMsg("162.1"), incidentCh, "incidents", deps, nil, nil)

	picker.dec = owner.Decision{Email: "ana@example.com", Method: owner.MethodCode, Reason: "code"}
	msg := plainAlert("162.2", "B_UPTIME", "Downtime alert: checkout is unreachable")
	runIncident(context.Background(), msg, incidentCh, "incidents", deps, nil, nil)
	if len(fa.calls) != 0 {
		t.Errorf("assign calls = %q, want none", fa.calls)
	}
}

func TestNewSentryAssigner(t *testing.T) {
	if newSentryAssigner(config.SentryAssignConfig{}) != nil {
		t.Error("disabled must be nil")
	}
	t.Setenv("TEST_SENTRY_ASSIGN", "")
	if newSentryAssigner(config.SentryAssignConfig{Enabled: true, Org: "o", TokenEnv: "TEST_SENTRY_ASSIGN"}) != nil {
		t.Error("unset token must be nil")
	}
	t.Setenv("TEST_SENTRY_ASSIGN", "tok")
	if newSentryAssigner(config.SentryAssignConfig{Enabled: true, Org: "o", TokenEnv: "TEST_SENTRY_ASSIGN"}) == nil {
		t.Error("enabled with token must build a client")
	}
}
