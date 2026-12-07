# pidux — backlog

Features we want, captured as design notes. **Not started** — implement
only when the operator green-lights a specific item.

## 1. Image + attachment support

Send images (and ideally arbitrary files) with a prompt from the app.

- Daemon: accept multipart/`base64` uploads → store under a per-session
  attachments dir → hand pi a path or use pi's native image input
  (pi models accept `input: ["text","image"]`; RPC `prompt` supports
  image content — verify exact shape in rpc docs before building).
- Attached sessions: the extension's `sendUserMessage` opts likely
  support image blocks — needs a `prompt` message variant on the ext WS.
- App: photo picker + in-chat image bubbles; thumbnails in the
  transcript, tap for full screen.
- Open questions: upload size limits, where blobs live (session db vs
  filesystem), retention/GC, non-image files → write to cwd + mention
  path vs refuse.

## 2. Extension-authored UI components ("first-class extension citizens")

Extensions should be able to declare rich, generic UI that renders inside
the chat — examples given: a **subagent extension** (subagents appear as
collapsible chat threads / group-chat inside the main chat) and a **goal
extension** (live checklist with progress bars).

Design direction:

- Generic component vocabulary, not per-extension widgets. Candidate
  primitives: `card`, `list/checkbox-list (progress)`, `thread`
  (collapsible nested chat), `progress`, `status-chip`, `kv-grid`,
  `button-row` (posts back to the extension), `tabs`.
- Wire format: extensions emit declarative component trees (JSON) via
  the existing extension WS subprotocol (like `setStatus`/`setWidget`
  today — extend that surface, e.g. `setComponent(id, tree)` + deltas),
  daemon relays as hub events; app renders from the schema. Everything
  declarative so *any* extension can compose anything.
- Interaction round-trips reuse the request/response correlation we
  already have for dialogs (`req_id` + `DeliverExt`).
- Discovery: components should degrade to text on older apps (every
  node carries a text fallback).
- Open questions: schema versioning, where the schema lives (repo
  `docs/` + a JSON-schema file both sides generate from?), state
  ownership (daemon caches latest tree per session so late joiners
  render correctly).

## 3. Cron extension — scheduled agent check-ins

A first-party pi extension: agent or user schedules future prompts
("check CI every morning", "re-check the deploy in 20 min").

- Natural home: `extension/pidux.ts` or a sibling `extension/pidux-cron.ts`
  loaded by hosted children; schedules persisted in the pidux db (survives
  restarts; pi's own docs may have a task/schedule primitive to build on —
  check `tasks.md`/automation docs first).
- UI: a **list component** (feature 2 vocabulary!) showing upcoming runs,
  last result, next fire; tap to run-now/edit/disable.
- Fire path: inject prompt via RPC/`prompt` (hosted) or
  `sendUserMessage` (attached); record runs as session entries so the
  transcript shows who/what woke the agent.
- Open questions: timezone rules, one-shot vs recurring syntax, max
  concurrency when a fire lands mid-run (queue vs skip).

## 4. Customizable notifications

- Baseline (audited 2026-12-07): **no webhooks/push**. `PiduxService`
  (foreground service, SPECIAL_USE type) holds a WS per server; on
  running→idle (`agent_settled`) it posts a *local* notification with
  title/preview and a deep link. No server-side push, so notifications
  are lost when the service dies or the phone is offline. Gaps: no
  "needs input" (dialog-blocked) ping, no per-event policy, no
  urgency, no fallback transport.
- Per-event matrix in app settings: agent done / needs input (dialog
  open) / error / cron check-in / component raised `notify`.
- Extension control: extensions (e.g. cron) annotate a run with a
  notification hint — `silent | normal | urgent` — agent- or
  extension-provided; app policy can override (e.g. always notify on
  needs-input).
- FCM/push vs foreground-only is the big architectural fork; consider
  ntfy-style webhook bridge for self-hosted users.
- Open questions: exactness of "agent is aware it's noteworthy" — expose
  a `pi.notifyUser(title, body, level)` extension API? (pi may already
  route `ctx.ui.notify` — decide whether that gains a "user-facing push"
  variant on our channel.)

## 5. File editing (in-app editor)

Let users edit files on the server directly from the app.

- Editor: **Monaco** (or CodeMirror 6 — lighter on mobile WebView) in an
  AndroidView WebView; syntax highlighting, dirty-state, save/conflict
  handling (if-match on mtime/hash, refuse clobber if the agent changed
  it underneath).
- Daemon: REST file API — list/read/write under allow-listed roots
  (session cwd by default), ETag-style conflict detection, atomic writes.
- Entry points: tap a file path in the transcript (tool chips already
  show paths) → open editor; a Files tab per session.
- Security: path traversal, symlink escape, max file size, and a
  kill-switch config (default read-only? deny-list for `.ssh`, `.pi/`,
  dotfiles with secrets?).
- Open questions: does it edit *outside* session cwds (probably a
  per-server config allow-list), diff/preview before save, and whether
  saves should tell pi (e.g. inject "user edited X" so the agent's
  context stays honest).
