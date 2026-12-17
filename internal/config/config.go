// Package config loads and validates YAML configuration with cascading defaults.
package config

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/scaler-tech/toad/internal/toadpath"
	"gopkg.in/yaml.v3"
)

type Config struct {
	Slack        SlackConfig        `yaml:"slack"`
	Repos        ReposConfig        `yaml:"repos"`
	Limits       LimitsConfig       `yaml:"limits"`
	Triage       TriageConfig       `yaml:"triage"`
	Claude       ClaudeConfig       `yaml:"claude"` // Deprecated: use Agent.Model and Agent.AppendSystemPrompt
	Digest       DigestConfig       `yaml:"digest"`
	IssueTracker IssueTrackerConfig `yaml:"issue_tracker"`
	LinearAgent  LinearAgentConfig  `yaml:"linear_agent"`
	VCS          VCSConfig          `yaml:"vcs"`
	Agent        AgentConfig        `yaml:"agent"`
	Log          LogConfig          `yaml:"log"`
	MCP          MCPConfig          `yaml:"mcp"`
	Intake       IntakeConfig       `yaml:"intake"`
	Ticket       TicketConfig       `yaml:"ticket"`
	ReleaseNotes ReleaseNotesConfig `yaml:"release_notes"`
	Incident     IncidentConfig     `yaml:"incident"`
}

type SlackConfig struct {
	AppToken string   `yaml:"app_token"`
	BotToken string   `yaml:"bot_token"`
	Channels []string `yaml:"channels"`
	Triggers Triggers `yaml:"triggers"`
}

type Triggers struct {
	Keywords []string `yaml:"keywords"`
}

type ReposConfig struct {
	SyncMinutes int          `yaml:"sync_minutes"` // periodic git fetch interval; 0 = disabled, default 10
	List        []RepoConfig `yaml:"list"`
}

type RepoConfig struct {
	Name          string     `yaml:"name"`
	Path          string     `yaml:"path"`
	Description   string     `yaml:"description"`
	Primary       bool       `yaml:"primary"`
	DefaultBranch string     `yaml:"default_branch"`
	VCS           *VCSConfig `yaml:"vcs"` // optional, overrides global VCS config
}

type LimitsConfig struct {
	MaxConcurrent  int `yaml:"max_concurrent"`
	TimeoutMinutes int `yaml:"timeout_minutes"`
}

type TriageConfig struct {
	Model string `yaml:"model"`
}

type ClaudeConfig struct {
	Model              string `yaml:"model"`
	AppendSystemPrompt string `yaml:"append_system_prompt"`
}

type DigestConfig struct {
	Enabled                bool     `yaml:"enabled"`                  // default: false (opt-in)
	BatchMinutes           int      `yaml:"batch_minutes"`            // default: 5
	MinConfidence          float64  `yaml:"min_confidence"`           // default: 0.8
	MaxAutoSpawnHour       int      `yaml:"max_auto_spawn_hour"`      // default: 3
	AllowedCategories      []string `yaml:"allowed_categories"`       // default: ["bug"]
	MaxEstSize             string   `yaml:"max_est_size"`             // default: "medium"
	MaxChunkSize           int      `yaml:"max_chunk_size"`           // default: 50
	ChunkTimeoutSecs       int      `yaml:"chunk_timeout_secs"`       // default: 120
	InvestigateTimeoutSecs int      `yaml:"investigate_timeout_secs"` // default: 600 (10 min)
	BotList                []string `yaml:"bot_list"`                 // only these bot IDs trigger outreach (empty = all bots)
}

type IssueTrackerConfig struct {
	Enabled          bool   `yaml:"enabled"`
	Provider         string `yaml:"provider"`
	APIToken         string `yaml:"api_token"`
	TeamID           string `yaml:"team_id"`
	CreateIssues     bool   `yaml:"create_issues"`
	BugLabelID       string `yaml:"bug_label_id"`
	FeatureLabelID   string `yaml:"feature_label_id"`
	RespectAssignees bool   `yaml:"respect_assignees"` // defer to ticket assignee instead of spawning
	StaleDays        int    `yaml:"stale_days"`        // assignments older than this are ignored (default: 7)
}

