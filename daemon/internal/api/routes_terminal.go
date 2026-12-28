package api

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

// Remote terminals (requirements A7). A `pidux://` folder is on another machine, and the one thing a
// thin client must never do is hand that folder a shell from the machine you are sitting at — it
// edits the wrong files while looking like the right one. So the daemon owns the pty, the client
// owns the drawing, and the frames between them are bytes.

// terminalOutputRing is how much recent output a reattach replays. A window reload should not blank
// a shell that has been building an answer — the same promise the rest of the product makes about
// disposable windows — and 64 KB is more than a screenful of scrollback while staying a number a
// long-lived daemon can hold for dozens of terminals.
const terminalOutputRing = 64 << 10

// allowedShells is the trust boundary. The request crosses a network, so the client does not get to
// name a program: a bare name from this set, resolved by the daemon. A path — relative or absolute
// — is a refusal, not a spawn.
var allowedShells = map[string]bool{"sh": true, "bash": true, "zsh": true, "fish": true}

const (
	terminalMinGeom = 1
	terminalMaxGeom = 1000
)

type terminal struct {
	id    string
	cwd   string
	shell string
	cols  int
	rows  int

	master *os.File
	cmd    *exec.Cmd

	mu       sync.Mutex
	ring     []byte
	attached *websocket.Conn
	// detachedAt is when the last window let go. Reaping counts from here, not from creation,
	// because a terminal that has been typed in for eight hours is not "old" — one that nobody has
	// looked at since the tab closed is.
	detachedAt time.Time
	exited     bool
	exitCode   int
	writeMu    sync.Mutex
	// paused is set while an attach is replaying the ring, so the pump cannot slip a newer chunk
	// in front of the older bytes still being written; pausedBytes counts what arrived meanwhile so
	// finishReplay can deliver it after the snapshot instead of losing it.
	paused      bool
	pausedBytes int
}

type terminalManager struct {
	mu        sync.Mutex
	byID      map[string]*terminal
	reaperGen int

	// ioTickets maps a minted ticket to the terminal it opens. Its own lock: a dial asks the ticket
	// question, not the table question, and the two must not queue behind each other.
	ticketMu  sync.Mutex
	ioTickets map[string]terminalTicket

	// The reaper's knobs live behind their own lock rather than on Server, because the sweep reads
	// them on a timer and a test (or a future settings route) writes them. Untyped fields read
	// across goroutines is a data race, and `go test -race` said so the first time.
	timingMu sync.Mutex
	idle     time.Duration
	interval time.Duration
}

func newTerminalManager() *terminalManager {
	return &terminalManager{
		byID:      map[string]*terminal{},
		ioTickets: map[string]terminalTicket{},
		idle:      30 * time.Minute,
		interval:  15 * time.Second,
	}
}

// mintTicket hands out a random, terminal-scoped key for one io handshake. crypto/rand, because a
// guessable ticket is the bearer token back again through a side door.
func (tm *terminalManager) mintTicket(terminalID string) (string, time.Time, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", time.Time{}, err
	}
	ticket := hex.EncodeToString(buf)
	expires := time.Now().Add(terminalTicketTTL)
	tm.ticketMu.Lock()
	tm.ioTickets[ticket] = terminalTicket{terminalID: terminalID, expires: expires}
	tm.ticketMu.Unlock()
	return ticket, expires, nil
}

// redeemTicket consumes a ticket: the first successful validation deletes it, so a second dial
// with the same string — someone who lifted it off a proxy log mid-handshake — is refused. A wrong
// ticket (unknown, expired, or minted for another terminal) is refused the same way, and a ticket
// redeemed against the wrong terminal is consumed anyway rather than left for a retry.
func (tm *terminalManager) redeemTicket(ticket, terminalID string) bool {
	if ticket == "" {
		return false
	}
	now := time.Now()
	tm.ticketMu.Lock()
	defer tm.ticketMu.Unlock()
	// Expired entries die on redemption as well as at mint: a daemon that mints once and never
	// again must not keep a dead ticket — or, read the other way, keep honouring one.
	for k, v := range tm.ioTickets {
		if now.After(v.expires) {
			delete(tm.ioTickets, k)
		}
	}
	t, ok := tm.ioTickets[ticket]
	if !ok {
		return false
	}
	delete(tm.ioTickets, ticket)
	return t.terminalID == terminalID && now.Before(t.expires)
}

