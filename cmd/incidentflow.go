// incidentflow.go implements the incident flow: a top-level alert from an
// allowlisted monitoring bot (e.g. Sentry) in a configured incident channel
// skips triage, gets a root-cause investigation on the incident model with
// code + MCP data sources, an owner, and — in live mode — always a Linear
// ticket (no Decide gate). Shadow mode posts the analysis and the would-be
// owner but never files.
//
// Same split as ticketflow.go: runIncident is the Slack-free decision core
// (unit-tested with fakes); handleIncident is the thin Slack wrapper.

package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/scaler-tech/toad/internal/config"
	"github.com/scaler-tech/toad/internal/investigation"
	"github.com/scaler-tech/toad/internal/issuetracker"
	"github.com/scaler-tech/toad/internal/owner"
	islack "github.com/scaler-tech/toad/internal/slack"
	"github.com/scaler-tech/toad/internal/ticket"
)

// incidentClaimScope is the ClaimScoped scope guarding one alert (or one
// Sentry issue) against concurrent duplicate incident investigations.
const incidentClaimScope = "incident"

const incidentRateLimitedReply = ":warning: Too many alerts this hour — I did not investigate this one. Mention me to investigate it."

// incidentInvestigationFailedReply is posted (with the CTA) when the
// incident investigation itself errors; the detailed error goes to the log
// only, never to Slack.
const incidentInvestigationFailedReply = ":warning: Investigation failed — see toad logs. Use the button to file a ticket anyway."

// incidentShadowRepeatReply answers an alert whose guard key was already
// analyzed in shadow mode within incidentShadowMemoryTTL.
const incidentShadowRepeatReply = ":mag: Already analyzed in shadow mode in the last 24h — not re-investigated."

const (
	// incidentShadowMemoryTTL: a shadow analysis suppresses repeats of the
	// same alert (guard key) for this long.
	incidentShadowMemoryTTL = 24 * time.Hour
	// incidentLiveMemoryTTL: a live filing for a non-Sentry alert suppresses
	// repeats for this long (Sentry alerts dedup via the ticket index).
	incidentLiveMemoryTTL = 6 * time.Hour
	// incidentAlertKeyMaxLen caps the normalised first line in an alert key.
	incidentAlertKeyMaxLen = 120
)

// incidentRecoveryRe matches a monitoring bot's recovery post ("RESOLVED:",
// "[Recovered]", "OK - ...") on its first line; these are ignored silently.
var incidentRecoveryRe = regexp.MustCompile(`(?i)^\W*(resolved|recovered|ok)\b`)

var (
	alertKeyDigitsRe = regexp.MustCompile(`[0-9]+`)
	alertKeySpaceRe  = regexp.MustCompile(`\s+`)
)

// incidentAlertKey is the guard/memory key for an alert without a trusted
// Sentry ref: alert:<botID>:<first line, lowercased, digits removed,
// whitespace collapsed, at most incidentAlertKeyMaxLen chars>. Removing
// digits folds counters, timestamps and host numbers, so repeats of the same
// alert share a key.
func incidentAlertKey(botID, text string) string {
	line := strings.ToLower(firstLine(text))
	line = alertKeyDigitsRe.ReplaceAllString(line, "")
	line = strings.TrimSpace(alertKeySpaceRe.ReplaceAllString(line, " "))
	if r := []rune(line); len(r) > incidentAlertKeyMaxLen {
		line = string(r[:incidentAlertKeyMaxLen])
	}
	return "alert:" + botID + ":" + line
}

// incidentMemoryEntry is one remembered alert: the filed ticket URL ("" for
// a shadow analysis) and when it was remembered.
type incidentMemoryEntry struct {
	URL     string
	At      time.Time
	expires time.Time
}

// incidentMemory is an in-memory TTL map of recently handled alerts, keyed
// by the incident guard key. Safe for concurrent use; expired entries are
// pruned on every access. A nil memory remembers nothing. It is process
// memory only — a restart forgets, which at worst re-investigates once.
type incidentMemory struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[string]incidentMemoryEntry
}

func newIncidentMemory(now func() time.Time) *incidentMemory {
	if now == nil {
		now = time.Now
	}
	return &incidentMemory{now: now, entries: map[string]incidentMemoryEntry{}}
}

// pruneLocked drops expired entries; the caller holds mu.
func (m *incidentMemory) pruneLocked(now time.Time) {
	for k, e := range m.entries {
		if !now.Before(e.expires) {
			delete(m.entries, k)
		}
	}
}

