package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jbutlerdev/pidux/daemon/internal/config"
	"github.com/jbutlerdev/pidux/daemon/internal/cron"
	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"github.com/jbutlerdev/pidux/daemon/internal/hosted"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
	"github.com/jbutlerdev/pidux/daemon/internal/namegen"
	"github.com/jbutlerdev/pidux/daemon/internal/tail"
)

// newTestServer builds a real Server (server.go is frozen and untouched) over
// a throwaway sqlite db, so the protocol-v2 route wiring is exercised through
// the same mux the daemon serves.
func newTestServer(t *testing.T) (*httptest.Server, *hub.Hub) {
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
	return hs, h
}

func v2Do(t *testing.T, hs *httptest.Server, method, path, token string, body []byte) (int, []byte) {
	t.Helper()
	var r *http.Request
	var err error
	if body != nil {
		r, err = http.NewRequest(method, hs.URL+path, bytes.NewReader(body))
	} else {
		r, err = http.NewRequest(method, hs.URL+path, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := new(bytes.Buffer)
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.Bytes()
}

func TestLSPRoutesAuthAndEnsure(t *testing.T) {
	hs, _ := newTestServer(t)
	t.Cleanup(LSPPool().Close) // kill the pooled children this test started
	cwd := t.TempDir()
	body, _ := json.Marshal(map[string]any{
		"cmd": "/bin/sleep", "args": []string{"30"}, "cwd": cwd, "languages": []string{"typescript"},
	})

	if code, _ := v2Do(t, hs, "POST", "/api/lsp/ensure", "", body); code != http.StatusUnauthorized {
		t.Fatalf("ensure without a token: %d", code)
	}
	code, raw := v2Do(t, hs, "POST", "/api/lsp/ensure", "sekret", body)
	if code != http.StatusOK {
		t.Fatalf("ensure: %d %s", code, raw)
	}
	var got struct {
		LSPID     string   `json:"lsp_id"`
		Reused    bool     `json:"reused"`
		Languages []string `json:"languages"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("body %s: %v", raw, err)
	}
	if got.LSPID == "" || got.Reused || len(got.Languages) != 1 {
		t.Fatalf("ensure body wrong: %s", raw)
	}
	code, raw = v2Do(t, hs, "POST", "/api/lsp/ensure", "sekret", body)
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("body %s: %v", raw, err)
	}
	if code != 200 || !got.Reused {
		t.Fatalf("second ensure must reuse the live server: %d %s", code, raw)
	}

	// a body without cmd is a 400, and a missing cwd is 400 too
	if code, _ := v2Do(t, hs, "POST", "/api/lsp/ensure", "sekret", []byte(`{"cwd":"`+cwd+`"}`)); code != http.StatusBadRequest {
		t.Errorf("missing cmd must be 400, got %d", code)
	}
	if code, _ := v2Do(t, hs, "POST", "/api/lsp/ensure", "sekret", []byte(`{"cmd":"/bin/true","cwd":"`+filepath.Join(cwd, "nope")+`"}`)); code != http.StatusBadRequest {
		t.Errorf("missing cwd must be 400, got %d", code)
	}

	// the websocket route authenticates and multiplexes on the id
	wsURL := "ws" + strings.TrimPrefix(hs.URL, "http") + "/api/lsp/" + got.LSPID
	if c, _, err := websocket.DefaultDialer.Dial(wsURL, nil); err == nil {
		c.Close()
		t.Fatal("lsp websocket must require the token")
	}
	c, _, err := websocket.DefaultDialer.Dial(wsURL+"?token=sekret", nil)
	if err != nil {
		t.Fatalf("dial with token: %v", err)
	}
	defer c.Close()
	send := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}}
	if err := c.WriteJSON(send); err != nil {
		t.Fatal(err)
	}
	// /bin/sleep never answers; the point is the socket is up and the frame
	// was accepted. A 404 on the unknown id proves id routing works.
	if _, _, err := websocket.DefaultDialer.Dial(wsURL+"-nope?token=sekret", nil); err == nil {
		t.Error("unknown lsp_id must be refused")
	}
	_ = time.Now
}

func TestPresenceRouteSnapshotAndHooks(t *testing.T) {
	hs, h := newTestServer(t)
	code, _ := v2Do(t, hs, "GET", "/api/presence?session=s1", "", nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("presence without a token: %d", code)
	}
	code, raw := v2Do(t, hs, "GET", "/api/presence?session=s1", "sekret", nil)
	if code != http.StatusOK {
		t.Fatalf("presence: %d %s", code, raw)
	}
	var body struct {
		SessionID string `json:"session_id"`
		Actors    []any  `json:"actors"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("body %s: %v", raw, err)
	}
	if body.SessionID != "s1" {
		t.Errorf("snapshot must name the session: %s", raw)
	}
	if !strings.Contains(string(raw), `"actors":[]`) {
		t.Errorf("empty snapshot must be [], got %s", raw)
	}

	// registerPresenceRoutes installed the hub hooks: a presence frame typed
	// on a real /ws socket shows up in the snapshot.
	_, conn := wsDial(t, hs, "/ws?token=sekret")
	if err := conn.WriteJSON(map[string]any{"type": "presence", "session_id": "s2",
		"actor": map[string]any{"id": "c1", "name": "jacob", "kind": "human"}, "file": "a.ts"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		code, raw := v2Do(t, hs, "GET", "/api/presence?session=s2", "sekret", nil)
		if code != 200 {
			t.Fatalf("presence s2: %d %s", code, raw)
		}
		if strings.Contains(string(raw), `"jacob"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("presence frame on /ws never reached the manager: %s (clients=%d)",
				raw, h.ClientCount())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func wsDial(t *testing.T, hs *httptest.Server, path string) (*http.Response, *websocket.Conn) {
	t.Helper()
	c, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(hs.URL, "http")+path, nil)
	if err != nil {
		t.Fatalf("dial %s: %v", path, err)
	}
	t.Cleanup(func() { c.Close() })
	return resp, c
}