// LinearAgentConfig controls the polled Linear agent-session flow
// (mentions/delegations answered with investigations).
type LinearAgentConfig struct {
	Enabled     bool `yaml:"enabled"`      // default: true (needs a connected app token to start)
	PollSeconds int  `yaml:"poll_seconds"` // default: 15, min 5
}

type VCSConfig struct {
	Platform     string   `yaml:"platform"`      // "github" (default), "gitlab"
	Host         string   `yaml:"host"`          // optional: self-hosted GitLab hostname
	BotUsernames []string `yaml:"bot_usernames"` // usernames to treat as bots (GitLab)
}

type AgentConfig struct {
	Platform           string                     `yaml:"platform"`             // "claude" (default)
	Model              string                     `yaml:"model"`                // default: "sonnet"
	ResponderModel     string                     `yaml:"responder_model"`      // questions (Slack, Linear sessions); "" = Model
	AppendSystemPrompt string                     `yaml:"append_system_prompt"` // extra instructions for all agent runs
	MCPServers         map[string]MCPServerConfig `yaml:"mcp_servers"`
	FallbackAPIKeyEnv  string                     `yaml:"fallback_api_key_env"`
	MCPAlertChannel    string                     `yaml:"mcp_alert_channel"` // channel NAME; "" = no alerts
}

type LogConfig struct {
	Level string `yaml:"level"`
	File  string `yaml:"file"`
}

type MCPConfig struct {
	Enabled      bool     `yaml:"enabled"`
	Host         string   `yaml:"host"`
	Port         int      `yaml:"port"`
	TLS          bool     `yaml:"tls"`
	CertFile     string   `yaml:"cert_file"`      // required when tls is true
	KeyFile      string   `yaml:"key_file"`       // required when tls is true
	TokenTTLDays int      `yaml:"token_ttl_days"` // MCP token lifetime in days; 0 = no expiry (default 90)
	Devs         []string `yaml:"devs"`
	Message      string   `yaml:"message"` // optional message included in the connect DM
}

type IntakeConfig struct {
	BotAllowlist []string `yaml:"bot_allowlist"` // Slack BotIDs allowed into triage
}

type TicketConfig struct {
	AutoFile           bool    `yaml:"auto_file"`
	AutoFileConfidence float64 `yaml:"auto_file_confidence"` // default 0.85
	TriageStateID      string  `yaml:"triage_state_id"`
}

// ReleaseNotesConfig controls the auto-announcement toad posts to Slack when
// it starts up running a new version. There is no separate enabled flag — a
// non-empty Channel enables the feature; the empty default disables it.
type ReleaseNotesConfig struct {
	Channel string `yaml:"channel"` // channel NAME (not ID); empty disables the feature
}

// IncidentConfig controls the incident flow: every alert in a configured
// incident channel gets a root-cause investigation, a Linear ticket and an owner.
// Incident modes (incident.mode).
const (
	IncidentModeOff    = "off"
	IncidentModeShadow = "shadow"
	IncidentModeLive   = "live"
)

type IncidentConfig struct {
	Mode       string                     `yaml:"mode"`     // IncidentModeOff (default) | IncidentModeShadow | IncidentModeLive
	Channels   map[string]IncidentChannel `yaml:"channels"` // key = channel NAME
	Model      string                     `yaml:"model"`    // default "claude-fable-5-2"
	TimeoutMin int                        `yaml:"timeout_minutes"`
	MaxPerHour int                        `yaml:"max_per_hour"`
	Owners     OwnersConfig               `yaml:"owners"`
	Delegate   DelegateConfig             `yaml:"delegate"`
	// SentryAssign sets the Sentry issue's assignee to the ticket owner.
	SentryAssign SentryAssignConfig `yaml:"sentry_assign"`
	// PRDigest is the daily Slack list of incident PRs waiting for review.
	PRDigest PRDigestConfig `yaml:"pr_digest"`
}

