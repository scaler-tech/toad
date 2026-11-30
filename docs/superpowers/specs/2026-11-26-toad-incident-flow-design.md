# Toad incident flow — design

Date: 2026-11-26. Status: draft for review.

## Goal

In the Slack channels that Sentry (and other alerting bots) feed, toad reacts to
every alert without being asked. It does a root-cause analysis with real
production data, files a Linear ticket that holds the analysis and a proposed
solution, assigns an engineer who owns the problem, and — when the fix is
clear — delegates the ticket to Biome so Biome builds it.

Toad stays read-only. It never writes code, never changes data, and never calls
a write tool on any connected system.

## Flow

```
alert in incident channel (allowlisted bot, top-level post)
  -> rate limit (incident.max_per_hour)
  -> in-flight guard per Sentry issue (ClaimScoped("sentry:<id>", "incident"))
  -> already tracked?  open ticket  -> "already tracked <link>", reobserve, stop
                       done ticket  -> regression: continue, new ticket links old
  -> investigation on Fable 5.2 with code + Sentry + CloudWatch + Metabase + PostHog
  -> shadow mode: post analysis + would-be owner in thread, stop
  -> live mode:   owner = code ownership -> related issues -> round robin
                  delegate to Biome iff eligible
                  file ticket (always — no auto-file gate in incident channels)
                  reply in thread with link, owner + reason, delegation
```

Human messages in incident channels keep the normal routing (responder,
mentions). Only allowlisted bot posts enter the incident flow.

## Model use (Fable 5.2)

| Step | Model | Why |
|---|---|---|
| Incident investigation (RCA + proposed solution) | `claude-fable-5-2` (config `incident.model`) | Correlates a stack trace, code, logs and data across several tools; the analysis is what Biome builds from, so its quality decides the outcome. |
| Triage | not used in incident channels | Every alert is investigated; triage would only add a drop path. |
| Responder / ribbit Q&A | unchanged (`agent.model`) | Speed matters more; Fable is opt-in later if answers are weak. |
| Owner choice | no model — deterministic Go | Must be explainable and repeatable; the model only supplies the implicated files. |

Fable runs on the dedicated Claude seat. Throttling falls back to
`agent.fallback_api_key_env` as today. `incident.model` can be set back to
`sonnet` without a release.

## Owner choice

1. **Code ownership.** Files implicated by the findings (file evidence +
   `files_found`). One `git log` over those files in the resolved repo for
   `history_days` (365). Each commit weighs `0.5^(age_days / half_life_days)`
   (half life 90). Authors map to roster members by email or git name.
   Bot-authored commits (Biome's `hergen.dillema+toad@gmail.com` /
   `scaler-toad`, anything ending `[bot]`, plus `bot_authors`) are credited to
   the assignee of the Linear issue in their subject (`(INT-2542)`), else
   dropped. Non-roster and inactive authors are dropped. Clear answer: top
   member holds >= `clear_share` (0.5) of the weight and >= `min_weight` (1.0).
   CODEOWNERS in scaler-mono is disabled and team-level, so it is not used.
2. **Related-issue ownership.** Linear search for the top 3 implicated file
   basenames and the finding title, issues updated within `related_days` (180).
   Clear answer: one active roster member is assignee on >= 2 matches and on
   more than half of the matches that have a roster assignee.
3. **Round robin.** Next active roster member after the cursor in setting
   `incident_rr_cursor`.

The ticket and the Slack reply state the method and the reason, for example
"code ownership: 62% of recent changes to aggregate.py, export.py".

Linear's own team triage rotation was considered for step 3; it is per team and
not readable for toad's purpose, so toad keeps its own cursor.

## Biome delegation

Delegate (append `incident.delegate.agent`, default `Biome`, to the issue
assignees — the tracker already routes agent users to Linear's delegate slot)
only when all hold:
- Sentry-corroborated (alert came from an allowlisted bot with a Sentry ref),
- `feasible` and `confidence >= incident.delegate.min_confidence` (0.8),
- at least one `file` evidence item,
- a non-empty `proposed_solution`.

Infra/downtime alerts without code evidence are never delegated. Biome's own
readiness gate still applies; a bounce goes to the human assignee.

Must be verified live once before enabling: Linear creates a Biome agent
session when toad's app identity sets `delegateId` at issue creation.

## Data access (MCP)

| Server | Transport | Durable credential | Read-only guard |
|---|---|---|---|
| sentry | hosted HTTP `https://mcp.sentry.dev/mcp`, header `Authorization: Sentry-Bearer ${SENTRY_ACCESS_TOKEN}` | Sentry internal integration token (no expiry), scopes `org:read project:read event:read` | `allowed_tools` |
| cloudwatch | stdio `uvx awslabs.cloudwatch-mcp-server@<pinned>` | EC2 instance profile `toad-readonly` (eu-west-1), auto-rotated by AWS | IAM policy: `logs:StartQuery`, `logs:GetQueryResults`, `logs:StopQuery`, `logs:Describe*`, `logs:FilterLogEvents`, `cloudwatch:Get*`, `cloudwatch:List*`, `cloudwatch:Describe*` + `allowed_tools` |
| metabase | stdio, API-key MCP server, env `METABASE_URL=https://<metabase>.ts.net`, `METABASE_API_KEY` | Metabase API key bound to group `toad-readonly` (no expiry) | Metabase group permissions (view data on chosen DBs/tables, no native-query write) + `allowed_tools` |
| posthog | hosted HTTP `https://mcp.posthog.com/mcp?readonly=true`, `Authorization: Bearer ${POSTHOG_API_KEY}` | PostHog personal API key, read scopes, one project | `readonly=true` + `allowed_tools` |

No server uses browser OAuth. All secrets live in one `0600` env file
(`/home/toad/.toad/secrets.env`) loaded by a supervisord wrapper; config values
reference them as `${VAR}`.

Metabase is Tailscale-gated. The host (EC2, eu-west-1, user `toad`, supervisord
under linuxbrew) gets Tailscale:
- preferred: official apt package as a system service, joined with a tagged
  auth key `tag:toad` (tagged nodes do not expire); ACL allows `tag:toad` ->
  Metabase:443 only;
- fallback without root: `tailscaled --tun=userspace-networking
  --outbound-http-proxy-listen=localhost:1055` as a supervisord program, and
  only the metabase server gets `HTTPS_PROXY=http://localhost:1055`.

Data rule: findings and tickets may cite counts, IDs and query shapes; they
never contain raw rows, names, emails or other personal data.

## MCP health

Toad probes every MCP server at startup and every 15 minutes (initialize +
tools/list over the server's transport), checks every `allowed_tools` name
exists, stores the result in setting `mcp_health` for the dashboard, and posts
to `agent.mcp_alert_channel` on a healthy<->unhealthy change. Investigations
only list healthy servers as data sources and say which ones were unavailable.

## Rollout

1. Part A: MCP plumbing + health + infra (no behavior change for users).
2. Part B in `incident.mode: shadow` for a week; review analysis quality and
   owner picks in the threads.
3. `incident.mode: live` (tickets + owners).
4. Part C: verify Biome session creation, then `incident.delegate.enabled: true`.

## Out of scope

Paging/on-call integration, auto-resolving Sentry issues, reassigning existing
tickets, Fable for the responder.
