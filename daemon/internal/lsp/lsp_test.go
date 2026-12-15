package lsp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// --- helpers ---------------------------------------------------------------

func servePool(t *testing.T, p *Pool) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("POST /api/lsp/ensure", http.HandlerFunc(p.HandleEnsure))
	mux.Handle("GET /api/lsp/{lsp_id}", http.HandlerFunc(p.Handle))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func dialLSP(t *testing.T, srv *httptest.Server, id string) *websocket.Conn {
	t.Helper()
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/lsp/" + id
	c, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("dial %s: %v", url, err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func sendMsg(t *testing.T, c *websocket.Conn, v any) {
	t.Helper()
	if err := c.WriteJSON(v); err != nil {
		t.Fatalf("write: %v", err)
	}
}

// readMsg reads one frame and decodes it. A nil id means "notification".
func readMsg(t *testing.T, c *websocket.Conn, within time.Duration) map[string]json.RawMessage {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(within))
	var m map[string]json.RawMessage
	if err := c.ReadJSON(&m); err != nil {
		t.Fatalf("read: %v", err)
	}
	return m
}

func jsonStr(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("raw %s is not a json string: %v", raw, err)
	}
	return s
}

func mustStr(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var n float64
	if json.Unmarshal(raw, &n) == nil {
		return strconv.FormatFloat(n, 'f', -1, 64)
	}
	t.Fatalf("raw %s is not a scalar id", raw)
	return ""
}

// resultOf decodes the "result" object of a response frame.
func resultOf(t *testing.T, m map[string]json.RawMessage) struct {
	GotID  string          `json:"got_id"`
	Params json.RawMessage `json:"params"`
	State  struct {
		Cancels    []any                     `json:"cancels"`
		Notifs     []struct{ Method string } `json:"notifs"`
		SrvReplies []any                     `json:"srv_replies"`
	} `json:"state"`
	OK bool `json:"ok"`
} {
	t.Helper()
	var r struct {
		GotID  string          `json:"got_id"`
		Params json.RawMessage `json:"params"`
		State  struct {
			Cancels    []any                     `json:"cancels"`
			Notifs     []struct{ Method string } `json:"notifs"`
			SrvReplies []any                     `json:"srv_replies"`
		} `json:"state"`
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(m["result"], &r); err != nil {
		t.Fatalf("no result object in %v: %v", m, err)
	}
	return r
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// --- ensure / pool key -----------------------------------------------------

func TestEnsureStartsReusesAndKeysPool(t *testing.T) {
	p := NewPool()
	defer p.Close()
	py, args, cwd, _ := fakeLS(t)

	a, err := p.Ensure(py, args, cwd, []string{"typescript"})
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if a.Reused {
		t.Error("first ensure must report reused=false")
	}
	if a.LSPID == "" {
		t.Fatal("ensure returned an empty lsp_id")
	}
	if len(a.Languages) != 1 || a.Languages[0] != "typescript" {
		t.Errorf("languages echoed wrong: %v", a.Languages)
	}

	b, err := p.Ensure(py, args, cwd, []string{"typescript"})
	if err != nil {
		t.Fatalf("ensure 2: %v", err)
	}
	if !b.Reused || b.LSPID != a.LSPID {
		t.Errorf("reattach to a live process: got %+v, want reused same id", b)
	}

	// A symlink to the same directory is the same canonical cwd → reuse.
	link := filepath.Join(filepath.Dir(cwd), "ws-link")
	if err := os.Symlink(cwd, link); err != nil {
		t.Skip("symlinks unavailable")
	}
	c, err := p.Ensure(py, args, link, nil)
	if err != nil {
		t.Fatalf("ensure via symlink: %v", err)
	}
	if !c.Reused || c.LSPID != a.LSPID {
		t.Errorf("canonical cwd must collapse symlinks: got %+v want %s reused", c, a.LSPID)
	}

	// A different cwd is a different process.
	other := filepath.Join(filepath.Dir(cwd), "other")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	d, err := p.Ensure(py, args, other, nil)
	if err != nil {
		t.Fatalf("ensure other cwd: %v", err)
	}
	if d.Reused || d.LSPID == a.LSPID {
		t.Errorf("different cwd must start a fresh server: %+v", d)
	}

	// Relative cmd + relative cwd are resolved to absolute before keying.
	if _, err := p.Ensure("definitely-not-a-real-binary-xyz", nil, cwd, nil); err == nil {
		t.Error("ensure must fail for a missing binary")
	}
	if _, err := p.Ensure(py, nil, filepath.Join(cwd, "nope-does-not-exist"), nil); err == nil {
		t.Error("ensure must fail for a missing cwd")
	}
}

// --- multiplexing ---------------------------------------------------------

func TestTwoClientsGetOnlyTheirOwnResponses(t *testing.T) {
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

	// Both clients use the SAME request id (1) — the daemon must not mix them.
	sendMsg(t, a, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "echo", "params": map[string]any{"who": "a"}})
	sendMsg(t, b, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "echo", "params": map[string]any{"who": "b"}})

	ra := readMsg(t, a, 10*time.Second)
	rb := readMsg(t, b, 10*time.Second)

	if mustStr(t, ra["id"]) != "1" || mustStr(t, rb["id"]) != "1" {
		t.Fatalf("the client must see its own id back: a=%s b=%s", ra["id"], rb["id"])
	}
	if _, ok := rb["error"]; ok {
		t.Fatalf("b got an error: %v", rb)
	}
	ea, eb := resultOf(t, ra), resultOf(t, rb)
	if string(ea.Params) == "" || !strings.Contains(string(ea.Params), `"who":"a"`) {
		t.Errorf("a got b's response: %s", ea.Params)
	}
	if !strings.Contains(string(eb.Params), `"who":"b"`) {
		t.Errorf("b got a's response: %s", eb.Params)
	}
	// Id rewriting is collision-free: the child saw two DIFFERENT ids.
	if ea.GotID == "" || eb.GotID == "" {
		t.Fatalf("child did not report the ids it saw: %q %q", ea.GotID, eb.GotID)
	}
	if ea.GotID == eb.GotID {
		t.Errorf("id collision between clients: both were %q", ea.GotID)
	}
	for _, got := range []string{ea.GotID, eb.GotID} {
		if !strings.Contains(got, ":") {
			t.Errorf("rewritten id %q is not <clientId>:<n>", got)
		}
	}
	// And nothing leaked: both sockets are quiet now.
	for name, c := range map[string]*websocket.Conn{"a": a, "b": b} {
		_ = c.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
		if _, _, err := c.ReadMessage(); err == nil {
			t.Errorf("client %s received a response it does not own", name)
		}
	}
}

