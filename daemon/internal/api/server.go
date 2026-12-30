package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jbutlerdev/pidux/daemon/internal/tts"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jbutlerdev/pidux/daemon/internal/changes"
	"github.com/jbutlerdev/pidux/daemon/internal/components"
	"github.com/jbutlerdev/pidux/daemon/internal/config"
	"github.com/jbutlerdev/pidux/daemon/internal/cron"
	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"github.com/jbutlerdev/pidux/daemon/internal/goals"
	"github.com/jbutlerdev/pidux/daemon/internal/hosted"
	"github.com/jbutlerdev/pidux/daemon/internal/subagents"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
	"github.com/jbutlerdev/pidux/daemon/internal/ingest"
	"github.com/jbutlerdev/pidux/daemon/internal/lsp"
	"github.com/jbutlerdev/pidux/daemon/internal/namegen"
	"github.com/jbutlerdev/pidux/daemon/internal/presence"
	"github.com/jbutlerdev/pidux/daemon/internal/tail"
)

type Server struct {
	cfg    *config.Config
	db     *db.DB
	hub    *hub.Hub
	tails  *tail.Manager
	hosted *hosted.Manager
	web    fs.FS
	nameg  *namegen.Generator
	cron   *cron.Store

	extUpgrader websocket.Upgrader

	// prompt double-submit guard: session id -> last accepted prompt
	promptMu    sync.Mutex
	lastPrompts map[string]promptStamp

	// discovered-commands cache (get_commands is a live RPC round-trip)
	cmdMu    sync.Mutex
	cmdCache map[string]cmdCacheEntry

	// latest published UI component trees per session (feature: generic
	// extension components). Daemon-rendered cron list also lives here.
	comps *components.Store

	// per-session goal checklists (rendered as the pidux:goal component)
	goals *goals.Store

	// proposed_changes queue for involved mode (protocol-v2 §4)
	changes *changes.Store

	// Remote language-server pool and the presence table (protocol-v2 §2/§3).
	// Daemon-scoped but NOT package-level, as they were first written: with
	// two Servers in one process (the integration harness boots two daemons)
	// a shared pool means one Server.Close() killed the other's language
	// servers, and a shared presence hook meant the last daemon registered
	// received the others' agent activity.
	lspP     *lsp.Pool
	presence *presence.Manager

	// ttsS is the server-side speech engine (config, cache, prefetch worker).
	ttsS *tts.Service

	// subagents is the pidux_subagent model mapping (Settings → Subagents).
	subagents *subagents.Service

	// Remote terminals (requirements A7): the daemon owns the ptys so a window on a `pidux://`
	// folder gets that machine's shell, and the reaper gives back the ones nobody came back for.
	terminals *terminalManager
}

type promptStamp struct {
	text string
	at   time.Time
}

type cmdCacheEntry struct {
	data json.RawMessage
	at   time.Time
}

const commandsCacheTTL = 20 * time.Second

// builtinCommands mirrors the subset of pi's built-in TUI commands that have
// a dedicated RPC command (see hosted.RunBuiltin). They are appended to the
// discovered-commands list so clients can render every flavor of slash
// command as one first-class palette.
var builtinCommands = []map[string]any{
	{"name": "compact", "description": "Compact the context (optional custom instructions)", "source": "builtin"},
	{"name": "model", "description": "Switch model — /model provider/model", "source": "builtin"},
	{"name": "thinking", "description": "Set thinking level — off|minimal|low|medium|high|xhigh|max", "source": "builtin"},
	{"name": "clone", "description": "Duplicate the session at the current position", "source": "builtin"},
	{"name": "session", "description": "Show token usage and cost statistics", "source": "builtin"},
}

func isBuiltinCommand(name string) bool {
	for _, b := range builtinCommands {
		if b["name"] == name {
			return true
		}
	}
	return false
}

