// Package lsp is the protocol-v2 §2 remote language-server multiplexer: one
// pooled child process per (absolute cmd, canonical cwd), many websocket
// clients speaking bare JSON-RPC through it.
package lsp

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jbutlerdev/pidux/daemon/internal/hosted"
)

// ErrBadReq marks a client-caused ensure failure (missing binary/cwd) → 400.
var ErrBadReq = errors.New("bad lsp request")

// Pool keys live language servers by (abs(cmd), canonical cwd) — per the
// contract args are NOT part of the key.
type Pool struct {
	mu    sync.Mutex
	procs map[string]*proc

	// idleTimeout/killGrace are injectable so tests never sleep 5 minutes.
	idleTimeout time.Duration
	killGrace   time.Duration
	// keepalive is how often an idle LSP socket gets a data frame; see
	// writePump for why a control ping is not enough.
	keepalive time.Duration
}

func NewPool() *Pool {
	return &Pool{procs: map[string]*proc{}, idleTimeout: 5 * time.Minute, killGrace: 5 * time.Second, keepalive: 30 * time.Second}
}

type EnsureReq struct {
	Cmd       string   `json:"cmd"`
	Args      []string `json:"args"`
	Cwd       string   `json:"cwd"`
	Languages []string `json:"languages"`
}

// EnsureResp echoes `languages` back rather than dropping them: §2's ensure
// response carries them, and it is the client's copy of what it asked the
// pooled server to serve — do not delete it as unused.
type EnsureResp struct {
	LSPID     string   `json:"lsp_id"`
	Reused    bool     `json:"reused"`
	Languages []string `json:"languages"`
}

// --- pool ------------------------------------------------------------------

func resolveCmd(cmd string) (string, error) {
	abs := cmd
	if !filepath.IsAbs(abs) {
		found, err := exec.LookPath(abs)
		if err != nil {
			return "", fmt.Errorf("%w: language server not found: %s", ErrBadReq, cmd)
		}
		abs = found
	}
	if abs, err := filepath.Abs(abs); err == nil {
		cmd = abs
	}
	if real, err := filepath.EvalSymlinks(cmd); err == nil {
		cmd = real
	}
	if st, err := os.Stat(cmd); err != nil || st.IsDir() {
		return "", fmt.Errorf("%w: language server not found: %s", ErrBadReq, cmd)
	}
	return cmd, nil
}

// canonicalDir makes cwd absolute and symlink-free so /a/b and /a/link/b
// share one language server. Deliberately NOT the shared fsx/api resolver: it
// tolerates an unresolvable path because it is choosing a pool key, where
// api's version fails closed because it is a security gate. Unifying them
// would put the tolerant behaviour on the security path.
func canonicalDir(cwd string) (string, error) {
	if strings.TrimSpace(cwd) == "" {
		return "", fmt.Errorf("%w: cwd required", ErrBadReq)
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrBadReq, err)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	if st, err := os.Stat(abs); err != nil || !st.IsDir() {
		return "", fmt.Errorf("%w: cwd does not exist: %s", ErrBadReq, cwd)
	}
	return abs, nil
}

