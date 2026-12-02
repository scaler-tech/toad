# Toad MCP credentials runbook

Operator steps to give toad read-only data access (Sentry, CloudWatch, Metabase, PostHog) on the toad host.
Spec: `docs/superpowers/specs/2026-11-26-toad-incident-flow-design.md` ("Data access (MCP)", "MCP health").

Host facts (as of 2026-11-30): EC2 `i-0afc2965faed21c6b` in the management account (600773725070), eu-west-1,
management VPC `vpc-0717ef791e31a043a`, private IP `10.0.6.219`, user `toad`, supervisord from linuxbrew
(`/home/linuxbrew/.linuxbrew/etc/supervisor.d/toad.ini`), Claude CLI at `/home/toad/.local/bin/claude`,
toad config in `/home/toad/.toad.yaml`. The host itself is hand-built; its IAM roles and network access are
in the `scaler-tech/cdk` repo (PR #353, `SHARED_CONFIG.toad`).

Rules:
- Every credential is read-only. Never grant write scopes.
- No server uses browser OAuth. All secrets live in `/home/toad/.toad/secrets.env` (section 7).
- Do the sections in order: 1-6 create credentials, 7 installs them, 8 enables them.
- Sections 1-3 and 7 are done as of 2026-11-30.

## Data rule

Findings and tickets may cite counts, IDs and query shapes. They NEVER contain raw rows, names, emails or other personal data. Put this in each server's `hint` (section 8) and enforce it in Metabase group permissions (section 4).

## Credential inventory

Fill in the owner column when each item is created.

| Credential | Where stored | Expiry | Rotation owner |
|---|---|---|---|
| EC2 instance profile `toad-instance-eu-west-1` (+ assumed `toad-cloudwatch-read-*` roles) | AWS (IMDS, on the instance) | Auto-rotated by AWS | `<owner>` |
| Metabase API key (`METABASE_API_KEY`) | `/home/toad/.toad/secrets.env` | None (unless set in Metabase) | `<owner>` |
| Sentry internal integration token (`SENTRY_ACCESS_TOKEN`) | `/home/toad/.toad/secrets.env` | None | `<owner>` |
| Sentry assign token (`SENTRY_ASSIGN_TOKEN`, second internal integration) | `/home/toad/.toad/secrets.env` | None | `<owner>` |
| PostHog personal API key (`POSTHOG_API_KEY`) | `/home/toad/.toad/secrets.env` | None unless set | `<owner>` |
| `CLAUDE_CODE_OAUTH_TOKEN` (moved from toad.ini) | `/home/toad/.toad/secrets.env` | Per Anthropic account policy | `<owner>` |
| Linear client secret (moved from toad.ini) | `/home/toad/.toad/secrets.env` | None | `<owner>` |
| Slack app/bot tokens, Linear API token (moved from `.toad.yaml`) | `/home/toad/.toad/secrets.env` | None | `<owner>` |

To set or rotate any value without pasting it anywhere: `ssh -t 10.0.6.219 '~/bin/toad-set-secret NAME'` (hidden prompt,
upserts `NAME` in `secrets.env`), then do the full restart in section 7.

## 1. IAM (CloudWatch)

Purpose: CloudWatch Logs/Metrics read access in the production workload account, via the instance profile. No static AWS keys.

Managed in `scaler-tech/cdk` (deploy with the `CDK` workflow, plan then deploy per target):
- `ManagementToadInstanceRoleStack` (management): role + instance profile `toad-instance-eu-west-1`. Its only permission is
  `sts:AssumeRole` on `arn:aws:iam::066698849196:role/toad-cloudwatch-read-*`.
- `ToadCloudwatchAccessStack-<env>-<region>` (workload, opt-in per environment via `toadCloudwatchRead: true`; today prod-eu and
  prod-au): role `toad-cloudwatch-read-<env>-<region>`, trusted only for the toad instance role, read-only Logs Insights,
  log events, metrics and alarms. A new region (e.g. US) only needs the flag in its environment config, then a profile below.

One-time attach (management account):
```sh
aws ec2 associate-iam-instance-profile --region eu-west-1 --instance-id i-0afc2965faed21c6b \
  --iam-instance-profile Name=toad-instance-eu-west-1
```

Host side: `~/.aws/config` (no secrets) has one profile per environment; each CloudWatch MCP server (section 8) selects one
with `AWS_PROFILE`:
```ini
[profile toad-prod-eu]
role_arn = arn:aws:iam::066698849196:role/toad-cloudwatch-read-prod-eu
credential_source = Ec2InstanceMetadata
region = eu-west-1

[profile toad-prod-au]
role_arn = arn:aws:iam::066698849196:role/toad-cloudwatch-read-prod-au
credential_source = Ec2InstanceMetadata
region = ap-southeast-2
```

Verify (as `toad` on the host):
```sh
uvx --from awscli aws sts get-caller-identity --profile toad-prod-eu   # Arn: ...assumed-role/toad-cloudwatch-read-prod-eu/...
```

Rotation: credentials are auto-rotated by AWS.

## 2. Runtimes

Purpose: stdio MCP servers run through `uvx` (both are Python). No Node needed.

Installed (as `toad`): `brew install uv`. Pinned servers:
- CloudWatch: `awslabs.cloudwatch-mcp-server@0.3.2`
- Metabase: `mcp-for-metabase@0.4.0` (github.com/DominikPollok/mcp-for-metabase), run with `--with "mcp<2"`: the package does
  not pin `mcp`, and `mcp` 2.x removed `mcp.server.fastmcp`, so without the pin it crashes at import.

Verify:
```sh
timeout 120 uvx awslabs.cloudwatch-mcp-server@0.3.2 </dev/null; echo $?      # 0: starts and exits when stdin closes
uvx --with "mcp<2" mcp-for-metabase@0.4.0 serve --help
```

Rotation: bump the pinned versions deliberately. After a bump, check the dashboard for missing `allowed_tools` (the health probe
flags names that no longer exist).

## 3. Network (Metabase access)

Metabase (`https://metabase.sclr.run`) is on the internal infra ALB (`infra-internal-alb`, private IPs in `10.111.0.0/16`);
public DNS resolves to those private IPs, so people reach it over the Tailscale subnet router. The toad host does NOT use
Tailscale: it reaches the ALB directly over the management<->infra VPC peering. The ALB security group allows 443 from
`10.0.6.219/32` only (`InfrastructureInternalAlbStack`, `SHARED_CONFIG.toad.hostCidr`). If the host IP changes, update
that value and redeploy the infrastructure target.

Verify (as `toad`):
```sh
curl -s -o /dev/null -w "%{http_code}\n" https://metabase.sclr.run/api/health    # 200
```

## 4. Metabase

Purpose: read-only data queries through a restricted group and an API key.

Steps:
1. Admin > People > Groups: create `toad-readonly`.
2. Admin > Permissions: for this group grant "View data" on the agreed databases/tables only. Set "Create queries" to "No" (or "Query builder only") and deny native-query editing on any schema with personal data. Remove the group's access to everything else; check the built-in "All users" group does not widen it.
3. Admin > Settings > Authentication > API keys: create a key bound to group `toad-readonly`. Store it with `ssh -t 10.0.6.219 '~/bin/toad-set-secret METABASE_API_KEY'`.
4. Server: `mcp-for-metabase@0.4.0` (section 2), env `METABASE_URL` + `METABASE_API_KEY` + `METABASE_MCP_WRITE_MODE=read-only`.
5. Configure the server with `allowed_tools: [__discover__]` and restart (section 8 bootstrap). Read the server's tool list from the dashboard and put only read tools in `allowed_tools`. Leave out any create/update/delete tools.

Verify:
```sh
curl -s -H "x-api-key: $METABASE_API_KEY" https://metabase.sclr.run/api/user/current
```
Expect JSON for the API key user. The response lists `group_ids` only: confirm in Admin > People > Groups that the key user is in `toad-readonly` (plus "All users") and nothing else.

Rotation: no expiry by default. Rotate by creating a new key in the same group, updating `secrets.env`, doing the full restart (section 7), then deleting the old key.

Decision (2026-11-30): toad may read ALL Metabase databases with native SQL. The built-in `All Users` group (which every
key is also in) grants "Query builder and native" on every database, and Metabase applies the most permissive grant, so
`toad-readonly` cannot narrow it without restructuring groups for everyone. Accepted because the Metabase database connections
use read-only database users; the server's `read-only` write mode and strict SQL guard (single `SELECT`/`WITH`/`EXPLAIN`
statement) are extra layers. Key user: "Toad", non-superuser, groups All Users + `toad-readonly`. To narrow later: move people
into a separate group with today's All Users permissions, then set All Users to "No".

