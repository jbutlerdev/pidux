package api

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/jbutlerdev/pidux/daemon/internal/components"
	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
)

// A Server with only what the component routes touch: sqlite, a hub with no
// clients, and the component cache.
func compTestServer(t *testing.T) *Server {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "pidux.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if err := d.UpsertSession(&db.Session{
		ID: "sess-1", Mode: "hosted", Cwd: "/tmp", Status: "running",
		CreatedAt: "2026-01-01T00:00:00Z", LastActiveAt: "2026-01-01T00:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	return &Server{db: d, hub: hub.New(), comps: components.NewStore()}
}

func TestComponentPublishREST(t *testing.T) {
	s := compTestServer(t)

	// unknown session id must not create cache entries
	{
		raw, _ := json.Marshal(map[string]any{"id": "subagent", "tree": map[string]any{"type": "text", "text": "x"}})
		r := httptest.NewRequest("POST", "/api/sessions/nope/component", bytes.NewReader(raw))
		r.SetPathValue("id", "nope")
		w := httptest.NewRecorder()
		s.handleComponentPublish(w, r)
		if w.Code != 404 {
			t.Fatalf("unknown session: got %d, want 404", w.Code)
		}
	}

	// a hosted child publishes a card
	{
		raw, _ := json.Marshal(map[string]any{
			"id": "subagent", "title": "Subagents",
			"tree": map[string]any{"type": "thread", "title": "Subagents (1)", "text": "scout: running"},
		})
		r := httptest.NewRequest("POST", "/api/sessions/sess-1/component", bytes.NewReader(raw))
		r.SetPathValue("id", "sess-1")
		w := httptest.NewRecorder()
		s.handleComponentPublish(w, r)
		if w.Code != 200 {
			t.Fatalf("publish: got %d %s, want 200", w.Code, w.Body.String())
		}
	}
	list := s.comps.List("sess-1")
	if len(list) != 1 || list[0].ID != "subagent" {
		t.Fatalf("after publish: %+v", list)
	}

	// re-publishing the same id replaces the tree, it does not add a card
	{
		raw, _ := json.Marshal(map[string]any{
			"id":   "subagent",
			"tree": map[string]any{"type": "thread", "title": "Subagents (0)", "text": "none"},
		})
		r := httptest.NewRequest("POST", "/api/sessions/sess-1/component", bytes.NewReader(raw))
		r.SetPathValue("id", "sess-1")
		w := httptest.NewRecorder()
		s.handleComponentPublish(w, r)
		if w.Code != 200 {
			t.Fatalf("re-publish: got %d", w.Code)
		}
	}
	if list := s.comps.List("sess-1"); len(list) != 1 || !bytes.Contains(list[0].Tree, []byte("Subagents (0)")) {
		t.Fatalf("tree was not replaced: %+v", list)
	}

	// reserved ids are the daemon's — its own cards answer their button presses
	for _, id := range []string{"pidux:cron", "pidux:goal"} {
		raw, _ := json.Marshal(map[string]any{"id": id, "tree": map[string]any{"type": "text", "text": "x"}})
		r := httptest.NewRequest("POST", "/api/sessions/sess-1/component", bytes.NewReader(raw))
		r.SetPathValue("id", "sess-1")
		w := httptest.NewRecorder()
		s.handleComponentPublish(w, r)
		if w.Code != 400 {
			t.Errorf("reserved id %q: got %d, want 400", id, w.Code)
		}
	}

	// structurally broken trees are rejected (nothing for the app to render)
	{
		raw, _ := json.Marshal(map[string]any{"id": "subagent", "tree": map[string]any{"title": "no type, no text"}})
		r := httptest.NewRequest("POST", "/api/sessions/sess-1/component", bytes.NewReader(raw))
		r.SetPathValue("id", "sess-1")
		w := httptest.NewRecorder()
		s.handleComponentPublish(w, r)
		if w.Code != 400 {
			t.Errorf("bad tree: got %d, want 400", w.Code)
		}
	}

	// and it comes back down when the extension is done with it
	{
		raw, _ := json.Marshal(map[string]any{"id": "subagent"})
		r := httptest.NewRequest("POST", "/api/sessions/sess-1/component_remove", bytes.NewReader(raw))
		r.SetPathValue("id", "sess-1")
		w := httptest.NewRecorder()
		s.handleComponentRemove(w, r)
		if w.Code != 200 {
			t.Fatalf("remove: got %d", w.Code)
		}
	}
	if list := s.comps.List("sess-1"); len(list) != 0 {
		t.Fatalf("after remove: %+v", list)
	}

	// a daemon-owned card survives an extension's remove attempt
	if _, err := s.comps.Set("sess-1", "pidux:cron", "Scheduled jobs", json.RawMessage(`{"type":"text","text":"jobs"}`)); err != nil {
		t.Fatal(err)
	}
	s.removeComponent("sess-1", "pidux:cron")
	if list := s.comps.List("sess-1"); len(list) != 1 {
		t.Fatalf("daemon card was deletable by an extension: %+v", list)
	}
}

