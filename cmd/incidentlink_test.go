package cmd

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/scaler-tech/toad/internal/agent"
)

// relatedFindings is the analysis of a second alert (Sentry issue
// 7400588073) that names relatedRef as the same problem.
func relatedFindings(relatedRef string) string {
	const ownID = "7400588073"
	return `{"feasible":true,"title":"Same nil cart, other path","problem":"p","root_cause":"rc","proposed_solution":"Guard nil cart in checkout/handler.go","impact":"i","evidence":[{"kind":"file","ref":"checkout/handler.go:42","note":"n"}],"scope":[],"non_goals":[],"acceptance_criteria":[],"confidence":0.9,"repo":"svc","sentry_issue_ids":["` + ownID + `"],"related_sentry_issues":["` + relatedRef + `"],"issue_id":"","files_found":[],"reasoning":"Same root cause as the first alert."}`
}

type fakeIssueResolver map[string]string

func (f fakeIssueResolver) IssueID(_ context.Context, ref string) (string, error) {
	if id, ok := f[ref]; ok {
		return id, nil
	}
	return "", errors.New("not found")
}

func TestIncident_RelatedSentryIssueJoinsOpenTicket(t *testing.T) {
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: incidentFindings}}
	db, tracker, _, deps := setupIncidentTest(t, mp, "live", 12)

	first := runIncident(context.Background(), sentryAlert("180.1", "7221687001"), incidentCh, "incidents", deps, nil, nil)
	if first == nil || len(tracker.createCalls) != 1 {
		t.Fatalf("first alert must file: %+v", first)
	}

	// The second alert's investigation names the first alert's issue by its
	// short id; the resolver maps it to the numeric key the ticket is under.
	deps.sentryIssues = fakeIssueResolver{"SCALER-PLATFORM-21R": "7221687001"}
	mp.RunResult = &agent.RunResult{Result: relatedFindings("SCALER-PLATFORM-21R")}
	out := runIncident(context.Background(), sentryAlert("180.2", "7400588073"), incidentCh, "incidents", deps, nil, nil)

	if len(tracker.createCalls) != 1 {
		t.Fatalf("CreateIssue calls = %d, want 1 (second alert linked, not filed)", len(tracker.createCalls))
	}
	if out == nil || !strings.HasPrefix(out.ReplyText, ":link: Same problem as ") || !strings.Contains(out.ReplyText, "SCALER-PLATFORM-21R") {
		t.Errorf("reply = %+v", out)
	}
	row, _ := db.GetTicketIndex("sentry:7400588073")
	first1, _ := db.GetTicketIndex("sentry:7221687001")
	if row == nil || first1 == nil || row.IssueID != first1.IssueID {
		t.Errorf("second key must point at the first ticket: %+v vs %+v", row, first1)
	}
	if len(tracker.comments) != 1 || !strings.Contains(tracker.comments[0], "linked another alert") {
		t.Errorf("comments = %q, want one link comment", tracker.comments)
	}

	// A repeat of the second alert is now already tracked: no investigation.
	calls := len(mp.RunCalls)
	runIncident(context.Background(), sentryAlert("180.3", "7400588073"), incidentCh, "incidents", deps, nil, nil)
	if len(mp.RunCalls) != calls || len(tracker.createCalls) != 1 {
		t.Errorf("repeat must hit the pre-check: runs %d->%d, creates %d", calls, len(mp.RunCalls), len(tracker.createCalls))
	}
}

func TestIncident_UntrackedRelatedIssueStillFiles(t *testing.T) {
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: relatedFindings("SCALER-PLATFORM-99")}}
	_, tracker, _, deps := setupIncidentTest(t, mp, "live", 12)
	deps.sentryIssues = fakeIssueResolver{} // resolve fails: still files

	out := runIncident(context.Background(), sentryAlert("181.1", "7400588073"), incidentCh, "incidents", deps, nil, nil)
	if len(tracker.createCalls) != 1 || out == nil || strings.HasPrefix(out.ReplyText, ":link:") {
		t.Errorf("must file a new ticket: creates=%d reply=%+v", len(tracker.createCalls), out)
	}
}

func TestIncident_RelatedToOwnIssueIsIgnored(t *testing.T) {
	// The model lists the alert's own issue (by short id) as related.
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: relatedFindings("SCALER-PLATFORM-28H")}}
	_, tracker, _, deps := setupIncidentTest(t, mp, "live", 12)
	deps.sentryIssues = fakeIssueResolver{"SCALER-PLATFORM-28H": "7400588073"}

	runIncident(context.Background(), sentryAlert("182.1", "7400588073"), incidentCh, "incidents", deps, nil, nil)
	if len(tracker.createCalls) != 1 {
		t.Errorf("creates = %d, want 1", len(tracker.createCalls))
	}
}

func TestIncident_ShadowSaysWouldLink(t *testing.T) {
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: incidentFindings}}
	db, tracker, _, deps := setupIncidentTest(t, mp, "live", 12)
	runIncident(context.Background(), sentryAlert("183.1", "7221687001"), incidentCh, "incidents", deps, nil, nil)

	deps.incident.Mode = "shadow"
	mp.RunResult = &agent.RunResult{Result: relatedFindings("7221687001")}
	out := runIncident(context.Background(), sentryAlert("183.2", "7400588073"), incidentCh, "incidents", deps, nil, nil)
	if out == nil || !strings.Contains(out.ReplyText, "I would add this alert to that ticket") {
		t.Errorf("shadow reply = %+v", out)
	}
	if row, _ := db.GetTicketIndex("sentry:7400588073"); row != nil || len(tracker.comments) != 0 {
		t.Errorf("shadow must change nothing: row=%+v comments=%q", row, tracker.comments)
	}
}
