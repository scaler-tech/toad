# Toad Incident Flow Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Toad reacts to every alert in incident channels with a Fable 5.2 root-cause analysis over code + Sentry + CloudWatch + Metabase + PostHog, files a Linear ticket with a proposed solution, assigns an owning engineer, and delegates eligible tickets to Biome.

**Architecture:** Part A extends `agent.mcp_servers` (args/env/headers/allowed tools, `${VAR}` secrets) and adds an MCP health monitor. Part B adds an `incident` config block, an incident flow in `cmd/incidentflow.go` that bypasses triage and the auto-file gate, a deterministic owner picker in `internal/owner`, and regression-aware dedup in `internal/ticket`. Part C adds Biome delegation eligibility after a live verification.

**Tech Stack:** Go 1.25, SQLite (`modernc.org/sqlite`), Claude Code CLI (`--model claude-fable-5-2`), Linear GraphQL, git CLI, MCP over stdio and streamable HTTP.

**Spec:** `docs/superpowers/specs/2026-11-26-toad-incident-flow-design.md`

## Global Constraints

- **No git commits outside `/release`** (repo CLAUDE.md). Every task ends with `gofmt -l .` clean + `go vet ./...` + `go test ./...`; each Part ends with one `/release`.
- Toad stays read-only: no new issue mutation beyond `CreateIssue` fields; `UpdateIssueOpts` stays title/description only.
- Incident investigation model default: `claude-fable-5-2`; timeout default 15 min.
- Defaults: `max_per_hour: 12`, `history_days: 365`, `half_life_days: 90`, `clear_share: 0.5`, `min_weight: 1.0`, `related_days: 180`, `delegate.min_confidence: 0.8`, `delegate.agent: "Biome"`, health interval 15 min.
- Biome's git identity: `hergen.dillema+toad@gmail.com` / `scaler-toad`; any author name ending `[bot]` is a bot.
- Linear identifier regex for bot commits: `\b[A-Z][A-Z0-9]{1,9}-\d+\b`.
- Secrets never appear in config.yaml or logs; config references `${VAR}`; rendered `mcp-config.json` is `0600` inside the already read-denied toad home.
- Findings and tickets never contain raw DB rows or personal data (prompt rule).
- Settings keys: `mcp_health`, `incident_rr_cursor`.
- Update CLAUDE.md "Important Details"/"Message flow" when a Part lands.

## Review Focus

1. **Alert storm for one Sentry issue** (10 posts in a minute, or two at once): exactly one investigation and one ticket; later posts reply "already tracked". → Task B5 `TestIncident_ConcurrentSameSentryIssue_OneInvestigation`.
2. **All implicated commits authored by Biome or bots:** owner comes from the referenced Linear issue's assignee, never a bot; with no resolvable reference, falls through to related/round robin. → Task B3 `TestCodeOwner_BotCommitCreditedToIssueAssignee`, `TestCodeOwner_BotWithoutIssueRefDropped`.
3. **Sentry issue whose ticket is Done fires again:** new ticket filed whose body links the old one; index points at the new one. → Task B2 `TestFileOrUpdate_DoneTicketFilesRegression`.
4. **An MCP server is down or its `${VAR}` is unset:** investigation still runs, lists the server as unavailable, ticket notes it; health turns red and alerts once. → Task A2 `TestRender_UnsetVarMarksServerInvalid`, Task A3 `TestMonitor_AlertsOnceOnTransition`, Task B5 `TestIncident_UnavailableSourcesCaveated`.
5. **Human message in an incident channel** ("is prod down?"): normal responder routing, never the incident flow. → Task B5 `TestRouting_HumanInIncidentChannelNotIncident`.

---

## Part A — MCP plumbing, health, infrastructure

### Task A1: MCP server config shape

**Files:**
- Modify: `internal/config/config.go:152-156` (`MCPServerConfig`), validation near `:358-368`
- Test: `internal/config/config_test.go`

**Interfaces:**
- Produces:
  ```go
  type MCPServerConfig struct {
      URL          string            `yaml:"url"`
      Command      string            `yaml:"command"`
      Args         []string          `yaml:"args"`
      Env          map[string]string `yaml:"env"`           // values may contain ${VAR}
      Headers      map[string]string `yaml:"headers"`       // values may contain ${VAR}
      AuthTokenEnv string            `yaml:"auth_token_env"` // kept: Bearer shorthand
      AllowedTools []string          `yaml:"allowed_tools"` // bare tool names; empty = all (warned)
      Hint         string            `yaml:"hint"`          // one-paragraph usage guidance for the prompt
  }
  // AgentConfig gains:
  MCPAlertChannel string `yaml:"mcp_alert_channel"` // channel NAME; "" = no alerts
  ```

