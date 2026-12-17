package config

import (
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// validTestCfg returns a defaults config with a valid repo for validation tests.
func validTestCfg() *Config {
	cfg := defaults()
	dir, _ := os.Getwd()
	cfg.Repos.List = []RepoConfig{{Name: "test", Path: dir, Primary: true}}
	return cfg
}

func TestDefaults(t *testing.T) {
	cfg := defaults()

	if cfg.Limits.MaxConcurrent != 2 {
		t.Errorf("default max_concurrent should be 2, got %d", cfg.Limits.MaxConcurrent)
	}
	if cfg.Limits.TimeoutMinutes != 10 {
		t.Errorf("default timeout should be 10, got %d", cfg.Limits.TimeoutMinutes)
	}
	if cfg.Triage.Model != "haiku" {
		t.Errorf("default triage model should be 'haiku', got %q", cfg.Triage.Model)
	}
	if cfg.Agent.Model != "sonnet" {
		t.Errorf("default agent model should be 'sonnet', got %q", cfg.Agent.Model)
	}
	if cfg.Log.Level != "info" {
		t.Errorf("default log level should be 'info', got %q", cfg.Log.Level)
	}
	if cfg.MCP.TokenTTLDays != 90 {
		t.Errorf("default mcp.token_ttl_days should be 90, got %d", cfg.MCP.TokenTTLDays)
	}
}

func TestValidate_MissingAppToken(t *testing.T) {
	cfg := validTestCfg()
	cfg.Slack.BotToken = "xoxb-test"
	err := Validate(cfg)
	if err == nil {
		t.Error("expected error for missing app_token")
	}
}

func TestValidate_MissingBotToken(t *testing.T) {
	cfg := validTestCfg()
	cfg.Slack.AppToken = "xapp-test"
	err := Validate(cfg)
	if err == nil {
		t.Error("expected error for missing bot_token")
	}
}

func TestValidate_NoChannels(t *testing.T) {
	cfg := validTestCfg()
	cfg.Slack.AppToken = "xapp-test"
	cfg.Slack.BotToken = "xoxb-test"
	cfg.Slack.Channels = nil
	err := Validate(cfg)
	if err != nil {
		t.Errorf("empty channels should be valid (auto-join mode): %v", err)
	}
}

func TestValidate_Valid(t *testing.T) {
	cfg := validTestCfg()
	cfg.Slack.AppToken = "xapp-test"
	cfg.Slack.BotToken = "xoxb-test"
	err := Validate(cfg)
	if err != nil {
		t.Errorf("unexpected validation error: %v", err)
	}
}

func TestValidate_NoRepos(t *testing.T) {
	cfg := defaults()
	cfg.Slack.AppToken = "xapp-test"
	cfg.Slack.BotToken = "xoxb-test"
	err := Validate(cfg)
	if err == nil {
		t.Error("expected error for missing repos")
	}
}

func TestApplyEnv(t *testing.T) {
	cfg := defaults()

	os.Setenv("TOAD_SLACK_APP_TOKEN", "xapp-from-env")
	os.Setenv("TOAD_SLACK_BOT_TOKEN", "xoxb-from-env")
	defer os.Unsetenv("TOAD_SLACK_APP_TOKEN")
	defer os.Unsetenv("TOAD_SLACK_BOT_TOKEN")

	applyEnv(cfg)

	if cfg.Slack.AppToken != "xapp-from-env" {
		t.Errorf("expected app_token from env, got %q", cfg.Slack.AppToken)
	}
	if cfg.Slack.BotToken != "xoxb-from-env" {
		t.Errorf("expected bot_token from env, got %q", cfg.Slack.BotToken)
	}
}

func TestApplyEnv_LinearToken(t *testing.T) {
	cfg := defaults()

	os.Setenv("TOAD_LINEAR_API_TOKEN", "lin_api_test123")
	defer os.Unsetenv("TOAD_LINEAR_API_TOKEN")

	applyEnv(cfg)

	if cfg.IssueTracker.APIToken != "lin_api_test123" {
		t.Errorf("expected linear API token from env, got %q", cfg.IssueTracker.APIToken)
	}
}

func TestValidate_IssueTrackerMissingTokenIsNotFatal(t *testing.T) {
	cfg := validTestCfg()
	cfg.Slack.AppToken = "xapp-test"
	cfg.Slack.BotToken = "xoxb-test"
	cfg.IssueTracker.Enabled = true
	cfg.IssueTracker.CreateIssues = true
	cfg.IssueTracker.TeamID = "team-123"
	cfg.IssueTracker.APIToken = ""
	// A missing api_token must not fail Validate: OAuth (toad linear connect)
	// may be connected, which only the daemon can see — that check moved to
	// cmd/root.go after state.OpenDB().
	if err := Validate(cfg); err != nil {
		t.Errorf("missing api_token must not fail Validate (OAuth may be connected; daemon checks post-DB-open): %v", err)
	}
}

func TestValidate_IssueTrackerCreateMissingTeamID(t *testing.T) {
	cfg := validTestCfg()
	cfg.Slack.AppToken = "xapp-test"
	cfg.Slack.BotToken = "xoxb-test"
	cfg.IssueTracker.Enabled = true
	cfg.IssueTracker.CreateIssues = true
	cfg.IssueTracker.APIToken = "lin_api_test"
	// No team ID
	err := Validate(cfg)
	if err == nil {
		t.Error("expected error for missing team_id when create_issues enabled")
	}
}

func TestValidate_IssueTrackerDetectOnlyNoValidation(t *testing.T) {
	cfg := validTestCfg()
	cfg.Slack.AppToken = "xapp-test"
	cfg.Slack.BotToken = "xoxb-test"
	cfg.IssueTracker.Enabled = true
	cfg.IssueTracker.CreateIssues = false // detect-only, no token needed
	err := Validate(cfg)
	if err != nil {
		t.Errorf("detect-only mode should not require token/team: %v", err)
	}
}

func TestDefaults_IssueTracker(t *testing.T) {
	cfg := defaults()

	if cfg.IssueTracker.Enabled {
		t.Error("issue tracker should be disabled by default")
	}
	if cfg.IssueTracker.Provider != "linear" {
		t.Errorf("default provider should be 'linear', got %q", cfg.IssueTracker.Provider)
	}
	if cfg.IssueTracker.CreateIssues {
		t.Error("create_issues should be false by default")
	}
}

func TestPrimaryRepo_Single(t *testing.T) {
	repos := []RepoConfig{{Name: "only", Path: "/tmp/only"}}
	p := PrimaryRepo(repos)
	if p == nil || p.Name != "only" {
		t.Error("single repo should be returned as primary")
	}
}

func TestPrimaryRepo_ExplicitPrimary(t *testing.T) {
	repos := []RepoConfig{
		{Name: "a", Path: "/tmp/a"},
		{Name: "b", Path: "/tmp/b", Primary: true},
	}
	p := PrimaryRepo(repos)
	if p == nil || p.Name != "b" {
		t.Error("should return the explicitly primary repo")
	}
}

func TestPrimaryRepo_NoPrimary(t *testing.T) {
	repos := []RepoConfig{
		{Name: "a", Path: "/tmp/a"},
		{Name: "b", Path: "/tmp/b"},
	}
	p := PrimaryRepo(repos)
	if p != nil {
		t.Error("should return nil when no primary and multiple repos")
	}
}

func TestValidateRepos_DuplicateNames(t *testing.T) {
	dir := t.TempDir()
	cfg := defaults()
	cfg.Repos.List = []RepoConfig{
		{Name: "dup", Path: dir},
		{Name: "dup", Path: dir},
	}
	err := ValidateRepos(cfg)
	if err == nil {
		t.Error("expected error for duplicate repo names")
	}
}

func TestValidateRepos_MultiplePrimary(t *testing.T) {
	dir := t.TempDir()
	cfg := defaults()
	cfg.Repos.List = []RepoConfig{
		{Name: "a", Path: dir, Primary: true},
		{Name: "b", Path: dir, Primary: true},
	}
	err := ValidateRepos(cfg)
	if err == nil {
		t.Error("expected error for multiple primary repos")
	}
}

func TestApplyEnv_LogLevel(t *testing.T) {
	cfg := defaults()

	os.Setenv("TOAD_LOG_LEVEL", "debug")
	defer os.Unsetenv("TOAD_LOG_LEVEL")

	applyEnv(cfg)

	if cfg.Log.Level != "debug" {
		t.Errorf("expected log level 'debug' from env, got %q", cfg.Log.Level)
	}
}

func TestValidate_UnsupportedGlobalVCSPlatform(t *testing.T) {
	cfg := validTestCfg()
	cfg.Slack.AppToken = "xapp-test"
	cfg.Slack.BotToken = "xoxb-test"
	cfg.VCS.Platform = "bitbucket"
	if err := Validate(cfg); err == nil {
		t.Error("expected error for unsupported global VCS platform")
	}
}

func TestMigrateClaudeToAgent_OnlyClaude(t *testing.T) {
	cfg := defaults()
	cfg.Claude.Model = "opus"
	cfg.Claude.AppendSystemPrompt = "be concise"
	// Agent stays at defaults — migration should apply
	cfg.Agent.Model = "sonnet"
	cfg.Agent.AppendSystemPrompt = ""

	// Simulate the migration logic from Load()
	agentDefaults := AgentConfig{Model: "sonnet"}
	if cfg.Claude.Model != "" && cfg.Agent.Model == agentDefaults.Model {
		cfg.Agent.Model = cfg.Claude.Model
	}
	if cfg.Claude.AppendSystemPrompt != "" && cfg.Agent.AppendSystemPrompt == "" {
		cfg.Agent.AppendSystemPrompt = cfg.Claude.AppendSystemPrompt
	}

	if cfg.Agent.Model != "opus" {
		t.Errorf("expected agent model migrated to 'opus', got %q", cfg.Agent.Model)
	}
	if cfg.Agent.AppendSystemPrompt != "be concise" {
		t.Errorf("expected agent system prompt migrated, got %q", cfg.Agent.AppendSystemPrompt)
	}
}

func TestMigrateClaudeToAgent_AgentWins(t *testing.T) {
	cfg := defaults()
	cfg.Claude.Model = "opus"
	cfg.Claude.AppendSystemPrompt = "old prompt"
	// Agent explicitly set — should NOT be overwritten by claude section
	cfg.Agent.Model = "haiku"
	cfg.Agent.AppendSystemPrompt = "new prompt"

	agentDefaults := AgentConfig{Model: "sonnet"}
	if cfg.Claude.Model != "" && cfg.Agent.Model == agentDefaults.Model {
		cfg.Agent.Model = cfg.Claude.Model
	}
	if cfg.Claude.AppendSystemPrompt != "" && cfg.Agent.AppendSystemPrompt == "" {
		cfg.Agent.AppendSystemPrompt = cfg.Claude.AppendSystemPrompt
	}

	if cfg.Agent.Model != "haiku" {
		t.Errorf("expected agent model to stay 'haiku', got %q", cfg.Agent.Model)
	}
	if cfg.Agent.AppendSystemPrompt != "new prompt" {
		t.Errorf("expected agent system prompt to stay 'new prompt', got %q", cfg.Agent.AppendSystemPrompt)
	}
}

func TestResolvedVCS_NilRepo(t *testing.T) {
	global := VCSConfig{Platform: "github"}
	got := ResolvedVCS(nil, global)
	if got.Platform != "github" {
		t.Errorf("nil repo should return global, got platform=%q", got.Platform)
	}
}

func TestResolvedVCS_NilOverride(t *testing.T) {
	global := VCSConfig{Platform: "github", Host: "gh.example.com"}
	repo := &RepoConfig{Name: "r", Path: "/tmp/r"} // VCS is nil
	got := ResolvedVCS(repo, global)
	if got.Platform != "github" || got.Host != "gh.example.com" {
		t.Errorf("nil VCS override should return global, got %+v", got)
	}
}

func TestResolvedVCS_PartialOverride(t *testing.T) {
	global := VCSConfig{Platform: "github", Host: "gh.example.com", BotUsernames: []string{"bot-a"}}
	repo := &RepoConfig{
		Name: "r", Path: "/tmp/r",
		VCS: &VCSConfig{Platform: "gitlab"},
	}
	got := ResolvedVCS(repo, global)
	if got.Platform != "gitlab" {
		t.Errorf("expected platform override to gitlab, got %q", got.Platform)
	}
	if got.Host != "gh.example.com" {
		t.Errorf("expected host inherited from global, got %q", got.Host)
	}
	if len(got.BotUsernames) != 1 || got.BotUsernames[0] != "bot-a" {
		t.Errorf("expected bot_usernames inherited from global, got %v", got.BotUsernames)
	}
}

func TestResolvedVCS_FullOverride(t *testing.T) {
	global := VCSConfig{Platform: "github", Host: "gh.example.com", BotUsernames: []string{"bot-a"}}
	repo := &RepoConfig{
		Name: "r", Path: "/tmp/r",
		VCS: &VCSConfig{Platform: "gitlab", Host: "gl.local", BotUsernames: []string{"renovate"}},
	}
	got := ResolvedVCS(repo, global)
	if got.Platform != "gitlab" {
		t.Errorf("expected gitlab, got %q", got.Platform)
	}
	if got.Host != "gl.local" {
		t.Errorf("expected gl.local, got %q", got.Host)
	}
	if len(got.BotUsernames) != 1 || got.BotUsernames[0] != "renovate" {
		t.Errorf("expected [renovate], got %v", got.BotUsernames)
	}
}

func TestYAMLOverlay_IntakeTicketAgentMCP(t *testing.T) {
	// Test that YAML overlay loads new intake, ticket, and agent mcp fields correctly.
	yamlContent := `
slack:
  app_token: xapp-test
  bot_token: xoxb-test
repos:
  list:
    - name: test-repo
      path: /tmp/test-repo
      primary: true
intake:
  bot_allowlist:
    - U123456
    - U789012
ticket:
  auto_file: true
  auto_file_confidence: 0.9
  triage_state_id: backlog-1
agent:
  platform: claude
  model: sonnet
  mcp_servers:
    sentry:
      url: https://sentry.example.com
      command: ""
      auth_token_env: SENTRY_API_TOKEN
    linear:
      url: ""
      command: /usr/local/bin/linear-mcp
      auth_token_env: LINEAR_API_TOKEN
  fallback_api_key_env: ANTHROPIC_API_KEY
`
	// Create temp directory and write YAML
	dir := t.TempDir()
	yamlPath := dir + "/test.yaml"
	if err := os.WriteFile(yamlPath, []byte(yamlContent), 0644); err != nil {
		t.Fatalf("failed to write test YAML: %v", err)
	}

	cfg := defaults()
	if err := loadFile(cfg, yamlPath); err != nil {
		t.Fatalf("failed to load YAML: %v", err)
	}

	// Verify intake.bot_allowlist loaded
	if len(cfg.Intake.BotAllowlist) != 2 {
		t.Errorf("expected 2 bot allowlist entries, got %d", len(cfg.Intake.BotAllowlist))
	}
	if cfg.Intake.BotAllowlist[0] != "U123456" {
		t.Errorf("expected bot_allowlist[0]='U123456', got %q", cfg.Intake.BotAllowlist[0])
	}

	// Verify ticket fields loaded
	if !cfg.Ticket.AutoFile {
		t.Error("expected ticket.auto_file=true")
	}
	if cfg.Ticket.AutoFileConfidence != 0.9 {
		t.Errorf("expected ticket.auto_file_confidence=0.9, got %v", cfg.Ticket.AutoFileConfidence)
	}
	if cfg.Ticket.TriageStateID != "backlog-1" {
		t.Errorf("expected ticket.triage_state_id='backlog-1', got %q", cfg.Ticket.TriageStateID)
	}

	// Verify agent.mcp_servers loaded
	if cfg.Agent.MCPServers == nil {
		t.Fatal("expected agent.mcp_servers to be initialized")
	}
	if len(cfg.Agent.MCPServers) != 2 {
		t.Errorf("expected 2 MCP servers, got %d", len(cfg.Agent.MCPServers))
	}

	sentry, hasSentry := cfg.Agent.MCPServers["sentry"]
	if !hasSentry {
		t.Fatal("expected 'sentry' MCP server config")
	}
	if sentry.URL != "https://sentry.example.com" {
		t.Errorf("expected sentry.url='https://sentry.example.com', got %q", sentry.URL)
	}
	if sentry.AuthTokenEnv != "SENTRY_API_TOKEN" {
		t.Errorf("expected sentry.auth_token_env='SENTRY_API_TOKEN', got %q", sentry.AuthTokenEnv)
	}

	linear, hasLinear := cfg.Agent.MCPServers["linear"]
	if !hasLinear {
		t.Fatal("expected 'linear' MCP server config")
	}
	if linear.Command != "/usr/local/bin/linear-mcp" {
		t.Errorf("expected linear.command='/usr/local/bin/linear-mcp', got %q", linear.Command)
	}

	// Verify agent.fallback_api_key_env loaded
	if cfg.Agent.FallbackAPIKeyEnv != "ANTHROPIC_API_KEY" {
		t.Errorf("expected agent.fallback_api_key_env='ANTHROPIC_API_KEY', got %q", cfg.Agent.FallbackAPIKeyEnv)
	}
}

// TestYAMLOverlay_LegacyPersonalitySectionIgnored verifies that old v1 config
// files containing a `personality:` section (now removed from Config) still
// load without error — yaml.v3 silently ignores unknown keys during
// unmarshal, so this is a backward-compat guarantee for operators upgrading
// from v1 without editing their .toad.yaml.
func TestYAMLOverlay_LegacyPersonalitySectionIgnored(t *testing.T) {
	yamlContent := `
slack:
  app_token: xapp-test
  bot_token: xoxb-test
personality:
  enabled: true
  learning_enabled: true
  file_path: /home/user/.toad/personality.yaml
`
	dir := t.TempDir()
	yamlPath := dir + "/test.yaml"
	if err := os.WriteFile(yamlPath, []byte(yamlContent), 0644); err != nil {
		t.Fatalf("failed to write test YAML: %v", err)
	}

	cfg := defaults()
	if err := loadFile(cfg, yamlPath); err != nil {
		t.Fatalf("expected legacy personality section to be silently ignored, got error: %v", err)
	}
	if cfg.Slack.AppToken != "xapp-test" {
		t.Errorf("expected slack.app_token to still load, got %q", cfg.Slack.AppToken)
	}
}

// TestYAMLOverlay_RemovedKeysIgnored verifies that a config file containing
// several keys deleted from Config/RepoConfig in the F-C config sweep (dead
// tadpole/worktree-era fields: limits.max_turns, limits.max_files_changed,
// limits.max_retries, limits.worktree_ttl_hours, triage.auto_spawn,
// digest.investigate_max_turns, repos[].test_command/lint_command/auto_merge/pr_labels/services),
// plus limits.history_size (removed in the final-review doc-drift sweep —
// it was accepted-and-discarded by NewPersistentManager, never actually
// used), still loads without error — yaml.v3 silently ignores unknown keys
// during unmarshal, so operators upgrading an old .toad.yaml don't hit a
// hard failure at startup.
func TestYAMLOverlay_RemovedKeysIgnored(t *testing.T) {
	yamlContent := `
slack:
  app_token: xapp-test
  bot_token: xoxb-test
repos:
  list:
    - name: test-repo
      path: /tmp/test-repo
      primary: true
      test_command: "go test ./..."
      lint_command: "golangci-lint run"
      auto_merge: true
      merge_bot_fixups: true
      pr_labels: ["toad"]
      services:
        - path: "web-app"
          test_command: "make test"
          lint_command: "make stan"
limits:
  max_turns: 30
  max_files_changed: 5
  max_retries: 1
  max_review_rounds: 3
  max_ci_fix_rounds: 2
  review_bots: ["greptile[bot]"]
  worktree_ttl_hours: 24
  history_size: 50
triage:
  auto_spawn: true
digest:
  investigate_max_turns: 25
`
	dir := t.TempDir()
	yamlPath := dir + "/test.yaml"
	if err := os.WriteFile(yamlPath, []byte(yamlContent), 0644); err != nil {
		t.Fatalf("failed to write test YAML: %v", err)
	}

	cfg := defaults()
	if err := loadFile(cfg, yamlPath); err != nil {
		t.Fatalf("expected config with removed keys to load without error, got: %v", err)
	}
	if cfg.Slack.AppToken != "xapp-test" {
		t.Errorf("expected slack.app_token to still load, got %q", cfg.Slack.AppToken)
	}
	if len(cfg.Repos.List) != 1 || cfg.Repos.List[0].Name != "test-repo" {
		t.Errorf("expected repos.list to still load, got %+v", cfg.Repos.List)
	}
}

func TestValidate_TicketAutoFileConfidenceOutOfRange(t *testing.T) {
	cfg := validTestCfg()
	cfg.Slack.AppToken = "xapp-test"
	cfg.Slack.BotToken = "xoxb-test"
	cfg.Ticket.AutoFileConfidence = 85 // the "meant 0.85" typo
	err := Validate(cfg)
	if err == nil {
		t.Fatal("expected error for auto_file_confidence=85")
	}
	if !strings.Contains(err.Error(), "auto_file_confidence") {
		t.Errorf("expected error to mention auto_file_confidence, got: %v", err)
	}
}

func TestValidate_TicketAutoFileConfidenceNegative(t *testing.T) {
	cfg := validTestCfg()
	cfg.Slack.AppToken = "xapp-test"
	cfg.Slack.BotToken = "xoxb-test"
	cfg.Ticket.AutoFileConfidence = -0.1
	err := Validate(cfg)
	if err == nil {
		t.Error("expected error for negative auto_file_confidence")
	}
}

func TestValidate_TicketAutoFileConfidenceValid(t *testing.T) {
	cfg := validTestCfg()
	cfg.Slack.AppToken = "xapp-test"
	cfg.Slack.BotToken = "xoxb-test"
	cfg.Ticket.AutoFileConfidence = 0.85
	if err := Validate(cfg); err != nil {
		t.Errorf("expected no error for valid auto_file_confidence, got: %v", err)
	}
}

func TestValidate_MCPServerURLAndCommandMutuallyExclusive(t *testing.T) {
	cfg := validTestCfg()
	cfg.Slack.AppToken = "xapp-test"
	cfg.Slack.BotToken = "xoxb-test"
	cfg.Agent.MCPServers = map[string]MCPServerConfig{
		"both": {
			URL:     "https://example.com",
			Command: "/usr/bin/cmd",
		},
	}
	err := Validate(cfg)
	if err == nil {
		t.Fatal("expected error when MCP server has both url and command set")
	}
	if !strings.Contains(err.Error(), "mutually exclusive") {
		t.Errorf("expected error to mention mutual exclusivity, got: %v", err)
	}
}

func TestDefaults_TicketConfig(t *testing.T) {
	cfg := defaults()

	if !cfg.Ticket.AutoFile {
		t.Error("expected ticket.auto_file to default to true")
	}
	if cfg.Ticket.AutoFileConfidence != 0.85 {
		t.Errorf("expected ticket.auto_file_confidence to default to 0.85, got %v", cfg.Ticket.AutoFileConfidence)
	}
}

// Fix 1b: ticket.auto_file defaults to true, but issuetracker.NewTracker
// returns a NoopTracker (which can never create issues) whenever the tracker
// isn't enabled/configured to create issues — also the default. Load() must
// downgrade auto_file to false (with a warning, not a hard error, since a
// stock install can't be distinguished from one that explicitly asked for
// auto_file: true) rather than leaving a config that would panic the first
// time ticket.Engine.file() runs against a NoopTracker.
func TestLoad_DowngradesAutoFileWhenTrackerCannotCreateIssues(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TOAD_HOME", dir)
	t.Setenv("TOAD_SLACK_APP_TOKEN", "xapp-test")
	t.Setenv("TOAD_SLACK_BOT_TOKEN", "xoxb-test")

	origWd, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	t.Cleanup(func() { os.Chdir(origWd) })
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatalf("os.Chdir: %v", err)
	}

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.IssueTracker.Enabled {
		t.Fatal("test assumption broken: default issue_tracker.enabled should be false")
	}
	if cfg.Ticket.AutoFile {
		t.Error("expected ticket.auto_file to be downgraded to false when the tracker cannot create issues")
	}
}