func TestServerNotificationIsBroadcast(t *testing.T) {
	p := NewPool()
	defer p.Close()
	py, args, cwd, _ := fakeLS(t)
	es, _ := p.Ensure(py, args, cwd, nil)
	srv := servePool(t, p)
	a := dialLSP(t, srv, es.LSPID)
	b := dialLSP(t, srv, es.LSPID)

	sendMsg(t, a, map[string]any{"jsonrpc": "2.0", "id": 7, "method": "notify", "params": map[string]any{"tag": "x"}})

	saw := map[string]bool{}
	for range 2 { // a gets its own response + the broadcast; b gets the broadcast
		for name, c := range map[string]*websocket.Conn{"a": a, "b": b} {
			if saw[name] {
				continue
			}
			m := readMsg(t, c, 10*time.Second)
			if _, hasID := m["id"]; !hasID {
				var meth string
				_ = json.Unmarshal(m["method"], &meth)
				if meth == "window/logMessage" {
					saw[name] = true
				}
			}
		}
	}
	if !saw["a"] || !saw["b"] {
		t.Errorf("notification not broadcast to everyone: %v", saw)
	}
}

func TestServerToClientRequestFirstReplyWins(t *testing.T) {
	p := NewPool()
	defer p.Close()
	py, args, cwd, _ := fakeLS(t)
	es, _ := p.Ensure(py, args, cwd, nil)
	srv := servePool(t, p)
	a := dialLSP(t, srv, es.LSPID)
	b := dialLSP(t, srv, es.LSPID)

	sendMsg(t, a, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "srvreq"})

	// Both clients must receive the server→client request under one synthetic id.
	var ids []string
	for _, c := range []*websocket.Conn{a, b} {
		for {
			m := readMsg(t, c, 10*time.Second)
			var meth string
			_ = json.Unmarshal(m["method"], &meth)
			if meth == "workspace/applyEdit" {
				ids = append(ids, mustStr(t, m["id"]))
				break
			}
		}
	}
	if ids[0] != ids[1] {
		t.Errorf("both clients must share the synthetic id: %v", ids)
	}
	if ids[0] == "srv-orig-1" {
		t.Error("server→client request id must be rewritten, not forwarded raw")
	}

	// Both answer; only the first reply may reach the child.
	for _, c := range []*websocket.Conn{a, b} {
		sendMsg(t, c, map[string]any{"jsonrpc": "2.0", "id": ids[0], "result": map[string]any{"applied": true}})
	}

	sendMsg(t, a, map[string]any{"jsonrpc": "2.0", "id": 4, "method": "echo"})
	// a still has its own applyEdit reply in flight (no reply is sent back to
	// the client), so read the echo response out of what arrives.
	var st []any
	for range 3 {
		m := readMsg(t, a, 10*time.Second)
		if mustStr(t, m["id"]) == "4" {
			st = resultOf(t, m).State.SrvReplies
			break
		}
	}
	if len(st) != 1 || st[0] != "srv-orig-1" {
		t.Errorf("first-reply-wins broken: child saw %v (want exactly [srv-orig-1])", st)
	}
}

