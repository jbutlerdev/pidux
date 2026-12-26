package presence

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jbutlerdev/pidux/daemon/internal/hub"
)

// §3's viewport: the visible line range of the actor's active editor. The wire
// speaks snake_case (`start_line`/`end_line`) like every other presence field,
// and the field is optional: a client that has not scrolled yet says nothing
// rather than describing a rect at line 0.

// presenceFrameViewport is presenceFrameAs with the optional viewport spelled
// out ("" omits the key entirely — an explicit null is a different case).
func presenceFrameViewport(session, actorID, viewport string) []byte {
	body := `{"type":"presence","session_id":"` + session +
		`","actor":{"id":"` + actorID + `","name":"jacob","kind":"human"}` +
		`,"file":"a.ts","cursor":{"line":3,"character":0}`
	if viewport != "" {
		body += `,"viewport":` + viewport
	}
	return []byte(body + `}`)
}

func vp(start, end int) *Viewport { return &Viewport{StartLine: start, EndLine: end} }

// --- ingest / storage ------------------------------------------------------

func TestViewportStoredPerActor(t *testing.T) {
	tests := []struct {
		name   string
		frames []string // each is a viewport JSON value; "" omits the key
		want   *Viewport
	}{
		{name: "a rect is stored", frames: []string{`{"start_line":5,"end_line":12}`}, want: vp(5, 12)},
		{name: "a one-line window is a rect", frames: []string{`{"start_line":7,"end_line":7}`}, want: vp(7, 7)},
		{name: "no viewport means no viewport", frames: []string{""}, want: nil},
		{name: "an explicit null means no viewport", frames: []string{`null`}, want: nil},
		{name: "absent leaves the previous rect alone", frames: []string{`{"start_line":5,"end_line":12}`, ``}, want: vp(5, 12)},
		{name: "a scroll replaces the rect", frames: []string{`{"start_line":5,"end_line":12}`, `{"start_line":40,"end_line":61}`}, want: vp(40, 61)},
		// A zeroed rect would paint over the whole file, so it is refused the
		// same way nonsense is rather than stored and drawn.
		{name: "a zeroed rect is refused", frames: []string{`{"start_line":0,"end_line":0}`}, want: nil},
		{name: "a zeroed rect does not clobber a good one", frames: []string{`{"start_line":5,"end_line":12}`, `{"start_line":0,"end_line":0}`}, want: vp(5, 12)},
		{name: "endLine before startLine is refused", frames: []string{`{"start_line":9,"end_line":8}`}, want: nil},
		{name: "a backwards rect does not clobber a good one", frames: []string{`{"start_line":5,"end_line":12}`, `{"start_line":9,"end_line":8}`}, want: vp(5, 12)},
		{name: "a negative start is refused", frames: []string{`{"start_line":-3,"end_line":20}`}, want: nil},
		{name: "a missing end is nonsense", frames: []string{`{"start_line":3}`}, want: nil},
		// The daemon never sees the file, so an over-long end is the client's
		// clamp problem, not a reason to drop what the actor is actually looking at.
		{name: "endLine past the end of the document is tolerated", frames: []string{`{"start_line":1,"end_line":100000}`}, want: vp(1, 100000)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := newMgr(t, testDB(t), hub.New())
			m.SetClock(func() time.Time { return time.Unix(1000, 0) })
			for _, v := range tc.frames {
				if !m.OnClient(&hub.Client{ID: "c1"}, presenceFrameViewport("s1", "c1", v)) {
					t.Fatal("presence frame was not handled")
				}
			}
			st := m.Snapshot("s1")
			if len(st) != 1 {
				t.Fatalf("want 1 actor, got %d", len(st))
			}
			got := st[0].Viewport
			switch {
			case tc.want == nil && got != nil:
				t.Errorf("viewport must be absent, got %+v", *got)
			case tc.want != nil && got == nil:
				t.Errorf("viewport must be %+v, got absent", *tc.want)
			case tc.want != nil && (got.StartLine != tc.want.StartLine || got.EndLine != tc.want.EndLine):
				t.Errorf("viewport wrong: got %+v want %+v", *got, *tc.want)
			}
		})
	}
}