// PRDigestConfig controls the weekday digest of incident tickets whose PR is
// open for more than MinAgeHours, or that are delegated with no PR yet. It
// runs only when the incident flow is on.
type PRDigestConfig struct {
	// Channel is the channel NAME to post in; empty = release_notes.channel,
	// "off" = no digest.
	Channel     string `yaml:"channel"`
	HourUTC     int    `yaml:"hour_utc"`      // post at or after this UTC hour, Monday to Friday; default 8
	MinAgeHours int    `yaml:"min_age_hours"` // list a PR open at least this long; default 24
}

// PRDigestChannel is the channel the PR digest posts in, or "" when it is off.
func (c *Config) PRDigestChannel() string {
	ch := strings.TrimSpace(c.Incident.PRDigest.Channel)
	switch {
	case c.Incident.Mode == "" || c.Incident.Mode == "off" || strings.EqualFold(ch, "off"):
		return ""
	case ch == "":
		return strings.TrimSpace(c.ReleaseNotes.Channel)
	}
	return ch
}

// SentryAssignConfig controls assigning the Sentry issue of a newly filed
// incident ticket to the ticket's human owner (matched by email among the
// org's Sentry members). Best effort: a failure never blocks filing.
type SentryAssignConfig struct {
	Enabled  bool   `yaml:"enabled"`
	URL      string `yaml:"url"`       // Sentry base URL, default "https://sentry.io" (e.g. "https://us.sentry.io")
	Org      string `yaml:"org"`       // organization slug, required when enabled
	TokenEnv string `yaml:"token_env"` // env var holding a token with event:write + member:read, default "SENTRY_ASSIGN_TOKEN"
}

// IncidentChannel maps an incident channel to a Linear team and optional project.
type IncidentChannel struct {
	Team    string `yaml:"team"` // Linear team key/name
	Project string `yaml:"project"`
}

// OwnersConfig tunes owner resolution for incident tickets.
type OwnersConfig struct {
	Roster       []RosterMember `yaml:"roster"`
	BotAuthors   []string       `yaml:"bot_authors"`
	HistoryDays  int            `yaml:"history_days"`
	HalfLifeDays int            `yaml:"half_life_days"`
	ClearShare   float64        `yaml:"clear_share"`
	MinWeight    float64        `yaml:"min_weight"`
	RelatedDays  int            `yaml:"related_days"`
}

// RosterMember is an assignable person: Linear email plus git identities.
type RosterMember struct {
	Email  string   `yaml:"email"`  // Linear email
	Git    []string `yaml:"git"`    // git author emails and/or names
	Active *bool    `yaml:"active"` // nil = true
}

// IsActive reports whether the member can be assigned (nil Active means yes).
func (m RosterMember) IsActive() bool { return m.Active == nil || *m.Active }

// DelegateConfig controls handing incident tickets to a Linear agent.
// It has no confidence threshold: the decision rests on the findings (a
// proposed solution and code evidence that exists), not on a model score.
// An old delegate.min_confidence key in a config file is ignored.
type DelegateConfig struct {
	Enabled bool   `yaml:"enabled"`
	Agent   string `yaml:"agent"`
}

// IsIncidentChannel returns the channel's config when name is an incident
// channel. Always false when the incident flow is off.
func (c IncidentConfig) IsIncidentChannel(name string) (IncidentChannel, bool) {
	if c.Mode == IncidentModeOff {
		return IncidentChannel{}, false
	}
	ch, ok := c.Channels[name]
	return ch, ok
}

type MCPServerConfig struct {
	URL          string            `yaml:"url"`
	Command      string            `yaml:"command"`
	Args         []string          `yaml:"args"`
	Env          map[string]string `yaml:"env"`            // values may contain ${VAR}
	Headers      map[string]string `yaml:"headers"`        // values may contain ${VAR}
	AuthTokenEnv string            `yaml:"auth_token_env"` // Bearer shorthand
	AllowedTools []string          `yaml:"allowed_tools"`  // bare tool names; empty = all (warned)
	Hint         string            `yaml:"hint"`           // one-paragraph usage guidance for the prompt
}

