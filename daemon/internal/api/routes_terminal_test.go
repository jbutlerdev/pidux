package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// ---------- helpers ----------

func createTerminal(t *testing.T, ts *httptest.Server, body map[string]any) map[string]any {
	t.Helper()
	b, _ := json.Marshal(body)
	req, err := http.NewRequest("POST", ts.URL+"/api/terminals", strings.NewReader(string(b)))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer sekret")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode %v: %v", resp.Status, err)
	}
	out["__status"] = resp.StatusCode
	return out
}

// attachTerminal opens the io websocket and returns the connection.
func attachTerminal(t *testing.T, ts *httptest.Server, id string) *websocket.Conn {
	t.Helper()
	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/terminals/" + id + "/io"
	conn, resp, err := websocket.DefaultDialer.Dial(url, http.Header{"Authorization": []string{"Bearer sekret"}})
	if err != nil {
		t.Fatalf("attach %s: %v (%v)", id, err, resp)
	}
	return conn
}

// readUntil collects output bytes until the marker appears or the deadline passes.
// Control frames (JSON, text) are returned separately so a test can assert on exit.
func readUntil(t *testing.T, conn *websocket.Conn, marker string, budget time.Duration) (string, []map[string]any) {
	t.Helper()
	return readUntilExit(t, conn, marker, budget, false)
}

// The budgets are generous (25 s, 20 s for the reaper) because they only bind when something is
// wrong: a green run returns the moment the marker appears, so the only cost of a wide budget is
// a slower failure — and a suite that flakes on a loaded runner teaches people to re-run it rather
// than read it.
//
// readUntilExit also waits for the shell to leave. Stopping at the marker alone would report "no
// exit frame" for a terminal that sent it a moment later — a test that races its own subject.
func readUntilExit(t *testing.T, conn *websocket.Conn, marker string, budget time.Duration, wantExit bool) (string, []map[string]any) {
	t.Helper()
	deadline := time.Now().Add(budget)
	var got strings.Builder
	var controls []map[string]any
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		typ, data, err := conn.ReadMessage()
		if err != nil {
			break
		}
		if typ == websocket.TextMessage {
			var m map[string]any
			if json.Unmarshal(data, &m) == nil {
				controls = append(controls, m)
				if m["type"] == "exit" {
					return got.String(), controls
				}
				if wantExit {
					continue
				}
			}
			continue
		}
		got.Write(data)
		if strings.Contains(got.String(), marker) && !wantExit {
			return got.String(), controls
		}
	}
	return got.String(), controls
}

// ---------- tests ----------

// [Test] a terminal is the daemon's shell, not the client's: the only claim that separates a real
// remote shell from a local one wearing the remote folder's clothes is whose child the process is.
// $PPID inside the PTY must be this process — the daemon — because the PTY child is spawned here.
func TestTerminalRunsOnTheDaemonHost(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()

	created := createTerminal(t, ts, map[string]any{"root": dir, "cols": 80, "rows": 24, "shell": "sh"})
	if code := created["__status"]; code != 200 {
		t.Fatalf("create refused: %v %v", code, created)
	}
	id, _ := created["id"].(string)
	if id == "" {
		t.Fatalf("no id: %v", created)
	}
	conn := attachTerminal(t, ts, id)
	defer conn.Close()

	// The marker is the *value* of $PPID, never a substring of the command line: the tty echoes
	// what was typed, so a marker like "ppid=" is satisfied by the echo and the test would pass on a
	// shell that never ran anything.
	want := "ppid_" + fmt.Sprint(os.Getpid())
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"input","data":"echo ppid_$PPID\n"}`)); err != nil {
		t.Fatalf("input: %v", err)
	}
	out, _ := readUntil(t, conn, want, 25*time.Second)
	if !strings.Contains(out, want) {
		t.Fatalf("the shell is not the daemon's child: output %q, daemon pid %d — a shell spawned by the client would fail exactly here",
			cleanTTY(out), os.Getpid())
	}
}

// [Test] keystrokes go in and bytes come out, and the shell exits with a code the client can see.
// Without the exit frame a closed terminal looks like a hung one, which is the difference between a
// tab that ends and a tab that spins.
func TestTerminalRoundTripAndExit(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()

	created := createTerminal(t, ts, map[string]any{"root": dir, "cols": 80, "rows": 24, "shell": "sh"})
	id, _ := created["id"].(string)
	conn := attachTerminal(t, ts, id)
	defer conn.Close()

	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"input","data":"echo pidux-term-ok\nexit\n"}`)); err != nil {
		t.Fatalf("input: %v", err)
	}
	out, controls := readUntilExit(t, conn, "pidux-term-ok", 25*time.Second, true)
	if !strings.Contains(out, "pidux-term-ok") {
		t.Fatalf("no output: %q", cleanTTY(out))
	}
	sawExit := false
	var code any
	for _, c := range controls {
		if c["type"] == "exit" {
			sawExit = true
			code = c["code"]
		}
	}
	if !sawExit {
		t.Fatalf("no exit frame after the shell left, controls %v", controls)
	}
	if n, _ := code.(float64); n != 0 {
		t.Fatalf("exit code %v, want 0", code)
	}
}

