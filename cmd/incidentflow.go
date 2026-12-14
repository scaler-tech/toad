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
	"github.com/scaler-tech/toad/internal/state"
	"github.com/scaler-tech/toad/internal/ticket"
)

// incidentClaimScope is the ClaimScoped scope guarding one alert (or one
// Sentry issue) against concurrent duplicate incident investigations.
const incidentClaimScope = "incident"

// incidentQueuedReply is posted in the alert's thread when the hourly limit
// is full and the alert waits for a free slot.
const incidentQueuedReply = ":hourglass: Many alerts this hour. This alert is queued. I will investigate it when a slot is free."

// incidentRestartDropReply replaces silence when shutdown drops an alert.
const incidentRestartDropReply = ":warning: toad restarted before it handled this alert. Mention me to investigate it."

// Thread status texts for an incident alert.
const (
	incidentRunningStatus = "Investigating incident..."
	incidentQueuedStatus  = "Queued — waiting for a free slot..."
)

// incidentFallbackReplyPrefix heads the reply for a ticket filed without an
// analysis (the investigation failed or timed out, or the queue wait ran
// out). The detailed error goes to the log only, never to Slack.
const incidentFallbackReplyPrefix = ":warning: I could not analyze this alert, so I filed it without an analysis. Mention me in this thread to try again."

// incidentFallbackBlockerPrefix starts the one blocker of a fallback ticket.
// It also identifies fallback findings saved before Findings.Fallback.
const incidentFallbackBlockerPrefix = "toad could not analyze this alert: "

// incidentQueueMax is how long a rate-limited alert waits for a slot before
// it is filed without an analysis.
const incidentQueueMax = 6 * time.Hour

// incidentFallbackTitleMax caps the alert's first line in a fallback title.
const incidentFallbackTitleMax = 120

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

// Wait blocks until a slot is free (and takes it), polling once per minute
// via sleep. It returns false when max has passed or ctx is done first. A nil
// or unlimited limiter never waits.
func (r *rateLimiter) Wait(ctx context.Context, max time.Duration, sleep func(time.Duration)) bool {
	var waited time.Duration
	for {
		// Check ctx before Allow, so a wait canceled during sleep does not
		// take a slot it will not use.
		if ctx.Err() != nil {
			return false
		}
		if r.Allow() {
			return true
		}
		if waited >= max {
			return false
		}
		step := min(time.Minute, max-waited)
		sleep(step)
		waited += step
	}
}

// ctxSleep is the production queue sleep: it sleeps for d, but returns at
// once when ctx is done, so a queued alert never delays shutdown.
func ctxSleep(ctx context.Context) func(time.Duration) {
	return func(d time.Duration) {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
		case <-t.C:
		}
	}
}

