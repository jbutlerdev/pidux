package hosted

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jbutlerdev/pidux/daemon/internal/changes"
	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
	"github.com/jbutlerdev/pidux/daemon/internal/ingest"
	"github.com/jbutlerdev/pidux/daemon/internal/tail"
)

// Manager owns daemon-hosted `pi --mode rpc` child processes.
type Manager struct {
	db          *db.DB
	hub         *hub.Hub
	tails       *tail.Manager
	sessionsDir string
	piBin       string

	// selfURL/selfToken tell a hosted child how to reach the daemon that owns
	// it, so the review gate does not have to guess. See ChildDaemonURL.
	selfURL   string
	selfToken string

	// childTokens maps session id → the scoped bearer value its child was
	// launched with, so the HTTP layer can tell a child credential from the real
	// one (api.ChildGuard). Keyed by session and scanned rather than keyed by
	// token: a daemon hosts tens of children, and this way a relaunched session
	// overwrites its predecessor's credential instead of leaking it.
	childTokens map[string]string

	mu    sync.Mutex
	procs map[string]*Proc

	// Dialogs the agent asked for and nobody has answered yet, keyed by session
	// then by the dialog id the child used. They exist because the hub's delivery
	// policy is "never drop; disconnect the slow client so it reconnects and
	// re-hydrates from the daemon's records" — a promise this could not keep until
	// now: `session_ui` was broadcast and remembered nowhere, so a window that was
	// not listening at that moment never learns the agent is blocked, and the agent
	// waits forever for an answer no window can offer. See GET /api/sessions/{id}/dialogs.
	pendingDialogs map[string]map[string]json.RawMessage

	// Prompts pi rejected because compaction was in progress, held here and
	// retried (in send order) when the session frees up; see Prompt/flushQueued.
	qmu        sync.Mutex
	queued     map[string][]*queuedPrompt
	compacting map[string]bool // sessions with an in-flight /compact (queue prompts preemptively)

	// diags is the LSP pool's retained publishDiagnostics, folded into a
	// person's prompt before it reaches the child (requirements I6). Nil until
	// something calls SetDiagnosticsSource; every prompt path treats a nil or
	// failing lookup as "nothing to add".
	diags DiagnosticsSource

	// OnTurnSettled, if set, runs on a goroutine each time a hosted
	// session's agent settles (turn complete). The server uses it to
	// prefetch TTS audio server-side so every device hears it instantly.
	OnTurnSettled func(sessionID string)

	// stopping is set during daemon Shutdown so waitExit records children as
	// "idle" (resume-all material) rather than "exited" (observed death).
	stopping atomic.Bool
}

type Proc struct {
	SessionID string
	cmd       *exec.Cmd
	stdout    io.Reader
	stdin     io.WriteCloser
	mu        sync.Mutex
	pending   map[string]chan *Response
	reqSeq    int
	alive     bool
	// childCwd/mode/strategy are what the child was actually launched with. Under
	// involved+worktree the child works in an ephemeral worktree while the session row keeps
	// the real cwd, and the residue check needs the child's directory, not the row's.
	childCwd string
	// sessionCwd is the directory the person has open — where Accept reads and writes, which
	// under involved+worktree is not where the child was working.
	sessionCwd string
	mode       string
	strategy   string
	// activity is the last broadcast working-state (thinking vs tool); nil
	// when the turn is settled. Guarded by mu, see activity.go.
	activity *Activity
}

type Response struct {
	ID      string          `json:"id"`
	Type    string          `json:"type"`
	Command string          `json:"command"`
	Success bool            `json:"success"`
	Data    json.RawMessage `json:"data"`
	Error   string          `json:"error"`
}

func NewManager(d *db.DB, h *hub.Hub, t *tail.Manager, sessionsDir, piBin string) *Manager {
	if piBin == "" {
		piBin = "pi"
	}
	return &Manager{db: d, hub: h, tails: t, sessionsDir: sessionsDir, piBin: piBin,
		procs: map[string]*Proc{}, queued: map[string][]*queuedPrompt{}, compacting: map[string]bool{},
		childTokens: map[string]string{}, pendingDialogs: map[string]map[string]json.RawMessage{}}
}

// queuedPrompt is a prompt the agent (pi) refused because compaction was
// running. It is held in memory only — a daemon restart drops it — and
// dropped entirely after queuedPromptTTL.
type queuedPrompt struct {
	text     string
	images   []ImageContent
	received time.Time
}

const queuedPromptTTL = 10 * time.Minute

func NewUUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// Start launches a hosted pi session in cwd and returns its session id.
//
// mode/strategy are the protocol-v2 §4 pair ("" = the defaults, auto + virtual).
// They have to arrive here rather than be set afterwards with PUT
// /api/sessions/{id}/mode: the worktree is chosen at launch, and the involved
// gate is answered from the row — a session that only becomes involved after it
// started has already let the agent write the real tree.
func (m *Manager) Start(cwd, name, model, provider, prompt, mode, strategy string) (string, error) {
	if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
		return "", fmt.Errorf("cwd does not exist: %s", cwd)
	}
	id := NewUUID()
	if err := m.launch(id, cwd, name, model, provider, prompt, false, mode, strategy); err != nil {
		return "", err
	}
	return id, nil
}

// ResumeAll relaunches hosted children that were alive when the daemon last
// died (crash, reboot, kill): non-archived hosted sessions still marked
// running/idle in the DB. Sessions the daemon saw exit ("exited") stay down —
// those stopped deliberately (pi quit, Stop, crash) and still auto-resume on
// the next prompt. Sessions that were RUNNING at death are not just relaunched
// but re-triggered (recoverTurn) so an interrupted turn actually completes.
// Called once at startup; safe to call again.
func (m *Manager) ResumeAll() {
	if m.piBin == "" {
		return
	}
	sessions, err := m.db.ListSessions(nil)
	if err != nil {
		log.Printf("resume-all: list: %v", err)
		return
	}
	m.PruneWorktrees() // crash leftovers from deleted sessions
	var woke, failed int
	for _, s := range sessions {
		if s.Mode != "hosted" || s.Archived {
			continue
		}
		if s.Status != "running" && s.Status != "idle" {
			continue
		}
		if err := m.Resume(s.ID); err != nil {
			failed++
			log.Printf("resume-all: %s: %v", s.ID, err)
			continue
		}
		woke++
		if s.Status == "running" {
			// was mid-turn when the daemon died: the resumed child would sit
			// forever with a dangling assistant entry — re-trigger the turn
			go m.recoverTurn(s.ID)
		}
		log.Printf("resume-all: relaunched hosted %s (cwd %s)", s.ID, s.Cwd)
		time.Sleep(500 * time.Millisecond) // stagger node startups
	}
	if woke+failed > 0 {
		log.Printf("resume-all: %d hosted session(s) woke, %d failed", woke, failed)
	}
}