func TestViewportWireNamesAreSnakeCase(t *testing.T) {
	b, err := json.Marshal(State{Actor: Actor{ID: "c1", Kind: "human"}, Viewport: vp(4, 9)})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte(`"viewport":{"start_line":4,"end_line":9}`)) {
		t.Errorf("wire shape wrong (snake_case is the §3 convention): %s", b)
	}
	// Absent must be absent, not a zeroed rect: the client inherits the previous
	// value only while the key is missing.
	b, err = json.Marshal(State{Actor: Actor{ID: "c1", Kind: "human"}})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte("viewport")) {
		t.Errorf("an actor with no viewport must omit the key: %s", b)
	}
}

// --- relay -----------------------------------------------------------------

// actorFrame is the wire shape a client writes on /ws; a nil viewport omits the
// key, which is a different statement than sending null.
func actorFrame(viewport map[string]any) map[string]any {
	f := map[string]any{"type": "presence", "session_id": "s1",
		"actor": map[string]any{"id": "c1", "name": "jacob", "kind": "human"}, "file": "a.ts",
		"cursor": map[string]any{"line": 3, "character": 0}}
	if viewport != nil {
		f["viewport"] = viewport
	}
	return f
}

// publishUntilHeard writes from A's socket until B has seen the update. The hub
// registers a socket inside its upgrade handler, so a frame written the instant
// after dialing can land in a window where nobody is listening yet; presence is
// level-triggered state, so re-announcing is the honest retry.
func publishUntilHeard(t *testing.T, a, b *wsSock, frame map[string]any) map[string]any {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; {
		if err := a.WriteJSON(frame); err != nil {
			t.Fatal(err)
		}
		if f := heardFrame(b, "presence_update", 250*time.Millisecond); f != nil {
			return f
		}
		if time.Now().After(deadline) {
			t.Fatal("subscriber never saw an update for the actor's viewport")
		}
	}
}

// drainQueue swallows what is already queued, so the next read can only be
// answered by a publication made after this returns.
func drainQueue(t *testing.T, s *wsSock) {
	t.Helper()
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
		if heardFrame(s, "presence_update", 100*time.Millisecond) == nil {
			return
		}
	}
}

func TestViewportSetByOneActorReachesAnother(t *testing.T) {
	h := hub.New()
	m := newMgr(t, testDB(t), h)
	srv := hubServer(t, h, m)
	a := dialWS(t, srv) // the actor whose viewport is published, over its own socket
	b := dialWS(t, srv) // the subscriber that has to see it

	f := publishUntilHeard(t, a, b, actorFrame(map[string]any{"start_line": 41, "end_line": 62}))
	vp, _ := f["viewport"].(map[string]any)
	if vp == nil {
		t.Fatalf("subscriber never heard the viewport: %v", f)
	}
	if vp["start_line"] != float64(41) || vp["end_line"] != float64(62) {
		t.Errorf("viewport wrong on the wire: %v", f["viewport"])
	}

	// A cursor beat without a viewport must not blank what B is drawing: the
	// daemon relays the actor's last known rect.
	drainQueue(t, b)
	f = publishUntilHeard(t, a, b, actorFrame(nil))
	vp, _ = f["viewport"].(map[string]any)
	if vp == nil || vp["start_line"] != float64(41) || vp["end_line"] != float64(62) {
		t.Errorf("an absent viewport must leave the previous one alone, got %v", f["viewport"])
	}
}

