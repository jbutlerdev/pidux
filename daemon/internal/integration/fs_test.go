package integration

// /api/fs/* — protocol-v2 §1. OWNER of the implementation: agent A.
// Until it lands, every test here fails with RED(agent A) — that is the
// expected state, not a harness bug.

import (
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const fsOwner = "agent A"

func urlQueryEscape(s string) string { return url.QueryEscape(s) }

func lookRg() (string, error) { return exec.LookPath("rg") }

// seedFile writes a file into dir and returns its contents + sha256.
func seedFile(t *testing.T, dir, rel, text string) (string, string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	must(t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(t, os.WriteFile(p, []byte(text), 0o644))
	return text, sha256Hex([]byte(text))
}

func readFileStr(t *testing.T, dir, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	if err != nil {
		if os.IsNotExist(err) {
			return ""
		}
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(b)
}

// TestFSStatReaddirRead: GET stat / readdir / read return the contract shapes
// (Entry, {"entries":[...]}, FileBody) with a root-relative path, "/"
// separators and the real sha256.
func TestFSStatReaddirRead(t *testing.T) {
	inst := newInstance(t, options{gitRepo: true})
	text, want := seedFile(t, inst.cwd, "src/a.ts", "export const a = 1\n")
	sid := "fs-read-" + randSuffix()
	inst.putSessionRow(t, sid, inst.cwd, "attached")

	st := inst.call(t, fsOwner, "GET /api/fs/stat", "GET",
		"/api/fs/stat?session="+sid+"&path=src/a.ts", nil, http.StatusOK)
	if st["path"] != "src/a.ts" || st["name"] != "a.ts" || st["type"] != "file" {
		t.Errorf("stat entry wrong: %v", st)
	}
	if st["sha256"] != want {
		t.Errorf("stat sha256 = %v, want %s", st["sha256"], want)
	}
	if st["size"] != float64(len(text)) {
		t.Errorf("stat size = %v, want %d", st["size"], len(text))
	}

	rd := inst.call(t, fsOwner, "GET /api/fs/read", "GET",
		"/api/fs/read?session="+sid+"&path=src/a.ts", nil, http.StatusOK)
	if rd["text"] != text || rd["sha256"] != want || rd["path"] != "src/a.ts" {
		t.Errorf("FileBody wrong: %v", rd)
	}

	dl := inst.call(t, fsOwner, "GET /api/fs/readdir", "GET",
		"/api/fs/readdir?session="+sid+"&path=src", nil, http.StatusOK)
	entries, _ := dl["entries"].([]any)
	if len(entries) == 0 {
		t.Fatalf("readdir returned no entries: %v", dl)
	}
	found := false
	for _, e := range entries {
		if m, _ := e.(map[string]any); m["name"] == "a.ts" {
			found = true
			if m["sha256"] != want {
				t.Errorf("readdir entry sha256 = %v, want %s", m["sha256"], want)
			}
		}
	}
	if !found {
		t.Errorf("readdir did not list src/a.ts: %v", dl)
	}
}

// TestFSWriteCASConflict: write is compare-and-swap. A stale sha256 on an
// existing file must 409 with the CURRENT sha (and mtime) in the body, and
// must not touch the bytes on disk. Correct sha → 200 + new sha. Re-writing
// byte-identical content without a sha is an idempotent save.
func TestFSWriteCASConflict(t *testing.T) {
	inst := newInstance(t, options{fsRootOwnCwd: true})
	sid := "fs-cas-" + randSuffix()
	inst.putSessionRow(t, sid, inst.cwd, "attached")

	onDisk, current := seedFile(t, inst.cwd, "notes.txt", "original\n")

	// 1. create (no sha) — succeeds.
	created := inst.call(t, fsOwner, "POST /api/fs/write (create)", "POST", "/api/fs/write",
		map[string]any{"root": inst.cwd, "path": "fresh.txt", "text": "brand new\n"}, http.StatusOK)
	if created["ok"] != true {
		t.Fatalf("create write not ok: %v", created)
	}
	if readFileStr(t, inst.cwd, "fresh.txt") != "brand new\n" {
		t.Errorf("create did not land on disk")
	}
	// A create that presents no sha must still report the resulting sha256.
	if created["sha256"] != sha256Hex([]byte("brand new\n")) {
		t.Errorf("create response sha256 = %v, want %s", created["sha256"], sha256Hex([]byte("brand new\n")))
	}

	// 2. stale sha → 409 {"error":"conflict","sha256":<current>,"mtime":...}
	//    and the file is untouched.
	code, body, raw := inst.callRaw(t, fsOwner, "POST /api/fs/write (CAS)", "POST", "/api/fs/write",
		map[string]any{"root": inst.cwd, "path": "notes.txt", "text": "clobbered\n",
			"sha256": strings.Repeat("0", 64)})
	if code != http.StatusConflict {
		t.Fatalf("stale write → %d %s, want 409", code, truncate(raw))
	}
	if body["sha256"] != current {
		t.Errorf("409 body sha256 = %v, want the current sha %s (body %s)", body["sha256"], current, truncate(raw))
	}
	if body["mtime"] == nil || body["mtime"] == "" {
		t.Errorf("409 body must carry the current mtime: %s", truncate(raw))
	}
	if readFileStr(t, inst.cwd, "notes.txt") != onDisk {
		t.Errorf("rejected write modified the file on disk")
	}

	// 3. missing sha on an existing file → also 409 + current sha.
	code, body, raw = inst.callRaw(t, fsOwner, "POST /api/fs/write (no sha)", "POST", "/api/fs/write",
		map[string]any{"root": inst.cwd, "path": "notes.txt", "text": "another\n"})
	if code != http.StatusConflict {
		t.Fatalf("write without sha on existing file → %d %s, want 409", code, truncate(raw))
	}
	if body["sha256"] != current {
		t.Errorf("409 (missing sha) body sha256 = %v, want %s", body["sha256"], current)
	}

	// 4. correct sha → 200, bytes replaced, response carries the new sha.
	newText := "updated by the ide\n"
	ok := inst.call(t, fsOwner, "POST /api/fs/write (cas ok)", "POST", "/api/fs/write",
		map[string]any{"root": inst.cwd, "path": "notes.txt", "text": newText, "sha256": current},
		http.StatusOK)
	if ok["ok"] != true || ok["sha256"] != sha256Hex([]byte(newText)) {
		t.Errorf("write response wrong: %v", ok)
	}
	if got := readFileStr(t, inst.cwd, "notes.txt"); got != newText {
		t.Errorf("file after CAS write = %q, want %q", got, newText)
	}
	// Atomicity, as far as a black box can check it: no temp files left over.
	ents, err := os.ReadDir(inst.cwd)
	must(t, err)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".") || strings.Contains(e.Name(), ".tmp") {
			t.Errorf("leftover temp/dot file after atomic write: %s", e.Name())
		}
	}

	// 5. byte-identical re-save without a sha is idempotent (200).
	same := inst.call(t, fsOwner, "POST /api/fs/write (idempotent)", "POST", "/api/fs/write",
		map[string]any{"root": inst.cwd, "path": "notes.txt", "text": newText}, http.StatusOK)
	if same["ok"] != true {
		t.Errorf("identical re-write should succeed: %v", same)
	}
}

// TestFSWriteGuards: path rules from resolveEditPath — no traversal, no
// dotfiles, no absolute paths; mkdir:true creates parents; rename/mkdir/rm.
func TestFSWriteGuards(t *testing.T) {
	inst := newInstance(t, options{fsRootOwnCwd: true})
	root := inst.cwd
	const surf = "POST /api/fs/write"

	for _, bad := range []string{"../escape.txt", "src/../../escape.txt", "/etc/passwd", "~/.pi/x", ".env", "sub/.hidden/x"} {
		code, _, raw := inst.callRaw(t, fsOwner, surf, "POST", "/api/fs/write",
			map[string]any{"root": root, "path": bad, "text": "nope\n"})
		if code != http.StatusBadRequest {
			t.Errorf("write %q → %d %s, want 400", bad, code, truncate(raw))
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(root), "escape.txt")); err == nil {
			t.Errorf("write %q escaped the root!", bad)
		}
	}

	// mkdir:true creates the parents.
	inst.call(t, fsOwner, surf+" (mkdir)", "POST", "/api/fs/write",
		map[string]any{"root": root, "path": "deep/nest/file.txt", "text": "x\n", "mkdir": true},
		http.StatusOK)
	if readFileStr(t, root, "deep/nest/file.txt") != "x\n" {
		t.Errorf("mkdir:true write did not land")
	}

	// POST /api/fs/mkdir, /rename, /rm.
	inst.call(t, fsOwner, "POST /api/fs/mkdir", "POST", "/api/fs/mkdir",
		map[string]any{"root": root, "path": "made/dir"}, http.StatusOK)
	if st, err := os.Stat(filepath.Join(root, "made/dir")); err != nil || !st.IsDir() {
		t.Errorf("mkdir did not create made/dir: %v", err)
	}
	mv := readFileStr(t, root, "deep/nest/file.txt")
	inst.call(t, fsOwner, "POST /api/fs/rename", "POST", "/api/fs/rename",
		map[string]any{"root": root, "from": "deep/nest/file.txt", "to": "deep/nest/renamed.txt",
			"sha256": sha256Hex([]byte(mv))}, http.StatusOK)
	if readFileStr(t, root, "deep/nest/renamed.txt") != mv || readFileStr(t, root, "deep/nest/file.txt") != "" {
		t.Errorf("rename did not move the file")
	}
	inst.call(t, fsOwner, "POST /api/fs/rm", "POST", "/api/fs/rm",
		map[string]any{"root": root, "path": "deep/nest/renamed.txt"}, http.StatusOK)
	if readFileStr(t, root, "deep/nest/renamed.txt") != "" {
		t.Errorf("rm did not remove the file")
	}
}

