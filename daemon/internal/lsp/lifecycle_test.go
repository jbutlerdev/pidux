package lsp

// Tests for the three lifecycle rules that protocol-v2 §2 left open and the
// lead closed as amendments: the daemon owns the pooled server's lifecycle,
// `initialize` happens exactly once per pooled server, and an idle LSP socket
// must survive nginx/Cloudflare. These were written before the fixes, red.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// A client that closes while a request is outstanding must not leave its
// route behind: the entry pins the dead client (its conn, its send channel,
// its id map) for the life of the pooled server, and an IDE that reconnects
// all day would grow that map without bound.
func TestDetachedClientDoesNotLeakRoutes(t *testing.T) {
	p := NewPool()
	defer p.Close()
	py, args, cwd, _ := fakeLS(t)
	es, err := p.Ensure(py, args, cwd, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := servePool(t, p)
	c := dialLSP(t, srv, es.LSPID)
	pr := p.get(es.LSPID)
	if pr == nil {
		t.Fatal("pooled server vanished")
	}

	sendMsg(t, c, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "hang"})
	waitFor(t, "the daemon to hold a route for the outstanding request", func() bool {
		pr.mu.Lock()
		defer pr.mu.Unlock()
		return len(pr.routes) == 1
	})

	c.Close()
	waitFor(t, "detach to reclaim the route", func() bool {
		pr.mu.Lock()
		defer pr.mu.Unlock()
		return len(pr.routes) == 0
	})
	// And the child must still be usable for whoever attaches next.
	d := dialLSP(t, srv, es.LSPID)
	sendMsg(t, d, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "echo"})
	if mustStr(t, readMsg(t, d, 5*time.Second)["id"]) != "2" {
		t.Fatal("pooled server unusable after a client vanished mid-request")
	}
}

// The other half of the same reclaim: if the window whose initialize was
// in flight goes away, whoever was queued behind it must be told to retry —
// not sit waiting for an answer the daemon can no longer deliver.
func TestQueuedInitializeIsNotOrphaned(t *testing.T) {
	p := NewPool()
	defer p.Close()
	py, args, cwd, _ := fakeLS(t, 400) // initialize answers slowly on purpose
	es, err := p.Ensure(py, args, cwd, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := servePool(t, p)
	a := dialLSP(t, srv, es.LSPID)
	b := dialLSP(t, srv, es.LSPID)
	pr := p.get(es.LSPID)

	init := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"capabilities": map[string]any{}}}
	// a's initialize is the one forwarded to the child (which is sleeping);
	// b is queued behind it. Closing a before that answer lands is what would
	// otherwise orphan b forever.
	// Deterministic ordering, not luck: wait until a's initialize is really
	// the one in flight, and until b is really queued behind it, before
	// removing a. Which of two racing clients gets forwarded is not something
	// this test may depend on.
	sendMsg(t, a, init)
	waitFor(t, "a's initialize to be the one in flight", func() bool {
		pr.mu.Lock()
		defer pr.mu.Unlock()
		return pr.initInflight && len(pr.routes) == 1
	})
	sendMsg(t, b, init)
	waitFor(t, "b to be queued behind it", func() bool {
		pr.mu.Lock()
		defer pr.mu.Unlock()
		return len(pr.initPending) == 1
	})
	a.Close()

	m := readMsg(t, b, 10*time.Second)
	if mustStr(t, m["id"]) != "1" {
		t.Fatalf("b got a frame for the wrong id: %v", m)
	}
	if _, hasError := m["error"]; !hasError {
		t.Fatalf("b was left waiting on a request whose owner vanished; expected a retry error, got %v", m)
	}
	waitFor(t, "no state left behind for the vanished client", func() bool {
		pr.mu.Lock()
		defer pr.mu.Unlock()
		return len(pr.routes) == 0 && len(pr.initPending) == 0 && !pr.initInflight
	})
}

func TestClientShutdownCannotKillSharedServer(t *testing.T) {
	p := NewPool()
	defer p.Close()
	py, args, cwd, mark := fakeLS(t)
	es, err := p.Ensure(py, args, cwd, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := servePool(t, p)
	a := dialLSP(t, srv, es.LSPID)
	b := dialLSP(t, srv, es.LSPID)

	// How every LSP client disposes its window: shutdown, then exit.
	sendMsg(t, a, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "shutdown"})
	ra := readMsg(t, a, 5*time.Second)
	if mustStr(t, ra["id"]) != "1" {
		t.Fatalf("shutdown must be answered to its own id, got %v", ra["id"])
	}
	if _, bad := ra["error"]; bad {
		t.Fatalf("shutdown must be answered, not errored: %v", ra)
	}
	sendMsg(t, a, map[string]any{"jsonrpc": "2.0", "method": "exit"})

	// The server is shared: b must not notice that a "shut down".
	sendMsg(t, b, map[string]any{"jsonrpc": "2.0", "id": 7, "method": "echo", "params": map[string]any{"who": "b"}})
	rb := readMsg(t, b, 5*time.Second)
	if mustStr(t, rb["id"]) != "7" {
		t.Fatalf("b lost its server because a disposed its window: %v", rb)
	}
	if markerExists(mark, "shutdown") || markerExists(mark, "exit") {
		t.Fatal("client shutdown/exit reached the child — one closed window would kill every client's language server")
	}
}