// recoverTurn re-triggers a turn that was cut off by a daemon restart.
// Without this, a session killed mid-turn comes back via ResumeAll idle
// with a dangling assistant entry — the user never gets the reply they
// were promised ("the agent triggers a deploy and just stops"). We inject
// a recovery prompt once the child answers RPC; the agent finishes the
// interrupted work and delivers its reply as a normal turn (agent_start
// → streaming → agent_settled), so the app needs no special casing.
func (m *Manager) recoverTurn(id string) {
	if err := m.WaitReady(id, 45*time.Second); err != nil {
		log.Printf("recovery: %s: %v", id, err)
		return
	}
	const msg = "[pidux] The daemon restarted while this session was mid-turn; your previous turn was cut off and any tool results after your last visible reply may be lost. Reorient from the transcript, finish the interrupted work (re-run anything that looks half-done), and deliver the reply the user is waiting for now. Do not begin new or unrelated work."
	if _, err := m.Prompt(id, msg, ""); err != nil {
		log.Printf("recovery: %s: prompt: %v", id, err)
		return
	}
	log.Printf("recovery: %s re-triggered interrupted turn", id)
}

// Resume relaunches the hosted child for an existing (dead) hosted session.
// pi persists each session as jsonl and reloads it when given the same
// --session-id, so the whole conversation comes back. Fails if the session is
// unknown or its cwd is gone; a no-op if a live child already exists.
func (m *Manager) Resume(id string) error {
	sess, _ := m.db.GetSession(id)
	if sess == nil || sess.Mode != "hosted" {
		return fmt.Errorf("no hosted session %s", id)
	}
	m.mu.Lock()
	_, live := m.procs[id]
	m.mu.Unlock()
	if live {
		return nil
	}
	var model, provider string
	if sess.Model != nil {
		model = *sess.Model
	}
	if sess.Provider != nil {
		provider = *sess.Provider
	}
	// name is kept in the DB + pi's session file; re-spawn omits --name
	// An existing row already carries the mode, so resume passes empty values and
	// lets childCwd read them back.
	return m.launch(id, sess.Cwd, "", model, provider, "", true, "", "")
}

// launch spawns `pi --mode rpc --session-id id` and wires it up. resume=true
// keeps the existing DB row's metadata (created_at, name, model) instead of
// re-seeding it.
// SetSelfDiscovery records how children should reach this daemon. Production
// calls it from main with the listening config; leaving it unset keeps the old
// behaviour (children fall back to PIDUX_URL or the config file).
func (m *Manager) SetSelfDiscovery(url, token string) {
	m.selfURL, m.selfToken = url, token
}

// ChildDaemonURL turns a listen address into a URL a child can actually dial.
// A wildcard bind is not dialable, so 0.0.0.0 / [::] / a bare port become
// loopback — the child is a local process, launched by us.
func ChildDaemonURL(bindAddr string) string {
	if bindAddr == "" {
		return ""
	}
	scheme, rest := "http://", bindAddr
	if i := strings.Index(bindAddr, "://"); i >= 0 {
		scheme, rest = bindAddr[:i+3], bindAddr[i+3:]
	}
	host, port := rest, ""
	if i := strings.LastIndex(rest, ":"); i >= 0 {
		host, port = rest[:i], rest[i:]
	}
	switch host {
	case "", "0.0.0.0", "::", "[::]":
		host = "127.0.0.1"
	}
	return scheme + host + port
}

// childCredential mints the scoped bearer value for one child.
func childCredential() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "pidux-child-" + hex.EncodeToString(b[:]), nil
}