## 5. Sentry

Purpose: issue and event read access via the hosted Sentry MCP (`https://mcp.sentry.dev/mcp`).

Steps:
1. Sentry > Settings > Developer Settings > New Internal Integration. Name `toad`.
2. Permissions: `org:read`, `project:read`, `event:read`. Nothing else (all other scopes "No Access").
3. Save. Store the token with `ssh -t 10.0.6.219 '~/bin/toad-set-secret SENTRY_ACCESS_TOKEN'`.
4. After the section 8 bootstrap (`__discover__` placeholder), read the exact tool names from the dashboard. Put the read tools in `allowed_tools` (expected examples: `find_issues`, `get_issue_details`, `search_events`, `analyze_issue_with_seer`). Take the final list from the dashboard, not from this document. Leave out write tools.

Verify:
```sh
curl -s -H "Authorization: Bearer $SENTRY_ACCESS_TOKEN" https://sentry.io/api/0/organizations/
```
Expect your organization in the JSON. (If your Sentry is region-hosted, use your regional base URL.)

Rotation: internal integration tokens have no expiry. To rotate, create a new token on the integration, update `secrets.env`, do the full restart, then revoke the old token.

### 5b. Sentry assignee (write, separate token)

Purpose: `incident.sentry_assign` sets a Sentry issue's assignee to the owner of the incident ticket. It is toad's only
Sentry write, so it uses its own token. The read-only MCP token stays unchanged.

