package investigation

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/scaler-tech/toad/internal/agent"
)

// Trace records what an investigation actually did: which sources it called
// and how often. Toad sets it from the recorded tool calls; model output can
// never set it (ParseFindings clears it).
type Trace struct {
	Sources    []SourceUsage `json:"sources"`
	ToolCalls  int           `json:"tool_calls"`
	ToolErrors int           `json:"tool_errors"`
	DurationMS int64         `json:"duration_ms"`
	CostUSD    float64       `json:"cost_usd"`
	Model      string        `json:"model"`
}

// SourceUsage is the use of one source (code, shell, or one MCP server).
type SourceUsage struct {
	Name   string   `json:"name"`
	Calls  int      `json:"calls"`
	Errors int      `json:"errors"`
	Tools  []string `json:"tools"` // distinct tool names, first-seen order
}

// sourceAndTool maps a raw tool name to its source and display tool name.
func sourceAndTool(name string) (source, tool string) {
	if rest, ok := strings.CutPrefix(name, "mcp__"); ok {
		if server, t, found := strings.Cut(rest, "__"); found {
			return server, t
		}
		return rest, rest
	}
	switch {
	case name == "Bash" || strings.HasPrefix(name, "Bash("):
		return "shell", name
	case name == "Read" || name == "Glob" || name == "Grep":
		return "code", name
	}
	return name, name
}

// isMetaTool reports tools that are not data sources: toad's own
// bookkeeping tools and an mcp__ name with no server part.
func isMetaTool(name string) bool {
	switch name {
	case "ToolSearch", "TodoWrite", "Task", "Agent", "ExitPlanMode":
		return true
	}
	if rest, ok := strings.CutPrefix(name, "mcp__"); ok {
		server, _, _ := strings.Cut(rest, "__")
		return server == ""
	}
	return false
}

// BuildTrace groups tool calls per source. Sources sort by calls (desc),
// then name.
func BuildTrace(calls []agent.ToolCall, duration time.Duration, costUSD float64, model string) *Trace {
	kept := make([]agent.ToolCall, 0, len(calls))
	for _, c := range calls {
		if !isMetaTool(c.Name) {
			kept = append(kept, c)
		}
	}
	calls = kept
	t := &Trace{
		ToolCalls:  len(calls),
		DurationMS: duration.Milliseconds(),
		CostUSD:    costUSD,
		Model:      model,
	}
	idx := map[string]*SourceUsage{}
	for _, c := range calls {
		src, tool := sourceAndTool(c.Name)
		u := idx[src]
		if u == nil {
			u = &SourceUsage{Name: src}
			idx[src] = u
		}
		u.Calls++
		if c.IsError {
			u.Errors++
			t.ToolErrors++
		}
		seen := false
		for _, have := range u.Tools {
			if have == tool {
				seen = true
				break
			}
		}
		if !seen {
			u.Tools = append(u.Tools, tool)
		}
	}
	for _, u := range idx {
		t.Sources = append(t.Sources, *u)
	}
	sort.Slice(t.Sources, func(i, j int) bool {
		if t.Sources[i].Calls != t.Sources[j].Calls {
			return t.Sources[i].Calls > t.Sources[j].Calls
		}
		return t.Sources[i].Name < t.Sources[j].Name
	})
	return t
}

// SourcesLine renders only the per-source call counts ("sentry 2 · code 5"),
// "" when no tool was called.
func (t *Trace) SourcesLine() string {
	parts := make([]string, 0, len(t.Sources))
	for _, s := range t.Sources {
		p := fmt.Sprintf("%s %d", s.Name, s.Calls)
		if s.Errors > 0 {
			p += fmt.Sprintf(" (%d failed)", s.Errors)
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, " · ")
}

// Summary renders one line for Slack and the ticket.
func (t *Trace) Summary() string {
	d := time.Duration(t.DurationMS) * time.Millisecond
	var dur string
	if d < time.Minute {
		dur = fmt.Sprintf("%ds", int(d.Round(time.Second)/time.Second))
	} else {
		dur = d.Round(time.Second).String()
	}
	tail := fmt.Sprintf("%s, $%.2f", dur, t.CostUSD)
	if len(t.Sources) == 0 {
		return "no tools used — " + tail
	}
	return t.SourcesLine() + " — " + tail
}