// setTerminalReapTiming changes when detached shells are given back, and restarts the sweep so the
// new interval applies at once instead of after a production-length sleep.
func (s *Server) setTerminalReapTiming(idle, interval time.Duration) {
	tm := s.terminals
	tm.timingMu.Lock()
	tm.idle, tm.interval = idle, interval
	tm.timingMu.Unlock()
	s.startTerminalReaper()
}

// ---------- routes ----------

func (s *Server) registerTerminalRoutes(mux *http.ServeMux) {
	mux.Handle("POST /api/terminals", s.auth(s.handleTerminalCreate))
	mux.Handle("GET /api/terminals", s.auth(s.handleTerminalList))
	mux.Handle("DELETE /api/terminals/{id}", s.auth(s.handleTerminalDelete))
	mux.Handle("POST /api/terminals/{id}/resize", s.auth(s.handleTerminalResize))
	mux.Handle("POST /api/terminals/{id}/io-ticket", s.auth(s.handleTerminalIOTicket))
	mux.Handle("GET /api/terminals/{id}/io", s.authTicket(s.handleTerminalIO))
}

// ---------- io tickets ----------

// terminalTicketTTL is how long a minted io ticket stays valid. Its whole job is one WebSocket
// handshake — the client POSTs for a ticket and dials immediately — so fifteen seconds is many
// times a normal round trip, while a ticket that leaked into a proxy access log is worthless to
// whoever reads that log a minute later. A var for the same reason as terminalCap: a test proves
// expiry fires without sleeping a production lifetime.
var terminalTicketTTL = 15 * time.Second

type terminalTicket struct {
	terminalID string
	expires    time.Time
}

// authTicket guards the io websocket with a short-lived, single-use, terminal-scoped ticket from
// POST /api/terminals/{id}/io-ticket rather than the daemon's bearer token.
//
// This is the closed version of the shortcut that used to put the full daemon credential in a URL
// query: a browser WebSocket cannot set Authorization, so the token rode in `?token=`, onto the
// request line that nginx-on-NPM and Cloudflare Access write to their access logs. The ticket is
// scoped to one terminal, dies in seconds, and works once — a logged one buys an attacker nothing.
// Note this route accepts NOTHING but a ticket: not `?token=`, not an Authorization header. No
// fallback can be reintroduced quietly, because a fallback reopens the exact leak this closes.
// (/ws and /ext/ws still accept `?token=` — see the note on authWS in server.go.)
//
// Two refusals live here and only one of them is a wrong secret. A dial that presents no ticket at
// all — with or without the old `?token=` — is the URL shape of every pidux-ide packaged before the
// ticket client: it has never heard of io-ticket, so "bad token" would send a person regenerating a
// credential that was never the problem. That gets ioUpgradeRequired at 409 (the house "your request
// is well formed, this daemon's state refuses it", as in the resize refusal). A dial that does
// present a ticket and gets it wrong — forged, expired, spent, minted for another terminal — is the
// genuine wrong-secret case and stays a plain 401.
func (s *Server) authTicket(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ticket := r.URL.Query().Get("ticket")
		if ticket == "" {
			// Which old shape is dialing, for whoever is deciding when the skew is over. Never the
			// token value and never the query string: the daemon's journal must not carry a secret,
			// which is why logMiddleware logs path.Clean(r.URL.Path) instead of r.URL.
			shape := "no ticket at all"
			if r.URL.Query().Get("token") != "" {
				shape = "?token= (pre-ticket client)"
			}
			log.Printf("terminal io refused for %s: dialed %s — an updated pidux-ide is required", r.PathValue("id"), shape)
			writeErr(w, http.StatusConflict, ioUpgradeRequired)
			return
		}
		if !s.terminals.redeemTicket(ticket, r.PathValue("id")) {
			writeErr(w, http.StatusUnauthorized, "attach requires a fresh ?ticket= from POST /api/terminals/{id}/io-ticket")
			return
		}
		h(w, r)
	})
}