// Ensure returns a live server for (cmd, cwd) or starts one. reused=true means
// the caller reattached to a process that was already running.
//
// languages is advisory and echoed back: the daemon never injects
// initialize/didOpen, clients speak LSP themselves (contract §2).
func (p *Pool) Ensure(cmd string, args []string, cwd string, languages []string) (*EnsureResp, error) {
	absCmd, err := resolveCmd(cmd)
	if err != nil {
		return nil, err
	}
	absCwd, err := canonicalDir(cwd)
	if err != nil {
		return nil, err
	}
	key := absCmd + "\x00" + absCwd

	p.mu.Lock()
	defer p.mu.Unlock()
	if pr, ok := p.procs[key]; ok && pr.isAlive() {
		return &EnsureResp{LSPID: pr.id, Reused: true, Languages: orEmpty(languages)}, nil
	}

	c := exec.Command(absCmd, args...)
	c.Dir = absCwd
	// Own process group, so the reap can kill the server AND whatever it
	// spawned (node wrappers fork).
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := c.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := c.StdoutPipe()
	if err != nil {
		return nil, err
	}
	c.Stderr = os.Stderr // language-server diagnostics land in the daemon journal
	if err := c.Start(); err != nil {
		return nil, fmt.Errorf("start %s in %s: %w", absCmd, absCwd, err)
	}

	pr := &proc{
		pool:    p,
		id:      hosted.NewUUID(),
		key:     key,
		cwd:     absCwd,
		cmd:     c,
		stdin:   stdin,
		alive:   true,
		clients: map[*client]bool{},
		routes:  map[string]*route{},
		srvReqs: map[string]*srvReq{},
		diags:   map[string][]hosted.Diagnostic{},
	}
	p.procs[key] = pr
	log.Printf("lsp: started %s (id %s) in %s", absCmd, pr.id, absCwd)

	go pr.readLoop(bufio.NewReaderSize(stdout, 1<<20))
	go pr.waitExit()
	return &EnsureResp{LSPID: pr.id, Reused: false, Languages: orEmpty(languages)}, nil
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// Close kills every pooled server (daemon shutdown / tests).
func (p *Pool) Close() {
	p.mu.Lock()
	procs := make([]*proc, 0, len(p.procs))
	for _, pr := range p.procs {
		procs = append(procs, pr)
	}
	p.mu.Unlock()
	for _, pr := range procs {
		pr.killGroup()
	}
}

func (p *Pool) get(id string) *proc {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, pr := range p.procs {
		if pr.id == id && pr.isAlive() {
			return pr
		}
	}
	return nil
}

func (p *Pool) drop(pr *proc) {
	p.mu.Lock()
	if p.procs[pr.key] == pr {
		delete(p.procs, pr.key)
	}
	p.mu.Unlock()
}

// --- http surfaces ---------------------------------------------------------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// HandleEnsure serves POST /api/lsp/ensure.
func (p *Pool) HandleEnsure(w http.ResponseWriter, r *http.Request) {
	var req EnsureReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json: "+err.Error())
		return
	}
	if strings.TrimSpace(req.Cmd) == "" {
		writeErr(w, http.StatusBadRequest, "cmd required")
		return
	}
	resp, err := p.Ensure(req.Cmd, req.Args, req.Cwd, req.Languages)
	if err != nil {
		if errors.Is(err, ErrBadReq) {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

var upgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

// Handle serves GET /api/lsp/{lsp_id}: one client speaking bare JSON-RPC.
func (p *Pool) Handle(w http.ResponseWriter, r *http.Request) {
	pr := p.get(r.PathValue("lsp_id"))
	if pr == nil {
		writeErr(w, http.StatusNotFound, "no language server with that id")
		return
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Println("lsp ws upgrade:", err)
		return
	}
	pr.attach(&client{id: fmt.Sprintf("c%d", pr.nextClientSeq()), conn: conn,
		send: make(chan []byte, 256), orig: map[string]string{}})
}

// --- one pooled child process ---------------------------------------------

type route struct {
	cl     *client
	origID json.RawMessage // the id the owning client used
	isInit bool            // this was initialize: its answer is server-global
}

// pendingInit is an initialize that arrived while the first one was still in
// flight — it is answered from the cached reply, never forwarded.
type pendingInit struct {
	cl     *client
	origID json.RawMessage
}

type srvReq struct {
	origID   json.RawMessage // the child's id for its own request
	answered bool            // shortcut: first-reply-wins for server→client requests; upgrade to per-client request fan-out when two clients need to answer separately.
}

type proc struct {
	pool  *Pool
	id    string
	key   string
	cwd   string // the canonical cwd this server serves — the prompt fold's lookup key
	cmd   *exec.Cmd
	stdin io.WriteCloser

	mu      sync.Mutex
	alive   bool
	waited  bool
	clients map[*client]bool
	routes  map[string]*route // rewritten id "<clientId>:<n>" → owner
	outSeq  int
	srvReqs map[string]*srvReq // synthetic id "srv:<n>" → child's original id
	srvSeq  int
	idle    *time.Timer
	cSeq    int
	// LSP allows exactly ONE initialize per server session, so the first
	// client's answer is cached and replayed to every later window (§2).
	initResult   json.RawMessage
	initInflight bool
	initPending  []pendingInit
	// diags retains the last publishDiagnostics per file (see rememberDiagnostics).
	// It lives on the proc, not the pool, on purpose: a language server that dies
	// must stop having its last-known errors folded into prompts, and the pool
	// entry is dropped with the process.
	diags   map[string][]hosted.Diagnostic
	wmu     sync.Mutex // serialises writes to the child's stdin
	dieOnce sync.Once
}

func (pr *proc) isAlive() bool {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	return pr.alive
}

func (pr *proc) nextClientSeq() int {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	pr.cSeq++
	return pr.cSeq
}

func (pr *proc) toChild(b []byte) {
	pr.wmu.Lock()
	err := writeFrame(pr.stdin, b)
	pr.wmu.Unlock()
	if err != nil {
		log.Printf("lsp %s: write to child: %v", pr.id, err)
	}
}

// attach registers a client and cancels any pending idle reap.
func (pr *proc) attach(cl *client) {
	pr.mu.Lock()
	if !pr.alive {
		pr.mu.Unlock()
		cl.conn.Close()
		return
	}
	if pr.idle != nil {
		pr.idle.Stop()
		pr.idle = nil
	}
	pr.clients[cl] = true
	pr.mu.Unlock()

	go pr.writePump(cl)
	pr.readPump(cl) // blocks until the client is gone
}

// detach removes a client and arms the idle timer when it was the last one.
func (pr *proc) detach(cl *client) {
	pr.mu.Lock()
	if !pr.clients[cl] {
		pr.mu.Unlock()
		return
	}
	delete(pr.clients, cl)
	// Reclaim everything keyed to this client. Its outstanding requests will
	// never be answered, so a route left behind pins the dead client — conn,
	// send channel, id map — for the life of the pooled server, and an IDE
	// that reconnects all day grows the map without bound. (The reply, if it
	// ever arrives, finds no route and is dropped.)
	for k, r := range pr.routes {
		if r.cl == cl {
			delete(pr.routes, k)
			if r.isInit {
				pr.initInflight = false // a later window may legitimately initialize
				// Anyone queued behind that request would otherwise wait for an
				// answer the daemon can no longer deliver: the route is gone, so
				// the child's reply (if any) is dropped and nobody caches it.
				// Answer them with a retry error instead of hanging their window.
				for _, pi := range pr.initPending {
					if b, err := localReply(pi.origID, map[string]json.RawMessage{"error": json.RawMessage(`{"code":-32000,"message":"pidux: initialize abandoned, retry"}`)}); err == nil {
						pi.cl.emit(b) // non-blocking: a dead socket just drops it
					}
				}
				pr.initPending = nil
			}
		}
	}
	pr.initPending = slices.DeleteFunc(pr.initPending, func(pi pendingInit) bool { return pi.cl == cl })
	if pr.alive && len(pr.clients) == 0 {
		pr.idle = time.AfterFunc(pr.pool.idleTimeout, pr.reap)
	}
	pr.mu.Unlock()
	cl.conn.Close()
	cl.closeSend()
}

// readPump: client → child. Each websocket text message is one bare JSON-RPC
// object; ids are rewritten so responses can be routed back to their owner.
func (pr *proc) readPump(cl *client) {
	defer pr.detach(cl)
	cl.conn.SetReadLimit(32 << 20)
	for {
		_, raw, err := cl.conn.ReadMessage()
		if err != nil {
			return
		}
		if toChild, toClient := pr.routeClientFrame(cl, raw); toClient != nil {
			cl.emit(toClient) // daemon-owned lifecycle answer, child never saw it
		} else if toChild != nil {
			pr.toChild(toChild)
		}
	}
}

// routeClientFrame rewrites one client frame under pr.mu. It returns the
// bytes for the child and/or the bytes for this client (the latter for the
// lifecycle methods the daemon owns and never forwards); the (blocking) stdin
// write happens in the caller so a wedged child cannot hold the lock.
func (pr *proc) routeClientFrame(cl *client, raw []byte) (toChild, toClient []byte) {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return nil, nil // not JSON-RPC at all: drop the frame, keep the socket
	}
	idRaw, hasID := m["id"]
	_, hasMethod := m["method"]

	pr.mu.Lock()
	defer pr.mu.Unlock()
	if !pr.alive {
		return nil, nil
	}
	// The daemon owns this server's lifecycle (§2: only the idle reaper or
	// Pool.Close may shut it down). Every LSP client sends shutdown+exit when
	// its window closes, and forwarding either would pull the language server
	// out from under every other client. Match on the method name ALONE: a
	// client that sends shutdown as a notification, or exit as a request, is
	// off-spec — and a guard against a client we do not trust must not depend
	// on the shape of the frame it sent.
	var meth string
	_ = json.Unmarshal(m["method"], &meth)
	switch meth {
	case "shutdown", "exit":
		if hasID {
			// Answer it, so a closing window is not left waiting on a reply.
			if b, err := localReply(idRaw, map[string]json.RawMessage{"result": json.RawMessage(`null`)}); err == nil {
				return nil, b
			}
		}
		return nil, nil
	}
	switch {
	case hasID && hasMethod: // client request → rewrite the id
		isInit := false
		switch meth {
		case "initialize":
			if pr.initResult != nil {
				if b, err := localReply(idRaw, map[string]json.RawMessage{"result": pr.initResult}); err == nil {
					return nil, b
				}
				return nil, nil
			}
			if pr.initInflight {
				pr.initPending = append(pr.initPending, pendingInit{cl: cl, origID: append(json.RawMessage(nil), idRaw...)})
				return nil, nil
			}
			pr.initInflight = true
			isInit = true
		}
		pr.outSeq++
		out := fmt.Sprintf("%s:%d", cl.id, pr.outSeq)
		pr.routes[out] = &route{cl: cl, origID: append(json.RawMessage(nil), idRaw...), isInit: isInit}
		m["id"] = json.RawMessage(strconv.Quote(out))
		cl.setOrig(string(idRaw), out)
		b, _ := json.Marshal(m)
		return b, nil

	case hasID: // reply to a server→client request; first reply wins
		sr, ok := pr.srvReqs[unquoteID(idRaw)]
		if !ok || sr.answered {
			return nil, nil
		}
		sr.answered = true
		delete(pr.srvReqs, unquoteID(idRaw))
		m["id"] = sr.origID
		b, _ := json.Marshal(m)
		return b, nil

	default: // notification, forwarded verbatim…
		if meth == "$/cancelRequest" {
			// …except the id inside params, which is rewritten identically to
			// a request id, or the child would cancel another client's work.
			var params map[string]json.RawMessage
			if json.Unmarshal(m["params"], &params) != nil || params == nil {
				return nil, nil
			}
			pid, ok := params["id"]
			if !ok {
				break
			}
			out, known := cl.origOf(string(pid))
			if !known {
				return nil, nil // we never forwarded that request: nothing to cancel
			}
			params["id"] = json.RawMessage(strconv.Quote(out))
			pb, err := json.Marshal(params)
			if err != nil {
				return nil, nil
			}
			m["params"] = pb
		}
		b, _ := json.Marshal(m)
		return b, nil
	}
	return nil, nil
}

// localReply answers a client on the daemon's behalf, for the lifecycle
// methods the multiplexer owns (shutdown, cached initialize).
func localReply(idRaw json.RawMessage, fields map[string]json.RawMessage) ([]byte, error) {
	out := map[string]json.RawMessage{"jsonrpc": json.RawMessage(`"2.0"`), "id": idRaw}
	for k, v := range fields {
		out[k] = v
	}
	return json.Marshal(out)
}

// readLoop: child stdout → clients.
func (pr *proc) readLoop(r *bufio.Reader) {
	for {
		body, err := readFrame(r)
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
				log.Printf("lsp %s stdout: %v", pr.id, err)
			}
			break
		}
		pr.dispatchChild(body)
	}
	pr.died()
}

