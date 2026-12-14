package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/scaler-tech/toad/internal/config"
	"github.com/scaler-tech/toad/internal/issuetracker"
	"github.com/scaler-tech/toad/internal/state"
	"github.com/scaler-tech/toad/internal/ticket"
)

// prDigestLastDateSetting holds the UTC date (YYYY-MM-DD) of the last PR
// digest run, so it runs once per weekday across restarts.
const prDigestLastDateSetting = "pr_digest_last_date"

// prDigestWindow bounds which incident tickets the digest checks: those filed
// in the last 60 days.
const prDigestWindow = 60 * 24 * time.Hour

// prDigestTick is how often the scheduler checks whether the digest is due.
const prDigestTick = 10 * time.Minute

// prInfo is the PR state the digest needs.
type prInfo struct {
	State     string    `json:"state"` // OPEN, MERGED, CLOSED
	IsDraft   bool      `json:"isDraft"`
	CreatedAt time.Time `json:"createdAt"`
	Title     string    `json:"title"`
	Number    int       `json:"number"`
}

// prLookup fetches a pull request by URL.
type prLookup func(ctx context.Context, url string) (*prInfo, error)

// ghPRLookup reads a pull request with the gh CLI (read-only).
func ghPRLookup(ctx context.Context, url string) (*prInfo, error) {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, "gh", "pr", "view", url, "--json", "state,isDraft,createdAt,title,number").Output()
	if err != nil {
		return nil, fmt.Errorf("gh pr view %s: %w", url, err)
	}
	var info prInfo
	if err := json.Unmarshal(out, &info); err != nil {
		return nil, fmt.Errorf("parsing gh pr view %s: %w", url, err)
	}
	return &info, nil
}

// prDigest builds and posts the daily list of incident tickets that wait on
// a human: a PR open for more than MinAgeHours, or a delegated ticket with
// no PR after that long.
type prDigest struct {
	db        *state.DB
	tracker   issuetracker.Tracker
	lookupPR  prLookup
	slackUser func(email string) (string, error) // nil = no mentions
	post      func(channel, text string) (string, error)
	channel   string
	cfg       config.PRDigestConfig
	now       func() time.Time
}

type stalePR struct {
	issueID, url, title, assignee string
	number                        int
	age                           time.Duration
	draft                         bool
}

type waitingTicket struct {
	issueID, url, assignee string
	age                    time.Duration
}

func (d *prDigest) minAge() time.Duration {
	if d.cfg.MinAgeHours <= 0 {
		return 24 * time.Hour
	}
	return time.Duration(d.cfg.MinAgeHours) * time.Hour
}

// due reports whether the digest should run at now: a weekday, at or after
// HourUTC, and not yet run on this UTC date.
func (d *prDigest) due(now time.Time) bool {
	now = now.UTC()
	if now.Weekday() == time.Saturday || now.Weekday() == time.Sunday || now.Hour() < d.cfg.HourUTC {
		return false
	}
	last, err := d.db.GetSetting(prDigestLastDateSetting)
	if err != nil {
		slog.Warn("pr digest: reading last run date failed", "error", err)
		return false
	}
	return last != now.Format(time.DateOnly)
}

// run posts the digest (nothing when no ticket waits) and records the date.
func (d *prDigest) run(ctx context.Context) {
	now := d.now()
	text, err := d.build(ctx, now)
	if err != nil {
		slog.Warn("pr digest: building failed", "error", err)
		return
	}
	if text != "" {
		if _, err := d.post(d.channel, text); err != nil {
			slog.Warn("pr digest: posting failed", "channel", d.channel, "error", err)
			return
		}
		slog.Info("pr digest posted", "channel", d.channel)
	} else {
		slog.Info("pr digest: nothing waits, not posting")
	}
	if err := d.db.SetSetting(prDigestLastDateSetting, now.UTC().Format(time.DateOnly)); err != nil {
		slog.Warn("pr digest: saving run date failed", "error", err)
	}
}