// ioUpgradeRequired names the fix in the client's own terms, because a bare 401 here read as "your
// token is wrong" while the token was fine — what was missing was a client that asks for a ticket.
const ioUpgradeRequired = "this daemon needs an updated pidux-ide to open a remote terminal: the io socket opens with a one-shot ?ticket= from POST /api/terminals/{id}/io-ticket and no longer accepts ?token= — update pidux-ide to a build that mints an io ticket"

func (s *Server) handleTerminalIOTicket(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.terminals.lookup(id) == nil {
		writeErr(w, http.StatusNotFound, "terminal not found")
		return
	}
	ticket, expires, err := s.terminals.mintTicket(id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not mint an io ticket")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ticket": ticket, "expires_at": expires.UTC().Format(time.RFC3339Nano)})
}

type terminalCreateRequest struct {
	Root    string `json:"root"`
	Session string `json:"session"`
	Shell   string `json:"shell"`
	// Pointers, not ints: a client whose window measured zero columns has a broken geometry and
	// should be told, while a client that said nothing at all should get the daemon's default.
	// Plain ints fold the two together and the bug is invisible from the outside.
	Cols *int `json:"cols"`
	Rows *int `json:"rows"`
}

// terminalCap is how many shells one daemon will own at once. Real use is a handful per person;
// the number is generous so it only ever fires on a leak or an attack, and a refusal is printed in
// the terminal rather than silently swallowed.
// A var only so a test can prove the ceiling fires without opening 64 shells; nothing in
// production ever writes it.
var terminalCap = 64

// terminalMaxTracked bounds how many terminal RECORDS the table holds at once, running or not.
// The running-only cap above is what a person deserves — a closed tab must not cost a slot — but
// on its own it leaves len(byID) unbounded until the 30-minute idle reaper gets there, and every
// corpse keeps its replay ring. A client stuck in a create→exit loop could therefore grow the
// daemon without limit while its terminal list looked nearly empty, which is the opposite of what
// a ceiling is for. Generous enough that nobody meets it by opening tabs; it exists to be hit by
// a loop, not a workflow. A var like terminalCap so a test can drive it low.
var terminalMaxTracked = 512

// terminalPingInterval is how often the daemon asks a window whether it is still there. A var for
// the same reason as the cap: a test proves the timeout drops a silent peer without waiting a
// minute and a half. Two missed intervals is the tolerance — one lost ping on a flaky link should
// not cost anyone their terminal.
var terminalPingInterval = 30 * time.Second

