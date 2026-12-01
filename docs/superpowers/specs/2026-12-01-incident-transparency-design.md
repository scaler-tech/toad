# Incident flow: act on every alert, explain delegation, record how toad investigated

Date: 2026-12-01. Status: approved in conversation (user: "act on all of them, always assign to an engineer, in most
cases solvable and Biome-delegatable; if not, clearly say why so the assignee has full context; ticket still created";
"toad should clearly state its findings and how it found them, so we can measure performance").

## Goals

1. **Act on every alert** in `incident.channels` (top-level, allowlisted bot, not a recovery post):
   - Every alert ends in a Linear ticket with a human owner, or a link to the open ticket it repeats.
   - An investigation error or timeout still files a ticket ("analysis failed") with the alert text and an owner.
   - The hourly limit (`incident.max_per_hour`) queues alerts instead of dropping them.
2. **Bias to solvable.** Incident investigations always propose a concrete, buildable fix (files, change, test). When
   they cannot, they list `blockers`: what is unknown and what the owner must check or decide.
3. **Explain delegation.** Toad computes the delegation decision and its failed gates in Go and states them in the
   ticket ("Biome" section) and the Slack reply. A not-delegated ticket names every reason and the model's blockers.
4. **Record how toad investigated.** Toad itself records every tool call of the investigation (from the CLI's
   stream-json output, not model-reported). It summarises them per source and shows the summary in the ticket and
   the reply. It also persists the summary and counts metrics for the dashboard.
5. **Data-source evidence.** Evidence kinds `log`, `metric`, `query` and `analytics` let each claim cite the data
   source it came from.
6. Remove the prompt rule that asks for Sentry's Seer analysis (`analyze_issue_with_seer` is not an allowed tool).

## Non-goals

Re-assigning existing tickets, changing the owner algorithm, reprocessing missed alerts, Seer runs,
non-incident flows' reply format (they get tracing data but no new reply text).

## Decisions

- Tracing is per investigation (`agent.RunOpts.TraceTools`); other agent runs keep `--output-format json`.
- Source of a tool call: `mcp__<server>__<tool>` → `<server>`; `Read`/`Glob`/`Grep` → `code`; `Bash(...)` → `shell`.
- The trace is toad-set: `Findings.Trace` has json tag `trace` so it persists in `findings_json`, and `ParseFindings`
  always clears it so model output can never set it.
- Reply and ticket wording follows ASD-STE100 style (short sentences, one instruction per sentence).
- Queued alerts wait at most 6h for a slot; after that toad files the fallback ticket without an investigation.
