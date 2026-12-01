# Incident transparency and act-on-every-alert Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Every incident alert ends in an owned Linear ticket that says what toad found, how it found it (recorded by toad, not the model), and why it was or was not delegated to Biome.

**Architecture:** The agent layer gains an opt-in stream-json mode that returns every tool call. The investigation runner turns those calls into a per-source `Trace` on `Findings`. The incident flow computes the delegation decision with explicit reasons, files a ticket in every outcome (including failed investigations and rate-limited alerts), and renders trace + delegation in the ticket body and Slack reply. Counters feed a small dashboard panel.

**Tech Stack:** Go 1.x, Claude Code CLI (`--output-format stream-json --verbose`), SQLite (`metrics_hourly`), existing dashboard (`cmd/status.go`, `cmd/web/dashboard.html`).

**Spec:** `docs/superpowers/specs/2026-12-01-incident-transparency-design.md`

## Global Constraints

- Git: do NOT commit. The repo only commits through `/release`. Each task ends with `gofmt -l .` (empty), `go vet ./...`, and the named tests instead of a commit step.
- Toad stays read-only. No new write tools, no assignee changes on existing tickets.
- All user-visible text (Slack replies, ticket sections) uses short ASD-STE100-style sentences.
- Model output can never set toad-owned fields (`Trace`, delegation decision, `OwnerNote`, `UnavailableSources`).
- Non-incident agent runs keep `--output-format json`; only investigations set `TraceTools`.
- `golangci-lint run ./...` must stay at 0 issues (misspell uses US spelling: "analyze", "summarize").

## Review Focus

- **Stream output with non-JSON lines or a missing `result` event** (CLI warnings, a killed process): parsing must not panic; a missing `result` event is an error, like an unparsable envelope today. Test in Task 1.
- **An investigation that makes zero tool calls**: the trace line must read "no tools used", not be empty or omitted, because that is the signal of a weak analysis. Test in Task 2.
- **The fallback ticket path when the owner picker has no files** (investigation failed): owner must still come from related issues or round robin, never "Unassigned" while the roster has active members. Test in Task 4.
- **A queued alert whose Slack thread gets the same Sentry issue again while it waits**: the scoped claim must make the second delivery skip, not queue twice. Test in Task 4.
- **A model that returns `confidence` above 1 or `feasible:true` with an empty `proposed_solution`**: the delegation reasons must list "no proposed solution", and the reply must still say "Not delegated". Test in Task 3.

---

### Task 1: Agent stream-json tracing

**Files:**
- Modify: `internal/agent/provider.go` (RunOpts, RunResult)
- Modify: `internal/agent/claude.go` (buildArgs, output parsing)
- Test: `internal/agent/claude_test.go`

**Interfaces:**
- Produces:
  - `RunOpts.TraceTools bool`: when true, `buildArgs` emits `--output-format stream-json --verbose` instead of `--output-format json`.
  - `type ToolCall struct { Name string; Input json.RawMessage; IsError bool }` in `provider.go`.
  - `RunResult.ToolCalls []ToolCall` (nil when not tracing).
  - `func parseStream(output []byte) (*RunResult, error)` in `claude.go`.

- [ ] **Step 1: Write the failing tests**

```go
func TestBuildArgs_TraceToolsUsesStreamJSON(t *testing.T) {
	args := buildArgs(RunOpts{Prompt: "p", TraceTools: true})
	// contains "--output-format","stream-json" and "--verbose"; does not contain "json" as the output-format value
}

func TestParseStream_CollectsToolCallsAndResult(t *testing.T) {
	// fixture lines (one JSON object per line), in this order:
	// {"type":"system","subtype":"init"}
	// {"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"mcp__sentry__get_issue_details","input":{"issueId":"X-1"}}]}}
	// {"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","is_error":true}]}}
	// {"type":"assistant","message":{"content":[{"type":"tool_use","id":"t2","name":"Read","input":{"file_path":"a.go"}}]}}
	// not json warning line
	// {"type":"result","subtype":"success","is_error":false,"result":"{\"feasible\":true}","session_id":"s","total_cost_usd":0.5}
	// assert: Result == `{"feasible":true}`, SessionID "s", CostUSD 0.5,
	// ToolCalls == [{Name:"mcp__sentry__get_issue_details",IsError:true,...},{Name:"Read",IsError:false,...}]
}

func TestParseStream_NoResultEventIsError(t *testing.T)   // only tool_use lines -> non-nil error
func TestParseStream_ErrorResultIsEnvelopeError(t *testing.T) // result with is_error:true -> *envelopeResultError (same type parseEnvelope returns)
```

