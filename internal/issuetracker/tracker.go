// Package issuetracker provides a generic interface for issue tracker integrations.
package issuetracker

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/scaler-tech/toad/internal/config"
)

// AuthSource supplies the Authorization header for Linear API calls and
// reacts to a 401. Implemented by linearauth.Source; defined here
// (consumer-side) so issuetracker does not import linearauth.
type AuthSource interface {
	// AuthHeader returns the current Authorization header value.
	AuthHeader() string
	// HandleUnauthorized is called after a 401. It returns a replacement
	// header and whether the request should be retried (exactly once).
	HandleUnauthorized(ctx context.Context) (string, bool)
}

// IssueDetails holds the title and description of an issue, used to enrich
// investigation prompts with ticket context.
type IssueDetails struct {
	ID          string // "PLF-3198"
	InternalID  string // provider's internal UUID
	Title       string
	Description string
	URL         string
	Comments    []IssueComment
}

// IssueComment holds a single comment on an issue.
type IssueComment struct {
	Author string
	Body   string
}

// IssueStatus represents the current state and assignment of an issue.
type IssueStatus struct {
	State         string    // e.g. "In Progress", "Todo", "Done"
	StateType     string    // Linear workflow state type: triage/backlog/unstarted/started/completed/canceled (empty if unknown/unsupported)
	AssigneeName  string    // display name of assignee, empty if unassigned
	AssigneeEmail string    // email of assignee, empty if unassigned or unknown
	DelegateName  string    // display name of the agent this issue is delegated to (Linear's native delegate field), empty if none
	AssignedAt    time.Time // when the issue was last updated (proxy for assignment recency)
	InternalID    string    // provider's internal UUID (needed for mutations)
	PRURLs        []string  // GitHub pull requests attached to the issue (Linear's GitHub integration)
}

// IsDelegated reports whether the issue has been delegated to an agent (e.g.
// Biome) via Linear's native delegate field. Once delegated, the ticket has
// moved past toad's area of influence — toad must not comment on it.
func (s *IssueStatus) IsDelegated() bool {
	return s.DelegateName != ""
}

// terminalStates lists issue states that mean the work is finished.
// Toad should not act on these unless explicitly invoked.
// Keys are lowercase for case-insensitive matching.
var terminalStates = map[string]bool{
	"done":      true,
	"cancelled": true, //nolint:misspell // Linear uses British spelling
	"canceled":  true,
	"duplicate": true,
}

// IsDone returns true if the issue is in a terminal state (Done, Canceled,
// etc.). Linear's workflow state type (completed/canceled) is authoritative
// when known, so a team-renamed terminal state (e.g. "Shipped") still counts.
func (s *IssueStatus) IsDone() bool {
	switch s.StateType {
	case "completed", "canceled":
		return true
	}
	return terminalStates[strings.ToLower(s.State)]
}

// notCompletedTerminalStates are terminal state names that mean the work was
// dropped, not done. Keys are lowercase.
var notCompletedTerminalStates = map[string]bool{
	"cancelled": true, //nolint:misspell // Linear uses British spelling
	"canceled":  true,
	"duplicate": true,
	"won't fix": true,
}

// IsCompleted reports whether the issue's work was actually completed — the
// only terminal outcome a recurrence counts as a regression of. Linear's
// state type is authoritative when known; otherwise the name-based IsDone
// check must match a non-cancel name (canceled/duplicate/won't fix are
// terminal but not completed).
func (s *IssueStatus) IsCompleted() bool {
	if s.StateType != "" {
		return s.StateType == "completed"
	}
	name := strings.ToLower(s.State)
	return terminalStates[name] && !notCompletedTerminalStates[name]
}

// IsActivelyAssigned returns true if the issue has an assignee whose
// assignment is more recent than the given staleness threshold.
func (s *IssueStatus) IsActivelyAssigned(staleDays int) bool {
	if s.AssigneeName == "" {
		return false
	}
	if s.AssignedAt.IsZero() {
		return false
	}
	cutoff := time.Now().AddDate(0, 0, -staleDays)
	return s.AssignedAt.After(cutoff)
}

// IssueRef represents a reference to an issue in an external tracker.
type IssueRef struct {
	Provider   string // "linear", "jira"
	ID         string // "PLF-3125"
	URL        string
	Title      string
	InternalID string // provider's internal UUID, set when already resolved to skip lookups

	// AssignedTo and DelegatedTo carry the requested name/email that was
	// actually applied — CreateIssueOpts.Assignees resolved to a human user
	// (AssignedTo, -> assigneeId) and/or an app/agent user like Biome
	// (DelegatedTo, -> delegateId). Both empty when no assignee/delegate was
	// requested or none of the requested names resolved to anything usable
	// for that slot. UnresolvedAssignees lists requested names that didn't
	// resolve to any Linear user at all (as opposed to resolving fine but
	// losing out to an earlier candidate for the same slot — see
	// LinearTracker.resolveAssignees). Callers (cmd/ticketflow.go's
	// composeFiledReply) surface all three in the Slack reply so a
	// silently-dropped assignment/delegation is visible, unlike
	// LinearTeam/LinearProject's resolution failures, which fall back
	// silently.
	AssignedTo          string
	DelegatedTo         string
	UnresolvedAssignees []string
}

// BranchPrefix returns a lowercased issue ID suitable for branch naming.
// e.g. "PLF-3125" → "plf-3125"
func (r *IssueRef) BranchPrefix() string {
	return strings.ToLower(r.ID)
}

