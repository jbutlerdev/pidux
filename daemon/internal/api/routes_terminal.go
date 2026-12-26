package api

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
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
}

type terminalManager struct {
	mu        sync.Mutex
	byID      map[string]*terminal
	reaperGen int

	// The reaper's knobs live behind their own lock rather than on Server, because the sweep reads
	// them on a timer and a test (or a future settings route) writes them. Untyped fields read
	// across goroutines is a data race, and `go test -race` said so the first time.
	timingMu sync.Mutex
	idle     time.Duration
	interval time.Duration
}

func newTerminalManager() *terminalManager {
	return &terminalManager{
		byID:     map[string]*terminal{},
		idle:     30 * time.Minute,
		interval: 15 * time.Second,
	}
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
	mux.Handle("GET /api/terminals/{id}/io", s.authWS(s.handleTerminalIO))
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

func (s *Server) handleTerminalCreate(w http.ResponseWriter, r *http.Request) {
	var body terminalCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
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
	replay, ok := t.attach(conn)
	if !ok {
		// The shell already left; say so and hang up rather than holding a tab that can never
		// produce another byte.
		_ = t.sendControl(map[string]any{"type": "exit", "code": t.code()})
		conn.Close()
		return
	}
	for _, chunk := range replay {
		if err := t.writeBinary(chunk); err != nil {
			break
		}
	}
	if exited := t.exitedNow(); exited {
		_ = t.sendControl(map[string]any{"type": "exit", "code": t.code()})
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
	for {
		_ = conn.SetReadDeadline(time.Now().Add(24 * time.Hour))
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
func (m *terminalManager) reap(now time.Time, idle time.Duration) {
	if idle <= 0 {
		idle = 30 * time.Minute
	}
	m.mu.Lock()
	var doomed []*terminal
	for id, t := range m.byID {
		t.mu.Lock()
		gone := t.attached == nil && !t.exited && !t.detachedAt.IsZero() && now.Sub(t.detachedAt) >= idle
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

func (t *terminal) attach(conn *websocket.Conn) ([][]byte, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.exited {
		return nil, false
	}
	var replay [][]byte
	if len(t.ring) > 0 {
		b := append([]byte(nil), t.ring...)
		replay = [][]byte{b}
	}
	t.attached = conn
	t.detachedAt = time.Time{}
	return replay, true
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
	if err := resizePTY(t.master, cols, rows); err != nil {
		return err
	}
	t.mu.Lock()
	t.cols, t.rows = cols, rows
	t.mu.Unlock()
	return nil
}

func (t *terminal) writeBinary(data []byte) error {
	t.mu.Lock()
	conn := t.attached
	t.mu.Unlock()
	if conn == nil {
		return nil
	}
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	return conn.WriteMessage(websocket.BinaryMessage, data)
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
	return conn.WriteMessage(websocket.TextMessage, b)
}

// pumpOutput reads the master for the terminal's whole life, not the connection's: output produced
// while no window is attached still lands in the ring, which is what makes a reload not a lost
// shell. The read returns EIO once the child is gone and the last slave handle is closed.
func (t *terminal) pumpOutput() {
	buf := make([]byte, 32<<10)
	for {
		n, err := t.master.Read(buf)
		if n > 0 {
			t.mu.Lock()
			t.ring = append(t.ring, buf[:n]...)
			if len(t.ring) > terminalOutputRing {
				t.ring = append([]byte(nil), t.ring[len(t.ring)-terminalOutputRing:]...)
			}
			t.mu.Unlock()
			_ = t.writeBinary(buf[:n])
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
