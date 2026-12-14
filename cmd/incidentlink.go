package cmd

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"slices"
	"strings"

	"github.com/scaler-tech/toad/internal/investigation"
	islack "github.com/scaler-tech/toad/internal/slack"
	"github.com/scaler-tech/toad/internal/state"
	"github.com/scaler-tech/toad/internal/ticket"
)

// sentryIssueResolver maps a Sentry short id to its numeric issue id
// (sentryassign.Client.IssueID).
type sentryIssueResolver interface {
	IssueID(ctx context.Context, ref string) (string, error)
}

// maxRelatedSentryIssues bounds how many related issues one alert checks.
const maxRelatedSentryIssues = 5

// relatedRefRe accepts a Sentry short id or numeric id; anything else the
// model wrote is ignored.
var relatedRefRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,79}$`)

// relatedTicket is an open ticket that tracks a Sentry issue the
// investigation tied to the alert.
type relatedTicket struct {
	entry *state.TicketIndexEntry
	ref   string // the related Sentry issue, as the investigation named it
	key   string // the alert's own ticket key, to index to entry's issue
}

// findRelatedIncidentTicket returns the first open ticket indexed for one of
// findings.RelatedSentryIssues (tried as written and, for a short id, as its
// numeric id), or nil. The alert's own key and refs are skipped; lookup and
// resolve errors are logged and skipped.
func findRelatedIncidentTicket(ctx context.Context, deps flowDeps, f *investigation.Findings,
	channel, threadTS string) *relatedTicket {
	if deps.ticketEngine == nil || len(f.RelatedSentryIssues) == 0 {
		return nil
	}
	ownKey := ticket.ExternalKey(*f, channel, threadTS)
	seen := map[string]bool{}
	checked := 0
	for _, raw := range f.RelatedSentryIssues {
		ref := strings.TrimSpace(raw)
		if !relatedRefRe.MatchString(ref) || seen[ref] || slices.Contains(f.SentryIssueIDs, ref) {
			continue
		}
		seen[ref] = true
		if checked++; checked > maxRelatedSentryIssues {
			break
		}
		keys := []string{"sentry:" + ref}
		if deps.sentryIssues != nil && !isDigits(ref) {
			if id, err := deps.sentryIssues.IssueID(ctx, ref); err != nil {
				slog.Warn("incident: could not resolve related Sentry issue", "ref", ref, "error", err)
			} else if slices.Contains(f.SentryIssueIDs, id) {
				continue // the alert's own issue under its short id
			} else {
				keys = append(keys, "sentry:"+id)
			}
		}
		for _, key := range keys {
			if key == ownKey {
				continue
			}
			entry, err := deps.ticketEngine.LookupOpen(ctx, key)
			if err != nil {
				slog.Warn("incident: related-ticket lookup failed", "key", key, "error", err)
				continue
			}
			if entry != nil {
				return &relatedTicket{entry: entry, ref: ref, key: ownKey}
			}
		}
	}
	return nil
}

// linkIncident adds the alert to the related open ticket instead of filing
// one (shadow mode only says it would). It returns nil when the link did not
// happen (the ticket closed meanwhile, or the link failed), so the caller
// files as usual.
func linkIncident(ctx context.Context, deps flowDeps, msg *islack.IncomingMessage, f *investigation.Findings,
	rel *relatedTicket, threadTS, guard string, hasSentry bool) *incidentOutcome {
	recordID := generateInvestigationID()
	saveInvestigationRecord(deps.stateManager.DB(), recordID, threadTS, msg.Channel, f)

	url := rel.entry.IssueURL
	if deps.incident.Mode != "live" {
		deps.incidentMemory.Remember(guard, "", incidentShadowMemoryTTL)
		return &incidentOutcome{ReplyText: ":mag: Shadow mode — not filed.\n\nSame problem as " + url +
			" (Sentry " + rel.ref + "). I would add this alert to that ticket and not file a new one.\n\n" + f.Reasoning}
	}

	res, err := deps.ticketEngine.Link(ctx, rel.entry, rel.key, rel.ref, *f, msg.Channel, threadTS, recordID, ticket.SourceIncident)
	if err != nil {
		if !errors.Is(err, ticket.ErrNotOpen) {
			slog.Warn("incident: linking to the related ticket failed, filing a new one",
				"issue", rel.entry.IssueID, "error", err)
		}
		return nil
	}
	if res != nil && res.Ref != nil && res.Ref.URL != "" {
		url = res.Ref.URL
	}
	incrementMetric(deps.stateManager.DB(), "incident_linked")
	if !hasSentry {
		deps.incidentMemory.Remember(guard, url, incidentLiveMemoryTTL)
	}
	slog.Info("incident: linked alert to the related ticket", "issue", rel.entry.IssueID, "related", rel.ref, "key", rel.key)
	return &incidentOutcome{ReplyText: ":link: Same problem as " + url + " (Sentry " + rel.ref +
		"). I added this alert to that ticket and did not file a new one.\n\n" + f.Reasoning}
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
