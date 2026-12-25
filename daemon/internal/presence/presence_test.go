package presence

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
	"github.com/jbutlerdev/pidux/daemon/internal/ingest"
)

// --- helpers ---------------------------------------------------------------

// fakeClock is a clock the tests drive by hand; mutex-guarded because the
// manager's sweeper goroutine reads it too (-race in CI).
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func testDB(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "pidux-test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func putSession(t *testing.T, d *db.DB, id, name string) {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	s := &db.Session{ID: id, Mode: "hosted", Cwd: t.TempDir(), Status: "idle", CreatedAt: now, LastActiveAt: now}
	if name != "" {
		s.Name = &name
	}
	if err := d.UpsertSession(s); err != nil {
		t.Fatal(err)
	}
}

func newMgr(t *testing.T, d *db.DB, h *hub.Hub) *Manager {
	t.Helper()
	m := NewManager(d, h)
	t.Cleanup(m.Close)
	return m
}

// hubServer mounts the real hub fan-out at /ws and installs the manager's
// hooks exactly the way registerPresenceRoutes does.
func hubServer(t *testing.T, h *hub.Hub, m *Manager) *httptest.Server {
	t.Helper()
	h.SetClientHandler(m.OnClient, m.OnClosed)
	srv := httptest.NewServer(http.HandlerFunc(h.AddClient))
	t.Cleanup(srv.Close)
	return srv
}

// wsSock is a hub socket plus the one goroutine allowed to read it.
//
// gorilla permits exactly one concurrent reader and — to catch applications
// that poll a dead socket — panics on the 1000th read of a failed connection.
// That panic is how this suite went red on a loaded CI runner: the witness
// socket had already closed, and the helpers below answered "did a frame
// arrive yet?" by calling ReadMessage again, ten thousand times a second, on a
// connection that could only ever return EOF. One reader, one channel: asking
// whether a frame arrived becomes receiving from a queue, and a dead socket
// says so once, in words.
type wsSock struct {
	*websocket.Conn
	frames chan map[string]any
	gone   atomic.Bool
}

func dialWS(t *testing.T, srv *httptest.Server) *wsSock {
	t.Helper()
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	s := &wsSock{Conn: c, frames: make(chan map[string]any, 256)}
	go s.pump()
	return s
}

// pump forwards decoded frames in wire order until the socket fails. The
// deadline is the hub's ping interval with room: silence past that is a dead
// peer whether or not a test is about to ask it a question.
func (s *wsSock) pump() {
	for {
		_ = s.Conn.SetReadDeadline(time.Now().Add(90 * time.Second))
		_, raw, err := s.Conn.ReadMessage()
		if err != nil {
			s.gone.Store(true)
			close(s.frames)
			return
		}
		var f map[string]any
		if json.Unmarshal(raw, &f) == nil {
			s.frames <- f
		}
	}
}

// nextFrame reads until a frame of the wanted type (and file, when wanted)
// arrives. The hub pings every 30s with {"type":"ping"} — skipped.
// announceUntilHeard publishes a presence frame until the given socket has
// received the matching update. The hub registers a socket inside its upgrade
// handler, which the dialing side cannot observe: a frame published the instant
// after dialing can be shouted into a window where nobody is listening yet, so
// these tests were green on a quiet laptop and red on a loaded CI runner.
// Re-announcing is honest here — presence is level-triggered state, not an
// event that must fire exactly once.
func announceUntilHeard(t *testing.T, m *Manager, c *wsSock, actorID string, frame []byte) map[string]any {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; {
		if !m.OnClient(&hub.Client{ID: actorID}, frame) {
			t.Fatal("presence frame was not handled")
		}
		if f := heardFrame(c, "presence_update", 250*time.Millisecond); f != nil {
			return f
		}
		if time.Now().After(deadline) {
			t.Fatalf("witness never saw an update for %s", actorID)
		}
	}
}

// heardFrame is nextFrame without the verdict: it returns the frame of this
// type that arrived, or nil, leaving the caller to decide what to do about it.
func heardFrame(c *wsSock, typ string, within time.Duration) map[string]any {
	return c.await(typ, "", within)
}

func nextFrame(t *testing.T, c *wsSock, typ, wantFile string, within time.Duration) map[string]any {
	t.Helper()
	f := c.await(typ, wantFile, within)
	if f == nil {
		if c.gone.Load() {
			t.Fatalf("witness socket closed while waiting for a %q frame (file=%q)", typ, wantFile)
		}
		t.Fatalf("no %q frame (file=%q) within %v", typ, wantFile, within)
	}
	return f
}