// terminalDirAuthorized is the FSRoots question asked the way the filesystem routes ask it —
// canonicalised on both sides, prefix or equal — so the two surfaces cannot drift on what "served"
// means. Empty roots mean nothing is served, as everywhere else.
func (s *Server) terminalDirAuthorized(dir string) bool {
	if len(s.cfg.FSRoots) == 0 {
		return false
	}
	canon, err := canonicalDir(dir)
	if err != nil {
		return false
	}
	for _, allowed := range s.cfg.FSRoots {
		ac, err := canonicalDir(allowed)
		if err != nil {
			continue
		}
		if canon == ac || strings.HasPrefix(canon, ac+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func (s *Server) handleTerminalCreate(w http.ResponseWriter, r *http.Request) {
	var body terminalCreateRequest
	// A cap, not a size: this route execs, and an authenticated 400 MB body should cost a read of
	// a few bytes, not the daemon's memory. The fs routes do the same.
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	// The directory guard is the filesystem's own: resolveRoot already refuses a session with no
	// cwd, a path outside FSRoots, and a path that cannot be canonicalised, and its tests say so.
	// Feeding the body's fields into the query is the lazy way to reuse it verbatim instead of
	// writing a second gate that can drift from the first.
	q := r.URL.Query()
	if strings.TrimSpace(body.Session) != "" {
		q.Set("session", body.Session)
	}
	if strings.TrimSpace(body.Root) != "" {
		q.Set("root", body.Root)
	}
	probe := r.Clone(r.Context())
	probe.URL.RawQuery = q.Encode()
	dir, ok := s.resolveRoot(w, probe, body.Root)
	if !ok {
		return
	}
	// resolveRoot answers "where does that session live" from the database without consulting
	// FSRoots — a door that predates terminals. A shell is the widest thing anybody can do with a
	// directory, so the terminal asks the roots question itself rather than inheriting the one
	// route that was written for reads. Without this, tightening FSRoots tightens files and leaves
	// every adopted session's cwd shello-able, and protocol-v2 §6 would be describing a promise the
	// code does not keep.
	if !s.terminalDirAuthorized(dir) {
		writeErr(w, http.StatusForbidden, "that directory is outside the configured roots")
		return
	}
	// First the table, then the slots: a finished shell owns no pty and no process, so it must not
	// deny anybody a working terminal — but it must not be free forever either. Make room by
	// forgetting the corpses the reaper would forget in half an hour anyway, oldest death first, and
	// only refuse if even that is not enough (a daemon full of shells that are still RUNNING).
	if n := s.terminals.tracked(); n >= terminalMaxTracked {
		s.terminals.forgetFinished(n - terminalMaxTracked + 1)
	}
	if n := s.terminals.tracked(); n >= terminalMaxTracked {
		writeErr(w, http.StatusServiceUnavailable, fmt.Sprintf(
			"this daemon is still holding %d finished terminals; close a tab or wait for them to be forgotten", n))
		return
	}
	// A ceiling, because this daemon is meant to sit on a box for months and every shell costs a
	// pty, a process and a few goroutines. A buggy or hostile client that opens terminals and never
	// closes them should run into a refusal, not into the machine.
	if s.terminals.live() >= terminalCap {
		writeErr(w, http.StatusServiceUnavailable, fmt.Sprintf("this daemon already has %d terminals running — close one and try again", terminalCap))
		return
	}
	shell, err := resolveShellName(body.Shell)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	cols, rows := 120, 30
	if body.Cols != nil {
		cols = *body.Cols
	}
	if body.Rows != nil {
		rows = *body.Rows
	}
	if err := checkGeometry(cols, rows); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	t, err := s.terminals.start(dir, shell, cols, rows)
	if err != nil {
		// Whatever the platform or the fork said, the client needs a message it can show rather
		// than a terminal that silently never appears.
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": t.id, "cwd": t.cwd, "shell": t.shell, "cols": t.cols, "rows": t.rows,
	})
}

func (s *Server) handleTerminalList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"terminals": s.terminals.list()})
}

