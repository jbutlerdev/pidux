package api

import (
	"encoding/json"
	"fmt"
	"github.com/gorilla/websocket"
	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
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

// ioTicket mints a fresh attach ticket for a terminal the normal way — the Authorization header.
func ioTicket(t *testing.T, ts *httptest.Server, id string) string {
	t.Helper()
	req, err := http.NewRequest("POST", ts.URL+"/api/terminals/"+id+"/io-ticket", nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer sekret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("ticket: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("ticket mint refused: %d", resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("ticket decode: %v", err)
	}
	ticket, _ := out["ticket"].(string)
	if ticket == "" {
		t.Fatalf("no ticket in %v", out)
	}
	return ticket
}

// attachTerminal opens the io websocket and returns the connection. Tickets are single-use, so
// every attach mints its own — the helper cannot cache one and reuse it.
func attachTerminal(t *testing.T, ts *httptest.Server, id string) *websocket.Conn {
	t.Helper()
	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/terminals/" + id + "/io?ticket=" + ioTicket(t, ts, id)
	conn, resp, err := websocket.DefaultDialer.Dial(url, nil)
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

// --- findings from the review of the first cut -----------------------------
//
// Each of these exists because a reviewer found the behaviour missing, not because the happy
// path was untested: the four tests above all passed while a stalled laptop could freeze a shell,
// a replaced window stayed live, a reload scrambled output, and a session id walked around the
// roots gate into a shell.

// A window that stops reading must cost itself a terminal, never the shell. Without a write
// deadline the pump blocks on the socket buffer, stops draining the pty, the kernel buffer fills
// and the program blocks on write — every later window, and the shell itself, inherit a corpse.
func TestTerminalStalledReaderCannotFreezeTheShell(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()

	created := createTerminal(t, ts, map[string]any{"root": dir})
	id, _ := created["id"].(string)

	// Attaches and never reads a single frame.
	stalled := attachTerminal(t, ts, id)
	defer stalled.Close()
	if err := stalled.WriteMessage(websocket.TextMessage,
		[]byte(`{"type":"input","data":"for i in $(seq 1 40000); do echo padding-$i; done\n"}`)); err != nil {
		t.Fatalf("stalled input: %v", err)
	}

	// A second window takes the screen and behaves itself. It must see its own command's output
	// even though a reader is wedged somewhere behind it.
	live := attachTerminal(t, ts, id)
	defer live.Close()
	if err := live.WriteMessage(websocket.TextMessage,
		[]byte(`{"type":"input","data":"echo STALL-FREE\n"}`)); err != nil {
		t.Fatalf("live input: %v", err)
	}
	out, _ := readUntil(t, live, "STALL-FREE", 25*time.Second)
	if !strings.Contains(out, "STALL-FREE") {
		t.Fatalf("a stalled reader froze the shell: %q", cleanTTY(out))
	}
}

// The replaced window must be hung up on, not left as a live input channel into a shell whose
// output now goes elsewhere.
func TestTerminalSecondAttachClosesTheFirst(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()

	created := createTerminal(t, ts, map[string]any{"root": dir})
	id, _ := created["id"].(string)

	first := attachTerminal(t, ts, id)
	second := attachTerminal(t, ts, id)
	defer second.Close()

	// Drain, do not read one frame: the prompt was already queued to the first window before the
	// reload, and a queued frame is not a live connection. What must end is the connection.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_ = first.SetReadDeadline(time.Now().Add(1 * time.Second))
		if _, _, err := first.ReadMessage(); err != nil {
			first.Close()
			return // it ended, which is the requirement
		}
	}
	first.Close()
	t.Fatal("the replaced window is still open after 5s — its person is typing blind into a shell that answers someone else")
}

// Reloading mid-print is the thin client's whole point, and it is where replay races show: bytes
// delivered live before the snapshot was written appear twice, or newer bytes arrive before older
// ones and the scrollback reads like the shell stuttered.
func TestTerminalReplayKeepsOrderUnderReload(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()

	created := createTerminal(t, ts, map[string]any{"root": dir})
	id, _ := created["id"].(string)

	first := attachTerminal(t, ts, id)
	frame, _ := json.Marshal(map[string]any{"type": "input", "data": "for i in $(seq 1 400); do echo \"N$i\"; done\n"})
	if err := first.WriteMessage(websocket.TextMessage, frame); err != nil {
		first.Close()
		t.Fatalf("input: %v", err)
	}
	// Reload only once the loop is demonstrably printing. Reload after the shell has finished and
	// you test the replay but not the race, and the race is the defect.
	if out, _ := readUntil(t, first, "N5", 25*time.Second); !strings.Contains(out, "N5") {
		first.Close()
		t.Fatalf("the sequence never started: %q", brief(cleanTTY(out)))
	}
	second := attachTerminal(t, ts, id)
	defer second.Close()
	first.Close()

	out, _ := readUntil(t, second, "N400", 25*time.Second)
	seen := map[int]bool{}
	last := 0
	for _, m := range numberTokenRe.FindAllStringSubmatch(cleanTTY(out), -1) {
		n, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		if seen[n] {
			t.Fatalf("line N%d was delivered twice to the reloaded window — replay and live output overlapped: %q", n, brief(cleanTTY(out)))
		}
		if n < last {
			t.Fatalf("output went backwards after a reload: %d after %d", n, last)
		}
		seen[n], last = true, n
	}
	for n := 1; n <= 400; n++ {
		if !seen[n] {
			t.Fatalf("the reloaded window never received N%d — bytes printed during the replay were lost (saw %d of 400, first=%d last=%d)",
				n, len(seen), lowestSeen(seen), last)
		}
	}
}

// lowestSeen reports the smallest sequence number the reloaded window actually received.
func lowestSeen(seen map[int]bool) int {
	for n := 1; n <= 400; n++ {
		if seen[n] {
			return n
		}
	}
	return 0
}

var numberTokenRe = regexp.MustCompile(`N(\d{1,4})\b`)

// brief keeps a failure message readable without dumping 60 KB of padding into the log.
func brief(s string) string {
	if len(s) > 400 {
		return s[:400] + "…"
	}
	return s
}

// `session` is a door into a directory the daemon never agreed to serve. The file routes ask
// FSRoots; resolveRoot's session branch answers from the database and does not, so the terminal —
// the widest thing you can do with a directory — has to ask for itself.
func TestTerminalSessionOutsideTheRootsIsRefused(t *testing.T) {
	dir := t.TempDir()
	ts, srv := newFSTestServer(t, []string{dir})
	defer ts.Close()

	elsewhere := t.TempDir() // a directory nobody put in fs_roots
	if err := os.WriteFile(filepath.Join(elsewhere, "history.txt"), []byte("old work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := srv.db.UpsertSession(&db.Session{ID: "sess-outside", Cwd: elsewhere, Status: "stopped"}); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	// Reads of that directory are deliberately ALLOWED through the session door: opening a
	// session's transcript and files is why FSRoots was loosened at all, and a session adopted
	// from history legitimately lives outside the roots. If this ever starts refusing, that is a
	// product decision, not a security fix — and it strands history.
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/fs/read?session=sess-outside&path=history.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer sekret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("fs read: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("a session's own files must stay openable (history would not read): got %d, %s", resp.StatusCode, body)
	}

	// The shell is the other half of that door, and it closes. `session` answers "where does that
	// session live" from the database without consulting FSRoots; a terminal is the widest thing
	// anybody can do with a directory, so it asks the roots question itself.
	req, err = http.NewRequest(http.MethodPost, ts.URL+"/api/terminals", strings.NewReader(`{"session":"sess-outside"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer sekret")
	got, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("terminal create: %v", err)
	}
	body, _ = io.ReadAll(got.Body)
	got.Body.Close()
	if got.StatusCode != http.StatusForbidden {
		t.Fatalf("a shell opened in a directory the roots refuse: got %d, %s", got.StatusCode, body)
	}

	// And the same session inside the roots still works, so the guard is a boundary and not a wall.
	if err := srv.db.UpsertSession(&db.Session{ID: "sess-inside", Cwd: dir, Status: "stopped"}); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	created := createTerminal(t, ts, map[string]any{"session": "sess-inside"})
	if created["__status"] != 201 && created["__status"] != 200 {
		t.Fatalf("a terminal in a served session cwd was refused: %v", created)
	}
}

// The ceiling is only a ceiling if it fires.
func TestTerminalCapRefusesInsteadOfAccumulating(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()

	old := terminalCap
	terminalCap = 2
	defer func() { terminalCap = old }()

	for i := 0; i < 2; i++ {
		createTerminal(t, ts, map[string]any{"root": dir})
	}
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/terminals", strings.NewReader(`{"root":"`+dir+`"}`))
	req.Header.Set("Authorization", "Bearer sekret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("the 65th shell must be refused, not opened: got %d, %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "close one") {
		t.Fatalf("a refusal nobody can act on is not a refusal: %s", body)
	}
}

// --- keepalive -------------------------------------------------------------
//
// A laptop that lost its Wi-Fi mid-session holds a connection that is neither open nor closed.
// Without a ping, its keystrokes go nowhere, its window never learns, the person types into a
// terminal that stopped existing hours ago, and the daemon pins a pty and two goroutines open for
// the whole read deadline. These two tests are the two halves: ask, and act on not being answered.

// readIgnoringFrames drains a socket (ping/pong is answered inside ReadMessage) and reports the
// first read error, which is how a test sees the daemon hang up.
func readIgnoringFrames(conn *websocket.Conn, budget time.Duration) error {
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(time.Now().Add(1 * time.Second))
		if _, _, err := conn.ReadMessage(); err != nil {
			return err
		}
	}
	return nil
}

func TestTerminalPingsItsWindow(t *testing.T) {
	old := terminalPingInterval
	terminalPingInterval = 150 * time.Millisecond
	defer func() { terminalPingInterval = old }()

	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()
	created := createTerminal(t, ts, map[string]any{"root": dir})
	id, _ := created["id"].(string)

	conn := attachTerminal(t, ts, id)
	defer conn.Close()

	pinged := make(chan struct{}, 1)
	conn.SetPingHandler(func(appData string) error {
		select {
		case pinged <- struct{}{}:
		default:
		}
		return conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(time.Second))
	})
	// Pings are only dispatched while something reads, so read in the background.
	go func() { _ = readIgnoringFrames(conn, 5*time.Second) }()

	select {
	case <-pinged:
	case <-time.After(5 * time.Second):
		t.Fatal("the daemon never pinged its window — a half-open laptop would type into a dead terminal forever")
	}
}

func TestTerminalDropsAPeerThatNeverPongs(t *testing.T) {
	old := terminalPingInterval
	terminalPingInterval = 150 * time.Millisecond
	defer func() { terminalPingInterval = old }()

	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()
	created := createTerminal(t, ts, map[string]any{"root": dir})
	id, _ := created["id"].(string)

	conn := attachTerminal(t, ts, id)
	defer conn.Close()
	conn.SetPingHandler(func(string) error { return nil }) // be the dead laptop: never answer

	if err := readIgnoringFrames(conn, 8*time.Second); err == nil {
		t.Fatal("a peer that stopped answering pings kept its terminal: keystrokes would vanish silently, forever")
	}
}

// Reloading a tab on a shell that already ended must say so. On that path `attach` refuses to make
// the socket the screen, so the generic sendControl — which writes to `t.attached`, nil here —
// dropped the frame and the socket just closed: "the shell ended with code 1" and "the network
// dropped" looked identical, and one of them is a message while the other is a mystery.
func TestTerminalReattachToFinishedShellSaysHowItEnded(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()

	created := createTerminal(t, ts, map[string]any{"root": dir})
	id, _ := created["id"].(string)

	first := attachTerminal(t, ts, id)
	if err := first.WriteMessage(websocket.TextMessage, []byte(`{"type":"input","data":"exit 3\n"}`)); err != nil {
		t.Fatalf("input: %v", err)
	}
	readUntilExit(t, first, "", 25*time.Second, true)
	first.Close()

	late := attachTerminal(t, ts, id)
	defer late.Close()
	_ = late.SetReadDeadline(time.Now().Add(10 * time.Second))
	code := any(nil)
	for code == nil {
		typ, data, err := late.ReadMessage()
		if err != nil {
			t.Fatalf("the window that reopened a finished shell was hung up on with no explanation: %v", err)
		}
		if typ != websocket.TextMessage {
			continue
		}
		var frame map[string]any
		if json.Unmarshal(data, &frame) == nil && frame["type"] == "exit" {
			code = frame["code"]
		}
	}
	if fmt.Sprint(code) != "3" {
		t.Fatalf("the exit code did not survive the reload: got %v", code)
	}
}

// The shell inherits the daemon's environment so it can find PATH and HOME — and nothing the
// daemon keeps secret. config.go reads PIDUX_TOKEN from the environment, so in a great many
// deployments os.Environ() alone put a full daemon credential (fs writes, exec, sessions) in reach
// of one `env` command inside any remote shell, straight into the transcript.
func TestTerminalShellCannotReadTheDaemonToken(t *testing.T) {
	t.Setenv("PIDUX_TOKEN", "leaked-canary")
	t.Setenv("PIDUX_KEEP_ME", "") // the namespace goes; ordinary inheritance must not

	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()

	created := createTerminal(t, ts, map[string]any{"root": dir})
	id, _ := created["id"].(string)
	conn := attachTerminal(t, ts, id)
	defer conn.Close()

	if err := conn.WriteMessage(websocket.TextMessage,
		[]byte(`{"type":"input","data":"echo token=[${PIDUX_TOKEN}]; echo term=[$TERM]; E=ENV-; echo ${E}DONE\n"}`)); err != nil {
		t.Fatalf("input: %v", err)
	}
	// Two traps, both stepped in: the marker must not be a prefix of what we then assert (stopping
	// at "term=[" failed the test on its own read), and it must not appear literally in the command
	// we type — the tty echoes the command line, so a bare ENV-DONE satisfied readUntil before the
	// shell ever ran. And it must survive being JSON: the first attempt built its sentinel with ""
	// inside the frame's string value, which made the whole input frame invalid JSON that the daemon
	// correctly dropped — a silent test, which is the worst kind.
	out, _ := readUntil(t, conn, "ENV-DONE", 25*time.Second)
	cleaned := cleanTTY(out)
	if strings.Contains(cleaned, "leaked-canary") {
		t.Fatalf("the daemon's token is readable from a remote shell: %q", brief(cleaned))
	}
	if !strings.Contains(cleaned, "token=[]") {
		t.Fatalf("PIDUX_TOKEN was not removed, just renamed: %q", brief(cleaned))
	}
	// The other half of the contract: a shell that cannot find its binaries is not a feature.
	if !strings.Contains(cleaned, "term=[xterm-256color]") {
		t.Fatalf("the strip took the shell's own environment with it: %q", brief(cleaned))
	}
}

// TestTerminalResizeAfterExitIsRefused is about a descriptor number, not a status code.
//
// `wait` closes the pty master, and os.File.Fd() on a closed file returns 0. A resize issued
// against that value talks to the daemon's own stdin - and once that descriptor number has been
// recycled by an unrelated open, it talks to some OTHER terminal's master, so a window silently
// gets someone else's geometry. Nothing on the client could ever explain that, which is why the
// daemon refuses rather than issue an ioctl it cannot aim.
func TestTerminalResizeAfterExitIsRefused(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()

	idOf := func(name string) string {
		created := createTerminal(t, ts, map[string]any{"root": dir, "name": name})
		id, _ := created["id"].(string)
		if id == "" {
			t.Fatalf("no terminal id: %v", created)
		}
		return id
	}
	live, dead := idOf("live"), idOf("dead")

	// Take one shell to the end of its life so `wait` has closed the master. This is the state the
	// guard exists for, so it has to be produced rather than assumed.
	ws := attachTerminal(t, ts, dead)
	if err := ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"input","data":"exit 0\r"}`)); err != nil {
		t.Fatal(err)
	}
	readUntilExit(t, ws, "", 25*time.Second, true)
	ws.Close()

	resize := func(id string) (int, string) {
		b, _ := json.Marshal(map[string]any{"cols": 100, "rows": 30})
		req, err := http.NewRequest("POST", ts.URL+"/api/terminals/"+id+"/resize", strings.NewReader(string(b)))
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
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(out)
	}

	code, body := resize(dead)
	if code != http.StatusConflict {
		t.Fatalf("resizing a finished terminal: got %d, want 409 - %s", code, body)
	}
	if !strings.Contains(body, "finished") {
		t.Errorf("the client has to be able to tell the person what happened: %s", body)
	}

	// A live terminal must still resize, or this guard is only "resizing is broken". The WS path
	// deliberately answers nothing on success, so the observable is what the person would actually
	// see: the geometry the daemon reports for that terminal. If the guard refused too much, the
	// row would stay at its default size and this would go red.
	//
	// Polled, not read once: the resize is a frame the daemon has not necessarily processed by the
	// time the next GET lands, and a test that loses that race is a flake, not a finding.
	other := attachTerminal(t, ts, live)
	defer other.Close()
	if err := other.WriteMessage(websocket.TextMessage, []byte(`{"type":"resize","cols":77,"rows":21}`)); err != nil {
		t.Fatal(err)
	}
	last := map[string]any{}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		req, err := http.NewRequest("GET", ts.URL+"/api/terminals", nil)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer sekret")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		var page struct {
			Terminals []map[string]any `json:"terminals"`
		}
		err = json.NewDecoder(resp.Body).Decode(&page)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("decode list: %v", err)
		}
		for _, row := range page.Terminals {
			if row["id"] != live {
				continue
			}
			last = row
			if row["cols"] == float64(77) && row["rows"] == float64(21) {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the live terminal never reported the new geometry, last seen %v — the guard must "+
		"refuse finished shells only", last)
}

// A finished shell owns no pty and no process; it must neither block a new one forever nor sit in
// the list until the daemon is restarted. Before this, the reaper skipped exited terminals
// (`!t.exited`) while the cap counted them, so enough crashed windows produced a permanent 503
// telling the person to close a terminal they could not see.
func TestTerminalFinishedShellsDoNotPileUp(t *testing.T) {
	dir := t.TempDir()
	ts, srv := newFSTestServer(t, []string{dir})
	defer ts.Close()
	created := createTerminal(t, ts, map[string]any{"root": dir})
	id, _ := created["id"].(string)
	conn := attachTerminal(t, ts, id)
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"input","data":"exit\n"}`)); err != nil {
		t.Fatalf("input: %v", err)
	}
	_, controls := readUntilExit(t, conn, "", 25*time.Second, true)
	conn.Close()
	sawExit := false
	for _, c := range controls {
		if c["type"] == "exit" {
			sawExit = true
		}
	}
	if !sawExit {
		t.Fatal("the shell never reported its exit — the rest of this test would be theatre")
	}
	// Still listed for now: reattaching to a finished shell is how a reload learns the exit code.
	if !terminalListed(t, ts, id) {
		t.Fatalf("the finished shell vanished immediately — a reload can no longer tell you how it ended")
	}
	// A second shell is not held hostage by the corpse of the first.
	old := terminalCap
	terminalCap = 1
	defer func() { terminalCap = old }()
	second := createTerminal(t, ts, map[string]any{"root": dir})
	if st, _ := second["__status"].(int); st != 201 && st != 200 {
		t.Fatalf("a finished shell consumed a slot: %v", second)
	}
	// And once nobody has looked at the finished one for the idle window, the reaper forgets it.
	srv.terminals.reap(time.Now().Add(31*time.Minute), 30*time.Minute)
	if terminalListed(t, ts, id) {
		t.Fatal("the finished shell is immortal — its list entry and ring outlive every reason to keep them")
	}
}
func terminalListed(t *testing.T, ts *httptest.Server, id string) bool {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/terminals", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer sekret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	defer resp.Body.Close()
	var body struct {
		Terminals []struct {
			ID string `json:"id"`
		} `json:"terminals"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	for _, x := range body.Terminals {
		if x.ID == id {
			return true
		}
	}
	return false
}

// TestTerminalCreateExitLoopCannotGrowTheTableForever is the other half of a running-only cap.
//
// Counting only RUNNING shells is right for the person — a closed tab must not cost a slot — but
// the record stays in the table for up to the reaper's 30 minutes, still holding its replay ring.
// Reviewing the cap change surfaced exactly that: 60 create/exit cycles all answered 201 while
// len(byID) climbed without bound, so the daemon's memory grew while its terminal list looked
// almost empty. A ceiling that a loop can walk past is not a ceiling; this drives one.
func TestTerminalCreateExitLoopCannotGrowTheTableForever(t *testing.T) {
	prevCap, prevTracked := terminalCap, terminalMaxTracked
	terminalCap, terminalMaxTracked = 2, 6
	defer func() { terminalCap, terminalMaxTracked = prevCap, prevTracked }()

	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()

	listCount := func() int {
		req, err := http.NewRequest("GET", ts.URL+"/api/terminals", nil)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer sekret")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		defer resp.Body.Close()
		var page struct {
			Terminals []map[string]any `json:"terminals"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
			t.Fatalf("decode list: %v", err)
		}
		return len(page.Terminals)
	}

	for i := 0; i < 30; i++ {
		created := createTerminal(t, ts, map[string]any{"root": dir, "name": fmt.Sprintf("loop-%d", i)})
		// (a) The person must never be locked out by corpses they cannot see. Refusing here would be
		// the bug wearing a straight face: the slots are free, only the table is full. Asserted as
		// "not refused" rather than a literal 201 — this route answers 200 today, and the point of
		// the line is that no 503 came back, not which 2xx did.
		if code, _ := created["__status"].(int); code < 200 || code >= 300 {
			t.Fatalf("cycle %d: create refused (%d) while only finished shells were held: %v", i, code, created)
		}
		id, _ := created["id"].(string)

		ws := attachTerminal(t, ts, id)
		if err := ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"input","data":"exit 0\r"}`)); err != nil {
			ws.Close()
			t.Fatalf("cycle %d: input: %v", i, err)
		}
		readUntilExit(t, ws, "", 25*time.Second, true)
		ws.Close()

		// (b) And the table must stay bounded. This is the observable the person would use — the
		// list the daemon itself serves — not an internal counter the code could fudge.
		if n := listCount(); n > terminalMaxTracked {
			t.Fatalf("cycle %d: the daemon is holding %d records, over its ceiling of %d — "+
				"finished shells must be forgotten under pressure", i, n, terminalMaxTracked)
		}
	}
}