func defaults() *Config {
	home, _ := toadpath.Home()

	return &Config{
		Repos: ReposConfig{
			SyncMinutes: 10,
		},
		Slack: SlackConfig{
			Triggers: Triggers{
				Keywords: []string{"toad fix", "toad help"},
			},
		},
		Limits: LimitsConfig{
			MaxConcurrent:  2,
			TimeoutMinutes: 10,
		},
		Triage: TriageConfig{
			Model: "haiku",
		},
		Claude: ClaudeConfig{}, // deprecated, kept for YAML backward compat
		Digest: DigestConfig{
			Enabled:                false,
			BatchMinutes:           5,
			MinConfidence:          0.8,
			MaxAutoSpawnHour:       3,
			AllowedCategories:      []string{"bug"},
			MaxEstSize:             "medium",
			MaxChunkSize:           50,
			ChunkTimeoutSecs:       120,
			InvestigateTimeoutSecs: 600,
		},
		IssueTracker: IssueTrackerConfig{
			Enabled:   false,
			Provider:  "linear",
			StaleDays: 7,
		},
		LinearAgent: LinearAgentConfig{
			Enabled:     true,
			PollSeconds: 15,
		},
		VCS: VCSConfig{
			Platform: "github",
		},
		Agent: AgentConfig{
			Platform: "claude",
			Model:    "sonnet",
		},
		Log: LogConfig{
			Level: "info",
			File:  filepath.Join(home, "toad.log"),
		},
		MCP: MCPConfig{
			Enabled:      false,
			Host:         "localhost",
			Port:         8099,
			TokenTTLDays: 90,
		},
		Ticket: TicketConfig{
			AutoFile:           true,
			AutoFileConfidence: 0.85,
		},
		Incident: IncidentConfig{
			Mode:       IncidentModeOff,
			Model:      "claude-fable-5-2",
			TimeoutMin: 15,
			MaxPerHour: 12,
			Owners: OwnersConfig{
				HistoryDays:  365,
				HalfLifeDays: 90,
				ClearShare:   0.5,
				MinWeight:    1.0,
				RelatedDays:  180,
			},
			Delegate: DelegateConfig{
				Agent: "Biome",
			},
			PRDigest: PRDigestConfig{HourUTC: 8, MinAgeHours: 24},
		},
	}
}

// Load reads configuration from YAML files and environment variables.
// Loading order: defaults → ~/.toad/config.yaml → .toad.yaml → env vars → apply repo defaults
func Load() (*Config, error) {
	cfg := defaults()

	home, _ := toadpath.Home()
	globalPath := filepath.Join(home, "config.yaml")
	if err := loadFile(cfg, globalPath); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("loading global config: %w", err)
	}

	if err := loadFile(cfg, ".toad.yaml"); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("loading project config: %w", err)
	}

	applyEnv(cfg)

	// Migrate deprecated claude: section to agent: — only apply when the
	// agent field is still at its default so an explicit agent: block wins.
	agentDefaults := AgentConfig{Model: "sonnet"}
	if cfg.Claude.Model != "" && cfg.Agent.Model == agentDefaults.Model {
		cfg.Agent.Model = cfg.Claude.Model
	}
	if cfg.Claude.AppendSystemPrompt != "" && cfg.Agent.AppendSystemPrompt == "" {
		cfg.Agent.AppendSystemPrompt = cfg.Claude.AppendSystemPrompt
	}

	// linear_agent.poll_seconds has a floor of 5s — anything lower risks
	// hammering the Linear API on every tick for no real latency benefit.
	if cfg.LinearAgent.PollSeconds < 5 {
		cfg.LinearAgent.PollSeconds = 5
	}

	// Apply defaults and normalize paths for individual repos
	for i := range cfg.Repos.List {
		if cfg.Repos.List[i].DefaultBranch == "" {
			cfg.Repos.List[i].DefaultBranch = "main"
		}
		if cfg.Repos.List[i].Path != "" {
			cfg.Repos.List[i].Path, _ = filepath.Abs(cfg.Repos.List[i].Path)
		}
	}

	// ticket.auto_file defaults to true, but issuetracker.NewTracker returns
	// a NoopTracker (which can never create issues) whenever the tracker
	// isn't enabled/configured to create issues — also the default. Left
	// alone, the first CTA click / escalation on a stock
	// install would reach ticket.Engine.file() with a tracker that can't file
	// anything (mitigated there too, but that's belt-and-suspenders — this is
	// the config-level fix). We can't tell an explicit `auto_file: true` from
	// the untouched default, so a hard validation error would break every
	// tracker-less install at boot; downgrading with a warning is the safe
	// choice for both cases.
	if cfg.Ticket.AutoFile && !trackerCanCreateIssues(cfg.IssueTracker) {
		slog.Warn("ticket.auto_file is enabled but the issue tracker cannot create issues " +
			"(issue_tracker.enabled and issue_tracker.create_issues must both be true) — " +
			"downgrading ticket.auto_file to false")
		cfg.Ticket.AutoFile = false
	}

	return cfg, nil
}