// queueTimeoutCause is the fallback cause when no slot frees within
// incidentQueueMax.
func queueTimeoutCause() string {
	return fmt.Sprintf("no investigation slot was free for %d hours", int(incidentQueueMax.Hours()))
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

// isSentryActivityNotice reports whether msg is a bot post of a Sentry
// activity notification (an issue assigned, resolved, ignored, ...). Sentry
// links those with referrer=activity_notification; its alerts use
// referrer=issue-slack.
func isSentryActivityNotice(msg *islack.IncomingMessage) bool {
	return msg.IsBot && strings.Contains(msg.Text, "referrer=activity_notification")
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
// the delegate agent (Biome). See delegationDecision for the gates.
func delegateEligible(f investigation.Findings, cfg config.DelegateConfig, repoPath string) bool {
	ok, _ := delegationDecision(f, cfg, repoPath)
	return ok
}

// delegationDecision decides whether an incident ticket may also be handed
// to the delegate agent (Biome). It looks only at what the investigation
// actually produced — never at the model's own grade of itself (confidence,
// feasible): delegation enabled, a concrete proposed solution, and at least
// one file-evidence ref that exists as a regular file inside repoPath (the
// resolved repo). With real findings Biome gets to try; its own readiness
// gate and PR review stay the controls. When it says no, it returns every
// reason that applies.
func delegationDecision(f investigation.Findings, cfg config.DelegateConfig, repoPath string) (bool, []string) {
	var reasons []string
	if !cfg.Enabled || cfg.Agent == "" {
		reasons = append(reasons, "delegation is turned off")
	}
	if strings.TrimSpace(f.ProposedSolution) == "" {
		reasons = append(reasons, "there is no proposed solution")
	}
	if !slices.ContainsFunc(f.Evidence, func(e investigation.Evidence) bool {
		return e.Kind == "file" && repoFileExists(repoPath, lineSuffixRe.ReplaceAllString(e.Ref, ""))
	}) {
		reasons = append(reasons, "no cited code file exists in the repo")
	}
	return len(reasons) == 0, reasons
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
func incidentAssignees(d owner.Decision, f *investigation.Findings) []string {
	var out []string
	if d.Method != owner.MethodNone && d.Email != "" {
		out = append(out, d.Email)
	}
	if f != nil && f.Delegation != nil && f.Delegation.Delegated {
		out = append(out, f.Delegation.Agent)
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

// fallbackFindings stands in for an analysis toad could not make (the
// investigation failed or timed out, or the queue wait ran out), so the alert
// is still filed and owned. cause is a short, log-free reason.
func fallbackFindings(msg *islack.IncomingMessage, cause string) *investigation.Findings {
	title := firstLine(msg.Text)
	if r := []rune(title); len(r) > incidentFallbackTitleMax {
		title = string(r[:incidentFallbackTitleMax])
	}
	return &investigation.Findings{
		Title:    "Alert: " + title,
		Problem:  msg.Text,
		Feasible: false,
		Blockers: []string{incidentFallbackBlockerPrefix + cause + ". Check the alert and the logs manually."},
		Fallback: true,
	}
}

// investigationFailureCause is the fallback-ticket cause for an investigation
// error: timed out or failed, never the raw error text.
func investigationFailureCause(err error) string {
	if errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "timed out") {
		return "the investigation timed out"
	}
	return "the investigation failed"
}

// runIncident is the Slack-free core of the incident flow. It returns nil
// (post nothing) when the post is a recovery notice ("RESOLVED", "OK", ...),
// when a concurrent incident run already holds the guard for this alert or
// Sentry issue, or when ctx ends while the alert is queued.
//
// The caller (incidentRoute) only routes allowlisted-bot posts here, so the
// post's own Sentry refs are genuine corroboration (see
// isSentryCorroborated); they drive the dedup guard and the ticket key. An
// alert without a trusted Sentry ref is guarded by incidentAlertKey, so
// repeats of the same alert text from the same bot share one guard.
//
// Every alert that is not a repeat ends in a ticket (live) or an analysis
// (shadow): when the hourly limit is full the alert is queued (notify posts
// incidentQueuedReply at once) for up to incidentQueueMax, and when the
// investigation fails or the queue wait runs out, fallbackFindings is filed
// with the same owner and delegation code. notify may be nil.
func runIncident(ctx context.Context, msg *islack.IncomingMessage, ch config.IncidentChannel, channelName string,
	deps flowDeps, issueDetails []issuetracker.IssueDetails, notify func(string)) *incidentOutcome {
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
	// already-tracked Sentry issue must not use up the hour's budget. A
	// rate-limited alert waits in the queue with its claim held, so a repeat
	// delivery meanwhile skips instead of queuing twice.
	summary := firstLine(msg.Text)
	// fallbackCause is set when toad files without an analysis.
	fallbackCause := ""
	if !deps.incidentLimit.Allow() {
		incrementMetric(deps.stateManager.DB(), "incident_rate_limited")
		slog.Warn("incident: rate limited, queuing", "channel", channelName, "guard", guard)
		if notify != nil {
			notify(incidentQueuedReply)
		}
		if deps.incidentStatus != nil {
			deps.incidentStatus(incidentQueuedStatus)
		}
		sleep := deps.incidentSleep
		if sleep == nil {
			sleep = ctxSleep(ctx)
		}
		waited := deps.incidentLimit.Wait(ctx, incidentQueueMax, sleep)
		if deps.incidentStatus != nil {
			deps.incidentStatus(incidentRunningStatus)
		}
		switch {
		case waited:
			if reply := alreadyTrackedIncident(ctx, deps, msg, sentryRefs, threadTS); reply != "" {
				return &incidentOutcome{ReplyText: reply}
			}
		case ctx.Err() != nil:
			slog.Warn("incident: shutting down while queued, dropping alert", "guard", guard)
			return &incidentOutcome{ReplyText: incidentRestartDropReply}
		default:
			slog.Error("incident: no slot free in the queue time, filing without an analysis",
				"guard", guard, "max", incidentQueueMax)
			fallbackCause = queueTimeoutCause()
		}
	}

	repo := deps.resolver.Resolve("", nil)
	if repo == nil && fallbackCause == "" {
		slog.Error("incident: could not resolve a repo, filing without an analysis", "guard", guard)
		fallbackCause = "no repo is configured"
	}

	var findings *investigation.Findings
	if fallbackCause == "" {
		req := incidentRequest(deps, msg.Text, msg.ThreadContext, channelName, msg.SentryRefs, issueDetails, repo)
		var err error
		findings, err = runInvestigation(ctx, deps.investRunner, deps.incidentSem, req)
		if ctx.Err() != nil {
			// Shutdown during the investigation (or while waiting for the
			// incident slot): filing with a canceled ctx would fail too.
			slog.Warn("incident: shutting down during the investigation, dropping alert", "guard", guard)
			return &incidentOutcome{ReplyText: incidentRestartDropReply}
		}
		if err != nil {
			slog.Error("incident investigation failed, filing without an analysis",
				"error", err, "summary", summary, "guard", guard)
			fallbackCause = investigationFailureCause(err)
		}
	}
	if fallbackCause != "" {
		findings = fallbackFindings(msg, fallbackCause)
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

	// Another Sentry issue with the same problem (same trace, or the same
	// root cause on another code path) may already have an open ticket: add
	// the alert there instead of filing a duplicate.
	if fallbackCause == "" {
		if rel := findRelatedIncidentTicket(ctx, deps, findings, msg.Channel, threadTS); rel != nil {
			if out := linkIncident(ctx, deps, msg, findings, rel, threadTS, guard, len(sentryRefs) > 0); out != nil {
				return out
			}
		}
	}

	repoPath := incidentRepoPath(deps, findings, repo)
	decision := pickIncidentOwner(ctx, deps, findings, repoPath)
	if decision.Method == owner.MethodNone || decision.Email == "" {
		findings.OwnerNote = "Unassigned — " + decision.Reason
	} else {
		findings.OwnerNote = decision.Email + " — " + decision.Reason
	}

	// A fallback is never delegated: it is not feasible, so the decision
	// always says no and lists why.
	delegated, delegationReasons := delegationDecision(*findings, deps.incident.Delegate, repoPath)
	if fallbackCause != "" {
		delegated, delegationReasons = false, []string{"toad could not analyze this alert"}
	}
	findings.Delegation = &investigation.DelegationNote{
		Delegated: delegated, Agent: deps.incident.Delegate.Agent, Reasons: delegationReasons,
	}

	recordID := generateInvestigationID()
	saveInvestigationRecord(deps.stateManager.DB(), recordID, threadTS, msg.Channel, findings)

	if deps.incident.Mode != "live" {
		who := decision.Email
		if who == "" {
			who = "nobody"
		}
		analysis := findings.Reasoning
		if fallbackCause != "" {
			analysis = ":warning: " + findings.Blockers[0]
		}
		reply := fmt.Sprintf(":mag: Shadow mode — not filed.\n\n%s\n\n*Would assign:* %s (%s)",
			analysis, who, decision.Reason)
		reply += "\n" + delegationReplyLine(findings.Delegation, true)
		// A fallback is not an analysis: do not remember it, so a repeat
		// alert is analyzed again.
		if fallbackCause == "" {
			deps.incidentMemory.Remember(guard, "", incidentShadowMemoryTTL)
		}
		return &incidentOutcome{ReplyText: reply}
	}

	findings.LinearResolvedAssignees = incidentAssignees(decision, findings)
	res, err := deps.ticketEngine.FileOrUpdate(ctx, *findings, msg.Channel, threadTS, recordID, ticket.SourceIncident)
	if err != nil {
		slog.Error("incident ticket filing failed", "error", err, "summary", summary)
		reply := fmt.Sprintf(":x: I investigated but couldn't file a ticket: %s\n\n%s", err.Error(), findings.Reasoning)
		if fallbackCause != "" {
			reply = ":x: I could not analyze this alert, and I could not file a ticket: " + err.Error()
		}
		return &incidentOutcome{ReplyText: reply, ShowCTA: true}
	}
	// Sentry alerts dedup through the ticket index; a non-Sentry alert's
	// ticket is keyed on its own thread, so remember it here instead.
	if len(sentryRefs) == 0 && res != nil && res.Ref != nil && res.Ref.URL != "" {
		deps.incidentMemory.Remember(guard, res.Ref.URL, incidentLiveMemoryTTL)
	}
	if res == nil || !res.AlreadyExisted {
		countIncidentFiled(deps.stateManager.DB(), findings, fallbackCause != "")
	}
	reply := composeIncidentFiledReply(*findings, res, decision)
	ownerLine := "_owner via " + decision.Reason + "_"
	if res != nil && !res.AlreadyExisted && len(sentryRefs) > 0 {
		if line := assignSentryIssue(ctx, deps.sentryAssigner, sentryRefs[0], decision); line != "" {
			// Under the owner line, not after the analysis.
			reply = strings.Replace(reply, ownerLine, ownerLine+line, 1)
		}
	}
	if res != nil && !res.AlreadyExisted {
		if line := ownerMentionLine(deps.slackUserByEmail, decision); line != "" {
			// Above the owner line, so the mention reads first.
			reply = strings.Replace(reply, ownerLine, line+"\n"+ownerLine, 1)
		}
	}
	if fallbackCause != "" && (res == nil || !res.AlreadyExisted) {
		reply = incidentFallbackReplyPrefix + "\n\n" + strings.TrimRight(reply, "\n")
	}
	return &incidentOutcome{ReplyText: reply}
}

// ownerMentionLine is the reply line that @mentions the human owner of a
// newly filed incident ticket in Slack, or "" when there is no human owner,
// no lookup, or the owner has no Slack account (best effort: a lookup error
// is only logged).
func ownerMentionLine(lookup func(string) (string, error), d owner.Decision) string {
	if lookup == nil || d.Method == owner.MethodNone || d.Email == "" {
		return ""
	}
	id, err := lookup(d.Email)
	if err != nil {
		slog.Warn("slack owner lookup failed", "owner", d.Email, "error", err)
		return ""
	}
	if id == "" {
		slog.Info("incident owner has no Slack account, not mentioning", "owner", d.Email)
		return ""
	}
	return "<@" + id + "> this ticket is yours."
}

// incidentRequest builds the incident investigation request for an alert.
func incidentRequest(deps flowDeps, text string, threadContext []string, channelName string, sentryRefs []string,
	issueDetails []issuetracker.IssueDetails, repo *config.RepoConfig) investigation.Request {
	timeout := time.Duration(deps.incident.TimeoutMin) * time.Minute
	if timeout <= 0 {
		timeout = deps.investigateTimeout
	}
	req := investigation.Request{
		Text:          text,
		ThreadContext: threadContext,
		Category:      categoryBug,
		Summary:       firstLine(text),
		ChannelName:   channelName,
		SentryRefs:    sentryRefs,
		TicketContext: buildTicketContextBlock(issueDetails),
		Repo:          repo,
		Timeout:       timeout,
		Model:         deps.incident.Model,
		Incident:      true,
	}
	req.DataSources, req.Unavailable = deps.sources()
	return req
}

// countIncidentFiled records the per-ticket incident counters for a newly
// filed ticket. A fallback run has no Trace, so it counts no source or
// no-tools metrics; fallback adds the fallback counter.
func countIncidentFiled(db *state.DB, f *investigation.Findings, fallback bool) {
	incrementMetric(db, "incident_filed")
	if fallback {
		incrementMetric(db, "incident_fallback")
	}
	if f.Delegation != nil && f.Delegation.Delegated {
		incrementMetric(db, "incident_delegated")
	} else {
		incrementMetric(db, "incident_not_delegated")
	}
	if f.Trace == nil {
		return
	}
	if f.Trace.ToolCalls == 0 {
		incrementMetric(db, "incident_no_tools")
	}
	for _, s := range f.Trace.Sources {
		if s.Calls > 0 {
			incrementMetric(db, "incident_source:"+s.Name)
		}
	}
}

// composeIncidentFiledReply renders the live-mode reply for FileOrUpdate's
// result. A re-observation (a ticket for this key appeared meanwhile) reads
// as "already tracked", never "Filed".
func composeIncidentFiledReply(f investigation.Findings, res *ticket.FileResult, d owner.Decision) string {
	return composeIncidentReply(":rotating_light: Filed", f, res, d)
}

// composeIncidentReply renders an incident ticket reply; header starts the
// first line, before the ticket URL.
func composeIncidentReply(header string, f investigation.Findings, res *ticket.FileResult, d owner.Decision) string {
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
	var extra strings.Builder
	if f.Delegation != nil {
		extra.WriteString("\n" + delegationReplyLine(f.Delegation, false))
	}
	if len(f.Blockers) > 0 {
		extra.WriteString("\nBlockers:")
		for _, bl := range f.Blockers[:min(len(f.Blockers), 3)] {
			extra.WriteString("\n• " + bl)
		}
	}
	if f.Trace != nil {
		extra.WriteString("\n*How I investigated:* " + f.Trace.Summary())
	}
	return fmt.Sprintf("%s %s — *%s*", header, url, title) + assigneeReplySuffix(ref) + ownerLine +
		extra.String() + "\n\n" + f.Reasoning
}

// handleIncident is the thin Slack wrapper around runIncident: thread status,
// linked-ticket enrichment, and the reply (with the CTA button only when
// asked for and the tracker can create issues).
func handleIncident(ctx context.Context, msg *islack.IncomingMessage, ch config.IncidentChannel, slackClient *islack.Client,
	deps flowDeps, channelName string) {
	threadTS := msg.ThreadTS()
	slackClient.SetStatus(msg.Channel, threadTS, incidentRunningStatus)
	defer slackClient.ClearStatus(msg.Channel, threadTS)
	deps.incidentStatus = func(text string) { slackClient.SetStatus(msg.Channel, threadTS, text) }

	var issueDetails []issuetracker.IssueDetails
	msg.ThreadContext, issueDetails = enrichWithIssueDetails(ctx, deps.tracker, msg.Text, msg.ThreadContext)

	notify := func(text string) {
		if _, err := slackClient.ReplyWithOptionalCTA(msg.Channel, threadTS, text, false); err != nil {
			slog.Warn("incident notice failed", "error", err)
		}
	}
	out := runIncident(ctx, msg, ch, channelName, deps, issueDetails, notify)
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

// delegationReplyLine is the one-line Slack text for the delegation
// decision. would selects the shadow-mode wording.
func delegationReplyLine(d *investigation.DelegationNote, would bool) string {
	agentName := d.Agent
	if agentName == "" {
		agentName = "the delegate agent"
	}
	reasons := strings.Join(d.Reasons, "; ")
	switch {
	case d.Delegated && would:
		return "Would delegate to " + agentName + "."
	case d.Delegated:
		return ":robot_face: Delegated to " + agentName + " — it will open a PR."
	case would:
		return "Would not delegate to " + agentName + ": " + reasons
	default:
		return ":hand: Not delegated to " + agentName + ": " + reasons
	}
}