func New(cfg *config.Config, d *db.DB, h *hub.Hub, t *tail.Manager, hm *hosted.Manager, ng *namegen.Generator, cs *cron.Store, web fs.FS) *Server {
	srv := &Server{cfg: cfg, db: d, hub: h, tails: t, hosted: hm, nameg: ng, cron: cs, web: web,
		comps:       components.NewStore(),
		goals:       goals.NewStore(d),
		changes:     changes.NewStore(d),
		lspP:        lsp.NewPool(),
		presence:    presence.NewManager(d, h),
		extUpgrader: websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }},
		lastPrompts: map[string]promptStamp{}, cmdCache: map[string]cmdCacheEntry{}}
	// TTS lives here so every device gets the same voice, the same cache and
	// the same settings (Settings → Voice edits the SERVER config now). The
	// data dir is derived from the db path — both live under
	// ~/.local/share/pidux by default.
	dataDir := filepath.Dir(cfg.DBPath)
	srv.ttsS = tts.New(filepath.Join(dataDir, "tts.json"), filepath.Join(dataDir, "tts-cache"))
	// The subagent model mapping lives next to the TTS config, so a mapping
	// edited from the phone reaches every pi process dispatching children.
	srv.subagents = subagents.New(filepath.Join(dataDir, "subagents.json"))
	// Hosted turns: warm the audio cache when the agent settles.
	hm.OnTurnSettled = srv.ttsPrefetchLast
	// The agent is told what the language server already knows about the session's project, so it
	// does not rediscover a missing semicolon by running the build (requirements I6). Left unset,
	// prompts go out exactly as they always did — which is what happened until this line existed:
	// the fold had its tests and the product never called it.
	hm.SetDiagnosticsSource(srv.lspP)

	srv.terminals = newTerminalManager()
	srv.startTerminalReaper()
	return srv
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		// unauthenticated + carries `running` so piduxd-deploy can drain
		// hosted turns before restarting without needing the token
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "clients": s.hub.ClientCount(), "running": s.hosted.RunningCount(), "version": config.Version, "commit": config.Commit, "build_date": config.BuildDate})
	})
	mux.Handle("GET /api/update/status", s.auth(s.handleUpdateStatus))
	mux.Handle("POST /api/update/apply", s.auth(s.handleUpdateApply))
	mux.Handle("GET /api/update/ide", s.auth(s.handleUpdateIDE))

	mux.Handle("GET /api/sessions", s.auth(s.handleListSessions))
	mux.Handle("POST /api/sessions", s.auth(s.handleCreateSession))
	mux.Handle("GET /api/sessions/{id}", s.auth(s.handleGetSession))
	mux.Handle("DELETE /api/sessions/{id}", s.auth(s.handleDeleteSession))
	mux.Handle("GET /api/sessions/{id}/messages", s.auth(s.handleMessages))
	mux.Handle("GET /api/attachments/{session}/{name}", s.auth(s.handleAttachment))
	mux.Handle("POST /api/sessions/{id}/prompt", s.auth(s.handlePrompt))
	mux.Handle("GET /api/sessions/{id}/commands", s.auth(s.handleCommands))
	mux.Handle("GET /api/sessions/{id}/stats", s.auth(s.handleSessionStats))
	mux.Handle("GET /api/sessions/{id}/models", s.auth(s.handleSessionModels))
	mux.Handle("POST /api/sessions/{id}/model", s.auth(s.handleSetModel))
	mux.Handle("POST /api/sessions/{id}/ui", s.auth(s.handleUIResponse))
	mux.Handle("POST /api/sessions/{id}/abort", s.auth(s.handleAbort))
	mux.Handle("POST /api/sessions/{id}/convert", s.auth(s.handleConvert))
	mux.Handle("GET /api/sessions/{id}/cron", s.auth(s.handleCronList))
	mux.Handle("POST /api/sessions/{id}/cron", s.auth(s.handleCronCreate))
	mux.Handle("GET /api/sessions/{id}/file", s.auth(s.handleFileRead))
	mux.Handle("GET /api/sessions/{id}/files", s.auth(s.handleFileList))
	mux.Handle("POST /api/sessions/{id}/file", s.auth(s.handleFileWrite))
	mux.Handle("GET /api/cron/jobs", s.auth(s.handleCronListAll))
	mux.Handle("POST /api/cron/jobs/{id}/run", s.auth(s.handleCronRun))
	mux.Handle("POST /api/tts/rewrite", s.auth(s.handleTtsRewrite))
	mux.Handle("GET /api/tts/config", s.auth(s.handleTtsConfigGet))
	mux.Handle("PUT /api/tts/config", s.auth(s.handleTtsConfigPut))
	mux.Handle("GET /api/subagents/config", s.auth(s.handleSubagentsConfigGet))
	mux.Handle("PUT /api/subagents/config", s.auth(s.handleSubagentsConfigPut))
	mux.Handle("POST /api/tts/speak", s.auth(s.handleTtsSpeak))
	mux.Handle("POST /api/cron/jobs/{id}/enable", s.auth(s.handleCronEnable))
	mux.Handle("DELETE /api/cron/jobs/{id}", s.auth(s.handleCronDelete))
	mux.Handle("GET /api/cron/jobs/{id}/runs", s.auth(s.handleCronRuns))
	mux.Handle("GET /api/sessions/{id}/components", s.auth(s.handleComponents))
	// A `session_ui` frame only reaches whoever is connected when it is sent; this is the
	// record behind it, so a window that arrives later can still show what the agent is
	// waiting on. See internal/api/routes_dialogs.go.
	mux.Handle("GET /api/sessions/{id}/dialogs", s.auth(s.handleSessionDialogs))
	mux.Handle("POST /api/sessions/{id}/component_action", s.auth(s.handleComponentAction))
	mux.Handle("POST /api/sessions/{id}/component", s.auth(s.handleComponentPublish))
	mux.Handle("POST /api/sessions/{id}/component_remove", s.auth(s.handleComponentRemove))
	mux.Handle("GET /api/sessions/{id}/goals", s.auth(s.handleGoals))
	mux.Handle("POST /api/sessions/{id}/goals", s.auth(s.handleGoalAdd))
	mux.Handle("POST /api/sessions/{id}/goals/toggle", s.auth(s.handleGoalToggle))
	mux.Handle("POST /api/sessions/{id}/goals/remove", s.auth(s.handleGoalRemove))
	mux.Handle("POST /api/sessions/{id}/goals/clear", s.auth(s.handleGoalClear))
	mux.Handle("POST /api/sessions/{id}/name", s.auth(s.handleName))
	mux.Handle("POST /api/sessions/{id}/archive", s.auth(s.handleArchive))
	mux.Handle("POST /api/sessions/archive", s.auth(s.handleBulkArchive))
	mux.Handle("POST /api/dirs", s.auth(s.handleMkdir))
	mux.Handle("GET /api/fs/dirs", s.auth(s.handleListDirs))
	mux.Handle("POST /api/v1/app-crash", s.auth(s.handleAppCrash))

	// protocol-v2 surfaces (docs/protocol-v2.md). Each lives in its own
	// routes_*.go with its own tests; server.go is the only place they meet.
	s.registerFSRoutes(mux)
	s.registerTerminalRoutes(mux)
	s.registerLSPRoutes(mux)
	s.registerPresenceRoutes(mux)
	s.registerChangeRoutes(mux)
	s.registerBulkHydrateRoutes(mux)

	mux.Handle("GET /ws", s.authWS(s.hub.AddClient))
	mux.Handle("GET /ext/ws", s.authWS(s.handleExtWS))

	// static webui
	mux.Handle("GET /", http.FileServerFS(s.web))

	return logMiddleware(mux)
}

// --- auth ---

func (s *Server) token(r *http.Request) bool {
	tok := r.Header.Get("Authorization")
	if strings.HasPrefix(tok, "Bearer ") {
		tok = tok[7:]
	} else {
		tok = r.URL.Query().Get("token")
	}
	return tok == s.cfg.Token
}

func (s *Server) auth(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.token(r) {
			writeErr(w, http.StatusUnauthorized, "bad token")
			return
		}
		h(w, r)
	})
}

func (s *Server) authWS(h http.HandlerFunc) http.Handler {
	// Why /ws and /ext/ws still accept ?token= while the terminal io socket does not: these two are
	// dialed by packaged apps already in the field — the shipped hubManager (`/ws?token=…`), the
	// webui, the Android app — whose builds the daemon cannot reach, and no ticket endpoint exists
	// for them to migrate to. Cutting them over here would silently break working clients. The io
	// socket was cut because it has exactly one client, in this repo, migrating in the same release
	// train. Upgrading /ws means shipping a ticket route plus updated clients FIRST, then deleting
	// the query fallback from s.token here — not before.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.token(r) {
			writeErr(w, http.StatusUnauthorized, "bad token")
			return
		}
		h(w, r)
	})
}

// --- session handlers ---

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	var archived *bool
	if v := r.URL.Query().Get("archived"); v == "1" || v == "true" {
		t := true
		archived = &t
	}
	list, err := s.db.ListSessions(archived)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if list == nil {
		list = []db.Session{}
	}
	writeJSON(w, 200, list)
}

func (s *Server) handleArchive(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Archived *bool `json:"archived"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Archived == nil {
		writeErr(w, 400, "archived (bool) required")
		return
	}
	sess, _ := s.db.GetSession(id)
	if sess == nil {
		writeErr(w, 404, "session not found")
		return
	}
	if *req.Archived && s.hosted.IsHosted(id) {
		_ = s.hosted.Stop(id) // an archived conversation shouldn't keep an agent running
	}
	if err := s.db.SetArchived(id, *req.Archived); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	updated, _ := s.db.GetSession(id)
	s.hub.Broadcast(hub.NewEvent("session", id, updated))
	writeJSON(w, 200, updated)
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	sess, err := s.db.GetSession(r.PathValue("id"))
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if sess == nil {
		writeErr(w, 404, "not found")
		return
	}
	writeJSON(w, 200, sess)
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Cwd      string `json:"cwd"`
		Name     string `json:"name"`
		Model    string `json:"model"`
		Provider string `json:"provider"`
		Prompt   string `json:"prompt"`
		// protocol-v2 §4: the review tier is chosen at creation, not afterwards.
		// "" means the defaults (auto + virtual).
		ExecutionMode    string `json:"execution_mode"`
		InvolvedStrategy string `json:"involved_strategy"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "bad json: "+err.Error())
		return
	}
	// Both guards run before anything is launched: a rejected request must not have
	// spawned a process, and its answer must be 400 rather than the 500 that every
	// error below this line used to produce.
	if err := validateExecution(req.ExecutionMode, req.InvolvedStrategy); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	cwd, err := resolveSessionCwd(req.Cwd)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	id, err := s.hosted.Start(cwd, req.Name, req.Model, req.Provider, req.Prompt, req.ExecutionMode, req.InvolvedStrategy)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	// The id the caller gets back is how it addresses the session in every later
	// request, so an answer that carries no id is worse than an error: the child is
	// running, the pane lists the row, and every call the client makes afterwards —
	// prompt, messages, /ui — goes to "" and is told "not found", with nothing to
	// indicate that the create response is where it went wrong. Say it here instead.
	sess, err := s.db.GetSession(id)
	if err != nil || sess == nil || sess.ID == "" {
		s.hosted.Stop(id)
		writeErr(w, http.StatusInternalServerError, fmt.Sprintf("session %s started but could not be read back: %v", id, err))
		return
	}
	writeJSON(w, 201, sess)
}