func TestSecondInitializeIsReplayedNotForwarded(t *testing.T) {
	p := NewPool()
	defer p.Close()
	py, args, cwd, _ := fakeLS(t)
	es, err := p.Ensure(py, args, cwd, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := servePool(t, p)
	a := dialLSP(t, srv, es.LSPID)
	b := dialLSP(t, srv, es.LSPID)

	sendMsg(t, a, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"capabilities": map[string]any{}}})
	ra := readMsg(t, a, 5*time.Second)
	if !strings.Contains(string(ra["result"]), "capabilities") {
		t.Fatalf("first initialize never reached the server: %v", ra)
	}

	// A second window attaches and initializes with the SAME client id.
	sendMsg(t, b, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"capabilities": map[string]any{}}})
	rb := readMsg(t, b, 5*time.Second)
	if mustStr(t, rb["id"]) != "1" {
		t.Fatalf("b must see its own id back: %v", rb["id"])
	}
	if !strings.Contains(string(rb["result"]), "capabilities") {
		t.Fatalf("b was not given the cached initialize result: %v", rb)
	}
	if ra["result"] != nil && string(ra["result"]) != string(rb["result"]) {
		t.Errorf("the two clients were initialized with different capabilities: %s vs %s", ra["result"], rb["result"])
	}

	// The child must have seen exactly ONE initialize (a second one is
	// undefined by the LSP spec and real servers reject or mis-configure on it).
	sendMsg(t, a, map[string]any{"jsonrpc": "2.0", "id": 99, "method": "echo"})
	probe := readMsg(t, a, 5*time.Second)
	var st struct {
		State struct {
			Inits []any `json:"inits"`
		} `json:"state"`
	}
	if err := json.Unmarshal(probe["result"], &st); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if len(st.State.Inits) != 1 {
		t.Fatalf("child saw %d initialize requests, want exactly 1 (%v)", len(st.State.Inits), st.State.Inits)
	}
}

// Both windows hit `initialize` before either answer landed: neither may be
// dropped, and the child must still see one request.
func TestConcurrentInitializeBothAnswered(t *testing.T) {
	p := NewPool()
	defer p.Close()
	py, args, cwd, _ := fakeLS(t)
	es, err := p.Ensure(py, args, cwd, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := servePool(t, p)
	a := dialLSP(t, srv, es.LSPID)
	b := dialLSP(t, srv, es.LSPID)

	init := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"capabilities": map[string]any{}}}
	sendMsg(t, a, init)
	sendMsg(t, b, init)

	for name, c := range map[string]*websocket.Conn{"a": a, "b": b} {
		m := readMsg(t, c, 5*time.Second)
		if mustStr(t, m["id"]) != "1" || !strings.Contains(string(m["result"]), "capabilities") {
			t.Fatalf("client %s was dropped by the initialize race: %v", name, m)
		}
	}

	sendMsg(t, a, map[string]any{"jsonrpc": "2.0", "id": 99, "method": "echo"})
	probe := readMsg(t, a, 5*time.Second)
	var st struct {
		State struct {
			Inits []any `json:"inits"`
		} `json:"state"`
	}
	if err := json.Unmarshal(probe["result"], &st); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if len(st.State.Inits) != 1 {
		t.Fatalf("initialize race forwarded %d requests to the child, want 1", len(st.State.Inits))
	}
}

