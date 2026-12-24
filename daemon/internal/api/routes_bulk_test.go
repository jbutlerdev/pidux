package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/jbutlerdev/pidux/daemon/internal/changes"
	"github.com/jbutlerdev/pidux/daemon/internal/config"
	"github.com/jbutlerdev/pidux/daemon/internal/cron"
	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"github.com/jbutlerdev/pidux/daemon/internal/hosted"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
	"github.com/jbutlerdev/pidux/daemon/internal/namegen"
	"github.com/jbutlerdev/pidux/daemon/internal/tail"
)

// A real person's box has hundreds of sessions: pi writes every terminal session into
// ~/.pi/agent/sessions and the sweep adopts them as `history` rows, so the pane's first
// paint asked the daemon for three things *per session*. On a machine with 371 sessions
// that is over a thousand sequential requests per window before a single row appeared, and
// the panels sat empty long enough to look broken. The list routes below are the fix: the
// daemon already holds all of it, so it does the loop in-process and answers in one call.
//
// The shapes are the per-session routes' shapes plus session_id, because a pane that has
// to know which session a change belongs to cannot draw it any other way.
func TestBulkHydrateRoutes(t *testing.T) {
	newServer := func(t *testing.T) (*httptest.Server, *Server) {
		t.Helper()
		dir := t.TempDir()
		cfg := &config.Config{Token: "sekret", DBPath: filepath.Join(dir, "d.db"),
			SessionsDir: filepath.Join(dir, "sessions"), BindAddr: "127.0.0.1:0"}
		d, err := db.Open(cfg.DBPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { d.Close() })
		h := hub.New()
		tails := tail.NewManager(d, h)
		hm := hosted.NewManager(d, h, tails, cfg.SessionsDir, "")
		srv := New(cfg, d, h, tails, hm, namegen.New("", ""), cron.NewStore(d), nil)
		hs := httptest.NewServer(srv.Handler())
		t.Cleanup(hs.Close)
		return hs, srv
	}

	session := func(t *testing.T, srv *Server, id string) string {
		t.Helper()
		now := time.Now().UTC().Format(time.RFC3339)
		cwd := t.TempDir()
		if err := srv.db.UpsertSession(&db.Session{ID: id, Mode: "hosted", Cwd: cwd,
			Status: "idle", CreatedAt: now, LastActiveAt: now}); err != nil {
			t.Fatal(err)
		}
		return cwd
	}

	get := func(t *testing.T, hs *httptest.Server, path, token string) (int, map[string]any) {
		t.Helper()
		req, err := http.NewRequest("GET", hs.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var body map[string]any
		_ = json.NewDecoder(res.Body).Decode(&body)
		return res.StatusCode, body
	}

	listOf := func(body map[string]any, key string) []any {
		raw, ok := body[key]
		if !ok {
			t.Fatalf("%s: the reply has no %q field at all — %v", key, key, body)
		}
		list, ok := raw.([]any)
		if !ok {
			t.Fatalf("%s: %q is %T, want a list (an empty daemon must answer [], not nothing)", key, raw, raw)
		}
		return list
	}

	t.Run("changes from every session come in one call", func(t *testing.T) {
		hs, srv := newServer(t)
		cwdA := session(t, srv, "sess-a")
		cwdB := session(t, srv, "sess-b")
		session(t, srv, "sess-empty")
		content := "hello\n"
		if _, err := srv.changeStore().Propose("sess-a", filepath.Join(cwdA, "a.txt"), propReq("a.txt", "create", &content)); err != nil {
			t.Fatal(err)
		}
		if _, err := srv.changeStore().Propose("sess-b", filepath.Join(cwdB, "b.txt"), propReq("b.txt", "create", &content)); err != nil {
			t.Fatal(err)
		}

		code, body := get(t, hs, "/api/changes", "sekret")
		if code != http.StatusOK {
			t.Fatalf("status %d: %v", code, body)
		}
		got := map[string]string{}
		for _, raw := range listOf(body, "changes") {
			c := raw.(map[string]any)
			sid, _ := c["session_id"].(string)
			if sid == "" {
				t.Fatalf("a change arrived without a session_id — the pane cannot place it: %v", c)
			}
			got[sid], _ = c["path"].(string)
		}
		if got["sess-a"] != "a.txt" || got["sess-b"] != "b.txt" {
			t.Fatalf("want one change from each session, got %v", got)
		}
		if _, ok := got["sess-empty"]; ok {
			t.Fatalf("a session with nothing proposed must contribute nothing, got %v", got)
		}
	})

	t.Run("components from every session come in one call", func(t *testing.T) {
		hs, srv := newServer(t)
		session(t, srv, "sess-a")
		session(t, srv, "sess-b")
		if _, err := srv.comps.Set("sess-a", "card-a", "Goal", json.RawMessage(`{"type":"text","text":"a"}`)); err != nil {
			t.Fatal(err)
		}
		if _, err := srv.comps.Set("sess-b", "card-b", "Cron", json.RawMessage(`{"type":"text","text":"b"}`)); err != nil {
			t.Fatal(err)
		}

		code, body := get(t, hs, "/api/components", "sekret")
		if code != http.StatusOK {
			t.Fatalf("status %d: %v", code, body)
		}
		cards := listOf(body, "components")
		if len(cards) != 2 {
			t.Fatalf("want both cards, got %d: %v", len(cards), cards)
		}
		seen := map[string]string{}
		for _, raw := range cards {
			c := raw.(map[string]any)
			sid, _ := c["session_id"].(string)
			id, _ := c["id"].(string)
			if sid == "" {
				t.Fatalf("a card arrived without a session_id — nothing in the pane knows whose it is: %v", c)
			}
			seen[sid] = id
		}
		if seen["sess-a"] != "card-a" || seen["sess-b"] != "card-b" {
			t.Fatalf("cards are not attributed to their sessions: %v", seen)
		}
	})

	t.Run("an idle daemon answers empty lists, not null", func(t *testing.T) {
		hs, srv := newServer(t)
		session(t, srv, "sess-quiet")
		for _, path := range []string{"/api/changes", "/api/components", "/api/dialogs"} {
			code, body := get(t, hs, path, "sekret")
			if code != http.StatusOK {
				t.Fatalf("%s: status %d: %v", path, code, body)
			}
			key := path[len("/api/"):]
			if list := listOf(body, key); len(list) != 0 {
				t.Fatalf("%s: want an empty list, got %v", path, list)
			}
		}
	})

	t.Run("no token means no fleet", func(t *testing.T) {
		hs, _ := newServer(t)
		for _, path := range []string{"/api/changes", "/api/components", "/api/dialogs"} {
			code, _ := get(t, hs, path, "")
			if code != http.StatusUnauthorized {
				t.Fatalf("%s: an unauthenticated call got %d, want 401", path, code)
			}
		}
	})

	t.Run("a deleted session does not stop the union", func(t *testing.T) {
		hs, srv := newServer(t)
		cwd := session(t, srv, "sess-live")
		content := "x\n"
		if _, err := srv.changeStore().Propose("sess-live", filepath.Join(cwd, "live.txt"), propReq("live.txt", "create", &content)); err != nil {
			t.Fatal(err)
		}
		// A change row whose session is gone (a delete that raced, or an imported file)
		// must cost the pane nothing more than that one row.
		if err := srv.db.UpsertSession(&db.Session{ID: "sess-orphan", Mode: "hosted", Cwd: cwd,
			Status: "idle", CreatedAt: time.Now().UTC().Format(time.RFC3339)}); err != nil {
			t.Fatal(err)
		}
		if _, err := srv.comps.Set("sess-orphan", "card-x", "Ghost", json.RawMessage(`{"type":"text","text":"x"}`)); err != nil {
			t.Fatal(err)
		}
		if err := srv.db.DeleteSession("sess-orphan"); err != nil {
			t.Fatal(err)
		}
		code, body := get(t, hs, "/api/components", "sekret")
		if code != http.StatusOK {
			t.Fatalf("status %d: %v", code, body)
		}
		if len(listOf(body, "components")) > 1 {
			t.Fatalf("the ghost card is still being served: %v", body)
		}
	})
}

// propReq is the smallest proposal the daemon accepts for a new file: §4 has the daemon
// compute the hunks, so a test that wants a change on disk supplies content, not a diff.
func propReq(path, op string, content *string) changes.ProposeReq {
	return changes.ProposeReq{Path: path, Op: op, Content: content}
}