func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	purge := r.URL.Query().Get("purge") == "true"
	if s.hosted.IsHosted(id) {
		_ = s.hosted.Stop(id)
	}
	// An involved+worktree session's tree is disposable and belongs to the
	// session: deleting the row must take it with it, not wait for the next
	// daemon start's prune sweep.
	s.hosted.RemoveWorktree(id)
	s.tails.Unwatch(id)
	s.comps.DropSession(id)
	if purge {
		// scheduled jobs and goals are per-session operational state — they
		// go with the session (runs included; delete explicitly rather than
		// relying on the FK pragma).
		s.db.Exec(`DELETE FROM cron_runs WHERE job_id IN (SELECT id FROM cron_jobs WHERE session_id=?)`, id)
		s.db.Exec(`DELETE FROM cron_jobs WHERE session_id=?`, id)
		s.db.Exec(`DELETE FROM goals WHERE session_id=?`, id)
		// Best-effort: image blobs go with the session they belong to.
		if sid := ingest.SanitizeComponent(id); sid != "" && s.cfg.AttachmentsDir != "" {
			_ = os.RemoveAll(filepath.Join(s.cfg.AttachmentsDir, sid))
		}
		if err := s.db.DeleteSession(id); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
	} else {
		s.db.SetSessionStatus(id, "closed")
	}
	s.hub.Broadcast(hub.NewEvent("status", id, map[string]string{"status": "closed"}))
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	msgs, err := s.db.ListMessages(r.PathValue("id"), limit, before, after)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if msgs == nil {
		msgs = []db.Message{}
	}
	writeJSON(w, 200, msgs)
}

