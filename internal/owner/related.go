package owner

import (
	"context"
	"log/slog"
	"sort"
	"time"

	"github.com/scaler-tech/toad/internal/config"
	"github.com/scaler-tech/toad/internal/issuetracker"
)

// relatedSearchLimit caps results fetched per search term.
const relatedSearchLimit = 20

// Searcher runs a full-text issue search (issuetracker.Tracker.SearchIssues).
type Searcher func(ctx context.Context, term string, limit int) ([]issuetracker.IssueSummary, error)

// relatedResult describes the related-issue vote.
type relatedResult struct {
	email string
	ids   []string // sorted identifiers assigned to email
	total int      // roster-assigned matches across all assignees
}

// relatedOwner finds the active roster member assigned to most issues similar
// to the incident. It is clear when the top member has at least 2 matches and
// more than half of the roster-assigned matches. A search error for one term
// is logged and that term skipped.
func relatedOwner(ctx context.Context, terms []string, search Searcher, cfg config.OwnersConfig, now time.Time) (string, int, bool) {
	r, ok := relatedVote(ctx, terms, search, cfg, now)
	if !ok {
		return "", 0, false
	}
	return r.email, len(r.ids), true
}

func relatedVote(ctx context.Context, terms []string, search Searcher, cfg config.OwnersConfig, now time.Time) (relatedResult, bool) {
	if search == nil {
		return relatedResult{}, false
	}
	cutoff := now.AddDate(0, 0, -cfg.RelatedDays)
	seen := map[string]bool{}
	byEmail := map[string][]string{}
	total := 0
	for _, term := range terms {
		if term == "" {
			continue
		}
		hits, err := search(ctx, term, relatedSearchLimit)
		if err != nil {
			slog.Warn("related issue search failed", "term", term, "error", err)
			continue
		}
		for _, h := range hits {
			if seen[h.Identifier] {
				continue
			}
			seen[h.Identifier] = true
			if cfg.RelatedDays > 0 && h.UpdatedAt.Before(cutoff) {
				continue
			}
			email, ok := matchRoster(cfg, h.AssigneeEmail)
			if !ok {
				continue
			}
			byEmail[email] = append(byEmail[email], h.Identifier)
			total++
		}
	}
	var best string
	for email, ids := range byEmail {
		if len(ids) > len(byEmail[best]) || (len(ids) == len(byEmail[best]) && email < best) {
			best = email
		}
	}
	ids := byEmail[best]
	if len(ids) < 2 || float64(len(ids)) <= float64(total)/2 {
		return relatedResult{}, false
	}
	sort.Strings(ids)
	return relatedResult{email: best, ids: ids, total: total}, true
}