func (pr *proc) waitExit() {
	err := pr.cmd.Wait()
	pr.mu.Lock()
	pr.waited = true
	pr.mu.Unlock()
	if err != nil {
		log.Printf("lsp %s exited: %v", pr.id, err)
	}
	pr.died()
}

func (pr *proc) dispatchChild(body []byte) {
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return // child spoke nonsense: ignore the message, not the process
	}
	idRaw, hasID := m["id"]
	_, hasMethod := m["method"]

	// Retained on the way past, for the prompt fold (requirements I6): this is the
	// one place every notification the child sends passes. Done before the lock
	// below because rememberDiagnostics takes pr.mu itself.
	if !hasID && hasMethod {
		var meth string
		_ = json.Unmarshal(m["method"], &meth)
		if meth == "textDocument/publishDiagnostics" {
			pr.rememberDiagnostics(m["params"])
		}
	}

	type dest struct {
		cl *client
		b  []byte
	}
	var dests []dest

	pr.mu.Lock()
	switch {
	case hasID && hasMethod: // server→client request: broadcast under one synthetic id
		pr.srvSeq++
		syn := fmt.Sprintf("srv:%d", pr.srvSeq)
		pr.srvReqs[syn] = &srvReq{origID: append(json.RawMessage(nil), idRaw...)}
		m["id"] = json.RawMessage(strconv.Quote(syn))
		b, err := json.Marshal(m)
		if err == nil {
			for cl := range pr.clients {
				dests = append(dests, dest{cl, b})
			}
		}
	case hasID: // response: exactly its owner
		key := unquoteID(idRaw)
		r := pr.routes[key]
		if r == nil {
			pr.mu.Unlock()
			return // an id we never issued (or already answered)
		}
		delete(pr.routes, key)
		m["id"] = r.origID
		if r.isInit {
			// The one initialize answer is server-global: cache it and hand it
			// to every window that raced in behind it (§2).
			pr.initInflight = false
			if res, ok := m["result"]; ok {
				pr.initResult = append(json.RawMessage(nil), res...)
			}
			for _, pi := range pr.initPending {
				fields := map[string]json.RawMessage{}
				if res, ok := m["result"]; ok {
					fields["result"] = res
				} else {
					fields["error"] = m["error"]
				}
				if b, err := localReply(pi.origID, fields); err == nil {
					dests = append(dests, dest{pi.cl, b})
				}
			}
			pr.initPending = nil
		}
		if b, err := json.Marshal(m); err == nil {
			dests = append(dests, dest{r.cl, b})
		}
	default: // notification: everyone
		b, err := json.Marshal(m)
		if err == nil {
			for cl := range pr.clients {
				dests = append(dests, dest{cl, b})
			}
		}
	}
	pr.mu.Unlock()

	for _, d := range dests {
		d.cl.emit(d.b)
	}
}