// build returns the digest text, or "" when no ticket waits.
func (d *prDigest) build(ctx context.Context, now time.Time) (string, error) {
	entries, err := d.db.RecentTicketIndex(2000)
	if err != nil {
		return "", fmt.Errorf("listing ticket index: %w", err)
	}
	minAge := d.minAge()
	seen := map[string]bool{}
	var prs []stalePR
	var waiting []waitingTicket
	for _, e := range entries {
		if e.Source != string(ticket.SourceIncident) || seen[e.IssueID] || now.Sub(e.CreatedAt) > prDigestWindow {
			continue
		}
		seen[e.IssueID] = true
		status, err := d.tracker.GetIssueStatus(ctx, &issuetracker.IssueRef{Provider: "linear", ID: e.IssueID, URL: e.IssueURL})
		if err != nil || status == nil {
			slog.Warn("pr digest: issue status failed, skipping", "issue", e.IssueID, "error", err)
			continue
		}
		if status.IsDone() {
			continue
		}
		assignee := d.mention(status.AssigneeEmail, status.AssigneeName)
		if len(status.PRURLs) == 0 {
			if status.DelegateName != "" && now.Sub(e.CreatedAt) >= minAge {
				waiting = append(waiting, waitingTicket{issueID: e.IssueID, url: e.IssueURL, assignee: assignee, age: now.Sub(e.CreatedAt)})
			}
			continue
		}
		for _, url := range status.PRURLs {
			info, err := d.lookupPR(ctx, url)
			if err != nil {
				slog.Warn("pr digest: PR lookup failed, skipping", "pr", url, "error", err)
				continue
			}
			if !strings.EqualFold(info.State, "OPEN") || now.Sub(info.CreatedAt) < minAge {
				continue
			}
			prs = append(prs, stalePR{issueID: e.IssueID, url: url, title: info.Title, assignee: assignee,
				number: info.Number, age: now.Sub(info.CreatedAt), draft: info.IsDraft})
		}
	}
	if len(prs) == 0 && len(waiting) == 0 {
		return "", nil
	}
	sort.Slice(prs, func(i, j int) bool { return prs[i].age > prs[j].age })
	sort.Slice(waiting, func(i, j int) bool { return waiting[i].age > waiting[j].age })

	var b strings.Builder
	if len(prs) > 0 {
		fmt.Fprintf(&b, ":hourglass_flowing_sand: *Incident PRs open for more than %s* (%d)\n", ageText(minAge), len(prs))
		for _, p := range prs {
			draft := ""
			if p.draft {
				draft = " (draft)"
			}
			fmt.Fprintf(&b, "• %s <%s|#%d> %s · open %s%s · %s\n", p.assignee, p.url, p.number, p.issueID, ageText(p.age), draft, trimTitle(p.title))
		}
	}
	if len(waiting) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, ":robot_face: *Delegated incident tickets with no PR after %s* (%d)\n", ageText(minAge), len(waiting))
		for _, w := range waiting {
			fmt.Fprintf(&b, "• %s <%s|%s> · filed %s ago\n", w.assignee, w.url, w.issueID, ageText(w.age))
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// mention is the Slack mention for an assignee, else their name.
func (d *prDigest) mention(email, name string) string {
	if email != "" && d.slackUser != nil {
		if id, err := d.slackUser(email); err != nil {
			slog.Warn("pr digest: slack lookup failed", "email", email, "error", err)
		} else if id != "" {
			return "<@" + id + ">"
		}
	}
	if name != "" {
		return name
	}
	return "_unassigned_"
}

// ageText renders a duration in whole days ("1 day", "12 days"), or hours
// below a day.
func ageText(d time.Duration) string {
	if d < 24*time.Hour {
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	days := int(d.Hours() / 24)
	if days == 1 {
		return "1 day"
	}
	return fmt.Sprintf("%d days", days)
}

func trimTitle(s string) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > 90 {
		return string(r[:89]) + "…"
	}
	return s
}

// runPRDigest checks every prDigestTick whether the digest is due and runs
// it. It returns when ctx ends.
func runPRDigest(ctx context.Context, d *prDigest) {
	ticker := time.NewTicker(prDigestTick)
	defer ticker.Stop()
	for {
		if d.due(d.now()) {
			d.run(ctx)
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}
