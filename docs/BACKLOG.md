# pidux — backlog

Features we want, captured as design notes. **Not started** — implement
only when the operator green-lights a specific item.

## 1. Image + attachment support

**Shipped (v1.5.19 images, v1.5.20 files).** App composer has a photo
picker (downscaled JPEGs ≤ 8 per prompt) and a document picker (arbitrary
files ≤ 8 × 20 MB). Images ride pi's RPC `images` field (hosted) or the
extension WS (attached); ingest extracts base64 blobs to
`~/.local/share/pidux/attachments/<session>/<sha256>.<ext>` so transcripts
stay lean; bubbles render thumbnails with a full-screen viewer. Arbitrary
files are written into the session's working directory by the daemon
(collision-safe, name-whitelisted, no dotfiles/traversal) for both hosted
and attached sessions, and the prompt carries a
`[pidux attachments]: a, b — read them with your tools` marker the agent
follows; clients strip the marker and render file chips (previews and
notifications hide it too). Remaining ideas: non-image deep-linking (tap
chip → in-app viewer) and upload progress.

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

**Phase 1 shipped (schema + daemon cache/relay + REST + app renderer +
extension API).** See `docs/COMPONENTS.md` for the contract. Extensions
publish declarative trees via `globalThis.piduxComponents.setComponent(id,
tree, title)`; the daemon caches the latest tree per (session, id), replays
on chat open (`GET /api/sessions/{id}/components`) and live-updates via
`component`/`component_remove` hub events; the app renders the whole
vocabulary (card/row/list/checkbox-list/progress/status-chip/kv-grid/
button-row/thread/tabs/divider) with `text`-fallback degradation for unknown
types. Buttons round-trip through `POST /api/sessions/{id}/component_action`
→ daemon-owned (`pidux:`) handled in-daemon (cron run/pause/remove),
extension-owned relayed back over the ext WS. The daemon-rendered cron list
is consumer #1. Consumer #2 shipped with it: **`/goal`** — a durable
per-session checklist (`goals` table) with add/done/rm/clear from the pi
TUI (attached via the ext WS, hosted children via REST) and a checkbox card
with progress + tap-to-toggle/remove in the app — the goal extension from
the original design notes below, realized as schema's second consumer.

Original design notes:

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

**Shipped (engine + `/cron` command).** The scheduler lives in the daemon
(`daemon/internal/cron`): a single ticker wakes every 15s, scans `cron_jobs`
(durable in sqlite, so schedules survive pi/daemon restarts) and fires due
jobs through the *same* prompt path a remote message takes
(`Server.deliverPrompt`), tagged `source:"cron"` — so a check-in is
indistinguishable from a user message in the transcript and events. Users
manage schedules with `/cron` in any session (hosted or attached); the
extension relays CRUD over the WS it already has (`{type:"cron"}` →
`cron_result`), so the child needs no HTTP token.

- Schedule syntax: 5-field cron (`0 7 * * *`), `@every 20m`, `@at <RFC3339>`
  (one-shot), and `@hourly`/`@daily`/`@weekly`. Times are the daemon's local
  zone; fire times are stored UTC. (Resolved open questions.)
- One-shot vs recurring: `@at` is one-shot (auto-disables after firing);
  cron/`@every`/macros recur. `enabled` lets a job be paused/resumed.
- Max concurrency when a fire lands mid-run: **skip** (recorded as a
  `skipped` run; next slot retries) — a check-in that finds the agent
  already working is redundant and queueing would spam the transcript.
- Runs are recorded in `cron_runs` (status ok/error/skipped/manual + detail),
  surfaced at `GET /api/cron/jobs/{id}/runs`; REST also covers create/list/
  run-now/enable/delete under `/api/sessions/{id}/cron` and `/api/cron/jobs`.
- The **list component** shipped with feature 2 (daemon-rendered
  `pidux:cron` card: status chip, schedule, next fire, run/on-off/remove
  buttons per row). Last gap — the card going stale when the *scheduler*
  fired a job (only user mutations re-rendered it) — is closed: the tick
  reports touched sessions through `Scheduler.OnJobsChanged` and each
  card re-publishes. **Item complete.**

_(original design notes below retained for history)_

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
- (Resolved) timezone rules, one-shot vs recurring syntax, and concurrency
  are settled above.

## 4. Customizable notifications