// Load() must NOT downgrade auto_file when the tracker genuinely can create
// issues (enabled + linear + create_issues) — the guard is meant to catch
// the tracker-less default, not to neuter a fully configured tracker.
func TestLoad_KeepsAutoFileWhenTrackerCanCreateIssues(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TOAD_HOME", dir)
	t.Setenv("TOAD_SLACK_APP_TOKEN", "xapp-test")
	t.Setenv("TOAD_SLACK_BOT_TOKEN", "xoxb-test")

	origWd, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	t.Cleanup(func() { os.Chdir(origWd) })
	projectDir := t.TempDir()
	if err := os.Chdir(projectDir); err != nil {
		t.Fatalf("os.Chdir: %v", err)
	}

	yamlContent := `
issue_tracker:
  enabled: true
  provider: linear
  create_issues: true
  api_token: test-token
  team_id: team-1
ticket:
  auto_file: true
`
	if err := os.WriteFile(projectDir+"/.toad.yaml", []byte(yamlContent), 0644); err != nil {
		t.Fatalf("failed to write test YAML: %v", err)
	}

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if !cfg.Ticket.AutoFile {
		t.Error("expected ticket.auto_file to stay true when the tracker can create issues")
	}
}

func TestValidate_MCPServerMissingBothURLAndCommand(t *testing.T) {
	cfg := validTestCfg()
	cfg.Slack.AppToken = "xapp-test"
	cfg.Slack.BotToken = "xoxb-test"
	cfg.Agent.MCPServers = map[string]MCPServerConfig{
		"invalid": {
			URL:          "",
			Command:      "",
			AuthTokenEnv: "SOME_TOKEN",
		},
	}
	err := Validate(cfg)
	if err == nil {
		t.Error("expected error when MCP server has both URL and Command empty")
	}
	if !strings.Contains(err.Error(), "agent.mcp_servers.invalid") {
		t.Errorf("expected error to mention 'agent.mcp_servers.invalid', got: %v", err)
	}
}