func (s *Server) handlePrompt(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Text      string                `json:"text"`
		DeliverAs string                `json:"deliverAs"` // "", "steer", "followUp"
		Images    []hosted.ImageContent `json:"images"`
		Files     []promptFile          `json:"files"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil ||
		(strings.TrimSpace(req.Text) == "" && len(req.Images) == 0 && len(req.Files) == 0) {
		writeErr(w, 400, "text required (unless attachments are provided)")
		return
	}
	if err := validateImages(req.Images); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	// swallow accidental double-submits (double click / client retry)
	if req.DeliverAs == "" && s.duplicatePrompt(id, req.Text) {
		writeJSON(w, 200, map[string]any{"ok": true, "duplicate": true})
		return
	}
	sess, _ := s.db.GetSession(id)
	if sess == nil {
		writeErr(w, 404, "session not found")
		return
	}

	// Built-in slash commands (/compact, /model, /thinking, /clone, /session)
	// do not execute via RPC prompt or sendUserMessage — the daemon
	// translates them: hosted into dedicated RPC commands, attached into
	// explicit extension actions. Discovered pi commands (extension/
	// template/skill) with a colliding name always win, so this only fires
	// for names pi itself does not know.
	if req.DeliverAs == "" {
		if name, args, ok := parseSlashCommand(req.Text); ok && isBuiltinCommand(name) && !s.hasDiscoveredNamed(id, name) {
			switch {
			case s.hosted.IsHosted(id):
				resp, err := s.hosted.RunBuiltin(id, name, args)
				if err != nil {
					writeErr(w, 502, err.Error())
					return
				}
				s.hub.Broadcast(hub.NewEvent("user_prompt", id, map[string]string{
					"text": req.Text, "source": "remote", "command": "builtin"}))
				writeJSON(w, 200, map[string]any{"ok": true, "command": "builtin", "data": resp.Data})
				return
			case s.hub.HasExt(id):
				// compaction is an LLM call and may take minutes: it must
				// not hold the HTTP request (gateway 504s) — dispatch it and
				// do the status bookkeeping from a watcher goroutine.
				if name == "compact" {
					reqID := "builtin-" + hosted.NewUUID()
					s.hub.Broadcast(hub.NewEvent("status", id, map[string]string{"status": "running"}))
					go func() {
						if _, err := s.hub.RequestExt(id, reqID, map[string]any{
							"type": "run_builtin", "req_id": reqID, "session_id": id,
							"name": name, "args": args}, 10*time.Minute); err != nil {
							log.Printf("attached %s: /compact dispatch failed: %v", id, err)
						}
						s.hub.Broadcast(hub.NewEvent("status", id, map[string]string{"status": "idle"}))
						s.hub.Broadcast(hub.NewEvent("agent_settled", id, nil))
						go s.ttsPrefetchLast(id) // the compacted turn is a real reply too
					}()
					s.hub.Broadcast(hub.NewEvent("user_prompt", id, map[string]string{
						"text": req.Text, "source": "remote", "command": "builtin"}))
					writeJSON(w, 200, map[string]any{"ok": true, "command": "builtin",
						"data": json.RawMessage(`{"disposition":"started"}`)})
					return
				}
				reqID := "builtin-" + hosted.NewUUID()
				payload, err := s.hub.RequestExt(id, reqID, map[string]any{
					"type": "run_builtin", "req_id": reqID, "session_id": id,
					"name": name, "args": args}, 5*time.Minute)
				if err != nil {
					writeErr(w, 502, err.Error())
					return
				}
				var out struct {
					Error string `json:"error"`
				}
				if len(payload) > 0 {
					_ = json.Unmarshal(payload, &out)
				}
				if out.Error != "" {
					writeErr(w, 502, out.Error)
					return
				}
				if name == "model" || name == "thinking" {
					s.hub.Broadcast(hub.NewEvent("agent_settled", id, nil))
				}
				s.hub.Broadcast(hub.NewEvent("user_prompt", id, map[string]string{
					"text": req.Text, "source": "remote", "command": "builtin"}))
				data := json.RawMessage(payload)
				if len(data) == 0 {
					data = json.RawMessage("null")
				}
				writeJSON(w, 200, map[string]any{"ok": true, "command": "builtin", "data": data})
				return
			}
		}
	}

	disposition := ""
	// Materialize file attachments in the session's working directory before
	// dispatch — hosted and attached alike (the daemon shares the host with
	// both), and the agent reads them with its own tools. The appended
	// marker line travels with the message so the transcript shows what the
	// agent was told; clients render it as attachment chips.
	if len(req.Files) > 0 {
		if sess == nil {
			writeErr(w, 404, "session not found")
			return
		}
		marker, err := materializeFiles(sess.Cwd, req.Files)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		req.Text = strings.TrimSpace(req.Text) + "\n\n" + marker
	}
	disposition, code, err := s.deliverPrompt(id, sess, req.Text, req.DeliverAs, "remote", req.Images)
	if err != nil {
		writeErr(w, code, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "disposition": disposition})
}

// deliverPrompt routes a plain (non-builtin) prompt to a session by mode —
// hosted (live child), attached (extension WS), or dead-hosted (resume then
// prompt) — and broadcasts the user_prompt event. It is the single fire
// path shared by the HTTP prompt route and the cron scheduler, so a
// scheduled check-in is indistinguishable from a user message. source tags
// the event ("remote", "cron", …). Returns disposition and an http status
// code so the HTTP layer surfaces the right error.
func (s *Server) deliverPrompt(id string, sess *db.Session, text, deliverAs, source string,
	images []hosted.ImageContent) (disposition string, httpStatus int, err error) {
	switch {
	case s.hosted.IsHosted(id):
		resp, err := s.hosted.Prompt(id, text, deliverAs, images...)
		if err != nil {
			return "", 502, err
		}
		disposition = hosted.Disposition(resp)
	case s.hub.HasExt(id):
		cmd := map[string]any{"type": "prompt", "text": text}
		if deliverAs != "" {
			cmd["deliverAs"] = deliverAs
		}
		if len(images) > 0 {
			cmd["images"] = images
		}
		if err := s.hub.SendToExt(id, cmd); err != nil {
			return "", 502, err
		}
		s.db.SetSessionStatus(id, "running")
		s.hub.Broadcast(hub.NewEvent("status", id, map[string]string{"status": "running"}))
	default:
		// A hosted session whose child died (daemon restart, crash, stray
		// pkill) comes back on the next prompt: pi reloads the persisted
		// session jsonl when re-spawned with the same --session-id, so the
		// conversation continues where it left off.
		if sess == nil || sess.Mode != "hosted" {
			return "", 409, errors.New("session is not live (no hosted process or attached pi extension)")
		}
		if err := s.hosted.Resume(id); err != nil {
			return "", 409, errors.New("resume failed: " + err.Error())
		}
		if err := s.hosted.WaitReady(id, 20*time.Second); err != nil {
			return "", 502, err
		}
		if _, err := s.hosted.Prompt(id, text, deliverAs, images...); err != nil {
			return "", 502, err
		}
	}
	evData := map[string]string{"text": text, "source": source}
	if disposition != "" {
		evData["disposition"] = disposition
	}
	s.hub.Broadcast(hub.NewEvent("user_prompt", id, evData))
	return disposition, 0, nil
}

// FirePrompt implements cron.Firer — the scheduler injects a due job's
// prompt through the exact path a remote prompt takes. followUp delivery so
// a fire landing on a busy (not idle) session queues rather than errors.
func (s *Server) FirePrompt(ctx context.Context, sessionID, prompt string) (string, error) {
	sess, _ := s.db.GetSession(sessionID)
	disp, _, err := s.deliverPrompt(sessionID, sess, prompt, "followUp", "cron", nil)
	if ctx.Err() != nil {
		return disp, ctx.Err()
	}
	return disp, err
}

// CronStatus is the scheduler's skip-if-running probe.
func (s *Server) CronStatus(sessionID string) string {
	sess, _ := s.db.GetSession(sessionID)
	if sess == nil {
		return "closed"
	}
	return sess.Status
}

// promptFile is a base64 file attachment on a prompt (arbitrary files,
// distinct from inline vision images).
type promptFile struct {
	Name string `json:"name"`
	Data string `json:"data"` // base64
}

// sanitizeFileName keeps uploads boring: a bare basename from a safe
// alphabet, no dotfiles, no traversal, no commas (the marker line the
// clients parse is comma-separated).
func sanitizeFileName(n string) string {
	n = strings.TrimSpace(filepath.Base(strings.ReplaceAll(n, "\\", "/")))
	if n == "" || n == "." || n == ".." || len(n) > 128 {
		return ""
	}
	if strings.HasPrefix(n, ".") || strings.Contains(n, "..") {
		return ""
	}
	for i := 0; i < len(n); i++ {
		c := n[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '.' || c == '-' || c == '_' || c == ' ') {
			return ""
		}
	}
	return n
}

// materializeFiles writes prompt attachments into cwd (collision-safe —
// never clobbers repo files) and returns the marker line to append to the
// prompt. Names in the marker are the names actually written.
func materializeFiles(cwd string, files []promptFile) (string, error) {
	if len(files) > 8 {
		return "", fmt.Errorf("too many files (max 8)")
	}
	if strings.TrimSpace(cwd) == "" {
		return "", fmt.Errorf("session has no working directory to receive files")
	}
	if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
		return "", fmt.Errorf("working directory unavailable: %s", cwd)
	}
	var names []string
	for _, f := range files {
		name := sanitizeFileName(f.Name)
		if name == "" {
			return "", fmt.Errorf("invalid attachment name %q", f.Name)
		}
		raw, err := base64.StdEncoding.DecodeString(f.Data)
		if err != nil {
			return "", fmt.Errorf("attachment %s: not valid base64", name)
		}
		if len(raw) > 20<<20 {
			return "", fmt.Errorf("attachment %s too large (max 20 MB)", name)
		}
		target := filepath.Join(cwd, name)
		if _, err := os.Stat(target); err == nil {
			ext := filepath.Ext(name)
			base := strings.TrimSuffix(name, ext)
			for i := 1; ; i++ {
				target = filepath.Join(cwd, fmt.Sprintf("%s-%d%s", base, i, ext))
				if _, err := os.Stat(target); err != nil {
					break
				}
			}
		}
		if err := os.WriteFile(target, raw, 0o600); err != nil {
			return "", fmt.Errorf("write %s: %w", name, err)
		}
		names = append(names, filepath.Base(target))
	}
	return "[pidux attachments]: " + strings.Join(names, ", ") +
		" \u2014 saved in the working directory; read them with your tools.", nil
}

// validateImages guards the prompt image surface: a small whitelist of
// types, a per-image and per-request size budget (base64 is ~4/3 of the
// bytes), and a real base64 decode so junk is rejected before it ever
// reaches pi. Prompts without images are untouched.
func validateImages(imgs []hosted.ImageContent) error {
	if len(imgs) == 0 {
		return nil
	}
	if len(imgs) > 8 {
		return fmt.Errorf("too many images (max 8)")
	}
	const maxB64 = (8 << 20) * 4 / 3 // ~8 MB per image
	total := 0
	for _, im := range imgs {
		if im.Type != "" && im.Type != "image" {
			return fmt.Errorf("image block type must be \"image\"")
		}
		switch im.MimeType {
		case "image/png", "image/jpeg", "image/gif", "image/webp":
		default:
			return fmt.Errorf("unsupported image mimeType %q (png/jpeg/gif/webp)", im.MimeType)
		}
		if im.Data == "" {
			return fmt.Errorf("image block has no data")
		}
		if len(im.Data) > maxB64 {
			return fmt.Errorf("image too large (max 8 MB)")
		}
		if _, err := base64.StdEncoding.DecodeString(im.Data); err != nil {
			return fmt.Errorf("image data is not valid base64")
		}
		total += len(im.Data)
	}
	if total > (24<<20)*4/3 {
		return fmt.Errorf("images too large in total (max 24 MB)")
	}
	return nil
}

// handleAttachment serves extracted image blobs. Names are content
// addressed (sha256 prefix), so responses are immutable and cacheable;
// path components are whitelist-validated and re-checked for containment.
func (s *Server) handleAttachment(w http.ResponseWriter, r *http.Request) {
	sid := ingest.SanitizeComponent(r.PathValue("session"))
	name := ingest.SanitizeComponent(r.PathValue("name"))
	if sid == "" || name == "" || !strings.Contains(name, ".") || s.cfg.AttachmentsDir == "" {
		writeErr(w, 400, "bad attachment path")
		return
	}
	p := filepath.Join(s.cfg.AttachmentsDir, sid, name)
	if !strings.HasPrefix(p, filepath.Clean(s.cfg.AttachmentsDir)+string(os.PathSeparator)) {
		writeErr(w, 400, "bad attachment path")
		return
	}
	f, err := os.Open(p)
	if err != nil {
		writeErr(w, 404, "attachment not found")
		return
	}
	defer f.Close()
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png":
		w.Header().Set("Content-Type", "image/png")
	case ".jpg", ".jpeg":
		w.Header().Set("Content-Type", "image/jpeg")
	case ".gif":
		w.Header().Set("Content-Type", "image/gif")
	case ".webp":
		w.Header().Set("Content-Type", "image/webp")
	default:
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	w.Header().Set("Cache-Control", "private, max-age=604800, immutable")
	_, _ = io.Copy(w, f)
}

// parseSlashCommand splits "/name rest" into ("name", "rest", true).
func parseSlashCommand(text string) (name, args string, ok bool) {
	t := strings.TrimSpace(text)
	if !strings.HasPrefix(t, "/") {
		return "", "", false
	}
	name, args, _ = strings.Cut(strings.TrimPrefix(t, "/"), " ")
	name = strings.ToLower(strings.TrimSpace(name))
	return name, strings.TrimSpace(args), name != ""
}

// discoveredCommands returns the session's pi-discovered slash commands
// (extension commands, prompt templates, skills) as a JSON array, cached for
// commandsCacheTTL. Hosted sessions answer via the get_commands RPC; attached
// sessions via pi.getCommands() over the extension websocket.
func (s *Server) discoveredCommands(id string, force bool) (json.RawMessage, error) {
	if !force {
		s.cmdMu.Lock()
		e, ok := s.cmdCache[id]
		s.cmdMu.Unlock()
		if ok && time.Since(e.at) < commandsCacheTTL {
			return e.data, nil
		}
	}
	var data json.RawMessage
	switch {
	case s.hosted.IsHosted(id):
		raw, err := s.hosted.GetCommands(id)
		if err != nil {
			return nil, err
		}
		var d struct {
			Commands json.RawMessage `json:"commands"`
		}
		if json.Unmarshal(raw, &d) != nil {
			return nil, fmt.Errorf("bad get_commands payload")
		}
		data = d.Commands
	case s.hub.HasExt(id):
		reqID := "cmds-" + hosted.NewUUID()
		payload, err := s.hub.RequestExt(id, reqID, map[string]any{
			"type": "get_commands", "req_id": reqID, "session_id": id}, 10*time.Second)
		if err != nil {
			return nil, err
		}
		data = payload // the extension's "commands" field, already a JSON array
	default:
		return nil, fmt.Errorf("session is not live (no hosted process or attached pi extension)")
	}
	if len(data) == 0 {
		data = json.RawMessage("[]")
	}
	s.cmdMu.Lock()
	s.cmdCache[id] = cmdCacheEntry{data: data, at: time.Now()}
	s.cmdMu.Unlock()
	return data, nil
}

// hasDiscoveredNamed reports whether pi itself knows a command under this
// exact name (so discovered commands shadow the daemon-synthesized builtins).
func (s *Server) hasDiscoveredNamed(id, name string) bool {
	data, err := s.discoveredCommands(id, false)
	if err != nil {
		return false
	}
	var cmds []struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(data, &cmds) != nil {
		return false
	}
	for _, c := range cmds {
		if strings.EqualFold(c.Name, name) {
			return true
		}
	}
	return false
}

// handleCommands lists every slash command available in the session:
// pi's discovered commands (extensions, prompt templates, skills) plus, for
// hosted sessions, the daemon-mapped built-ins.
func (s *Server) handleCommands(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	data, err := s.discoveredCommands(id, r.URL.Query().Get("refresh") == "1")
	if err != nil {
		writeErr(w, 502, err.Error())
		return
	}
	var list []json.RawMessage
	_ = json.Unmarshal(data, &list)
	if list == nil {
		list = []json.RawMessage{}
	}
	// hosted gets every mapped built-in; attached gets what the extension
	// can actually drive (clone/fork are TUI-only there)
	if s.hosted.IsHosted(id) {
		for _, b := range builtinCommands {
			if bj, err := json.Marshal(b); err == nil {
				list = append(list, bj)
			}
		}
	} else if s.hub.HasExt(id) {
		for _, b := range builtinCommands {
			if b["name"] == "clone" {
				continue
			}
			if bj, err := json.Marshal(b); err == nil {
				list = append(list, bj)
			}
		}
	}
	writeJSON(w, 200, map[string]any{"commands": list})
}

// handleSessionStats returns pi's context-window usage for the session
// (contextUsage: {tokens, contextWindow, percent}) plus, for hosted
// sessions, whole-session token/cost totals. Hosted sessions answer via the
// get_session_stats RPC; attached sessions via ctx.getContextUsage() over
// the extension websocket.
func (s *Server) handleSessionStats(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	switch {
	case s.hosted.IsHosted(id):
		raw, err := s.hosted.SessionStats(id)
		if err != nil {
			writeErr(w, 502, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		w.Write(raw)
	case s.hub.HasExt(id):
		reqID := "stats-" + hosted.NewUUID()
		payload, err := s.hub.RequestExt(id, reqID, map[string]any{
			"type": "get_stats", "req_id": reqID, "session_id": id}, 10*time.Second)
		if err != nil {
			writeErr(w, 502, err.Error())
			return
		}
		if len(payload) == 0 {
			payload = json.RawMessage("null")
		}
		writeJSON(w, 200, map[string]any{"contextUsage": payload})
	default:
		writeErr(w, 409, "session is not live (no hosted process or attached pi extension)")
	}
}

// handleSessionModels lists the models pi has configured for this session
// (full catalogue + the session's scoped/enabled set + current model).
// Hosted sessions answer via the get_available_models RPC; attached
// sessions via ctx.modelRegistry over the extension websocket.
func (s *Server) handleSessionModels(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	switch {
	case s.hosted.IsHosted(id):
		raw, err := s.hosted.GetModels(id)
		if err != nil {
			writeErr(w, 502, err.Error())
			return
		}
		// get_available_models returns the whole catalogue; the TUI /model
		// picker scopes it with settings.json enabledModels — hand clients
		// the same patterns so both pickers mirror each other.
		var obj struct {
			Models json.RawMessage `json:"models"`
		}
		if json.Unmarshal(raw, &obj) == nil && len(obj.Models) > 0 {
			resp := map[string]any{"models": obj.Models}
			if pats := enabledModelPatterns(); len(pats) > 0 {
				resp["scopedPatterns"] = pats
			}
			writeJSON(w, 200, resp)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		w.Write(raw)
	case s.hub.HasExt(id):
		reqID := "models-" + hosted.NewUUID()
		payload, err := s.hub.RequestExt(id, reqID, map[string]any{
			"type": "get_models", "req_id": reqID, "session_id": id}, 15*time.Second)
		if err != nil {
			writeErr(w, 502, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		if len(payload) == 0 {
			payload = json.RawMessage("{}")
		}
		w.Write(payload)
	default:
		writeErr(w, 409, "session is not live (no hosted process or attached pi extension)")
	}
}

// enabledModelPatterns mirrors pi's settings.json enabledModels (minimatch
// patterns against "provider/modelId" or a bare "modelId"). Read fresh so
// settings edits apply without a daemon restart.
func enabledModelPatterns() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(home, ".pi", "agent", "settings.json"))
	if err != nil {
		return nil
	}
	var s struct {
		EnabledModels []string `json:"enabledModels"`
	}
	if json.Unmarshal(b, &s) != nil {
		return nil
	}
	return s.EnabledModels
}

// handleSetModel switches the session's model. Body: {"provider": "…",
// "modelId": "…"}. pi remains the source of truth: unknown models and
// missing provider auth come back as errors from pi itself.
func (s *Server) handleSetModel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Provider string `json:"provider"`
		ModelID  string `json:"modelId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ModelID == "" {
		writeErr(w, 400, "modelId is required")
		return
	}
	switch {
	case s.hosted.IsHosted(id):
		resp, err := s.hosted.SetModel(id, req.Provider, req.ModelID)
		if err != nil {
			writeErr(w, 502, err.Error())
			return
		}
		writeJSON(w, 200, resp.Data)
	case s.hub.HasExt(id):
		reqID := "setmodel-" + hosted.NewUUID()
		payload, err := s.hub.RequestExt(id, reqID, map[string]any{
			"type": "set_model", "req_id": reqID, "session_id": id,
			"provider": req.Provider, "modelId": req.ModelID}, 15*time.Second)
		if err != nil {
			writeErr(w, 502, err.Error())
			return
		}
		var out struct {
			Error string          `json:"error"`
			Model json.RawMessage `json:"model"`
		}
		if len(payload) > 0 {
			_ = json.Unmarshal(payload, &out)
		}
		if out.Error != "" {
			writeErr(w, 502, out.Error)
			return
		}
		// keep the row in sync even if the extension's model_select event
		// raced ahead; broadcast so clients refresh
		full := req.ModelID
		if req.Provider != "" {
			full = req.Provider + "/" + req.ModelID
		}
		s.db.SetSessionModel(id, full, req.Provider)
		ingest.BroadcastSession(s.db, s.hub, id)
		writeJSON(w, 200, map[string]any{"model": full})
	default:
		writeErr(w, 409, "session is not live (no hosted process or attached pi extension)")
	}
}

