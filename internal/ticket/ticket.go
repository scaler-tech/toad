// Package ticket is the single author of every toad-filed Linear ticket. It
// decides whether a Findings verdict should be auto-filed or proposed to a
// human, composes the ticket body, and de-duplicates against previously
// filed tickets via the ticket index (re-observing an existing ticket posts
// a comment instead of creating a duplicate).
package ticket

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/scaler-tech/toad/internal/config"
	"github.com/scaler-tech/toad/internal/investigation"
	"github.com/scaler-tech/toad/internal/issuetracker"
	"github.com/scaler-tech/toad/internal/state"
)

// Decision is the outcome of gating a Findings verdict: file it
// automatically, or propose it to a human via a Slack CTA.
type Decision int

const (
	// DecisionPropose surfaces the finding to a human (Slack CTA) rather
	// than filing a ticket outright.
	DecisionPropose Decision = iota
	// DecisionAutoFile files the ticket immediately, no human in the loop.
	DecisionAutoFile
)

// Source identifies what triggered a ticket to be filed or updated.
type Source string

const (
	SourceAuto       Source = "auto"
	SourceCTA        Source = "cta"
	SourceDigest     Source = "digest"
	SourceEscalation Source = "escalation"
	SourceIncident   Source = "incident"
)

// Store is the persistence dependency for the ticket index, implemented by
// *state.DB. It maps an external event key (a Sentry issue, or a Slack
// thread) to the tracking ticket filed for it.
type Store interface {
	UpsertTicketIndex(e *state.TicketIndexEntry) error
	GetTicketIndex(externalKey string) (*state.TicketIndexEntry, error)
}

// Engine composes, gates, and files tickets against an issue tracker,
// de-duplicating via a Store-backed index.
type Engine struct {
	tracker   issuetracker.Tracker
	store     Store
	cfg       config.TicketConfig
	permalink func(channel, ts string) (string, error)
	// now is the clock (time.Now by default; tests inject a fixed one).
	now func() time.Time

	// keyLocksMu guards keyLocks itself; keyLocks holds one mutex per
	// external key, acquired for the full get -> create/comment -> upsert
	// sequence in FileOrUpdate. toad is a single-process daemon, so this
	// in-process serialization is sufficient to close the check-then-act
	// race between two concurrent callers racing to file the same new
	// key (e.g. duplicate Sentry deliveries, or auto + digest reaching the
	// same issue at once) — without it, both would see a miss, both would
	// CreateIssue, and the second Upsert would silently orphan the first
	// ticket. Entries are never evicted; this is an intentional, bounded
	// trade-off (one mutex per distinct external key ever seen) rather
	// than unbounded — acceptable for a long-running daemon's key space.
	keyLocksMu sync.Mutex
	keyLocks   map[string]*sync.Mutex
}

// New constructs an Engine. permalink resolves a Slack message to a
// permanent URL for inclusion in ticket bodies and comments; it may be nil,
// in which case permalinks are simply omitted.
func New(tr issuetracker.Tracker, store Store, cfg config.TicketConfig,
	permalink func(channel, ts string) (string, error)) *Engine {
	return &Engine{
		tracker:   tr,
		store:     store,
		cfg:       cfg,
		permalink: permalink,
		now:       time.Now,
		keyLocks:  map[string]*sync.Mutex{},
	}
}

// ShouldCreateIssues reports whether the underlying tracker is configured to
// create issues. Callers (cmd/handlers.go, cmd/ticketflow.go) use this to
// suppress the "Create ticket" CTA button when it would be a dead end —
// e.g. the default, tracker-less install — posting findings as plain text
// instead of an attachment that always errors when clicked.
func (e *Engine) ShouldCreateIssues() bool {
	return e.tracker.ShouldCreateIssues()
}

// lockKey acquires the per-external-key mutex, creating it on first use,
// and returns a func to release it.
func (e *Engine) lockKey(key string) func() {
	e.keyLocksMu.Lock()
	l, ok := e.keyLocks[key]
	if !ok {
		l = &sync.Mutex{}
		e.keyLocks[key] = l
	}
	e.keyLocksMu.Unlock()

	l.Lock()
	return l.Unlock
}

