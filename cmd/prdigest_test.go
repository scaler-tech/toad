package cmd

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/scaler-tech/toad/internal/config"
	"github.com/scaler-tech/toad/internal/issuetracker"
	"github.com/scaler-tech/toad/internal/state"
)

type digestTracker struct {
	issuetracker.NoopTracker
	statuses map[string]*issuetracker.IssueStatus
}

func (d *digestTracker) GetIssueStatus(_ context.Context, ref *issuetracker.IssueRef) (*issuetracker.IssueStatus, error) {
	s, ok := d.statuses[ref.ID]
	if !ok {
		return nil, errors.New("no such issue")
	}
	return s, nil
}

var digestNow = time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC) // a Monday

func seedDigestTicket(t *testing.T, db *state.DB, key, issue, source string, age time.Duration) {
	t.Helper()
	created := digestNow.Add(-age)
	if err := db.UpsertTicketIndex(&state.TicketIndexEntry{
		ExternalKey: key, IssueID: issue, IssueURL: "https://linear.app/x/issue/" + issue,
		Source: source, CreatedAt: created, LastSeenAt: created,
	}); err != nil {
		t.Fatal(err)
	}
}

func newTestDigest(t *testing.T) (*prDigest, *digestTracker, map[string]*prInfo, *[]string) {
	t.Helper()
	db := newTestDB(t)
	tr := &digestTracker{statuses: map[string]*issuetracker.IssueStatus{}}
	prs := map[string]*prInfo{}
	var posts []string
	d := &prDigest{
		db: db, tracker: tr,
		lookupPR: func(_ context.Context, url string) (*prInfo, error) {
			if p, ok := prs[url]; ok {
				return p, nil
			}
			return nil, errors.New("gh failed")
		},
		slackUser: func(email string) (string, error) {
			if email == "leander@example.com" {
				return "U_LEANDER", nil
			}
			return "", nil
		},
		post:    func(_, text string) (string, error) { posts = append(posts, text); return "1.0", nil },
		channel: "toad-dev",
		cfg:     config.PRDigestConfig{HourUTC: 8, MinAgeHours: 24},
		now:     func() time.Time { return digestNow },
	}
	return d, tr, prs, &posts
}

