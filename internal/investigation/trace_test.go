package investigation

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/scaler-tech/toad/internal/agent"
)

func traceCalls() []agent.ToolCall {
	return []agent.ToolCall{
		{Name: "mcp__sentry__get_issue_details"},
		{Name: "mcp__sentry__get_event_stacktrace", IsError: true},
		{Name: "Read"}, {Name: "Grep"}, {Name: "Read"},
		{Name: "mcp__cloudwatch-prod-eu__execute_log_insights_query"},
		{Name: "Bash(gh pr view:*)"},
	}
}

func TestBuildTrace_GroupsBySource(t *testing.T) {
	tr := BuildTrace(traceCalls(), 252*time.Second, 0.84, "claude-fable-5-2")
	want := []SourceUsage{
		{Name: "code", Calls: 3, Errors: 0, Tools: []string{"Read", "Grep"}},
		{Name: "sentry", Calls: 2, Errors: 1, Tools: []string{"get_issue_details", "get_event_stacktrace"}},
		{Name: "cloudwatch-prod-eu", Calls: 1, Tools: []string{"execute_log_insights_query"}},
		{Name: "shell", Calls: 1, Tools: []string{"Bash(gh pr view:*)"}},
	}
	if !reflect.DeepEqual(tr.Sources, want) {
		t.Errorf("sources:\n got %+v\nwant %+v", tr.Sources, want)
	}
	if tr.ToolCalls != 7 || tr.ToolErrors != 1 {
		t.Errorf("totals: calls=%d errors=%d", tr.ToolCalls, tr.ToolErrors)
	}
	if tr.DurationMS != 252000 || tr.CostUSD != 0.84 || tr.Model != "claude-fable-5-2" {
		t.Errorf("meta: %+v", tr)
	}
}

func TestTraceSummary(t *testing.T) {
	got := BuildTrace(traceCalls(), 252*time.Second, 0.84, "m").Summary()
	want := "code 3 · sentry 2 (1 failed) · cloudwatch-prod-eu 1 · shell 1 — 4m12s, $0.84"
	if got != want {
		t.Errorf("got %q want %q", got, want)
	}
}

func TestTraceSummary_NoTools(t *testing.T) {
	got := BuildTrace(nil, 30*time.Second, 0.1, "m").Summary()
	if want := "no tools used — 30s, $0.10"; got != want {
		t.Errorf("got %q want %q", got, want)
	}
}

func TestBuildTrace_MetaToolsIgnored(t *testing.T) {
	calls := []agent.ToolCall{{Name: "ToolSearch"}, {Name: "TodoWrite"}, {Name: "Task"}, {Name: "Agent"}, {Name: "ExitPlanMode"}, {Name: "mcp__"}, {Name: "mcp____x"}}
	tr := BuildTrace(calls, 30*time.Second, 0.1, "m")
	if len(tr.Sources) != 0 || tr.ToolCalls != 0 || tr.ToolErrors != 0 {
		t.Errorf("meta tools counted: %+v", tr)
	}
	if got, want := tr.Summary(), "no tools used — 30s, $0.10"; got != want {
		t.Errorf("got %q want %q", got, want)
	}
}

func TestTrace_JSONKeys(t *testing.T) {
	b, err := json.Marshal(Trace{Sources: []SourceUsage{{Name: "code", Calls: 1, Tools: []string{"Read"}}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{`"sources"`, `"tool_calls"`, `"tool_errors"`, `"duration_ms"`, `"cost_usd"`, `"model"`, `"name"`, `"calls"`, `"errors"`, `"tools"`} {
		if !strings.Contains(string(b), k) {
			t.Errorf("missing %s in %s", k, b)
		}
	}
}
