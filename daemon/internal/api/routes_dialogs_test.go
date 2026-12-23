package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jbutlerdev/pidux/daemon/internal/config"
	"github.com/jbutlerdev/pidux/daemon/internal/cron"
	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"github.com/jbutlerdev/pidux/daemon/internal/hosted"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
	"github.com/jbutlerdev/pidux/daemon/internal/namegen"
	"github.com/jbutlerdev/pidux/daemon/internal/tail"
)

// What a session is blocked on has to be reachable over REST, not only as a
// `session_ui` frame: a frame reaches whoever is connected at that instant, and the
// pane's whole promise is that a window which missed it can still show the question.
// The child here is a shell script rather than fakepi on purpose — the point is the
// chain real child → readLoop → record → route, and a scripted agent that only prints
// one line makes that chain the thing under test, with no RPC protocol to agree on.
func TestSessionDialogsRoute(t *testing.T) {
	const askLine = `{"type":"extension_ui_request","id":"dlg-colour","method":"select",` +
		`"title":"Which colour?","options":["red","blue"]}`

	newServer := func(t *testing.T, piBin string) (*httptest.Server, *Server) {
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
		hm := hosted.NewManager(d, h, tails, cfg.SessionsDir, piBin)
		srv := New(cfg, d, h, tails, hm, namegen.New("", ""), cron.NewStore(d), nil)
		hs := httptest.NewServer(srv.Handler())
		t.Cleanup(hs.Close)
		return hs, srv
	}
	session := func(t *testing.T, srv *Server, id string) {
		t.Helper()
		now := time.Now().UTC().Format(time.RFC3339)
		if err := srv.db.UpsertSession(&db.Session{ID: id, Mode: "hosted", Cwd: t.TempDir(),
			Status: "running", CreatedAt: now, LastActiveAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	get := func(t *testing.T, hs *httptest.Server, path, token string) (int, string) {
		t.Helper()
		req, err := http.NewRequest("GET", hs.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	waitForDialog := func(t *testing.T, hs *httptest.Server, id string) string {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			code, body := get(t, hs, "/api/sessions/"+id+"/dialogs", "sekret")
			if code == 200 && strings.Contains(body, "dlg-") {
				return body
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("the child printed its dialog request and the daemon still has no record of it")
		return ""
	}

	t.Run("an unknown session is a 404, not an empty list", func(t *testing.T) {
		hs, _ := newServer(t, "")
		code, body := get(t, hs, "/api/sessions/nope/dialogs", "sekret")
		if code != 404 {
			t.Fatalf("code = %d body = %s; a typo'd id must not look like 'nothing is waiting'", code, body)
		}
	})

	t.Run("the route needs the token", func(t *testing.T) {
		hs, srv := newServer(t, "")
		session(t, srv, "s1")
		if code, _ := get(t, hs, "/api/sessions/s1/dialogs", ""); code != 401 {
			t.Fatalf("code = %d; what a session is waiting on is not public", code)
		}
	})

	t.Run("nothing pending is an empty list, not null", func(t *testing.T) {
		hs, srv := newServer(t, "")
		session(t, srv, "s1")
		code, body := get(t, hs, "/api/sessions/s1/dialogs", "sekret")
		if code != 200 {
			t.Fatalf("code = %d body = %s", code, body)
		}
		var got struct {
			Dialogs []json.RawMessage `json:"dialogs"`
		}
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatal(err)
		}
		if got.Dialogs == nil {
			t.Fatalf("body = %s; a client folding these rows must not have to handle two kinds of nothing", body)
		}
		if len(got.Dialogs) != 0 {
			t.Fatalf("dialogs = %v, want none", got.Dialogs)
		}
	})

	t.Run("what the child asked comes back whole", func(t *testing.T) {
		dir := t.TempDir()
		// Prints the request, then stays alive: a dialog whose child has exited is not
		// pending, so a script that ended would test the empty case by accident.
		script := filepath.Join(dir, "askpi")
		if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s\\n' '"+askLine+"'\nsleep 5\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		hs, srv := newServer(t, script)
		id, err := srv.hosted.Start(t.TempDir(), "asking", "", "", "", "default", "")
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() { _ = srv.hosted.Stop(id) }) // do not leave the asker behind
		body := waitForDialog(t, hs, id)
		// The pane renders title/method/options straight from this record, and the id in
		// it is what the answer has to echo — rewriting the shape here would only invent a
		// place for the two ends to disagree.
		for _, want := range []string{"dlg-colour", "Which colour?", `"options":["red","blue"]`, "select"} {
			if !strings.Contains(body, want) {
				t.Fatalf("body = %s; the pane needs %q", body, want)
			}
		}
	})
}
