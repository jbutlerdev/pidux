package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jbutlerdev/pidux/daemon/internal/config"
	"github.com/jbutlerdev/pidux/daemon/internal/cron"
	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"github.com/jbutlerdev/pidux/daemon/internal/fsx"
	"github.com/jbutlerdev/pidux/daemon/internal/hosted"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
	"github.com/jbutlerdev/pidux/daemon/internal/namegen"
	"github.com/jbutlerdev/pidux/daemon/internal/tail"
)

// ---------- Test helpers ----------

func newFSTestServer(t *testing.T, fsRoots []string) (*httptest.Server, *Server) {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{
		Token:       "sekret",
		DBPath:      filepath.Join(dir, "d.db"),
		SessionsDir: filepath.Join(dir, "sessions"),
		BindAddr:    "127.0.0.1:0",
		FSRoots:     fsRoots,
	}
	return newFSTestServerWithCfg(t, cfg)
}

// Split out of newFSTestServer so a test can hand the server a config that came
// out of config.Load() rather than a literal — the only way to prove an
// environment-supplied fs_roots entry actually reaches the authorization check
// instead of just landing in the struct.
func newFSTestServerWithCfg(t *testing.T, cfg *config.Config) (*httptest.Server, *Server) {
	t.Helper()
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

func fsDo(t *testing.T, hs *httptest.Server, method, path string, body []byte) (int, []byte) {
	t.Helper()
	var r *http.Request
	if body != nil {
		r, _ = http.NewRequest(method, hs.URL+path, bytes.NewReader(body))
	} else {
		r, _ = http.NewRequest(method, hs.URL+path, nil)
	}
	r.Header.Set("Authorization", "Bearer sekret")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := new(bytes.Buffer)
	buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.Bytes()
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// ---------- Root authorization tests ----------

// requireRg skips the rg-backed routes where ripgrep is not installed. The
// daemon's own answer in that case — 500 "executable file not found" — is
// correct behaviour under contract §1, not a test failure, so a dev box
// without rg must not see red.
func requireRg(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("ripgrep not installed — /api/fs/search and /find shell out to it")
	}
}

func TestFSRootAuth(t *testing.T) {
	allowed := t.TempDir()
	notAllowed := t.TempDir()
	evil := filepath.Join(notAllowed, "evil")
	os.MkdirAll(evil, 0o755)
	// Simulate the /tmp/evi vs /tmp/evil prefix attack
	prefixBase := t.TempDir()
	shortDir := filepath.Join(prefixBase, "evi")
	longDir := filepath.Join(prefixBase, "evil")
	os.MkdirAll(shortDir, 0o755)
	os.MkdirAll(longDir, 0o755)

	tests := []struct {
		name     string
		fsRoots  []string
		root     string
		session  string
		wantCode int
	}{
		{"empty roots = deny", nil, allowed, "", http.StatusForbidden},
		{"allowed root", []string{allowed}, allowed, "", http.StatusOK},
		{"unauthorized root", []string{allowed}, evil, "", http.StatusForbidden},
		{"prefix attack: evi allowlisted evil must fail", []string{shortDir}, longDir, "", http.StatusForbidden},
		{"nonexistent session", nil, "", "deadbeef", http.StatusNotFound},
		{"no root no session", nil, "", "", http.StatusForbidden},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hs, _ := newFSTestServer(t, tc.fsRoots)
			path := "/api/fs/stat?path=."
			if tc.root != "" {
				path += "&root=" + tc.root
			}
			if tc.session != "" {
				path += "&session=" + tc.session
			}
			code, _ := fsDo(t, hs, "GET", path, nil)
			if code != tc.wantCode {
				t.Fatalf("got %d want %d (path=%s)", code, tc.wantCode, path)
			}
		})
	}
}

