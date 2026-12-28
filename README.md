<p align="center">
  <img src="docs/pidux-mascot.jpg" width="320" alt="pidux mascot — a tuxedoed penguin in a hoodie holding a tablet"/>
</p>

# pidux

[![CI](https://github.com/jbutlerdev/pidux/actions/workflows/ci.yml/badge.svg)](https://github.com/jbutlerdev/pidux/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/jbutlerdev/pidux?label=release)](https://github.com/jbutlerdev/pidux/releases/latest)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

**pidux** is a self-hosted daemon that turns [pi](https://github.com/earendil-works/pi)
into a multiplayer, always-on agent hub. It tracks every pi session on the
machine in a SQLite database, mirrors them in realtime over WebSockets, and
lets remote clients (web, Android, your own scripts) watch sessions, inject
prompts, and spawn new agents in any directory.

```
┌────────────┐  events   ┌──────────────────────── piduxd (Go, systemd) ─────────────────────┐
│ pi (TUI)   │◄─────────►│  WS /ext/ws      SQLite DB        WS /ws  ──► webui / Android /   │
│ + extension│  prompts  │  session tailer  (sessions,       REST /api      your own clients  │
└────────────┘           │  RPC host mgr    messages, files)                                 │
┌────────────┐  stdin/   │                                                                   │
│ pi --mode  │◄─stdout──►│  hosted: piduxd spawns & drives `pi --mode rpc` children          │
│ rpc (child)│  pipe     └───────────────────────────────────────────────────────────────────┘
└────────────┘
```

Two kinds of sessions, unified in one database and one realtime stream:

* **hosted** — created through the API. The daemon spawns `pi --mode rpc` as a
  child process, drives it through the JSONL RPC pipe (prompts, abort, state)
  and gets token-level `delta` events.
* **attached** — any interactive `pi` you open in a terminal. A small pi
  extension (`pidux-extensions/pidux.ts`) registers the session with the daemon,
  forwards lifecycle events, and injects remote prompts with
  `pi.sendUserMessage()` so they appear in your TUI **immediately**.

All message content is ingested from pi's own session JSONL files (a tailer
follows every file), so the DB is always exactly what pi itself persisted —
including full history from before pidux existed, imported at first startup.

## Components

| Path | What |
|------|------|
| `daemon/` | Go daemon (`piduxd`) — API, WS hub, tailer, RPC host manager, embedded webui |
| `pidux-extensions/` | the pi extensions pidux owns (`pidux.ts` attaches sessions, `subagent.ts` runs background specialists, `timestamps.ts`); `scripts/install.sh` symlinks each one into `~/.pi/agent/extensions/` |
| `systemd/` | user + system service units |
| `scripts/install.sh` | installs binary, extensions (as symlinks), and user service (from a source checkout) |
| `android/` | Kotlin / Jetpack Compose client (chat-app UX) |
| `.github/workflows/` | CI (`ci.yml`) and release pipeline (`release.yml`) |

Only two third-party Go libraries are used: `modernc.org/sqlite` (pure-Go
SQLite, no CGo) and `gorilla/websocket`. The web UI is dependency-free
vanilla JS.

## Requirements

* **[pi](https://github.com/earendil-works/pi)** installed and working on the
  daemon host (`pi` on PATH) — pidux hosts and tails pi sessions.
* Any Linux machine (the daemon is a single static Go binary; systemd is
  optional but recommended). Android 8.0+ (API 26) for the mobile client.

## Install

### Option A — from a release (no toolchains needed)

Download the latest release
([Releases page](https://github.com/jbutlerdev/pidux/releases/latest)) — it
ships **two artifacts**:

* `piduxd-<version>.tar.gz` — the daemon: `bin/piduxd-linux-amd64`,
  `bin/piduxd-linux-arm64`, the systemd units (`systemd/`), and the pi
  extensions (`pidux-extensions/`).
* `pidux-android-<version>.apk` — the Android app; sideload it on your phone
  (Settings → allow install from unknown sources).

```bash
tar xzf piduxd-<version>.tar.gz && cd piduxd-<version>
mkdir -p ~/.local/bin ~/.pi/agent/extensions ~/.config/systemd/user
install -m 0755 bin/piduxd-$(uname -m | sed 's/x86_64/linux-amd64/;s/aarch64/linux-arm64/') ~/.local/bin/piduxd
install -m 0644 pidux-extensions/*.ts ~/.pi/agent/extensions/
install -m 0644 systemd/piduxd.service ~/.config/systemd/user/piduxd.service
systemctl --user daemon-reload && systemctl --user enable --now piduxd

~/.local/bin/piduxd token    # print the API token
```

Then open the webui: **`http://<host>:8790/?token=<token>`**.

### Option B — from a source checkout

```bash
git clone https://github.com/jbutlerdev/pidux && cd pidux
./scripts/install.sh          # requires Go; builds, installs extension + user service
systemctl --user status piduxd
piduxd token                  # print the API token
```

Config lives in `~/.config/pidux/config.json`
(`bind_addr`, `token`, `db_path`, `sessions_dir`, `pi_bin`, `attachments_dir`,
`fs_roots`). Environment overrides: `PIDUX_ADDR`, `PIDUX_TOKEN`, `PIDUX_DB`,
`PI_SESSIONS_DIR`, `PIDUX_PI_BIN`, `PIDUX_ATTACHMENTS_DIR`, `PIDUX_FS_ROOTS`.
The env value always wins: a non-empty `PIDUX_FS_ROOTS` **replaces** the file's
`fs_roots` list, it does not extend it (an empty value means unset).

#### Which directories the daemon serves (`fs_roots`)

`/api/fs/*` — the file surface the IDE browses — is **opt-in**. With no roots
configured a client can only reach directories a session was already opened in;
this is the step that bites, and it is the one setting that has to be set before
anything looks like it works:

```sh
# $XDG_CONFIG_HOME/pidux/config.json when XDG_CONFIG_HOME is set, else this:
mkdir -p ~/.config/pidux
cat > ~/.config/pidux/config.json <<'EOF'
{ "fs_roots": ["/home/you/src/myrepo"] }
EOF
```

If the file already exists (the daemon writes one with a generated token on
first start), add the key to it. Either way **restart `piduxd` afterwards** —
the config is read once, at startup, and never re-read. Or name the roots where
the daemon is started, which is the only way an env-only spawn gets any:
`Environment=PIDUX_FS_ROOTS=/srv/a:/srv/b` in the unit (`:` on Linux, `;` on
Windows). `piduxd` logs the active roots and which of the two sources decided
them at startup.

What a missing `fs_roots` looks like, so you recognise it instead of blaming the
app: the folder in the Explorer carries a `!` badge and lists nothing, search
finds nothing, and opening a file fails — while `/api/health`, login and the
session list all work. The daemon simply answers `{"roots":[]}` and every
`/api/fs/*` read behind it is refused. So confirm, on the daemon's own machine:

```sh
curl -s -H "authorization: Bearer $PIDUX_TOKEN" http://127.0.0.1:8790/api/fs/roots
# {"roots":[]}                                          → config not read: wrong path, wrong key, or no restart
# {"roots":[{"path":"/home/you/src/myrepo","name":"myrepo"}]}  → the folder will mount
```

Entries are absolute (a relative one resolves against the daemon's working
directory, which is a trap worth avoiding), and a path is served by the longest
root that contains it, so exporting both a project and a subtree of it works.

### Network binding

By default the daemon listens on **`0.0.0.0:8790`** — reachable from your
LAN/VPN clients (Android app on the phone, other machines). The bearer token
is the sole authentication gate, so guard `~/.config/pidux/config.json`
(mode `0600`) like an SSH key. Restrict to loopback with
`systemctl --user edit piduxd` → `Environment=PIDUX_ADDR=127.0.0.1:8790`.

The service runs as your user, deliberately unsandboxed: hosted pi children
need the same full access as your shell (provider keys, ssh, git, …). A
system-wide unit is in `systemd/piduxd-system.service`.

### Wiring up the Android app

Install the APK, open it, and in **Settings** enter:

* **Server** — `http://<daemon-host>:8790` (or `host:port`)
* **Token** — output of `piduxd token`
* **Cloudflare Access Client ID / Client Secret** *(optional)* — see
  [Behind Cloudflare Access](#behind-cloudflare-access) for remote use

Then pull down on the session list to sync. You can start a new session from
the ➕ button: pick a working directory (browse or create one), optionally set
provider/model, and type a first prompt — the daemon spawns `pi --mode rpc`
in that directory and streams the reply live.

> **Dead agents come back.** If a hosted session's `pi` child dies — daemon
> restart, crash, OOM, or a stray `pkill` from another agent's test suite —
> the next prompt to that session transparently respawns it with the same
> `--session-id`, and pi reloads its persisted session jsonl. The conversation
> resumes exactly where it stopped; no lost context, no manual recreation.
> Sessions that were **alive when the daemon itself died** are also relaunched
> automatically at daemon startup (`resume-all`), so a crash or reboot wakes
> your whole agent fleet without anyone sending a message.

### The pi extension (attached sessions)

### Behind Cloudflare Access

pidux works unchanged behind a [Cloudflare Zero Trust](https://one.dash.cloudflare.com/)
tunnel (`cloudflared`) + Access — no cloudflared token bypasses, no unauthenticated
hostname. Give the app a **service token** so Access admits its requests without a
browser login:

1. Create a service token: **Zero Trust → Access → Service tokens → Create**
   (e.g. `pidux-app`). Copy the Client ID and Client Secret (shown once).
2. On the Access application for your hostname, add a policy with action
   **Service Auth** (API: `"decision": "non_identity"`) and include
   **Any Valid Service Token** (keep your
   `Allow + email/OTP` policy too — browsers still log in as you; note that
   Service-Auth policies with token selectors require *strict service-token
   authentication* to be **disabled** under Zero Trust → Settings → Access
   settings, at least via the API today).
3. The app sends `CF-Access-Client-Id` + `CF-Access-Client-Secret` headers on
   every REST **and websocket** request — paste the two values into the
   optional **Cloudflare Access** fields in the server editor. Without them
   the app gets Access's 302 login redirect and stays disconnected; with
   them the handshake returns 101 and streams normally.

Requests now pass **two independent gates**: Cloudflare validates the service
token (nothing reaches the tunnel without it), and `piduxd` validates its
bearer token on every route. Either secret alone is useless.


The extensions live in `pidux-extensions/` and are symlinked into
`~/.pi/agent/extensions/` (by `scripts/install.sh`, or copied from the release
tarball). `pidux.ts` activates only in interactive TUI sessions: it finds the
daemon via `PIDUX_URL` / `PIDUX_TOKEN` (defaults: `http://127.0.0.1:8790`,
token from the config file) and `/pidux` inside pi checks or refreshes the
connection. `subagent.ts` works in attached **and** hosted sessions.

Any pi you start in a terminal then shows up in the webui/Android list
automatically; prompts you send remotely appear in your TUI as if you typed
them.

## Using pidux

* **Webui** — `http://<host>:8790/?token=<token>`: session list with live
  status, chat view with token streaming, tool-call rendering, new-session
  dialog with directory browser, archive/restore, prompt + steer + abort.
* **Android** — same experience in a native chat-app UX (see below).
* **Your own scripts** — everything the UI does is a plain REST call or a
  WebSocket subscription (see [API](#api)).
* **Background subagents** — ask the agent to "have the scout find every call
  site of X" and it dispatches `pidux_subagent`, keeps talking to you, and gets
  the report back as a user message when the subagent finishes. Subagents have
  the full toolset and can be steered mid-run (`action=steer`), or stopped with
  what they have found so far (`action=abort`). The chat shows
  one live card (`Subagents`) with each run's status, elapsed time and current
  tool; `/subagents` lists them from the terminal. See
  [`pidux-extensions/subagent.ts`](pidux-extensions/subagent.ts).

```bash
# example: spawn an agent and watch it
TOKEN=$(piduxd token)
curl -s -X POST http://HOST:8790/api/sessions \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"cwd":"~/src/myproject","prompt":"summarize this repo"}'
```

## API

All endpoints require `Authorization: Bearer <token>` (or `?token=` for
websockets). JSON everywhere.

| Method | Path | Description |
|--------|------|-------------|
| GET | `/api/health` | liveness (no auth) |
| GET | `/api/sessions` | sessions, newest activity first (archived hidden; `?archived=1` to list them) |
| POST | `/api/sessions/{id}/archive` | `{archived: true\|false}` — hide/restore in clients; archiving a hosted session also stops its agent |
| POST | `/api/sessions` | start hosted session `{cwd, name?, model?, provider?, prompt?}` |
| GET | `/api/sessions/{id}` | one session |
| DELETE | `/api/sessions/{id}` | stop/close; `?purge=true` also deletes history |
| GET | `/api/sessions/{id}/messages?limit=&before=` | history page (chronological; `before` = rowid cursor for scrollback) |
| POST | `/api/sessions/{id}/prompt` | `{text, deliverAs?}` — works on hosted (RPC) and attached (extension → `pi.sendUserMessage`) sessions; `deliverAs`: `steer` \| `followUp` while streaming. Text starting with `/` is a slash command: pi runs extension commands and expands prompt templates + skills itself; the daemon translates built-ins (`/compact`, `/model`, `/thinking`, `/clone`, `/session`) into their dedicated RPC commands. Response carries `disposition` (`started`/`queued`/`handled`) and, for built-ins, the command `data` |
| GET | `/api/sessions/{id}/commands` | the session's slash-command palette: pi's discovered commands (extension commands, prompt templates, skills — `{name, description, source, sourceInfo}`) plus daemon-synthesized `source:"builtin"` entries for hosted sessions. `?refresh=1` bypasses the 20 s cache |
| POST | `/api/sessions/{id}/ui` | answer a blocked extension dialog (`extension_ui_request` of a hosted session): `{id, value\|confirmed\|cancelled}` — clients render `ctx.ui.select/confirm/input/editor` remotely |
| POST | `/api/sessions/{id}/abort` | abort the current run |
| POST | `/api/sessions/{id}/name` | `{name}` to rename, or `{generate:true}` to have the LLM name it (propagates into pi itself). Unnamed live sessions are auto-named from the first user message. Model override: `PIDUX_NAMEGEN_MODEL` |
| POST | `/api/dirs` | `{path}` → create directory (mkdir -p, `~` expanded) |
| GET | `/api/fs/dirs?path=` | browse directories (client directory pickers) |
| WS | `/ws?token=` | realtime event stream |

### Session object

```json
{"id":"…","mode":"hosted|attached|history","name":null,"cwd":"/repo",
 "status":"idle|running|exited|detached|closed","model":"provider/id",
 "provider":"…","pid":1234,"session_file":"….jsonl",
 "created_at":"…","last_active_at":"…","message_count":42}
```

### Message object

```json
{"entry_id":"a1b2c3d4","role":"user|assistant|toolResult|custom|…",
 "text":"plain-text preview","entry":{…raw pi session entry…},"ts":"…","rowid":17}
```

`entry` is pi's untouched session entry JSON — clients render rich content
(tool calls, usage, images) from it; `text` is a convenience preview.

### Realtime events (`/ws`)

```json
{"type":"session","session_id":"…","data":{Session}}
{"type":"status","session_id":"…","data":{"status":"running"}}
{"type":"message","session_id":"…","data":{raw pi session entry}}
{"type":"delta","session_id":"…","data":{"text":"token stream…"}}
{"type":"agent_settled","session_id":"…"}
{"type":"user_prompt","session_id":"…","data":{"text":"…","source":"remote","disposition":"handled"}}
{"type":"session_ui","session_id":"…","data":{"type":"extension_ui_request","id":"…","method":"select|confirm|input|editor|notify|…",…}}
```

Multiple clients may connect simultaneously — every client sees every event
(multiplayer). Deltas give live token streaming for hosted sessions; attached
sessions update per-message (300 ms tail latency), and their prompts are
echoed by the TUI itself.

## Android client (`android/`)

Chat-app UX (Google Messages style): conversation list with live status, chat
bubbles with streaming, collapsible tool-call chips, composer with steer
mode, abort, history scrollback, notifications when an agent finishes
(foreground-service WebSocket keeps receiving while backgrounded), new-session
screen with directory browser **and** create-new-directory-then-launch, plus
server/token settings. Typing `/` in the composer opens a live slash-command
palette covering pi's extension commands, prompt templates, and skills (with
source + scope badges) plus the built-ins — and hosts `ctx.ui` dialogs
(select/confirm/input/editor) that extensions raise in hosted sessions.

Build it yourself:

```bash
cd android
./gradlew :app:assembleDebug            # or :app:assembleRelease
# APK: app/build/outputs/apk/{debug,release}/app-release.apk
```

`assembleRelease` signs with the debug key by default (installable, but not
author-verified). For a production signature, create a keystore and pass:

```bash
./gradlew :app:assembleRelease \
  -PpiduxKeystore=/path/to/pidux.keystore \
  -PpiduxKeystorePassword=… -PpiduxKeyAlias=… -PpiduxKeyPassword=…
```

Or set the `PIDUX_KEYSTORE_BASE64`, `PIDUX_KEYSTORE_PASSWORD`,
`PIDUX_KEY_ALIAS`, `PIDUX_KEY_PASSWORD` repository secrets and CI will sign
its releases with your key.

Deps: Compose, OkHttp, kotlinx-serialization, DataStore, Navigation.

## Releases & CI

* **CI** (`.github/workflows/ci.yml`) runs on every push/PR: `go vet` +
  `go build` for the daemon, `assembleDebug` for the app.
* **Release** (`.github/workflows/release.yml`) runs on a tag push
  (`git tag v1.4.0 && git push origin v1.4.0`) or manually via *Run workflow*.
  It produces the two release artifacts described above — the daemon tarball
  (version-stamped `piduxd version` output baked in via `-ldflags`) and the
  release APK — and publishes them to a GitHub Release with auto-generated
  notes.

## Development notes

* `daemon`: `go build ./...` · run: `go run ./cmd/piduxd`
* `piduxd version` prints the stamped version/commit/build date (`dev` for
  unstamped local builds); `/api/health` reports the same.
* The tailer is the single source of truth for message content; extensions
  only carry lifecycle events and prompt injection, so a lost extension
  connection can never corrupt the DB.
* `piduxd token` prints the token without starting the server.