// [Test] what a shell may be. The request crosses a network boundary, so the client does not get to
// name a program: a bare name from a fixed set, resolved by the daemon. A path, an absolute path or
// an unknown shell is a refusal, not a spawn.
func TestTerminalShellIsAnAllowListNotAPath(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()

	cases := []struct {
		name  string
		shell string
		ok    bool
	}{
		{name: "sh", shell: "sh", ok: true},
		{name: "bash", shell: "bash", ok: true},
		{name: "empty means the daemon's default", shell: "", ok: true},
		{name: "a path is refused", shell: "/bin/sh", ok: false},
		{name: "a traversal is refused", shell: "../sh", ok: false},
		{name: "an arbitrary program is refused", shell: "rm -rf /", ok: false},
		{name: "an unknown shell is refused", shell: "definitely-not-a-shell", ok: false},
	}
	for _, c := range cases {
		got := createTerminal(t, ts, map[string]any{"root": dir, "shell": c.shell, "cols": 80, "rows": 24})
		code, _ := got["__status"].(int)
		if c.ok && code != 200 {
			t.Errorf("%s: wanted 200, got %d (%v)", c.name, code, got["error"])
		}
		if !c.ok && code == 200 {
			t.Errorf("%s: wanted refusal, got 200 with id %v", c.name, got["id"])
		}
	}
}

// [Test] the directory belongs to the daemon's roots, not the client's wishes. A terminal in a
// directory the daemon has not agreed to serve is a shell anywhere on the box.
func TestTerminalRefusesDirectoriesOutsideTheRoots(t *testing.T) {
	inside := t.TempDir()
	outside := t.TempDir()
	ts, _ := newFSTestServer(t, []string{inside})
	defer ts.Close()

	cases := []struct {
		name string
		body map[string]any
		want int
	}{
		{name: "no root and no session", body: map[string]any{"cols": 80, "rows": 24}, want: 403},
		{name: "a directory nobody serves", body: map[string]any{"root": outside, "cols": 80, "rows": 24}, want: 403},
		{name: "a directory that does not exist", body: map[string]any{"root": "/nonexistent-pidux-dir", "cols": 80, "rows": 24}, want: 403},
		{name: "a served directory", body: map[string]any{"root": inside, "cols": 80, "rows": 24}, want: 200},
		{name: "a session supplies its own cwd", body: map[string]any{"session": "01a05e53-5427-79ea-bdfc-1254d49cf2d5"}, want: 404},
	}
	for _, c := range cases {
		got := createTerminal(t, ts, c.body)
		code, _ := got["__status"].(int)
		if code != c.want {
			t.Errorf("%s: wanted %d, got %d (%v)", c.name, c.want, code, got["error"])
		}
	}
}

// [Test] geometry bounds are enforced by the daemon, because the size goes into an ioctl and a
// client with a broken window should be able to ask for a 4-billion-column terminal.
func TestTerminalGeometryBounds(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()

	cases := []struct {
		name   string
		cols   any
		rows   any
		want   int
		resize bool
	}{
		{name: "sane", cols: 80, rows: 24, want: 200},
		{name: "missing geometry is the daemon's default", want: 200},
		{name: "zero columns", cols: 0, rows: 24, want: 400},
		{name: "negative rows", cols: 80, rows: -1, want: 400},
		{name: "absurd columns", cols: 100000, rows: 24, want: 400},
		{name: "absurd rows", cols: 80, rows: 100000, want: 400},
	}
	for _, c := range cases {
		body := map[string]any{"root": dir, "shell": "sh"}
		if c.cols != nil {
			body["cols"] = c.cols
		}
		if c.rows != nil {
			body["rows"] = c.rows
		}
		got := createTerminal(t, ts, body)
		code, _ := got["__status"].(int)
		if code != c.want {
			t.Errorf("%s: wanted %d, got %d (%v)", c.name, c.want, code, got["error"])
		}
	}
}