func (s *Server) handleTerminalDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.terminals.lookup(id) == nil {
		writeErr(w, http.StatusNotFound, "terminal not found")
		return
	}
	s.terminals.stop(id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

type terminalResizeRequest struct {
	Cols int `json:"cols"`
	Rows int `json:"rows"`
}

func (s *Server) handleTerminalResize(w http.ResponseWriter, r *http.Request) {
	var body terminalResizeRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	t := s.terminals.lookup(r.PathValue("id"))
	if t == nil {
		writeErr(w, http.StatusNotFound, "terminal not found")
		return
	}
	if err := checkGeometry(body.Cols, body.Rows); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := t.resize(body.Cols, body.Rows); err != nil {
		if errors.Is(err, errTerminalGone) {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cols": body.Cols, "rows": body.Rows})
}

var terminalUpgrader = websocket.Upgrader{
	CheckOrigin: func(*http.Request) bool { return true },
}

func (s *Server) handleTerminalIO(w http.ResponseWriter, r *http.Request) {
	t := s.terminals.lookup(r.PathValue("id"))
	if t == nil {
		writeErr(w, http.StatusNotFound, "terminal not found")
		return
	}
	conn, err := terminalUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	if !t.attach(conn) {
		// The shell already left; say so and hang up rather than holding a tab that can never
		// produce another byte.
		// sendControlTo, not sendControl: this is the path where `attach` refused to make conn
		// the screen, so `t.attached` is nil (and `wait` nil'd it when the child left). The
		// generic sender no-ops on nil and the frame vanishes — the socket closes silently and
		// the person reloading a dead tab cannot tell "the shell ended with code 1" from "the
		// network dropped". That is the difference between a message and a mystery.
		_ = t.sendControlTo(conn, map[string]any{"type": "exit", "code": t.code()})
		conn.Close()
		return
	}
	// The replay is written; the shell may keep printing now.
	t.finishReplay(conn)
	if exited := t.exitedNow(); exited {
		_ = t.sendControlTo(conn, map[string]any{"type": "exit", "code": t.code()})
		conn.Close()
		t.detach(conn)
		return
	}

	defer func() {
		t.detach(conn)
		conn.Close()
	}()
	// Inbound: JSON control frames (input, resize) and bare binary for raw keystrokes. Binary in
	// both directions for keystrokes means a client that does not care about framing still works.
	// Keepalive. A laptop whose Wi-Fi died mid-session holds a connection that is neither open nor
	// closed: its keystrokes go nowhere, its window never finds out, and the person types into a
	// terminal that stopped existing hours ago while the daemon pins a pty and a goroutine open for
	// the 24 h read deadline. Ping, expect a pong, and let the read time out — the loop ends,
	// detach runs, and the client's own reconnect path gets to do its job.
	// Read the interval once: the handlers below outlive this function's stack frame, and a test
	// (or a future reload path) may be assigning the global while they run — the race detector
	// caught exactly that on the first cut.
	interval := terminalPingInterval
	_ = conn.SetReadDeadline(time.Now().Add(3 * interval))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(3 * interval))
	})
	stopPing := make(chan struct{})
	defer close(stopPing)
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopPing:
				return
			case <-ticker.C:
				// WriteControl, not WriteMessage: gorilla serialises control frames on its own and
				// lets them go out alongside a data frame, so the ping does not queue behind (or
				// corrupt) output. The deadline is the point — a peer that is not reading must not
				// be able to park this goroutine either.
				_ = conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(terminalWriteTimeout))
			}
		}
	}()

	for {
		typ, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if typ == websocket.BinaryMessage {
			if _, err := t.master.Write(data); err != nil {
				return
			}
			continue
		}
		var frame struct {
			Type string `json:"type"`
			Data string `json:"data"`
			B64  string `json:"data_base64"`
			Cols int    `json:"cols"`
			Rows int    `json:"rows"`
		}
		if err := json.Unmarshal(data, &frame); err != nil {
			continue
		}
		switch frame.Type {
		case "input":
			payload := []byte(frame.Data)
			if frame.B64 != "" {
				decoded, err := base64.StdEncoding.DecodeString(frame.B64)
				if err != nil {
					_ = t.sendControlTo(conn, map[string]any{"type": "error", "error": "bad data_base64"})
					continue
				}
				payload = decoded
			}
			if _, err := t.master.Write(payload); err != nil {
				return
			}
		case "resize":
			if err := checkGeometry(frame.Cols, frame.Rows); err != nil {
				_ = t.sendControlTo(conn, map[string]any{"type": "error", "error": err.Error()})
				continue
			}
			if err := t.resize(frame.Cols, frame.Rows); err != nil {
				_ = t.sendControlTo(conn, map[string]any{"type": "error", "error": err.Error()})
			}
		case "ping":
			_ = t.sendControlTo(conn, map[string]any{"type": "pong"})
		}
	}
}

// ---------- policy, separately testable ----------

func resolveShellName(raw string) (string, error) {
	name := strings.ToLower(strings.TrimSpace(raw))
	if name == "" {
		// No client-supplied name: the daemon's own preference, and only if it is one of ours.
		name = strings.ToLower(filepath.Base(os.Getenv("SHELL")))
		if !allowedShells[name] {
			name = "sh"
		}
	}
	if !allowedShells[name] {
		return "", fmt.Errorf("shell %q is not one of sh, bash, zsh, fish", raw)
	}
	if _, err := exec.LookPath(name); err != nil {
		return "", fmt.Errorf("shell %q is not installed on this host", name)
	}
	return name, nil
}