// handleUIResponse forwards a client's answer for a blocked ctx.ui dialog
// (select/confirm/input/editor) into the hosted RPC child's stdin.
func (s *Server) handleUIResponse(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body map[string]any
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeErr(w, 400, "bad json")
		return
	}
	if !s.hosted.IsHosted(id) {
		// attached sessions render ctx.ui dialogs natively in their TUI
		writeErr(w, 409, "session is not hosted (the TUI answers its own dialogs)")
		return
	}
	if err := s.hosted.UiResponse(id, body); err != nil {
		writeErr(w, 502, err.Error())
		return
	}
	// Any client (or the TUI, or another app window) may have answered;
	// tell everyone the blocked dialog is gone so needs-input badges clear.
	s.hub.Broadcast(hub.NewEvent("session_ui", id, map[string]any{"method": "ui_resolved"}))
	writeJSON(w, 200, map[string]any{"ok": true})
}

// convertTargetName maps an attached pi session file (conventionally
// "<ts>_<pi-uuid>.jsonl") to the name pi --session-id <id> looks for in the
// same directory: "<ts>_<id>.jsonl". Files that already follow the convention
// (defensive re-convert) are returned unchanged.
func convertTargetName(file, id string) string {
	base := filepath.Base(file)
	if base == id+".jsonl" || strings.HasSuffix(base, "_"+id+".jsonl") {
		return file
	}
	ts := time.Now().UTC().Format("2006-01-02T15-04-05-000Z")
	if i := strings.IndexByte(base, '_'); i > 0 {
		ts = base[:i] // keep the original creation stamp so ls order stays sane
	}
	return filepath.Join(filepath.Dir(file), ts+"_"+id+".jsonl")
}