// TestFSSearchAndFind: search shells out to rg --json (1-based line, 0-based
// UTF-16 column) and find is `rg --files --glob`.
func TestFSSearchAndFind(t *testing.T) {
	if _, err := lookRg(); err != nil {
		t.Skip("rg not installed — /api/fs/search is rg-backed by contract")
	}
	inst := newInstance(t, options{})
	seedFile(t, inst.cwd, "src/needle.ts", "line one\nconst needle = 42;\nline three\n")
	seedFile(t, inst.cwd, "src/other.ts", "nothing here\n")
	sid := "fs-search-" + randSuffix()
	inst.putSessionRow(t, sid, inst.cwd, "attached")

	res := inst.call(t, fsOwner, "GET /api/fs/search", "GET",
		"/api/fs/search?session="+sid+"&query=needle&max=50", nil, http.StatusOK)
	hits, _ := res["result"].([]any)
	if len(hits) == 0 {
		t.Fatalf("search found nothing: %v", res)
	}
	var hit map[string]any
	for _, h := range hits {
		m, _ := h.(map[string]any)
		if m["path"] == "src/needle.ts" {
			hit = m
		}
	}
	if hit == nil {
		t.Fatalf("search did not report src/needle.ts: %v", res)
	}
	if hit["line"] != float64(2) {
		t.Errorf("hit.line = %v, want 2 (1-based)", hit["line"])
	}
	// §1: column is 0-based UTF-16 units — the position of the match, which is
	// what the IDE hands straight to a vscode Range. In "const needle = 42;"
	// the match starts at index 6; asserting 7 here would be the 1-based
	// reading and would make every search result click one character right.
	if hit["column"] != float64(6) {
		t.Errorf("hit.column = %v, want 6 (0-based UTF-16 units, 'const needle = 42;')", hit["column"])
	}
	if !strings.Contains(hit["text"].(string), "needle") {
		t.Errorf("hit.text = %v, want the matched line", hit["text"])
	}
	if _, ok := res["limitReached"]; !ok {
		t.Errorf("search response must carry limitReached: %v", res)
	}

	// fixed-strings by default: a regex-looking query must match literally.
	seedFile(t, inst.cwd, "src/regex.ts", "a.b literal dot\n")
	lit := inst.call(t, fsOwner, "GET /api/fs/search (fixed)", "GET",
		"/api/fs/search?session="+sid+"&query=a%2Eb&max=50", nil, http.StatusOK)
	if lh, _ := lit["result"].([]any); len(lh) == 0 {
		t.Errorf("fixed-string search missed the literal 'a.b'")
	}

	found := inst.call(t, fsOwner, "GET /api/fs/find", "GET",
		"/api/fs/find?session="+sid+"&query=*.ts&max=50", nil, http.StatusOK)
	paths, _ := found["paths"].([]any)
	var names []string
	for _, p := range paths {
		names = append(names, p.(string))
	}
	if !containsStr(names, "src/needle.ts") {
		t.Errorf("find did not list src/needle.ts: %v", names)
	}
}