func TestFSRootSession(t *testing.T) {
	hs, srv := newFSTestServer(t, nil)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("world"), 0o644)
	sess := &db.Session{ID: "abc123", Mode: "hosted", Cwd: dir, Status: "idle"}
	if err := srv.db.UpsertSession(sess); err != nil {
		t.Fatal(err)
	}
	code, body := fsDo(t, hs, "GET", "/api/fs/stat?session=abc123&path=hello.txt", nil)
	if code != 200 {
		t.Fatalf("session stat: %d %s", code, body)
	}
	var e fsx.Entry
	json.Unmarshal(body, &e)
	if e.Name != "hello.txt" || e.Type != "file" {
		t.Fatalf("bad entry: %+v", e)
	}
}

func TestFSSessionSymlinkEscape(t *testing.T) {
	hs, srv := newFSTestServer(t, nil)
	dir := t.TempDir()
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0o644)
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(dir, "link")); err != nil {
		t.Skip("symlinks unavailable")
	}
	sess := &db.Session{ID: "symlink1", Mode: "hosted", Cwd: dir, Status: "idle"}
	srv.db.UpsertSession(sess)

	code, body := fsDo(t, hs, "GET", "/api/fs/read?session=symlink1&path=link", nil)
	if code != 400 {
		t.Fatalf("symlink escape: want 400, got %d %s", code, body)
	}
}

func TestFSSessionTraversal(t *testing.T) {
	hs, srv := newFSTestServer(t, nil)
	dir := t.TempDir()
	sess := &db.Session{ID: "trav1", Mode: "hosted", Cwd: dir, Status: "idle"}
	srv.db.UpsertSession(sess)
	code, _ := fsDo(t, hs, "GET", "/api/fs/stat?session=trav1&path=../../etc/passwd", nil)
	if code != 400 {
		t.Fatalf("traversal: want 400, got %d", code)
	}
}

// ---------- CAS write tests ----------

func TestFSWriteCAS(t *testing.T) {
	root := t.TempDir()
	hs, _ := newFSTestServer(t, []string{root})

	os.WriteFile(filepath.Join(root, "a.txt"), []byte("v1"), 0o644)

	// Stale sha → 409
	body := mustJSON(t, fsx.WriteReq{Root: root, Path: "a.txt", Text: "v2", Sha256: "deadbeef"})
	code, resp := fsDo(t, hs, "POST", "/api/fs/write", body)
	if code != 409 {
		t.Fatalf("stale: want 409, got %d %s", code, resp)
	}
	var conflict struct {
		Error  string `json:"error"`
		Sha256 string `json:"sha256"`
		Mtime  string `json:"mtime"`
	}
	json.Unmarshal(resp, &conflict)
	if conflict.Error != "conflict" || conflict.Sha256 == "" || conflict.Mtime == "" {
		t.Fatalf("bad conflict body: %s", resp)
	}

	// Correct sha → 200
	b, _ := os.ReadFile(filepath.Join(root, "a.txt"))
	correctSha := sha256Hex(b)
	body = mustJSON(t, fsx.WriteReq{Root: root, Path: "a.txt", Text: "v2", Sha256: correctSha})
	code, resp = fsDo(t, hs, "POST", "/api/fs/write", body)
	if code != 200 {
		t.Fatalf("valid write: want 200, got %d %s", code, resp)
	}
	var ok struct {
		OK     bool   `json:"ok"`
		Sha256 string `json:"sha256"`
	}
	json.Unmarshal(resp, &ok)
	if !ok.OK || ok.Sha256 == "" {
		t.Fatalf("bad success body: %s", resp)
	}

	// Create without sha → 200
	body = mustJSON(t, fsx.WriteReq{Root: root, Path: "new.txt", Text: "hello"})
	code, resp = fsDo(t, hs, "POST", "/api/fs/write", body)
	if code != 200 {
		t.Fatalf("create: want 200, got %d %s", code, resp)
	}
}

