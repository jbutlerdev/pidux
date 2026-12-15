package api

// protocol-v2 §1 gaps the lead closed after agent A2's named report: rename
// carried a sha256 nobody checked, `rg` had no 20 s bound, and the write
// `mkdir` option was untested. Written red first.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jbutlerdev/pidux/daemon/internal/fsx"
)

func gapWrite(t *testing.T, url string, dir, path, text, sha string, mkdir bool) (int, []byte) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"root": dir, "path": path, "text": text, "sha256": sha, "mkdir": mkdir})
	req, _ := http.NewRequest("POST", url+"/api/fs/write", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer sekret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := new(bytes.Buffer)
	buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.Bytes()
}

func gapRename(url string, body map[string]any) (int, []byte) {
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", url+"/api/fs/rename", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer sekret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil
	}
	defer resp.Body.Close()
	buf := new(bytes.Buffer)
	buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.Bytes()
}

func TestFSRenameHonoursItsSha256(t *testing.T) {
	dir := t.TempDir()
	hs, _ := newFSTestServer(t, []string{dir})

	if code, b := gapWrite(t, hs.URL, dir, "a.txt", "one", "", false); code != 200 {
		t.Fatalf("seed write: %d %s", code, b)
	}
	sha := hashBytes([]byte("one"))

	// Correct base → the rename happens.
	if code, b := gapRename(hs.URL, map[string]any{"root": dir, "from": "a.txt", "to": "b.txt", "sha256": sha}); code != 200 {
		t.Fatalf("rename with the right base: %d %s", code, b)
	}
	if _, err := os.Stat(filepath.Join(dir, "a.txt")); !os.IsNotExist(err) {
		t.Fatal("source still exists after rename")
	}
	if _, err := os.Stat(filepath.Join(dir, "b.txt")); err != nil {
		t.Fatalf("destination missing: %v", err)
	}

	// Stale base → 409 with the current hash, and NOTHING moved. Someone else
	// edited b.txt since the client's readdir; renaming underneath them is the
	// exact loss CAS exists to stop.
	if code, body := gapRename(hs.URL, map[string]any{"root": dir, "from": "b.txt", "to": "c.txt", "sha256": hashBytes([]byte("stale"))}); code != 409 {
		t.Fatalf("stale rename: want 409, got %d %s", code, body)
	} else if !strings.Contains(string(body), "conflict") || !strings.Contains(string(body), hashBytes([]byte("one"))) {
		t.Fatalf("stale rename must hand back the current sha like write does: %s", body)
	}
	if _, err := os.Stat(filepath.Join(dir, "b.txt")); err != nil {
		t.Fatal("a rejected rename moved the file")
	}
	if _, err := os.Stat(filepath.Join(dir, "c.txt")); !os.IsNotExist(err) {
		t.Fatal("a rejected rename created the destination")
	}

	// Overwriting an existing file is still refused (and the source survives).
	if code, b := gapWrite(t, hs.URL, dir, "d.txt", "d", "", false); code != 200 {
		t.Fatalf("seed d: %d %s", code, b)
	}
	if code, _ := gapRename(hs.URL, map[string]any{"root": dir, "from": "b.txt", "to": "d.txt", "sha256": sha}); code != 409 {
		t.Fatalf("rename onto an existing file: want 409, got %d", code)
	}
	if _, err := os.Stat(filepath.Join(dir, "b.txt")); err != nil {
		t.Fatal("a refused overwrite moved the source — that is silent data loss")
	}
}

// §1 caps a search at 20 s. Without a bound, one pathological rg (a huge
// tree, a glob that walks into /proc) pins a request goroutine and a child
// process for as long as the daemon lives.
func TestFSSearchIsBounded(t *testing.T) {
	requireRg(t)
	dir := t.TempDir()
	hs, _ := newFSTestServer(t, []string{dir})
	if err := os.WriteFile(filepath.Join(dir, "hay.go"), []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	old := fsx.SearchTimeout
	fsx.SearchTimeout = time.Nanosecond
	defer func() { fsx.SearchTimeout = old }()

	done := make(chan int, 1)
	go func() {
		u := hs.URL + "/api/fs/search?root=" + url.QueryEscape(dir) + "&query=needle"
		req, _ := http.NewRequest("GET", u, nil)
		req.Header.Set("Authorization", "Bearer sekret")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- 0
			return
		}
		resp.Body.Close()
		done <- resp.StatusCode
	}()
	select {
	case code := <-done:
		if code == 200 {
			t.Fatal("search returned results after its deadline expired")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("search never returned — the request goroutine is pinned by rg")
	}

	// And a normal search still works once the bound is realistic.
	fsx.SearchTimeout = old
	req, _ := http.NewRequest("GET", hs.URL+"/api/fs/search?root="+url.QueryEscape(dir)+"&query=needle", nil)
	req.Header.Set("Authorization", "Bearer sekret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("bounded search broke the happy path: %d", resp.StatusCode)
	}
}

// The write protocol's mkdir option must actually create parents — and must
// not create them when it is absent, or a typo in a path silently scatters
// files across the tree.
func TestFSWriteMkdirOption(t *testing.T) {
	dir := t.TempDir()
	hs, _ := newFSTestServer(t, []string{dir})

	if code, _ := gapWrite(t, hs.URL, dir, "sub/deep/new.txt", "hi", "", false); code == 200 {
		t.Fatal("write created parent directories without mkdir")
	}
	if code, b := gapWrite(t, hs.URL, dir, "sub/deep/new.txt", "hi", "", true); code != 200 {
		t.Fatalf("mkdir:true write failed: %d %s", code, b)
	}
	got, err := os.ReadFile(filepath.Join(dir, "sub", "deep", "new.txt"))
	if err != nil || string(got) != "hi" {
		t.Fatalf("nested write did not land: %q %v", got, err)
	}
}