// Tracker is the interface for issue tracker integrations.
type Tracker interface {
	// ExtractIssueRef extracts the first issue reference from message text.
	// Returns nil if no issue reference is found.
	ExtractIssueRef(text string) *IssueRef

	// ExtractAllIssueRefs extracts all issue references from message text.
	// Returns nil if no issue references are found.
	ExtractAllIssueRefs(text string) []*IssueRef

	// GetIssueDetails fetches the title and description of an issue.
	// Returns nil, nil if the provider doesn't support detail lookups.
	GetIssueDetails(ctx context.Context, ref *IssueRef) (*IssueDetails, error)

	// CreateIssue creates a new issue in the tracker.
	CreateIssue(ctx context.Context, opts CreateIssueOpts) (*IssueRef, error)

	// ShouldCreateIssues reports whether the tracker is configured to
	// auto-create issues for opportunities that lack an existing reference.
	ShouldCreateIssues() bool

	// GetIssueStatus fetches the current status and assignment info for an issue.
	// Returns nil, nil if the provider doesn't support status checks.
	GetIssueStatus(ctx context.Context, ref *IssueRef) (*IssueStatus, error)

	// PostComment posts a comment on an existing issue.
	PostComment(ctx context.Context, ref *IssueRef, body string) error

	// UpdateIssue updates an issue's title and/or description. This is the
	// ONLY mutation toad may perform on existing issues: UpdateIssueOpts
	// deliberately cannot express status, assignee, label, or project
	// changes. Empty fields are left unchanged.
	UpdateIssue(ctx context.Context, ref *IssueRef, opts UpdateIssueOpts) error

	// SearchIssues runs a full-text search and returns up to limit matches.
	// Returns nil, nil if the provider doesn't support search.
	SearchIssues(ctx context.Context, term string, limit int) ([]IssueSummary, error)
}

// IssueSummary is a lightweight search hit.
type IssueSummary struct {
	Identifier    string
	Title         string
	AssigneeEmail string
	UpdatedAt     time.Time
}

// CreateIssueOpts holds parameters for creating a new issue.
type CreateIssueOpts struct {
	Title       string
	Description string
	Category    string   // "bug" or "feature"
	StateID     string   // optional Linear workflow state UUID
	Labels      []string // extra label IDs beyond bug/feature mapping

	// Team optionally overrides the configured default team; a key ("ANA"),
	// name ("Analytics"), or UUID. Project optionally names a project to
	// attach the issue to, resolved within the effective team. Both resolve
	// against the tracker's existing teams/projects with warn-and-fallback:
	// an unknown Team files to the default team, an unknown Project files
	// with no project — resolution failures never block issue creation.
	Team    string
	Project string

	// Assignees are display names, real names, or emails, in request order —
	// each resolved to a Linear user (and, via that resolution, whether it's
	// a human or an app/agent user like Biome). The tracker routes the
	// first resolved HUMAN to the issue's single assignee slot and the
	// first resolved AGENT to its single delegate slot (Linear supports one
	// of each); later candidates of either kind are logged and skipped
	// rather than silently dropped from visibility, and a name that doesn't
	// resolve to any Linear user at all is warned and reported back via the
	// returned IssueRef's UnresolvedAssignees. None of this ever blocks
	// issue creation — resolution failures fall back to leaving that slot
	// empty.
	Assignees []string
}

// UpdateIssueOpts is the safe-edit subset: title and description only.
// A non-empty Description REPLACES the whole issue body.
type UpdateIssueOpts struct {
	Title       string
	Description string
	// Delegate optionally names an agent user (e.g. "Biome") to set as the
	// issue's delegate. A name that does not resolve to an agent is skipped
	// with a warning; the rest of the update still applies.
	Delegate string
}

// NoopTracker is a no-op implementation that returns nil for everything.
type NoopTracker struct{}

func (NoopTracker) ExtractIssueRef(string) *IssueRef       { return nil }
func (NoopTracker) ExtractAllIssueRefs(string) []*IssueRef { return nil }
func (NoopTracker) GetIssueDetails(context.Context, *IssueRef) (*IssueDetails, error) {
	return nil, nil
}
func (NoopTracker) CreateIssue(context.Context, CreateIssueOpts) (*IssueRef, error) { return nil, nil }
func (NoopTracker) ShouldCreateIssues() bool                                        { return false }
func (NoopTracker) GetIssueStatus(context.Context, *IssueRef) (*IssueStatus, error) { return nil, nil }
func (NoopTracker) PostComment(context.Context, *IssueRef, string) error            { return nil }
func (NoopTracker) UpdateIssue(context.Context, *IssueRef, UpdateIssueOpts) error {
	return fmt.Errorf("issue tracker not configured")
}

func (NoopTracker) SearchIssues(context.Context, string, int) ([]IssueSummary, error) {
	return nil, nil
}

// NewTracker creates a Tracker from config. Returns NoopTracker when disabled.
func NewTracker(cfg config.IssueTrackerConfig) Tracker {
	return NewTrackerWithAuth(cfg, nil)
}

// NewTrackerWithAuth creates a Tracker from config with an optional AuthSource.
// Returns NoopTracker when disabled. A nil auth behaves exactly like NewTracker.
func NewTrackerWithAuth(cfg config.IssueTrackerConfig, auth AuthSource) Tracker {
	if !cfg.Enabled {
		return NoopTracker{}
	}
	switch cfg.Provider {
	case "linear":
		return NewLinearTrackerWithAuth(cfg, auth)
	default:
		return NoopTracker{}
	}
}