func TestPRDigest_ListsStalePRsAndWaitingTickets(t *testing.T) {
	d, tr, prs, _ := newTestDigest(t)
	db := d.db
	const pr1, pr2, pr3, pr4 = "https://github.com/o/r/pull/15029", "https://github.com/o/r/pull/15160", "https://github.com/o/r/pull/1", "https://github.com/o/r/pull/2"

	seedDigestTicket(t, db, "sentry:1", "PLF-7138", "incident", 12*24*time.Hour)
	tr.statuses["PLF-7138"] = &issuetracker.IssueStatus{State: "In Progress", StateType: "started", AssigneeEmail: "leander@example.com", AssigneeName: "Leander", DelegateName: "Biome", PRURLs: []string{pr1}}
	prs[pr1] = &prInfo{State: "OPEN", CreatedAt: digestNow.Add(-12 * 24 * time.Hour), Title: "fix(excel-service): throw timeout", Number: 15029}

	// A second key for the same ticket is listed once.
	seedDigestTicket(t, db, "sentry:2", "PLF-7138", "incident", 12*24*time.Hour)

	seedDigestTicket(t, db, "sentry:3", "PLF-7260", "incident", 7*24*time.Hour)
	tr.statuses["PLF-7260"] = &issuetracker.IssueStatus{State: "In Progress", AssigneeName: "Nobody In Slack", AssigneeEmail: "x@example.com", PRURLs: []string{pr2}}
	prs[pr2] = &prInfo{State: "OPEN", IsDraft: true, CreatedAt: digestNow.Add(-1*24*time.Hour - time.Hour), Title: "fix(metrics)", Number: 15160}

	// Merged PR and a PR younger than a day: not listed.
	seedDigestTicket(t, db, "sentry:4", "PLF-1", "incident", 3*24*time.Hour)
	tr.statuses["PLF-1"] = &issuetracker.IssueStatus{State: "In Review", PRURLs: []string{pr3, pr4}}
	prs[pr3] = &prInfo{State: "MERGED", CreatedAt: digestNow.Add(-3 * 24 * time.Hour), Number: 1}
	prs[pr4] = &prInfo{State: "OPEN", CreatedAt: digestNow.Add(-2 * time.Hour), Number: 2}

	// Delegated, no PR after 4 days: listed as waiting.
	seedDigestTicket(t, db, "sentry:5", "PLF-7337", "incident", 4*24*time.Hour)
	tr.statuses["PLF-7337"] = &issuetracker.IssueStatus{State: "Triage", AssigneeEmail: "leander@example.com", DelegateName: "Biome"}

	// Done ticket, non-incident ticket, too-old ticket: skipped.
	seedDigestTicket(t, db, "sentry:6", "PLF-2", "incident", 3*24*time.Hour)
	tr.statuses["PLF-2"] = &issuetracker.IssueStatus{State: "Done", StateType: "completed", PRURLs: []string{pr1}}
	seedDigestTicket(t, db, "thread:C:1", "PLF-3", "auto", 3*24*time.Hour)
	seedDigestTicket(t, db, "sentry:7", "PLF-4", "incident", 90*24*time.Hour)

	text, err := d.build(context.Background(), digestNow)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"*Incident PRs open for more than 1 day* (2)",
		"• <@U_LEANDER> <" + pr1 + "|#15029> PLF-7138 · open 12 days · fix(excel-service): throw timeout",
		"• Nobody In Slack <" + pr2 + "|#15160> PLF-7260 · open 1 day (draft) · fix(metrics)",
		"*Delegated incident tickets with no PR after 1 day* (1)",
		"• <@U_LEANDER> <https://linear.app/x/issue/PLF-7337|PLF-7337> · filed 4 days ago",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("digest missing %q:\n%s", want, text)
		}
	}
	if strings.Index(text, "PLF-7138") > strings.Index(text, "PLF-7260") {
		t.Errorf("oldest PR must come first:\n%s", text)
	}
	for _, not := range []string{"PLF-1 ", "#1>", "#2>", "PLF-2", "PLF-3", "PLF-4"} {
		if strings.Contains(text, not) {
			t.Errorf("digest must not list %q:\n%s", not, text)
		}
	}
}

func TestPRDigest_NothingWaitingPostsNothingButRecordsRun(t *testing.T) {
	d, _, _, posts := newTestDigest(t)
	if !d.due(digestNow) {
		t.Fatal("Monday 09:00 must be due")
	}
	d.run(context.Background())
	if len(*posts) != 0 {
		t.Errorf("posts = %q, want none", *posts)
	}
	if d.due(digestNow.Add(time.Hour)) {
		t.Error("must not run twice on one day")
	}
	if !d.due(digestNow.Add(24 * time.Hour)) {
		t.Error("must run again the next weekday")
	}
}

func TestPRDigest_Due(t *testing.T) {
	d, _, _, _ := newTestDigest(t)
	if d.due(time.Date(2026, 12, 14, 7, 59, 0, 0, time.UTC)) {
		t.Error("before hour_utc must not be due")
	}
	if d.due(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)) {
		t.Error("Sunday must not be due")
	}
}

func TestPRDigestChannel(t *testing.T) {
	cfg := &config.Config{}
	cfg.Incident.Mode = "live"
	cfg.ReleaseNotes.Channel = "toad-dev"
	if got := cfg.PRDigestChannel(); got != "toad-dev" {
		t.Errorf("default = %q, want release notes channel", got)
	}
	cfg.Incident.PRDigest.Channel = "eng"
	if got := cfg.PRDigestChannel(); got != "eng" {
		t.Errorf("explicit = %q", got)
	}
	cfg.Incident.PRDigest.Channel = "off"
	if got := cfg.PRDigestChannel(); got != "" {
		t.Errorf("off = %q", got)
	}
	cfg.Incident.PRDigest.Channel = ""
	cfg.Incident.Mode = "off"
	if got := cfg.PRDigestChannel(); got != "" {
		t.Errorf("incident off = %q", got)
	}
}
