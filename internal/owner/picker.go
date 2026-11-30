package owner

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/scaler-tech/toad/internal/config"
)

// Input describes the incident to find an owner for.
type Input struct {
	RepoPath string
	Files    []string
	Title    string
}

// Picker resolves an owner: code ownership, then related issues, then round robin.
type Picker struct {
	cfg    config.OwnersConfig
	git    GitLog
	lookup AssigneeLookup
	search Searcher
	store  SettingsStore
	now    func() time.Time

	// rrMu serializes the round-robin cursor read-modify-write, so
	// concurrent incidents never both read the same cursor and pick the
	// same member.
	rrMu sync.Mutex
}

// NewPicker builds a Picker. git, lookup and search may be nil to skip that step.
func NewPicker(cfg config.OwnersConfig, git GitLog, lookup AssigneeLookup, search Searcher, store SettingsStore, now func() time.Time) *Picker {
	if now == nil {
		now = time.Now
	}
	return &Picker{cfg: cfg, git: git, lookup: lookup, search: search, store: store, now: now}
}

// Pick chooses an owner. Step errors are logged and treated as "no answer".
// It never returns an inactive or non-roster email.
func (p *Picker) Pick(ctx context.Context, in Input) Decision {
	now := p.now()
	names := distinctBasenames(in.Files, 3)

	if p.git != nil && in.RepoPath != "" && len(in.Files) > 0 {
		commits, err := p.git(ctx, in.RepoPath, in.Files, now.AddDate(0, 0, -p.cfg.HistoryDays))
		if err != nil {
			slog.Warn("owner: git history failed", "error", err)
		} else if email, share, ok := codeOwner(ctx, commits, p.cfg, now, p.lookup); ok {
			if rostered, ok := matchRoster(p.cfg, email); ok {
				return Decision{
					Email:  rostered,
					Method: MethodCode,
					Reason: fmt.Sprintf("code ownership: %d%% of recent changes to %s", int(share*100+0.5), strings.Join(names, ", ")),
				}
			}
		}
	}

	terms := append([]string{}, names...)
	if in.Title != "" {
		terms = append(terms, in.Title)
	}
	if r, ok := relatedVote(ctx, terms, p.search, p.cfg, now); ok {
		shown := r.ids
		if len(shown) > 5 {
			shown = shown[:5]
		}
		return Decision{
			Email:  r.email,
			Method: MethodRelated,
			Reason: fmt.Sprintf("related issues: assignee on %d of %d similar tickets (%s)", len(r.ids), r.total, strings.Join(shown, ", ")),
		}
	}

	if p.store != nil {
		p.rrMu.Lock()
		email, err := nextInRotation(p.store, p.cfg.Roster)
		p.rrMu.Unlock()
		if err != nil {
			slog.Warn("owner: round robin failed", "error", err)
		} else if email != "" {
			return Decision{Email: email, Method: MethodRoundRobin, Reason: "round robin: no clear code or issue owner"}
		}
	}
	return Decision{Method: MethodNone, Reason: "no active roster member"}
}

// distinctBasenames returns up to max distinct file basenames in input order.
func distinctBasenames(files []string, max int) []string {
	var out []string
	seen := map[string]bool{}
	for _, f := range files {
		b := filepath.Base(f)
		if b == "" || b == "." || seen[b] {
			continue
		}
		seen[b] = true
		out = append(out, b)
		if len(out) == max {
			break
		}
	}
	return out
}