func checkGeometry(cols, rows int) error {
	if cols < terminalMinGeom || cols > terminalMaxGeom {
		return fmt.Errorf("cols must be between %d and %d", terminalMinGeom, terminalMaxGeom)
	}
	if rows < terminalMinGeom || rows > terminalMaxGeom {
		return fmt.Errorf("rows must be between %d and %d", terminalMinGeom, terminalMaxGeom)
	}
	return nil
}

// ---------- manager ----------

func (m *terminalManager) start(cwd, shell string, cols, rows int) (*terminal, error) {
	master, slavePath, err := openPTY(cols, rows)
	if err != nil {
		return nil, err
	}
	cmd, err := startTerminalChild(shell, cwd, slavePath)
	if err != nil {
		master.Close()
		return nil, err
	}
	t := &terminal{
		id: uuid.NewString(), cwd: cwd, shell: shell, cols: cols, rows: rows,
		master: master, cmd: cmd, detachedAt: time.Now(),
	}
	m.mu.Lock()
	m.byID[t.id] = t
	m.mu.Unlock()

	go t.pumpOutput()
	go t.wait()
	return t, nil
}

func (m *terminalManager) lookup(id string) *terminal {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.byID[id]
}

func (m *terminalManager) stop(id string) {
	if t := m.lookup(id); t != nil {
		m.mu.Lock()
		delete(m.byID, id)
		m.mu.Unlock()
		t.kill()
	}
}

// errTerminalGone is the difference between a 409 the client can explain and a 500 that makes
// the daemon look broken for something the person did themselves.
var errTerminalGone = errors.New("this terminal has already finished")

// live counts the shells that are actually running. An exited one owns neither a pty nor a process
// — `wait` closed the master — so it must not consume a slot: the ceiling exists to stop the box
// being buried in live shells, not to punish a person for a week of closed tabs. Finished shells
// are forgotten by the reaper on the idle clock.
func (m *terminalManager) live() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, t := range m.byID {
		t.mu.Lock()
		running := !t.exited
		t.mu.Unlock()
		if running {
			n++
		}
	}
	return n
}

func (m *terminalManager) list() []map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]map[string]any, 0, len(m.byID))
	for _, t := range m.byID {
		t.mu.Lock()
		out = append(out, map[string]any{
			"id": t.id, "cwd": t.cwd, "shell": t.shell, "cols": t.cols, "rows": t.rows,
			"exited": t.exited, "attached": t.attached != nil,
		})
		t.mu.Unlock()
	}
	return out
}

// reap gives back the ptys of terminals nobody came back to. shortcut: the limit is wall-clock
// detachment only — a terminal whose window is minimised for the limit is killed too, which is the
// right trade against a daemon that quietly accumulates shells on somebody's box. Upgrade when a
// liveness ping from the client can tell "minimised" from "gone".
// tracked counts every record the table holds, running or finished. The cap on live shells is not
// a bound on memory: a finished shell is no longer counted there but still keeps its row and its
// replay ring until the reaper collects it.
func (m *terminalManager) tracked() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.byID)
}

// forgetFinished drops the n oldest shells that have exited and have nobody watching, oldest
// death first — the same set, and the same m.mu→t.mu order, the reaper uses, just early and under
// pressure. What it costs the person is the scrollback of a tab they already closed: a finished
// shell cannot be typed into, and its exit code was delivered the moment it left.
func (m *terminalManager) forgetFinished(n int) {
	if n <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for n > 0 {
		var oldest *terminal
		var oldestID string
		for id, t := range m.byID {
			t.mu.Lock()
			eligible := t.exited && t.attached == nil
			detached := t.detachedAt
			t.mu.Unlock()
			if !eligible {
				continue
			}
			if oldest == nil || detached.Before(oldest.detachedAt) {
				oldest, oldestID = t, id
			}
		}
		if oldest == nil {
			return // nothing finished left to forget; the caller decides whether to refuse
		}
		delete(m.byID, oldestID)
		n--
	}
}