Steps:
1. Sentry > Settings > Developer Settings > New Internal Integration. Name `toad-assign`.
2. Permissions: Issue & Event `Read & Write`, Member `Read`. Nothing else.
3. Save. Store the token with `ssh -t 10.0.6.219 '~/bin/toad-set-secret SENTRY_ASSIGN_TOKEN'`.
4. Config (`incident:` in `/home/toad/.toad.yaml`):
   ```yaml
   sentry_assign:
     enabled: true
     url: https://us.sentry.io
     org: scaler-lf
   ```
5. Do the full restart in section 7.

Verify: the next filed incident reply shows "_Sentry issue assigned to <email>_" under the owner line. An owner who is not
a Sentry member (matched by email) is skipped with an INFO log line `sentry assign: owner is not a Sentry member`.

## 6. PostHog

Purpose: read-only product analytics through `https://mcp.posthog.com/mcp?readonly=true`.

Steps:
1. PostHog > Account settings > Personal API keys > Create. Label `toad`.
2. Scope the key to a single project and to read scopes only (no write scopes).
3. Store it with `ssh -t 10.0.6.219 '~/bin/toad-set-secret POSTHOG_API_KEY'`.
4. After the section 8 bootstrap (`__discover__` placeholder), read the tool names from the dashboard and set `allowed_tools`.

Verify:
```sh
curl -s -H "Authorization: Bearer $POSTHOG_API_KEY" https://eu.posthog.com/api/projects/ | head -c 300
```
Expect only the one project. (Use `us.posthog.com` if the project is in the US cloud.)

Rotation: rotate in PostHog (create new key, update `secrets.env`, full restart, delete old key). Set an expiry in PostHog only if you also schedule the rotation.

## 7. Secrets file, wrapper, supervisord

