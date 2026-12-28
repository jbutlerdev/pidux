package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/jbutlerdev/pidux/daemon/internal/config"
)

// The onboarding hole this closes: fs_roots was the only setting with no PIDUX_*
// override, so a daemon spawned from the environment — a systemd drop-in, a CI
// job, `PIDUX_TOKEN=… piduxd` in a shell — answered /api/health, logged the IDE
// in, listed sessions, and refused every single /api/fs/* read with 403. Nothing
// in the window said "configure me"; the Explorer just carried a `!`.
//
// These run through config.Load() rather than a config.Config literal, because
// the bug was never in resolveRoot — it was in where the list came from. A test
// that hand-builds the struct cannot fail.
func loadFSCfg(t *testing.T, configJSON, fsRootsEnv string) *config.Config {
	t.Helper()
	home := t.TempDir()
	xdg := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("PIDUX_FS_ROOTS", "")
	if configJSON != "" {
		dir := filepath.Join(xdg, "pidux")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(configJSON), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if fsRootsEnv != "" {
		t.Setenv("PIDUX_FS_ROOTS", fsRootsEnv)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	// The generated token is not what these assert on (and must never reach a
	// log line), and the db/sessions paths must not land under another test.
	cfg.Token = "sekret"
	cfg.DBPath = filepath.Join(t.TempDir(), "d.db")
	cfg.SessionsDir = filepath.Join(t.TempDir(), "sessions")
	return cfg
}

// A read that answered 403 before the env override existed, answered by the
// environment alone — no config.json anywhere.
func TestEnvOnlyFSRootsAuthorizeARead(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	sep := string(filepath.ListSeparator)

	// First: with nothing configured the same request is the 403 onboarding
	// mistook for a broken IDE. Two guards keep this shut, and this half only goes
	// red if both are removed — the empty allow-list below does the refusing, the
	// `no filesystem roots configured` branch above it only picks the message
	// (measured: drop either one alone and it still answers 403). The second half
	// goes red on its own the moment config.Load stops reading PIDUX_FS_ROOTS.
	closed := loadFSCfg(t, "", "")
	hsClosed, _ := newFSTestServerWithCfg(t, closed)
	if len(closed.FSRoots) != 0 {
		t.Fatalf("expected no roots, got %v", closed.FSRoots)
	}
	code, body := fsDo(t, hsClosed, "GET", "/api/fs/readdir?root="+dir+"&path=.", nil)
	if code != http.StatusForbidden {
		t.Fatalf("unconfigured /api/fs/readdir = %d %s, want 403 — that is the symptom PIDUX_FS_ROOTS exists to end", code, body)
	}
	code, body = fsDo(t, hsClosed, "GET", "/api/fs/roots", nil)
	if code != 200 {
		t.Fatalf("GET /api/fs/roots = %d %s", code, body)
	}
	var empty struct {
		Roots []map[string]string `json:"roots"`
	}
	if err := json.Unmarshal(body, &empty); err != nil {
		t.Fatal(err)
	}
	if len(empty.Roots) != 0 {
		t.Fatalf("with nothing configured /api/fs/roots said %s; the Explorer's `!` badge hangs on this being {\"roots\":[]}", body)
	}

	// Now the same daemon, the same request, roots from the environment only.
	cfg := loadFSCfg(t, "", dir+sep+filepath.Join(dir, "not-created-yet"))
	hs, _ := newFSTestServerWithCfg(t, cfg)
	code, body = fsDo(t, hs, "GET", "/api/fs/readdir?root="+dir+"&path=.", nil)
	if code != 200 {
		t.Fatalf("read under a PIDUX_FS_ROOTS root = %d %s, want 200 with hello.txt in it", code, body)
	}
	var listing struct {
		Entries []struct {
			Name string `json:"name"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(body, &listing); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	found := false
	for _, e := range listing.Entries {
		if e.Name == "hello.txt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("hello.txt missing from the listing under an env root: %s", body)
	}

	// And the client can discover it: /api/fs/roots is how pidux-ide splits a
	// pidux:// path, so an env root it cannot list is a root it cannot mount.
	code, body = fsDo(t, hs, "GET", "/api/fs/roots", nil)
	if code != 200 {
		t.Fatalf("GET /api/fs/roots = %d %s", code, body)
	}
	var roots struct {
		Roots []struct {
			Path string `json:"path"`
			Name string `json:"name"`
		} `json:"roots"`
	}
	if err := json.Unmarshal(body, &roots); err != nil {
		t.Fatal(err)
	}
	if len(roots.Roots) != 2 {
		t.Fatalf("roots = %s, want both env entries", body)
	}
	if want := canon(t, dir); roots.Roots[0].Path != want || roots.Roots[0].Name != filepath.Base(want) {
		t.Errorf("roots[0] = %+v, want %q so the explorer can mount it", roots.Roots[0], want)
	}
}

// An env entry is refused exactly as the same string in config.json is: the
// override changed where the list comes from, not what is checked. Every row is
// served twice — sourced from config.json, sourced from PIDUX_FS_ROOTS — and the
// two answers must agree. Add an env-only check (or drop a shared one) and the
// pair disagrees.
func TestEnvFSRootsAreCheckedLikeConfigFileOnes(t *testing.T) {
	good := t.TempDir()
	missing := filepath.Join(t.TempDir(), "never-created")
	plainFile := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(plainFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	foreign := t.TempDir() // on disk, never exported by anyone
	if err := os.WriteFile(filepath.Join(foreign, "private.txt"), []byte("s"), 0o644); err != nil {
		t.Fatal(err)
	}
	sep := string(filepath.ListSeparator)

	cases := []struct {
		name     string
		entries  string // one entry, or several delimited, as the operator would type them
		askRoot  string // the root the client asks for
		wantCode int
	}{
		{"a real directory is served", good, good, 200},
		{"a missing directory is refused", missing, missing, http.StatusForbidden},
		{"a plain file is not a root", plainFile, plainFile, http.StatusForbidden},
		{"a broken entry does not become a wildcard", missing + sep + good, foreign, http.StatusForbidden},
		{"a foreign directory stays closed", good, foreign, http.StatusForbidden},
	}

	for _, tc := range cases {
		for _, source := range []string{"config.json", "PIDUX_FS_ROOTS"} {
			t.Run(tc.name+"/"+source, func(t *testing.T) {
				var cfg *config.Config
				if source == "config.json" {
					file, err := json.Marshal(map[string]any{"fs_roots": splitEntries(tc.entries, sep)})
					if err != nil {
						t.Fatal(err)
					}
					cfg = loadFSCfg(t, string(file), "")
				} else {
					cfg = loadFSCfg(t, "", tc.entries)
				}
				hs, _ := newFSTestServerWithCfg(t, cfg)
				code, body := fsDo(t, hs, "GET", "/api/fs/stat?root="+tc.askRoot+"&path=.", nil)
				if code != tc.wantCode {
					t.Fatalf("%s %q, asked for %q: %d %s, want %d", source, tc.entries, tc.askRoot, code, body, tc.wantCode)
				}
			})
		}
	}
}

func splitEntries(v, sep string) []string {
	var out []string
	for _, p := range filepath.SplitList(v) {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