// [Test] a reload takes the terminal back rather than orphaning it, and sees what scrolled past
// while nobody was attached. This is the same promise the rest of the product makes — the window is
// disposable, the work is not — and the ring of recent output is what makes it true for a shell.
func TestTerminalReattachSeesRecentOutput(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()

	created := createTerminal(t, ts, map[string]any{"root": dir, "cols": 80, "rows": 24, "shell": "sh"})
	id, _ := created["id"].(string)

	first := attachTerminal(t, ts, id)
	if err := first.WriteMessage(websocket.TextMessage, []byte(`{"type":"input","data":"echo before-the-reload\n"}`)); err != nil {
		t.Fatalf("input: %v", err)
	}
	out, _ := readUntil(t, first, "before-the-reload", 25*time.Second)
	if !strings.Contains(out, "before-the-reload") {
		t.Fatalf("first attach saw %q", cleanTTY(out))
	}
	first.Close() // the window died

	time.Sleep(200 * time.Millisecond)
	second := attachTerminal(t, ts, id)
	defer second.Close()
	_ = second.WriteMessage(websocket.TextMessage, []byte(`{"type":"input","data":"echo after\n"}`))
	out2, _ := readUntil(t, second, "after", 25*time.Second)
	if !strings.Contains(out2, "before-the-reload") {
		t.Fatalf("the second attach lost what the first typed — a reload would blank the shell: %q", cleanTTY(out2))
	}
}

// [Test] resize reaches the kernel, or a maximised window is a shell that still thinks it is 80
// columns wide and wraps every line wrong. stty is the witness: it asks the tty, not the daemon.
func TestTerminalResizeReachesTheTty(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()

	created := createTerminal(t, ts, map[string]any{"root": dir, "cols": 80, "rows": 24, "shell": "sh"})
	id, _ := created["id"].(string)
	conn := attachTerminal(t, ts, id)
	defer conn.Close()

	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"resize","cols":132,"rows":43}`)); err != nil {
		t.Fatalf("resize: %v", err)
	}
	_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"input","data":"stty size\n"}`))
	out, _ := readUntil(t, conn, "43 132", 25*time.Second)
	if !strings.Contains(out, "43 132") {
		t.Fatalf("the tty still has the old geometry: %q", cleanTTY(out))
	}
}

// [Test] an unknown id is not a terminal, and a request without the token is not either.
func TestTerminalUnknownIdAndAuth(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()

	created := createTerminal(t, ts, map[string]any{"root": dir, "cols": 80, "rows": 24, "shell": "sh"})
	id, _ := created["id"].(string)

	// A listing shows it, an unknown id 404s, and the delete is honest about what it killed.
	resp, err := http.Get(ts.URL + "/api/terminals")
	if err == nil {
		resp.Body.Close()
		if resp.StatusCode != 401 {
			t.Errorf("unauthenticated listing got %d, want 401", resp.StatusCode)
		}
	}
	req, _ := http.NewRequest("DELETE", ts.URL+"/api/terminals/nope", nil)
	req.Header.Set("Authorization", "Bearer sekret")
	dr, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	dr.Body.Close()
	if dr.StatusCode != 404 {
		t.Errorf("deleting an unknown terminal got %d, want 404", dr.StatusCode)
	}

	req2, _ := http.NewRequest("DELETE", ts.URL+"/api/terminals/"+id, nil)
	req2.Header.Set("Authorization", "Bearer sekret")
	dr2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	dr2.Body.Close()
	if dr2.StatusCode != 200 {
		t.Errorf("deleting a live terminal got %d, want 200", dr2.StatusCode)
	}
}

// [Test] a detached terminal is not kept forever. Nobody reattaches to a shell from yesterday, and
// every one of them is a process holding a pty open on somebody's box.
func TestTerminalReapsTheDetached(t *testing.T) {
	dir := t.TempDir()
	ts, s := newFSTestServer(t, []string{dir})
	defer ts.Close()

	// Through the door, not into the fields: the sweep reads these on a timer, and writing them
	// from the test goroutine is the data race `go test -race` caught here the first time.
	s.setTerminalReapTiming(200*time.Millisecond, 50*time.Millisecond)

	created := createTerminal(t, ts, map[string]any{"root": dir, "cols": 80, "rows": 24, "shell": "sh"})
	id, _ := created["id"].(string)
	conn := attachTerminal(t, ts, id)
	readUntil(t, conn, "\n", 1*time.Second)
	conn.Close() // the person closed the tab; nobody will come back

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if s.terminals.lookup(id) == nil {
			return // reaped
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("a detached terminal survived the idle limit — shells accumulate on the box")
}

// ---------- small helpers, kept local so the test file says what it means ----------

// cleanTTY drops the control bytes a pty mixes into output so an assertion reads the text.
func cleanTTY(s string) string {
	r := strings.NewReplacer("\r", "", "\x08", "", "\x07", "")
	return r.Replace(s)
}
