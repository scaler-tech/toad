// Package owner picks the engineer who should own an incident ticket.
package owner

import (
	"context"
	"regexp"
	"strings"
	"time"

	"github.com/scaler-tech/toad/internal/config"
)

// Method records how an owner was chosen.
type Method string

const (
	MethodCode       Method = "code"
	MethodRelated    Method = "related"
	MethodRoundRobin Method = "round_robin"
	MethodNone       Method = "none"
)

// Decision is the outcome of owner resolution.
type Decision struct {
	Email  string
	Method Method
	Reason string
}

// Commit is one git commit touching an implicated file.
type Commit struct {
	AuthorEmail, AuthorName, Subject string
	When                             time.Time
}

// GitLog reads commits touching files since a time.
type GitLog func(ctx context.Context, repoPath string, files []string, since time.Time) ([]Commit, error)

// AssigneeLookup resolves a Linear identifier (e.g. INT-2542) to the
// assignee's email. An empty email means no assignee.
type AssigneeLookup func(ctx context.Context, identifier string) (email string, err error)

// builtinBotIdentities are Biome's git identities (email or name).
var builtinBotIdentities = []string{"hergen.dillema+toad@gmail.com", "scaler-toad"}

var linearIDRe = regexp.MustCompile(`\b[A-Z][A-Z0-9]{1,9}-\d+\b`)

// isBot reports whether a commit author is a bot or Biome itself.
func isBot(email, name string, cfg config.OwnersConfig) bool {
	if strings.HasSuffix(strings.ToLower(strings.TrimSpace(name)), "[bot]") {
		return true
	}
	for _, list := range [][]string{builtinBotIdentities, cfg.BotAuthors} {
		for _, b := range list {
			if strings.EqualFold(b, email) || strings.EqualFold(b, name) {
				return true
			}
		}
	}
	return false
}

// matchRoster returns the roster email for an active member whose Email or Git
// identities equal the given author email or name (case-insensitive).
func matchRoster(cfg config.OwnersConfig, keys ...string) (string, bool) {
	for _, m := range cfg.Roster {
		if !m.IsActive() {
			continue
		}
		for _, id := range append([]string{m.Email}, m.Git...) {
			for _, k := range keys {
				if k != "" && strings.EqualFold(id, k) {
					return m.Email, true
				}
			}
		}
	}
	return "", false
}
