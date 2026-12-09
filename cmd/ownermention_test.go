package cmd

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/scaler-tech/toad/internal/agent"
	"github.com/scaler-tech/toad/internal/owner"
)

func TestIncident_MentionsOwnerInSlack(t *testing.T) {
	mp := &agent.MockProvider{RunResult: &agent.RunResult{Result: incidentFindings}}
	_, _, _, deps := setupIncidentTest(t, mp, "live", 12)
	var lookups []string
	deps.slackUserByEmail = func(email string) (string, error) {
		lookups = append(lookups, email)
		return "U123", nil
	}
	deps.sentryAssigner = &fakeSentryAssigner{}

	out := runIncident(context.Background(), incidentMsg("170.1"), incidentCh, "incidents", deps, nil, nil)
	mentionAt := strings.Index(out.ReplyText, "<@U123> this ticket is yours.")
	ownerAt := strings.Index(out.ReplyText, "_owner via ")
	sentryAt := strings.Index(out.ReplyText, "_Sentry issue assigned to")
	if mentionAt < 0 || ownerAt < mentionAt || sentryAt < ownerAt {
		t.Errorf("mention must sit right above the owner line, Sentry line below:\n%s", out.ReplyText)
	}
	if len(lookups) != 1 || lookups[0] != "ana@example.com" {
		t.Errorf("lookups = %q", lookups)
	}

	// A repeat is already tracked: no second mention.
	out = runIncident(context.Background(), incidentMsg("170.2"), incidentCh, "incidents", deps, nil, nil)
	if strings.Contains(out.ReplyText, "<@") || len(lookups) != 1 {
		t.Errorf("repeat must not mention: lookups=%q reply=%s", lookups, out.ReplyText)
	}
}

func TestOwnerMentionLine(t *testing.T) {
	human := owner.Decision{Email: "ana@example.com", Method: owner.MethodCode, Reason: "code"}
	found := func(string) (string, error) { return "U1", nil }
	tests := []struct {
		name   string
		lookup func(string) (string, error)
		d      owner.Decision
		want   string
	}{
		{"mentions", found, human, "<@U1> this ticket is yours."},
		{"no lookup", nil, human, ""},
		{"no owner", found, owner.Decision{Method: owner.MethodNone, Reason: "x"}, ""},
		{"not in slack", func(string) (string, error) { return "", nil }, human, ""},
		{"lookup error", func(string) (string, error) { return "", errors.New("boom") }, human, ""},
	}
	for _, tt := range tests {
		if got := ownerMentionLine(tt.lookup, tt.d); got != tt.want {
			t.Errorf("%s: got %q, want %q", tt.name, got, tt.want)
		}
	}
}