// trackerCanCreateIssues reports whether the issue tracker NewTracker would
// build from cfg is capable of creating issues — mirrors
// issuetracker.NewTracker/LinearTracker.ShouldCreateIssues' logic without an
// import (internal/issuetracker already imports internal/config, so the
// reverse import would cycle).
func trackerCanCreateIssues(cfg IssueTrackerConfig) bool {
	return cfg.Enabled && cfg.Provider == "linear" && cfg.CreateIssues
}

func loadFile(cfg *Config, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return yaml.Unmarshal(data, cfg)
}

func applyEnv(cfg *Config) {
	if v := os.Getenv("TOAD_SLACK_APP_TOKEN"); v != "" {
		cfg.Slack.AppToken = v
	}
	if v := os.Getenv("TOAD_SLACK_BOT_TOKEN"); v != "" {
		cfg.Slack.BotToken = v
	}
	if v := os.Getenv("TOAD_LINEAR_API_TOKEN"); v != "" {
		cfg.IssueTracker.APIToken = v
	}
	// TOAD_GITLAB_HOST sets the global VCS host for self-hosted GitLab.
	// Per-repo host overrides must be set via YAML (repos[].vcs.host).
	if v := os.Getenv("TOAD_GITLAB_HOST"); v != "" {
		cfg.VCS.Host = v
	}
	if v := os.Getenv("TOAD_LOG_LEVEL"); v != "" {
		cfg.Log.Level = v
	}
}

