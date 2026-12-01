package cmd

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"

	"github.com/scaler-tech/toad/internal/config"
	"github.com/scaler-tech/toad/internal/investigation"
	"github.com/scaler-tech/toad/internal/issuetracker"
	"github.com/scaler-tech/toad/internal/owner"
	islack "github.com/scaler-tech/toad/internal/slack"
	"github.com/scaler-tech/toad/internal/state"
)

// Re-analysis: an alert filed without an analysis (a fallback ticket) gets a
// second try when someone mentions toad in the alert's thread. Toad runs the
// incident investigation again and rewrites the same ticket (title, body,
// delegation). The owner stays as is.

// incidentReanalyzeLookback is how many thread records are searched for the
// fallback record.
const incidentReanalyzeLookback = 10

const (
	incidentReanalyzeBusyReply     = ":hourglass: I am already working on this alert."
	incidentReanalyzeRateReply     = ":hourglass: Many alerts this hour. Mention me again later to analyze this alert."
	incidentReanalyzeNoRepoReply   = ":x: I cannot analyze this alert: no repo is configured."
	incidentReanalyzeHeader        = ":arrows_counterclockwise: Analyzed and updated"
	incidentReanalyzeFailedPrefix  = ":warning: I still could not analyze this alert: "
	incidentReanalyzeOwnerReason   = "the ticket's current assignee"
	incidentReanalyzeClosedSuffix  = " is closed, so I did not analyze the alert again."
	incidentReanalyzeUpdateFailure = ":x: I analyzed the alert but could not update the ticket: "
)

// isFallbackFindings reports whether f is a ticket filed without an
// analysis (the flag, or the blocker of records saved before it existed).
func isFallbackFindings(f investigation.Findings) bool {
	if f.Fallback {
		return true
	}
	return len(f.Blockers) == 1 && strings.HasPrefix(f.Blockers[0], incidentFallbackBlockerPrefix) && !f.Feasible
}

// findIncidentFallback returns the fallback findings and the ticket filed
// for them when the newest findings record in the thread is a fallback.
// A later analysis in the thread (or none at all) returns nil.
func findIncidentFallback(db *state.DB, threadTS string) (*investigation.Findings, *state.TicketIndexEntry) {
	if db == nil || threadTS == "" {
		return nil, nil
	}
	recs, err := db.GetInvestigationsByThread(threadTS, incidentReanalyzeLookback)
	if err != nil {
		slog.Warn("incident re-analysis: thread lookup failed", "thread", threadTS, "error", err)
		return nil, nil
	}
	for _, rec := range recs {
		if rec == nil || isEnvelopeRecord(rec.FindingsJSON) {
			continue
		}
		var f investigation.Findings
		if err := json.Unmarshal([]byte(rec.FindingsJSON), &f); err != nil {
			continue
		}
		if !isFallbackFindings(f) {
			return nil, nil
		}
		entry, err := db.TicketForInvestigation(rec.ID)
		if err != nil || entry == nil {
			return nil, nil
		}
		return &f, entry
	}
	return nil, nil
}

// incidentReanalysisTarget reports whether msg is a human mention in the
// thread of a live incident alert whose ticket was filed without an analysis.
func incidentReanalysisTarget(msg *islack.IncomingMessage, channelName string, deps flowDeps) (
	config.IncidentChannel, *investigation.Findings, *state.TicketIndexEntry, bool) {
	if !msg.IsMention || msg.IsBot || msg.ThreadTimestamp == "" || deps.incident.Mode != config.IncidentModeLive {
		return config.IncidentChannel{}, nil, nil, false
	}
	ch, ok := deps.incident.IsIncidentChannel(channelName)
	if !ok || deps.stateManager == nil {
		return config.IncidentChannel{}, nil, nil, false
	}
	prev, entry := findIncidentFallback(deps.stateManager.DB(), msg.ThreadTimestamp)
	if entry == nil {
		return config.IncidentChannel{}, nil, nil, false
	}
	return ch, prev, entry, true
}