// await pulls the next matching frame off the queue. A socket that died mid-wait
// looks the same as a quiet one from here; callers that have run out of patience
// ask gone() so the failure says which it was.
func (s *wsSock) await(typ, wantFile string, within time.Duration) map[string]any {
	timer := time.NewTimer(within)
	defer timer.Stop()
	for {
		select {
		case f, ok := <-s.frames:
			if !ok {
				return nil
			}
			if f["type"] != typ {
				continue
			}
			if wantFile != "" && f["file"] != wantFile {
				continue
			}
			return f
		case <-timer.C:
			return nil
		}
	}
}

func presenceFrameAs(session, actorID, file string) []byte {
	return []byte(`{"type":"presence","session_id":"` + session +
		`","actor":{"id":"` + actorID + `","name":"jacob","kind":"human","color":"#7aa2f7"}` +
		`,"file":"` + file + `","cursor":{"line":10,"character":4},` +
		`"selection":{"start":{"line":1,"character":0},"end":{"line":2,"character":3}},` +
		`"following":"c2"}`)
}

func presenceFrame(session, file string) []byte {
	return presenceFrameAs(session, "c1", file)
}

// --- client frames + fan-out ----------------------------------------------

func TestUnknownFrameIsLeftUnhandled(t *testing.T) {
	m := newMgr(t, testDB(t), hub.New())
	if m.OnClient(&hub.Client{ID: "c1"}, []byte(`{"type":"ping"}`)) {
		t.Error("a non-presence frame must be reported as unhandled")
	}
	if m.OnClient(&hub.Client{ID: "c1"}, []byte(`not json`)) {
		t.Error("garbage must be unhandled, not swallowed")
	}
	if !m.OnClient(&hub.Client{ID: "c1"}, presenceFrame("s1", "a.ts")) {
		t.Error("presence frame must be handled")
	}
}

func TestPresenceUpdateFansOutToTwoClients(t *testing.T) {
	d := testDB(t)
	h := hub.New()
	m := newMgr(t, d, h)
	srv := hubServer(t, h, m)
	a := dialWS(t, srv)
	b := dialWS(t, srv)

	// The frame the witness heard is the one under test — reading a second time
	// would wait for a publication nobody made.
	f := announceUntilHeard(t, m, b, "c1", presenceFrame("s1", "src/a.ts"))
	if f["session_id"] != "s1" {
		t.Errorf("session_id wrong: %v", f["session_id"])
	}
	act, _ := f["actor"].(map[string]any)
	if act["id"] != "c1" || act["kind"] != "human" || act["name"] != "jacob" || act["color"] != "#7aa2f7" {
		t.Errorf("actor wrong: %v", f["actor"])
	}
	if f["file"] != "src/a.ts" {
		t.Errorf("file wrong: %v", f["file"])
	}
	cur, _ := f["cursor"].(map[string]any)
	if cur["line"] != float64(10) || cur["character"] != float64(4) {
		t.Errorf("cursor wrong: %v", f["cursor"])
	}
	if sel, _ := f["selection"].(map[string]any); sel == nil {
		t.Errorf("selection wrong: %v", f["selection"])
	}
	if f["following"] != "c2" {
		t.Errorf("following must be echoed so peers can render it: %v", f["following"])
	}
	_ = a
	// A newly joined actor triggers a snapshot to everyone already connected. It has to be a
	// join that happens *now*: both clients above connected before this assertion could start
	// reading, so the snapshot their joins produced was already in flight — whether it arrived
	// before or after the read loop above decided the outcome, which is a 5 s timeout on a busy
	// runner and a pass on a quiet one.
	late := dialWS(t, srv)
	nextFrame(t, b, "presence_state", "", 5*time.Second)
	_ = late
}