// TestFSWatchDelivery: GET /api/fs/watch (WS) delivers debounced root-relative
// fs_event frames for creates and writes, and the frame shape is
// {"type":"fs_event","root":...,"events":[{op,path}]}.
func TestFSWatchDelivery(t *testing.T) {
	inst := newInstance(t, options{fsRootOwnCwd: true})
	seedFile(t, inst.cwd, "seed.txt", "hello\n")
	w := inst.hubClientOrRed(t, fsOwner, "GET /api/fs/watch", "/api/fs/watch?root="+urlQueryEscape(inst.cwd))

	// The fsnotify watcher attaches asynchronously and is debounced 50 ms per
	// path, so one write can legitimately be missed while it is coming up.
	// Re-touch the path until the frame arrives, then assert the frame SHAPE —
	// shape is the contract, sub-second timing is not.
	expect := func(path string, touch func()) frame {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for {
			touch()
			if f := w.peek(func(f frame) bool { return hasEvent(f, path) }); f != nil {
				return f
			}
			if time.Now().After(deadline) {
				t.Fatalf("no fs_event for %s within 20s", path)
			}
			time.Sleep(300 * time.Millisecond)
		}
	}

	created := expect("watched.txt", func() {
		_ = os.WriteFile(filepath.Join(inst.cwd, "watched.txt"), []byte("created\n"), 0o644)
	})
	assertFsEventFrame(t, created, inst.cwd)

	expect("seed.txt", func() {
		_ = os.WriteFile(filepath.Join(inst.cwd, "seed.txt"), []byte("changed\n"), 0o644)
	})
	expect("watched.txt", func() { _ = os.Remove(filepath.Join(inst.cwd, "watched.txt")) })
}