- [ ] **Step 2: Run** `go test ./internal/agent/ -run 'TestBuildArgs_TraceTools|TestParseStream' -v` — expect FAIL (undefined).
- [ ] **Step 3: Implement.** In `Run`, call `parseStream` when `opts.TraceTools`, else `parseEnvelope`. `parseStream` scans line by line (`bufio.Scanner` with a 16MB max token), skips non-JSON lines, matches `tool_result.tool_use_id` to the `tool_use.id` to set `IsError`, and builds the result from the `result` event exactly as `parseEnvelope` does. Keep the existing throttle/fallback detection working on the result text.
- [ ] **Step 4: Run** `go test ./internal/agent/ -v` — expect PASS (all existing agent tests too).
- [ ] **Step 5: Verify** `gofmt -l .` empty, `go vet ./internal/agent/`.

---

### Task 2: Investigation trace, evidence kinds, blockers, prompt rules

**Files:**
- Modify: `internal/investigation/investigation.go` (Evidence.Kind doc, Findings fields)
- Create: `internal/investigation/trace.go`
- Modify: `internal/investigation/runner.go` (set TraceTools, attach trace)
- Modify: `internal/investigation/parse.go` (clear Trace after unmarshal)
- Modify: `internal/investigation/prompt.go` (schema + incident rules + Seer rule)
- Test: `internal/investigation/trace_test.go`, `runner_test.go`, `parse_test.go`, existing prompt tests

**Interfaces:**
- Consumes: `agent.RunResult.ToolCalls`, `agent.ToolCall` (Task 1).
- Produces:
  - `Evidence.Kind` values: `file | commit | sentry | thread | log | metric | query | analytics`.
  - `Findings.Blockers []string` json `blockers`: model-reported; what is unknown and what the owner must check or decide.
  - `Findings.Trace *Trace` json `trace,omitempty`: toad-set, cleared by `ParseFindings`.
  - `type Trace struct { Sources []SourceUsage; ToolCalls int; ToolErrors int; DurationMS int64; CostUSD float64; Model string }`
  - `type SourceUsage struct { Name string; Calls int; Errors int; Tools []string }` — `Tools` is the distinct tool names (without the `mcp__<server>__` prefix), first-seen order.
  - `func BuildTrace(calls []agent.ToolCall, duration time.Duration, costUSD float64, model string) *Trace` — sources sorted by Calls desc, then Name.
  - `func (t *Trace) Summary() string` — one line for Slack and the ticket.

- [ ] **Step 1: Write the failing tests**

```go
func TestBuildTrace_GroupsBySource(t *testing.T) {
	calls := []agent.ToolCall{{Name: "mcp__sentry__get_issue_details"}, {Name: "mcp__sentry__get_event_stacktrace", IsError: true},
		{Name: "Read"}, {Name: "Grep"}, {Name: "Read"}, {Name: "mcp__cloudwatch-prod-eu__execute_log_insights_query"}, {Name: "Bash(gh pr view:*)"}}
	tr := BuildTrace(calls, 252*time.Second, 0.84, "claude-fable-5-2")
	// Sources: [{code 3 0 [Read Grep]}, {sentry 2 1 [get_issue_details get_event_stacktrace]}, {cloudwatch-prod-eu 1 0 [execute_log_insights_query]}, {shell 1 0 [...]}]
	// ToolCalls 7, ToolErrors 1
}
func TestTraceSummary(t *testing.T) {
	// == "code 3 · sentry 2 (1 failed) · cloudwatch-prod-eu 1 · shell 1 — 4m12s, $0.84"
}
func TestTraceSummary_NoTools(t *testing.T) // BuildTrace(nil, 30*time.Second, 0.1, "m").Summary() == "no tools used — 30s, $0.10"
func TestParseFindings_IgnoresModelTrace(t *testing.T) // JSON with "trace":{"ToolCalls":99} -> Findings.Trace == nil
func TestRunner_AttachesTraceAndSetsTraceTools(t *testing.T) // mock provider asserts opts.TraceTools == true; returns 2 ToolCalls; findings.Trace.ToolCalls == 2
func TestBuildPrompt_IncidentRequiresSolutionAndBlockers(t *testing.T)
	// incident prompt contains: `"blockers"` in the schema example; the rule text "always fill proposed_solution";
	// the rule text "fill blockers"; evidence kinds "log", "metric", "query", "analytics"
func TestBuildPrompt_NoSeerRule(t *testing.T) // prompt with SentryRefs does not contain "Seer"
```