// rerunIncident analyzes a fallback alert again and rewrites its ticket.
// prev is the saved fallback (its Problem is the alert text, its
// SentryIssueIDs the alert's trusted refs); msg is the mention.
func rerunIncident(ctx context.Context, msg *islack.IncomingMessage, prev *investigation.Findings,
	entry *state.TicketIndexEntry, ch config.IncidentChannel, channelName string, deps flowDeps) *incidentOutcome {
	threadTS := msg.ThreadTimestamp
	refs := prev.SentryIssueIDs
	guard := "ticket:" + entry.ExternalKey
	if len(refs) > 0 {
		guard = "sentry:" + refs[0]
	}
	if !deps.stateManager.ClaimScoped(guard, incidentClaimScope) {
		return &incidentOutcome{ReplyText: incidentReanalyzeBusyReply}
	}
	defer deps.stateManager.UnclaimScoped(guard, incidentClaimScope)

	open, err := deps.ticketEngine.LookupOpen(ctx, entry.ExternalKey)
	if err == nil && open == nil {
		return &incidentOutcome{ReplyText: ":information_source: " + entry.IssueURL + incidentReanalyzeClosedSuffix}
	}
	if open != nil {
		entry = open
	}

	if !deps.incidentLimit.Allow() {
		return &incidentOutcome{ReplyText: incidentReanalyzeRateReply}
	}
	repo := deps.resolver.Resolve("", nil)
	if repo == nil {
		return &incidentOutcome{ReplyText: incidentReanalyzeNoRepoReply}
	}

	alertText := prev.Problem
	req := incidentRequest(deps, alertText, msg.ThreadContext, channelName, refs, nil, repo)
	findings, err := runInvestigation(ctx, deps.investRunner, deps.incidentSem, req)
	if ctx.Err() != nil {
		return &incidentOutcome{ReplyText: incidentRestartDropReply}
	}
	if err != nil {
		slog.Error("incident re-analysis failed", "error", err, "issue", entry.IssueID)
		return &incidentOutcome{ReplyText: incidentReanalyzeFailedPrefix + investigationFailureCause(err) +
			". The ticket is unchanged: " + entry.IssueURL}
	}

	enforceCorroboration(findings, len(refs) > 0, refs)
	if len(refs) > 0 {
		findings.SentryIssueIDs = append([]string(nil), refs...)
	}
	findings.LinearTeam = ch.Team
	findings.LinearProject = ch.Project
	findings.LinearAssignees = nil

	// The owner stays: re-assigning is a human decision once a ticket exists.
	decision := owner.Decision{Method: owner.MethodNone, Reason: "the ticket has no assignee"}
	if st, err := deps.tracker.GetIssueStatus(ctx, &issuetracker.IssueRef{
		Provider: "linear", ID: entry.IssueID, URL: entry.IssueURL,
	}); err == nil && st != nil && st.AssigneeEmail != "" {
		decision = owner.Decision{Method: owner.MethodCode, Email: st.AssigneeEmail, Reason: incidentReanalyzeOwnerReason}
		findings.OwnerNote = st.AssigneeEmail + " — " + incidentReanalyzeOwnerReason
	}

	repoPath := incidentRepoPath(deps, findings, repo)
	delegated, reasons := delegationDecision(*findings, deps.incident.Delegate, repoPath)
	findings.Delegation = &investigation.DelegationNote{
		Delegated: delegated, Agent: deps.incident.Delegate.Agent, Reasons: reasons,
	}

	recordID := generateInvestigationID()
	saveInvestigationRecord(deps.stateManager.DB(), recordID, threadTS, msg.Channel, findings)

	delegate := ""
	if delegated {
		delegate = deps.incident.Delegate.Agent
	}
	res, err := deps.ticketEngine.Rewrite(ctx, entry, *findings, msg.Channel, threadTS, recordID, delegate)
	if err != nil {
		slog.Error("incident re-analysis: ticket update failed", "error", err, "issue", entry.IssueID)
		return &incidentOutcome{ReplyText: incidentReanalyzeUpdateFailure + err.Error() + "\n\n" + findings.Reasoning}
	}
	incrementMetric(deps.stateManager.DB(), "incident_reanalyzed")
	if delegated {
		incrementMetric(deps.stateManager.DB(), "incident_delegated")
	}
	return &incidentOutcome{ReplyText: composeIncidentReply(incidentReanalyzeHeader, *findings, res, decision)}
}

// handleIncidentReanalysis is the Slack wrapper around rerunIncident.
func handleIncidentReanalysis(ctx context.Context, msg *islack.IncomingMessage, ch config.IncidentChannel,
	prev *investigation.Findings, entry *state.TicketIndexEntry, slackClient *islack.Client, deps flowDeps,
	channelName string) {
	threadTS := msg.ThreadTimestamp
	slog.Info("incident: re-analyzing a ticket filed without an analysis", "issue", entry.IssueID, "channel", channelName)
	slackClient.SetStatus(msg.Channel, threadTS, incidentRunningStatus)
	defer slackClient.ClearStatus(msg.Channel, threadTS)

	out := rerunIncident(ctx, msg, prev, entry, ch, channelName, deps)
	if out == nil {
		return
	}
	if _, err := slackClient.ReplyWithOptionalCTA(msg.Channel, threadTS, out.ReplyText, false); err != nil {
		slog.Warn("incident re-analysis reply failed", "error", err)
	}
}
