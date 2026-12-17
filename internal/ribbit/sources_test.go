package ribbit

import (
	"context"
	"strings"
	"testing"

	"github.com/scaler-tech/toad/internal/agent"
	"github.com/scaler-tech/toad/internal/config"
)

func TestRespond_SourcesLineOnlyWhenToolsUsed(t *testing.T) {
	cfg := &config.Config{
		Agent:  config.AgentConfig{Model: "sonnet", ResponderModel: "opus"},
		Limits: config.LimitsConfig{TimeoutMinutes: 10},
	}

	mock := &agent.MockProvider{RunResult: &agent.RunResult{
		Result:    `{"reply":"The export job timed out at 09:12."}`,
		ToolCalls: []agent.ToolCall{{Name: "mcp__sentry__get_issue"}, {Name: "Grep"}, {Name: "Read"}},
	}}
	resp, err := New(mock, cfg, nil).Respond(context.Background(), "why did the export fail?", nil, nil, nil, "/repo", "", nil)
	if err != nil {
		t.Fatalf("Respond: %v", err)
	}
	if mock.RunCalls[0].Model != "opus" {
		t.Errorf("model = %q, want the responder model", mock.RunCalls[0].Model)
	}
	if resp.Sources != "code 2 · sentry 1" || !strings.HasSuffix(resp.Text, "_Checked: code 2 · sentry 1_") {
		t.Errorf("sources = %q, text = %q", resp.Sources, resp.Text)
	}

	mock = &agent.MockProvider{RunResult: &agent.RunResult{Result: `{"reply":"You're welcome!"}`}}
	resp, err = New(mock, cfg, nil).Respond(context.Background(), "thanks toad", nil, nil, nil, "/repo", "", nil)
	if err != nil {
		t.Fatalf("Respond: %v", err)
	}
	if resp.Sources != "" || strings.Contains(resp.Text, "Checked:") {
		t.Errorf("chat reply must have no sources line: %q", resp.Text)
	}
}