func (m *terminalManager) reap(now time.Time, idle time.Duration) {
	if idle <= 0 {
		idle = 30 * time.Minute
	}
	m.mu.Lock()
	var doomed []*terminal
	for id, t := range m.byID {
		t.mu.Lock()
		// A finished shell is reaped on the same clock as a detached one — `wait` stamps
		// detachedAt when the child leaves — because the ring and the list entry are the only
		// things it still owns (the pty and the process are gone), and "nobody has looked at it for
		// 30 minutes" is exactly the right moment to let them go. Skipping exited terminals instead
		// made them immortal: after enough crashed windows the cap refused every new shell with
		// "close one", while the list the person could see looked empty.
		gone := t.attached == nil && !t.detachedAt.IsZero() && now.Sub(t.detachedAt) >= idle
		t.mu.Unlock()
		if gone {
			doomed = append(doomed, t)
			delete(m.byID, id)
		}
	}
	m.mu.Unlock()
	for _, t := range doomed {
		t.kill()
	}
}

// startTerminalReaper runs the sweep. Re-calling it restarts the loop, which is what lets a test set
// an aggressive interval instead of waiting out production's.
func (s *Server) startTerminalReaper() {
	s.terminals.mu.Lock()
	s.terminals.reaperGen++
	gen := s.terminals.reaperGen
	s.terminals.mu.Unlock()
	go func() {
		for {
			s.terminals.timingMu.Lock()
			interval := s.terminals.interval
			s.terminals.timingMu.Unlock()
			if interval <= 0 {
				interval = 15 * time.Second
			}
			time.Sleep(interval)
			s.terminals.mu.Lock()
			current := s.terminals.reaperGen == gen
			s.terminals.mu.Unlock()
			if !current {
				return
			}
			s.terminals.timingMu.Lock()
			idle := s.terminals.idle
			s.terminals.timingMu.Unlock()
			s.terminals.reap(time.Now(), idle)
		}
	}()
}

// ---------- terminal ----------

func (t *terminal) attach(conn *websocket.Conn) bool {
	// The write mutex is held across the whole replay: the pump takes the same mutex before the
	// state lock, so nothing it reads can reach the socket while older bytes are still being
	// written. Reload the window in the middle of a build and this is the difference between a
	// shell that scrolls back in order and one that interleaves two moments.
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	t.mu.Lock()
	if t.exited {
		t.mu.Unlock()
		return false
	}
	var replay []byte
	if len(t.ring) > 0 {
		replay = append([]byte(nil), t.ring...)
	}
	old := t.attached
	t.attached = conn
	t.paused = true
	t.pausedBytes = 0
	t.detachedAt = time.Time{}
	t.mu.Unlock()
	if old != nil && old != conn {
		// The window before this one is no longer the screen. Left open, it stays a live input
		// channel that shows nothing: its person types blind into a shell whose output went
		// elsewhere, and its detach later no-ops because it is no longer the attached one.
		_ = old.Close()
	}
	if len(replay) > 0 {
		if err := writeNow(conn, websocket.BinaryMessage, replay); err != nil {
			t.mu.Lock()
			t.paused = false
			t.mu.Unlock()
		}
	}
	return true
}

// finishReplay releases the pump and delivers whatever the shell printed while the replay was
// being written, so those bytes arrive after the snapshot rather than being lost or — worse,
// because it reads like the shell repeated itself — arriving in front of it.
func (t *terminal) finishReplay(conn *websocket.Conn) {
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	t.mu.Lock()
	if t.attached != conn {
		t.paused = false
		t.mu.Unlock()
		return
	}
	n := t.pausedBytes
	t.pausedBytes = 0
	t.paused = false
	var tail []byte
	if n > 0 && len(t.ring) > 0 {
		if n > len(t.ring) {
			n = len(t.ring)
		}
		tail = append([]byte(nil), t.ring[len(t.ring)-n:]...)
	}
	t.mu.Unlock()
	if len(tail) > 0 {
		_ = writeNow(conn, websocket.BinaryMessage, tail)
	}
}

func (t *terminal) detach(conn *websocket.Conn) {
	t.mu.Lock()
	if t.attached == conn {
		t.attached = nil
		t.detachedAt = time.Now()
	}
	t.mu.Unlock()
}

