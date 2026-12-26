# pidux protocol v2 — the piduxd ⇄ pidux-ide contract

**This file is the contract. It is frozen for the duration of the pidux-ide
build.** Anything a client or a server needs to agree on lives here and
nowhere else. Changing a wire format means editing this file *first*, in the
same commit, and it is a breaking change unless it is purely additive.

v1 (already shipped, unchanged by this document) is the session hub
`GET /ws`, the pi extension socket `GET /ext/ws`, `/api/sessions*`, cron,
goals, components, TTS. This document adds the four surfaces an IDE needs:
filesystem, search+watch, remote LSP, presence — plus *involved mode*
(proposed changes) on top of sessions.

Conventions inherited from v1 (do not invent new ones):

| Concern | Rule | Where it comes from |
|---|---|---|
| Auth | `Authorization: Bearer <token>`, or `?token=` for websockets | `Server.token()` |
| Errors | `{"error":"message"}` + a real HTTP status | `writeErr()` |
| Success | body is the resource itself, no envelope | `writeJSON()` |
| WS server→client frame | `{"type":..., "session_id":..., "data":{...}}` | `hub.Event` |
| WS delivery | never dropped for a slow subscriber: that client is **disconnected**, and reconnects to rebuild from REST | `hub.broadcast` |
| Path args | relative to a root, `/` separators, no `..`, no dotfiles, no symlinks/hardlinks out, ≤1 MiB, text only | `api/resolveEditPath()` |
| Conflict | SHA-256 of the base buffer must be presented, else `409` + current hash | `api/files.go` |
| Time | RFC3339Nano UTC strings | `db.now()` |
| IDs | `NewUUID()`-style lowercase hex | `hosted.NewUUID` |

**Hub delivery (lead amendment, slow-client eviction).** There is no server-side
backlog and no per-client replay: a client that reconnects is expected to rebuild
from REST (`GET /api/sessions`, `/api/changes`, `/api/sessions/{id}/messages`),
which is why every one of those routes must return enough to redraw the pane. What
changed is what happens *before* the disconnect. `hub.broadcast` used to answer a
full send queue by skipping that client (`select`/`default`) and carrying on — fine
for presence cursors, indefensible for the frames a human waits on: a dropped
`session_ui` leaves an agent blocked on a question no window can show, and the
window cannot tell, because from its side nothing happened. A client that cannot be
written to is now closed, so its read loop ends and its reconnect ladder fires. The
cost is one reconnect and a handful of GETs; the alternative was a session that
looks hung and a bug nobody can reproduce.

A *root* is a server-side absolute directory. Two kinds are legal:

1. the `cwd` of an existing session (`?session=<id>`), and
2. an entry of `config.FSRoots` (`?root=<abs path>`), which defaults to
   empty — an admin opts in, nothing is exposed by default.

Every path a client sends is relative to its root and re-validated by
`resolveEditPath`. Anything else is `400`.

---

## 1. Filesystem (`daemon/internal/fsx`, routes in `api/routes_fs.go`)

| Method+path | Request | Response |
|---|---|---|
| `GET /api/fs/stat?root=&path=` | | `Entry` |
| `GET /api/fs/readdir?root=&path=&includeHidden=` | | `{"entries":[Entry]}` |
| `GET /api/fs/read?root=&path=` | | `FileBody` |
| `POST /api/fs/write` | `WriteReq` | `{"ok":true,"sha256":...,"mtime":...}` |
| `POST /api/fs/rm` | `{"root":...,"path":...,"recursive":true?}` | `{"ok":true}` |
| `POST /api/fs/rename` | `{"root":...,"from":...,"to":...,"sha256":...}` | `{"ok":true}` |
| `GET /api/fs/mkdir` (POST) | `{"root":...,"path":...}` | `{"ok":true}` |
| `GET /api/fs/search?root=&query=&regex=&case=&include=&max=` | | `{"result":[Hit],"limitReached":bool}` |
| `GET /api/fs/find?root=&query=&max=` | | `{"paths":[string]}` |
| `GET /api/fs/roots` | GET | `{"roots":[{"path":"/abs/canonical","name":"repo"}]}` |
| `GET /api/fs/watch?root=` | WS | `WatchFrame` |