// reap runs when the last client left and idleTimeout passed: orderly
// shutdown+exit, then kill the whole process group after killGrace.
func (pr *proc) reap() {
	pr.mu.Lock()
	if !pr.alive || len(pr.clients) > 0 { // a new attach cancelled this
		pr.mu.Unlock()
		return
	}
	pr.mu.Unlock()

	pr.pool.drop(pr) // a concurrent ensure must start a fresh server
	log.Printf("lsp: reaping idle %s", pr.id)
	pr.toChild([]byte(`{"jsonrpc":"2.0","id":"pidux:shutdown","method":"shutdown"}`))
	pr.toChild([]byte(`{"jsonrpc":"2.0","method":"exit"}`))
	go func() {
		time.Sleep(pr.pool.killGrace)
		pr.mu.Lock()
		// Deliberately not pr.alive: died() at the bottom of reap() clears that
		// flag the instant we ask the child to leave, so requiring it made this
		// timer dead code and a server that ignores exit leaked its process
		// group (and its file watches) for the life of the daemon. `waited` is
		// the only truth — the watchdog sets it when cmd.Wait() returns.
		stillRunning := !pr.waited
		pr.mu.Unlock()
		if stillRunning {
			log.Printf("lsp: %s ignored exit, killing its process group", pr.id)
			pr.killGroup()
		}
	}()
	pr.died()
}

