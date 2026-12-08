# Cron — scheduled agent check-ins

piduxd ships a durable scheduler so a session can wake itself up later:
"summarize overnight PRs every morning", "re-check the deploy in 20 min",
"remind me at 9 to ping the vendor". A fired check-in is injected as an
ordinary prompt, so it flows through the same transcript, events and
notifications as a message you typed yourself.

## Usage

In any live session (hosted or attached), from the pi TUI **or** any remote
client that can send a slash command:

```
/cron add <name> | <prompt> | <spec>
/cron list
/cron run  <name>        # fire now, without disturbing the schedule
/cron on   <name>        # resume a paused job
/cron off  <name>        # pause a job
/cron rm   <name>        # delete a job
```

`<name>` is a single word (no spaces); the prompt may contain spaces. Use the
pipes to separate the three fields of `add`.

Examples:

```
/cron add standup | Summarize open PRs and any failing CI from last night | @daily
/cron add deploy-check | Re-run `fly ps` and report anything not running | @every 20m
/cron add call | Call the vendor and log the outcome | @at 2026-01-01T09:00:00Z
/cron add tidy | Tidy the scratch notes file | 0 6 * * 1-5
```

## Schedule syntax

| Spec | Meaning |
|------|---------|
| `min hour dom month dow` | Standard 5-field cron. Supports `*`, `a`, `a-b`, `*/n`, `a-b/n`, and comma lists. Day-of-month / day-of-week use classic cron OR-when-both-restricted semantics. |
| `@every <dur>` | Recurring Go duration — `@every 45s`, `@every 20m`, `@every 24h`. |
| `@at <RFC3339>` | One-shot at an absolute instant — auto-disables after it fires. |
| `@hourly` `@daily` `@weekly` | Macros for `0 * * * *`, `0 0 * * *`, `0 0 * * 0`. |

Times are interpreted in the **daemon's local timezone** (the zone the
`piduxd` process runs in), which matches how people say "every morning".
Fire times are stored in UTC. An expression that can never fire (e.g.
`0 0 30 2 *`) is rejected at create time rather than hanging the scheduler.

## How it behaves

- **Durable.** Jobs live in the pidux sqlite db (`cron_jobs`), so schedules
  survive pi restarts and daemon restarts. The scheduler is a single daemon
  goroutine — it is not tied to any running pi process, so a check-in fires
  even when the session is idle.
- **Fires into the session.** A due job's prompt is delivered through the
  exact path a remote message takes (hosted RPC child or attached extension
  WS), tagged `source: "cron"`. The app shows it like any other turn.
- **Skips when busy.** If the session is mid-turn when a job comes due, the
  fire is recorded as `skipped` and the next slot retries — rather than
  piling up redundant follow-ups on a transcript that is already working.
- **One-shots retire.** `@at` jobs disable themselves after firing; recurring
  jobs advance to their next slot. Failures are recorded but never cancel a
  recurring schedule.
- **Runs are auditable.** Every fire (ok / error / skipped / manual) is
  written to `cron_runs` with a timestamp and detail.

## Architecture

- `daemon/internal/cron/` — schedule parser (`schedule.go` + tests), the
  `cron_jobs`/`cron_runs` store (`store.go`, shares the daemon's DB handle),
  and the ticker (`scheduler.go`).
- The scheduler depends on a `Firer` interface; `api.Server` implements it
  (`FirePrompt`) by reusing `deliverPrompt` — no duplicated dispatch.
- The extension exposes `/cron` (in `extension/pidux.ts`) and relays CRUD to
  the daemon over the extension WebSocket (`{type:"cron"}` → `cron_result`),
  so the hosted/attached child never needs the HTTP token.

## HTTP API (for UIs / automation)

```
GET    /api/sessions/{id}/cron          list a session's jobs
POST   /api/sessions/{id}/cron          {name, prompt, spec}
GET    /api/cron/jobs                   list all jobs
POST   /api/cron/jobs/{id}/run          fire now (manual run)
POST   /api/cron/jobs/{id}/enable       {enabled: bool}
DELETE /api/cron/jobs/{id}              delete
GET    /api/cron/jobs/{id}/runs          recent firings
```

All routes require the usual `Authorization: Bearer <token>` header.

## Not yet built

The chat-side **list component** (upcoming runs, last result, next fire, with
tap-to-run/edit) is deferred to the generic extension-component work
(backlog item 2). Today you manage schedules via `/cron` or the REST API.
