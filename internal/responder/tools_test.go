package responder

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/scaler-tech/toad/internal/agent"
	"github.com/scaler-tech/toad/internal/config"
	"github.com/scaler-tech/toad/internal/investigation"
)

func TestRespond_UsesDataSourcesAndGitHistory(t *testing.T) {
	mock := &agent.MockProvider{RunResult: &agent.RunResult{
		Result: `{"reply":"Sentry shows 12 events since 09:00."}`,
		ToolCalls: []agent.ToolCall{
			{Name: "mcp__sentry__search_issues"},
			{Name: "mcp__sentry__get_issue"},
			{Name: "Read"},
		},
	}}
	e := New(mock, "opus", time.Minute, config.VCSConfig{Platform: "github"})
	e.SetTools(Tools{
		MCPConfigPath:   "/home/toad/.toad/mcp.json",
		AllowedMCPTools: []string{"mcp__sentry__*"},
		DataSources: func() ([]investigation.DataSource, []string) {
			return []investigation.DataSource{{Name: "sentry", Hint: "errors and traces"}}, []string{"metabase"}
		},
	})

	env, err := e.Respond(context.Background(), testConv(SurfaceSlack))
	if err != nil {
		t.Fatalf("Respond: %v", err)
	}
	opts := mock.RunCalls[0]
	if opts.MCPConfigPath != "/home/toad/.toad/mcp.json" || !slices.Contains(opts.AllowedMCPTools, "mcp__sentry__*") {
		t.Errorf("MCP not wired: path=%q tools=%v", opts.MCPConfigPath, opts.AllowedMCPTools)
	}
	if !opts.TraceTools {
		t.Error("tool calls must be traced")
	}
	for _, want := range []string{"git log", "git show", "git blame", "gh pr view"} {
		if !slices.Contains(opts.AllowedBashCommands, want) {
			t.Errorf("AllowedBashCommands missing %q: %v", want, opts.AllowedBashCommands)
		}
	}
	if !slices.Contains(opts.DeniedBashPatterns, "git * --output*") {
		t.Errorf("git write flags must be denied: %v", opts.DeniedBashPatterns)
	}
	if opts.Model != "opus" {
		t.Errorf("model = %q", opts.Model)
	}
	for _, want := range []string{"- sentry: errors and traces", "Unavailable right now: metabase", "personal data", "research it before you answer"} {
		if !strings.Contains(opts.Prompt, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
	if env.Trace == nil || env.Trace.SourcesLine() != "sentry 2 · code 1" {
		t.Errorf("trace = %+v", env.Trace)
	}
}

func TestRespond_NoDataSourcesNoSection(t *testing.T) {
	mock := &agent.MockProvider{RunResult: &agent.RunResult{Result: `{"reply":"hi"}`}}
	e := New(mock, "sonnet", time.Minute, config.VCSConfig{})
	env, err := e.Respond(context.Background(), testConv(SurfaceSlack))
	if err != nil {
		t.Fatalf("Respond: %v", err)
	}
	if strings.Contains(mock.RunCalls[0].Prompt, "## Data sources") {
		t.Error("no data sources configured: the prompt must not list a section")
	}
	if mock.RunCalls[0].MCPConfigPath != "" {
		t.Error("no tools set: no MCP config")
	}
	if env.Trace == nil || env.Trace.ToolCalls != 0 || env.Trace.SourcesLine() != "" {
		t.Errorf("trace = %+v", env.Trace)
	}
}