// ChildScope reports which session a hosted child's credential belongs to, so
// the HTTP layer can hold that request to the child's three routes. The prefix
// check keeps the common case (every normal client) off the lock.
func (m *Manager) ChildScope(token string) (string, bool) {
	if token == "" || !strings.HasPrefix(token, "pidux-child-") {
		return "", false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for sessionID, scoped := range m.childTokens {
		if scoped == token {
			return sessionID, true
		}
	}
	return "", false
}

// childEnv is the environment a hosted pi child starts with.
//
// PIDUX_URL and PIDUX_TOKEN are how pidux-approval.ts finds the daemon to ask
// "is this session involved?", and BOTH of their fallbacks point at the
// packaged daemon (127.0.0.1:8790, or ~/.config/pidux/config.json). A daemon on
// any other address that stays silent therefore leaves the gate unable to reach
// home — and the gate fails CLOSED on that, so refusing writes is what an
// unidentified daemon gets. Saying who we are is the only thing that makes
// review mode real. An explicit PIDUX_URL in the daemon's own environment is an
// operator's choice and wins.
//
// childToken, when set, replaces whatever PIDUX_TOKEN the child would otherwise
// inherit: the scoped credential can only read its own session and propose. The
// old behaviour — the child inheriting the daemon's own token — let an involved
// agent POST /changes/apply and approve its own proposal.
func (m *Manager) childEnv(childToken string) []string {
	drop := map[string]bool{"PIDUX_HOSTED=": true}
	if childToken != "" {
		drop["PIDUX_TOKEN="] = true
	}
	env := make([]string, 0, len(os.Environ())+3)
	for _, kv := range os.Environ() {
		excluded := false
		for prefix, on := range drop {
			if on && strings.HasPrefix(kv, prefix) {
				excluded = true
				break
			}
		}
		if !excluded {
			env = append(env, kv)
		}
	}
	// Where pi puts its transcript is pi's choice, and the only knob it offers is this
	// variable (pi --help: "Directory for session storage and lookup"). The daemon tails
	// sessionsDir, so the child has to be pointed at exactly that directory: relying on the
	// inherited environment let a daemon configured somewhere else watch an empty tree while
	// pi wrote elsewhere — a hosted row that runs forever with no turns, and invisible to
	// every test that spawns the scripted agent, which reads the name the tests invented.
	env = append(env, "PIDUX_HOSTED=1",
		"PI_CODING_AGENT_SESSION_DIR="+m.sessionsDir,
		"PI_SESSIONS_DIR="+m.sessionsDir)
	if m.selfURL != "" && os.Getenv("PIDUX_URL") == "" {
		env = append(env, "PIDUX_URL="+m.selfURL)
	}
	if childToken != "" {
		env = append(env, "PIDUX_TOKEN="+childToken)
	} else if m.selfToken != "" && os.Getenv("PIDUX_TOKEN") == "" {
		env = append(env, "PIDUX_TOKEN="+m.selfToken)
	}
	return env
}

func (m *Manager) launch(id, cwd, name, model, provider, prompt string, resume bool, mode, strategy string) error {
	if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
		return fmt.Errorf("cwd does not exist: %s", cwd)
	}
	// protocol-v2 §4 involved+worktree: the child may run in an ephemeral git
	// worktree while the session row keeps the real cwd (apply targets it).
	// "Where pi lives" uses childCwd; "the user's project" stays cwd.
	childCwd := m.childCwd(id, cwd, mode, strategy)

	args := []string{"--mode", "rpc", "--session-id", id}
	if name != "" {
		args = append(args, "--name", name)
	}
	if provider != "" && model != "" {
		args = append(args, "--provider", provider, "--model", model)
	} else if model != "" {
		if p, mid, ok := strings.Cut(model, "/"); ok {
			args = append(args, "--provider", p, "--model", mid)
		} else {
			args = append(args, "--model", model)
		}
	}

	if m.piBin == "" {
		return errors.New("pi executable not found — install pi or set pi_bin in ~/.config/pidux/config.json")
	}

	cmd := exec.Command(m.piBin, args...)
	cmd.Dir = childCwd
	// The review gate inside the child talks to us over HTTP. Give it a
	// credential scoped to its own session instead of the daemon's own token, so
	// the agent under review cannot approve its own proposal.
	childToken, err := childCredential()
	if err != nil {
		return fmt.Errorf("mint child credential: %w", err)
	}
	m.mu.Lock()
	m.childTokens[id] = childToken
	m.mu.Unlock()
	cmd.Env = m.childEnv(childToken)
	// Hosted children get a guard bin dir first on PATH: systemctl/pkill/killall
	// shims that refuse to let a child stop/restart the daemon that owns it
	// (three self-inflicted outages on 2026-12-06 — stopping piduxd SIGTERMs
	// the child's own process group mid-deploy). Sanctioned path is
	// /usr/local/bin/piduxd-deploy, which restarts detached via setsid.
	pathParts := []string{}
	if st, err := os.Stat("/usr/local/pidux-child-bin"); err == nil && st.IsDir() {
		pathParts = append(pathParts, "/usr/local/pidux-child-bin")
	}
	if dir := filepath.Dir(m.piBin); dir != "/" && dir != "." {
		pathParts = append(pathParts, dir)
	}
	if len(pathParts) > 0 {
		cmd.Env = append(cmd.Env, "PATH="+strings.Join(pathParts, string(os.PathListSeparator))+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = os.Stderr // pi diagnostics land in the daemon's journal

	if err := cmd.Start(); err != nil {
		// Include the cwd: Go's fork/exec errors name the BINARY even when
		// the working directory is what's missing, which sent the calls
		// investigation chasing a phantom pi problem.
		return fmt.Errorf("start pi in %s: %w", cwd, err)
	}

	pid := cmd.Process.Pid
	now := time.Now().UTC().Format(time.RFC3339Nano)
	sess := &db.Session{ID: id, Mode: "hosted", Cwd: cwd, Status: "idle", Pid: &pid, CreatedAt: now, LastActiveAt: now}
	if name != "" {
		sess.Name = &name
	}
	if prev, _ := m.db.GetSession(id); prev != nil {
		if prev.CreatedAt != "" {
			sess.CreatedAt = prev.CreatedAt
		}
		if sess.Name == nil {
			sess.Name = prev.Name
		}
		sess.Model, sess.Provider = prev.Model, prev.Provider
	}
	if err := m.db.UpsertSession(sess); err != nil {
		cmd.Process.Kill()
		return err
	}
	// The row is not a note about the session, it IS the review gate: the child
	// asks the daemon for its mode, and the daemon answers from these columns. A
	// session launched in a worktree but recorded "auto" would have its proposals
	// written to disk unreviewed, so an unwritable row is a failed launch — not a
	// logged warning.
	if err := m.db.SetExecutionMode(id, mode, strategy); err != nil {
		cmd.Process.Kill()
		return fmt.Errorf("record execution mode for %s: %w", id, err)
	}

	p := &Proc{SessionID: id, cmd: cmd, stdin: stdin, stdout: stdout, pending: map[string]chan *Response{}, alive: true,
		childCwd: childCwd, sessionCwd: cwd, mode: mode, strategy: strategy}
	m.mu.Lock()
	m.procs[id] = p
	m.mu.Unlock()

	ingest.BroadcastSession(m.db, m.hub, id)

	go m.readLoop(p)
	go m.waitExit(p)
	go m.attachTail(id, childCwd)

	if prompt != "" {
		go func() {
			// give pi a moment to initialize before prompting
			time.Sleep(1200 * time.Millisecond)
			if _, err := m.Prompt(id, prompt, ""); err != nil {
				log.Printf("hosted %s initial prompt: %v", id, err)
			}
		}()
	}
	return nil
}

// waitReady polls get_state until pi answers RPC (child booted) or timeout.
func (m *Manager) WaitReady(id string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var err error
	for time.Now().Before(deadline) {
		if _, err = m.Command(id, map[string]any{"type": "get_state"}, 2*time.Second); err == nil {
			return nil
		}
		time.Sleep(400 * time.Millisecond)
	}
	if err == nil {
		err = errors.New("timeout")
	}
	return fmt.Errorf("hosted %s not ready: %w", id, err)
}

// attachTailGrace bounds how long attachTail keeps looking. Generous on purpose: the cost
// of looking is one glob every 250 ms, the cost of stopping early is a session that never
// shows its turns.
const attachTailGrace = 5 * time.Minute

// attachTail waits for pi to create the session jsonl file and starts tailing it.
func (m *Manager) attachTail(id, cwd string) {
	// Two layouts, because pi has two. Its default (~/.pi/agent/sessions) is a root holding
	// one directory per project; a directory handed to it as PI_CODING_AGENT_SESSION_DIR is
	// pi's directory for *this* project, so the jsonl lands straight inside it. The id is a
	// uuid, so an id-suffixed match cannot be ambiguous between the two.
	globs := []string{
		filepath.Join(m.sessionsDir, mangle(cwd), "*_"+id+".jsonl"),
		filepath.Join(m.sessionsDir, "*_"+id+".jsonl"),
	}
	// How long pi takes to create the file is the model's business: it appears with the
	// first written message, after pi has booted, loaded a model and been answered. A fixed
	// 20 s grace put that on the wrong side of the deadline on a real box, and a session
	// whose transcript landed late never streamed at all. So: keep looking while the child
	// is alive — a dead child will not write it either way — and stop at a cap so a wedged
	// child does not leave a goroutine polling for the rest of the daemon's life.
	deadline := time.Now().Add(attachTailGrace)
	for time.Now().Before(deadline) {
		if !m.childAlive(id) {
			log.Printf("hosted %s: child exited before writing a transcript", id)
			return
		}
		var matches []string
		for _, g := range globs {
			if matches, _ = filepath.Glob(g); len(matches) > 0 {
				break
			}
		}
		if len(matches) > 0 {
			// resume may leave several jsonl for the same id — watch the newest
			for _, cand := range matches[1:] {
				a, ea := os.Stat(matches[0])
				b, eb := os.Stat(cand)
				if eb == nil && (ea != nil || b.ModTime().After(a.ModTime())) {
					matches[0] = cand
				}
			}
			m.tails.Watch(id, matches[0], "hosted")
			if s, _ := m.db.GetSession(id); s != nil {
				s.SessionFile = &matches[0]
				_ = m.db.UpsertSession(s)
			}
			// populate model/provider from get_state
			if resp, err := m.Command(id, map[string]any{"type": "get_state"}, 5*time.Second); err == nil && len(resp.Data) > 0 {
				var st struct {
					Model struct {
						ID       string `json:"id"`
						Provider string `json:"provider"`
					} `json:"model"`
				}
				if json.Unmarshal(resp.Data, &st) == nil && st.Model.ID != "" {
					if s, _ := m.db.GetSession(id); s != nil {
						mid := st.Model.ID
						if st.Model.Provider != "" {
							mid = st.Model.Provider + "/" + st.Model.ID
							s.Provider = &st.Model.Provider
						}
						s.Model = &mid
						_ = m.db.UpsertSession(s)
						ingest.BroadcastSession(m.db, m.hub, id)
					}
				}
			}
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	log.Printf("hosted %s: session file not found under %s", id, m.sessionsDir)
}

// childAlive reports whether the hosted child is still running. A proc that is not
// registered yet counts as alive: attachTail can be started a hair before the proc is
// recorded, and treating that as death would be the same bug in a different costume.
func (m *Manager) childAlive(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.procs[id]
	return p == nil || p.running()
}

// running reports whether the child is still with us. alive is guarded by the Proc's own
// mutex — waitExit flips it there — so a read that skips the lock is a data race, latent
// until something happens to look. attachTail started looking; the detector found the rest.
func (p *Proc) running() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.alive
}

func mangle(cwd string) string {
	r := strings.NewReplacer("/", "-", "\\", "-", ":", "-")
	return "--" + r.Replace(strings.TrimPrefix(cwd, "/")) + "--"
}

func (m *Manager) get(id string) (*Proc, error) {
	m.mu.Lock()
	p := m.procs[id]
	m.mu.Unlock()
	if p == nil || !p.running() {
		return nil, errors.New("no hosted process for session " + id)
	}
	return p, nil
}

// Command writes one RPC command and waits for its correlated response.
func (m *Manager) Command(id string, cmd map[string]any, timeout time.Duration) (*Response, error) {
	p, err := m.get(id)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.reqSeq++
	reqID := fmt.Sprintf("pidux-%d", p.reqSeq)
	cmd["id"] = reqID
	ch := make(chan *Response, 1)
	p.pending[reqID] = ch
	data, _ := json.Marshal(cmd)
	p.mu.Unlock()

	if _, err := p.stdin.Write(append(data, '\n')); err != nil {
		p.mu.Lock()
		delete(p.pending, reqID)
		p.mu.Unlock()
		return nil, err
	}
	select {
	case resp := <-ch:
		if resp == nil {
			// waitExit closes pending chans when the child dies mid-command;
			// a closed chan yields a nil response — dereferencing it panicked
			// the HTTP handler and killed the request. Error instead: the
			// prompt path treats a dead process as "resume and retry".
			return nil, errors.New("hosted process exited")
		}
		if !resp.Success {
			return resp, errors.New(resp.Error)
		}
		return resp, nil
	case <-time.After(timeout):
		p.mu.Lock()
		delete(p.pending, reqID)
		p.mu.Unlock()
		return nil, fmt.Errorf("rpc command %v timed out", cmd["type"])
	}
}

// ImageContent mirrors pi's RPC image block (docs/rpc-commands.md):
// {"type":"image","data":"<base64>","mimeType":"image/png"}.
type ImageContent struct {
	Type     string `json:"type"`
	Data     string `json:"data"`
	MimeType string `json:"mimeType"`
}

// Prompt sends a user prompt. deliverAs: "" (idle), "steer", or "followUp".
// Slash-command text is passed through verbatim: pi itself runs extension
// commands and expands prompt templates and skill commands (/skill:name).
// images carries optional base64 image attachments (vision prompts).
// PromptCommandTimeout is how long a prompt waits for pi to accept the command.
// It used to be a bare 30s, which is not a lot for a child process that has to
// wake up, load a model and reach its read loop: on a loaded machine a session
// whose child had not gotten there in half a minute was told it had no turn at
// all — the row went back to idle and the human's prompt was simply gone, with
// "rpc command prompt timed out" as the only trace in the daemon's log. Give it
// two minutes. The cost of being generous is that a wedged child holds the POST
// open longer; the cost of being strict is that a legitimate turn never starts.
const PromptCommandTimeout = 2 * time.Minute

func (m *Manager) Prompt(id, text, deliverAs string, images ...ImageContent) (*Response, error) {
	text = m.enrichPrompt(id, text)
	cmd := map[string]any{"type": "prompt", "message": text}
	if deliverAs != "" {
		cmd["streamingBehavior"] = deliverAs
	}
	if len(images) > 0 {
		cmd["images"] = images
	}
	// Preemptive queue while a /compact is in flight: pi's event loop is
	// inside the summarisation call and may not answer this command at all
	// (the 30s timeout used to surface as a plain send failure), so we do
	// not depend on pi's refusal string here. The string match below stays
	// as the backstop for pi's own auto-compactions.
	if m.IsCompacting(id) {
		// A "steer" during compaction is meaningless (there is no run to
		// steer — the loop is summarising), so queued prompts included,
		// everything waits for the flush. Without this, the app's
		// live-session steer path bypassed the queue and surfaced pi's
		// refusal as a send error.
		return m.enqueue(id, text, images, "compaction in flight"), nil
	}
	// Mark the session running BEFORE the command goes out. pi writes event
	// frames and RPC responses on separate paths, so a fast child's
	// agent_settled can arrive while the response is still in flight; writing
	// "running" afterwards stamped the row back over the "idle" the settled
	// handler had just written, and nothing set it back — a permanent spinner.
	// (integration.TestFastTurnDoesNotStickTheRowOnRunning drives that order.)
	m.setStatus(id, "running")
	resp, err := m.Command(id, cmd, PromptCommandTimeout)
	if err != nil {
		// pi refuses prompts while compaction runs ("Cannot submit a prompt
		// while compaction is in progress"). Remote clients should not have to
		// babysit retries for an LLM call they cannot see: hold the message
		// here and deliver it when the session frees up.
		if strings.Contains(err.Error(), "compaction is in progress") {
			// The turn never started; the row must not sit on "running".
			m.setStatus(id, "idle")
			return m.enqueue(id, text, images, "pi refused during compaction"), nil
		}
		// Nothing is waiting on this command any more, so the optimistic
		// "running" has to come off: a dead child or a 30s timeout would
		// otherwise pin the row there forever, which is the exact failure the
		// stamp-before-send removed from the success path. It is
		// self-correcting in the other direction — a response timeout does not
		// mean the turn did not start, and pi's own agent_start event stamps
		// "running" straight back on if it did.
		m.setStatus(id, "idle")
		return resp, err
	}
	// "handled" means an extension command consumed the prompt: no agent run
	// ever started, so undo the running state we optimistically published.
	if Disposition(resp) == "handled" {
		m.setStatus(id, "idle")
	}
	return resp, nil
}

// enrichPrompt folds the session's current LSP diagnostics into a person's
// prompt (requirements I6). It is deliberately incapable of failing or slowing
// a prompt: no source wired, an unknown cwd, a lookup that errors or a store
// that holds nothing for this session's directory all return the text
// untouched, so the prompt goes out exactly as it does today.
//
// Slash commands are left alone — Prompt's own contract is that pi runs
// extension commands, templates and skills on text passed through verbatim, and
// a diagnostics block after "/skill:name" would land in its arguments.
func (m *Manager) enrichPrompt(id, text string) string {
	if m.diags == nil || isSlashCommand(text) {
		return text
	}
	cwd := m.promptCwd(id)
	if cwd == "" {
		return text
	}
	diags, err := m.diags.DiagnosticsForCwd(cwd)
	if err != nil {
		// The prompt is what the person asked for; a broken diagnostics store is
		// a journal line, never a lost message.
		log.Printf("hosted %s: lsp diagnostics lookup: %v", id, err)
		return text
	}
	return foldDiagnostics(text, cwd, diags)
}

func isSlashCommand(text string) bool {
	return strings.HasPrefix(strings.TrimSpace(text), "/")
}

// promptCwd is the directory the person has open for this session — the key the
// LSP pool is indexed by, which under involved+worktree is the checkout rather
// than the child's worktree (the language server watches the real project).
// Empty when neither a live child nor a row knows.
func (m *Manager) promptCwd(id string) string {
	m.mu.Lock()
	p := m.procs[id]
	m.mu.Unlock()
	if p != nil && p.sessionCwd != "" {
		return p.sessionCwd
	}
	if m.db == nil {
		return ""
	}
	if s, _ := m.db.GetSession(id); s != nil {
		return s.Cwd
	}
	return ""
}

// setStatus is the only way a hosted session's status leaves this package: the
// row and the hub stream change together, so a client can never see the two
// disagree. Callers used to write the pair by hand, which is how the Prompt
// error path ended up publishing "running" with nothing to undo it.
func (m *Manager) setStatus(id, status string) {
	m.db.SetSessionStatus(id, status)
	m.hub.Broadcast(hub.NewEvent("status", id, map[string]string{"status": status}))
	if status == "idle" {
		m.proposeWorktreeResidue(id)
	}
}

// proposeWorktreeResidue is the safety net behind the agent-side review gate. Under
// involved+worktree the promise is that nothing reaches the repository until a person accepts
// — but the gate that keeps that promise lives in the *child* (pi's extension posts the write
// to us instead of performing it). A child that just writes its file breaks the promise
// silently: the work lands in the worktree, the review queue stays empty and the pane claims
// there is nothing to review. The real pi did exactly that twice on the beta laptop with no
// log line to show for it. So when a turn settles, anything the worktree holds that nobody
// proposed is proposed here. Accept is never an empty button with work sitting behind it.
func (m *Manager) proposeWorktreeResidue(id string) {
	m.mu.Lock()
	p := m.procs[id]
	m.mu.Unlock()
	if p == nil || p.childCwd == "" || p.mode != "involved" || p.strategy != "worktree" {
		return
	}
	out, err := exec.Command("git", "-C", p.childCwd, "status", "--porcelain").Output()
	if err != nil {
		return // not a git worktree we can read; nothing to catch
	}
	store := changes.NewStore(m.db)
	list, _ := store.List(id)
	seen := map[string]bool{}
	for _, c := range list {
		if c.Status == "pending" {
			seen[c.Path] = true
		}
	}
	for _, line := range strings.Split(string(out), "\n") {
		if len(line) < 4 {
			continue
		}
		st, path := line[:2], strings.TrimSpace(line[3:])
		if path == "" || seen[path] {
			continue
		}
		// The agent's bytes come from its worktree copy; the base, the CAS hash and the place
		// Accept writes are all the checkout the person is looking at. Proposing against
		// `childCwd` measured both halves against a file that already held the agent's own
		// write, so the change came out with no hunks and a base nobody could produce: the row
		// sat in the rail and every Accept answered "stale".
		full := filepath.Join(p.sessionCwd, path)
		written := filepath.Join(p.childCwd, path)
		req := changes.ProposeReq{Path: path}
		switch {
		case strings.HasPrefix(st, "??") || strings.Contains(st, "A"):
			req.Op = "create"
		case strings.Contains(st, "D"):
			req.Op = "delete"
		default:
			req.Op = "edit"
		}
		if req.Op != "delete" {
			data, err := os.ReadFile(written)
			if err != nil || len(data) > maxResidueFileBytes {
				continue
			}
			text := string(data)
			req.Content = &text
		}
		c, err := store.Propose(id, full, req)
		if err != nil {
			log.Printf("hosted %s: could not propose %s left in the worktree: %v", id, path, err)
			continue
		}
		log.Printf("hosted %s: proposed %s the agent wrote in the worktree without going through the gate", id, path)
		m.hub.Broadcast(hub.NewEvent("proposed_change", id, c))
	}
}

// maxResidueFileBytes bounds what the residue check will offer to apply. A file this size is
// not something a reviewer inspects in a rail anyway; it belongs in a commit, not a proposal.
const maxResidueFileBytes = 1 << 20

// Disposition reports what pi did with an accepted prompt: "started",
// "queued", or "handled" (an extension command consumed it).
func Disposition(resp *Response) string {
	if resp == nil || len(resp.Data) == 0 {
		return ""
	}
	var d struct {
		Disposition string `json:"disposition"`
	}
	if json.Unmarshal(resp.Data, &d) != nil {
		return ""
	}
	return d.Disposition
}

// GetCommands returns the raw get_commands payload (extension commands,
// prompt templates, and skills — everything pi lets the user type as /name).
func (m *Manager) GetCommands(id string) (json.RawMessage, error) {
	resp, err := m.Command(id, map[string]any{"type": "get_commands"}, 10*time.Second)
	if err != nil {
		return nil, err
	}
	return resp.Data, nil
}

// SessionStats returns the raw get_session_stats payload, including
// contextUsage {tokens, contextWindow, percent} — pi's own estimate used for
// the TUI footer and compaction decisions.
func (m *Manager) SessionStats(id string) (json.RawMessage, error) {
	resp, err := m.Command(id, map[string]any{"type": "get_session_stats"}, 10*time.Second)
	if err != nil {
		return nil, err
	}
	return resp.Data, nil
}

// GetModels returns the raw get_available_models payload ({"models":[...]})
// — pi's full configured catalogue, including per-model contextWindow/cost.
func (m *Manager) GetModels(id string) (json.RawMessage, error) {
	resp, err := m.Command(id, map[string]any{"type": "get_available_models"}, 10*time.Second)
	if err != nil {
		return nil, err
	}
	return resp.Data, nil
}

// SetModel switches the session's model (RPC set_model) and mirrors the
// choice into the session row so pickers and cards reflect reality.
func (m *Manager) SetModel(id, provider, modelID string) (*Response, error) {
	resp, err := m.Command(id, map[string]any{"type": "set_model", "provider": provider, "modelId": modelID}, 30*time.Second)
	if err != nil {
		return nil, err
	}
	m.updateModel(id, provider, modelID)
	return resp, nil
}

// updateModel persists a model switch ("provider/modelId") and re-broadcasts
// the session so connected clients update their subtitles immediately.
func (m *Manager) updateModel(id, provider, modelID string) {
	full := modelID
	if provider != "" {
		full = provider + "/" + modelID
	}
	if s, _ := m.db.GetSession(id); s != nil {
		s.Model = &full
		if provider != "" {
			s.Provider = &provider
		}
		_ = m.db.UpsertSession(s)
		ingest.BroadcastSession(m.db, m.hub, id)
	}
}

// enqueue parks a prompt for delivery when the session next frees. FIFO:
// several messages typed during one compaction must all arrive, in order.
// The queue lives in the daemon (server side) — the app may background,
// lose the WS, or be killed while the summarisation runs.
func (m *Manager) enqueue(id, text string, images []ImageContent, why string) *Response {
	m.qmu.Lock()
	m.queued[id] = append(m.queued[id], &queuedPrompt{text: text, images: images, received: time.Now()})
	m.qmu.Unlock()
	log.Printf("hosted %s: queued prompt behind compaction (%d chars, %s)", id, len(text), why)
	// handlePrompt broadcasts the user_prompt event (disposition "queued")
	// — broadcasting here too would double the client bubble.
	return &Response{Success: true, Data: json.RawMessage(`{"disposition":"queued"}`)}
}

// IsCompacting reports whether the daemon has an in-flight /compact for the
// session. (pi's auto-compaction sets this only via the refusal backstop.)
func (m *Manager) IsCompacting(id string) bool {
	m.qmu.Lock()
	defer m.qmu.Unlock()
	return m.compacting[id]
}

func (m *Manager) setCompacting(id string, on bool) {
	m.qmu.Lock()
	if on {
		m.compacting[id] = true
	} else {
		delete(m.compacting, id)
	}
	m.qmu.Unlock()
}

// flushQueued delivers prompts that were held behind compaction, in send
// order. Safe to call on every session-freeing occasion; it does nothing
// when nothing is queued. A failed flush keeps the undelivered remainder so
// the next trigger retries.
func (m *Manager) flushQueued(id string) {
	m.qmu.Lock()
	defer m.qmu.Unlock()
	q := m.queued[id]
	if len(q) == 0 {
		return
	}
	// Drop anything that waited too long (the session was likely never
	// freed); deliver the rest in order.
	cutoff := time.Now().Add(-queuedPromptTTL)
	live := make([]*queuedPrompt, 0, len(q))
	for _, p := range q {
		if p.received.Before(cutoff) {
			log.Printf("hosted %s: dropped queued prompt (older than %v)", id, queuedPromptTTL)
			continue
		}
		live = append(live, p)
	}
	for i, p := range live {
		cmd := map[string]any{"type": "prompt", "message": p.text}
		if len(p.images) > 0 {
			cmd["images"] = p.images
		}
		resp, err := m.Command(id, cmd, 30*time.Second)
		if err != nil {
			// Still busy (a fresh auto-compaction, e.g.): keep the undelivered
			// remainder — including p — and let the next settle retry.
			if rest := live[i:]; len(rest) > 0 {
				m.queued[id] = rest
			}
			log.Printf("hosted %s: queued prompt flush failed: %v (retrying on next settle)", id, err)
			return
		}
		if Disposition(resp) != "handled" {
			m.setStatus(id, "running")
		}
		log.Printf("hosted %s: flushed queued prompt (%d chars)", id, len(p.text))
	}
	delete(m.queued, id)
}

// RunBuiltin maps a built-in TUI slash command to its dedicated RPC command.
// Built-ins do NOT execute through prompt (pi only checks extension
// commands, templates, and skills there), so the daemon must translate them.
func (m *Manager) RunBuiltin(id, name, args string) (*Response, error) {
	args = strings.TrimSpace(args)
	var cmd map[string]any
	switch name {
	case "compact":
		cmd = map[string]any{"type": "compact"}
		if args != "" {
			cmd["customInstructions"] = args
		}
	case "model":
		if args == "" {
			return nil, errors.New("usage: /model provider/model")
		}
		provider, modelID, ok := strings.Cut(args, "/")
		if !ok {
			provider, modelID = "", args
		}
		return m.SetModel(id, provider, modelID)
	case "thinking":
		switch args {
		case "off", "minimal", "low", "medium", "high", "xhigh", "max":
		default:
			return nil, fmt.Errorf("invalid thinking level %q (off|minimal|low|medium|high|xhigh|max)", args)
		}
		cmd = map[string]any{"type": "set_thinking_level", "level": args}
	case "clone":
		cmd = map[string]any{"type": "clone"}
	case "session":
		cmd = map[string]any{"type": "get_session_stats"}
	default:
		return nil, fmt.Errorf("builtin /%s cannot be run over RPC", name)
	}
	// Compaction summarises with an LLM call and clone copies the transcript;
	// both can run for minutes. Mark the session running (and show it in the
	// clients' working bubble) instead of silently blocking the HTTP call.
	if name == "compact" || name == "clone" {
		m.setStatus(id, "running")
		if name == "compact" {
			m.setCompacting(id, true)
		}
		// Async: the HTTP caller must NOT wait on an LLM summarisation —
		// blocking here produced gateway 504s while the client sat on a
		// "working" spinner, and the queued-message path never engaged
		// because the refusal arrived (if at all) long after the timeout.
		go func() {
			if _, err := m.Command(id, cmd, 10*time.Minute); err != nil {
				log.Printf("hosted %s: builtin /%s failed: %v", id, name, err)
			}
			m.setCompacting(id, false)
			m.db.SetSessionStatus(id, "idle")
			m.hub.Broadcast(hub.NewEvent("status", id, map[string]string{"status": "idle"}))
			if m.OnTurnSettled != nil {
				sid := id
				go m.OnTurnSettled(sid)
			}
			// The session just freed up — deliver anything that was typed
			// (and sent) while this was running.
			m.flushQueued(id)
		}()
		return &Response{Success: true, Data: json.RawMessage(`{"disposition":"started"}`)}, nil
	}
	return m.Command(id, cmd, 120*time.Second)
}

// UiResponse forwards the client's answer to a blocked extension dialog
// (extension_ui_request) back into the RPC child's stdin. The map must carry
// the dialog's "id" plus exactly one of "value", "confirmed", or
// "cancelled"; "type" is filled in here.
func (m *Manager) UiResponse(id string, resp map[string]any) error {
	p, err := m.get(id)
	if err != nil {
		return err
	}
	if _, ok := resp["id"].(string); !ok {
		return errors.New("ui response requires the dialog id")
	}
	resp["type"] = "extension_ui_response"
	data, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	if _, err := p.stdin.Write(append(data, '\n')); err != nil {
		return err
	}
	// The child has its answer; the record has to go with it, or the pane would keep
	// offering a question that is already closed.
	if id, ok := resp["id"].(string); ok {
		m.forgetDialog(p.SessionID, id)
	}
	return nil
}

func (m *Manager) Abort(id string) (*Response, error) {
	resp, err := m.Command(id, map[string]any{"type": "abort"}, 15*time.Second)
	if err == nil {
		m.setStatus(id, "idle")
	}
	return resp, err
}

/**
 * rememberDialog keeps a copy of a pending ctx.ui request.
 *
 * The id is the child's own, and it is also what a client must echo back in
 * extension_ui_response — so a record without one is a question nobody could answer
 * even if they could see it. Those are still broadcast (a client may render it from
 * the frame) but not stored, rather than stored under a key no response can name.
 */
func (m *Manager) rememberDialog(sessionID string, line []byte) {
	var rec struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(line, &rec); err != nil || rec.ID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pendingDialogs[sessionID] == nil {
		m.pendingDialogs[sessionID] = map[string]json.RawMessage{}
	}
	m.pendingDialogs[sessionID][rec.ID] = json.RawMessage(append([]byte(nil), line...))
}

func (m *Manager) forgetDialog(sessionID, dialogID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.pendingDialogs[sessionID], dialogID)
	if len(m.pendingDialogs[sessionID]) == 0 {
		delete(m.pendingDialogs, sessionID)
	}
}

// PendingDialogs returns the ctx.ui requests this session asked for and has not been
// answered — newest surface for a window that was not connected when the agent asked.
func (m *Manager) PendingDialogs(sessionID string) []json.RawMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	byID := m.pendingDialogs[sessionID]
	if len(byID) == 0 {
		return nil
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids) // a stable order is what makes the route testable
	out := make([]json.RawMessage, 0, len(ids))
	for _, id := range ids {
		out = append(out, byID[id])
	}
	return out
}

// Stop requests an orderly shutdown (stdin EOF + SIGTERM) and stops tailing.
func (m *Manager) Stop(id string) error {
	p, err := m.get(id)
	if err != nil {
		return err
	}
	m.tails.Unwatch(id)
	p.stdin.Close()
	go func() {
		time.Sleep(6 * time.Second)
		if p.running() {
			p.cmd.Process.Kill()
		}
	}()
	return nil
}

func (m *Manager) IsHosted(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.procs[id]
	return ok
}

func (m *Manager) readLoop(p *Proc) {
	scanner := bufio.NewScanner(p.stdout)
	scanner.Buffer(make([]byte, 8*1024*1024), 8*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var rec struct {
			Type   string `json:"type"`
			ID     string `json:"id"`
			Delta  string `json:"delta"`
			Source string `json:"source"`
			// tool_execution_* (activity states) — see activity.go
			ToolName string          `json:"toolName"`
			Args     json.RawMessage `json:"args"`
		}
		if err := json.Unmarshal(line, &rec); err != nil {
			continue
		}
		switch rec.Type {
		case "response":
			var r Response
			if json.Unmarshal(line, &r) != nil {
				continue
			}
			if r.ID != "" {
				p.mu.Lock()
				ch := p.pending[r.ID]
				delete(p.pending, r.ID)
				p.mu.Unlock()
				if ch != nil {
					ch <- &r
				}
			}
		case "message_update":
			var upd struct {
				AssistantMessageEvent struct {
					Type  string `json:"type"`
					Delta string `json:"delta"`
				} `json:"assistantMessageEvent"`
			}
			if json.Unmarshal(line, &upd) == nil && upd.AssistantMessageEvent.Type == "text_delta" {
				m.hub.Broadcast(hub.NewEvent("delta", p.SessionID,
					map[string]string{"text": upd.AssistantMessageEvent.Delta}))
			}
		case "tool_execution_start", "tool_execution_end":
			m.noteActivity(p, activityFor(rec.Type, rec.ToolName, rec.Args))
		case "agent_start":
			m.setStatus(p.SessionID, "running")
			m.noteActivity(p, activityFor("agent_start", "", nil))
		case "agent_settled":
			m.setStatus(p.SessionID, "idle")
			m.clearActivity(p)
			m.hub.Broadcast(hub.NewEvent("agent_settled", p.SessionID, nil))
			if m.OnTurnSettled != nil {
				id := p.SessionID
				go m.OnTurnSettled(id)
			}
			// The turn freed the session: deliver prompts queued behind a
			// compaction (auto-compaction ends here, unlike /compact).
			go m.flushQueued(p.SessionID)
		case "extension_ui_request":
			// Relay the whole record (method, id, title, options, …) so remote
			// clients can render ctx.ui dialogs; dialogs block until a client
			// POSTs an extension_ui_response via UiResponse.
			m.hub.Broadcast(hub.NewEvent("session_ui", p.SessionID, json.RawMessage(line)))
			m.rememberDialog(p.SessionID, line)
		}
	}
	if err := scanner.Err(); err != nil {
		log.Printf("hosted %s stdout: %v", p.SessionID, err)
	}
}

func (m *Manager) waitExit(p *Proc) {
	err := p.cmd.Wait()
	p.mu.Lock()
	p.alive = false
	for _, ch := range p.pending {
		close(ch)
	}
	p.pending = map[string]chan *Response{}
	p.mu.Unlock()

	m.mu.Lock()
	delete(m.procs, p.SessionID)
	// Nothing can answer a dialog whose child has exited, and a pane that still shows
	// one would be offering a button that does nothing.
	delete(m.pendingDialogs, p.SessionID)
	m.mu.Unlock()
	m.tails.Unwatch(p.SessionID)

	status := "exited"
	if m.stopping.Load() {
		// Daemon restart (deploy, self-update, reboot): preserve mid-turn
		// state so ResumeAll knows to re-trigger the interrupted turn —
		// downgrading to "idle" here was what turned restarts into
		// vanishing replies.
		if cur, _ := m.db.GetSession(p.SessionID); cur != nil && cur.Status == "running" {
			status = "running"
		} else {
			status = "idle"
		}
	}
	m.setStatus(p.SessionID, status)
	// protocol-v2 §4: a worktree is disposable. server.go is frozen for this
	// build, so session deletion is noticed here — after a delete the row is
	// gone (purge) or "closed" (archive). A child that never ran at all is
	// caught by the PruneWorktrees sweep in ResumeAll.
	if s, _ := m.db.GetSession(p.SessionID); s == nil || s.Status == "closed" {
		m.RemoveWorktree(p.SessionID)
	}
	if err != nil {
		log.Printf("hosted %s exited: %v", p.SessionID, err)
	}
}

// RunningCount returns how many hosted agents are mid-turn (status
// "running"), including any blocked on an unattended dialog. Restart
// schedulers (piduxd-deploy, self-update) drain on this so the agent
// turn that triggered the restart — usually a `piduxd-deploy` bash call
// inside that very turn — is not cut off; the session settles to idle
// once the agent finishes speaking.
func (m *Manager) RunningCount() int {
	sess, err := m.db.ListSessions(nil)
	if err != nil {
		return 1 // fail safe: assume busy, the timeout will fire eventually
	}
	n := 0
	for _, s := range sess {
		if s.Mode == "hosted" && !s.Archived && s.Status == "running" {
			n++
		}
	}
	return n
}

// Shutdown stops all hosted processes.
func (m *Manager) Shutdown() {
	m.stopping.Store(true)
	m.mu.Lock()
	ids := make([]string, 0, len(m.procs))
	for id := range m.procs {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	for _, id := range ids {
		m.Stop(id)
	}
	time.Sleep(500 * time.Millisecond)
}
