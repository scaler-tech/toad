package responder

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/scaler-tech/toad/internal/agent"
	"github.com/scaler-tech/toad/internal/config"
	"github.com/scaler-tech/toad/internal/investigation"
)

const (
	SurfaceSlack  = "slack"
	SurfaceLinear = "linear"
)

// Message is one turn of the conversation.
type Message struct {
	Role string // "user" or "toad"
	Text string
}

// Conversation is the surface-neutral input: what was said, what toad
// already knows, and where the exchange is happening.
type Conversation struct {
	Messages []Message
	// Capabilities is surface-supplied reference material about toad itself
	// and the current request — e.g. ribbit's "about toad" blurb and triage
	// hints — that is NOT a ticket. Kept separate from TicketContext so that
	// field can genuinely mean "a ticket is in play in this conversation":
	// folding capability blurbs into TicketContext made it non-empty on
	// every Slack turn, permanently disabling buildPrompt's "no ticket is in
	// play" note (see buildPrompt's updateNote logic).
	Capabilities  string
	PriorFindings string
	TicketContext string
	Surface       string
	Repo          *config.RepoConfig
	RepoPaths     map[string]string

	// DataSources and Unavailable are set by the engine from its Tools: the
	// usable MCP servers and the configured but unhealthy ones.
	DataSources []investigation.DataSource
	Unavailable []string
}

// Tools are the data sources a responder run may use besides the code: the
// MCP servers investigations use. The zero value means code only.
type Tools struct {
	MCPConfigPath   string
	AllowedMCPTools []string
	// DataSources reports the usable servers (with their hints) and the
	// configured but unhealthy ones, read fresh for every run. nil = none.
	DataSources func() ([]investigation.DataSource, []string)
}

// gitHistoryCommands and gitDeniedPatterns mirror the investigation runner:
// read-only git history, with the flags that write or read arbitrary files
// denied (deny rules beat allow rules).
var (
	gitHistoryCommands = []string{"git log", "git show", "git blame"}
	gitDeniedPatterns  = []string{"git * --output*", "git * --contents*", "git * --ext-diff*"}
)

// Engine runs the responder agent.
type Engine struct {
	agent   agent.Provider
	model   string
	timeout time.Duration
	vcs     config.VCSConfig
	tools   Tools
}

func New(p agent.Provider, model string, timeout time.Duration, vcs config.VCSConfig) *Engine {
	return &Engine{agent: p, model: model, timeout: timeout, vcs: vcs}
}

// SetTools gives every later run the MCP data sources. Call it before the
// engine serves requests.
func (e *Engine) SetTools(t Tools) { e.tools = t }

// Respond runs one conversational turn and returns the parsed envelope. The
// envelope's Trace records the tools the run called.
func (e *Engine) Respond(ctx context.Context, conv Conversation) (*Envelope, error) {
	if e.tools.DataSources != nil {
		conv.DataSources, conv.Unavailable = e.tools.DataSources()
	}
	prompt := buildPrompt(conv)

	runOpts := agent.RunOpts{
		Prompt:              prompt,
		Model:               e.model,
		Timeout:             e.timeout,
		Permissions:         agent.PermissionReadOnly,
		MCPConfigPath:       e.tools.MCPConfigPath,
		AllowedMCPTools:     e.tools.AllowedMCPTools,
		TraceTools:          true,
		AllowedBashCommands: append([]string(nil), gitHistoryCommands...),
		DeniedBashPatterns:  gitDeniedPatterns,
	}
	if conv.Repo != nil {
		runOpts.WorkDir = conv.Repo.Path
	}
	for p := range conv.RepoPaths {
		runOpts.AdditionalDirs = append(runOpts.AdditionalDirs, p)
	}
	switch e.vcs.Platform {
	case "github":
		runOpts.AllowedBashCommands = append(runOpts.AllowedBashCommands,
			"gh pr view", "gh pr list", "gh pr diff", "gh pr checks",
			"gh issue view", "gh issue list",
			"gh search",
		)
	case "gitlab":
		runOpts.AllowedBashCommands = append(runOpts.AllowedBashCommands,
			"glab mr view", "glab mr list", "glab mr diff",
			"glab issue view", "glab issue list",
		)
	}

	result, err := e.agent.Run(ctx, runOpts)
	if err != nil {
		return nil, fmt.Errorf("responder call failed: %w", err)
	}
	// Retry once on empty output (same pattern as ribbit): the agent may
	// have spent its budget searching without emitting a final message.
	if strings.TrimSpace(result.Result) == "" {
		slog.Warn("responder empty, retrying once")
		result, err = e.agent.Run(ctx, runOpts)
		if err != nil {
			return nil, fmt.Errorf("responder retry failed: %w", err)
		}
		if strings.TrimSpace(result.Result) == "" {
			return nil, fmt.Errorf("agent returned empty result after retry")
		}
	}

	env := ParseEnvelope(result.Result)
	env.Trace = investigation.BuildTrace(result.ToolCalls, result.Duration, result.CostUSD, e.model)
	return env, nil
}