// hasEventStr is unused-avoidance for future cases.
func assertFsEventFrame(t *testing.T, f frame, root string) {
	t.Helper()
	if f["type"] != "fs_event" {
		t.Fatalf("watch frame type = %v, want fs_event", f["type"])
	}
	if f["root"] != root {
		t.Errorf("watch frame root = %v, want %s", f["root"], root)
	}
	evs, ok := f["events"].([]any)
	if !ok || len(evs) == 0 {
		t.Fatalf("watch frame must carry a non-empty events array: %v", f)
	}
	for _, e := range evs {
		m, _ := e.(map[string]any)
		op, _ := m["op"].(string)
		switch op {
		case "create", "write", "remove", "rename":
		default:
			t.Errorf("bad op %q (contract: create|write|remove|rename) in %v", op, m)
		}
		p, _ := m["path"].(string)
		if strings.HasPrefix(p, "/") || strings.Contains(p, "..") || strings.HasPrefix(p, filepath.Base(root)) {
			t.Errorf("watch event path %q is not root-relative", p)
		}
	}
}

func hasEvent(f frame, path string) bool {
	if f["type"] != "fs_event" {
		return false
	}
	evs, _ := f["events"].([]any)
	for _, e := range evs {
		if m, _ := e.(map[string]any); m["path"] == path {
			return true
		}
	}
	return false
}

func containsStr(hay []string, needle string) bool {
	for _, s := range hay {
		if s == needle {
			return true
		}
	}
	return false
}