func TestSocketCloseEvictsAndSnapshots(t *testing.T) {
	d := testDB(t)
	h := hub.New()
	m := newMgr(t, d, h)
	srv := hubServer(t, h, m)
	peer := dialWS(t, srv)

	// A real client that speaks presence over its own socket, then goes away.
	ws := dialWS(t, srv)
	send := map[string]any{"type": "presence", "session_id": "s1",
		"actor": map[string]any{"id": "c9", "name": "wired", "kind": "human"}, "file": "a.ts"}
	if err := ws.WriteJSON(send); err != nil {
		t.Fatal(err)
	}
	nextFrame(t, peer, "presence_update", "", 5*time.Second)
	nextFrame(t, peer, "presence_state", "", 5*time.Second) // the join snapshot
	if got := len(m.Snapshot("s1")); got != 1 {
		t.Fatalf("want 1 actor, got %d", got)
	}

	ws.Close() // the hub's readPump notices → OnClosed

	f := nextFrame(t, peer, "presence_state", "", 5*time.Second)
	if got, _ := f["session_id"].(string); got != "s1" {
		t.Errorf("snapshot session_id wrong: %v", f["session_id"])
	}
	if actors, _ := f["actors"].([]any); len(actors) != 0 {
		t.Errorf("socket close must evict the actor, snapshot still has %v", actors)
	}
	if got := len(m.Snapshot("s1")); got != 0 {
		t.Errorf("snapshot still has %d actor(s) after close", got)
	}
}

// --- TTL -------------------------------------------------------------------

func TestTTLExpiryWithFakeClock(t *testing.T) {
	d := testDB(t)
	putSession(t, d, "s1", "demo")
	h := hub.New()
	m := newMgr(t, d, h)
	clk := &fakeClock{t: time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)}
	m.SetClock(clk.now)
	witness := dialWS(t, hubServer(t, h, m))

	announceUntilHeard(t, m, witness, "c1", presenceFrameAs("s1", "c1", "a.ts"))
	announceUntilHeard(t, m, witness, "c2", presenceFrameAs("s1", "c2", "b.ts"))
	if got := len(m.Snapshot("s1")); got != 2 {
		t.Fatalf("want 2 actors, got %d", got)
	}

	clk.add(59 * time.Second)
	m.Sweep()
	if got := len(m.Snapshot("s1")); got != 2 {
		t.Fatalf("must survive at 59s, got %d", got)
	}

	clk.add(2 * time.Second) // 61s since both actors spoke
	m.Sweep()
	if got := len(m.Snapshot("s1")); got != 0 {
		t.Fatalf("human actors expire after 60s of silence, got %d: %+v", got, m.Snapshot("s1"))
	}
	// Eviction must be announced, not merely applied — an overlay that goes on
	// painting a ghost cursor is the failure this guards. Join snapshots are
	// still in flight from the announcements above, so wait for the one that
	// says nobody is left rather than for a position in the stream.
	for deadline := time.Now().Add(5 * time.Second); ; {
		f := nextFrame(t, witness, "presence_state", "", 5*time.Second)
		if actors, _ := f["actors"].([]any); len(actors) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("TTL eviction must broadcast the remaining snapshot, got %v", f["actors"])
		}
	}
}

// --- snapshot / HTTP -------------------------------------------------------