func TestFSWriteIdempotent(t *testing.T) {
	root := t.TempDir()
	hs, _ := newFSTestServer(t, []string{root})
	os.WriteFile(filepath.Join(root, "same.txt"), []byte("x"), 0o644)
	// Re-writing identical content without sha → success (protocol spec)
	body := mustJSON(t, fsx.WriteReq{Root: root, Path: "same.txt", Text: "x"})
	code, resp := fsDo(t, hs, "POST", "/api/fs/write", body)
	if code != 200 {
		t.Fatalf("idempotent: want 200, got %d %s", code, resp)
	}
}

// ---------- readdir Entry shape ----------

func TestFSReaddir(t *testing.T) {
	root := t.TempDir()
	hs, _ := newFSTestServer(t, []string{root})
	os.MkdirAll(filepath.Join(root, "subdir"), 0o755)
	os.WriteFile(filepath.Join(root, "file.txt"), []byte("hi"), 0o644)
	os.WriteFile(filepath.Join(root, ".hidden"), []byte("h"), 0o644)

	code, resp := fsDo(t, hs, "GET", "/api/fs/readdir?root="+root+"&path=.", nil)
	if code != 200 {
		t.Fatalf("readdir: %d %s", code, resp)
	}
	var result struct {
		Entries []fsx.Entry `json:"entries"`
	}
	json.Unmarshal(resp, &result)
	if len(result.Entries) != 2 {
		t.Fatalf("expected 2 entries, got %d: %+v", len(result.Entries), result.Entries)
	}
	if result.Entries[0].Type != "dir" {
		t.Fatal("dirs should sort first")
	}
	if result.Entries[0].Name != "subdir" {
		t.Fatalf("first entry: %+v", result.Entries[0])
	}
	if result.Entries[1].Name != "file.txt" || result.Entries[1].Type != "file" {
		t.Fatalf("second entry: %+v", result.Entries[1])
	}
	if result.Entries[1].Mtime == "" {
		t.Fatal("mtime empty")
	}

	// includeHidden=true
	code, resp = fsDo(t, hs, "GET", "/api/fs/readdir?root="+root+"&path=.&includeHidden=true", nil)
	json.Unmarshal(resp, &result)
	if len(result.Entries) != 3 {
		t.Fatalf("includeHidden: expected 3, got %d", len(result.Entries))
	}
}

// ---------- search with real rg ----------

func TestFSSearch(t *testing.T) {
	requireRg(t)
	root := t.TempDir()
	hs, _ := newFSTestServer(t, []string{root})
	os.WriteFile(filepath.Join(root, "code.ts"), []byte("line1\nhello world foo\nline3\nhello again\n"), 0o644)

	code, resp := fsDo(t, hs, "GET", "/api/fs/search?root="+root+"&query=hello", nil)
	if code != 200 {
		t.Fatalf("search: %d %s", code, resp)
	}
	var result fsx.SearchRes
	json.Unmarshal(resp, &result)
	if len(result.Result) != 2 {
		t.Fatalf("expected 2 hits, got %d: %+v", len(result.Result), result.Result)
	}
	h := result.Result[0]
	if h.Path != "code.ts" {
		t.Fatalf("path: %s", h.Path)
	}
	if h.Line != 2 {
		t.Fatalf("line: want 2 got %d", h.Line)
	}
	if h.Column != 0 {
		t.Fatalf("column: want 0 got %d", h.Column)
	}
	h2 := result.Result[1]
	if h2.Line != 4 {
		t.Fatalf("line2: want 4 got %d", h2.Line)
	}
}

func TestFSSearchColumnUTF16(t *testing.T) {
	requireRg(t)
	root := t.TempDir()
	hs, _ := newFSTestServer(t, []string{root})
	// "😀" is 2 UTF-16 code units; "needle" starts after "prefix 😀"
	content := "prefix \U0001F600needle suffix\n"
	os.WriteFile(filepath.Join(root, "emoji.txt"), []byte(content), 0o644)

	code, resp := fsDo(t, hs, "GET", "/api/fs/search?root="+root+"&query=needle", nil)
	if code != 200 {
		t.Fatalf("search utf16: %d %s", code, resp)
	}
	var result fsx.SearchRes
	json.Unmarshal(resp, &result)
	if len(result.Result) != 1 {
		t.Fatalf("want 1 hit, got %d", len(result.Result))
	}
	// "prefix " = 7 UTF-16 units, "😀" = 2, so column = 9
	if result.Result[0].Column != 9 {
		t.Fatalf("column: want 9, got %d", result.Result[0].Column)
	}
}