- [ ] **Step 2: Run** `go test ./internal/investigation/ -v` — expect the new tests to FAIL.
- [ ] **Step 3: Implement.**
  - `Summary()` format: sources joined by ` · `, each `<name> <calls>` plus ` (<n> failed)` when Errors > 0; then ` — <duration>, $<cost 2dp>`. Duration: `4m12s` style (`time.Duration.Round(time.Second).String()`), `30s` under a minute.
  - Runner: set `opts.TraceTools = true`; after parsing, `findings.Trace = BuildTrace(result.ToolCalls, result.Duration, result.CostUSD, model)`.
  - Prompt, incident rules (replace the Seer rule with "use the sentry MCP tools to read the full issue, stack trace and breadcrumbs BEFORE concluding"):
    - "always fill proposed_solution with a concrete, buildable fix: the files, the change, and the test that proves it — even at low confidence"
    - "fill blockers with what you could not confirm and what the owner must check or decide; leave it empty only when the fix is ready to build"
    - "cite data-source evidence with kind log (log group + query), metric (namespace/metric), query (Metabase database + query shape) or analytics (PostHog insight/query)"
  - Schema example: add `"blockers": []` after `acceptance_criteria`; add one `{"kind": "log", ...}` evidence example.
- [ ] **Step 4: Run** `go test ./internal/investigation/ -v` — PASS.
- [ ] **Step 5: Verify** `gofmt -l .`, `go vet ./...`, `go build ./...` (callers compile).

---

### Task 3: Delegation decision with reasons; ticket and reply rendering

**Files:**
- Modify: `cmd/incidentflow.go` (`delegateEligible` → decision; `incidentAssignees`; shadow + live replies)
- Modify: `internal/investigation/investigation.go` (toad-set `Delegation` field)
- Modify: `internal/ticket/compose.go` (Biome + "How toad investigated" + Blockers sections)
- Test: `cmd/incidentflow_test.go`, `internal/ticket/compose_test.go`

**Interfaces:**
- Consumes: `Findings.Blockers`, `Findings.Trace`, `(*Trace).Summary()` (Task 2).
- Produces:
  - `type DelegationNote struct { Delegated bool; Agent string; Reasons []string }` in `investigation.go`; `Findings.Delegation *DelegationNote` json `-`.
  - `func delegationDecision(f investigation.Findings, cfg config.DelegateConfig, repoPath string) (bool, []string)` in `cmd/incidentflow.go`. `delegateEligible` becomes `ok, _ := delegationDecision(...)`.
  - Reason strings (exact, in this order, all that apply):
    - `delegation is turned off`
    - `the alert has no Sentry issue to check the fix against`
    - `the analysis did not confirm a root cause`
    - `confidence <c> is below <min>` (both `%.2f`)
    - `there is no proposed solution`
    - `no cited code file exists in the repo`

- [ ] **Step 1: Write the failing tests**