func TestValidate_MCPServerValidWithURL(t *testing.T) {
	cfg := validTestCfg()
	cfg.Slack.AppToken = "xapp-test"
	cfg.Slack.BotToken = "xoxb-test"
	cfg.Agent.MCPServers = map[string]MCPServerConfig{
		"valid": {
			URL:          "https://example.com",
			Command:      "",
			AuthTokenEnv: "SOME_TOKEN",
		},
	}
	err := Validate(cfg)
	if err != nil {
		t.Errorf("expected no error for valid MCP server with URL, got: %v", err)
	}
}

func TestValidate_MCPServerValidWithCommand(t *testing.T) {
	cfg := validTestCfg()
	cfg.Slack.AppToken = "xapp-test"
	cfg.Slack.BotToken = "xoxb-test"
	cfg.Agent.MCPServers = map[string]MCPServerConfig{
		"valid": {
			URL:          "",
			Command:      "/usr/bin/cmd",
			AuthTokenEnv: "SOME_TOKEN",
		},
	}
	err := Validate(cfg)
	if err != nil {
		t.Errorf("expected no error for valid MCP server with Command, got: %v", err)
	}
}

func TestValidate_MCPTLSMissingCertAndKey(t *testing.T) {
	cfg := validTestCfg()
	cfg.Slack.AppToken = "xapp-test"
	cfg.Slack.BotToken = "xoxb-test"
	cfg.MCP.TLS = true

	err := Validate(cfg)
	if err == nil {
		t.Fatal("expected error when mcp.tls is enabled without cert_file/key_file")
	}
	if !strings.Contains(err.Error(), "mcp.cert_file") || !strings.Contains(err.Error(), "mcp.key_file") {
		t.Errorf("expected error to name both missing keys, got: %v", err)
	}
}