// Validate checks that required configuration is present.
// It ensures repos are normalized before validation.
func Validate(cfg *Config) error {
	if cfg.Slack.AppToken == "" {
		return fmt.Errorf("slack app_token is required (set in .toad.yaml or TOAD_SLACK_APP_TOKEN env)")
	}
	if cfg.Slack.BotToken == "" {
		return fmt.Errorf("slack bot_token is required (set in .toad.yaml or TOAD_SLACK_BOT_TOKEN env)")
	}
	validPlatforms := map[string]bool{"github": true, "gitlab": true}
	if cfg.VCS.Platform != "" && !validPlatforms[strings.ToLower(cfg.VCS.Platform)] {
		return fmt.Errorf("unsupported VCS platform %q — supported: github, gitlab", cfg.VCS.Platform)
	}
	cfg.VCS.Platform = strings.ToLower(cfg.VCS.Platform)
	validAgentPlatforms := map[string]bool{"claude": true}
	agentPlatform := strings.ToLower(cfg.Agent.Platform)
	if agentPlatform == "" {
		agentPlatform = "claude"
	}
	if !validAgentPlatforms[agentPlatform] {
		return fmt.Errorf("unsupported agent platform %q — supported: claude", cfg.Agent.Platform)
	}
	cfg.Agent.Platform = agentPlatform
	if err := ValidateRepos(cfg); err != nil {
		return err
	}
	if cfg.IssueTracker.Enabled && cfg.IssueTracker.CreateIssues {
		// The api_token check lived here previously, but a missing api_token
		// is not fatal on its own: the OAuth app identity (toad linear
		// connect) may be connected instead, and only the daemon can see the
		// stored OAuth token (it lives in the state DB, opened after
		// Validate runs). See cmd/root.go, right after state.OpenDB().
		if cfg.IssueTracker.TeamID == "" {
			return fmt.Errorf("issue_tracker.team_id is required when create_issues is enabled")
		}
	}
	// Validate MCPServerConfig entries (agent.mcp_servers — the outbound
	// client config used to reach MCP servers from agent runs; distinct from
	// the mcp: section, which configures toad's own inbound MCP server).
	for name, mcp := range cfg.Agent.MCPServers {
		// Names and tools become --allowedTools entries
		// (mcp__<server>__<tool>); anything outside this charset (e.g.
		// "a,Bash") could smuggle extra tool grants into that list.
		if !mcpIdentRe.MatchString(name) {
			return fmt.Errorf("agent.mcp_servers.%q: name must match %s", name, mcpIdentRe)
		}
		for _, tool := range mcp.AllowedTools {
			if !mcpIdentRe.MatchString(tool) {
				return fmt.Errorf("agent.mcp_servers.%s: allowed_tools entry %q must match %s", name, tool, mcpIdentRe)
			}
		}
		if mcp.URL == "" && mcp.Command == "" {
			return fmt.Errorf("agent.mcp_servers.%s: url or command required", name)
		}
		if mcp.URL != "" && mcp.Command != "" {
			return fmt.Errorf("agent.mcp_servers.%s: url and command are mutually exclusive", name)
		}
		if mcp.URL != "" && (len(mcp.Args) > 0 || len(mcp.Env) > 0) {
			return fmt.Errorf("agent.mcp_servers.%s: args/env require command", name)
		}
		if mcp.Command != "" && len(mcp.Headers) > 0 {
			return fmt.Errorf("agent.mcp_servers.%s: headers require url", name)
		}
		if mcp.AuthTokenEnv != "" {
			for h := range mcp.Headers {
				if strings.EqualFold(h, "Authorization") {
					return fmt.Errorf("agent.mcp_servers.%s: auth_token_env and an Authorization header are mutually exclusive", name)
				}
			}
		}
	}
	// AutoFileConfidence is a 0-1 fraction (e.g. 0.85), not a percentage — a
	// value of 0 is left alone here since it's indistinguishable from "not
	// set" once YAML unmarshal has run (Go's float64 zero value), so only a
	// genuinely out-of-range nonzero value (e.g. the "85" typo for "0.85")
	// is rejected.
	if cfg.Ticket.AutoFileConfidence != 0 && (cfg.Ticket.AutoFileConfidence <= 0 || cfg.Ticket.AutoFileConfidence > 1) {
		return fmt.Errorf("ticket.auto_file_confidence must be greater than 0 and at most 1 (e.g. 0.85), got %v", cfg.Ticket.AutoFileConfidence)
	}
	if err := validateIncident(cfg.Incident); err != nil {
		return err
	}
	// TLS is either real or off — cfg.MCP.TLS being cosmetic (accepted but
	// never used to actually serve TLS) is exactly the footgun this closes.
	if cfg.MCP.TLS {
		var missing []string
		if cfg.MCP.CertFile == "" {
			missing = append(missing, "mcp.cert_file")
		}
		if cfg.MCP.KeyFile == "" {
			missing = append(missing, "mcp.key_file")
		}
		if len(missing) > 0 {
			return fmt.Errorf("%s required when mcp.tls is enabled", strings.Join(missing, " and "))
		}
	}
	return nil
}

// mcpIdentRe constrains MCP server names and allowed_tools entries.
var mcpIdentRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

