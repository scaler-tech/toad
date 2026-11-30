package owner

import (
	"context"
	"math"
	"strings"
	"time"

	"github.com/scaler-tech/toad/internal/config"
)

// codeOwner returns the roster email holding at least ClearShare of the
// time-decayed commit weight (and at least MinWeight in absolute terms),
// together with its share. Bot commits are credited to the assignee of the
// first Linear issue referenced in their subject whose assignee is on the
// roster.
func codeOwner(ctx context.Context, commits []Commit, cfg config.OwnersConfig, now time.Time, lookup AssigneeLookup) (string, float64, bool) {
	weights := map[string]float64{}
	cache := map[string]string{}
	cutoff := now.Add(-time.Duration(cfg.HistoryDays) * 24 * time.Hour)
	var total float64

	for _, c := range commits {
		if cfg.HistoryDays > 0 && c.When.Before(cutoff) {
			continue
		}
		ageDays := now.Sub(c.When).Hours() / 24
		if ageDays < 0 {
			ageDays = 0
		}
		w := 1.0
		if cfg.HalfLifeDays > 0 {
			w = math.Pow(0.5, ageDays/float64(cfg.HalfLifeDays))
		}

		var email string
		var ok bool
		if isBot(c.AuthorEmail, c.AuthorName, cfg) {
			if lookup == nil {
				continue
			}
			// The subject may carry id-shaped tokens that are not issues
			// (e.g. "UTF-8"): credit the first id whose assignee is on
			// the roster.
			for _, id := range linearIDRe.FindAllString(c.Subject, -1) {
				assignee, seen := cache[id]
				if !seen {
					var err error
					assignee, err = lookup(ctx, id)
					if err != nil {
						assignee = ""
					}
					cache[id] = assignee
				}
				if assignee == "" {
					continue
				}
				if email, ok = matchRoster(cfg, strings.TrimSpace(assignee)); ok {
					break
				}
			}
		} else {
			email, ok = matchRoster(cfg, c.AuthorEmail, c.AuthorName)
		}
		if !ok {
			continue
		}
		weights[email] += w
		total += w
	}

	var top string
	var topW float64
	for e, w := range weights {
		if w > topW || (w == topW && e < top) {
			top, topW = e, w
		}
	}
	if top == "" || total == 0 || topW < cfg.MinWeight {
		return "", 0, false
	}
	share := topW / total
	if share < cfg.ClearShare {
		return "", 0, false
	}
	return top, share, true
}