// The app's ✕ on a component card. Dismiss has to work for a *hosted* session
// — it has no extension WS to forward to — so the daemon answers it itself and
// remembers the tree that was showing: the extension may keep publishing (it
// does, on every reconnect) without resurrecting a card the user closed.
func TestComponentDismissFromTheApp(t *testing.T) {
	s := compTestServer(t)
	tree := map[string]any{"type": "thread", "title": "Subagents · recent (1)", "live": false,
		"text": "scout: done", "children": []any{}}
	pub := func() {
		raw, _ := json.Marshal(map[string]any{"id": "subagent", "title": "Subagents", "tree": tree})
		r := httptest.NewRequest("POST", "/api/sessions/sess-1/component", bytes.NewReader(raw))
		r.SetPathValue("id", "sess-1")
		w := httptest.NewRecorder()
		s.handleComponentPublish(w, r)
		if w.Code != 200 {
			t.Fatalf("publish: got %d %s", w.Code, w.Body.String())
		}
	}
	pub()
	if got := s.comps.List("sess-1"); len(got) != 1 {
		t.Fatalf("nothing published: %+v", got)
	}

	{
		raw, _ := json.Marshal(map[string]any{"id": "subagent", "action": "dismiss"})
		r := httptest.NewRequest("POST", "/api/sessions/sess-1/component_action", bytes.NewReader(raw))
		r.SetPathValue("id", "sess-1")
		w := httptest.NewRecorder()
		s.handleComponentAction(w, r)
		if w.Code != 200 {
			t.Fatalf("dismiss: got %d %s", w.Code, w.Body.String())
		}
	}
	if got := s.comps.List("sess-1"); len(got) != 0 {
		t.Fatalf("dismissed card still listed: %+v", got)
	}

	// the extension repaints/reconnects with the same tree: stays closed
	pub()
	if got := s.comps.List("sess-1"); len(got) != 0 {
		t.Fatalf("closed card came back on an identical republish: %+v", got)
	}

	// new work is something new to show: it appears again
	tree["title"] = "Subagents (2)"
	tree["live"] = true
	pub()
	if got := s.comps.List("sess-1"); len(got) != 1 {
		t.Fatalf("changed card did not reappear: %+v", got)
	}

	// dismissing something that is not there is a no-op, not an error
	{
		raw, _ := json.Marshal(map[string]any{"id": "not-there", "action": "dismiss"})
		r := httptest.NewRequest("POST", "/api/sessions/sess-1/component_action", bytes.NewReader(raw))
		r.SetPathValue("id", "sess-1")
		w := httptest.NewRecorder()
		s.handleComponentAction(w, r)
		if w.Code != 200 {
			t.Fatalf("dismiss of absent card: got %d", w.Code)
		}
	}
}