func validateIncident(inc IncidentConfig) error {
	switch inc.Mode {
	case IncidentModeOff, IncidentModeShadow, IncidentModeLive:
	default:
		return fmt.Errorf("incident.mode must be off, shadow or live, got %q", inc.Mode)
	}
	if inc.Mode == IncidentModeOff {
		return nil
	}
	for name, ch := range inc.Channels {
		if ch.Team == "" {
			return fmt.Errorf("incident.channels.%s: team is required", name)
		}
	}
	if inc.TimeoutMin <= 0 {
		return fmt.Errorf("incident.timeout_minutes must be greater than 0, got %d", inc.TimeoutMin)
	}
	if inc.MaxPerHour <= 0 {
		return fmt.Errorf("incident.max_per_hour must be greater than 0, got %d", inc.MaxPerHour)
	}
	for i, m := range inc.Owners.Roster {
		if strings.TrimSpace(m.Email) == "" {
			return fmt.Errorf("incident.owners.roster[%d]: email is required", i)
		}
	}
	if inc.Mode == IncidentModeLive && len(inc.Owners.Roster) == 0 {
		return fmt.Errorf("incident.owners.roster required in live mode")
	}
	if inc.SentryAssign.Enabled && strings.TrimSpace(inc.SentryAssign.Org) == "" {
		return fmt.Errorf("incident.sentry_assign.org is required when sentry_assign is enabled")
	}
	return nil
}

// ValidateRepos checks that repos configuration is valid.
func ValidateRepos(cfg *Config) error {
	if len(cfg.Repos.List) == 0 {
		return fmt.Errorf("at least one repo is required")
	}
	names := make(map[string]bool)
	primaryCount := 0
	validPlatforms := map[string]bool{"github": true, "gitlab": true}
	for _, r := range cfg.Repos.List {
		if r.Path == "" {
			return fmt.Errorf("repo %q: path is required", r.Name)
		}
		if _, err := os.Stat(r.Path); os.IsNotExist(err) {
			return fmt.Errorf("repo path does not exist: %s", r.Path)
		}
		if r.Name == "" {
			return fmt.Errorf("repo at %s: name is required", r.Path)
		}
		if names[r.Name] {
			return fmt.Errorf("duplicate repo name: %q", r.Name)
		}
		names[r.Name] = true
		if r.Primary {
			primaryCount++
		}
		if r.VCS != nil && r.VCS.Platform != "" && !validPlatforms[strings.ToLower(r.VCS.Platform)] {
			return fmt.Errorf("repo %q: unsupported VCS platform %q — supported: github, gitlab", r.Name, r.VCS.Platform)
		}
	}
	if primaryCount > 1 {
		return fmt.Errorf("at most one repo can be marked primary")
	}
	return nil
}

// PrimaryRepo returns the primary repo, or the single repo if there's only one,
// or nil if there's no primary and multiple repos.
func PrimaryRepo(repos []RepoConfig) *RepoConfig {
	if len(repos) == 1 {
		return &repos[0]
	}
	for i := range repos {
		if repos[i].Primary {
			return &repos[i]
		}
	}
	return nil
}

// RepoByName returns the repo with the given name, or nil if not found.
func RepoByName(repos []RepoConfig, name string) *RepoConfig {
	for i := range repos {
		if repos[i].Name == name {
			return &repos[i]
		}
	}
	return nil
}

// RepoByPath returns the repo with the given path, or nil if not found.
func RepoByPath(repos []RepoConfig, path string) *RepoConfig {
	for i := range repos {
		if repos[i].Path == path {
			return &repos[i]
		}
	}
	return nil
}

// ResolvedVCS merges a repo's optional VCS override with the global VCS config.
// Per-repo fields take precedence when set; unset fields inherit from global.
func ResolvedVCS(repo *RepoConfig, global VCSConfig) VCSConfig {
	if repo == nil || repo.VCS == nil {
		return global
	}
	result := global
	if repo.VCS.Platform != "" {
		result.Platform = repo.VCS.Platform
	}
	if repo.VCS.Host != "" {
		result.Host = repo.VCS.Host
	}
	if len(repo.VCS.BotUsernames) > 0 {
		result.BotUsernames = repo.VCS.BotUsernames
	}
	return result
}

// QuestionModel is the model that answers questions (the responder):
// agent.responder_model, or agent.model when that is empty.
func (a AgentConfig) QuestionModel() string {
	if m := strings.TrimSpace(a.ResponderModel); m != "" {
		return m
	}
	return a.Model
}