```ts
type Entry = {
  path: string        // root-relative, "/" separators, "." for the root
  name: string
  type: "file" | "dir" | "symlink" | "other"
  size: number
  mtime: string       // RFC3339Nano
  sha256?: string     // files only
};
type FileBody = { path: string; text: string; sha256: string; mtime: string };
type WriteReq = {
  root: string
  path: string
  text: string
  sha256?: string     // required when the file already exists; absent on create
  mkdir?: boolean     // create parent directories
};
type Hit = { path: string; line: number; column: number; text: string };
                    // line is 1-based, column is 0-based UTF-16 units
type WatchFrame = { type: "fs_event"; root: string
                   events: { op: "create"|"write"|"remove"|"rename"; path: string }[] };
```

Rules:

- **The client URI carries one path; every request needs two.** `pidux-ide`
  addresses a file as `pidux://<server-id>/<server-side absolute path, leading
  slash stripped>`. To call any route above it must split that into the
  configured `root` and the `path` under it, and only the daemon knows which
  roots exist: ask `GET /api/fs/roots` and take the **longest** configured root
  that prefixes the path (matching on a path-segment boundary — `/repo` must
  not claim `/repo-evil/x`). Guessing is not a fallback: a client that sends
  the whole path as both fields gets `403 root or session required`, and a
  client that invents a root is browsing a directory nobody exported. A path no
  root contains is an error, not a search.
- `write` is compare-and-swap: a missing/stale `sha256` on an existing file is
  `409 {"error":"conflict","sha256":"<current>","mtime":"<current>"}`. Writes
  are atomic (temp file in the same directory + `rename`), never truncated in
  place. Re-writing byte-identical content succeeds without a sha (idempotent
  save).
- `rename` is compare-and-swap on the **source** (`sha256` is the base the
  client saw in its directory listing; a stale value is the same `409` shape),
  and it never overwrites: the destination name is reserved with `O_EXCL`
  before the rename, so an editor tree that is one refresh out of date cannot
  move a file somebody else just saved, nor replace one. Directories have no
  buffer to hash, so they carry no `sha256` — which is why the flag matters:
  omitting the hash for a **regular file** is a `400`, not a silent opt-out of
  the CAS. "I did not look the file up" must not be a legal move.
- `search` and `find` are bounded by 20 s per `rg` run; an expired search is
  an **error**, never a short result set — a truncated list rendered as
  complete is worse than a failure the IDE can show.
- `rm` and `rename` refuse the **root itself**: `path`/`from` cleaning to the
  root (i.e. `"."`, which is the legal sentinel for `stat`/`readdir`) is a
  `400`. Without that rule `{"path":".","recursive":true}` is a one-call,
  no-CAS `rm -rf` of everything the token authorizes, `.git` and dotfiles
  included.
- An `Entry` carries `sha256` only when the client could actually `read` the
  file: entries above the 1 MiB read cap report `size` with **no** `sha256`,
  and a dot-prefixed name is listed (when `includeHidden`) but never hashed —
  a content hash of a file `read`/`stat` refuse is a verify-the-guess oracle
  for whatever secret it holds. Names whose contents are credentials (private
  keys, `.env`, `.ssh`, …) never appear in a listing at all, hidden or not:
  what cannot be read must not be enumerable. Clients must therefore treat an
  absent `sha256` as "not editable here", not as "no conflict check needed".