- [ ] **Step 1: Write failing tests**
  - `TestMCPServerConfig_ParsesNewFields`: YAML with `args: ["a"]`, `env: {K: "${X}"}`, `headers: {Authorization: "Sentry-Bearer ${T}"}`, `allowed_tools: [find_issues]`, `hint: "h"` round-trips into the struct.
  - `TestValidate_ArgsEnvRequireCommand`: `url` + `args` → error containing `args/env require command`.
  - `TestValidate_HeadersRequireURL`: `command` + `headers` → error containing `headers require url`.
  - `TestValidate_AuthTokenEnvAndAuthorizationHeaderConflict`: both set → error.
- [ ] **Step 2:** `go test ./internal/config/ -run 'MCPServerConfig|Validate_'` → FAIL.
- [ ] **Step 3:** Add the fields and the three validation rules beside the existing url/command checks.
- [ ] **Step 4:** Same command → PASS; `go test ./...` PASS.
- [ ] **Step 5:** `gofmt -l .` empty. No commit (release at end of Part A).

### Task A2: Render MCP config with secrets, args, env, headers; exact tool allowlist

**Files:**
- Modify: `internal/agent/mcp.go` (`mcpServerJSON`, `WriteMCPConfig`)
- Modify: `cmd/root.go:273-277` (replace inline wildcard loop)
- Test: `internal/agent/mcp_test.go`

**Interfaces:**
- Consumes: A1 `MCPServerConfig`.
- Produces:
  ```go
  // ExpandVars replaces ${NAME} from getenv; returns the names that were unset or empty.
  func ExpandVars(s string, getenv func(string) string) (string, []string)
  // RenderedServer is the exported rename of mcpServerJSON (the exact entry claude receives).
  type RenderedServer struct{ Type, URL, Command string; Args []string; Env, Headers map[string]string } // json tags as today + args/env omitempty
  // RenderMCPServers expands vars; servers with unset vars are left out and reported in invalid (server -> var names).
  func RenderMCPServers(servers map[string]config.MCPServerConfig, getenv func(string) string) (rendered map[string]RenderedServer, invalid map[string][]string)
  // WriteMCPConfig renders via RenderMCPServers(os.Getenv) and writes the file.
  func WriteMCPConfig(dir string, servers map[string]config.MCPServerConfig) (path string, rendered map[string]RenderedServer, invalid map[string][]string, err error)
  // AllowedMCPToolNames: "mcp__<server>__<tool>" per allowed tool, "mcp__<server>__*" when AllowedTools empty; sorted; servers in skip omitted.
  func AllowedMCPToolNames(servers map[string]config.MCPServerConfig, skip map[string][]string) []string
  ```

- [ ] **Step 1: Write failing tests**
  - `TestExpandVars`: `"Sentry-Bearer ${T}"` with T=`abc` → `"Sentry-Bearer abc"`, missing `nil`; with T unset → missing `["T"]`.
  - `TestRender_CommandWithArgsEnv`: rendered JSON for a command server contains `"args":["awslabs.cloudwatch-mcp-server@0.0.24"]` and `"env":{"AWS_REGION":"eu-west-1"}`.
  - `TestRender_HeadersExpanded`: header value expanded; file mode is `0600`.
  - `TestRender_UnsetVarMarksServerInvalid`: server referencing unset `${NOPE}` is absent from the file and `invalid["metabase"] == []string{"NOPE"}`; other servers still rendered.
  - `TestAllowedMCPToolNames`: `{sentry: [find_issues, get_issue_details], posthog: []}` → `["mcp__posthog__*", "mcp__sentry__find_issues", "mcp__sentry__get_issue_details"]`; with `skip{"posthog":…}` posthog absent.
- [ ] **Step 2:** `go test ./internal/agent/ -run 'ExpandVars|Render_|AllowedMCPToolNames'` → FAIL.
- [ ] **Step 3:** Implement. Keep `AuthTokenEnv` behavior (`Bearer <token>`). In `cmd/root.go` use `AllowedMCPToolNames(cfg.Agent.MCPServers, invalid)`; log `slog.Warn` per invalid server naming the missing vars (names only, never values) and per server with empty `AllowedTools` ("all tools allowed, including write tools").
- [ ] **Step 4:** Tests PASS; update existing `WriteMCPConfig` call sites/tests for the new return value; `go test ./...` PASS.
- [ ] **Step 5:** `gofmt -l .` empty.

### Task A3: MCP health probe and monitor

**Files:**
- Create: `internal/mcphealth/probe.go`, `internal/mcphealth/monitor.go`
- Test: `internal/mcphealth/probe_test.go`, `internal/mcphealth/monitor_test.go`
- Modify: `cmd/root.go` (start monitor), `cmd/status.go` + `cmd/web/dashboard.html` (health panel)