func TestValidate_MCPTLSMissingKeyOnly(t *testing.T) {
	cfg := validTestCfg()
	cfg.Slack.AppToken = "xapp-test"
	cfg.Slack.BotToken = "xoxb-test"
	cfg.MCP.TLS = true
	cfg.MCP.CertFile = "/etc/toad/cert.pem"

	err := Validate(cfg)
	if err == nil {
		t.Fatal("expected error when mcp.tls is enabled without key_file")
	}
	if !strings.Contains(err.Error(), "mcp.key_file") {
		t.Errorf("expected error to name the missing key_file, got: %v", err)
	}
	if strings.Contains(err.Error(), "mcp.cert_file") {
		t.Errorf("cert_file was provided and should not be listed as missing, got: %v", err)
	}
}

func TestValidate_MCPTLSWithCertAndKey(t *testing.T) {
	cfg := validTestCfg()
	cfg.Slack.AppToken = "xapp-test"
	cfg.Slack.BotToken = "xoxb-test"
	cfg.MCP.TLS = true
	cfg.MCP.CertFile = "/etc/toad/cert.pem"
	cfg.MCP.KeyFile = "/etc/toad/key.pem"

	if err := Validate(cfg); err != nil {
		t.Errorf("expected no error when mcp.tls has both cert_file and key_file, got: %v", err)
	}
}