Purpose: one `0600` env file holds every secret; supervisord starts toad through a wrapper that exports it. Secrets move out of `environment=` in `toad.ini`.

Steps (as `toad`):
1. Create `/home/toad/.toad/secrets.env`:
   ```sh
   install -m 0600 /dev/null /home/toad/.toad/secrets.env
   ```
   Contents (one `KEY=value` per line, no `export`, quote values with special characters):
   ```
   CLAUDE_CODE_OAUTH_TOKEN=...
   TOAD_LINEAR_CLIENT_SECRET=...
   SENTRY_ACCESS_TOKEN=...
   METABASE_API_KEY=...
   POSTHOG_API_KEY=...
   ```
   Move the existing `CLAUDE_CODE_OAUTH_TOKEN` and Linear client secret from `toad.ini`. Copy any other secrets that are inline in `environment=` of `[program:toad]` too (Slack tokens, Linear API token, etc.), then remove them from `toad.ini`.
2. Create `/home/toad/bin/toad-run` (`chmod 0755`):
   ```sh
   #!/bin/sh
   set -a; . ~/.toad/secrets.env; set +a
   exec /home/linuxbrew/.linuxbrew/bin/toad "$@"
   ```
   If supervisord does not set `HOME`, replace `~` with `/home/toad`.
3. Edit `/home/linuxbrew/.linuxbrew/etc/supervisor.d/toad.ini`, `[program:toad]`:
   ```ini
   command=/home/toad/bin/toad-run
   environment=PATH="/home/toad/.local/bin:/home/linuxbrew/.linuxbrew/bin:/usr/bin:/bin"
   ```
   (`PATH` lets toad find `claude`, `uv`, `uvx` and `node`. Keep any non-secret variables in `environment=`; append them to this line.)
4. Apply with a full stop and start. `toad restart` keeps the OLD environment and will not pick up changes.
   ```sh
   supervisorctl reread && supervisorctl update
   supervisorctl stop toad
   supervisorctl start toad
   ```