func TestViewportRidesTheHTTPSnapshot(t *testing.T) {
	m := newMgr(t, testDB(t), hub.New())
	m.SetClock(func() time.Time { return time.Unix(1000, 0) })
	m.OnClient(&hub.Client{ID: "c1"}, presenceFrameViewport("s1", "c1", `{"start_line":2,"end_line":40}`))

	srv := httptest.NewServer(http.HandlerFunc(m.HandleSnapshot))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/api/presence?session=s1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		Actors []State `json:"actors"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if len(body.Actors) != 1 || body.Actors[0].Viewport == nil {
		t.Fatalf("snapshot lost the viewport: %+v", body.Actors)
	}
	if got := body.Actors[0].Viewport; got.StartLine != 2 || got.EndLine != 40 {
		t.Errorf("snapshot viewport wrong: %+v", *got)
	}
}

// A viewport is a rect in a *file*. The rule that keeps a stale rect from blanking a live one
// ("absent leaves the previous rect alone") must not carry that rect into the next document:
// someone scrolling b.ts while a colleague's last beat was in a.ts would otherwise see them
// "reading" lines 100-130 of a file they never opened. That is the exact confident lie the
// feature exists to remove, so the inheritance is file-scoped.
func TestViewportDoesNotFollowTheActorIntoAnotherFile(t *testing.T) {
	m := newMgr(t, testDB(t), hub.New())
	m.SetClock(func() time.Time { return time.Unix(1000, 0) })
	client := &hub.Client{ID: "c1"}
	beats := func(file, viewport string) {
		frame := `{"type":"presence","session_id":"s1","actor":{"id":"c1","name":"jacob","kind":"human"},"file":"` + file +
			`","cursor":{"line":3,"character":0}`
		if viewport != "" {
			frame += `,"viewport":` + viewport
		}
		if !m.OnClient(client, []byte(frame+"}")) {
			t.Fatal("presence frame was not handled")
		}
	}

	// Reading a.ts, lines 100-130.
	beats("a.ts", `{"start_line":100,"end_line":130}`)
	if got := m.Snapshot("s1")[0].Viewport; got == nil || got.StartLine != 100 {
		t.Fatalf("the rect was not stored: %+v", got)
	}

	// Then a cursor beat in b.ts that says nothing about a viewport.
	beats("b.ts", "")
	st := m.Snapshot("s1")
	if st[0].File != "b.ts" {
		t.Fatalf("the actor did not move: file=%q", st[0].File)
	}
	if st[0].Viewport != nil {
		t.Fatalf("a.ts's reading position was carried into b.ts: %+v — a reader would be drawn in a document nobody opened", st[0].Viewport)
	}

	// Same file still inherits: that is the case the rule must not break, or every scroll-free
	// beat would blink the colleague's rect out of existence.
	beats("b.ts", `{"start_line":2,"end_line":9}`)
	beats("b.ts", "")
	if got := m.Snapshot("s1")[0].Viewport; got == nil || got.StartLine != 2 || got.EndLine != 9 {
		t.Fatalf("a beat in the same file lost the rect: %+v", got)
	}
}

// Silence and null are different sentences and the old *Viewport field could not tell them apart.
// The overlay publishes null for exactly one case — the actor has no active editor — and if that
// reads as silence, a rect somebody reported can never be taken back: it stands on every peer's
// screen while they scroll away, close the file, or walk off, kept alive by unrelated cursor beats.
func TestExplicitNullClearsTheRect(t *testing.T) {
	m := newMgr(t, testDB(t), hub.New())
	m.SetClock(func() time.Time { return time.Unix(1000, 0) })
	client := &hub.Client{ID: "c1"}
	beats := func(viewport string) {
		frame := `{"type":"presence","session_id":"s1","actor":{"id":"c1","name":"jacob","kind":"human"},"file":"a.ts","cursor":{"line":3,"character":0}`
		if viewport != "" {
			frame += `,"viewport":` + viewport
		}
		if !m.OnClient(client, []byte(frame+"}")) {
			t.Fatal("presence frame was not handled")
		}
	}

	beats(`{"start_line":100,"end_line":130}`)
	if got := m.Snapshot("s1")[0].Viewport; got == nil {
		t.Fatal("the rect was never stored")
	}
	// A cursor beat in the same file: silence, so the rect stays (that half must not regress).
	beats("")
	if got := m.Snapshot("s1")[0].Viewport; got == nil || got.StartLine != 100 {
		t.Fatalf("silence lost the rect: %+v", got)
	}
	// Now the actor says they are not looking at anything. That is a claim, and it clears.
	beats("null")
	if got := m.Snapshot("s1")[0].Viewport; got != nil {
		t.Fatalf("an explicit null was swallowed as silence — the rect would hang on peers' screens: %+v", got)
	}
}

// Refusing nonsense must not also erase what was already good: a bogus rect is silence, not a claim.
func TestNonsenseRectIsSilenceNotAClear(t *testing.T) {
	m := newMgr(t, testDB(t), hub.New())
	m.SetClock(func() time.Time { return time.Unix(1000, 0) })
	client := &hub.Client{ID: "c1"}
	beats := func(viewport string) {
		frame := `{"type":"presence","session_id":"s1","actor":{"id":"c1","name":"jacob","kind":"human"},"file":"a.ts","cursor":{"line":3,"character":0}`
		if viewport != "" {
			frame += `,"viewport":` + viewport
		}
		m.OnClient(client, []byte(frame+"}"))
	}
	beats(`{"start_line":4,"end_line":9}`)
	beats(`{"start_line":0,"end_line":0}`)
	if got := m.Snapshot("s1")[0].Viewport; got == nil || got.StartLine != 4 {
		t.Fatalf("a refused rect erased the good one instead of being ignored: %+v", got)
	}
}