// nonBlankSentryIDs returns f.SentryIssueIDs with blank/whitespace-only
// entries removed (trimmed). An investigation agent's LLM-produced list can
// contain a stray "", which would otherwise make ExternalKey degrade to the
// bare "sentry:" key and collide unrelated findings onto one index row, and
// would make Decide's "corroborated by Sentry" check pass on no real
// corroboration at all.
func nonBlankSentryIDs(f investigation.Findings) []string {
	var ids []string
	for _, id := range f.SentryIssueIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			ids = append(ids, trimmed)
		}
	}
	return ids
}

// Decide reports whether a Findings verdict should be filed automatically
// or proposed to a human. Auto-filing requires the auto-file flag, at least
// one corroborating Sentry issue, confidence clearing the configured floor,
// and a feasible verdict — anything short of all four is proposed instead.
func (e *Engine) Decide(f investigation.Findings) Decision {
	if e.cfg.AutoFile && len(nonBlankSentryIDs(f)) > 0 &&
		f.Confidence >= e.cfg.AutoFileConfidence && f.Feasible {
		return DecisionAutoFile
	}
	return DecisionPropose
}

// ExternalKey derives the de-duplication key for a Findings verdict: the
// first corroborating Sentry issue when present (the strongest, most
// stable identity for a recurring problem), otherwise the Slack thread it
// was raised in. Blank/whitespace-only Sentry IDs are ignored (see
// nonBlankSentryIDs) so they can't produce a degenerate shared key.
func ExternalKey(f investigation.Findings, channel, threadTS string) string {
	if ids := nonBlankSentryIDs(f); len(ids) > 0 {
		return "sentry:" + ids[0]
	}
	return "thread:" + channel + ":" + threadTS
}

// reobserveCommentInterval throttles re-observation comments: a repeat
// observation less than this long after the last one bumps last_seen but
// posts no comment, so an alert storm can't flood a ticket.
const reobserveCommentInterval = time.Hour

// ErrNotOpen is returned by Reobserve when the key has no indexed ticket, or
// its ticket is completed: there is nothing open to re-observe, so the caller
// should investigate and call FileOrUpdate instead. A canceled/duplicate
// ticket still counts as tracked (see IssueStatus.IsCompleted).
var ErrNotOpen = errors.New("ticket: no open ticket for key")

// FileResult is the outcome of FileOrUpdate.
type FileResult struct {
	Ref            *issuetracker.IssueRef
	AlreadyExisted bool
}

// FileOrUpdate files a new ticket for f, or — if a ticket was already filed
// for this external key — posts a re-observation comment on the existing
// ticket instead of creating a duplicate.
//
// Regression-aware: when the indexed ticket is completed, the problem has
// come back after it was fixed, so toad files a NEW ticket whose body says
// "Regression of <old url>." and re-points the same index key at it. A
// canceled/duplicate/won't-fix ticket is NOT a regression trigger: someone
// decided not to fix it, so the recurrence counts as tracked (last_seen is
// bumped, no comment is posted). If the status fetch fails, toad cannot
// tell, and keeps the reobserve behavior (comment on the existing ticket)
// rather than risk a duplicate.
func (e *Engine) FileOrUpdate(ctx context.Context, f investigation.Findings,
	channel, threadTS, investigationID string, src Source) (*FileResult, error) {
	key := ExternalKey(f, channel, threadTS)

	// Serialize the whole get -> create/comment -> upsert sequence per key
	// so two concurrent callers for the same new key can't both observe a
	// miss and both file a duplicate ticket. See keyLocks doc comment.
	unlock := e.lockKey(key)
	defer unlock()

	permalink := e.resolvePermalink(channel, threadTS)

	existing, err := e.store.GetTicketIndex(key)
	if err != nil {
		return nil, fmt.Errorf("looking up ticket index for %s: %w", key, err)
	}
	if existing != nil {
		result, done, err := e.lockedHit(ctx, existing, f, key, permalink, src)
		if !done {
			return result, err
		}
		slog.Info("indexed ticket is completed, filing regression ticket",
			"key", key, "previous_issue", existing.IssueID)
		f.PreviousIssueURL = existing.IssueURL
	}
	return e.file(ctx, f, key, investigationID, permalink, src)
}