```go
func TestDelegationDecision_AllReasons(t *testing.T) // disabled cfg, no sentry, infeasible, conf 0.5<0.8, blank solution, no file evidence -> false + all 6 reasons in order
func TestDelegationDecision_Eligible(t *testing.T)   // existing eligible fixture -> true, nil reasons
func TestDelegationDecision_ConfidenceAboveOneStillNeedsSolution(t *testing.T) // conf 1.7, feasible, empty solution -> false, reasons == ["there is no proposed solution"]
func TestComposeIncidentFiledReply_NotDelegated(t *testing.T)
	// reply contains ":hand: Not delegated to Biome:" and each reason; contains "*How I investigated:* code 3 · sentry 2"; contains "Blockers:" bullets when Blockers set
func TestComposeIncidentFiledReply_Delegated(t *testing.T) // contains ":robot_face: Delegated to Biome — it will open a PR."
func TestComposeBody_BiomeAndInvestigationSections(t *testing.T)
	// ComposeBody with Delegation{false,"Biome",[r1,r2]}, Blockers [b1], Trace -> sections in order after Owner:
	// "## Biome" ("Not delegated. Reasons:" + bullets r1,r2), "## Open questions for the owner" (b1), "## How toad investigated" (Summary line + one bullet per source: "<name>: <calls> calls — tools: a, b")
```

- [ ] **Step 2: Run** `go test ./cmd/ ./internal/ticket/ -run 'Delegation|ComposeIncidentFiledReply|BiomeAndInvestigation' -v` — FAIL.
- [ ] **Step 3: Implement.** In `runIncident`, compute the decision once, store it in `findings.Delegation` before `FileOrUpdate`, and use it for both assignees and the reply. Shadow reply: replace `*Would delegate:*` with the same Biome line ("Would delegate to Biome." / "Would not delegate to Biome: <reasons>"). Live reply order: filed line, owner line, Biome line, blockers (max 3 bullets), `*How I investigated:* <summary>`, then the reasoning. Ticket section headings exactly as in the test; omit each when empty.
- [ ] **Step 4: Run** `go test ./cmd/ ./internal/ticket/ -v` — PASS.
- [ ] **Step 5: Verify** `gofmt -l .`, `go vet ./...`, `golangci-lint run ./...`.

---

### Task 4: Act on every alert — fallback ticket and queued rate limit

**Files:**
- Modify: `cmd/incidentflow.go` (`runIncident`, `rateLimiter`, reply constants)
- Test: `cmd/incidentflow_test.go`

**Interfaces:**
- Consumes: `pickIncidentOwner`, `deps.ticketEngine.FileOrUpdate`, `ticket.SourceIncident` (existing).
- Produces:
  - `func (r *rateLimiter) Wait(ctx context.Context, max time.Duration, sleep func(time.Duration)) bool` — returns true once a slot is free, false after `max` or ctx done. `sleep` is injectable for tests (production: `time.Sleep`); poll every minute.
  - `func fallbackFindings(msg *islack.IncomingMessage, cause string) *investigation.Findings` — Title `"Alert: " + firstLine(msg.Text)` (max 120 chars), Problem = full alert text, Feasible false, Blockers `["toad could not analyze this alert: <cause>. Check the alert and the logs manually."]`.
  - Reply constants:
    - `incidentQueuedReply = ":hourglass: Many alerts this hour. This alert is queued. I will investigate it when a slot is free."`
    - `incidentFallbackReplyPrefix = ":warning: I could not analyze this alert, so I filed it without an analysis."`
  - `const incidentQueueMax = 6 * time.Hour`

- [ ] **Step 1: Write the failing tests**

```go
func TestRunIncident_InvestigationErrorStillFilesAssignedTicket(t *testing.T)
	// runner returns error; roster of 2 active members, no git history, no related issues
	// -> FileOrUpdate called once; LinearResolvedAssignees == [round-robin member]; Delegation.Delegated == false;
	//    reply starts with incidentFallbackReplyPrefix and contains the ticket URL
func TestRunIncident_RateLimitedAlertIsQueuedThenInvestigated(t *testing.T)
	// limiter full; injected sleep advances the fake clock 61 minutes -> investigation runs, ticket filed;
	// a queued notice was posted before (outcome.Notices contains incidentQueuedReply)
func TestRunIncident_QueueTimeoutFilesFallbackTicket(t *testing.T) // limiter never frees within incidentQueueMax -> fallback ticket filed, no investigation
func TestRunIncident_DuplicateWhileQueuedSkips(t *testing.T) // second delivery with same Sentry ref while first waits -> second returns nil (claim held)
func TestRateLimiterWait(t *testing.T) // frees after window; returns false on ctx cancel
```