- No path may leave its root **through a symlink**, including one that does
  not exist yet: what exists of a requested path is resolved and required to
  stay under the root, so a symlinked directory inside a workspace (a clone
  that carries one, or a `ln -s /etc sshd` from the agent's own bash) is not an
  arbitrary-write primitive. A leaf that is itself a symlink — live or
  dangling — is refused.
- `search` shells out to `rg --json` (no hand-rolled matcher), capped at
  `max` (default 500, hard cap 5000) matches and 20s. `include` is an rg
  `--glob`. `regex=true` passes the query through, otherwise it is
  `--fixed-strings`. `.git`, `node_modules` and dot-dirs are excluded by rg
  defaults plus `--no-hidden`.
- `find` is `rg --files --glob=<query>` (filename glob, not content).
- `watch`: one `fsnotify` watcher per websocket, recursive, debounced 50 ms
  per path, paths are root-relative. The connection sends
  `{"type":"fs_event","root":...,"events":[...]}` frames; a `{"type":"ping"}`
  text frame every 30s keeps nginx/Cloudflare alive (same reason as
  `hub.writePump`). There is no cross-connection sharing: the watcher dies
  with its socket.

## 2. Remote LSP (`daemon/internal/lsp`, routes in `api/routes_lsp.go`)

```
POST /api/lsp/ensure   {"cmd":"typescript-language-server","args":["--stdio"],
                        "cwd":"/abs","languages":["typescript"]}
                    →  {"lsp_id":"<hex>","reused":bool,"languages":[...]}
GET  /api/lsp/{lsp_id}     WS: raw LSP JSON-RPC frames (Content-Length framing
                           is stripped by the daemon — clients send/receive
                           bare JSON objects, one per websocket message)
```

- Pool key is `(abs(cmd), canonical cwd)` — `filepath.EvalSymlinks` +
  `filepath.Abs`. `ensure` on a live process returns it (`reused:true`). The
  key deliberately **excludes `args`**: two `ensure`s with the same command
  and cwd but different args share one process and the first args win. A
  client that needs a differently-configured server must launch it under a
  different `cmd` (a wrapper script is enough).
- **The daemon owns the server lifecycle, not the client.** A client's
  `shutdown` request is answered locally (`result: null`) and never reaches
  the child; its `exit` notification is dropped. Neither form is forwarded in
  either *shape*: `shutdown` sent as a notification and `exit` sent as a
  request — both off-spec, both accepted by lenient servers — are swallowed
  the same way, because a guard against a client we do not trust cannot depend
  on the shape of the frame it sent. Without this, the ordinary
  act of closing one editor window — every LSP client sends `shutdown`+`exit`
  on dispose — would kill the language server out from under every other
  client and defeat idle reaping. Only the reaper (or `Pool.Close`) shuts a
  server down.
- **Exactly one `initialize` reaches the child.** The first client's request
  passes through and its answer is cached; every later client — including one
  that races it in while the first is still in flight — is answered locally
  with that cached result. LSP defines one `initialize` per server session, so
  forwarding a second would be a protocol violation the multiplexer caused.
  The daemon never injects `initialize`/`didOpen` itself, and `languages` in
  `ensure` is advisory metadata that is echoed back, nothing more.
- Every attached client may speak LSP concurrently. The daemon rewrites
  outgoing request `id`s to `"<clientId>:<n>"` and routes each response back to
  exactly one client. Server-initiated *requests* (id without a matching
  client request) are sent to every client with a synthetic id; the first
  response wins.
  Server *notifications* are broadcast.
  `shortcut: first-reply-wins for server→client requests; upgrade to
  per-client request fan-out when two clients need to answer separately.`
- `$/cancelRequest` from a client is forwarded verbatim (ids are rewritten the
  same way).
- An idle `/api/lsp/{lsp_id}` socket gets a `{"type":"ping"}` **text** frame
  every 30s (control pings do not count as activity to nginx/Cloudflare — see
  `hub.writePump`). Clients must ignore any frame without a `jsonrpc` member.
- Idle reaping: when the last client detaches, a 5-minute timer starts; a new
  attach cancels it; on expiry the daemon sends `shutdown` + `exit` and kills
  the process group after 5s.
- A process that dies while clients are attached closes their sockets with
  close code 1011; the next `ensure` starts a fresh one.

## 3. Presence (`daemon/internal/presence`, routes in `api/routes_presence.go`)

Presence is ephemeral (memory only, never SQLite) and rides the existing hub
fan-out on `GET /ws`.

Client → server (a new frame type accepted by `hub.readPump`):

```json
{"type":"presence","session_id":"...","actor":{"id":"<client id>","name":"jacob",
 "kind":"human","color":"#7aa2f7"},"file":"src/a.ts",
 "cursor":{"line":10,"character":4},"selection":{"start":{...},"end":{...}},
 "following":"<actor id>|null"}
```

Server → all clients in the session:

```json
{"type":"presence_update","session_id":"...","actor":{...},"file":"...","cursor":{...},"selection":{...}}
{"type":"presence_state","session_id":"...","actors":[...]}   // full snapshot: on join, leave, TTL eviction
```

- An actor is evicted after 60s of silence and on socket close, each triggering
  a `presence_state` snapshot.
- Delivery follows the v1 hub's semantics: like every other hub event,
  `presence_update`/`presence_state` go to **all** connected clients and
  `session_id` is the discriminator (the hub has no per-session subscription,
  and inventing one for presence alone would be a second fan-out to keep in
  sync). Clients filter on `session_id`.
- `kind:"agent"` actors are **synthetic**, derived by the daemon from the
  session's own tool calls: a `write`/`edit`/`bash` tool_call in the session
  jsonl publishes an actor `{id:"agent:<session_id>", name:<session name>,
  kind:"agent"}` on that file for 90s. Hook: `ingest.ProcessEntries` already
  parses every entry (`ingest.OnEntries`) — no new tailer. History imports are
  filtered out by the presence package, and a `bash` call carries no path, so
  it keeps the agent's previous file rather than inventing one. Because these
  actors belong to no socket, only the TTL evicts them — a socket close must
  never clear an agent's presence.
- The `following` field is client-side state but is echoed so a second client
  can show "X is following Y".

## 4. Involved mode (`daemon/internal/changes`, routes in `api/routes_changes.go`)

Sessions gain two columns; `PUT /api/sessions/{id}/mode` sets them:

```json
{"execution_mode":"auto|involved","involved_strategy":"virtual|worktree"}
```

- `auto` — today's behaviour, tools touch the real cwd.
- `involved` + `virtual` — `pidux-extensions/pidux-approval.ts` intercepts
  `write`/`edit` (and `read`, to serve the overlay): nothing hits disk until
  the human accepts.
- `involved` + `worktree` — the session's agent runs in an ephemeral `git`
  worktree under `~/.local/share/pidux/worktrees/<session-id>`; every proposed
  change still lands in `proposed_changes`, so review UI is identical.

```
GET  /api/sessions/{id}/changes            → {"changes":[ProposedChange]}
POST /api/sessions/{id}/changes/propose    ProposeReq   → ProposedChange
POST /api/sessions/{id}/changes/apply      {"id":...,"hunks":[0,2]?} → ProposedChange
POST /api/sessions/{id}/changes/reject     {"id":...}                → ProposedChange
POST /api/sessions/{id}/changes/steer      {"id":...,"hunks":[..],"comment":"..."}
                                             → {"ok":true}   // prompt queued on the session
```

```ts
type Hunk = { id: number; old_start: number; old_lines: number
            , new_start: number; new_lines: number
            , lines: string[] };            // unified-diff body, +/-/space
type ProposedChange = {
  id: string; session_id: string; tool_call_id?: string
  path: string; op: "create"|"edit"|"delete"
  base_sha256: string | null   // null for create
  content: string | null       // full proposed buffer; null for delete
  hunks: Hunk[]                // computed ONCE by the daemon — the UI never diffs
  status: "pending"|"applied"|"rejected"|"steered"
  created_at: string; resolved_at?: string; error?: string
};
type ProposeReq = { path, op, tool_call_id?, base_sha256?, content?, diff? }
```

- **Hunks are computed by the daemon only** (via `git diff --no-index
  --unified=3`), stored with the row, and are the same numbers the UI shows
  and `apply` consumes. A client that computes its own diff can disagree;
  that is a bug, not a feature. `git` omits `,count` from an `@@` header when
  the count is 1 — parsing that assumes it is always present is wrong.
- **`op:"create"` over an existing file is not a blank check.** It records
  `base_sha256` (the hash of what is there now), so apply CAS-checks instead
  of clobbering a file the agent never read; `create` of a genuinely new file
  keeps `base_sha256: null`.
- `apply` with no `hunks` applies the whole buffer. With `hunks` it applies
  just those hunks, in order, to a buffer whose sha256 must equal
  `base_sha256` — otherwise `409 {"error":"stale"}`. Applying is the same
  code path for `virtual` and `worktree` (the target is always the *session
  cwd*), so one implementation serves both.
- A base file above the 1 MiB preview cap is **refused** (`400`) for
  `edit`/`create`: the base text exists only to build a preview, and a diff
  nobody can render is not a review — so the daemon will not read a 2 GB
  artifact into memory to make one. `delete` is exempt (it needs no text, only
  the hash, which is streamed) and simply carries no hunks.
- `apply` re-checks `resolveEditPath` + the current sha256 at apply time (the
  agent may have touched the file since the proposal) and writes atomically.
- `steer` applies nothing; it queues a prompt on the session
  (`hosted.Prompt`) shaped as: ``Change to `<path>` hunk #N rejected: <comment>. Please redo it.``
  and marks the row `steered`. Delivery is best-effort: the reply is
  `{"ok":true,"delivered":bool,"prompt":"…"}`, so a dead child tells the UI the
  comment never landed instead of wedging the review pane.
- Every transition broadcasts `hub.NewEvent("proposed_change", sessionID, change)`
  so all clients (app + IDE) stay in sync.
- New session with `execution_mode:"involved"` + `involved_strategy:"worktree"`:
  `hosted.launch` runs the child in a worktree created by
  `git -C <session cwd> worktree add --detach
  ~/.local/share/pidux/worktrees/<session-id>` (that is git's argument order;
  `--detach <main-cwd> <path>` is not). The **session row keeps the real cwd**
  — "where pi works" and "the user's project" are different values, and apply
  always targets the latter. The worktree is disposable and belongs to the
  session: deleting the row removes it, and `hosted.ResumeAll` prunes
  leftovers from a daemon crash.

## 5. pidux-ide

The IDE lives in its **own repository**: `github.com/jbutlerdev/pidux-ide`, a
fork of `microsoft/vscode` (branch `pidux-ide`, gallery pointed at Open VSX).
During development it is mounted here at `pidux-ide/` as a nested checkout —
gitignored, never committed into this repo. Its code lives at the fork's real
paths:

```
pidux-ide/
  extensions/pidux-hub/src/{hubManager,remoteFsProvider,remoteLspBridge,fimCompletion}.ts
  src/vs/workbench/contrib/pidux/{missionControl,piduxChat,diffWorkbench,presenceOverlay}/*
  test/e2e/pidux.spec.ts
```

The fork vendors this directory; nothing in the daemon may import from it.

### Fleet-wide reads (`daemon/internal/api/routes_bulk.go`)

| Route | Answers |
| --- | --- |
| `GET /api/changes` | every session's proposed changes, each with its `session_id` |
| `GET /api/components` | every session's published component trees, each with its `session_id` |
| `GET /api/dialogs` | every **hosted** session's blocked questions, each with its `session_id` |

A pane paints from these, and the hub replays nothing, so the rule at the top of this
document — every list must return enough to redraw the pane — is what put them here.
They exist because the per-session routes are not enough at a real person's scale: the
sweep adopts every pi session under `sessions_dir` as a `history` row, so a box with a
few hundred terminal sessions made one window's first paint three sequential requests per
session, and the panels stayed empty for minutes. The daemon holds all of it already, so
it does that loop in-process and the client asks once.

`[]` and no answer are different facts, as everywhere in this protocol: an empty list is
the daemon holding nothing, which closes what the pane was showing; a refused or unanswered
route must leave the screen alone. Attached sessions are absent from `/api/dialogs` because
they answer their own prompts in the TUI they were started in.

## 6. Remote terminals (`daemon/internal/api/routes_terminal.go`, pty in `api/pty_linux.go`)

| Route | Answers |
| --- | --- |
| `POST /api/terminals` | `{id, cwd, shell, cols, rows}` — starts a shell in a pty the daemon owns |
| `GET /api/terminals` | `{terminals: [{id, cwd, shell, cols, rows, exited, attached}]}` |
| `GET /api/terminals/{id}/io` | websocket: **binary** = pty bytes, **text** = `{"type":"exit","code":n}`, `{"type":"error","error":…}`, `{"type":"pong"}` |
| `POST /api/terminals/{id}/resize` | `{ok, cols, rows}` — the ioctl `stty size` reads back |
| `DELETE /api/terminals/{id}` | `{ok:true}` — kills the child and gives the pty back |

Inbound on the io socket is `{"type":"input","data":"…"}` (or `"data_base64"` for bytes),
`{"type":"resize","cols":N,"rows":M}` and `{"type":"ping"}`; bare binary is accepted as raw
keystrokes, so a client that does not care about framing still works. Auth is the ordinary
token, header or query param, as everywhere.

**What the daemon guarantees about a shell.**

- *One window is the screen.* Attaching a second socket closes the first. The replaced window left
  open would stay a live input channel into a shell whose output now goes somewhere else, and its
  person would type blind.
- *A reload is ordered.* Bytes printed while the ring is being replayed are queued and delivered
  after the snapshot — not dropped, not interleaved — so a sequence prints once each, in order.
  Reloading a tab mid-build is the whole point of a thin client; it must not read like the shell
  stuttered.
- *A stalled reader loses its terminal, not the shell.* Writes carry a 5 s deadline. A client that
  stops reading (lid closed, Wi-Fi dead, half-open TCP) is hung up on instead of sitting in a
  blocked write while the pump stops draining the pty, the kernel buffer fills, and the program
  blocks on write — which would freeze the shell for the next window too.
- *A ceiling, not a leak.* Past 64 **running** shells, `POST /api/terminals` answers 503 with a
  message that says what to do about it. This daemon is meant to sit on a box for months. Finished
  shells count for nothing — `wait` closed the pty and the process is reaped — and are themselves
  forgotten once the idle window passes with nobody reattaching, so a week of crashed windows
  cannot end in a permanent refusal that tells you to close a terminal you cannot see.
- *The table is bounded too.* "Running" is the right thing to cap for a person, but a finished
  shell still holds a row and its replay ring until the reaper gets there, so the running-only cap
  alone would let a `create → exit` loop grow the daemon without limit while its list looked nearly
  empty. Past 512 records of any state, `POST /api/terminals` first forgets the oldest finished
  shells — the same set the reaper would collect in half an hour, just early and under pressure —
  and only answers 503 if what fills the table is shells that are genuinely still running.
- *The directory question is asked twice, on purpose.* `root` goes through `resolveRoot`, which
  checks `fs_roots`. `session` answers "where does that session live" from the database without
  consulting them — for reads that is deliberate (opening a session's history is why `fs_roots` was
  loosened, and sessions adopted from history legitimately live outside them), but a terminal asked
  for such a session is refused with 403. A shell is the widest thing anyone can do with a
  directory, so the terminal re-asks the roots question itself rather than inheriting the answer
  written for reads.

**Why the daemon owns the shell.** A `pidux://` folder is on another machine, and the one thing
a thin client must never do is hand that folder a shell from the machine you are sitting at: it
edits the wrong files while looking like the right one. So the pty is the daemon's child, the
client only draws, and the claim is checkable from inside — `echo $PPID` in that shell reports
the daemon's pid, which no locally spawned shell can produce. `test/pidux/real-agent.mjs` asserts
exactly that, because "a terminal opened" is a test a local shell would also pass.

Three rules the surface enforces, each because the request crosses a network:

- **The shell is an allow-list, not a path.** Only `sh`, `bash`, `zsh`, `fish`, resolved by the
  daemon. A client that sends `/bin/sh`, `../sh` or `rm -rf /` is refused with 400 — an absolute
  path is not "the same shell, spelled differently" here, it is a request to exec anything.
- **The directory is the filesystem's own guard.** `POST /api/terminals` routes `root`/`session`
  through the same `resolveRoot` that gates every `/api/fs/*` read, so a terminal cannot be
  started somewhere the daemon has not agreed to serve. Reusing that gate rather than writing a
  second one is the point: two gates drift.
- **Geometry is bounds-checked before the ioctl**, because a client with a broken window should not
  be able to ask for a 4-billion-column terminal. An absent `cols` means the daemon's default
  (120×30); an explicit `0` is a refusal — the two are indistinguishable to a plain `int`, which is
  why the request fields are pointers.

**Output outlives the connection.** The daemon reads the master for the terminal's whole life and
keeps the last 64 KB, replaying it to whoever attaches next: a window reload must not blank a
shell that has been building an answer, which is the same promise the rest of the product makes
about disposable windows. A terminal nobody has reattached to for `terminalIdleLimit` (30 min) is
killed and its pty released, so a daemon left running on a box does not quietly accumulate shells.
