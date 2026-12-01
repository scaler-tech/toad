package ticket

import (
	"fmt"
	"strings"

	"github.com/scaler-tech/toad/internal/investigation"
)

// ComposeBody renders the Linear issue description for an investigation's
// Findings: the problem statement, a root-cause hypothesis backed by
// evidence, scope, non-goals, acceptance criteria, and a footer that links
// the ticket back to its Slack thread, any corroborating Sentry issues, and
// the investigation record that produced it.
//
// After the root cause come the proposed solution, impact, and owner
// sections; a regression (f.PreviousIssueURL set) adds a "Regression of
// <url>." line under Problem. When there is both a proposed solution and
// file evidence, a Linear collapsible "Agent notes" block (+++ … +++) at the
// very end lists them for a coding agent (Biome) without crowding the
// human-readable part.
//
// Sections with no content (e.g. no non-goals) are omitted entirely rather
// than rendered with an empty body under a bare header.
func ComposeBody(f investigation.Findings, slackPermalink, investigationID string) string {
	var b strings.Builder

	if strings.TrimSpace(f.Repo) != "" {
		b.WriteString("**Repo:** " + f.Repo + "\n")
	}

	writeTextSection(&b, "Problem", composeProblem(f))
	writeTextSection(&b, "Root cause (hypothesis)", composeRootCause(f))
	writeTextSection(&b, "Proposed solution", f.ProposedSolution)
	writeTextSection(&b, "Impact", f.Impact)
	writeTextSection(&b, "Owner", f.OwnerNote)
	writeTextSection(&b, delegationHeading(f), composeDelegation(f))
	writeListSection(&b, "Open questions for the owner", f.Blockers, "- ")
	writeTextSection(&b, "How toad investigated", composeTraceSection(f))
	writeListSection(&b, "Scope", f.Scope, "- ")
	writeListSection(&b, "Non-goals", f.NonGoals, "- ")
	writeListSection(&b, "Acceptance criteria", f.AcceptanceCriteria, "- [ ] ")

	if len(f.UnavailableSources) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString("_Data sources unavailable during this investigation: " +
			strings.Join(f.UnavailableSources, ", ") + "._\n")
	}

	if footer := composeFooter(f, slackPermalink, investigationID); footer != "" {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString("---\n")
		b.WriteString(footer)
	}

	if notes := composeAgentNotes(f); notes != "" {
		body := strings.TrimRight(b.String(), "\n")
		if body != "" {
			body += "\n\n"
		}
		return body + notes
	}

	return strings.TrimRight(b.String(), "\n")
}

// composeProblem renders the problem statement, followed by a
// "Regression of <url>." line when this ticket re-files a problem whose
// previous ticket was already done.
func composeProblem(f investigation.Findings) string {
	problem := strings.TrimSpace(f.Problem)
	prev := strings.TrimSpace(f.PreviousIssueURL)
	if prev == "" {
		return problem
	}
	line := "Regression of " + prev + "."
	if problem == "" {
		return line
	}
	return problem + "\n\n" + line
}

// composeAgentNotes renders the Linear collapsible "Agent notes" block for
// a coding agent: the file evidence refs and the proposed solution steps.
// It returns "" unless there is both a proposed solution and at least one
// file evidence ref.
func composeAgentNotes(f investigation.Findings) string {
	solution := strings.TrimSpace(f.ProposedSolution)
	if solution == "" {
		return ""
	}
	var files []string
	for _, e := range f.Evidence {
		if e.Kind == "file" && strings.TrimSpace(e.Ref) != "" {
			files = append(files, evidenceBullet(e))
		}
	}
	if len(files) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("+++ Agent notes\n\n")
	b.WriteString("Evidence files:\n")
	b.WriteString(strings.Join(files, "\n"))
	b.WriteString("\n\nProposed solution steps:\n")
	b.WriteString(solution)
	b.WriteString("\n\n+++")
	return b.String()
}

// composeRootCause combines the free-text hypothesis with its supporting
// evidence, rendered as one bullet per item.
func composeRootCause(f investigation.Findings) string {
	var b strings.Builder
	if strings.TrimSpace(f.RootCause) != "" {
		b.WriteString(f.RootCause)
	}
	if len(f.Evidence) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		for i, e := range f.Evidence {
			if i > 0 {
				b.WriteString("\n")
			}
			b.WriteString(evidenceBullet(e))
		}
	}
	return b.String()
}

// evidenceBullet renders a single Evidence entry as a Markdown bullet,
// prefixing the ref with its kind when the kind isn't already obvious from
// the ref's own shape (a "file" ref like "path/to.go:118" self-describes;
// a bare commit hash or Sentry ID does not).
func evidenceBullet(e investigation.Evidence) string {
	ref := e.Ref
	if e.Kind != "" && e.Kind != "file" {
		ref = e.Kind + ":" + ref
	}
	if e.Note == "" {
		return "- `" + ref + "`"
	}
	return "- `" + ref + "` — " + e.Note
}

// composeFooter builds the ticket's provenance footer: the Slack permalink
// (when available), one "sentry:<id>" line per corroborating Sentry issue,
// and the "toad:investigation <id>" backlink. Blank/whitespace-only Sentry
// IDs are skipped (see nonBlankSentryIDs) so they never render as a bare,
// meaningless "sentry:" line.
func composeFooter(f investigation.Findings, slackPermalink, investigationID string) string {
	var lines []string
	if slackPermalink != "" {
		lines = append(lines, slackPermalink)
	}
	for _, id := range nonBlankSentryIDs(f) {
		lines = append(lines, "sentry:"+id)
	}
	if investigationID != "" {
		lines = append(lines, "toad:investigation "+investigationID)
	}
	return strings.Join(lines, "\n")
}

func writeTextSection(b *strings.Builder, header, body string) {
	if strings.TrimSpace(body) == "" {
		return
	}
	if b.Len() > 0 {
		b.WriteString("\n")
	}
	b.WriteString("## " + header + "\n\n")
	b.WriteString(body)
	b.WriteString("\n")
}

func writeListSection(b *strings.Builder, header string, items []string, bulletPrefix string) {
	if len(items) == 0 {
		return
	}
	if b.Len() > 0 {
		b.WriteString("\n")
	}
	b.WriteString("## " + header + "\n\n")
	for _, item := range items {
		b.WriteString(bulletPrefix + item + "\n")
	}
}

// delegationHeading is the section heading: the configured agent's name.
func delegationHeading(f investigation.Findings) string {
	if f.Delegation != nil && f.Delegation.Agent != "" {
		return f.Delegation.Agent
	}
	return "Delegation"
}

// composeDelegation renders the delegation decision, in the configured
// agent's name. Empty when no decision was recorded.
func composeDelegation(f investigation.Findings) string {
	d := f.Delegation
	if d == nil {
		return ""
	}
	if d.Delegated {
		return "Delegated to " + d.Agent + ". It will open a PR."
	}
	out := "Not delegated."
	if len(d.Reasons) > 0 {
		out += " Reasons:"
		for _, r := range d.Reasons {
			out += "\n- " + r
		}
	}
	return out
}

// composeTraceSection renders the trace summary and one bullet per source.
// Empty when there is no trace (for example an old record).
func composeTraceSection(f investigation.Findings) string {
	if f.Trace == nil {
		return ""
	}
	out := f.Trace.Summary()
	for _, s := range f.Trace.Sources {
		out += fmt.Sprintf("\n- %s: %d calls", s.Name, s.Calls)
		if len(s.Tools) > 0 {
			out += " — tools: " + strings.Join(s.Tools, ", ")
		}
	}
	return out
}
