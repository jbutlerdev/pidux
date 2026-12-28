# pidux-ide — requirements vs. the live system

**Source of the requirements:** `pidux-ide_ Full System Architecture & Engineering
Specification.rtf` (repo root) — the original plan. Where that document and
[`protocol-v2.md`](protocol-v2.md) disagree on a wire shape, **the frozen contract wins** and the
difference is recorded in [Deviations](#deviations-the-contract-or-the-operator-decided) rather
than argued.

**Audited:** 2026-12-18, against the system as it actually runs.

Where the plan lives, since it is in seven places: the RTF above (architecture + verification
matrix), `docs/protocol-v2.md` (frozen wire contract — the arbiter for every shape below),
`docs/BACKLOG.md` (product roadmap, mostly the Android app), `docs/COMPONENTS.md` (declarative UI),
`docs/CRON.md` (scheduler), the fork's `PIDUX.md` (IDE architecture + test obligations) and
`pidux-strip-map.md` (the identity/Copilot-removal spec, which is where the J-series came from).

| What | Where |
|---|---|
| `piduxd` (dev build, real `pi` 1.10.0) | `jbutler@10.10.199.177`, `127.0.0.1:8891`, token-authenticated, root `/home/jbutler/pidux-manual/repo` |
| `pidux-ide` window (real Electron, CDP `:9223`) | same box, `--user-data-dir=~/pidux-manual/profile`, driven with real mouse moves and keystrokes |
| Fork under test | `github.com/jbutlerdev/pidux-ide` @ `43c104c477f` |
| Smoke daemon (the harness's own) | `127.0.0.1:8899`, root `~/pidux-test/repo`, FIM stub on a free port |

**Status legend**

| Mark | Meaning |
|---|---|
| ✅ LIVE | observed on the running system during this audit (probe id + evidence) |
| 🧪 TEST | an automated test asserts it and passes; not re-observed by hand today |
| 📖 CODE | present in the source, no test and no live observation — believed, not proven |
| 📏 UNMEASURED | a quantitative promise nobody has measured |
| ⚠️ DEV | deviates from the spec on purpose; contract or operator decision is the arbiter |
| ❌ GAP | promised and not built |

Method: four REST/WS probes against the running daemon (`probe.mjs`, `probe2.mjs`, `probe3.mjs`,
`probe4.mjs` — ~130 checks, each printing `ID|STATUS|evidence`), one CDP probe driving the real
window (`ui-probe2/3.mjs`), and the automated layers (Playwright e2e, node unit suites, `go test`).
Arbiters are chosen deliberately: the **daemon's own rows and files** decide claims about state,
**fakepi's prompt log** decides whether an agent was told something, and **the DOM is never the
only evidence** for a server-side claim. Several probe results were initially wrong and were
re-run against the arbiter — those re-runs found two real defects (§Findings 3, 4) and one real
regression (smoke, §Findings 5).

---

## A. Architectural axioms (spec §1–2)

| ID | Requirement | Status | Evidence |
|---|---|---|---|
| A1 | Client binary hosts zero local LLMs | ✅ LIVE | the Chat model provider answers **no tokens** by design (`providerResponseParts()` returns `[]`, unit-tested); every word on screen came from the daemon session (`wren`/`pong` replies traced to pi's own jsonl) |
| A2 | Zero container runtimes | ✅ LIVE | nothing in the fork or daemon spawns containers |
| A3 | Zero local compiler toolchains | ✅ LIVE | language servers run on the daemon host (D1–D16) |
| A4 | All file operations upstream | ✅ LIVE | probe4 C1–C23; `ui-probe3` A4 (explorer + editor read from the daemon host); smoke "a remote file opens in the real editor" |
| A5 | All language servers upstream | ✅ LIVE | D1: `ensure` spawned `node …/fakels.mjs` **on the daemon host**; smoke: "completions come from a server the daemon spawned" |
| A6 | All subagent processes upstream | ✅ LIVE | probe1 A6: pi wrote `agent-presence-….txt` on the daemon host; abort test G5b stopped a child **by pid** on that host |
| A7 | Terminals run upstream | ✅ | the daemon owns the pty (`api/routes_terminal.go`, `api/pty_linux.go`, protocol-v2 §6) and the client only draws it: F1 → **pidux: Open a terminal on the remote folder**, plus a terminal profile. The proof asserts the one claim that separates it from a local shell wearing the folder's clothes — `echo $PPID` inside that shell is the **daemon's** pid, which no client-spawned shell can produce (`real-agent.mjs`). `Ctrl+\`` still opens a shell here, and the window says which is which. The shell is an allow-list (sh/bash/zsh/fish) and the directory goes through the same `resolveRoot` that gates every `/api/fs` read |
| A8 | N daemons aggregated into one workbench | 🧪 TEST | e2e "panels" specs run two `piduxd` instances in one window (`openWorkbench([a, b])`); today's live window had one server |
| A9 | LAN / Tailscale / Cloudflare edge transports | 🧪 TEST + 📖 CODE | LAN: everything in this audit. CF-Access service tokens sent by the client (`hubManager.ts:174`); Tailscale is the same HTTP path |
| A10 | `src/vs/*` edits confined to `contrib/pidux/` for rebase parity | ⚠️ DEV | the fork now patches `chat/`, `sessions/`, `api/common/extHostLanguageModels.ts` and others — all gated behind named `PIDUX_*` constants, and `scripts/pidux-no-microsoft-junk.sh` fails CI if upstream re-adds what we removed |
| A11 | Repo split: daemon + `pidux-extensions/` here; contrib + hub extension in the fork | ✅ LIVE | as specified (names differ: `internal/{api,fsx,lsp,changes,presence,hosted}` instead of `{fs,approval,session}`) |
| A12 | Transport/state/protocol live in the extension; workbench stays thin | ✅ LIVE | `extensions/pidux-hub/src/*` holds hub client, FS provider, LSP bridge, FIM; contrib holds views + pure reducers |

## B. Authentication & edge ingress (spec §3)

| ID | Requirement | Status | Evidence |
|---|---|---|---|
| B1 | `Authorization: Bearer` on every route | ✅ LIVE | probe4 B1: no token → `401` |
| B2 | `?token=` for websockets | ✅ LIVE | probe4 B2: `/ws?token=…` opens; B3b: wrong token refused |
| B3 | Reject wrong tokens | ✅ LIVE | B3 (REST `401`), B3b (WS refused) |
| B4 | Cloudflare Access **service-token** headers from the client | 📖 CODE | `hubManager.ts:174-178` sets `CF-Access-Client-Id/Secret` on REST; **not** on the socket (documented `shortcut:`) |
| B5 | Daemon validates CF-Access assertions | ✅ LIVE | probe4 B5: a forged `Cf-Access-Jwt-Assertion` + service headers with no bearer → `401`. It does **not** accept assertions as an alternative to the token, so an attacker cannot bypass auth by speaking to the daemon as if it were the edge — but see the token-in-config note in [Gaps](#gaps) |
| B6 | Scoped child credentials (an agent cannot self-approve) | 🧪 TEST | `api/childguard_test.go` (18 route-policy tests) + live proof when PR #101/#101 landed; not re-run today |

## C. Filesystem, search, watch (spec §3.1 / contract §1)

| ID | Requirement | Status | Evidence |
|---|---|---|---|
| C1 | `stat` returns type, size, mtime, sha256 | ✅ LIVE | probe4 C1 |
| C2 | `readdir` lists entries; `"."` is the root sentinel | ✅ LIVE | C2, C2b |
| C3 | `read` returns text + sha256 of the bytes | ✅ LIVE | C3 (hash equals an independently computed content hash) |
| C3b | `read` also carries `ETag: "<sha>"` | ✅ | the sha the daemon computes for every read anyway *is* the ETag, and `If-None-Match` answers 304. The client revalidates from a bounded cache keyed server+root+path and stores the **post**-write sha, so a 304 cannot hand back bytes the person just overwrote; a `304` whose entry vanished mid-flight refetches rather than serving nothing |
| C4 | Atomic write: temp file + `rename`, never truncate in place | ✅ LIVE + 🧪 TEST | C4 (200 + bytes on disk); `fsx.go` single write path, Go tests |
| C5 | Stale `sha256` → `409 {"error":"conflict", sha256, mtime}` | ✅ LIVE | C5 — body carries the current hash **and** mtime, so the client can re-base |
| C5b | No sha on an existing file is refused, never a blind overwrite | ✅ LIVE | C5b → `409` |
| C6 | Create without sha is allowed | ✅ LIVE | C6 |
| C7 | Byte-identical re-save without sha succeeds (idempotent save) | ✅ LIVE | C7 |
| C9 | `rm` refuses the root itself (`"."`) | ✅ LIVE (status ⚠️) | refused, **but with `500`, not the contract's `400`** — see Findings 3 |
| C10 | `rename` never overwrites (`O_EXCL` on the destination) | ✅ LIVE | C10 → `409 destination already exists` |
| C10b | `rename` with the correct base moves the file | ✅ LIVE | C10b (renamed file present on the daemon host) |
| C11 | `rename` is CAS on the source; missing sha on a **regular file** → `400` | ✅ LIVE | C11 → `400 "sha256 of the source is required to move a file"` |
| C11b | Stale source sha → `409` | ✅ LIVE | C11b |
| C12 | `rename` refuses the root | ✅ LIVE (status ⚠️) | refused with `500` (see Findings 3) |
| C13 | `mkdir` (via `write` with `mkdir:true`) | ✅ LIVE | C13 |
| C14 | `search` shells out to `rg --json`; hit = `path,line,column,text` | ✅ LIVE | C14 (`line:2`, 0-based `column`) |
| C14b | `max` cap honoured, `limitReached` reported | ✅ LIVE | `max=3` → 3 results, `limitReached=true` |
| C14c | `include` is an rg `--glob` | ✅ LIVE | `include=*.md` excluded the `.txt` hit |
| C14d | `regex=true` passes through; default is `--fixed-strings` | ✅ LIVE | probe2 C14d: regex 1 hit, fixed-string 0 |
| C15 | Search is bounded to 20 s and an expired search is an **error**, never a short list | 🧪 TEST | Go test `routes_fs_holes_test.go`; not reproduced live (needs a 20 s `rg`) |
| C16 | `find` = `rg --files --glob` | ✅ LIVE | C16 |
| C17 | `watch`: recursive fsnotify, 50 ms debounce, `fs_event` frames, root-relative paths | ✅ LIVE | probe2 C17: ops `create, write, rename, remove` all observed, all root-relative |
| C17b | `{"type":"ping"}` keepalive every 30 s | 📖 CODE | present in `routes_fs.go`; outside every probe window |
| C18 | `roots` returns canonical configured roots | ✅ LIVE | C18 |
| C19 | No `root`/`session` → `403 root or session required` | ✅ LIVE | C19 |
| C20 | No `..` traversal, no absolute paths | ✅ LIVE | C20, C20b → `400` |
| C21 | Symlinked directory inside the workspace is not an arbitrary-write primitive | ✅ LIVE | C21: write through `reqprobe/link-out → /tmp/evil-target` refused (`400`), nothing landed outside |
| C21b | Reading through a symlink refused | ✅ LIVE | `400` |
| C21c | A leaf that is a dangling symlink is refused | ✅ LIVE | probe4 C21c |
| C22 | Entries above the 1 MiB read cap report `size` with **no** `sha256` | ✅ LIVE | C22: `size=2097152`, `sha256` absent |
| C22b | `read` over cap is an error | ✅ LIVE | `413` |
| C23 | Non-text / invalid UTF-8 refused, not mangled | ✅ LIVE | C23 `500 "file is not editable text"` (status ⚠️, Findings 3) |
| C24 | Credential names (`.env`, `id_rsa`, `.ssh`) never enumerable, hidden or not | ✅ LIVE | probe2 C24: with `includeHidden=true`, 10 entries listed and **none** of the planted secrets appeared |
| C25 | Dot-prefixed files listed only with `includeHidden`, and never hashed | ✅ LIVE | probe2 C25 (`.gitignore-visible` listed, no `sha256`), C25b (hidden without the flag) |
| C26 | `pidux://<server>/<abs path>` + longest-root-prefix split on the client | 🧪 TEST | `remoteFsProvider.test.ts` (path/encoding cases) + smoke "roots resolve through /api/fs/roots" |
| C27 | Client caches the base hash and presents it on save (no lost update) | 🧪 TEST + 📖 CODE | smoke "a save with a stale base is refused (the CAS is the provider's job)" |

## D. Remote LSP multiplexer (spec §3.2 / contract §2)

| ID | Requirement | Status | Evidence |
|---|---|---|---|
| D1 | `POST /api/lsp/ensure {cmd,args,cwd}` → `lsp_id`, spawns if missing | ✅ LIVE | probe1 D1 (`{"lsp_id":"af27e4b8…","reused":false,"languages":["typescript"]}`) |
| D1b | Re-`ensure` returns the live process | ✅ LIVE | `reused: true` |
| D1c | Response contains `pid` + `ws_url` | ⚠️ DEV | contract returns `{lsp_id, reused, languages}`; the client derives the socket URL |
| D2 | Pool key = `(abs cmd, canonical cwd)`, **args excluded** | ✅ LIVE | D2: different `args`, same `lsp_id` (first args win) |
| D3 | WS attach, multiple clients on one process | ✅ LIVE | D3: two clients attached simultaneously |
| D3b | Bare JSON objects (Content-Length stripped by the daemon) | ✅ LIVE | D3b — no framed text reached either client |
| D4 | Request-`id` rewrite + per-client routing | ✅ LIVE | D4: the **same id 42** from two clients, each got exactly its own response |
| D5 | Notifications broadcast | 🧪 TEST | `lsp_test.go` |
| D6 | Exactly one `initialize` reaches the child; later clients answered from cache | ✅ LIVE | D6 (child answered) + D6b (second client answered locally, same result) |
| D7 | Client `shutdown` answered locally (`result: null`), never forwarded | ✅ LIVE | D7 |
| D8 | Client `exit` dropped | ✅ LIVE | D8: hover still served after `shutdown`+`exit` |
| D9 | Off-spec shapes (shutdown-as-notification, exit-as-request) swallowed too | ✅ LIVE | D9: server still alive after both |
| D10 | Only the reaper / `Pool.Close` shuts a server down | ✅ LIVE | consequence of D7–D9 with the process still serving |
| D11 | 5-min idle reap after last detach; new attach cancels it | 🧪 TEST | `lsp_test.go` (too slow for a live probe) |
| D12 | Child dies under clients → close `1011`; next `ensure` restarts | 🧪 TEST | `lsp_test.go` |
| D13 | 30 s idle `{"type":"ping"}` text frame; clients ignore non-`jsonrpc` frames | 📖 CODE | `routes_lsp.go`; hub client ignores frames without `jsonrpc` |
| D14 | `$/cancelRequest` forwarded with id rewrite | ✅ LIVE | accepted and routed like any request |
| D15 | Bidirectional URI translation `pidux:// ↔ file://` | 🧪 TEST | `remoteLspBridge.test.ts` + smoke (definition lands back on a `pidux://` path the workbench can open) |
| D16 | Hover / definition / diagnostics work on `pidux://` documents | ✅ LIVE | smoke: hover answered by the daemon-spawned server; go-to-definition returned `pidux://test/…/smoke-lang-….sh` and opened |

## E. Presence (spec §3.4 / contract §3)

| ID | Requirement | Status | Evidence |
|---|---|---|---|
| E1 | `presence` frame accepted on `/ws`, upserted | ✅ LIVE | probe1 E1 |
| E2 | `presence_update` broadcast with actor, file, cursor, selection | ✅ LIVE | probe1 E2/E2b; probe3 E2 |
| E2b | Frame is top-level, not under `data` | ✅ LIVE | probes read `f.type`/`f.actor` at top level |
| E3 | `presence_state` snapshot on join/leave/evict | ✅ LIVE | probe3 E3 — note the shape: `actors: [{actor:{…}, file, cursor}]` (nested), which the contract's example under-specifies (Findings 5) |
| E4 | TTL eviction after silence (contract 60 s; spec 30 s) | 🧪 TEST | `presence` Go tests; needs a 60 s wait to observe live |
| E5 | Socket close removes the actor and re-broadcasts state | ✅ LIVE | probe1 E5 |
| E6 | Synthetic **agent** actors derived from tool calls, TTL-only eviction | ✅ LIVE | probe1 E6: `{"id":"agent:212fc799…","name":"probe-pres-RQ188905","kind":"agent"}` appeared while pi was writing a file |
| E7 | History imports filtered; a `bash` call keeps the previous file | 🧪 TEST | presence package tests |
| E8 | `following` echoed so a second client can show "X is following Y" | ✅ LIVE | probe1 E8 |
| E9 | Sub-30 ms internal propagation | ✅ LIVE (budget met) | probe3 E9: measured **inside** the receive handler — ≤1 ms over one LAN hop. Not a substitute for a loaded-network number |
| E10 | Ephemeral: never in SQLite | ✅ LIVE + 🧪 TEST | `presence.go` map + TTL reaper; no table in `db.go` |

## F. Involved mode / staged review (spec §3.3 / contract §4)

| ID | Requirement | Status | Evidence |
|---|---|---|---|
| F1 | `execution_mode` + `involved_strategy` on the session, settable at creation | ✅ LIVE | fixed 2026-12-18 (PR #103). `POST {execution_mode:"involved"}` → the row comes back `involved`, live on the box. Was: the route decoded five fields, so the tier arrived only via `PUT …/mode` — after the agent may already have written (`api/session_create_test.go`, written red first) |
| F2 | `PUT …/mode` changes the mode of a live session | ✅ LIVE | probe2 F2 (`auto → involved`), probe1 F2 (`involved → auto`) |
| F3 | Tier 1: agent `write`/`edit` blocked, nothing hits disk until accept | ✅ LIVE | probe2 F3: pi asked to create `inv2-….txt`; proposal pending, **file absent from disk** |
| F4 | Tier 1: `read` serves the overlay so the agent sees its own pending edit | ✅ LIVE | probe2 F4 (agent re-read its pending file and continued); stale-overlay rule covered by `pidux-approval.test.ts` |
| F5 | Gate fails **closed** when the daemon is unreachable | 🧪 TEST | 22 tests in `pidux-approval.test.ts` (the fail-open rule was reversed deliberately) |
| F6 | Tier 2: worktree under `~/.local/share/pidux/worktrees/<session-id>` | ✅ LIVE | fixed 2026-12-18 (PR #103): an `involved`+`worktree` session created via the API gets a registered worktree with the child's `/proc/<pid>/cwd` inside it, while the row keeps the user's path. `git worktree add` needs a committed HEAD — an unborn repo falls back to the real cwd, logged, by design. Dirty-tree inheritance (F7) is still only Go-tested |
| F7 | Tier 2: uncommitted dirty state inherited (`git diff HEAD` export + apply) | ✅ LIVE | Fixed 2026-12-19. **The row was marked 🧪 TEST on evidence that did not exist**: `git diff HEAD` appeared nowhere in the daemon and the integration test covered worktree *creation* only — so an involved+worktree agent read HEAD while the human sat on top of uncommitted work, and proposed diffs against code that was no longer on their screen. `carryDirtyWork` (hosted/worktree.go) now applies the tracked diff and copies untracked files (respecting .gitignore), measuring every cap before writing so a tree that cannot fully carry is skipped whole and said aloud in the log. `worktree_dirty_test.go` covers staged-new, deleted, untracked (including a subdirectory), ignored-not-copied, changed binary bytes, and that the human's working copy is untouched — mutation-checked: disabling the carry fails 6 of its assertions. Live on the audit box: the human appended a marker line to `note.txt`, the agent read `note.txt` and answered `UNCOMMITTED-MARKER-7781 added by the human`; the same prompt answered `hello` (the committed line) before the fix. Subdirectory sessions (PR #113) matter here: the carry is measured in repo-root coordinates and the child is launched through the matching subdirectory — live, `/proc/<pid>/cwd` was `…/worktrees/<id>/sub`, the agent read `scratch.txt` and got `SUBDIR MARKER 5511`, while the committed `scratch.txt` at the repo root kept `root content 7788` (before the fix the copy overwrote it with the subdir file's content and said nothing) |
| F8 | Row keeps the real cwd; "where pi works" ≠ "the user's project" | ✅ LIVE | probe1 F8 (`cwd` stayed the repo path while the child ran) |
| F9 | Worktree disposable, removed with the row; `ResumeAll` prunes leftovers | ✅ LIVE | `hosted_test.go`, and driven live 2026-12-19: `kill -9` on the daemon left the worktree standing (an agent's tree is not disposable *by a crash* — it is disposable when the row goes) and the restart logged `resume-all: 6 hosted session(s) woke, 0 failed`; `DELETE /api/sessions/{id}` then took away both the directory and its registration in the parent repo (`git worktree list` came back clean, so `worktree remove --force` + `prune` are doing their job). The two worktrees still on the box belong to sessions that are `idle`, which is what the contract asks for: a resumed session finds its agent's tree where it left it |
| F10 | `GET …/changes` lists pending changes | ✅ LIVE | probe2 F10 (`op=create status=pending hunks=1 base_sha256=null`), clean daemon run + review pane F10e/f |
| F10d | Hunks computed **once by the daemon** (`git diff --no-index --unified=3`) | ✅ LIVE | clean run: one hunk `old_start:38` with the correct body; `@@ …,1` omission handled by `diff.go` |
| F11 | Hunk bodies are `+`/`-`/space, and are what the UI shows and `apply` consumes | ✅ LIVE | probe2 F11; pane: 11 diff lines with add/remove classes on the seeded card |
| F12 | `apply` with no `hunks` writes the whole buffer | ✅ LIVE | probe2 F12 (content on disk, row `applied`), UI F12b (Accept button) |
| F13 | `apply` with selected hunks applies only those, in order | ✅ LIVE | clean run: `hunks:[0]` applied only the proposed change, rest of the file intact |
| F13b | Applying a resolved change is refused | ✅ LIVE | `409 "change is already applied"` |
| F13c | `apply` re-checks `base_sha256` at apply time | ✅ LIVE | `409` "the file changed since this was proposed — reload" after I edited the file under it |
| F14 | Reject discards the proposal; the file survives | ✅ LIVE | probe1 F14, UI F14b (`status=rejected`, disk untouched) |
| F15 | The critique reaches the agent (spec: reject+`reason`; built: `steer`) | ✅ LIVE | probe1 F15 (`delivered:true`); UI F15 — the note travels to the session's prompt queue |
| F16 | `create` over an existing file records `base_sha256` (no blind clobber) | ✅ LIVE | probe1 F16 (`base_sha256=7b45bfac538d…`) |
| F17 | `edit`/`create` over a >1 MiB base refused `400`; `delete` exempt and hunkless | ✅ LIVE | `400 "file is 1048586 bytes, over the 1048576 byte preview cap"`; delete proposal `content:null`, no hunks |
| F18 | Apply re-validates path + hash, writes atomically | ✅ LIVE | F13c + shared `fsx` write path |
| F19 | Every transition broadcasts `hub.NewEvent("proposed_change", …)` | ✅ LIVE | probe3 F19: 1 frame, `type/session_id/data`, `session_id` matched |
| F20 | `delete` op supported | ✅ LIVE | F17 row |
| F21 | Virtual and worktree share the apply path | ✅ LIVE | same route, same CAS in both probes |
| F22 | Ask about a change without deciding it | ✅ LIVE | UI F-ask: question reached the session's transcript, proposal stayed `pending` |

## G. Sessions & agent control (spec §4.4)

| ID | Requirement | Status | Evidence |
|---|---|---|---|
| G1 | Session list with live state | ✅ LIVE | probe1 G1 (`closed, running, idle`) |
| G2 | Badges `running / idle / needs_review / subagent_active / exited` | ⚠️ DEV | reducer has `idle, running, settled, compacting, exited, detached, closed, unknown`; **`needs_review` and `subagent_active` exist nowhere**. Pending review is surfaced by the Changes pane and its count on the row instead |
| G3 | Mode switch toggle in the strip | ✅ LIVE | palette "pidux: Switch a session between auto and involved"; 24 `.pidux-btn-mode` buttons showing the current mode; e2e "the mode switch reaches the daemon…" asserts the **daemon row** became `involved` |
| G4 | Inline steering input submits corrective instructions | ✅ LIVE | F15 (steer) and the Chat composer; `buildSteerRequest` |
| G5 | Abort → `SIGINT` to the agent subprocess | ✅ LIVE | UI G5/G5b: `.pidux-btn-abort` rendered **while** the agent ran (`status=running`), clicking it drove the daemon row to `idle`; REST `POST …/abort` also `200` |
| G6 | Slash commands from `GET …/commands` in the command palette | ✅ | the hub asks (the daemon answered for a while and nobody did), and the answer becomes commands that send exactly the bytes typing `/name` in Chat sends, re-aimed at the session at click time. F1 → **pidux: Run a slash command from the agent…** lists them with the daemon's own descriptions — a listing rather than one palette row each, because the ext host's `registerCommand` drops the options argument and this fork's `ChatParticipant` has no assignable `commands` (they live on the contribution point) |
| G7 | Streaming transcript drawer (stdout/stderr/model output) | ⚠️ DEV | removed on the operator's instruction: the Sessions pane is a list, Chat is the only place to talk. Proven by UI J7 (no composer/transcript classes in the pane) |
| G8 | Server → root → session → **subagent** tree | ⚠️ DEV | sessions are listed flat with meta; `pidux-extensions/subagent.ts` publishes subagent state and the reducer folds it, but no nested sub-session tree is rendered |
| G9 | Start a session from the IDE | ✅ LIVE | UI G9b: palette command took the daemon from 22 → 23 sessions; e2e asserts the daemon started it in the open folder |
| G9b | Reject a bogus `cwd` | ✅ LIVE | fixed 2026-12-18 (PR #103): relative, `..`-traversing, missing and not-a-directory cwds answer `400` naming `cwd`, in `api/session_create_test.go` and live. The client guard in `buildCreateSessionRequest` still fires first — failing in the code that made the mistake is worth the duplicate |
| G13 | A session cannot be launched in the system trees or the daemon's own state | ✅ LIVE | `resolveSessionCwd`: `/`, `/etc`, `/usr`, `/proc`, `/dev`, `/var/lib`… and the worktree root are refused (`/var` split — real repos live under `/var/www`); symlinks resolved first, so `/tmp/link → /etc` cannot pass a string check. A sanity check, not a sandbox: the code says so |
| G10 | A typed sentence reaches the agent and the answer returns | ✅ LIVE | UI G10 + the earlier `starling`/`wren` runs: typed with real keystrokes, answer in the pane in ~4–11 s, daemon transcript holds both halves |
| G11 | Image attachments | ✅ LIVE (server) + 🧪 TEST | `image/bmp` → `400` (the client mirrors the daemon's 8-image / mime rules exactly so a bad type can't sink the whole prompt) |
| G12 | Status/health visible | ✅ LIVE | `/api/health` + the pane's `data-cause` empty state (level-triggered by the hydrate reply's `link`) |

## H. Presence overlay in the IDE (spec §4.6)

| ID | Requirement | Status | Evidence |
|---|---|---|---|
| H1 | Remote cursors + name pills + hover, agent vs human theming | ✅ LIVE | UI H1: injected peer "Remote Rachel" surfaced in the Who-is-here pane and as a `[data-actor-id]` chip; distinct `kind` theming in `actorMap.ts`. Since PR #69 the *editor* caret too, not only the chip: the e2e in H6 asserts one `div.cdr.pidux-presence-caret-*` per peer with a non-zero `border-left-width` in the palette's colour — a decoration whose theme rule is missing is an invisible peer, which is the same symptom as not drawing, so the computed style is asserted and not only the class. Since PR #71 the colour itself is pinned on screen: the peer advertises `#ff0000`, the drawn `border-left-color` must be `rgb(247, 118, 142)`, the nearest of the eight `PRESENCE_PALETTE` entries — so the slot snap is no longer only a unit-test claim |
| H2 | Selection ranges rendered | ✅ LIVE | **Drawn** (PR #71, `0109d045c38`). `planPresenceOverlay` has a second loop over `paint.decorations` that reads `RemoteCursor.isEmptySelection` — the field `cursorDecorations` computed and nothing consumed — and turns a non-empty `selection` into a `pidux-presence-selection-N` decoration (`PRESENCE_SELECTION_CLASS`) in the peer's own `PRESENCE_PALETTE` slot, denser (0.28) than the see-through reading rect so "they dragged something" reads differently from "they are looking at this region". The rule is emitted by the same file that names the class (`registerThemingParticipant`, `.monaco-editor .pidux-presence-selection-N`), because a class with no rule is an invisible peer and looks like no code at all. An empty selection gets a caret and nothing else; columns convert at this edge only (wire 0-based → Monaco 1-based); the band is clamped to `model.getLineCount()` and a same-line band is widened to one column, or Monaco refuses the range; the file-scoped rule is re-checked, so a peer the fold moved elsewhere is not banded here. Unit: 4 cases in `test/pidux/unit/presencePlan.test.ts` — deleting the band loop reddens two, forcing `isEmptySelection` true reddens the empty-selection one. On screen: the overlay scenario publishes `selection {5:2 → 5:12}` alongside the H6 viewport and asserts exactly one visible `div.cdr.pidux-presence-selection-*` in `.part.editor .view-overlays` with a non-transparent `background-color` — 35/35 green, job [161389392908](https://github.com/jbutlerdev/pidux-ide/actions/runs/52190674275/job/161389392908) (green twice: also [161398032270](https://github.com/jbutlerdev/pidux-ide/actions/runs/52193353658/job/161398032270)). Seen to fail: dropping the selection class in the controller (`5f65859f077`) — planner still emits the band, the mapper throws it away, the layer no fake reaches — turned `playwright e2e` red on that commit while `pidux client unit tests` and `compile` stayed **success** beside it, job [161390294146](https://github.com/jbutlerdev/pidux-ide/actions/runs/52190951543/job/161390294146) |
| H3 | Explorer badges for files peers/agents are in | 📖 CODE | `groupByFile()` feeds badges; no live assertion today |
| H4 | Presence rows in the pane | ✅ LIVE | UI H4: `.pidux-row-presence` present |
| H5 | Follow-mode camera lock; local move disengages | ✅ LIVE | **The camera has a caller** (PR #71, `0109d045c38` + `a0e737af864`). Clicking a peer's chip in Who-is-here runs `PIDUX_FOLLOW_COMMAND`; every visible editor's `PiduxPresenceOverlayController` listens on the command service, so splits follow the same peer and the pane stays a read-model. The controller holds `FollowState` and hands `planPresenceOverlay` the followed peer's cursor — but only while that peer is in *this* document, so a peer reading another file cannot teleport this camera to a line number that means something else. `computeFollowScroll` (`follow.ts`, untouched: comfort band, hysteresis, pointer break) answers through `plan.scroll`, and the controller applies the one line `setScrollPosition({ scrollTop: getScrollTop() + getScrolledVisiblePosition(topLine).top })`. Not `revealLine*`: those no-op on a line already visible somewhere, and "put line 150 at the top" is precisely the case they drop. e2e (same scenario as H2/H6): the precondition says row148 (line 150) is off screen; the chip is clicked; `GET /api/presence` is the **arbiter** that a beat said `following: 'peer-1'` — without it "the click never landed" and "the camera is unwired" share a failure message; the peer then walks to line 150 and the window's own top `.view-line` must be row148 with the top row past 50, so the camera travelled rather than merely revealed. Second click lets go (`stopFollowing` has a caller now), the peer walks back to line 2 and the parked top row must not budge across three beats — a still-following camera would have jumped to line 1. Green with H2 above; **seen to fail**: deleting the apply block (`208936b121a`) leaves `plan.scroll` saying `follow` with nothing applying it — the exact state `follow.ts` sat in for months with no caller — and `playwright e2e` went red alone, unit and compile green beside it, job [161397931006](https://github.com/jbutlerdev/pidux-ide/actions/runs/52193323673/job/161397931006). One bug worth keeping in the record: the door existed and did nothing, because `ICommandEvent.args` is the argument *list* (`commandService.ts` fires the rest args), so reading the chip's `{actorId}` off `e.args` is `undefined` forever — a silent no-op no pane test could see; the daemon-side `following` arbiter is what names it. **What this row still does not prove in a browser**: the *disengage* half is wired (mousedown / wheel / mousemove / keydown on the editor's DOM node → `notePointerMove`, re-engaging after `follow.ts`'s `breakMs`) and unit-covered by the `'mouse-break'` case, but no e2e moves the mouse over a followed editor and asserts the camera holds. That assertion is the next one to write here |
| H6 | Viewport bounding boxes synchronised | ✅ LIVE | On the wire and folded correctly: the frame carries the actor's visible line range (`presence.go`, `presenceOverlay/presenceViewport.ts`), with the protocol's rule that absent is not zero — a beat with no viewport leaves the last one standing rather than collapsing a drawer to a line nobody asked for — and a rect never follows its actor into another file. **And drawn**, which is new: `test/e2e/pidux.spec.ts:1611` (PR #69) boots a real `piduxd` and a real Electron workbench, opens `src/a.ts` through Quick Open, clicks the Mission Control row to **aim** the window at the session (without that click the overlay is correctly empty, so a test that skips it reads a silent editor as working), publishes `viewport {start_line:4,end_line:7}` from a second socket, and then reads Monaco's own DOM: four `div.cdr.pidux-presence-rect-*` inside `.part.editor .view-overlays` — one per published line, not one per document — with a `background-color` that is not transparent. A second peer publishing `file: 'src/other.ts'` adds **nothing** to this document, with `GET /api/presence` polled as the arbiter that the frame really reached the daemon (so the negative cannot pass vacuously), and **is** drawn once that file is opened (so "draw nothing, anywhere" cannot pass either). Seen to fail, which is what makes the row mean something: filtering the whole-line decorations out in the controller (`a7106a06f32`) turned **that test alone** red — `Error: a peer who published a viewport has no reading rect in the editor … element(s) not found`, job [161247213564](https://github.com/jbutlerdev/pidux-ide/actions/runs/52146482212/job/161247213564), 34 passed / 1 failed — while `pidux client unit tests` (396) and `compile` stayed **success** on the same commit: the defect lives below where the fakes can reach. Intact tree: 35/35, job [161238129468](https://github.com/jbutlerdev/pidux-ide/actions/runs/52143641691/job/161238129468). (This row said ✅ on the word *drawn* with nothing but fold tests behind it; the honest version waits for pixels, and has them now.) |

> **All three halves of the overlay have a caller.** `paintPresence()` (`presenceOverlay/presenceOverlayView.ts`) used to be the unwired function — the only caller of `cursorDecorations()` and `viewportRects()`, imported by nothing in `src/vs`, while `presenceOverlayContribution.ts` registered nothing at all: `IPresenceHost`, `EditorSnapshot` and `PresencePaint`, three interfaces and no code. `PiduxPresenceOverlayController` (`pidux.contribution.ts`) is the centimetre that was missing: an editor contribution that reads the **aimed** session's presence book, maps `planPresenceOverlay()`'s descriptors onto an `IEditorDecorationsCollection`, publishes local cursor and viewport beats through `buildPresenceFrame`/`localCursorFields` on `onDidChangeCursorPosition` / model / layout changes, and repaints when the book moves. It landed in PR #69 (`7f156f74123`, `b56c537cdd5`), and the H6 row's DOM assertion is what says it works — **not** the pane: `.pidux-actor[data-actor-id]` is drawn from the same folded book by `groupByFile`, a different consumer, which is precisely why the pane stayed green for a year while the editor painted nothing. PR #71 (`ce937974431`) added the other two halves: a loop in `planPresenceOverlay` that turns a peer's non-empty `selection` into a themed `pidux-presence-selection-N` band, and a caller for `follow.ts` — the plan hands `paint.scroll` through untouched and the controller applies it, so the window's camera follows the peer it is locked onto.
>
> What each half cost to believe: neither was called done on code alone. **H2**'s band and **H5**'s camera each got a deliberately-red commit — `5f65859f077` drops the band in the controller's mapper, `208936b121a` deletes the camera's apply line, leaving `plan.scroll` saying `follow` with nobody to apply it — and each turned only the `playwright e2e` step red while `pidux client unit tests` (405) and `compile` stayed green on the same commit. That is the point of probing at the controller: the defects live below where the fakes reach.
>
> Two caveats, kept in the open rather than buried. The failing assertion's *text* is not quoted in the rows above, because Actions logs need a login the lab's token does not carry: attribution rests on the one-line delta between the green tree and the red tree, plus the `playwright e2e: Process completed with exit code 1` annotation, not on a log line. And H5's `local move disengages` half is wired (mousedown / wheel / mousemove / keydown on the editor's DOM node → `notePointerMove`, re-engaging after `breakMs`) and unit-covered by the `'mouse-break'` reason, but no browser test moves a mouse over a followed editor yet — that is the next assertion to add to this scenario.

## I. FIM inline completion (spec §4.7)

| ID | Requirement | Status | Evidence |
|---|---|---|---|
| I1 | `InlineCompletionItemProvider` on remote documents | ✅ LIVE | smoke check (ghost text from the configured stub endpoint) |
| I2 | 90 ms trailing debounce | 🧪 TEST | `fimCompletion.test.ts`; smoke sets `pidux.fim.debounceMs: 10` and asserts it is obeyed |
| I3 | `AbortController` cancels in-flight on new keystrokes | 🧪 TEST | `fimCompletion.test.ts` + `isAbortError` matching on `name` |
| I4 | Prefix/suffix extraction from the cursor | ✅ LIVE | smoke round trip (stub sees the prompt it was promised) |
| I5 | Cross-file / open-tab context enrichment | 📖 CODE | `buildPrompt(prefix, suffix, workspaceContext)` |
| I6 | LSP diagnostics folded into the prompt | ✅ | `hosted.Manager` folds the session's current diagnostics into the prompt as the spec's comment block, capped at the worst 40 with a count of what was left out, and leaves slash commands entirely alone (a block after `/skill:name` would land in its arguments). Line numbers are converted at the door so the model quotes the line the person sees. **The wiring is tested, not assumed**: the fold passed its own tests while nothing had ever called it |
| I7 | OpenAI-compatible `/v1/completions`, streaming, FIM-encoded prompt | ✅ LIVE | stub endpoint; prompt uses `<fim_prefix>/<fim_suffix>/<fim_middle>` (⚠️ different tag names than the spec's `<PRE>/<SUF>/<MID>`, same idea). Deliberately **not** the daemon — `piduxd` has no completions route, by contract |
| I8 | 250 ms first-token budget | 📏 UNMEASURED | no latency assertion exists anywhere. The stub returns instantly, so smoke proves the path, not the budget |

## J. Product identity (not in the spec; added because the spec predates Copilot-in-upstream)

| ID | Requirement | Status | Evidence |
|---|---|---|---|
| J1 | Copilot / GitHub / MS-auth extensions deleted | ✅ LIVE | `scripts/pidux-no-microsoft-junk.sh` → "clean: no copilot, no microsoft endpoints, no crutch" (also a CI step) |
| J2 | `product.json` MS endpoints blanked, gallery = Open VSX | ✅ LIVE | residue check + the compile job runs it |
| J3 | Copilot contributions **unregistered**, not configured away | ✅ LIVE | 14 contributions removed from `chat.shared.contribution.ts`; agent-host session type never contributed |
| J4 | Nothing on screen offers Copilot | ✅ LIVE | UI J6 over the whole Chat pane: no `Copilot`, `Review Migrations`, `Sign in`, `Build with Agent`; e2e carries the same census with a sanity check that its zero is real |
| J5 | e2e never uses `--disable-extension` | ✅ LIVE | grep-enforced by the residue script |
| J6 | `@pidux` not required in the input box | ✅ LIVE | routing is `agentIdSilent`; J6 census shows no `@pidux` in the pane |
| J7 | Sessions pane is a list only | ✅ LIVE | UI J7: `.pidux-conversation/.pidux-msg/.pidux-composer/.pidux-input/.pidux-btn-send` all count 0 |
| J8 | The thing that answers is labelled "pidux session" | ✅ LIVE | UI J8 |
| J9 | No Microsoft residue in logs | ⚠️ DEV | Findings 4: `[chat-stt] could not refresh GitHub session state … Timed out waiting for authentication provider 'github' to register` still appears in every window's console |

## K. Verification matrix (spec §5)

| ID | Requirement | Status | Evidence |
|---|---|---|---|
| K1 | `go test -race ./...` clean | 🧪 TEST | CI `test` step runs `-race ./...`; this audit ran `go test ./...` → rc 0, 10 packages ok |
| K2 | Traversal, atomic write, sha-conflict tests | 🧪 TEST | `routes_fs_*_test.go`, `hunk_vectors_test.go` |
| K3 | LSP id-rewrite / multiplexing / reaper tests | 🧪 TEST | `lsp_test.go`, `lifecycle_test.go` |
| K4 | SQLite schema + hunk evaluation tests | 🧪 TEST | `changes/*_test.go` |
| K5 | Ephemeral git repos in temp dirs | 🧪 TEST | `integration/harness_test.go` |
| K6 | Daemons on random loopback ports | ✅ LIVE | the e2e harness binds fresh ports per server and **proves identity** (its own token) before trusting a port — that check has already caught a stale daemon |
| K7 | Simulated pi in auto + involved(virtual + worktree) | 🧪 TEST | integration suite; live virtual ✅ today (F3), worktree ❌ (Findings 1) |
| K8 | Hunk application, rollback, steer message tests | ✅ LIVE + 🧪 TEST | F12/F13/F13c/F15 today |
| K9 | Mock WS disconnects + backoff verification | 🧪 TEST | `hubManager.test.ts` (backoff resets on first **frame**, one armed timer per server) |
| K10 | `pidux://` URI parsing tests | 🧪 TEST | `remoteFsProvider.test.ts`, `types.test.ts` (three encoders must agree) |
| K11 | Bidirectional LSP URI rewrite tests | 🧪 TEST | `remoteLspBridge.test.ts` |
| K12 | Playwright + headless Code - OSS | ✅ LIVE | **34 tests, 0 skipped**, ~6 min on the real box (`test/e2e/pidux.spec.ts`, `test/e2e/playwright.config.ts`), **and no known flakes — because both "flakes" turned out to have causes, which is the difference between a suite and a rumour.** *An agent blocked on a question* was a missing record: the daemon kept no copy of a `session_ui` question, so a window not listening at that instant could never show it (pidux#120 + pidux-ide#28); pinned by a test that creates the session **first** and opens the window second, which fails against the published v1.5.83 and passes against v1.5.84. *Connects a daemon from the palette* was the test's own keyboard race: it typed into the command palette after fixed sleeps, and a keystroke arriving before the quick input exists does not queue — it lands on the workbench, which opens the palette (`quickInputOpen: true`, showing `">"`, no daemon adopted) — while Enter during the filter chooses whatever row is first (pidux-ide#29 now waits for the row the widget names in `aria-activedescendant` and reads each answer back from the input). The hidden variable in both was **the missing Playwright config**: with none, the worker count came from the runner's core count, so 34/34 on one box and 33/34 on another were both honest readings of one commit. It is pinned now — serial, `workers: 1`, `retries: 0`, screenshot on failure — because four concurrent Electron boots on eight cores produce nothing but `.part.sidebar` timeouts: each test is a main, a renderer, an extension host, a daemon and a scripted agent. What this row's earlier wording got wrong, twice, is the lesson worth keeping: it called both failures *load* flakes from a diagnostic that printed `[]`, and `[]` was not evidence of anything — the assertion was reading `session.dialog` off a row that has never had that field, and the pane poll printed an empty array from a locator that had found nothing. A diagnostic that cannot tell "nothing is there" from "nobody answered" is not a diagnostic; both fixes began by making the failure print what it actually saw |
| K13 | Two independent daemons, multi-root across both | ✅ LIVE | e2e starts two real `piduxd` instances and mounts both in **one window** (`two daemons share one window without sharing anything else`): both roots are directories named `repo` and both own a `shared.txt`, so a first-match-wins provider would collapse them — and the test asserts Quick Open offers the basename **twice**, that each root serves **its own bytes** (`written on A` / `written on B`), that Find in Files aggregates the same phrase from **both** daemons rather than picking one, and that the rail lists both fleets. A **control** (two folders on *one* daemon) runs alongside it, because a control that shares the failure would only reproduce the fixture. Finding the real defect needed both: two `pidux://` roots did fail — not from any extension-host collision, but because **vscode lowercases URI authorities** and a mixed-case `pidux.servers` id was being looked up under a name it did not have (§Findings 15) |
| K14 | Cross-host search in e2e | ✅ LIVE | `extensions/pidux-hub/src/remoteSearch.ts` registers vscode's `TextSearchProvider` **and** `FileSearchProvider` on the `pidux://` scheme, answering from `POST /api/fs/search` (bounded `rg`, 20s — an expired search is an error, never a truncated list) and `/api/fs/find`. Two details the tests pin that a first pass gets wrong: Quick Open's pre-filter must be a **case-folded in-order glob** (`myctrl` → `**/*[mM]*[yY]*[cC]*[tT]*[rR]*[lL]*`, because rg's `--glob` is case-sensitive and Quick Open is not), and `options.excludes` arrive **folder-relative** while the daemon answers root-relative — compared without converting, a folder `sub` plus an exclude `sub/**` matches every hit and the pane renders a clean, believable "no results". e2e: *Find in Files searches the daemon, and the hit opens with the daemon's bytes* (the match position is read off the status bar — `Ln 3, Col 19, 14 selected` — so the selection is proven, not assumed) and *Quick Open finds a file typed out of order, and opens the daemon's copy* |
| K15 | Remote LSP operations in e2e/smoke | ✅ LIVE | smoke checks (spawn, hover, definition) |
| K16 | Dual-cursor presence test | ✅ LIVE | UI H1/H4 (injected peer surfaces in the pane) |
| K17 | FIM round-trip latency < 250 ms | 📏 UNMEASURED | see I8 |
| K18 | Real-extension-host smoke | ✅ LIVE | **23/23** on the box (it wrote *no results at all* until this audit — Findings 5) |
| K19 | CI green on the PR (unit, compile, lint, e2e) | 🧪 TEST | `unit tests ✓ compile ✓ panels e2e ✓` on the merged lineage; residue + lint gates included |
| K20 | House-style/lint gate on our trees | ✅ LIVE | `oxlint … 4754 files`, 0 problems |
| K21 | A harness must not report PASS for zero tests | 🧪 TEST | playwright 0-tests is a SKIP in the runner; smoke fails loudly on an empty results file |

## L. Packaging, config, deployment

| ID | Requirement | Status | Evidence |
|---|---|---|---|
| L1 | FSRoots is opt-in — nothing exposed by default | ⚠️ DEV | `fs_roots` has **no** env override (config file only, deliberately) and defaults empty; but see Findings 2 — a session `cwd` becomes a root without any opt-in |
| L2 | Hosted children run `pi --mode rpc`, extensions installed from `pidux-extensions/` | 🧪 TEST | `install.sh` symlinks + `release.yml` packaging; earlier live proofs when PR #100/#101 shipped |
| L3 | Self-update installs **all** pi extensions by rename-over | 🧪 TEST | rename-over (not `WriteFile`, which would follow `install.sh` symlinks); update tests |
| L4 | Wildcard binds collapse to loopback for child self-discovery | 🧪 TEST | `hosted/selfdiscovery_test.go` |
| L5 | Release builds daemon (amd64+arm64) + signed APK | 📖 CODE | `release.yml`, manual `workflow_dispatch`; not exercised in this audit |
| L6 | An installable IDE artifact beta testers can actually run | ✅ LIVE | `scripts/pidux-package-linux.sh` assembles Electron's own layout (`.build/electron` + `out-vscode/` + `extensions/` + `node_modules/`, copilot SDK excluded) into `pidux-ide-<ver>-linux-x64.tar.gz` (~900 MB); the fork's e2e job builds and publishes it to the floating `main` prerelease on push, so what people download is the tree that just passed. Verified by launching the extracted tarball under xvfb against the live daemon: 1 server row, 29 session rows. The two failure modes it found are documented in the script header — a launcher written over the Electron binary, and packaging `out/` (no bundled stylesheet → white window) |
| L7 | The IDE says out loud when a newer build is published | ✅ LIVE | the **daemon** reads the release's own `build-info.json` asset (`GET /api/update/ide`, pidux#114) so no desktop ever phones GitHub and one cached answer serves every window; `updateNotice.ts` decides and `pidux.checkForUpdates` says it. Verified against the real rolling release — the daemon with no override answered version, 40-char commit, publishedAt, tarball URL and release page — and the e2e asserts the sentence, the version, the short sha, the Download button, and that the daemon route was actually hit. The honest limit: the decision is *the commits differ*, not *theirs is newer* (the local identity is version+commit with no date), so a locally built client ahead of the rolling release is offered it too; the label carries the published date, so a stale offer reads as stale, and dismissal is per commit; **and it was dead in the published artifact until the packaging step stamped it**: a fresh extract of the rolling tarball had `commit: undefined, version: undefined` in `resources/app/product.json`, so the installed app reported an identity of `{}` and the compare had nothing to compare — while every e2e that launched the dev tree was green, because a dev build takes its version from `package.json`. `scripts/pidux-build-info.mjs` now writes both sides of the comparison in one call (the asset beside the tarball *and* the app's own `product.json`) and the publish job fails if the two disagree. Verified on the beta laptop with the packaged build: with the identity stamped the notice names the version, the short sha and the Download button; without it, silence |

---

## M. Promises the RTF predates (BACKLOG.md, COMPONENTS.md)

The plan is not one document. `docs/protocol-v2.md` is the frozen wire contract, `docs/BACKLOG.md`
the product roadmap and `docs/COMPONENTS.md` the declarative-UI schema — all three describe
surfaces the desktop client is a *consumer* of, and a reconciliation that reads only the RTF reports
them as built when only half of each is. App-only roadmap items are named and left out rather than
counted as gaps here.

| ID | Requirement | Status | Evidence |
|---|---|---|---|
| M1 | Extension-authored components reach the client and fold into the store (`component`, `component_remove`) | 🧪 TEST | `missionControl/reducer.ts` cases + `reducer.test.ts`; the frame shape is documented against `docs/COMPONENTS.md` in `protocol.ts` |
| M2 | …and are rendered as first-class UI in the IDE, the way the Android app renders them | ✅ LIVE | Mission Control renders every component the store holds: a row per component, `uiSurface.flattenComponent` walking the tree (headings, lists with `[x]`/`[ ]`, progress `n/max`, buttons) into indented lines under the session that published it, and a text node keeps the agent's own `style` (`title`/`muted`), which is the field the Android renderer reads. A button press goes to `POST /api/sessions/{id}/component_action` carrying the **verb the agent gave the button** — until this row flipped it went to the `/ui` *dialog* route with a component id in it, so the press was visible and the agent heard nothing; that is what this row's earlier "POST back through the same `/ui` route" was describing. Cards are re-fetched from `GET …/components` on hydrate, because the hub keeps no backlog and a window opened after a publish had no other way to learn of one, and that list is authoritative about **absences** as well as presences. **Flattened, not laid out** — no tables, no tabs-as-widgets, no per-type styling — because the pane is a list, and a second layout engine inside it would be a second toolkit to keep in step with the app. `test/pidux/unit/uiSurface.test.ts` + `missionControlStrip.test.ts`; e2e: a card published **before** the window opens is drawn (so no socket frame could have delivered it), its button empties the daemon's component listing — checked over HTTP, since dismissing is the one thing only the component route does — and a second card still renders afterwards, so "it disappeared" cannot pass on a pane that stopped drawing |
| M3 | `session_ui` notify reaches the human as an IDE notification; `ui_resolved` clears the dialog | ✅ LIVE | notifications are rows under their session, `important` drawn in the warn tone and the list ordered newest-first (`uiSurface.pendingNotifications`). The e2e proves the clear: after a click the dialog row must go, which only happens when the daemon broadcasts `ui_resolved` |
| M4 | Scheduled check-ins (cron) are visible from the IDE | ✅ LIVE | there is no cron widget in the client and none is wanted: the daemon renders the schedule as **its own component card** (`pidux:cron`, `publishCronComponent`) — a card per job with a status chip, the spec, `next in 19m`, and `run` / `off` / `rm` buttons — and `handleComponents` **republishes it from the database on every read**, so the card survives a daemon restart even though the component store is memory. The desktop's component hydrate therefore already draws it, and the card's buttons carry `action` + `value` (the job id) to `POST …/component_action`, which the daemon's cron handler acts on. e2e: seed a job through `POST …/cron`, the card renders the job name and its spec, pressing `rm` **deletes the job** (asserted over HTTP against `GET …/cron`, not against the DOM) and the card itself goes away with the last job — a pane that kept advertising a schedule that no longer exists is a pane nobody trusts. Mutation-checked: a card selector that cannot match, and a jobs-count flipped to the wrong number, each fail the test |
| M5 | Durable `/goal` state visible from the IDE | ✅ LIVE | the row previously read "not parsed, not stored, not rendered", and the grep that produced that was looking for the word `goal` in the client — which is still absent, and still beside the point: goals arrive as the daemon-owned `pidux:goal` card (a `progress` `0/1 done` node plus a row per goal with a status chip and `done` / `rm` buttons), which the generic component surface draws. e2e: seed a goal through `POST …/goals`, the card renders its text, and pressing `done` **flips `done` in the database** (read back over HTTP from `GET …/goals`) — the same proof shape as the blocked-dialog row, where the assertion is the daemon's transcript rather than a screenshot. Adding goals from the desktop is still the phone's job: no client route for `POST …/goals` exists, deliberately, because the card is the interface |
| M7 | A blocked agent can be answered from the IDE — select, confirm and free text — and resumes | ✅ LIVE | blocked questions are lifted to the top of Mission Control, oldest wait first, with option buttons / Yes·No / a text field (Enter sends) and always a Cancel, because an agent waiting forever must be defeatable. e2e: a hosted agent blocks on `extension_ui_request`, the click answers `POST /api/sessions/{id}/ui`, and the assertion reads the **daemon's** transcript for `answer=blue` — text that exists only if the value reached the child's stdin. A refused answer is reported rather than swallowed. The text field is seeded from `prefill` and a confirm's question is read from `message` as well as `prompt` — both are names pi writes and the desktop dropped, so one agent question offered its suggested answer on the phone and an empty box, or no question at all, on the laptop. 11 uiSurface + 6 strip unit tests, 3 reducer field tests | Both paths are asserted now: the live `session_ui` frame, and the record behind it — `GET /api/sessions/{id}/dialogs` (pidux#120) folded by `missionControl/hydrateDialogs.ts` (pidux-ide#28) — which is what lets a window opened *after* the ask answer it. Before that record existed the pane could only show a question that happened to arrive while it was connected, and the case was proven by writing the test that fails without it (ask first, open the window second). Limits, stated: an attached session answers its own dialogs in its TUI, and an app newer than its daemon gets frames only — the hydrate returns "nobody answered", never "nothing is pending", rather than clearing the pane on a version skew.
| M6 | File editing goes through the per-session route (`GET/POST /api/sessions/{id}/file`) | ⚠️ DEV | deliberate split: that route is the app's simple editor. The IDE edits through `/api/fs/*`, where the sha CAS is the point (C4, C5, C27) — a desktop editor without a conflict check would lose work |
| M7 | Android roadmap items: APK size, system-one routing behind a flag, session-list scroll retention | — out of scope | BACKLOG items 6/7/8 are Kotlin; the subject of this document is the desktop client |

The honest summary of this theme, and the finding that was hiding in it: the client was
**protocol-complete** for components, cron and `session_ui` notifications — it parsed and stored all
three, and the reducer tests proved the state was right — and **surface-empty** for all three.
Someone reading the test suite alone would have concluded the declarative-UI feature worked on
desktop; it did not appear on desktop at all, and nothing in the e2e or smoke harness touched a
component, a cron row or a queued notification, so no test could tell the difference. Components,
dialogs and notifications are now drawn, answered and asserted (M2, M3, M7), and so are the two
that were left: **cron (M4) and `/goal` (M5)** reach the pane as the daemon's own cards and their
buttons act on the daemon. Those two rows were not gaps in the client at all — they were gaps in
the *harness*: the daemon has published both cards for months, the reducer folded components, the
hydrate read the list route, and no test had ever looked. That is the difference between
"surface-empty" and "unproven", and from the sofa it is the same room.

## N. The desktop surface the mockup promised

The mockup showed a shell, not a vanilla Code - OSS with an extra activity-bar icon. Each of
these is a pane/strip the user reads without opening a terminal, and each is asserted against a
real daemon with the verdict read back over HTTP rather than off the screen.

| ID | Requirement | Status | Evidence |
|---|---|---|---|
| N1 | Fleet rail: subagents as rows under their session, one approval queue across daemons | ✅ LIVE | pidux-ide #22; `missionControlStrip.test.ts` + e2e drives two sessions' proposals through a real daemon |
| N2 | Status-bar cluster: fleet count, per-daemon link/latency/error, aimed session's execution mode, collaborator count | ✅ LIVE | pidux-ide #24; `statusCluster.ts` (pure) + e2e, mutation-checked (a flipped verdict fails, an aim that does not follow the click fails) |
| N3 | Workspace tab strip: one tab per `<server id, remote cwd>`, link dot + pending-review badge, in-window focus | ✅ LIVE | pidux-ide #25; `workspaceTabs.ts` (pure: same-named folders on two daemons get the daemon appended for **every** tab sharing the name, an error beats a link claiming to be open, nothing is highlighted when nobody aimed) + e2e clicking a tab and counting the sessions left behind |
| N4 | Per-hunk Accept / Reject / Request changes where the hunk is read | ✅ LIVE | pidux-ide #25; the diff editor's own hunk gutter (`MenuId.DiffEditorHunkToolbar`), the changes pane's commands with the pane's own `{serverId, sessionId, changeId, hunkIds}` bag. Reject says **"Reject change"** because the daemon's reject takes a change id and nothing else. Two honest limits: the third button sits under the gutter's *More Actions…* (a 34px strip caps what it shows inline), and the buttons appear wherever the modified side is not writable — this fork has no regex context-key operator, so the `pidux-proposal:` scheme cannot be matched in a `when` clause; on a foreign read-only diff they decline. They now also **say which of the five reasons** applies — no diff in front of you, not a proposal, already decided, the proposal is no longer waiting, no hunk under the mapping — which is not decoration: the review was recorded only *after* the diff editor finished opening, so a click in the moment between found visible buttons and no record, and the pane showed the change as decided while the daemon still had it pending (seen on the beta laptop, reproduced in a loaded CI suite). Recording happens before the open now, pinned by a unit test that asks what the document resolves to *while* the editor is being opened |
| N5 | Read-only agent transcript from `GET …/messages`, in a bottom pane | ✅ LIVE | pidux-ide #25; `transcriptLines.ts` (cap-and-say-so, tool folding, and the three different reasons the pane can honestly be empty) + e2e that prompts while no window exists and asserts the pane draws turns that predate the window. It says *why* it is empty; `messageCount > 0` with no rows is reported as a pidux bug, not an idle agent |
| N6 | The shipped app, on a person's machine, driving **their own** `pi` — nothing scripted | ✅ LIVE | `test/pidux/real-agent.mjs` on the beta laptop: packaged tarball from the rolling release + published `piduxd` + the box's `pi`. Rail row reads `RUNNING real agent run · 2 messages · qwen3.8-sglang · involved`; turns are real (including a real `read` tool call); `pending change: README.md (edit)` and the file stays **untouched until Accept**, after which it reads `tested with a real agent`; `session_file` is set. It cleans up after itself (one `work-*` dir, deleted on success). |

N6 exists because a stub that obeys conventions the real program invented in *this* repo is the
most dangerous kind of green: `fakepi` reads `PI_SESSIONS_DIR`, so every hosted test passed while
a hosted session against real pi wrote its transcript somewhere the daemon never looked, and
wrote its first file 4 s after the daemon stopped looking for it (pidux #126).

The lesson these share is about *where* a claim is tested. The transcript's HTTP layer
(`buildMessagesRequest`, `messageRowsToEntries`) had been in the tree with **no caller** for
weeks — the reducer was right, the request was right, and the pane was blank, because the only
thing that ever filled it was a live hub frame. "The code exists" and "the user can see it" are
different requirements, and only the second one is testable from the outside.

## Findings

Ranked by what I would fix first. Each was reproduced, not inferred.

**1. HIGH — `POST /api/sessions` ignores `execution_mode` and `involved_strategy`, so Tier 2 is unreachable.** ✅ FIXED (PR #103, 2026-12-18)

The fix had a second layer nobody predicted: `childCwd` read the tier from the session row, and for a
brand-new session that row did not exist yet — so even a session flipped to involved immediately
after creation launched in the user's tree. Resume worked, which is what kept it hidden.
`internal/api/server.go` decodes only `cwd, name, model, provider, prompt`. Consequences, all
observed: a session created with `execution_mode:"involved"` comes back `auto` (probe1 F1), so the
agent's first writes land on the real tree until a human flips the switch (the review gate exists,
but only after the fact); and `involved_strategy:"worktree"` can never take effect, because the
worktree is chosen at launch — `~/.local/share/pidux/worktrees/<id>` stayed absent even after `PUT
strategy=worktree` on a live child (probe2 F6). The contract (`protocol-v2.md` §4) promises
creation-time mode explicitly ("New session with `execution_mode:"involved"` +
`involved_strategy:"worktree"`: `hosted.launch` runs the child in a worktree…"). Fix: decode both
fields at create, validate them against the same CHECK values, and pass them to `hosted.Start`.

**2. HIGH — no allow-list on a new session's `cwd`.** ✅ FIXED (PR #103, 2026-12-18) — as a sanity
check (`resolveSessionCwd`), not an `fs_roots` allow-list: those are opt-in for the file surface, and
the Android app creates sessions in ordinary directories nobody exported. See G13.

`POST /api/sessions {"cwd":"/etc"}` → `201`
and a child was launched with `/etc` as its working directory (`pid` observed, probe ui3/probe2
L4c). The `/api/fs/*` surface still refuses it (`read?root=/etc` → `403`, `?session=<new id>` →
`400`, `write` → `403`), so this is **not** a VFS escape: it is the *agent's* own tools acting in a
directory the admin never exported. It also makes the contract's "an admin opts in, nothing is
exposed by default" only true of `fs_roots`. Fix: validate a requested `cwd` against
`config.FSRoots` (∪ existing session cwds) at creation, `400` otherwise.

**3. MEDIUM — client errors answered as `500`.** `rm "."` and `rename "."` are correctly refused
with the right message but return `500` (`internal/fsx/fsx.go:107` + a blanket `writeErr(w, 500, …)`
— 20 such sites in `api/`); so do a relative `cwd` on session create and an invalid-UTF-8 `read`.
The contract promises `400`. Today a client cannot tell "you asked for something illegal" from
"the daemon crashed", which is exactly the distinction the panel's empty-state messages exist to
express.

**4. MEDIUM — Copilot-era cloud dictation still knocks on a deleted door.** Every window logs
`[chat-stt] could not refresh GitHub session state for cloud dictation: Timed out waiting for
authentication provider 'github' to register`. The provider was deleted in the Copilot strip; the
caller wasn't gated. It is harmless functionally, and disqualifying cosmetically: it is Microsoft
product behaviour in a product whose CI gate exists to remove exactly that. Fix: gate the `chat-stt`
dictation path behind the same `PIDUX_PRODUCT` constant used elsewhere.

**5. LOW — the smoke harness was silently dead, and nothing in CI would have noticed.**
`test/pidux/smoke.sh` writes no results file when its daemon isn't running, and no CI job started
either the daemon or the script — the layer that found four real bugs (a provider returning `[]`
for a missing file, a silent-overwrite rename, a scheme with no activation event, an unusable
FIM port) had been running nowhere automatically. It now runs in CI (started with its own
`fs_roots` config), and the extension also needs `--enable-proposed-api=pidux.pidux-hub` there
because it loads as a *user* extension — without it vscode refuses the proposed API. Result after
the fix: **23/23**.

**6. LOW — `presence_state` shape is under-specified in the contract.** The implementation sends
`actors: [{actor:{…}, file, cursor, selection}]` (per-actor wrapper), the contract's example shows
flat actor objects. The client matches the implementation. Fix the doc, not the code.

**7. LOW — no `ETag` on `/api/fs/read`.** Spec drew one; the hash travels in the body only. Harmless
while both sides agree, but it rules out cheap HTTP caching for read-heavy browsing.

## Deviations (the contract or the operator decided)

Not defects — differences a re-reader of the RTF will otherwise file as bugs:

| Spec said | Built (contract is arbiter) |
|---|---|
| `PUT /api/fs/write?path=&expected_sha256=` | `POST /api/fs/write` with a JSON `WriteReq` |
| `{"type":"modified","path","is_dir","ts"}` watch frame | `{"type":"fs_event","root","events":[{op,path}]}` |
| `ensure` → `{lsp_id, pid, ws_url}` | `{lsp_id, reused, languages}`; socket URL derived from `lsp_id` |
| LSP frames carried with `Content-Length:` | stripped by the daemon — bare JSON per WS message |
| idle reaper 15 min | 5 min |
| presence TTL 30 s, `kind:"subagent"` | 60 s, `kind:"agent"` |
| `proposed_changes.status` `superseded`; critique on `reject{reason}` | `steered`; critique on `POST …/changes/steer` (reject decides, steer does not — an explicit operator rule) |
| hunk id `"hunk-1"`, `patch` string | numeric `id`, `lines[]` with `+`/`-`/space |
| Streaming transcript drawer in the sessions pane | removed as an *interactive* drawer: the pane is a list, Chat is the only way to talk. The record itself is back as its own read-only bottom pane (N5) — it has no input, so nothing was reversed |
| FIM prompt `<PRE> … <SUF> … <MID>` | `<fim_prefix>/<fim_suffix>/<fim_middle>`, endpoint configured separately (`pidux.fim.endpoint`) |
| `src/vs` changes confined to `contrib/pidux/` | also `chat/`, `sessions/`, `api/common/` — every one behind a named `PIDUX_*` constant, guarded in CI |
| `<spec is silent>` | added: `@pidux` chat participant + no-token model provider, Copilot strip + residue gate, child trust boundary (`childguard.go`), subagent guard, empty-state causality, hydration with backoff, hunk-level review UI, Monaco diff `View` |

## Gaps

Ranked, with the smallest honest next step for each. Nothing here is a reason to distrust what is
marked ✅ above; everything here is a promise from the RTF that the running system does not keep.

1. **Worktree tier end-to-end** (F7) — closed 2026-12-19, and it took the closure to discover that
   the note below it was false. Dirty inheritance now works (F7) and the whole involved tier has been
   driven live with a real `pi`: the agent's `write` became a pending change with real hunks and
   **nothing on disk**, and `changes/apply` with `hunks:[0]` put `breeze` in the file and left it as
   `?? idea.txt` in the human's `git status`. Worktree teardown/prune was inspected rather than
   assumed: the two worktrees left on the box belong to sessions still `idle`, which is what the
   contract wants (a resumed session keeps its agent's tree), and `closed`/archived rows are the ones
   `PruneWorktrees` drops.

   *Environment note corrected, 2026-12-19:* the note here previously said hosted agents on the audit
   box write **no** pi session file, that `pi --mode rpc` children create the project directory and
   nothing in it, and that a second packaged daemon behaved identically, making it a box condition.
   That was wrong, and the control run was wrong with it. Real hosted children write
   `~/.pi/agent/sessions/--<mangled cwd>--/<ts>_<session-id>.jsonl` exactly as expected and
   `/api/sessions/{id}/messages` serves them — the sessions that read as empty all had a **scratch cwd
   the harness had deleted**, so the daemon was waiting for a file under a directory that no longer
   existed (its own log says so: `session file not found under …`). Two lessons, both cheap and both
   paid for: judge transcripts from a **persistent** cwd, and a control run must share only the
   *software* with the run under test — a control that shares a deleted fixture reproduces the fixture's
   artifact and calls it a box.
2. **The declarative-UI theme was folded and never shown** (M1–M4) — closed for components,
   dialogs and notifications (M2, M3, M7): they are rendered, answered and asserted from the
   daemon's side rather than the DOM's. "hydrated from the list routes" was the claim until it
   was checked: components and changes had list routes, **dialogs had none** — the frame was
   broadcast and kept nowhere, so a window opened after the ask showed no question and the agent
   waited forever for an answer nobody could see. That record is what pidux#120 + pidux-ide#28
   added, with a test that opens the window *second* — and the two that were left
   open, **cron (M4)** and **`/goal` (M5)**, turned out to be the same finding one layer down rather
   than missing features: the daemon has published both as its own component cards (`pidux:cron`,
   `pidux:goal`) for months, with working `run`/`off`/`rm` and `done`/`rm` buttons, and no test had
   ever looked. The reducer's unread `cron_changed` fold is redundancy, not a gap — the card arrives
   as a `component` event like any other. **The correction is the habit**: a row that says ❌ GAP
   because nobody could find the code should be re-checked against the *running daemon* before anyone
   builds what it implies — that is F7's mistake, twice.
3. **Cross-host search** (K14) — closed: `remoteSearch.ts` contributes both providers on the
   `pidux://` scheme, and two e2e tests read Find-in-Files and Quick Open against a real daemon.
4. **Slash commands in the palette** (G6) — the daemon already serves them.
5. **Upstream terminal** (A7) — the current behaviour (a local shell that looks remote) is worse
   than none.
6. **Selection bands** (H2) and the **follow camera** (H5) — closed by PR #71: the plan paints a
   peer's non-empty `selection` as a themed band, and the controller applies `follow.ts`'s decision
   so the window's camera travels to the followed peer's line and parks when it lets go. The
   `playwright e2e` step was seen to fail for each half alone, unit and green tree aside. Left on
   this row: no browser assertion yet that a local mouse move or scroll suspends the camera (wired
   via `notePointerMove`, unit-covered by the `'mouse-break'` reason).
7. **Reconnect replay** (spec §4.1: "events are buffered in memory and replayed once the link
   recovers") — the client reconnects with backoff and re-hydrates, but does not buffer/replay.
   Net effect today: a gap in the stream during an outage, papered over by re-hydration of
   sessions/changes, not of presence.
8. **Token in plain config** — `pidux.servers[].token` sits in a settings object any extension can
   read. Secret storage is the fix; it was deferred, not forgotten.
9. **CF-Access on the websocket** — the client sends Access headers on REST only (documented
   `shortcut:`), so a hub socket behind Access needs the browser path handled differently.
10. **FIM 250 ms budget** (I8/K17) — unmeasured. A measured assertion needs a stub with a controllable
   first-token delay.
11. **Updater** — the tarball exists (L6) and has been launched against a live daemon, and the
    client now *says* when a newer build is published (L7), but it cannot install one: a new build
    is still a download and a relaunch.
12. **`/api/sessions` LIMIT 500** — on a busy box, history can push a live session out of the list
    the panels hydrate.
13. **`@microsoft/copilot-sdk` dependency** remains in `package.json` (inert: its only importer is
    the agent-host copilot adapter, which this product never registers).
14. **Per-session scoped child token** — `ChildGuard` accepts a prefix+map today; a real minted
    scope is still open.

15. **Two daemons in one window** — closed, and the most expensive near-miss in this document.
    The claim was that two `pidux://` roots in one workbench collide — language servers, settings
    and URIs fighting over a single extension host — and the proposed answer was a two-tier Electron
    shell owning a `WebContentsView` per workspace. The claim was testable, so it was tested rather
    than argued: one window, two real daemons, both roots named `repo`, both owning a `shared.txt`,
    asserting that Quick Open offers the basename twice, that each root serves its own bytes, and
    that Find in Files aggregates the same phrase from **both** daemons. It failed — and then a
    **control** (two folders on *one* daemon) passed, which localized it to multi-*server*, not
    multi-*root*. The cause was ours and four lines wide: vscode lowercases the authority of every
    URI it parses, so a server configured as `hostA` was looked up as `hosta`, found nothing, and
    answered with an empty tree and "nothing here" while its setting read perfectly. Every e2e had
    used lower-case ids, so no test could see it. The fix folds the id at the read, in both layers
    that key the fleet by id, and refuses an id that cannot be an authority at all (a space, a
    slash) with a stated reason instead of a silent empty folder.
    **What this buys and costs**: the isolation the shell was asked to provide already existed at
    the layer where the collisions were predicted; `WebContentsView` would have bought one OS window,
    tiling and warm tab-switching, at the price of owning Electron main and rewriting the 27-test e2e
    harness — and it would **not** have found this bug, because a per-workspace view still resolves
    its own server id. If single-window tiling is ever wanted, that is the honest reason to ask for
    it, not isolation.
16. **The Chat pane's slash commands** (N7) — ✅ LIVE, and the cause was a manifest, not the send
    path. `@pidux /history` and `@pidux /new` reached the handler and did nothing because vscode only
    turns `@name` into a participant mention when the composer's current mode is listed in that
    participant's `modes` (`chatRequestParser.ts:165`), and a mention that fails to parse takes the
    `/command` with it: a subcommand is refused when any non-whitespace text precedes it (`:228`), and
    the leftover `@pidux ` is exactly that text. The line then went out as prose to the default agent
    — which in this fork is pidux anyway, so the pane answered and the command appeared to be ignored.
    Declaring `isDefault` is what made it fragile: vscode then honours `modes` instead of granting all
    three (`chatParticipant.contribution.ts:337` falls back to `[Ask]`), and the composer is routinely
    in Edit in this build because the picker reports Agent while no tools agent exists. `pidux.agent`
    now names `ask`, `agent` and `edit`, and a test fails the suite if `edit` is dropped
    (`test/pidux/unit/participantManifest.test.ts`), because a manifest shape mismatch is invisible to
    every other test in the repo.
      Two things had to be true before this could be believed rather than asserted. The escape hatch
    also needed a route a person can find without knowing a slash command exists, so `pidux: New Chat
    Agent` is in the command palette; and its one-shot could not be keyed to a conversation it cannot
    see — the palette is given no chat context, and after a crash the pane's history is blank, so the
    key it can name is usually the previous turn's — hence `freshApplies` (`chatSessions.ts`), which
    lets a window-local act apply to its own window while the slash command keeps the exact-key rule
    that stops one tab's `/new` moving another tab's conversation. Both expire and are consumed by the
    first real prompt; `/history` neither consumes nor records.
      Proven by `test/pidux/real-agent.mjs` against a published build, real `piduxd` and the box's own
    `pi`, on a warm pane and again after a `SIGKILL`: the record re-renders into the Chat pane, the
    transcript panel holds the answer the agent gave before the window was killed, and the message
    after `New Chat Agent` is answered by a different session. What that run also settled: the pane is
    not a witness you can read casually — it virtualises, hides and scrolls, and four diagnoses were
    wrong because of it (see the comments in the harness before trusting a pane count of your own).

## Re-verifying

```sh
# daemon (this repo)
cd daemon && go test -race ./...

# fork: unit + lint + residue
cd pidux-ide
node --experimental-strip-types --import ./test/pidux/registerTsHooks.mjs --test test/pidux/unit/*.test.ts
node --experimental-strip-types --import ../../test/pidux/registerTsHooks.mjs --test extensions/pidux-hub/src/*.test.ts
npm run oxlint -- src/vs/workbench/contrib extensions/pidux-hub/src test/pidux test/e2e
./scripts/pidux-no-microsoft-junk.sh

# fork: the two harnesses that touch reality (need PIDUXD_BIN, PIDUX_FAKE_PI_BIN, DISPLAY)
npx playwright test test/e2e/pidux.spec.ts                     # expect 19 passed, 0 skipped
PIDUX_SMOKE_FIM_PORT=<free> bash test/pidux/smoke.sh           # expect "PIDUX-SMOKE PASS 23/23"

# protocol probes used for every ✅ LIVE above
node ~/req/probe.mjs   # FS, LSP, presence, involved (with real pi), session routes   ~100 checks
node ~/req/probe2.mjs  # corrected: includeHidden, regex search, watch ops, Tier 2, /etc chain
node ~/req/probe3.mjs  # hub event, hunk selection, presence latency in the handler
node ~/req/probe4.mjs  # auth, write/rename CAS, traversal, symlink, caps, secrets
node ~/req/ui-probe2.mjs ; node ~/req/ui-probe3.mjs   # real window over CDP
```

Probe output is one `ID|STATUS|evidence` line per requirement id, so a future audit can diff
against this document instead of re-deriving it.