// lockedHit is the shared hit path of FileOrUpdate and Reobserve; the
// caller MUST hold the per-key lock and pass the index row it read under
// that lock. It fetches the ticket status once. A completed ticket returns
// done=true and touches nothing (no comment, no upsert) — the caller
// decides what a completed ticket means (FileOrUpdate: file a regression;
// Reobserve: ErrNotOpen). Otherwise it re-observes: delegated and canceled
// tickets get no comment, and a status fetch error keeps the comment (see
// reobserve).
func (e *Engine) lockedHit(ctx context.Context, existing *state.TicketIndexEntry,
	f investigation.Findings, key, permalink string, src Source) (result *FileResult, done bool, err error) {
	status, statusErr := e.issueStatus(ctx, existing)
	if statusErr == nil && status != nil && status.IsCompleted() {
		return nil, true, nil
	}
	result, err = e.reobserve(ctx, existing, f, key, permalink, src, status, statusErr)
	return result, false, err
}

// LookupOpen returns the indexed ticket for key when it exists and is not
// completed (a canceled/duplicate ticket counts as tracked); nil, nil
// otherwise. It is a read-only pre-check (e.g. before
// spending an investigation on an alert that is already tracked): it never
// comments or files. The per-key lock is held only for the index read, not
// across the tracker status call, so a slow Linear response never blocks a
// concurrent FileOrUpdate on the same key. A status fetch error returns the
// entry as open — the conservative answer, since the later FileOrUpdate
// re-checks under the lock anyway.
func (e *Engine) LookupOpen(ctx context.Context, key string) (*state.TicketIndexEntry, error) {
	unlock := e.lockKey(key)
	existing, err := e.store.GetTicketIndex(key)
	unlock()
	if err != nil {
		return nil, fmt.Errorf("looking up ticket index for %s: %w", key, err)
	}
	if existing == nil {
		return nil, nil
	}

	status, err := e.issueStatus(ctx, existing)
	if err != nil {
		slog.Warn("open-ticket lookup status check failed, treating ticket as open",
			"issue", existing.IssueID, "error", err)
		return existing, nil
	}
	if status != nil && status.IsCompleted() {
		return nil, nil
	}
	return existing, nil
}

// Reobserve posts the recurrence comment and bumps last_seen for an
// existing open entry (wraps reobserve). It takes the per-key lock so it
// serializes with FileOrUpdate on the same key, and re-reads the index row
// under that lock: only entry.ExternalKey is used, because the caller's
// entry may be stale (e.g. the key was re-pointed to a regression ticket
// since LookupOpen). When the row is missing or its ticket is completed, it
// does nothing and returns ErrNotOpen. Like FileOrUpdate's hit path, it
// never comments on a ticket delegated to an agent.
func (e *Engine) Reobserve(ctx context.Context, entry *state.TicketIndexEntry, f investigation.Findings,
	channel, threadTS string, src Source) (*FileResult, error) {
	if entry == nil {
		return nil, errors.New("reobserve: nil ticket index entry")
	}
	key := entry.ExternalKey
	unlock := e.lockKey(key)
	defer unlock()

	current, err := e.store.GetTicketIndex(key)
	if err != nil {
		return nil, fmt.Errorf("looking up ticket index for %s: %w", key, err)
	}
	if current == nil {
		return nil, ErrNotOpen
	}

	permalink := e.resolvePermalink(channel, threadTS)
	result, done, err := e.lockedHit(ctx, current, f, key, permalink, src)
	if done {
		return nil, ErrNotOpen
	}
	return result, err
}