**Phase 1 shipped (policy + needs-input + extension notify).** The
foreground-service WS transport, per-event on/off matrix, three urgency
levels (silent/normal/urgent → channel importance), needs-input pings
(hosted ctx.ui dialogs) and the extension-initiated notify path are
live. Remaining: the FCM relay transport below (survives service death /
offline) and the Google project setup for it.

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
- FCM/push transport — **researched 2026-12-07, pattern chosen**: copy
  Home Assistant's relay architecture (verified against their source).
  FCM (Firebase Cloud Messaging) is indeed the standardized Android
  push transport. HA's trick: the *app* owns the Firebase identity —
  it gets an FCM token from HA's hosted relay (`mobile-api.home-
  assistant.io`) and receives a opaque `remote_push` URL; the *server*
  (any HA install, home-built included) just POSTs notification JSON
  to that URL and never touches Firebase. Translating to pidux:
  1. App (with `google-services.json` from the operator's Google
     project — set up when this item starts) registers an FCM token
     with the pidux relay → gets back a per-device push URL.
  2. App hands each daemon its push URL (ServerConfig field or WS
     registration); daemon POSTs `{title, body, server, session}` on
     noteworthy events (agent settled, needs-input, cron w/ urgency).
  3. Anyone self-building the app/daemon can point at their own relay
     instance (same open-source relay, their Firebase config) — same
     guarantee HA gives: no Google project needed for BYO servers.
  Keep the WS/local-notification path as the zero-config default; push
  is additive. Consider **UnifiedPush** support (ntfy-compatible,
  Google-free) as the opt-out transport.
- Open questions: relay hosting (who runs the official one, rate
  limits, privacy of push payloads — encrypt payload client-side so
  the relay only routes?), urgency levels (`silent|normal|urgent`) —
  agent- or extension-provided; app policy can override (e.g. always
  notify on needs-input); per-event matrix in app settings.

## 5. File editing (in-app editor)

**MVP shipped.** Daemon REST: `GET/POST /api/sessions/{id}/file` —
session-cwd-scoped reads and CAS (sha256 ETag) writes; 409 conflict with
the current hash instead of clobbering; atomic temp+rename; text-only
NUL/UTF-8 sniff; 1 MB cap; dotfiles/dot-dirs and a sensitive-name list
refused; symlink *and hard-link* escapes refused (unit-tested); traversal
rejected explicitly rather than silently re-based. App: `EditorScreen` =
CodeMirror 5 from assets (offline, 13 language modes, dark theme,
Ctrl-S, close-brackets/active-line) in a WebView with a JS bridge; save
is compare-and-swap with a reload-vs-overwrite conflict dialog; discard
guard when leaving dirty. Entry points: tap a file chip in a user bubble,
or Composer **+ → Open file…**, which opens a real directory browser
(`GET /api/sessions/{id}/files`: dirs first, sizes, dotfiles/symlinks/oversized
never offered — the picker only lists what the editor would accept; typing a
path remains as a footer affordance). On-device E2E: browse → open → edit →
save writes to disk with the CAS hash.
Settled open questions: session cwd only (a per-server allow-list can
widen additively later), no save→pi notification yet (below).
Remaining ideas: inject "user edited X" into the agent's context so its
model view stays honest; a Files tab browsing the cwd; diff preview
before save; editing through attached sessions when cwd is remote.

Originally: let users edit files on the server directly from the app.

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

## 6. Ship a smaller APK ("only what's necessary")

**Shipped.** `isMinifyEnabled`/`isShrinkResources` on release + a
kotlinx-serialization/commonmark proguard ruleset: the rolling `main`
prerelease now carries R8-shrunk **`app-release.apk` (1.9 MB, from 19 MB
— 90%)** plus unshrunk `app-debug.apk` as a bisection fallback. R8 also
tree-shook `material-icons-extended` (kept as a dependency — the ~20
icons we use are what survives), so the planned icon swap stayed on the
do-not-both list.

Measured 2026-12-07 against the 19 MB rolling `app-debug.apk`
(v1.5.14) vs ranch-native (1.2 MB, `/root/src/ranch-2/mobile-native`,
same 12.5k-LOC problem domain, Views-only, deps = okhttp+okio only).

**Where the 19 MB lives:** essentially all DEX. Uncompressed: 61.5 MB
dex, 0.42 MB resources.arsc, 0.08 MB native libs (4 ABIs), 0.04 MB
res/assets. No bundled binaries or media to blame.

**Three stacked causes, biggest levers first:**

1. **Unshrunk builds ship.** Rolling APK = `:app:assembleDebug`, and
   even release has `isMinifyEnabled = false` — R8 never runs. Fix:
   `isMinifyEnabled = true` + `shrinkResources = true` on release
   (needs proguard rules for kotlinx-serialization `@Serializable`
   models + Markwon if it degrades), and point the rolling `main`
   prerelease at the release artifact instead of debug. Typically
   −50–70% on a Compose app → ~7–9 MB with zero refactor.
2. **`material-icons-extended`** bundles thousands of icons; we
   reference 17 (`grep -rho "Icons\.[A-Za-z]*\.[A-Za-z]*"`). Replace
   with `icons.filled` defaults / per-icon imports from
   `material-icons-core`.
3. **Compose + AndroidX tax (structural).** ~27.6k dex classes:
   ~14k `androidx/compose/*`, 1.1k core, 0.9k coroutines, 0.7k
   datastore, 0.5k work-runtime (**pulls room transitively** — check
   if WorkManager is still used anywhere; deleting it drops room too),
   0.4k serialization, 0.3k navigation, markwon 0.18k. ranch-native
   skips ALL of this with raw Views + platform theme. Not worth
   rewriting pidux to Views; just don't add more to this pile without
   asking whether each dep earns its bytes (datastore-preferences and
   kotlinx-serialization are small and earn it; a second JSON lib
   would not).

**Do-not-both list:** R8 over Compose is the whole game; icon swap is
minutes; the rest is long-tail. Verify with
`./gradlew :app:assembleRelease` + the same dex-bucket script used in
this investigation (dex class-count by package prefix).

## 7. System-one features behind a feature flag (semantic routing + Quick Chat)

Opt-in "system one" intelligence for the app: the user plugs in any
System-One **decision endpoint** they run — anything speaking the
TypeSafe Jev `/v1/systemone` wire protocol (+ `/v1/systemone/batch`,
`GET /health`), e.g. [`laya`](https://huggingface.co/convaiinnovations/laya)'s
built-in server or vLLM Semantic Router's SystemOne signals — and the
app gains routing features that a chat model can't provide: one
forward-pass (~33 ms) classification with calibrated probabilities,
`abstain` flags and conformal `prediction_set`s. A proven client shape
already exists in-house (forge's router: `decide()`, `session_match()`,
`profile_pick()`, route-head gating, decision cache) — follow that
pattern rather than inventing one.

**Feature flag.** Settings → "System one" section, off by default and
invisible until configured: endpoint URL + API token fields (validated
pair — the feature hard-requires both, never guesses), a "test
connection" action hitting `/health`, and per-decision logging for
debugging. Everything stored in DataStore like the other per-server
settings. Nothing in the app changes for users who never touch it.

**Key placement (decision needed).** Preferred: the daemon proxies
`POST /api/systemone` → forwards to the configured endpoint with a
server-side token (one config point shared by all clients of a server,
phones never hold the key, works from any network the daemon can
reach). Direct app→endpoint (token per device) is the fallback for
deployments where the daemon can't reach the router. Either way the
flag governs visibility, and the endpoint being unreachable must be a
no-op, never an outage.

**Quick Chat (the user-facing slice).** A prompt field on the
conversations view: type anything, one tap, and it is *routed* — no
session chosen by hand. Routing decisions come from the endpoint's
heads:

- *continue vs new*: `session_match`-style batched scoring of the text
  against candidate sessions (existing sessions' names/recent topics);
  strict-majority vote with abstention bias.
- *which project/cwd* if new: `profile_pick`-style `choice` over the
  user's known project dirs (daemon already exposes `/api/fs/dirs`),
  with a forced "other" → falls back to the new-session sheet.
- Then the actual turn runs on the normal system-two path (hosted pi
  prompt) — **the decision model never generates text**. Quick Chat is
  routing + handoff, not a chat model; anything that needs generation,
  reasoning or tools stays on the pi path.
- UX: show the decision ("sent to *pidux — backlog work* · 0.94") as a
  dismissible chip so misroutes are legible; one-tap "move to…" escape
  hatch on the resulting session.

**Gating posture (non-negotiable).** Act on `route == auto` + a
minimum probability only; any `abstain`, low prob, error, or timeout →
the ordinary new-session flow, silently. Confidence calibration varies
by checkpoint (some badly under-report — e.g. correct argmax at 0.12–
0.17 probability until a temperature fit is run), so thresholds ship
permissive and tighten with measured accuracy; every decision is logged
client-side (head, probability, chosen session, latency) so accuracy
can be evaluated against user corrections ("move to…" taps are the
label signal).

**Open questions:** where session-topic candidates come from for
`session_match` (session names only? first user message? daemon-side
summaries?); decision-cache reuse (cache by normalized utterance —
worth copying?); whether the flag should also unlock a voice/quick-
capture entry point later; whether the endpoint config should be
per-server or global (per-server matches the multi-daemon model).

## 8. Session list must hold its scroll when rows re-sort

**Bug (reported 12/16/26).** The conversation list re-sorts by recent
activity, so a background session receiving a new message jumps to the
row 0 — which is exactly the behavior the user likes, but it drags the
viewport with it: reading rows further down the list, the content under
the thumb suddenly shuffles when any other session gets traffic.

**Desired behavior:**

- Re-sorting itself stays as-is (most recent activity to the top).
- If the user is scrolled **at the top**, they stay at the top — the new
  activity appears above them as it always has.
- If the user is scrolled **anywhere else**, the visible rows must not
  move: the list re-sorts around them (rows may enter/leave from under
  the viewport edge) but the row currently under the thumb stays under
  the thumb. A plain `LazyColumn` keyed by session id does this partly
  by accident; what breaks it today is any re-scroll-to-top / index-anchored
  restore on refresh.
- Tapping a row (selection) must not scroll the list either way.

**Implementation sketch:** in `SessionListScreen`, don't force
`animateScrollToItem(0)` (or restore an index) when the session flow
re-emits; only snap to top when `firstVisibleItemIndex == 0` and
`firstVisibleItemScrollOffset == 0` at re-sort time. Key on session id so
`LazyListState` keeps the viewport anchored on content moves.

## Shipped drive-bys (not numbered backlog items)

- **Dead keep-alives no longer brick the app after a daemon restart
  (v1.5.50).** OkHttp had `retryOnConnectionFailure(false)` app-wide to stop
  prompt replays — side effect: every pooled socket dies when the daemon
  restarts, and the app answered *everything* with "unexpected end of
  stream" until process death. Retry is back on for idempotent traffic;
  side-effecting POSTs (prompt/create/component actions/update apply…)
  moved to dedicated no-retry clients, so neither a double-fire nor a
  wedged pool can happen.

- **Editor renders (v1.5.50).** Inside Android WebView, both the
  `height:100%` chain and `position:absolute` computed `.CodeMirror` to
  0px despite a 796px viewport (verified via an injected console bridge —
  which stays wired to logcat). The page now pins pixel heights from
  `innerHeight` on load and resize: static position + inline px is the
  combination that paints.

- **Compaction never blocks a send (v1.5.49).** `/compact` ran as a
  *synchronous* RPC call inside the HTTP handler: the gateway 504'd after
  60 s while the app sat on a spinner, and prompts typed during compaction
  failed outright because pi's event loop — deep in the summarisation call
  — never answered the prompt command, so the daemon's refusal-string
  queue never engaged. Built-ins now dispatch asynchronously (immediate
  `{"disposition":"started"}`, running/idle status + queue flush from the
  watcher goroutine, both hosted and attached paths), and `Prompt`
  queues **preemptively** on the daemon's own compacting flag — pi's
  refusal string remains the backstop for its auto-compactions. The queue
  lives server-side in the daemon (FIFO, 10-min TTL, flushed on settle).

- **Goals are functional, not decorative (v1.5.49).** The card was human-
  only: the agent could neither see the checklist nor keep it current.
  The extension now registers a `pidux_goal` **tool** (list/add/done/rm/
  clear — model-side writes update the card the user watches) and injects
  a `[pidux goals]` status message on `before_agent_start` **only when the
  list changed** since the last injection (quiet otherwise). Also fixed:
  hosted `/goal done <n> <note>` silently dropped the note.

- **Queue messages typed during compaction** (v1.5.18). Sending while
  `/compact` runs returned pi's "Cannot submit a prompt while compaction is
  in progress" error and, because the composer clears the box before the
  request, the draft was lost. The hosted Manager now parks such prompts
  (FIFO, 10-min TTL) and flushes them when the session frees up (built-in
  completion or `agent_settled`, covering auto-compaction too); the client
  shows a "Queued — sends when the agent is ready" snackbar. Any failed send
  also restores the composer text. Verified end-to-end against a scripted
  fake `pi --mode rpc` that refuses prompts for a 5s compaction window.