- [ ] **Step 2: Run** `go test ./cmd/ -run 'RunIncident_|RateLimiterWait' -v` — FAIL.
- [ ] **Step 3: Implement.** `incidentOutcome` gains `Notices []string`, posted in the thread by `handleIncident` before the final reply. Keep the claim held while waiting. A queued alert re-checks `alreadyTrackedIncident` after the wait. The fallback path uses the same owner, delegation-decision (always not delegated, reason list from `delegationDecision`) and filing code as a normal investigation, plus `incrementMetric(..., "incident_fallback")`. Remove `incidentRateLimitedReply` and the investigation-failed CTA reply (no longer reachable); keep the CTA only for a ticket-filing error.
- [ ] **Step 4: Run** `go test -race ./cmd/ -v` — PASS.
- [ ] **Step 5: Verify** `gofmt -l .`, `go vet ./...`, `golangci-lint run ./...`.

---

### Task 5: Metrics and dashboard panel

**Files:**
- Modify: `cmd/incidentflow.go` (counters)
- Modify: `cmd/status.go` (`apiData` incident block)
- Modify: `cmd/web/dashboard.html` (panel)
- Test: `cmd/status_test.go`, `cmd/incidentflow_test.go`

**Interfaces:**
- Consumes: `findings.Trace`, `findings.Delegation` (Tasks 2–3), `incrementMetric`, `state.DB.MetricSeriesDaily`.
- Produces:
  - Counters, one increment per filed incident ticket: `incident_filed`; `incident_delegated` or `incident_not_delegated`; `incident_fallback` (Task 4); `incident_source:<name>` once per source used (Calls > 0); `incident_no_tools` when `ToolCalls == 0`.
  - `apiData.Incident *apiIncidentStats` json `incident,omitempty`: `{ Days int; Filed, Delegated, NotDelegated, Fallback, NoTools int; Sources map[string]int }` — 7-day sums. Source names come from `cfg.Agent.MCPServers` keys plus `code` and `shell`.

- [ ] **Step 1: Write the failing tests**

```go
func TestRunIncident_CountsMetrics(t *testing.T) // filed + not_delegated + source:sentry + source:code incremented once each
func TestAPIData_IncidentStats(t *testing.T)       // seeded metrics_hourly rows -> /api/data "incident" sums over 7 days; Sources has "sentry"
```

- [ ] **Step 2: Run** `go test ./cmd/ -run 'CountsMetrics|IncidentStats' -v` — FAIL.
- [ ] **Step 3: Implement** the counters in the live filing path and the API block (omit when `incident.mode` is off). Dashboard: a card "Incidents (7 days)" next to the MCP health card: Filed, Delegated to Biome (with % of filed), Not delegated, Fallback (no analysis), Investigations without tools, and a per-source usage row. Follow the existing card markup and CSS in `dashboard.html`.
- [ ] **Step 4: Run** `go test ./cmd/ -v` — PASS.
- [ ] **Step 5: Verify** full suite: `gofmt -l .`, `go build ./...`, `go vet ./...`, `go test ./...`, `go test -race ./cmd/ ./internal/agent/ ./internal/investigation/`, `golangci-lint run ./...` (0 issues).

---

### Task 6: Docs

**Files:**
- Modify: `CLAUDE.md` (incident bullets: every alert acts, queue, fallback ticket, delegation reasons, trace, evidence kinds, counters; agent bullet: TraceTools/stream-json for investigations)
- Modify: `docs/runbooks/toad-mcp-credentials.md` (one line: tool usage per source is visible in tickets and on the dashboard; a source never used is a signal to check its hint)

- [ ] **Step 1:** Update the docs to match Tasks 1–5 exactly (names, reply texts, metric names).
- [ ] **Step 2: Verify** `gofmt -l .` empty and `go test ./...` still PASS.