// Link attaches a new external key (another Sentry issue with the same
// problem) to the open ticket of target, so the alert is not filed twice: it
// indexes newKey to target's issue and posts a link comment naming relatedRef
// (the Sentry issue the investigation tied them by) with the Slack permalink.
// Like reobserve it never comments on a delegated or canceled ticket, but it
// is not throttled: a new Sentry issue is new information. It takes both
// per-key locks (in key order) and re-reads target's row; a missing row or a
// completed ticket returns ErrNotOpen and changes nothing.
func (e *Engine) Link(ctx context.Context, target *state.TicketIndexEntry, newKey, relatedRef string,
	f investigation.Findings, channel, threadTS, investigationID string, src Source) (*FileResult, error) {
	if target == nil {
		return nil, errors.New("link: nil ticket index entry")
	}
	if newKey == "" || newKey == target.ExternalKey {
		return nil, fmt.Errorf("link: new key %q must differ from %q", newKey, target.ExternalKey)
	}
	first, second := target.ExternalKey, newKey
	if second < first {
		first, second = second, first
	}
	unlockFirst := e.lockKey(first)
	defer unlockFirst()
	unlockSecond := e.lockKey(second)
	defer unlockSecond()

	current, err := e.store.GetTicketIndex(target.ExternalKey)
	if err != nil {
		return nil, fmt.Errorf("looking up ticket index for %s: %w", target.ExternalKey, err)
	}
	if current == nil {
		return nil, ErrNotOpen
	}
	status, statusErr := e.issueStatus(ctx, current)
	if statusErr == nil && status != nil && status.IsCompleted() {
		return nil, ErrNotOpen
	}
	ref := indexRef(current)

	switch {
	case statusErr == nil && status != nil && status.DelegateName != "":
		slog.Info("ticket delegated to an agent, skipping link comment",
			"issue", current.IssueID, "delegate", status.DelegateName)
	case statusErr == nil && status != nil && status.IsDone():
		slog.Info("ticket canceled, skipping link comment", "issue", current.IssueID, "state", status.State)
	default:
		comment := linkComment(f, relatedRef, e.resolvePermalink(channel, threadTS))
		if err := e.tracker.PostComment(ctx, ref, comment); err != nil {
			return nil, fmt.Errorf("posting link comment on %s: %w", current.IssueID, err)
		}
	}

	now := e.now()
	if err := e.store.UpsertTicketIndex(&state.TicketIndexEntry{
		ExternalKey:     newKey,
		IssueID:         current.IssueID,
		IssueURL:        current.IssueURL,
		Source:          string(src),
		InvestigationID: investigationID,
		CreatedAt:       now,
		LastSeenAt:      now,
	}); err != nil {
		return nil, fmt.Errorf("indexing %s to %s: %w", newKey, current.IssueID, err)
	}
	return &FileResult{Ref: ref, AlreadyExisted: true}, nil
}

// linkComment is the comment Link posts on the ticket a new alert joined.
func linkComment(f investigation.Findings, relatedRef, permalink string) string {
	var b strings.Builder
	b.WriteString("**Toad linked another alert to this ticket**\n\n")
	alert := strings.Join(nonBlankSentryIDs(f), ", ")
	if alert == "" {
		alert = "a new alert"
	} else {
		alert = "Sentry issue " + alert
	}
	fmt.Fprintf(&b, "The investigation of %s found the same problem as Sentry issue %s, so toad did not file a new ticket.", alert, relatedRef)
	if title := strings.TrimSpace(f.Title); title != "" {
		fmt.Fprintf(&b, " Its finding: %s.", strings.TrimRight(title, "."))
	}
	if permalink != "" {
		b.WriteString("\n\n")
		b.WriteString(permalink)
	}
	return b.String()
}

// Rewrite replaces the title and body of an indexed ticket with new
// findings, sets delegate (an agent name, "" for none) as its delegate, and
// points the index row at investigationID. It is the incident re-analysis
// path for a ticket filed without an analysis: the ticket keeps its key,
// owner and history. Takes the per-key lock and re-reads the row; a missing
// row returns ErrNotOpen.
func (e *Engine) Rewrite(ctx context.Context, entry *state.TicketIndexEntry, f investigation.Findings,
	channel, threadTS, investigationID, delegate string) (*FileResult, error) {
	if entry == nil {
		return nil, errors.New("rewrite: nil ticket index entry")
	}
	key := entry.ExternalKey
	unlock := e.lockKey(key)
	defer unlock()

	current, err := e.store.GetTicketIndex(key)
	if err != nil {
		return nil, fmt.Errorf("looking up ticket index for %s: %w", key, err)
	}
	if current == nil {
		return nil, ErrNotOpen
	}

	title := f.Title
	if strings.TrimSpace(title) == "" {
		title = firstSentence(f.Problem)
	}
	ref := indexRef(current)
	permalink := e.resolvePermalink(channel, threadTS)
	if err := e.tracker.UpdateIssue(ctx, ref, issuetracker.UpdateIssueOpts{
		Title:       title,
		Description: ComposeBody(f, permalink, investigationID),
		Delegate:    delegate,
	}); err != nil {
		return nil, fmt.Errorf("updating %s: %w", current.IssueID, err)
	}
	ref.Title = title

	if err := e.store.UpsertTicketIndex(&state.TicketIndexEntry{
		ExternalKey:     key,
		IssueID:         current.IssueID,
		IssueURL:        current.IssueURL,
		Source:          current.Source,
		InvestigationID: investigationID,
		CreatedAt:       current.CreatedAt,
		LastSeenAt:      e.now(),
	}); err != nil {
		return nil, fmt.Errorf("re-indexing %s: %w", current.IssueID, err)
	}
	return &FileResult{Ref: ref}, nil
}