func TestCancelRequestIdsRewritten(t *testing.T) {
	p := NewPool()
	defer p.Close()
	py, args, cwd, _ := fakeLS(t)
	es, _ := p.Ensure(py, args, cwd, nil)
	srv := servePool(t, p)
	a := dialLSP(t, srv, es.LSPID)

	sendMsg(t, a, map[string]any{"jsonrpc": "2.0", "id": 7, "method": "echo"})
	readMsg(t, a, 10*time.Second) // drain the response

	sendMsg(t, a, map[string]any{"jsonrpc": "2.0", "method": "$/cancelRequest",
		"params": map[string]any{"id": 7}})
	sendMsg(t, a, map[string]any{"jsonrpc": "2.0", "id": 8, "method": "echo"})

	var cancels []any
	for range 2 {
		m := readMsg(t, a, 10*time.Second)
		if mustStr(t, m["id"]) == "8" {
			cancels = resultOf(t, m).State.Cancels
			break
		}
	}
	if len(cancels) != 1 {
		t.Fatalf("child saw %v for $/cancelRequest, want 1 entry", cancels)
	}
	got, _ := cancels[0].(string)
	if got == "7" || got == "" || !strings.Contains(got, ":") {
		t.Errorf("$/cancelRequest id was not rewritten like a request id: %v", cancels[0])
	}
}

// --- lifecycle ------------------------------------------------------------

func TestIdleReapFires(t *testing.T) {
	p := NewPool()
	defer p.Close()
	p.idleTimeout = 120 * time.Millisecond // injectable: no 5-minute sleep
	// killGrace stays at production (5s). This test asserts the ORDERLY path —
	// the child itself recorded shutdown+exit — and the SIGKILL fallback is
	// real now, so shrinking the grace lets it win against a busy runner's
	// scheduler: CI saw the child killed before it ever read stdin, so the
	// markers never appeared and the wait timed out at 10s. The kill path has
	// its own test, with a child that never reads
	// (TestStubbornServerIsKilledAfterReap).
	py, args, cwd, markDir := fakeLS(t)
	os.Remove(filepath.Join(markDir, "shutdown"))
	os.Remove(filepath.Join(markDir, "exit"))

	es, err := p.Ensure(py, args, cwd, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := servePool(t, p)
	a := dialLSP(t, srv, es.LSPID)

	if markerExists(markDir, "exit") {
		t.Fatal("server died too early")
	}
	// A new attach cancels the idle timer: detach + re-attach + detach again,
	// and the timer must only start from the LAST detach.
	c2 := dialLSP(t, srv, es.LSPID)
	c2.Close()
	time.Sleep(40 * time.Millisecond)
	c2b := dialLSP(t, srv, es.LSPID) // cancels the pending reap
	c2b.Close()

	a.Close() // last client gone → reap armed
	waitFor(t, "idle reap (shutdown+exit)", func() bool {
		return markerExists(markDir, "exit") && markerExists(markDir, "shutdown")
	})
	waitFor(t, "pool entry dropped", func() bool {
		r, err := p.Ensure(py, args, cwd, nil)
		return err == nil && !r.Reused
	})
}

func TestChildDeathClosesSockets1011(t *testing.T) {
	p := NewPool()
	defer p.Close()
	py, args, cwd, markDir := fakeLS(t)
	es, _ := p.Ensure(py, args, cwd, nil)
	srv := servePool(t, p)
	a := dialLSP(t, srv, es.LSPID)
	b := dialLSP(t, srv, es.LSPID)

	sendMsg(t, a, map[string]any{"jsonrpc": "2.0", "id": 5, "method": "crash"})

	for name, c := range map[string]*websocket.Conn{"a": a, "b": b} {
		_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
		_, _, err := c.ReadMessage()
		ce, ok := err.(*websocket.CloseError)
		if !ok || ce.Code != 1011 {
			t.Errorf("client %s: got %v (%T), want close code 1011", name, err, err)
		}
	}
	waitFor(t, "next ensure starts fresh", func() bool {
		r, err := p.Ensure(py, args, cwd, nil)
		return err == nil && !r.Reused && markerExists(markDir, "crash")
	})
}

func TestAttachUnknownIDIs404(t *testing.T) {
	p := NewPool()
	defer p.Close()
	srv := servePool(t, p)
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/lsp/does-not-exist"
	_, resp, err := websocket.DefaultDialer.Dial(url, nil)
	if err == nil {
		t.Fatal("dialing an unknown lsp_id must fail")
	}
	if resp == nil || resp.StatusCode != http.StatusNotFound {
		t.Errorf("want 404, got %v", resp)
	}
}