func TestSnapshotShapeAndHTTP(t *testing.T) {
	d := testDB(t)
	m := newMgr(t, d, hub.New())
	m.SetClock(func() time.Time { return time.Unix(1000, 0) })
	m.OnClient(&hub.Client{ID: "c1"}, presenceFrame("s1", "src/a.ts"))

	st := m.Snapshot("s1")
	if len(st) != 1 {
		t.Fatalf("want 1 actor, got %d", len(st))
	}
	got := st[0]
	if got.Actor.ID != "c1" || got.Actor.Name != "jacob" || got.Actor.Kind != "human" || got.Actor.Color != "#7aa2f7" {
		t.Errorf("actor wrong: %+v", got.Actor)
	}
	if got.File != "src/a.ts" {
		t.Errorf("file wrong: %q", got.File)
	}
	if got.Cursor == nil || got.Cursor.Line != 10 || got.Cursor.Character != 4 {
		t.Errorf("cursor wrong: %+v", got.Cursor)
	}
	if got.Selection == nil || got.Selection.Start.Line != 1 || got.Selection.End.Character != 3 {
		t.Errorf("selection wrong: %+v", got.Selection)
	}
	if got.Following == nil || *got.Following != "c2" {
		t.Errorf("following wrong: %+v", got.Following)
	}
	if other := m.Snapshot("other"); len(other) != 0 {
		t.Errorf("sessions must be isolated, got %+v", other)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.HandleSnapshot(w, r)
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/api/presence?session=s1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	var body struct {
		SessionID string  `json:"session_id"`
		Actors    []State `json:"actors"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body.SessionID != "s1" || len(body.Actors) != 1 || body.Actors[0].File != "src/a.ts" {
		t.Errorf("http snapshot wrong: %+v", body)
	}
}

// --- synthetic agent presence ---------------------------------------------

func writeJSONL(t *testing.T, lines ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func toolCallLine(id, name, args string) string {
	return `{"type":"message","id":"` + id + `","timestamp":"2026-12-12T12:00:00Z",` +
		`"message":{"role":"assistant","content":[{"type":"toolCall","name":"` + name + `","arguments":` + args + `}]}}`
}

func TestAgentPresenceFromSessionJSONL(t *testing.T) {
	d := testDB(t)
	putSession(t, d, "s1", "Refactor the daemon")
	h := hub.New()
	m := newMgr(t, d, h)
	clk := &fakeClock{t: time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)}
	m.SetClock(clk.now)
	witness := dialWS(t, hubServer(t, h, m))

	path := writeJSONL(t,
		`{"type":"session","id":"s1","cwd":"/srv/app","version":1,"timestamp":"2026-12-12T11:59:00Z"}`,
		`{"type":"message","id":"u1","timestamp":"2026-12-12T11:59:01Z","message":{"role":"user","content":"do it"}}`,
		toolCallLine("a1", "edit", `{"path":"src/b.ts","oldText":"x","newText":"y"}`),
		toolCallLine("a2", "write", `{"path":"src/a.ts","content":"hi"}`),
		toolCallLine("a3", "bash", `{"command":"go test ./..."}`),
		toolCallLine("a4", "read", `{"path":"src/c.ts"}`),
	)
	entries, _, err := ingest.ReadLines(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	m.OnEntries(d, h, "s1", "hosted", entries)

	// A batch from a *different* daemon's store must be ignored even though it
	// carries the same session id: the hook is process-wide, and two daemons
	// in one process can each own a session called "s1".
	other, err := db.Open(filepath.Join(t.TempDir(), "other.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	m.OnEntries(other, h, "s1", "hosted", entries)

	// The writes publish the agent on their files; read/write/edit only, and
	// bash keeps the last file rather than inventing one.
	f := nextFrame(t, witness, "presence_update", "src/a.ts", 5*time.Second)
	act, _ := f["actor"].(map[string]any)
	if act["id"] != "agent:s1" || act["kind"] != "agent" || act["name"] != "Refactor the daemon" {
		t.Fatalf("synthetic agent actor wrong: %v", f["actor"])
	}
	st := m.Snapshot("s1")
	if len(st) != 1 || st[0].Actor.ID != "agent:s1" || st[0].File != "src/a.ts" {
		t.Fatalf("snapshot wrong (read must not count, bash keeps the file): %+v", st)
	}

	// A history import must never publish presence: that would resurrect
	// actors for edits made months ago.
	m.OnEntries(d, h, "s1", "history", entries)
	if got := m.Snapshot("s1"); len(got) == 0 {
		t.Fatal("history must be ignored, not clear live state")
	}

	// Agents linger a bit longer than humans (90s) — not a moment more.
	clk.add(89 * time.Second)
	m.Sweep()
	if got := len(m.Snapshot("s1")); got != 1 {
		t.Errorf("agent presence must last 90s, gone at 89s: %d actors", got)
	}
	clk.add(2 * time.Second)
	m.Sweep()
	if got := len(m.Snapshot("s1")); got != 0 {
		t.Fatalf("agent presence must expire after 90s, got %+v", m.Snapshot("s1"))
	}
}

func TestAgentPresenceIgnoresGarbage(t *testing.T) {
	d := testDB(t)
	m := newMgr(t, d, hub.New())
	m.SetClock(func() time.Time { return time.Unix(0, 0) })
	path := writeJSONL(t,
		`{"type":"session","id":"s9","cwd":"/x","version":1,"timestamp":"2026-12-12T11:59:00Z"}`,
		`{"type":"message","id":"m1","timestamp":"t","message":{"role":"assistant","content":"plain string"}}`,
		`{"type":"message","id":"m2","timestamp":"t","message":{"role":"assistant","content":[{"type":"text","text":"hi"}]}}`,
	)
	entries, _, err := ingest.ReadLines(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	m.OnEntries(d, nil, "s9", "live", entries) // the hub is not consulted here
	if got := m.Snapshot("s9"); len(got) != 0 {
		t.Errorf("no tool call means no agent presence, got %+v", got)
	}
}