// issueStatus fetches the live tracker status of an indexed ticket. A nil
// status with a nil error means the tracker had nothing to report (e.g. no
// credentials, or the issue was not found).
func (e *Engine) issueStatus(ctx context.Context, entry *state.TicketIndexEntry) (*issuetracker.IssueStatus, error) {
	return e.tracker.GetIssueStatus(ctx, indexRef(entry))
}

// indexRef builds the tracker ref for an indexed ticket.
func indexRef(entry *state.TicketIndexEntry) *issuetracker.IssueRef {
	return &issuetracker.IssueRef{
		Provider: "linear",
		ID:       entry.IssueID,
		URL:      entry.IssueURL,
	}
}

// reobserve handles the hit path: an existing ticket already covers this
// external key, so toad posts a comment noting it recurred rather than
// filing a duplicate. LastStatus and InvestigationID are left at their zero
// value in the upsert — Store's COALESCE guard preserves whatever is
// already stored for those fields; only identity and last-seen are meant to
// move here.
//
// Before commenting, it checks (via the caller-fetched status/statusErr)
// whether the ticket has since been delegated to an agent (e.g. Biome) —
// delegation marks the intake→delivery handoff, so toad must stay
// hands-off and skip the comment, same as
// issuetracker.CheckAssigneeGate's silent skip on the triggered/digest
// path. The status check is best-effort: a fetch error is NOT fatal here —
// unlike the assignee gate, this is a repeat OBSERVATION of an already-filed
// ticket, so silently dropping the comment on a transient network blip
// would lose that signal entirely; falling through to comment is the safer
// default. index bookkeeping (LastSeenAt) still happens either way.
//
// Two more cases skip the comment but still bump last_seen: a canceled /
// duplicate / won't-fix ticket (terminal but not completed — someone chose
// not to fix it, so toad stays quiet), and a re-observation less than
// reobserveCommentInterval after the indexed LastSeenAt (comment throttle).
func (e *Engine) reobserve(ctx context.Context, existing *state.TicketIndexEntry,
	f investigation.Findings, key, permalink string, src Source,
	status *issuetracker.IssueStatus, statusErr error) (*FileResult, error) {
	ref := indexRef(existing)

	delegateName := ""
	if statusErr != nil {
		slog.Warn("re-observation delegate check failed, proceeding with comment",
			"issue", existing.IssueID, "error", statusErr)
	} else if status != nil {
		delegateName = status.DelegateName
	}

	now := e.now()
	switch {
	case delegateName != "":
		slog.Info("ticket delegated to an agent, skipping re-observation comment",
			"issue", existing.IssueID, "delegate", delegateName)
	case statusErr == nil && status != nil && status.IsDone() && !status.IsCompleted():
		slog.Info("ticket canceled, skipping re-observation comment",
			"issue", existing.IssueID, "state", status.State)
	case !existing.LastSeenAt.IsZero() && now.Sub(existing.LastSeenAt) < reobserveCommentInterval:
		slog.Info("ticket re-observed within the last hour, skipping comment",
			"issue", existing.IssueID, "last_seen", existing.LastSeenAt)
	default:
		if err := e.tracker.PostComment(ctx, ref, reobserveComment(f, permalink)); err != nil {
			return nil, fmt.Errorf("posting re-observation comment on %s: %w", existing.IssueID, err)
		}
	}

	if err := e.store.UpsertTicketIndex(&state.TicketIndexEntry{
		ExternalKey: key,
		IssueID:     existing.IssueID,
		IssueURL:    existing.IssueURL,
		Source:      string(src),
		CreatedAt:   existing.CreatedAt,
		LastSeenAt:  now,
	}); err != nil {
		return nil, fmt.Errorf("bumping ticket index for %s: %w", key, err)
	}

	return &FileResult{Ref: ref, AlreadyExisted: true}, nil
}