Verify:
```sh
stat -c '%a %U' /home/toad/.toad/secrets.env      # 600 toad
grep -c -E 'TOKEN|SECRET|API_KEY' /home/linuxbrew/.linuxbrew/etc/supervisor.d/toad.ini   # 0
tr '\0' '\n' < /proc/$(supervisorctl pid toad)/environ | grep -c -E '^(SENTRY_ACCESS_TOKEN|METABASE_API_KEY|POSTHOG_API_KEY)='   # 3
```
(The `toad-run` wrapper `exec`s toad, so the PID is toad's.)

Rotation: any secret change = edit `secrets.env`, then full `supervisorctl stop toad` / `start toad`. Keep the file out of backups and git. Never paste its contents into tickets or Slack.

## 8. Config (`agent.mcp_servers`)

Purpose: tell toad which servers exist, which tools it may call, and where to alert.

Field notes:
- `url` (HTTP servers) or `command` + `args` (stdio). `headers` and `env` values expand `${VAR}` from toad's process environment.
- A server whose `${VAR}` is unset is skipped and shown red on the dashboard.
- `auth_token_env` is Bearer shorthand: if its variable is unset, the Authorization header is silently omitted (no skip). Prefer explicit `headers` with `${VAR}`, as below.
- `allowed_tools`: bare tool names (no `mcp__server__` prefix). Empty means ALL tools, including write tools, and toad warns at startup. Do not leave it empty; bootstrap with `[__discover__]`.
- `hint`: one paragraph of usage guidance for the prompt. Include the data rule.
- `agent.mcp_alert_channel`: channel NAME (not ID) that gets a message when a server turns unhealthy or recovers. The bot must be in the channel.

Add to `/home/toad/.toad.yaml`:

```yaml
agent:
  mcp_alert_channel: toad-alerts   # channel name; "" disables alerts
  mcp_servers:
    sentry:
      url: https://mcp.sentry.dev/mcp
      headers:
        Authorization: "Sentry-Bearer ${SENTRY_ACCESS_TOKEN}"
      allowed_tools:
        - __discover__   # replace with read tools listed on the dashboard
      hint: "Errors, issues and events. Cite issue IDs and counts only. No user emails, names or raw event payloads."

    cloudwatch-prod-eu:
      command: uvx
      args: ["awslabs.cloudwatch-mcp-server@0.3.2"]
      env:
        AWS_PROFILE: toad-prod-eu
        AWS_REGION: eu-west-1
        FASTMCP_LOG_LEVEL: ERROR
      allowed_tools:
        - __discover__   # replace with read tools from the dashboard
      hint: "Production EU application logs and metrics (eu-west-1). Use Logs Insights queries. Cite counts, timestamps and query shapes. Quote no personal data from log lines."

    cloudwatch-prod-au:
      command: uvx
      args: ["awslabs.cloudwatch-mcp-server@0.3.2"]
      env:
        AWS_PROFILE: toad-prod-au
        AWS_REGION: ap-southeast-2
        FASTMCP_LOG_LEVEL: ERROR
      allowed_tools:
        - __discover__
      hint: "Production AU application logs and metrics (ap-southeast-2). Same rules as cloudwatch-prod-eu."

    metabase:
      command: uvx
      args: ["--with", "mcp<2", "mcp-for-metabase@0.4.0", "serve", "--transport", "stdio"]
      env:
        METABASE_URL: https://metabase.sclr.run
        METABASE_API_KEY: "${METABASE_API_KEY}"
        METABASE_MCP_WRITE_MODE: read-only
      allowed_tools:
        - __discover__   # replace with read tools from the dashboard
      hint: "Business data via saved questions and read queries. Report counts, IDs and query shapes only. Never paste raw rows, names or emails."

    posthog:
      url: "https://mcp.posthog.com/mcp?readonly=true"
      headers:
        Authorization: "Bearer ${POSTHOG_API_KEY}"
      allowed_tools:
        - __discover__   # replace with read tools from the dashboard
      hint: "Product analytics. Report aggregate counts and event names only. No person-level data."
```

Bootstrap (no write-tool window):
WARNING: an empty or missing `allowed_tools` allows ALL tools, including write tools. Never start a server that way, not even briefly.
1. Add the block with `allowed_tools: [__discover__]` for every new server. This name never exists, so claude may only use `mcp__<server>____discover__` (zero real tools). The probe still lists the server's real tools on the dashboard.
2. Full restart (section 7 step 4). Each server first shows green with "probe failed once, re-checking: …"; after the 60-second re-probe it turns red with "allowed tools not offered by server: __discover__" and its tool names on the dashboard row.
3. Replace `__discover__` with the chosen read-only tool names from the dashboard. Do not guess names. The health probe checks that every `allowed_tools` name exists. Leave out any create/update/delete tool.
4. Full restart (section 7 step 4).

Verify:
- Dashboard (port 8008 via the socat proxy) shows green MCP rows for every server (sentry, cloudwatch-prod-eu, cloudwatch-prod-au, metabase, posthog).
- Check the log only after the restart timestamp (older lines may hold stale warnings): `awk -v t="<restart time>" '$0 >= t' <log path> | grep -i "all tools"` prints nothing. Use the log path from your config.
- A red row names the cause: unset `${VAR}` (check `secrets.env` and the full restart), unreachable host (section 3) or a missing IAM profile (section 1), or an `allowed_tools` name that does not exist.
- Stop one dependency (for example edit a key to be wrong), wait up to about 16 minutes (next 15-minute probe plus the 60-second confirming re-probe), and confirm an alert in `mcp_alert_channel`. Restore it and confirm the recovery message.

Rotation: health is re-probed at start and every 15 minutes, and a server only turns red after two failed probes in a row (the second is a re-probe 60 seconds after the first failure), so an expired or revoked credential shows red and alerts within about 16 minutes.

Usage visibility: incident tickets list the tools used per source under "How toad investigated", and the dashboard System tab counts sources used over 7 days. A source that is never used is a signal to check its `hint`.