// Remember records key for ttl with the given ticket URL ("" = shadow).
func (m *incidentMemory) Remember(key, url string, ttl time.Duration) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.pruneLocked(now)
	m.entries[key] = incidentMemoryEntry{URL: url, At: now, expires: now.Add(ttl)}
}

// Recall returns the unexpired entry for key, if any.
func (m *incidentMemory) Recall(key string) (incidentMemoryEntry, bool) {
	if m == nil {
		return incidentMemoryEntry{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked(m.now())
	e, ok := m.entries[key]
	return e, ok
}

// rateLimiter allows at most perHour events in any sliding 1h window.
// A nil limiter, or perHour <= 0, is unlimited. Safe for concurrent use.
type rateLimiter struct {
	mu      sync.Mutex
	perHour int
	now     func() time.Time
	events  []time.Time
}

func newRateLimiter(perHour int, now func() time.Time) *rateLimiter {
	if now == nil {
		now = time.Now
	}
	return &rateLimiter{perHour: perHour, now: now}
}

// Allow records an event and reports whether it fits in the window.
func (r *rateLimiter) Allow() bool {
	if r == nil || r.perHour <= 0 {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	cutoff := now.Add(-time.Hour)
	kept := r.events[:0]
	for _, t := range r.events {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	r.events = kept
	if len(r.events) >= r.perHour {
		return false
	}
	r.events = append(r.events, now)
	return true
}

// incidentOutcome is runIncident's Slack-free result: the reply to post in
// the alert's thread, and whether to show the "Create Linear ticket" CTA.
type incidentOutcome struct {
	ReplyText string
	ShowCTA   bool
}

// incidentRoute reports whether msg enters the incident flow: a top-level
// post (not a thread reply) from an allowlisted bot in a configured incident
// channel, with the flow not off. Human messages — even "is prod down?" in
// an incident channel — never route here; they keep normal routing.
func incidentRoute(msg *islack.IncomingMessage, channelName string, botAllowlist []string,
	inc config.IncidentConfig) (config.IncidentChannel, bool) {
	if !msg.IsBot || msg.ThreadTimestamp != "" || !slices.Contains(botAllowlist, msg.BotID) {
		return config.IncidentChannel{}, false
	}
	return inc.IsIncidentChannel(channelName)
}

// lineSuffixRe matches a trailing ":<line>" or ":<start>-<end>" on a file ref.
var lineSuffixRe = regexp.MustCompile(`:\d+(-\d+)?$`)

// incidentFiles returns the files the owner picker should look at: file
// evidence refs (line suffix stripped) then FilesFound, deduped, order kept.
func incidentFiles(f *investigation.Findings) []string {
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, e := range f.Evidence {
		if e.Kind == "file" {
			add(lineSuffixRe.ReplaceAllString(e.Ref, ""))
		}
	}
	for _, p := range f.FilesFound {
		add(p)
	}
	return out
}

// delegateEligible reports whether an incident ticket may also be handed to
// the delegate agent (Biome): delegation enabled, Sentry-corroborated (call
// after enforceCorroboration), feasible, confident, with a concrete proposed
// solution and at least one file-evidence ref that exists as a regular file
// inside repoPath (the resolved repo). Every gate but that stat check is
// model-reported, so Biome's own readiness gate and PR review stay the
// real controls.
func delegateEligible(f investigation.Findings, cfg config.DelegateConfig, repoPath string) bool {
	if !cfg.Enabled || len(f.SentryIssueIDs) == 0 || !f.Feasible || f.Confidence < cfg.MinConfidence {
		return false
	}
	if strings.TrimSpace(f.ProposedSolution) == "" {
		return false
	}
	return slices.ContainsFunc(f.Evidence, func(e investigation.Evidence) bool {
		return e.Kind == "file" && repoFileExists(repoPath, lineSuffixRe.ReplaceAllString(e.Ref, ""))
	})
}

// repoFileExists reports whether ref (repo-relative, or absolute) names a
// regular file that stays inside repoPath both lexically (no ".." escape)
// and after resolving symlinks.
func repoFileExists(repoPath, ref string) bool {
	if repoPath == "" || strings.TrimSpace(ref) == "" {
		return false
	}
	root, err := filepath.Abs(repoPath)
	if err != nil {
		return false
	}
	candidate := filepath.Clean(ref)
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(root, candidate)
	}
	if !withinDir(root, candidate) {
		return false
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false
	}
	real, err := filepath.EvalSymlinks(candidate)
	if err != nil || !withinDir(realRoot, real) {
		return false
	}
	info, err := os.Stat(real)
	return err == nil && info.Mode().IsRegular()
}

// withinDir reports whether path is dir itself or below it (both cleaned
// absolute paths).
func withinDir(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// incidentAssignees is who an incident ticket goes to: the picked owner, if
// any, plus the delegate agent when the findings qualify. With no human owner
// an eligible ticket is still delegated (assignees = [agent]).
func incidentAssignees(d owner.Decision, deps flowDeps, f *investigation.Findings, repoPath string) []string {
	var out []string
	if d.Method != owner.MethodNone && d.Email != "" {
		out = append(out, d.Email)
	}
	if f != nil && delegateEligible(*f, deps.incident.Delegate, repoPath) && deps.incident.Delegate.Agent != "" {
		out = append(out, deps.incident.Delegate.Agent)
	}
	return out
}

// incidentRepoPath is the repo the findings resolve to (by the model's repo
// hint and the cited files), else the fallback repo's path.
func incidentRepoPath(deps flowDeps, f *investigation.Findings, fallback *config.RepoConfig) string {
	if repo := deps.resolver.Resolve(f.Repo, incidentFiles(f)); repo != nil {
		return repo.Path
	}
	if fallback != nil {
		return fallback.Path
	}
	return ""
}

// pickIncidentOwner runs the owner picker against repoPath. A nil picker
// yields MethodNone.
func pickIncidentOwner(ctx context.Context, deps flowDeps, f *investigation.Findings, repoPath string) owner.Decision {
	if deps.ownerPicker == nil {
		return owner.Decision{Method: owner.MethodNone, Reason: "owner picker not configured"}
	}
	return deps.ownerPicker.Pick(ctx, owner.Input{RepoPath: repoPath, Files: incidentFiles(f), Title: f.Title})
}

// alreadyTrackedIncident checks the ticket index for an open ticket keyed
// on the alert's Sentry refs and, on a hit, re-observes it. Returns the
// reply, or "" when nothing open tracks it (including ErrNotOpen races and
// lookup errors — both fall through to a fresh investigation).
func alreadyTrackedIncident(ctx context.Context, deps flowDeps, msg *islack.IncomingMessage,
	sentryRefs []string, threadTS string) string {
	if len(sentryRefs) == 0 {
		return ""
	}
	key := ticket.ExternalKey(investigation.Findings{SentryIssueIDs: sentryRefs}, msg.Channel, threadTS)
	entry, err := deps.ticketEngine.LookupOpen(ctx, key)
	if err != nil {
		slog.Warn("incident: open-ticket lookup failed, investigating", "key", key, "error", err)
		return ""
	}
	if entry == nil {
		return ""
	}
	f := investigation.Findings{SentryIssueIDs: sentryRefs, Title: firstLine(msg.Text)}
	res, err := deps.ticketEngine.Reobserve(ctx, entry, f, msg.Channel, threadTS, ticket.SourceIncident)
	if errors.Is(err, ticket.ErrNotOpen) {
		return ""
	}
	url := entry.IssueURL
	if err != nil {
		slog.Warn("incident: re-observation failed; ticket is still open", "issue", entry.IssueID, "error", err)
	} else if res != nil && res.Ref != nil && res.Ref.URL != "" {
		url = res.Ref.URL
	}
	return ":repeat: Already tracked: " + url
}

// runIncident is the Slack-free core of the incident flow. It returns nil
// (post nothing) when the post is a recovery notice ("RESOLVED", "OK", ...)
// or when a concurrent incident run already holds the guard for this alert
// or Sentry issue.
//
// The caller (incidentRoute) only routes allowlisted-bot posts here, so the
// post's own Sentry refs are genuine corroboration (see
// isSentryCorroborated); they drive the dedup guard and the ticket key. An
// alert without a trusted Sentry ref is guarded by incidentAlertKey, so
// repeats of the same alert text from the same bot share one guard.
func runIncident(ctx context.Context, msg *islack.IncomingMessage, ch config.IncidentChannel, channelName string,
	deps flowDeps, issueDetails []issuetracker.IssueDetails) *incidentOutcome {
	if incidentRecoveryRe.MatchString(firstLine(msg.Text)) {
		slog.Info("incident: recovery post, ignoring", "channel", channelName, "bot", msg.BotID)
		return nil
	}

	threadTS := msg.ThreadTS()
	corroborated := msg.IsBot && msg.BotID != ""
	var sentryRefs []string
	if corroborated {
		sentryRefs = msg.SentryRefs
	}

	guard := incidentAlertKey(msg.BotID, msg.Text)
	if len(sentryRefs) > 0 {
		guard = "sentry:" + sentryRefs[0]
	}
	if !deps.stateManager.ClaimScoped(guard, incidentClaimScope) {
		slog.Info("incident: alert already being handled, skipping", "guard", guard, "channel", channelName)
		return nil
	}
	defer deps.stateManager.UnclaimScoped(guard, incidentClaimScope)

	// Recently handled: a shadow analysis (any alert, 24h) or a live filing
	// for a non-Sentry alert (6h). Checked before the rate limiter, so a
	// repeat spends no budget.
	if prev, ok := deps.incidentMemory.Recall(guard); ok {
		slog.Info("incident: alert recently handled, not re-investigating", "guard", guard, "at", prev.At)
		if prev.URL == "" {
			return &incidentOutcome{ReplyText: incidentShadowRepeatReply}
		}
		return &incidentOutcome{ReplyText: fmt.Sprintf(":repeat: Already filed %s in the last 6h.", prev.URL)}
	}

	if reply := alreadyTrackedIncident(ctx, deps, msg, sentryRefs, threadTS); reply != "" {
		return &incidentOutcome{ReplyText: reply}
	}

	// Rate-limit investigations, not dedup hits: an alert storm for one
	// already-tracked Sentry issue must not use up the hour's budget.
	if !deps.incidentLimit.Allow() {
		incrementMetric(deps.stateManager.DB(), "incident_rate_limited")
		slog.Warn("incident: rate limited, not investigating", "channel", channelName, "guard", guard)
		return &incidentOutcome{ReplyText: incidentRateLimitedReply}
	}

	repo := deps.resolver.Resolve("", nil)
	if repo == nil {
		return &incidentOutcome{ReplyText: ":x: Incident investigation failed: could not resolve a repo", ShowCTA: true}
	}

	timeout := time.Duration(deps.incident.TimeoutMin) * time.Minute
	if timeout <= 0 {
		timeout = deps.investigateTimeout
	}
	summary := firstLine(msg.Text)
	req := investigation.Request{
		Text:          msg.Text,
		ThreadContext: msg.ThreadContext,
		Category:      categoryBug,
		Summary:       summary,
		ChannelName:   channelName,
		SentryRefs:    msg.SentryRefs,
		TicketContext: buildTicketContextBlock(issueDetails),
		Repo:          repo,
		Timeout:       timeout,
		Model:         deps.incident.Model,
		Incident:      true,
	}
	req.DataSources, req.Unavailable = deps.sources()

	findings, err := runInvestigation(ctx, deps.investRunner, deps.incidentSem, req)
	if err != nil {
		slog.Error("incident investigation failed", "error", err, "summary", summary, "guard", guard)
		return &incidentOutcome{ReplyText: incidentInvestigationFailedReply, ShowCTA: true}
	}

	enforceCorroboration(findings, corroborated, sentryRefs)
	// The filing key must equal the guard and pre-check key: use the alert's
	// own trusted refs, in alert order, not whatever the model echoed back
	// (it may omit or reorder them, which would key the ticket elsewhere and
	// let the next alert file a duplicate).
	if len(sentryRefs) > 0 {
		findings.SentryIssueIDs = slices.Clone(sentryRefs)
	}
	// The incident channel's mapping is authoritative for where the ticket
	// lands; any model-inferred destination is overridden.
	findings.LinearTeam = ch.Team
	findings.LinearProject = ch.Project
	findings.LinearAssignees = nil

	repoPath := incidentRepoPath(deps, findings, repo)
	decision := pickIncidentOwner(ctx, deps, findings, repoPath)
	if decision.Method == owner.MethodNone || decision.Email == "" {
		findings.OwnerNote = "Unassigned — " + decision.Reason
	} else {
		findings.OwnerNote = decision.Email + " — " + decision.Reason
	}

	recordID := generateInvestigationID()
	saveInvestigationRecord(deps.stateManager.DB(), recordID, threadTS, msg.Channel, findings)

	if deps.incident.Mode != "live" {
		who := decision.Email
		if who == "" {
			who = "nobody"
		}
		reply := fmt.Sprintf(":mag: Shadow mode — not filed.\n\n%s\n\n*Would assign:* %s (%s)",
			findings.Reasoning, who, decision.Reason)
		if delegateEligible(*findings, deps.incident.Delegate, repoPath) && deps.incident.Delegate.Agent != "" {
			reply += "\n*Would delegate:* " + deps.incident.Delegate.Agent
		}
		deps.incidentMemory.Remember(guard, "", incidentShadowMemoryTTL)
		return &incidentOutcome{ReplyText: reply}
	}

	findings.LinearResolvedAssignees = incidentAssignees(decision, deps, findings, repoPath)
	res, err := deps.ticketEngine.FileOrUpdate(ctx, *findings, msg.Channel, threadTS, recordID, ticket.SourceIncident)
	if err != nil {
		slog.Error("incident ticket filing failed", "error", err, "summary", summary)
		return &incidentOutcome{
			ReplyText: fmt.Sprintf(":x: I investigated but couldn't file a ticket: %s\n\n%s", err.Error(), findings.Reasoning),
			ShowCTA:   true,
		}
	}
	// Sentry alerts dedup through the ticket index; a non-Sentry alert's
	// ticket is keyed on its own thread, so remember it here instead.
	if len(sentryRefs) == 0 && res != nil && res.Ref != nil && res.Ref.URL != "" {
		deps.incidentMemory.Remember(guard, res.Ref.URL, incidentLiveMemoryTTL)
	}
	return &incidentOutcome{ReplyText: composeIncidentFiledReply(*findings, res, decision)}
}

// composeIncidentFiledReply renders the live-mode reply for FileOrUpdate's
// result. A re-observation (a ticket for this key appeared meanwhile) reads
// as "already tracked", never "Filed".
func composeIncidentFiledReply(f investigation.Findings, res *ticket.FileResult, d owner.Decision) string {
	var ref *issuetracker.IssueRef
	if res != nil {
		ref = res.Ref
	}
	url, title := "", f.Title
	if ref != nil {
		url = ref.URL
		if ref.Title != "" {
			title = ref.Title
		}
	}
	if res != nil && res.AlreadyExisted {
		return ":repeat: Already tracked: " + url
	}
	if title == "" {
		title = "(untitled)"
	}
	ownerLine := "\n_owner via " + d.Reason + "_"
	if d.Method == owner.MethodNone || d.Email == "" {
		ownerLine = "\n_no owner: " + d.Reason + "_"
	}
	return fmt.Sprintf(":rotating_light: Filed %s — *%s*\n\n%s", url, title, f.Reasoning) + assigneeReplySuffix(ref) + ownerLine
}

// handleIncident is the thin Slack wrapper around runIncident: thread status,
// linked-ticket enrichment, and the reply (with the CTA button only when
// asked for and the tracker can create issues).
func handleIncident(ctx context.Context, msg *islack.IncomingMessage, ch config.IncidentChannel, slackClient *islack.Client,
	deps flowDeps, channelName string) {
	threadTS := msg.ThreadTS()
	slackClient.SetStatus(msg.Channel, threadTS, "Investigating incident...")
	defer slackClient.ClearStatus(msg.Channel, threadTS)

	var issueDetails []issuetracker.IssueDetails
	msg.ThreadContext, issueDetails = enrichWithIssueDetails(ctx, deps.tracker, msg.Text, msg.ThreadContext)

	out := runIncident(ctx, msg, ch, channelName, deps, issueDetails)
	if out == nil {
		return
	}
	showCTA := out.ShowCTA && deps.ticketEngine.ShouldCreateIssues()
	if _, err := slackClient.ReplyWithOptionalCTA(msg.Channel, threadTS, out.ReplyText, showCTA); err != nil {
		slog.Warn("incident reply failed", "error", err)
	}
}

// newIncidentOwnerPicker wires owner.Picker over toad's real dependencies:
// git history, the Linear tracker (issue-assignee lookup and related-issue
// search) and the state DB (round-robin cursor).
func newIncidentOwnerPicker(cfg config.OwnersConfig, tracker issuetracker.Tracker, store owner.SettingsStore) *owner.Picker {
	lookup := func(ctx context.Context, id string) (string, error) {
		ref := tracker.ExtractIssueRef(id)
		if ref == nil {
			return "", nil
		}
		st, err := tracker.GetIssueStatus(ctx, ref)
		if err != nil || st == nil {
			return "", err
		}
		return st.AssigneeEmail, nil
	}
	return owner.NewPicker(cfg, owner.ExecGitLog, lookup, tracker.SearchIssues, store, time.Now)
}
