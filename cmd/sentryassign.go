package cmd

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/scaler-tech/toad/internal/config"
	"github.com/scaler-tech/toad/internal/owner"
	"github.com/scaler-tech/toad/internal/sentryassign"
)

// sentryAssigner is the Sentry write the incident flow makes: set the
// assignee of a Sentry issue to the org member with email.
type sentryAssigner interface {
	Assign(ctx context.Context, issueID, email string) error
}

// defaultSentryAssignTokenEnv holds the assign token when token_env is unset.
const defaultSentryAssignTokenEnv = "SENTRY_ASSIGN_TOKEN"

// sentryAssignTimeout bounds the assign calls for one ticket.
const sentryAssignTimeout = 20 * time.Second

// newSentryAssigner builds the assigner from config, or nil when it is off
// or its token is unset (warned).
func newSentryAssigner(cfg config.SentryAssignConfig) sentryAssigner {
	if !cfg.Enabled {
		return nil
	}
	env := cfg.TokenEnv
	if env == "" {
		env = defaultSentryAssignTokenEnv
	}
	token := strings.TrimSpace(os.Getenv(env))
	if token == "" {
		slog.Warn("incident.sentry_assign is enabled but its token is unset; not assigning Sentry issues", "env", env)
		return nil
	}
	return sentryassign.New(cfg.URL, cfg.Org, token)
}

// assignSentryIssue gives the Sentry issue the ticket's human owner, best
// effort. It returns a reply line on success, else "" (failures are logged
// only: the ticket is filed either way).
func assignSentryIssue(ctx context.Context, a sentryAssigner, issueID string, d owner.Decision) string {
	if a == nil || d.Email == "" || d.Method == owner.MethodNone {
		return ""
	}
	actx, cancel := context.WithTimeout(ctx, sentryAssignTimeout)
	defer cancel()
	if err := a.Assign(actx, issueID, d.Email); err != nil {
		if errors.Is(err, sentryassign.ErrNotMember) {
			slog.Info("sentry assign: owner is not a Sentry member, skipping", "issue", issueID, "owner", d.Email)
		} else {
			slog.Warn("sentry assign failed", "issue", issueID, "owner", d.Email, "error", err)
		}
		return ""
	}
	slog.Info("sentry issue assigned", "issue", issueID, "owner", d.Email)
	return "\n_Sentry issue assigned to " + d.Email + "_"
}