func TestValidate_MCPTLSFalseDoesNotRequireCertFiles(t *testing.T) {
	cfg := validTestCfg()
	cfg.Slack.AppToken = "xapp-test"
	cfg.Slack.BotToken = "xoxb-test"
	cfg.MCP.TLS = false

	if err := Validate(cfg); err != nil {
		t.Errorf("expected no error when mcp.tls is disabled, got: %v", err)
	}
}

func TestDefaults_LinearAgent(t *testing.T) {
	cfg := defaults()
	if !cfg.LinearAgent.Enabled {
		t.Error("linear_agent.enabled should default true")
	}
	if cfg.LinearAgent.PollSeconds != 15 {
		t.Errorf("poll_seconds default = %d, want 15", cfg.LinearAgent.PollSeconds)
	}
}

func TestMCPServerConfig_ParsesNewFields(t *testing.T) {
	yamlContent := `
agent:
  mcp_alert_channel: toad-alerts
  mcp_servers:
    sentry:
      command: npx
      args: ["a"]
      env:
        K: "${X}"
      allowed_tools: [find_issues]
      hint: "h"
    remote:
      url: https://example.com/mcp
      headers:
        Authorization: "Sentry-Bearer ${T}"
`
	yamlPath := t.TempDir() + "/c.yaml"
	if err := os.WriteFile(yamlPath, []byte(yamlContent), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := defaults()
	if err := loadFile(cfg, yamlPath); err != nil {
		t.Fatalf("loadFile: %v", err)
	}
	if cfg.Agent.MCPAlertChannel != "toad-alerts" {
		t.Errorf("MCPAlertChannel = %q", cfg.Agent.MCPAlertChannel)
	}
	s := cfg.Agent.MCPServers["sentry"]
	if len(s.Args) != 1 || s.Args[0] != "a" {
		t.Errorf("Args = %v", s.Args)
	}
	if s.Env["K"] != "${X}" {
		t.Errorf("Env = %v", s.Env)
	}
	if len(s.AllowedTools) != 1 || s.AllowedTools[0] != "find_issues" {
		t.Errorf("AllowedTools = %v", s.AllowedTools)
	}
	if s.Hint != "h" {
		t.Errorf("Hint = %q", s.Hint)
	}
	r := cfg.Agent.MCPServers["remote"]
	if r.Headers["Authorization"] != "Sentry-Bearer ${T}" {
		t.Errorf("Headers = %v", r.Headers)
	}
}

func validateMCP(t *testing.T, s MCPServerConfig) error {
	t.Helper()
	cfg := validTestCfg()
	cfg.Slack.AppToken = "xapp-test"
	cfg.Slack.BotToken = "xoxb-test"
	cfg.Agent.MCPServers = map[string]MCPServerConfig{"srv": s}
	return Validate(cfg)
}

func TestValidate_ArgsEnvRequireCommand(t *testing.T) {
	for _, s := range []MCPServerConfig{
		{URL: "https://example.com", Args: []string{"a"}},
		{URL: "https://example.com", Env: map[string]string{"K": "v"}},
	} {
		err := validateMCP(t, s)
		if err == nil || !strings.Contains(err.Error(), "args/env require command") {
			t.Errorf("expected args/env require command error, got %v", err)
		}
	}
}

func TestValidate_HeadersRequireURL(t *testing.T) {
	err := validateMCP(t, MCPServerConfig{Command: "cmd", Headers: map[string]string{"X": "y"}})
	if err == nil || !strings.Contains(err.Error(), "headers require url") {
		t.Errorf("expected headers require url error, got %v", err)
	}
}

func TestValidate_AuthTokenEnvAndAuthorizationHeaderConflict(t *testing.T) {
	err := validateMCP(t, MCPServerConfig{
		URL:          "https://example.com",
		AuthTokenEnv: "TOK",
		Headers:      map[string]string{"authorization": "Bearer ${T}"},
	})
	if err == nil || !strings.Contains(err.Error(), "auth_token_env") {
		t.Errorf("expected auth_token_env conflict error, got %v", err)
	}
}

func TestIncidentDefaults(t *testing.T) {
	cfg := defaults()
	if err := yaml.Unmarshal([]byte(""), cfg); err != nil {
		t.Fatal(err)
	}
	i := cfg.Incident
	if i.Mode != "off" || i.Model != "claude-fable-5-2" || i.TimeoutMin != 15 || i.MaxPerHour != 12 {
		t.Errorf("bad incident defaults: %+v", i)
	}
	o := i.Owners
	if o.HistoryDays != 365 || o.HalfLifeDays != 90 || o.ClearShare != 0.5 || o.MinWeight != 1.0 || o.RelatedDays != 180 {
		t.Errorf("bad owner defaults: %+v", o)
	}
	if i.Delegate.Enabled || i.Delegate.Agent != "Biome" {
		t.Errorf("bad delegate defaults: %+v", i.Delegate)
	}
}

func TestIncidentPartialYAMLKeepsDefaults(t *testing.T) {
	cfg := defaults()
	src := "incident:\n  mode: shadow\n  owners:\n    history_days: 30\n  delegate:\n    enabled: true\n"
	if err := yaml.Unmarshal([]byte(src), cfg); err != nil {
		t.Fatal(err)
	}
	i := cfg.Incident
	if i.Mode != "shadow" || i.Owners.HistoryDays != 30 {
		t.Errorf("overrides lost: %+v", i)
	}
	if i.Model != "claude-fable-5-2" || i.TimeoutMin != 15 || i.MaxPerHour != 12 ||
		i.Owners.HalfLifeDays != 90 || i.Owners.ClearShare != 0.5 || i.Delegate.Agent != "Biome" {
		t.Errorf("defaults lost on partial YAML: %+v", i)
	}
}

func TestIncidentValidate(t *testing.T) {
	base := func() *Config {
		cfg := validTestCfg()
		cfg.Slack.AppToken = "xapp-test"
		cfg.Slack.BotToken = "xoxb-test"
		return cfg
	}
	cfg := base()
	cfg.Incident.Mode = "bogus"
	if err := Validate(cfg); err == nil {
		t.Error("bad mode should fail")
	}

	cfg = base()
	cfg.Incident.Mode = "live"
	cfg.Incident.Channels = map[string]IncidentChannel{"alerts": {Team: "ENG"}}
	err := Validate(cfg)
	if err == nil || !strings.Contains(err.Error(), "incident.owners.roster required in live mode") {
		t.Errorf("live without roster: %v", err)
	}

	cfg = base()
	cfg.Incident.Mode = "shadow"
	cfg.Incident.Channels = map[string]IncidentChannel{"alerts": {}}
	if err := Validate(cfg); err == nil {
		t.Error("channel with empty team should fail")
	}

	cfg = base()
	cfg.Incident.Mode = "off"
	cfg.Incident.Channels = map[string]IncidentChannel{"alerts": {}}
	if err := Validate(cfg); err != nil {
		t.Errorf("off mode skips incident checks: %v", err)
	}

	cfg = base()
	cfg.Incident.Mode = "live"
	cfg.Incident.Channels = map[string]IncidentChannel{"alerts": {Team: "ENG"}}
	cfg.Incident.Owners.Roster = []RosterMember{{Email: "a@b.c"}}
	if err := Validate(cfg); err != nil {
		t.Errorf("valid live config: %v", err)
	}
}

func TestIsIncidentChannel(t *testing.T) {
	i := IncidentConfig{Mode: "off", Channels: map[string]IncidentChannel{"alerts": {Team: "ENG"}}}
	if _, ok := i.IsIncidentChannel("alerts"); ok {
		t.Error("off must be false")
	}
	i.Mode = "shadow"
	ch, ok := i.IsIncidentChannel("alerts")
	if !ok || ch.Team != "ENG" {
		t.Errorf("got %+v %v", ch, ok)
	}
	if _, ok := i.IsIncidentChannel("random"); ok {
		t.Error("unlisted must be false")
	}
}

func TestRosterMemberIsActive(t *testing.T) {
	f := false
	if !(RosterMember{}).IsActive() || (RosterMember{Active: &f}).IsActive() {
		t.Error("IsActive wrong")
	}
}

func TestIncidentValidate_LimitsAndRoster(t *testing.T) {
	base := func() *Config {
		cfg := validTestCfg()
		cfg.Slack.AppToken = "xapp-test"
		cfg.Slack.BotToken = "xoxb-test"
		cfg.Incident.Mode = "shadow"
		cfg.Incident.Channels = map[string]IncidentChannel{"alerts": {Team: "ENG"}}
		cfg.Incident.Owners.Roster = []RosterMember{{Email: "a@b.c"}}
		return cfg
	}
	tests := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{"zero timeout", func(c *Config) { c.Incident.TimeoutMin = 0 }, "incident.timeout_minutes"},
		{"negative timeout", func(c *Config) { c.Incident.TimeoutMin = -1 }, "incident.timeout_minutes"},
		{"zero max_per_hour", func(c *Config) { c.Incident.MaxPerHour = 0 }, "incident.max_per_hour"},
		{"negative max_per_hour", func(c *Config) { c.Incident.MaxPerHour = -3 }, "incident.max_per_hour"},
		{"sentry_assign without org", func(c *Config) { c.Incident.SentryAssign.Enabled = true }, "incident.sentry_assign.org"},
		{"roster empty email", func(c *Config) {
			c.Incident.Owners.Roster = []RosterMember{{Email: "a@b.c"}, {Email: "  ", Git: []string{"bob"}}}
		}, "incident.owners.roster[1]: email is required"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := base()
			tt.mutate(cfg)
			err := Validate(cfg)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Validate() = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
	if err := Validate(base()); err != nil {
		t.Errorf("valid shadow config: %v", err)
	}
	off := base()
	off.Incident.Mode = "off"
	off.Incident.TimeoutMin = 0
	off.Incident.MaxPerHour = 0
	if err := Validate(off); err != nil {
		t.Errorf("off mode skips incident checks: %v", err)
	}
}

// TestValidate_MCPServerNamesAndToolsSafe: server names and allowed_tools
// become --allowedTools entries (mcp__<server>__<tool>), so anything beyond
// [A-Za-z0-9_.-] (e.g. "a,Bash") could inject extra tool grants.
func TestValidate_MCPServerNamesAndToolsSafe(t *testing.T) {
	base := func(name string, tools ...string) *Config {
		cfg := validTestCfg()
		cfg.Slack.AppToken = "xapp-test"
		cfg.Slack.BotToken = "xoxb-test"
		cfg.Agent.MCPServers = map[string]MCPServerConfig{
			name: {URL: "https://example.com", AllowedTools: tools},
		}
		return cfg
	}
	if err := Validate(base("sentry-prod.v2_x", "search_issues", "get.event-1")); err != nil {
		t.Errorf("valid names rejected: %v", err)
	}
	bad := []struct {
		name  string
		tools []string
	}{
		{"a,Bash", nil},
		{"sentry prod", nil},
		{"", nil},
		{"sentry", []string{"a,Bash"}},
		{"sentry", []string{"search issues"}},
		{"sentry", []string{"*"}},
		{"sentry", []string{""}},
		{"sentry", []string{"Bash(rm:*)"}},
	}
	for _, b := range bad {
		err := Validate(base(b.name, b.tools...))
		if err == nil || !strings.Contains(err.Error(), "agent.mcp_servers") {
			t.Errorf("Validate(name=%q tools=%q) = %v, want agent.mcp_servers error", b.name, b.tools, err)
		}
	}
}

func TestQuestionModel(t *testing.T) {
	if m := (AgentConfig{Model: "sonnet"}).QuestionModel(); m != "sonnet" {
		t.Errorf("empty responder_model = %q, want agent.model", m)
	}
	if m := (AgentConfig{Model: "sonnet", ResponderModel: " opus "}).QuestionModel(); m != "opus" {
		t.Errorf("responder_model = %q, want opus", m)
	}
}