func (pr *proc) killGroup() {
	if pr.cmd == nil || pr.cmd.Process == nil {
		return
	}
	if err := syscall.Kill(-pr.cmd.Process.Pid, syscall.SIGKILL); err != nil {
		pr.cmd.Process.Kill() // not a group leader (or already gone)
	}
	pr.died()
}

// died tears the pool entry down once: clients whose sockets are still open
// are closed with 1011 (contract §2).
func (pr *proc) died() {
	pr.dieOnce.Do(func() {
		pr.pool.drop(pr)
		pr.mu.Lock()
		pr.alive = false
		if pr.idle != nil {
			pr.idle.Stop()
			pr.idle = nil
		}
		cs := make([]*client, 0, len(pr.clients))
		for cl := range pr.clients {
			cs = append(cs, cl)
		}
		pr.clients = map[*client]bool{}
		pr.routes = map[string]*route{}
		pr.srvReqs = map[string]*srvReq{}
		pr.mu.Unlock()
		for _, cl := range cs {
			// Close code 1011 tells the IDE the server died, not the network.
			cl.conn.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(1011, "language server exited"),
				time.Now().Add(time.Second))
			cl.conn.Close()
			cl.closeSend()
		}
	})
}

// rememberDiagnostics retains one textDocument/publishDiagnostics params
// object. WHY the multiplexer keeps anything at all: publishDiagnostics is
// otherwise just another notification to relay, and the pool is stateless — but
// the hosted prompt fold (requirements I6) asks "what does the language server
// believe is wrong in this project?" long after that frame was broadcast, from
// a path with no client socket to read from. Replacing per file and deleting an
// empty list is exactly LSP's own model (a server says a file is clean by
// publishing []), so the store is one map and a server that never publishes
// costs nothing.
func (pr *proc) rememberDiagnostics(params json.RawMessage) {
	var p struct {
		URI         string `json:"uri"`
		Diagnostics []struct {
			Range struct {
				Start struct {
					Line      int `json:"line"`
					Character int `json:"character"`
				} `json:"start"`
			} `json:"range"`
			Severity *int   `json:"severity"`
			Message  string `json:"message"`
		} `json:"diagnostics"`
	}
	if json.Unmarshal(params, &p) != nil || p.URI == "" {
		return // a server that spoke nonsense does not get to erase the last good answer
	}
	file := strings.TrimPrefix(p.URI, "file://")
	// Decode, do not take the URI literally. A project directory with a space in it — "My Project",
	// half of all macOS checkouts — arrives as `My%20Project`, and the fold prints that string into
	// the prompt as the file the error is in. The agent then reaches for a path that does not exist,
	// and the shortening to the session cwd (which compares against the real path) silently fails,
	// so the prompt pays for an absolute path too. PathUnescape, not QueryUnescape: a `+` in a path
	// is a plus sign, not a space. A malformed escape leaves the value alone rather than dropping
	// the diagnostics — a weird filename is not a reason to go quiet.
	if decoded, err := url.PathUnescape(file); err == nil {
		file = decoded
	}

	ds := make([]hosted.Diagnostic, 0, len(p.Diagnostics))
	for _, d := range p.Diagnostics {
		sev := 4
		if d.Severity != nil {
			sev = *d.Severity
		}
		// WHY 4 for an absent severity: LSP leaves the field optional, and
		// guessing "error" would let an unlabelled note outrank real ones and eat
		// the fold's cap. The least severe is the safe assumption.
		ds = append(ds, hosted.Diagnostic{
			File: file,
			// LSP counts lines and columns from 0; the fold prints what an editor
			// shows, so the conversion happens at the door and everything past
			// here speaks 1-based.
			Line:     d.Range.Start.Line + 1,
			Col:      d.Range.Start.Character + 1,
			Severity: sev,
			Message:  d.Message,
		})
	}
	pr.mu.Lock()
	if len(ds) == 0 {
		delete(pr.diags, file)
	} else {
		pr.diags[file] = ds
	}
	pr.mu.Unlock()
}