// handleConvert takes over an attached (terminal-owned) session: it asks the
// user's pi TUI to exit, renames the session jsonl to this session's id, and
// relaunches the conversation as a hosted child the daemon owns. From then on
// the session survives terminal death and gets auto-resume, deploy drain,
// cron and goals like any hosted session. Only works when the attached pi
// runs on the daemon's own machine (the file and cwd must be local).
func (s *Server) handleConvert(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, _ := s.db.GetSession(id)
	if sess == nil {
		writeErr(w, 404, "session not found")
		return
	}
	if sess.Mode != "attached" {
		writeErr(w, 409, "only attached sessions can be converted")
		return
	}
	if sess.SessionFile == nil || *sess.SessionFile == "" {
		writeErr(w, 409, "daemon does not know this session's file yet — send it one message and retry")
		return
	}
	file := *sess.SessionFile
	if _, err := os.Stat(file); err != nil {
		writeErr(w, 410, "session file not on this host (pi attached from another machine?): "+file)
		return
	}

	// Take the file from the TUI's hands: graceful exit first, two writers
	// on one jsonl is corruption. The extension acks by dying; wait it out.
	if s.hub.HasExt(id) {
		if err := s.hub.SendToExt(id, map[string]any{"type": "exit"}); err != nil {
			writeErr(w, 502, "tell pi to exit: "+err.Error())
			return
		}
		deadline := time.Now().Add(5 * time.Second)
		for s.hub.HasExt(id) && time.Now().Before(deadline) {
			time.Sleep(150 * time.Millisecond)
		}
		if s.hub.HasExt(id) {
			writeErr(w, 502, "pi did not close within 5s — quit it in the terminal and retry")
			return
		}
	}

	target := convertTargetName(file, id)
	if target != file {
		if _, err := os.Stat(target); err == nil {
			writeErr(w, 409, "target session file already exists: "+target)
			return
		}
		if err := os.Rename(file, target); err != nil {
			writeErr(w, 500, "rename session file: "+err.Error())
			return
		}
	}
	s.tails.Unwatch(id) // the attached tail points at the old path

	hosted := *sess
	hosted.Mode = "hosted"
	hosted.SessionFile = &target
	hosted.Pid = nil // Resume re-stamps it
	if err := s.db.UpsertSession(&hosted); err != nil {
		writeErr(w, 500, "flip session row: "+err.Error())
		return
	}
	if err := s.hosted.Resume(id); err != nil {
		writeErr(w, 500, "hosted relaunch failed (conversation is saved in "+target+"): "+err.Error())
		return
	}
	log.Printf("converted attached %s to hosted (file %s)", id, target)
	ingest.BroadcastSession(s.db, s.hub, id)
	writeJSON(w, 200, map[string]any{"ok": true, "mode": "hosted", "session_file": target})
}