**Interfaces:**
- Consumes: A2 `RenderedServer` map and `invalid` map returned by `WriteMCPConfig` (probe exactly what claude receives).
- Produces:
  ```go
  type Result struct {
      Name         string    `json:"name"`
      OK           bool      `json:"ok"`
      Detail       string    `json:"detail"`        // error text, never secrets
      Tools        []string  `json:"tools"`
      MissingTools []string  `json:"missing_tools"` // allowed_tools not offered by the server
      CheckedAt    time.Time `json:"checked_at"`
  }
  // Probe speaks MCP: initialize -> notifications/initialized -> tools/list.
  // HTTP: JSON-RPC POST, accepts application/json or text/event-stream replies, carries Mcp-Session-Id.
  // stdio: spawn command with args/env, newline-delimited JSON-RPC, kill after reply or timeout.
  func Probe(ctx context.Context, name string, s RenderedServer, allowed []string, timeout time.Duration) Result
  type Store interface{ SetSetting(key, value string) error }
  type Monitor struct{ /* servers, store, interval, alert func(text string) */ }
  func NewMonitor(servers map[string]RenderedServer, allowed map[string][]string, store Store, interval time.Duration, alert func(string)) *Monitor
  func (m *Monitor) Run(ctx context.Context)          // probe now, then every interval
  func (m *Monitor) Healthy() map[string]bool          // last result per server, safe for concurrent use
  ```
  A missing allowed tool makes the server `OK=false`.

- [ ] **Step 1: Write failing tests**
  - `TestProbe_HTTP_JSON` and `TestProbe_HTTP_SSE`: `httptest` server answering initialize/tools/list in both content types → `OK`, `Tools == ["a","b"]`; asserts request carried the configured `Authorization` header.
  - `TestProbe_HTTP_401`: → `!OK`, `Detail` contains `401`, does not contain the token.
  - `TestProbe_Stdio`: command is the test binary itself re-executed with `GO_WANT_HELPER_PROCESS=1` acting as a stdio MCP server → `OK`.
  - `TestProbe_MissingAllowedTool`: server offers `a`, allowed `[a, z]` → `!OK`, `MissingTools == ["z"]`.
  - `TestMonitor_AlertsOnceOnTransition`: fake probe sequence ok, fail, fail, ok → alert called twice (`":red_circle: MCP server metabase is unhealthy: …"`, `":large_green_circle: MCP server metabase recovered"`); store got JSON `[]Result` under `mcp_health` each round.
- [ ] **Step 2:** `go test ./internal/mcphealth/` → FAIL.
- [ ] **Step 3:** Implement; make the probe function a field on `Monitor` so the test injects a fake. Startup: `cmd/root.go` builds the monitor after `WriteMCPConfig`, alert posts to `agent.mcp_alert_channel` via the Slack client when set, `go m.Run(ctx)`. Servers in A2's `invalid` map get a synthetic failed `Result` ("unset env: NAME") so they show red.
- [ ] **Step 4:** Dashboard: `cmd/status.go` reads setting `mcp_health` and renders one row per server (name, ok/unhealthy, detail, checked_at). Add a test in `cmd/status_test.go` `TestStatus_RendersMCPHealth` asserting a failing row's detail is present in the HTML/JSON.
- [ ] **Step 5:** `go test ./...` PASS, `gofmt -l .` empty.

### Task A4: Data sources in the investigation prompt

**Files:**
- Modify: `internal/investigation/runner.go` (`Request`), `internal/investigation/prompt.go` (`buildInputsBlock`/`buildRulesBlock`)
- Modify: `cmd/ticketflow.go` (populate from monitor), `cmd/root.go` (wire `Healthy()` + hints into `flowDeps`)
- Test: `internal/investigation/runner_test.go` (prompt assertions)

**Interfaces:**
- Consumes: A3 `Monitor.Healthy()`, A1 `Hint`.
- Produces:
  ```go
  type DataSource struct{ Name, Hint string }
  // Request gains:
  DataSources []DataSource // healthy servers only
  Unavailable []string     // configured but unhealthy server names
  // flowDeps gains:
  dataSources func() ([]investigation.DataSource, []string)
  ```

- [ ] **Step 1: Write failing tests**
  - `TestPrompt_ListsDataSources`: prompt contains `<data_sources>`, each `Name` and `Hint`.
  - `TestPrompt_UnavailableCaveat`: `Unavailable: ["metabase"]` → prompt instructs to state that metabase was unavailable in `reasoning`.
  - `TestPrompt_DataRule`: prompt always contains the sentence `Never copy raw rows, names, emails or other personal data into your findings; cite counts, IDs and query shapes instead.`
- [ ] **Step 2:** `go test ./internal/investigation/ -run Prompt_` → FAIL.
- [ ] **Step 3:** Implement; omit the `<data_sources>` block when both lists are empty. Every `investigation.Request` built in `cmd/ticketflow.go` (triggered, ticket request, digest) fills both fields from `deps.dataSources` (nil-safe).
- [ ] **Step 4:** `go test ./...` PASS, `gofmt -l .` empty.

### Task A5: Infrastructure and config (operator runbook — no Go code)