// ---------- find ----------

func TestFSFind(t *testing.T) {
	requireRg(t)
	root := t.TempDir()
	hs, _ := newFSTestServer(t, []string{root})
	os.MkdirAll(filepath.Join(root, "src"), 0o755)
	os.WriteFile(filepath.Join(root, "src", "main.go"), []byte("package main"), 0o644)
	os.WriteFile(filepath.Join(root, "src", "util.go"), []byte("package src"), 0o644)
	os.WriteFile(filepath.Join(root, "readme.md"), []byte("hello"), 0o644)

	code, resp := fsDo(t, hs, "GET", "/api/fs/find?root="+root+"&query=*.go", nil)
	if code != 200 {
		t.Fatalf("find: %d %s", code, resp)
	}
	var result fsx.FindRes
	json.Unmarshal(resp, &result)
	if len(result.Paths) != 2 {
		t.Fatalf("expected 2 go files, got %d: %v", len(result.Paths), result.Paths)
	}
}

// ---------- watch (real websocket) ----------

func TestFSWatch(t *testing.T) {
	root := t.TempDir()
	hs, _ := newFSTestServer(t, []string{root})

	wsURL := "ws" + hs.URL[4:] + "/api/fs/watch?root=" + root + "&token=sekret"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	go func() {
		time.Sleep(200 * time.Millisecond)
		os.WriteFile(filepath.Join(root, "newfile.txt"), []byte("content"), 0o644)
	}()

	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for i := 0; i < 20; i++ {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		var frame fsx.WatchFrame
		if json.Unmarshal(msg, &frame) != nil {
			continue
		}
		if frame.Type != "fs_event" {
			continue
		}
		for _, ev := range frame.Events {
			if ev.Path == "newfile.txt" {
				return // success
			}
		}
	}
	t.Fatal("never received fs_event for newfile.txt")
}

// ---------- mkdir / rm / rename ----------

func TestFSMkdirRmRename(t *testing.T) {
	root := t.TempDir()
	hs, _ := newFSTestServer(t, []string{root})

	code, resp := fsDo(t, hs, "POST", "/api/fs/mkdir", mustJSON(t, map[string]string{"root": root, "path": "newdir"}))
	if code != 200 {
		t.Fatalf("mkdir: %d %s", code, resp)
	}
	if _, err := os.Stat(filepath.Join(root, "newdir")); err != nil {
		t.Fatal("dir not created")
	}

	os.WriteFile(filepath.Join(root, "old.txt"), []byte("x"), 0o644)
	// A file move carries the source hash (§1 CAS); the dir rename above
	// legitimately does not.
	code, resp = fsDo(t, hs, "POST", "/api/fs/rename", mustJSON(t, map[string]string{"root": root, "from": "old.txt", "to": "new.txt", "sha256": sha256Hex([]byte("x"))}))
	if code != 200 {
		t.Fatalf("rename: %d %s", code, resp)
	}
	if _, err := os.Stat(filepath.Join(root, "new.txt")); err != nil {
		t.Fatal("rename failed")
	}

	code, resp = fsDo(t, hs, "POST", "/api/fs/rm", mustJSON(t, map[string]any{"root": root, "path": "new.txt"}))
	if code != 200 {
		t.Fatalf("rm: %d %s", code, resp)
	}
	if _, err := os.Stat(filepath.Join(root, "new.txt")); !os.IsNotExist(err) {
		t.Fatal("rm failed")
	}
}