// nginx's proxy_read_timeout (~60s) and Cloudflare's idle timeout (~100s) do
// not count websocket control frames, so an idle-but-alive LSP socket dies
// silently without a data-frame keepalive (this exact bug is documented in
// hub.writePump). Same fix: a text frame clients ignore.
func TestLSPSocketKeepalivePing(t *testing.T) {
	p := NewPool()
	defer p.Close()
	p.keepalive = 40 * time.Millisecond
	py, args, cwd, _ := fakeLS(t)
	es, err := p.Ensure(py, args, cwd, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := servePool(t, p)
	c := dialLSP(t, srv, es.LSPID)

	sawPing := false
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !sawPing {
		_ = c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		_, raw, err := c.ReadMessage()
		if err != nil {
			continue
		}
		if strings.Contains(string(raw), `"type":"ping"`) {
			sawPing = true
		}
	}
	if !sawPing {
		t.Fatal("no keepalive frame on an idle /api/lsp socket — it will be reaped behind a proxy")
	}

	// A keepalive must not be mistaken for an LSP message by the multiplexer.
	sendMsg(t, c, map[string]any{"jsonrpc": "2.0", "id": 5, "method": "echo"})
	if mustStr(t, readMsg(t, c, 5*time.Second)["id"]) != "5" {
		t.Fatal("request after a keepalive was lost")
	}
}

// The lifecycle guard matched on the *shape* of the frame — shutdown only in
// its request form, exit only in its notification form — so the off-spec
// spellings walked straight through to the child. The LSP spec tells servers to
// be lenient about exactly this, so one buggy or hostile window could take the
// shared language server down for every other window.
func TestOffSpecLifecycleFramesDoNotReachChild(t *testing.T) {
	p := NewPool()
	defer p.Close()
	py, args, cwd, markDir := fakeLS(t)
	es, err := p.Ensure(py, args, cwd, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := servePool(t, p)
	c := dialLSP(t, srv, es.LSPID)
	os.Remove(filepath.Join(markDir, "exit"))

	// shutdown as a notification, exit as a request: both are protocol-illegal
	// and both used to reach the child.
	sendMsg(t, c, map[string]any{"jsonrpc": "2.0", "method": "shutdown"})
	sendMsg(t, c, map[string]any{"jsonrpc": "2.0", "id": 77, "method": "exit"})
	sendMsg(t, c, map[string]any{"jsonrpc": "2.0", "id": 78, "method": "echo"})

	var answered, echoed map[string]json.RawMessage
	for i := 0; i < 6; i++ {
		m := readMsg(t, c, 5*time.Second)
		switch mustStr(t, m["id"]) {
		case "77":
			answered = m
		case "78":
			echoed = m
		}
		if answered != nil && echoed != nil {
			break
		}
	}
	if answered == nil {
		t.Fatal("nobody answered the request-form exit — the sending window waits forever")
	}
	if _, isError := answered["error"]; isError {
		t.Errorf("the daemon answered exit with an error: %v", answered)
	}
	if echoed == nil {
		t.Fatal("the language server never answered; it died")
	}
	if markerExists(markDir, "exit") {
		t.Fatal("the child saw exit: one window killed everybody's language server")
	}
	for _, n := range resultOf(t, echoed).State.Notifs {
		if n.Method == "shutdown" || n.Method == "exit" {
			t.Errorf("lifecycle method %q reached the child as a notification", n.Method)
		}
	}
	// Everything else still works after the guard swallowed them.
	sendMsg(t, c, map[string]any{"jsonrpc": "2.0", "id": 79, "method": "echo"})
	if mustStr(t, readMsg(t, c, 5*time.Second)["id"]) != "79" {
		t.Error("the pooled server stopped answering")
	}
}

// The contract promises SIGKILL after a grace period, and the code looked like
// it did that — but reap() called died(), which cleared pr.alive, and the kill
// timer required pr.alive. So a server that ignores exit (a wedged node
// wrapper, the very case the grace exists for) leaked its process group, and
// its file watches, for the life of the daemon.
func TestStubbornServerIsKilledAfterReap(t *testing.T) {
	p := NewPool()
	defer p.Close()
	p.idleTimeout = 50 * time.Millisecond
	p.killGrace = 300 * time.Millisecond
	py, args, cwd, _ := fakeLSOpts(t, 0, true)
	es, err := p.Ensure(py, args, cwd, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := servePool(t, p)
	c := dialLSP(t, srv, es.LSPID)
	pr := p.get(es.LSPID)
	if pr == nil || pr.cmd == nil || pr.cmd.Process == nil {
		t.Fatal("no pooled process to inspect")
	}
	pid := pr.cmd.Process.Pid

	c.Close() // last client out starts the reap
	waitFor(t, "the stubborn server to be killed after ignoring exit", func() bool {
		// Signal 0 on the process group: ESRCH means it is really gone, and
		// checking the group (not just the pid) is what the contract promises.
		return syscall.Kill(-pid, 0) != nil
	})
	if !waitForBool(2*time.Second, func() bool {
		pr.mu.Lock()
		defer pr.mu.Unlock()
		return pr.waited
	}) {
		t.Error("cmd.Wait never returned, so the daemon still owns a zombie")
	}
}

// waitForBool is waitFor with a short, test-chosen budget for assertions that
// should already be true by the time the previous wait returned.
func waitForBool(d time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}