// file handles the miss path: no ticket has been filed for this external
// key yet, so toad creates one and records it in the index.
//
// Both guards below exist because issuetracker.NewTracker returns a
// NoopTracker (CreateIssue -> (nil, nil), ShouldCreateIssues -> false)
// whenever issue_tracker.enabled is false — the DEFAULT for a stock install.
// Without the ShouldCreateIssues guard, a stock install would sail past this
// point and dereference a nil ref.ID below; the ref == nil check is
// belt-and-suspenders for any future Tracker implementation that returns a
// nil ref without an error.
func (e *Engine) file(ctx context.Context, f investigation.Findings, key, investigationID,
	permalink string, src Source) (*FileResult, error) {
	if !e.tracker.ShouldCreateIssues() {
		return nil, errors.New("issue tracker is not configured for ticket creation")
	}

	title := f.Title
	if strings.TrimSpace(title) == "" {
		title = firstSentence(f.Problem)
	}

	// Category drives Linear label mapping (linear.go only maps "bug" and
	// "feature"). Findings doesn't carry the triage category, so this uses
	// Sentry corroboration as a proxy: a Sentry-backed finding is treated as
	// a bug for labeling purposes, everything else gets no category label.
	// Revisit if label fidelity matters more than this task's scope.
	category := ""
	if len(nonBlankSentryIDs(f)) > 0 {
		category = "bug"
	}

	ref, err := e.tracker.CreateIssue(ctx, issuetracker.CreateIssueOpts{
		Title:       title,
		Description: ComposeBody(f, permalink, investigationID),
		Category:    category,
		StateID:     e.cfg.TriageStateID,
		Team:        f.LinearTeam,
		Project:     f.LinearProject,
		Assignees:   f.LinearResolvedAssignees,
	})
	if err != nil {
		return nil, fmt.Errorf("creating issue for %s: %w", key, err)
	}
	if ref == nil {
		return nil, fmt.Errorf("tracker returned no issue ref for %s", key)
	}

	now := e.now()
	if err := e.store.UpsertTicketIndex(&state.TicketIndexEntry{
		ExternalKey:     key,
		IssueID:         ref.ID,
		IssueURL:        ref.URL,
		Source:          string(src),
		InvestigationID: investigationID,
		CreatedAt:       now,
		LastSeenAt:      now,
	}); err != nil {
		return nil, fmt.Errorf("indexing new ticket %s: %w", ref.ID, err)
	}

	return &FileResult{Ref: ref, AlreadyExisted: false}, nil
}

// resolvePermalink resolves a Slack permalink, treating any failure (or a
// nil permalink func) as "no permalink available" rather than failing the
// filing flow — the ticket is still worth filing without it.
func (e *Engine) resolvePermalink(channel, threadTS string) string {
	if e.permalink == nil {
		return ""
	}
	link, err := e.permalink(channel, threadTS)
	if err != nil {
		return ""
	}
	return link
}

// reobserveComment renders the comment posted when an existing ticket is
// re-observed: a fixed header, the fresh investigation's reasoning, and the
// Slack permalink when available.
func reobserveComment(f investigation.Findings, permalink string) string {
	var b strings.Builder
	b.WriteString("**Toad re-observed this issue**")
	if strings.TrimSpace(f.Reasoning) != "" {
		b.WriteString("\n\n")
		b.WriteString(f.Reasoning)
	}
	if permalink != "" {
		b.WriteString("\n\n")
		b.WriteString(permalink)
	}
	return b.String()
}

// firstSentence derives a title from the first sentence of a problem
// statement, used when Findings.Title is empty.
func firstSentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "Untitled issue"
	}
	if idx := strings.IndexAny(s, ".!?"); idx >= 0 {
		return strings.TrimSpace(s[:idx+1])
	}
	return s
}