Done by someone with AWS / Tailscale / Metabase / Sentry / PostHog admin rights. Record what was done in `docs/runbooks/toad-mcp-credentials.md` (create it: one section per item below, with rotation notes).

- [ ] **IAM:** create role `toad-readonly` (eu-west-1 account) with the policy actions in the spec; attach as instance profile to the toad EC2 instance. Verify on host: `curl IMDSv2 …/meta-data/iam/info` returns the profile ARN.
- [ ] **Runtimes:** as `toad`: `brew install uv` (and `brew install node` only if the chosen Metabase server is Node). Pin the CloudWatch server version in `args`.
- [ ] **Tailscale:** apt install + `tailscale up --auth-key=<tagged key> --advertise-tags=tag:toad`; ACL `tag:toad -> <metabase-host>:443` only. Without root: userspace `tailscaled` supervisord program per spec, and `env: {HTTPS_PROXY: "http://localhost:1055"}` on the metabase server only. Verify: `curl -sI https://<metabase>.ts.net/api/health` from the toad user returns 200.
- [ ] **Metabase:** group `toad-readonly` (view data on agreed DBs/tables only, no native-query editing on PII schemas); API key bound to it. Choose an API-key stdio Metabase MCP server; list its read tools for `allowed_tools`.
- [ ] **Sentry:** internal integration "toad" with `org:read project:read event:read`; token → `SENTRY_ACCESS_TOKEN`. List read tools (`find_issues`, `get_issue_details`, `search_events`, `analyze_issue_with_seer`, … — take the exact names from the probe's `Tools`).
- [ ] **PostHog:** personal API key, read scopes, single project → `POSTHOG_API_KEY`.
- [ ] **Secrets file:** `/home/toad/.toad/secrets.env` (`0600`) with all tokens incl. the existing `CLAUDE_CODE_OAUTH_TOKEN` and Linear client secret moved out of `toad.ini`. Wrapper `/home/toad/bin/toad-run` = `set -a; . ~/.toad/secrets.env; set +a; exec /home/linuxbrew/.linuxbrew/bin/toad "$@"`. `toad.ini` `command=` → wrapper; `environment=PATH="/home/toad/.local/bin:/home/linuxbrew/.linuxbrew/bin:/usr/bin:/bin"`. Full `supervisorctl stop/start` (not `toad restart`).
- [ ] **Config:** add `agent.mcp_servers` entries (sentry, cloudwatch, metabase, posthog) with `allowed_tools`, `hint`, and `agent.mcp_alert_channel`. Start toad; dashboard shows four green rows; `toad.log` has no "all tools allowed" warning.
- [ ] **Release Part A** via `/release`.

---

## Part B — Incident mode and owner choice

### Task B1: Incident config and per-run model

**Files:**
- Modify: `internal/config/config.go` (new types, defaults, validation), `internal/investigation/runner.go:85-98` (model/timeout override)
- Test: `internal/config/config_test.go`, `internal/investigation/runner_test.go`

**Interfaces:**
- Produces:
  ```go
  type IncidentConfig struct {
      Mode         string                     `yaml:"mode"`          // "off" (default) | "shadow" | "live"
      Channels     map[string]IncidentChannel `yaml:"channels"`      // key = channel NAME
      Model        string                     `yaml:"model"`         // default "claude-fable-5-2"
      TimeoutMin   int                        `yaml:"timeout_minutes"` // default 15
      MaxPerHour   int                        `yaml:"max_per_hour"`  // default 12
      Owners       OwnersConfig               `yaml:"owners"`
      Delegate     DelegateConfig             `yaml:"delegate"`
  }
  type IncidentChannel struct{ Team, Project string } // Linear team key/name, optional project
  type OwnersConfig struct {
      Roster       []RosterMember `yaml:"roster"`
      BotAuthors   []string       `yaml:"bot_authors"`
      HistoryDays  int            `yaml:"history_days"`   // 365
      HalfLifeDays int            `yaml:"half_life_days"` // 90
      ClearShare   float64        `yaml:"clear_share"`    // 0.5
      MinWeight    float64        `yaml:"min_weight"`     // 1.0
      RelatedDays  int            `yaml:"related_days"`   // 180
  }
  type RosterMember struct {
      Email  string   `yaml:"email"`  // Linear email
      Git    []string `yaml:"git"`    // git author emails and/or names
      Active *bool    `yaml:"active"` // nil = true
  }
  type DelegateConfig struct {
      Enabled       bool    `yaml:"enabled"`        // default false
      Agent         string  `yaml:"agent"`          // default "Biome"
      MinConfidence float64 `yaml:"min_confidence"` // default 0.8
  }
  // Config gains: Incident IncidentConfig `yaml:"incident"`
  func (c IncidentConfig) IsIncidentChannel(name string) (IncidentChannel, bool) // false when Mode == "off"
  // investigation.Request gains: Model string (""=runner default), Incident bool
  ```

- [ ] **Step 1: Write failing tests**
  - `TestIncidentDefaults`: empty YAML → `Mode=="off"`, `Model=="claude-fable-5-2"`, `TimeoutMin==15`, `MaxPerHour==12`, owner defaults as Global Constraints, `Delegate.Agent=="Biome"`, `Delegate.MinConfidence==0.8`.
  - `TestIncidentValidate`: bad mode → error; `live` with empty roster → error `incident.owners.roster required in live mode`; channel with empty Team → error.
  - `TestIsIncidentChannel`: off → false even if listed; shadow + listed → true with its team.
  - `TestRunner_RequestModelOverride`: mock provider records `RunOpts.Model == "claude-fable-5-2"` when `Request.Model` set, runner default otherwise.
- [ ] **Step 2:** run → FAIL. **Step 3:** implement (defaults in `defaults()`, validation beside existing). **Step 4:** PASS + `go test ./...`. **Step 5:** `gofmt -l .`.

### Task B2: Findings fields, ticket body, regression-aware dedup

**Files:**
- Modify: `internal/investigation/investigation.go` (`Findings`), `internal/investigation/prompt.go`, `internal/investigation/parse.go`
- Modify: `internal/ticket/compose.go`, `internal/ticket/ticket.go` (`FileOrUpdate`, new `LookupOpen`)
- Modify: `internal/issuetracker/tracker.go` (`IssueStatus.AssigneeEmail`), `internal/issuetracker/linear.go` (query `assignee { email }`)
- Test: `internal/investigation/parse_test.go`, `internal/ticket/compose_test.go`, `internal/ticket/ticket_test.go`, `internal/issuetracker/linear_test.go`

**Interfaces:**
- Produces:
  ```go
  // Findings gains:
  ProposedSolution string `json:"proposed_solution"` // concrete change: files, approach, risks
  Impact           string `json:"impact"`            // users/events/frequency, from Sentry/PostHog/data
  OwnerNote        string `json:"-"`                 // set by the incident flow, rendered in the body
  PreviousIssueURL string `json:"-"`                 // set on regression
  // ticket:
  // LookupOpen returns the indexed ticket for key when it exists and is not done; nil,nil otherwise.
  func (e *Engine) LookupOpen(ctx context.Context, key string) (*state.TicketIndexEntry, error)
  // Reobserve posts the recurrence comment + bumps last_seen for an existing open entry (wraps reobserve).
  func (e *Engine) Reobserve(ctx context.Context, entry *state.TicketIndexEntry, f investigation.Findings, channel, threadTS string, src Source) (*FileResult, error)
  // issuetracker.IssueStatus gains: AssigneeEmail string
  ```
  Body sections (in order after Root cause): `## Proposed solution`, `## Impact`, `## Owner` (OwnerNote), and when PreviousIssueURL is set a line `Regression of <url>.` under Problem. When `ProposedSolution` and file evidence exist, append a Linear collapsible `+++ Agent notes` … `+++` block listing evidence file refs and the proposed solution steps for Biome.

- [ ] **Step 1: Write failing tests**
  - `TestParse_ProposedSolutionAndImpact`.
  - `TestPrompt_IncidentRules`: `Request.Incident=true` prompt requires `proposed_solution` and `impact`, tells the agent to bound log queries to the alert time ±2h and to prefer Sentry event detail first.
  - `TestComposeBody_ProposedSolutionImpactOwner` and `TestComposeBody_AgentNotesBlock` (exact `+++ Agent notes` opener and closing `+++` line).
  - `TestFileOrUpdate_DoneTicketFilesRegression`: index has `sentry:42` → issue status `StateType=="completed"`; `FileOrUpdate` creates a NEW issue, body contains `Regression of <old url>`, index row now points at the new issue.
  - `TestFileOrUpdate_OpenTicketStillReobserves` (existing behavior unchanged).
  - `TestLookupOpen`: missing → nil; open → entry; completed/canceled → nil.
  - `TestLinear_IssueStatusAssigneeEmail` (httptest GraphQL fixture).
- [ ] **Step 2:** run → FAIL. **Step 3:** implement. In `FileOrUpdate` the hit path fetches status first; `IsDone()` → set `f.PreviousIssueURL = existing.IssueURL` and call `file` (which upserts the same key). Fetch error keeps today's reobserve behavior. **Step 4:** PASS + `go test ./...`. **Step 5:** `gofmt -l .`.

### Task B3: Owner picker — code ownership

**Files:**
- Create: `internal/owner/owner.go` (types, roster matching), `internal/owner/code.go`, `internal/owner/git.go`
- Test: `internal/owner/code_test.go`, `internal/owner/git_test.go`

**Interfaces:**
- Consumes: B1 `OwnersConfig`.
- Produces:
  ```go
  type Method string
  const (MethodCode Method = "code"; MethodRelated Method = "related"; MethodRoundRobin Method = "round_robin"; MethodNone Method = "none")
  type Decision struct{ Email string; Method Method; Reason string }
  type Commit struct{ AuthorEmail, AuthorName, Subject string; When time.Time }
  type GitLog func(ctx context.Context, repoPath string, files []string, since time.Time) ([]Commit, error)
  // ExecGitLog runs: git -C repo log --since=<RFC3339> --no-merges --format=%ae%x1f%an%x1f%at%x1f%s -- <files>
  func ExecGitLog(ctx context.Context, repoPath string, files []string, since time.Time) ([]Commit, error)
  type AssigneeLookup func(ctx context.Context, identifier string) (email string, err error)
  // codeOwner returns the roster email holding >= ClearShare of decayed weight (and >= MinWeight), with its share and the files' basenames for the reason.
  func codeOwner(ctx context.Context, commits []Commit, cfg config.OwnersConfig, now time.Time, lookup AssigneeLookup) (email string, share float64, ok bool)
  ```
  Roster matching is case-insensitive on email or name against `RosterMember.Git` and `Email`; inactive members never match.

- [ ] **Step 1: Write failing tests**
  - `TestCodeOwner_ClearMajority`: A has 3 commits this week, B 1 → A, share ≈ 0.75.
  - `TestCodeOwner_DecayFavorsRecent`: A 4 commits 300 days old (weight ≈ 0.10 each), B 1 commit today (weight 1.0) → B, share ≈ 0.71.
  - `TestCodeOwner_NoClearShare`: A 0.45, B 0.40, C 0.15 → `ok=false`.
  - `TestCodeOwner_BelowMinWeight`: single commit 360 days old (weight ≈ 0.06) → `ok=false`.
  - `TestCodeOwner_BotCommitCreditedToIssueAssignee`: commits by `hergen.dillema+toad@gmail.com` with subject `fix(x): y (INT-2542) (#14536)`; lookup(`INT-2542`) → A → A.
  - `TestCodeOwner_BotWithoutIssueRefDropped`: `renovate[bot]` commits only → `ok=false`.
  - `TestCodeOwner_NonRosterAuthorDropped`: departed author majority ignored; remaining roster member wins if clear.
  - `TestExecGitLog`: temp repo with two commits by different authors on one file → both parsed with correct emails/subjects.
- [ ] **Step 2:** `go test ./internal/owner/` → FAIL. **Step 3:** implement; weight `math.Pow(0.5, ageDays/HalfLifeDays)`; cache lookups per identifier within one call. **Step 4:** PASS. **Step 5:** `gofmt -l .`.

### Task B4: Owner picker — related issues, round robin, `Pick`

**Files:**
- Create: `internal/owner/related.go`, `internal/owner/rotation.go`, `internal/owner/picker.go`
- Modify: `internal/issuetracker/tracker.go` (interface + `NoopTracker`), `internal/issuetracker/linear.go` (`SearchIssues`)
- Test: `internal/owner/related_test.go`, `internal/owner/rotation_test.go`, `internal/owner/picker_test.go`, `internal/issuetracker/linear_test.go`

**Interfaces:**
- Consumes: B3.
- Produces:
  ```go
  // issuetracker
  type IssueSummary struct{ Identifier, Title, AssigneeEmail string; UpdatedAt time.Time }
  // Tracker gains:
  SearchIssues(ctx context.Context, term string, limit int) ([]IssueSummary, error) // Linear searchIssues(term:, first:)
  // owner
  type Searcher func(ctx context.Context, term string, limit int) ([]issuetracker.IssueSummary, error)
  func relatedOwner(ctx context.Context, terms []string, search Searcher, cfg config.OwnersConfig, now time.Time) (email string, count int, ok bool)
  type SettingsStore interface{ GetSetting(string) (string, error); SetSetting(string, string) error }
  func nextInRotation(store SettingsStore, roster []config.RosterMember) (email string, err error) // key "incident_rr_cursor"
  type Input struct{ RepoPath string; Files []string; Title string }
  type Picker struct{ /* cfg, git GitLog, lookup AssigneeLookup, search Searcher, store SettingsStore, now func() time.Time */ }
  func NewPicker(cfg config.OwnersConfig, git GitLog, lookup AssigneeLookup, search Searcher, store SettingsStore, now func() time.Time) *Picker
  func (p *Picker) Pick(ctx context.Context, in Input) Decision
  ```
  Related terms: up to 3 distinct file basenames from `in.Files`, then `in.Title`; matches deduped by Identifier, filtered to `UpdatedAt` within `RelatedDays` and to active roster assignees. Clear when the top member has `>= 2` matches and `> half` of the roster-assigned matches.
  `Pick` order: code → related → round robin; any step error is logged and treated as "no answer". Reasons:
  - code: `code ownership: 62% of recent changes to aggregate.py, export.py`
  - related: `related issues: assignee on 3 of 4 similar tickets (INT-1, INT-7, INT-9)`
  - round robin: `round robin: no clear code or issue owner`
  - none (empty roster): `Method=none`, `Reason="no active roster member"`.

- [ ] **Step 1: Write failing tests**
  - `TestRelatedOwner_ClearMajority`, `TestRelatedOwner_SingleMatchNotClear`, `TestRelatedOwner_OldIssuesIgnored`, `TestRelatedOwner_DedupAcrossTerms`.
  - `TestRotation_CyclesActiveOnly`: roster [A, B(inactive), C], empty cursor → A, then C, then A; cursor persisted in fake store.
  - `TestRotation_CursorMemberRemoved`: cursor = removed email → starts at first active.
  - `TestPick_FallsThroughInOrder`: no clear code → related clear → `MethodRelated`; neither → `MethodRoundRobin`.
  - `TestPick_GitErrorFallsThrough`.
  - `TestLinear_SearchIssues` (httptest GraphQL fixture, maps `assignee.email`, `updatedAt`).
- [ ] **Step 2:** run → FAIL. **Step 3:** implement; add `SearchIssues` to `NoopTracker` (returns nil, nil) and to every test fake implementing `Tracker` (`go vet ./...` finds them). **Step 4:** PASS + `go test ./...`. **Step 5:** `gofmt -l .`.

### Task B5: Incident flow and routing

**Files:**
- Create: `cmd/incidentflow.go`, `cmd/incidentflow_test.go`
- Modify: `cmd/handlers.go:105-124` (route allowlisted bot top-level posts in incident channels to the incident flow), `cmd/root.go` (build picker, rate limiter, add to deps), `cmd/ticketflow.go` (`flowDeps` fields)
- Test: `cmd/handlers_routing_test.go`, `cmd/incidentflow_test.go`

**Interfaces:**
- Consumes: A4 `dataSources`, B1 `IsIncidentChannel`/`Request.Model`/`Request.Incident`, B2 `LookupOpen`/`Reobserve`/new Findings fields, B4 `Picker.Pick`, existing `enforceCorroboration`, `ticket.ExternalKey`, `FileOrUpdate`, `stateManager.ClaimScoped`.
- Produces:
  ```go
  // flowDeps gains:
  incident      config.IncidentConfig
  ownerPicker   interface{ Pick(context.Context, owner.Input) owner.Decision }
  incidentLimit *rateLimiter
  // cmd/incidentflow.go
  type rateLimiter struct{ /* sliding 1h window */ }
  func newRateLimiter(perHour int, now func() time.Time) *rateLimiter
  func (r *rateLimiter) Allow() bool
  type incidentOutcome struct{ ReplyText string; ShowCTA bool }
  // runIncident is Slack-free like runBotIntake; handleIncident wraps it with thread fetch + reply.
  func runIncident(ctx context.Context, msg *islack.IncomingMessage, ch config.IncidentChannel, channelName string, deps flowDeps, issueDetails []issuetracker.IssueDetails) *incidentOutcome
  func handleIncident(ctx context.Context, msg *islack.IncomingMessage, ch config.IncidentChannel, slackClient *islack.Client, deps flowDeps, channelName string)
  ```
  `runIncident` steps:
  1. `!incidentLimit.Allow()` → reply `":warning: Too many alerts this hour — I did not investigate this one. Mention me to investigate it."`, increment counter `incident_rate_limited`.
  2. Guard key = `"sentry:"+msg.SentryRefs[0]` when refs exist, else the thread TS; `ClaimScoped(key, "incident")`, `defer` release; already claimed → nil (silent).
  3. Sentry refs: `LookupOpen` → open ticket → `Reobserve` with a minimal Findings (`SentryIssueIDs`, `Title` = first line of alert) and reply `":repeat: Already tracked: <url>"`; stop.
  4. Run investigation with `Model: deps.incident.Model`, `Timeout: TimeoutMin`, `Incident: true`, data sources from A4, synthetic triage-free inputs (category `bug`, summary = alert first line). Error → reply with error text and `ShowCTA: true`.
  5. `enforceCorroboration(findings, sentryCorroborated, msg.SentryRefs)`; set `findings.LinearTeam/LinearProject` from `ch` (overriding inferred values).
  6. `ownerPicker.Pick` with resolved repo path, file evidence refs (`:line` stripped) ∪ `FilesFound`, `Title`. `OwnerNote = "<email> — <reason>"`.
  7. Shadow mode → reply `":mag: Shadow mode — not filed.\n\n<reasoning>\n\n*Would assign:* <email> (<reason>)"`; persist the investigation record as today; stop.
  8. Live → `LinearResolvedAssignees = [owner email]` (plus delegate agent from Part C); `FileOrUpdate(…, ticket.SourceIncident)` — no `Decide` gate. Reply `":rotating_light: Filed <url> — *<title>*\n\n<reasoning>"` + `assigneeReplySuffix(ref)` + `"\n_owner via <reason>_"`.
  Add `ticket.SourceIncident Source = "incident"`.
  Routing: in `handlers.go`, before `handleBotIntake`, if `msg.IsBot && allowlisted && msg.ThreadTimestamp == ""` and `deps.incident.IsIncidentChannel(channelName)` → `go handleIncident(...)` under `investigateSem`. Everything else keeps today's routing.

- [ ] **Step 1: Write failing tests** (fakes for tracker, provider, picker; in-memory state)
  - `TestRouting_BotAlertInIncidentChannelGoesToIncident`, `TestRouting_HumanInIncidentChannelNotIncident`, `TestRouting_BotThreadReplyNotIncident`, `TestRouting_ModeOffUsesBotIntake`.
  - `TestIncident_LiveFilesWithOwnerAndTeam`: CreateIssue opts have `Team == ch.Team`, `Assignees == [owner]`, body contains `## Proposed solution` and owner reason; provider saw model `claude-fable-5-2`; triage never called.
  - `TestIncident_LowConfidenceStillFiles` (confidence 0.3, feasible false → still filed, no CTA).
  - `TestIncident_ShadowDoesNotFile`: no CreateIssue; reply contains `Would assign:`.
  - `TestIncident_OpenTicketShortCircuits`: no provider call; reply `Already tracked`.
  - `TestIncident_ConcurrentSameSentryIssue_OneInvestigation`: two goroutines, same ref, provider blocks until both started → exactly one provider call, one CreateIssue.
  - `TestIncident_RateLimited`: `MaxPerHour=1`, second alert → limit reply, no provider call.
  - `TestIncident_UnavailableSourcesCaveated`: deps report `metabase` unavailable → request carries `Unavailable == ["metabase"]`.
  - `TestIncident_InvestigationErrorShowsCTA`.
- [ ] **Step 2:** `go test ./cmd/ -run 'Incident|Routing_'` → FAIL. **Step 3:** implement. **Step 4:** PASS + `go test ./...`. **Step 5:** `gofmt -l .`.

### Task B6: Docs, init template, shadow rollout

**Files:**
- Modify: `CLAUDE.md` (message flow bullet for incident channels; Important Details: `incident` config, Fable model, owner methods, MCP fields + health), `cmd/init_template.go` (commented `incident:` block and MCP examples with `${VAR}`)
- Test: `cmd/init_test.go` (template still parses: existing test covers it)

- [ ] **Step 1:** Update docs/template; `go test ./cmd/ -run Init` PASS; `gofmt -l .` empty.
- [ ] **Step 2:** Server config: `incident.mode: shadow`, channels with Linear team, roster (start from active committers; see `git log --since=90.days --format=%ae | sort | uniq -c` in scaler-mono), then `/release`.
- [ ] **Step 3:** After one week of shadow threads: review a sample of ≥ 20 analyses and owner picks with the team; tune `clear_share`/roster; set `mode: live`.

---

## Part C — Biome delegation

### Task C1: Verify Linear creates a Biome session for toad-set delegates (manual)

- [ ] In a test Linear team, with toad's app identity, create an issue via a tiny Go test harness or `toad` debug path using `CreateIssueOpts{Assignees: ["<human>", "Biome"]}`.
- [ ] Expected: issue shows assignee = human, delegate = Biome; within one Biome poll Biome posts a thought/elicitation on the issue (check Biome dashboard / logs). Record the result in the spec's "Biome delegation" section.
- [ ] If no session appears: stop and raise with the Biome side (Biome may need to accept app-created delegations, or toad must instead @mention Biome in a comment). Do not proceed to C2.

### Task C2: Delegation eligibility

**Files:**
- Modify: `cmd/incidentflow.go` (step 8), `CLAUDE.md`
- Test: `cmd/incidentflow_test.go`

**Interfaces:**
- Consumes: B1 `DelegateConfig`, B2 Findings fields.
- Produces:
  ```go
  // delegateEligible: Enabled && corroborated (len(f.SentryIssueIDs) > 0 after enforceCorroboration)
  // && f.Feasible && f.Confidence >= MinConfidence && has Evidence.Kind=="file" && strings.TrimSpace(f.ProposedSolution) != ""
  func delegateEligible(f investigation.Findings, cfg config.DelegateConfig) bool
  ```
  Eligible → `LinearResolvedAssignees = [owner, cfg.Agent]`. The reply already shows `_delegated to Biome_` via `assigneeReplySuffix`.

- [ ] **Step 1: Write failing tests**
  - `TestDelegateEligible` table: each condition false in turn → false; all true → true; disabled → false.
  - `TestIncident_DelegatesWhenEligible`: CreateIssue `Assignees == [owner, "Biome"]`.
  - `TestIncident_NoDelegateWithoutSentry`: non-Sentry downtime alert with file evidence → `Assignees == [owner]`.
- [ ] **Step 2:** FAIL. **Step 3:** implement. **Step 4:** PASS + `go test ./...`. **Step 5:** `gofmt -l .`; CLAUDE.md bullet; set `incident.delegate.enabled: true` on the server; `/release`.