// Asserted here so the one-line wiring in api/server.go cannot arrive broken.
var _ hosted.DiagnosticsSource = (*Pool)(nil)

// DiagnosticsForCwd answers hosted.Manager's prompt fold: the diagnostics every
// pooled language server serving this cwd currently holds, in no particular
// order (the fold sorts). An unknown or unreadable cwd is "nothing", not an
// error worth a prompt; the error is returned so the caller can log it, never
// to fail the prompt.
func (p *Pool) DiagnosticsForCwd(cwd string) ([]hosted.Diagnostic, error) {
	abs, err := canonicalDir(cwd)
	if err != nil {
		return nil, err
	}
	var out []hosted.Diagnostic
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, pr := range p.procs {
		if pr.cwd != abs {
			continue
		}
		pr.mu.Lock()
		for _, ds := range pr.diags {
			out = append(out, ds...)
		}
		pr.mu.Unlock()
	}
	return out, nil
}

func unquoteID(raw json.RawMessage) string {
	s := string(raw)
	if len(s) >= 2 && s[0] == '"' {
		if u, err := strconv.Unquote(s); err == nil {
			return u
		}
	}
	return s
}

// --- one websocket client attached to a pooled process ---------------------

type client struct {
	id   string
	conn *websocket.Conn
	send chan []byte

	mu     sync.Mutex
	orig   map[string]string // client's own id (raw json) → rewritten id
	closed bool
}