func (s *Server) handleAbort(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	switch {
	case s.hosted.IsHosted(id):
		if _, err := s.hosted.Abort(id); err != nil {
			writeErr(w, 502, err.Error())
			return
		}
	case s.hub.HasExt(id):
		if err := s.hub.SendToExt(id, map[string]any{"type": "abort"}); err != nil {
			writeErr(w, 502, err.Error())
			return
		}
		s.db.SetSessionStatus(id, "idle")
		s.hub.Broadcast(hub.NewEvent("status", id, map[string]string{"status": "idle"}))
	default:
		writeErr(w, 409, "session is not live")
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) duplicatePrompt(sessionID, text string) bool {
	s.promptMu.Lock()
	defer s.promptMu.Unlock()
	now := time.Now()
	last, ok := s.lastPrompts[sessionID]
	if ok && last.text == text && now.Sub(last.at) < 1500*time.Millisecond {
		return true
	}
	s.lastPrompts[sessionID] = promptStamp{text: text, at: now}
	return false
}

func (s *Server) handleBulkArchive(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs      []string `json:"ids"`
		Archived bool     `json:"archived"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.IDs) == 0 {
		writeErr(w, 400, "ids[] required")
		return
	}
	if len(req.IDs) > 2000 {
		writeErr(w, 400, "too many ids")
		return
	}
	done := 0
	for _, id := range req.IDs {
		sess, err := s.db.GetSession(id)
		if err != nil || sess == nil {
			continue
		}
		if req.Archived && s.hosted.IsHosted(id) {
			_ = s.hosted.Stop(id)
		}
		if err := s.db.SetArchived(id, req.Archived); err == nil {
			done++
			updated, _ := s.db.GetSession(id)
			s.hub.Broadcast(hub.NewEvent("session", id, updated))
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "count": done})
}

// --- naming ---

// propagateName pushes the new name into pi itself when the session is live.
func (s *Server) propagateName(id, name string) {
	if s.hosted.IsHosted(id) {
		_, _ = s.hosted.Command(id, map[string]any{"type": "set_session_name", "name": name}, 5*time.Second)
		return
	}
	if s.hub.HasExt(id) {
		_ = s.hub.SendToExt(id, map[string]any{"type": "set_name", "name": name})
	}
}

func (s *Server) applyName(id, name string) {
	_ = s.db.SetSessionName(id, name)
	s.propagateName(id, name)
	s.hub.Broadcast(hub.NewEvent("session", id, func() any {
		sess, _ := s.db.GetSession(id)
		return sess
	}()))
}

type nameRequest struct {
	Name     string `json:"name"`
	Generate bool   `json:"generate"`
}

func (s *Server) handleName(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req nameRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	sess, _ := s.db.GetSession(id)
	if sess == nil {
		writeErr(w, 404, "session not found")
		return
	}

	if name := strings.TrimSpace(req.Name); name != "" && !req.Generate {
		s.applyName(id, name)
		updated, _ := s.db.GetSession(id)
		writeJSON(w, 200, updated)
		return
	}

	// LLM-generated name
	if s.nameg == nil {
		writeErr(w, 501, "name generation not available")
		return
	}
	texts, _ := s.db.UserTexts(id, 3)
	if len(texts) == 0 {
		writeErr(w, 422, "no user messages to name")
		return
	}
	name, ok := s.nameg.Generate(r.Context(), "gen:"+id, sess.Cwd, texts)
	if !ok || name == "" {
		writeErr(w, 502, "name generation failed")
		return
	}
	s.applyName(id, name)
	updated, _ := s.db.GetSession(id)
	writeJSON(w, 200, updated)
}

// MaybeAutoName generates a name for live sessions still without one as
// soon as their first user message lands.
func (s *Server) MaybeAutoName(sessionID, role, mode string) {
	if role != "user" || s.nameg == nil {
		return
	}
	go func() {
		sess, err := s.db.GetSession(sessionID)
		if err != nil || sess == nil || (sess.Name != nil && *sess.Name != "") {
			return
		}
		if n, _ := s.db.CountRole(sessionID, "user"); n != 1 {
			return // only auto-name on the very first message
		}
		texts, _ := s.db.UserTexts(sessionID, 3)
		if len(texts) == 0 {
			return
		}
		name, ok := s.nameg.Generate(contextBackground(), "auto:"+sessionID, sess.Cwd, texts)
		if ok && name != "" {
			s.applyName(sessionID, name)
		}
	}()
}

func contextBackground() context.Context { return context.Background() }

// --- filesystem handlers ---

func expandPath(p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("path required")
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		p = filepath.Join(home, p[1:])
	}
	return filepath.Abs(p)
}

func (s *Server) handleMkdir(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "bad json")
		return
	}
	p, err := expandPath(req.Path)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := os.MkdirAll(p, 0o755); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 201, map[string]any{"path": p})
}

func (s *Server) handleListDirs(w http.ResponseWriter, r *http.Request) {
	p, err := expandPath(r.URL.Query().Get("path"))
	if err != nil {
		p, _ = os.UserHomeDir()
	}
	entries, err := os.ReadDir(p)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	type dir struct {
		Name string `json:"name"`
		Path string `json:"path"`
	}
	var dirs []dir
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		dirs = append(dirs, dir{Name: e.Name(), Path: filepath.Join(p, e.Name())})
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].Name < dirs[j].Name })
	writeJSON(w, 200, map[string]any{"path": p, "dirs": dirs})
}

// --- extension websocket ---

type extMsg struct {
	Type        string          `json:"type"`
	SessionID   string          `json:"session_id"`
	SessionFile string          `json:"session_file"`
	Cwd         string          `json:"cwd"`
	Name        string          `json:"name"`
	Model       string          `json:"model"`
	Provider    string          `json:"provider"`
	Pid         int             `json:"pid"`
	Status      string          `json:"status"`
	Event       string          `json:"event"`
	ToolName    string          `json:"tool_name"`
	Args        json.RawMessage `json:"args"`
	Text        string          `json:"text"`
	ReqID       string          `json:"req_id"`
	Urgency     string          `json:"urgency"`
	Commands    json.RawMessage `json:"commands"`
	Context     json.RawMessage `json:"context"`
	Payload     json.RawMessage `json:"payload"`
	Action      string          `json:"action"`
	Spec        string          `json:"spec"`
	Enabled     bool            `json:"enabled"`
	ID          string          `json:"id"`
	Title       string          `json:"title"`
	Tree        json.RawMessage `json:"tree"`
	Value       string          `json:"value"`
	Note        string          `json:"note"`
}

func (s *Server) handleExtWS(w http.ResponseWriter, r *http.Request) {
	conn, err := s.extUpgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Println("ext upgrade:", err)
		return
	}
	var bound []string // sessions registered on this connection
	graceful := map[string]bool{}
	defer func() {
		for _, id := range bound {
			s.hub.DetachExt(id, conn)
			if s.hosted.IsHosted(id) || graceful[id] {
				continue
			}
			s.db.SetSessionStatus(id, "detached")
			s.tails.Unwatch(id)
			s.hub.Broadcast(hub.NewEvent("status", id, map[string]string{"status": "detached"}))
		}
		conn.Close()
	}()

	conn.SetReadLimit(1 << 22)
	for {
		var m extMsg
		if err := conn.ReadJSON(&m); err != nil {
			return
		}
		switch m.Type {
		case "register":
			if m.SessionID == "" || m.Cwd == "" {
				continue
			}
			now := time.Now().UTC().Format(time.RFC3339Nano)
			sess := &db.Session{ID: m.SessionID, Mode: "attached", Cwd: m.Cwd, Status: "idle",
				CreatedAt: now, LastActiveAt: now}
			if m.SessionFile != "" {
				sess.SessionFile = &m.SessionFile
			}
			if m.Name != "" {
				sess.Name = &m.Name
			}
			if m.Model != "" {
				sess.Model = &m.Model
			}
			if m.Provider != "" {
				sess.Provider = &m.Provider
			}
			if m.Pid > 0 {
				pid := m.Pid
				sess.Pid = &pid
			}
			if err := s.db.UpsertSession(sess); err != nil {
				log.Println("ext register:", err)
				continue
			}
			s.hub.AttachExt(m.SessionID, conn)
			bound = append(bound, m.SessionID)
			if m.SessionFile != "" {
				s.tails.Watch(m.SessionID, m.SessionFile, "attached")
			}
			ingest.BroadcastSession(s.db, s.hub, m.SessionID)
			conn.WriteJSON(map[string]any{"type": "registered", "session_id": m.SessionID})

		case "event":
			switch m.Event {
			case "agent_start":
				s.db.SetSessionStatus(m.SessionID, "running")
				s.hub.Broadcast(hub.NewEvent("status", m.SessionID, map[string]string{"status": "running"}))
			case "agent_settled":
				s.db.SetSessionStatus(m.SessionID, "idle")
				s.hub.Broadcast(hub.NewEvent("status", m.SessionID, map[string]string{"status": "idle"}))
				s.hub.Broadcast(hub.NewEvent("agent_settled", m.SessionID, nil))
				// Attached sessions get the same server-side TTS prefetch
				// hosted turns receive.
				id := m.SessionID
				go s.ttsPrefetchLast(id)
			case "tool_execution_start":
				// attached sessions: the extension forwards tool lifecycle
				// (hosted sessions get it straight from the RPC stream)
				s.hub.Broadcast(hub.NewEvent("activity", m.SessionID, &hosted.Activity{
					Kind: "tool", Name: m.ToolName, Detail: hosted.ToolDetail(m.Args)}))
			case "tool_execution_end":
				s.hub.Broadcast(hub.NewEvent("activity", m.SessionID, &hosted.Activity{Kind: "thinking"}))
			case "session_info_changed":
				if m.Name != "" {
					s.db.SetSessionName(m.SessionID, m.Name)
					ingest.BroadcastSession(s.db, s.hub, m.SessionID)
				}
			case "model_changed":
				if m.Model != "" {
					provider, _, _ := strings.Cut(m.Model, "/")
					s.db.SetSessionModel(m.SessionID, m.Model, provider)
					ingest.BroadcastSession(s.db, s.hub, m.SessionID)
				}
			}

		case "commands":
			// reply to a RequestExt get_commands (pi.getCommands() from the extension)
			if m.ReqID != "" {
				s.hub.DeliverExt(m.SessionID, m.ReqID, m.Commands)
			}

		case "stats":
			// reply to a RequestExt get_stats (ctx.getContextUsage() from the extension)
			if m.ReqID != "" {
				s.hub.DeliverExt(m.SessionID, m.ReqID, m.Context)
			}

		case "result":
			// generic reply to RequestExt (get_models / set_model); payload is
			// free-form and may carry {"error": "…"} for user-facing failures
			if m.ReqID != "" {
				s.hub.DeliverExt(m.SessionID, m.ReqID, m.Payload)
			}

		case "cron":
			// a hosted child's /cron command manages schedules over the WS it
			// already has (no HTTP token needed in the child).
			if m.SessionID != "" {
				s.handleExtCron(conn, m)
			}

		case "goal":
			// attached session's /goal command (hosted children use REST).
			if m.SessionID != "" {
				s.handleExtGoal(conn, m)
			}

		case "component":
			// extension (or daemon subsystem) publishes/replaces a UI tree.
			if m.SessionID != "" && m.ID != "" && len(m.Tree) > 0 {
				s.publishComponent(m.SessionID, m.ID, m.Title, m.Tree)
			}

		case "component_remove":
			if m.SessionID != "" && m.ID != "" {
				s.removeComponent(m.SessionID, m.ID)
			}

		case "notify":
			// extension-initiated user-facing notification (cron check-ins,
			// subagent milestones, ...). Broadcast as a session_ui notify so
			// clients handle one event shape for hosted ctx.ui and extensions.
			// urgency: silent | normal | urgent (default normal).
			if m.SessionID == "" || m.Text == "" {
				continue
			}
			urg := m.Urgency
			if urg == "" {
				urg = "normal"
			}
			s.hub.Broadcast(hub.NewEvent("session_ui", m.SessionID, map[string]any{
				"method": "notify", "message": m.Text, "urgency": urg,
			}))

		case "shutdown":
			graceful[m.SessionID] = true
			s.hub.DetachExt(m.SessionID, conn)
			s.tails.Unwatch(m.SessionID)
			s.db.SetSessionStatus(m.SessionID, "closed")
			s.hub.Broadcast(hub.NewEvent("status", m.SessionID, map[string]string{"status": "closed"}))

		case "ping":
			conn.WriteJSON(map[string]any{"type": "pong"})
		}
	}
}

// --- background sweeper: pick up jsonl growth even without extensions ---

// Close releases the protocol-v2 resources that outlive a request: the pooled
// language servers (children that would otherwise outlive us) and the presence
// sweeper. Call it after the http server has drained.
func (s *Server) Close() {
	s.lspP.Close()
	if s.presence != nil {
		s.presence.Close()
	}
}

func (s *Server) SweepLoop(interval time.Duration) {
	go func() {
		for {
			time.Sleep(interval)
			s.sweep()
		}
	}()
}

func (s *Server) sweep() {
	root := s.cfg.SessionsDir
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".jsonl") {
			return nil
		}
		st, err := d.Info()
		if err != nil {
			return nil
		}
		off, _ := s.db.GetFileOffset(p)
		if st.Size() <= off {
			return nil
		}
		entries, newOff, err := ingest.ReadLines(p, off)
		if err != nil {
			return nil
		}
		if len(entries) == 0 {
			return nil
		}
		s.db.SetFileOffset(p, newOff)
		// determine owning session id (header entry or filename)
		var sid string
		for _, e := range entries {
			if e.Type == "session" && e.ID != "" {
				sid = e.ID
				break
			}
		}
		if sid == "" {
			base := filepath.Base(p)
			if _, id, ok := strings.Cut(base, "_"); ok {
				sid = strings.TrimSuffix(id, ".jsonl")
			}
		}
		if sid == "" {
			return nil
		}
		if sess, _ := s.db.GetSession(sid); sess != nil && sess.Mode == "history" {
			// live file for an imported session? if the file grew recently, it's live.
			if time.Since(st.ModTime()) < 2*time.Minute {
				s.tails.Watch(sid, p, "attached")
			}
		}
		ingest.ProcessEntries(s.db, s.hub, sid, p, "history", entries)
		return nil
	})
}

// --- helpers ---

// appCrashRequest is a crash report uploaded by the Android app's
// Thread.UncaughtExceptionHandler so remote crashes are visible in the
// daemon log (journalctl) instead of being guessed at.
type appCrashRequest struct {
	Version     string `json:"version"`
	VersionCode int    `json:"version_code"`
	Device      string `json:"device"`
	Thread      string `json:"thread"`
	Stack       string `json:"stack"`
}

func (s *Server) handleAppCrash(w http.ResponseWriter, r *http.Request) {
	var req appCrashRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	log.Printf("APP-CRASH android app v%s(%d) on %s thread=%s\n%s",
		req.Version, req.VersionCode, req.Device, req.Thread, req.Stack)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}

func logMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/ws") {
			// client tag: which app is hammering us? (UA prefix only —
			// full strings are long; the pidux app identifies itself)
			ua := r.UserAgent()
			if len(ua) > 24 {
				ua = ua[:24]
			}
			if ua == "" {
				ua = "-"
			}
			log.Println(r.Method, path.Clean(r.URL.Path), "|", ua, r.RemoteAddr)
		}
		next.ServeHTTP(w, r)
	})
}