func (t *terminal) exitedNow() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.exited
}

func (t *terminal) code() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.exitCode
}

func (t *terminal) resize(cols, rows int) error {
	// Refuse once the child is gone. `wait` closed the master, and os.File.Fd() on a closed file
	// returns 0 - so the ioctl below lands on the daemon's own stdin, and once that descriptor
	// number has been recycled by an unrelated open, on some other terminal's master. A resize
	// that silently changes a DIFFERENT window's geometry is untraceable from the client.
	t.mu.Lock()
	gone := t.exited
	t.mu.Unlock()
	if gone {
		return errTerminalGone
	}
	if err := resizePTY(t.master, cols, rows); err != nil {
		return err
	}
	t.mu.Lock()
	t.cols, t.rows = cols, rows
	t.mu.Unlock()
	return nil
}

// terminalWriteTimeout bounds one frame's write. A client that stops reading must cost itself a
// terminal, never cost the shell its ability to run: with no deadline, gorilla blocks on the
// socket buffer, the pump stops draining the master, the kernel's pty buffer fills, and the
// program blocks on write — a half-open laptop on Wi-Fi would freeze a shell for everyone,
// including the window that attaches next. The filesystem watch socket already behaves this way.
const terminalWriteTimeout = 5 * time.Second

func writeNow(conn *websocket.Conn, kind int, data []byte) error {
	_ = conn.SetWriteDeadline(time.Now().Add(terminalWriteTimeout))
	return conn.WriteMessage(kind, data)
}

// deliver records the bytes and hands them to whoever is looking. writeMu is taken before the
// state lock and held across both, which is the whole ordering guarantee: see attach.
func (t *terminal) deliver(data []byte) {
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	t.mu.Lock()
	t.ring = append(t.ring, data...)
	if len(t.ring) > terminalOutputRing {
		t.ring = append([]byte(nil), t.ring[len(t.ring)-terminalOutputRing:]...)
	}
	if t.paused {
		t.pausedBytes += len(data)
		t.mu.Unlock()
		return
	}
	conn := t.attached
	t.mu.Unlock()
	if conn == nil {
		return
	}
	if err := writeNow(conn, websocket.BinaryMessage, data); err != nil {
		t.dropIfAttached(conn)
	}
}

// dropIfAttached hangs up on a reader that could not take a frame, and only if it is still the
// screen — a stale attach must not close whoever replaced it. Its read loop ends, detach runs,
// the shell keeps running and the next window gets the ring.
func (t *terminal) dropIfAttached(conn *websocket.Conn) {
	t.mu.Lock()
	mine := t.attached == conn
	t.mu.Unlock()
	if mine {
		_ = conn.Close()
	}
}

func (t *terminal) sendControl(m map[string]any) error {
	t.mu.Lock()
	conn := t.attached
	t.mu.Unlock()
	return t.sendControlTo(conn, m)
}

func (t *terminal) sendControlTo(conn *websocket.Conn, m map[string]any) error {
	if conn == nil {
		return nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	return writeNow(conn, websocket.TextMessage, b)
}

// pumpOutput reads the master for the terminal's whole life, not the connection's: output produced
// while no window is attached still lands in the ring, which is what makes a reload not a lost
// shell. The read returns EIO once the child is gone and the last slave handle is closed.
func (t *terminal) pumpOutput() {
	buf := make([]byte, 32<<10)
	for {
		n, err := t.master.Read(buf)
		if n > 0 {
			t.deliver(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

func (t *terminal) wait() {
	err := t.cmd.Wait()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			code = -1
		}
	}
	t.mu.Lock()
	t.exited = true
	t.exitCode = code
	conn := t.attached
	t.attached = nil
	t.detachedAt = time.Now()
	t.mu.Unlock()
	_ = t.sendControlTo(conn, map[string]any{"type": "exit", "code": code})
	_ = t.master.Close()
}

func (t *terminal) kill() {
	if t.cmd != nil && t.cmd.Process != nil {
		_ = t.cmd.Process.Kill()
	}
	_ = t.master.Close()
}