func (c *client) setOrig(from, to string) {
	c.mu.Lock()
	c.orig[from] = to
	c.mu.Unlock()
}

func (c *client) origOf(from string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.orig[from]
	return v, ok
}

func (c *client) emit(b []byte) {
	c.mu.Lock()
	if !c.closed {
		select {
		case c.send <- b:
		default: // slow client: drop, same policy as the session hub
		}
	}
	c.mu.Unlock()
}

func (c *client) closeSend() {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		close(c.send)
	}
	c.mu.Unlock()
}

func (pr *proc) writePump(cl *client) {
	tick := pr.pool.keepalive
	if tick <= 0 {
		tick = 30 * time.Second
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case b, ok := <-cl.send:
			if !ok {
				return
			}
			if err := cl.conn.WriteMessage(websocket.TextMessage, b); err != nil {
				pr.detach(cl)
				return
			}
		case <-t.C:
			// A data frame, not a websocket control ping: nginx's
			// proxy_read_timeout (~60s) and Cloudflare's idle timeout (~100s)
			// ignore control frames, so an idle-but-live LSP socket behind the
			// lab's tunnel was reaped every minute (the same bug hub.writePump
			// documents). Clients ignore it — it has no "jsonrpc" member.
			if err := cl.conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"ping"}`)); err != nil {
				pr.detach(cl)
				return
			}
		}
	}
}
