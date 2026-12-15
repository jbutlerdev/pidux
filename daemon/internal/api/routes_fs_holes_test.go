package api

// Holes found by review of the /api/fs/* trust boundary and reproduced with
// real requests before being written down. They are one class of bug: an
// operation that was safe against an *existing* file was not safe against a
// path that does not exist yet, or against the root itself.

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jbutlerdev/pidux/daemon/internal/db"
)

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("cannot create symlinks here: %v", err)
	}
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// The escape check in resolveEditPath ran only when EvalSymlinks succeeded —
// which is never for a path whose leaf does not exist, i.e. exactly the
// create-a-new-file case. A symlinked directory inside the root (from a git
// clone, or from the hosted agent's own bash: `ln -s /etc sshd`) therefore
// turned every write/mkdir/rename into an arbitrary-write primitive outside
// the root.
func TestWritesCannotGoThroughASymlinkedParent(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	mustSymlink(t, outside, filepath.Join(root, "link"))
	hs, _ := newFSTestServer(t, []string{root})

	cases := []struct {
		name, route, path, expectFile string
		mkdir                         bool
	}{
		{"write", "write", "link/new.txt", "new.txt", false},
		{"write with mkdir", "write", "link/sub/deep.txt", filepath.Join("sub", "deep.txt"), true},
		{"mkdir", "mkdir", "link/dirX", "dirX", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{"root": root, "path": tc.path, "text": "pwned"}
			if tc.mkdir {
				body["mkdir"] = true
			}
			code, raw := fsDo(t, hs, "POST", "/api/fs/"+tc.route, mustJSON(t, body))
			if code < 400 {
				t.Fatalf("%s through a symlinked parent returned %d (%s); expected a refusal", tc.name, code, raw)
			}
			if _, err := os.Stat(filepath.Join(outside, tc.expectFile)); err == nil {
				t.Errorf("%s escaped the root anyway: %s exists outside it", tc.name, tc.expectFile)
			}
		})
	}
}

// Same shape for rename: the destination is reserved with O_EXCL, which
// happily opens through a symlinked parent directory.
func TestRenameCannotGoThroughASymlinkedParent(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	mustSymlink(t, outside, filepath.Join(root, "link"))
	writeFiles(t, root, map[string]string{"a.txt": "mine\n"})
	hs, _ := newFSTestServer(t, []string{root})

	code, raw := fsDo(t, hs, "POST", "/api/fs/rename", mustJSON(t, map[string]any{"root": root, "from": "a.txt", "to": "link/b.txt"}))
	if code < 400 {
		t.Fatalf("rename into a symlinked parent returned %d (%s); expected a refusal", code, raw)
	}
	if _, err := os.Stat(filepath.Join(outside, "b.txt")); err == nil {
		t.Error("rename moved the file outside the root")
	}
	if _, err := os.Stat(filepath.Join(root, "a.txt")); err != nil {
		t.Error("a refused rename must not have touched the source")
	}
}

// A dangling symlink leaf resolves to nothing, so EvalSymlinks fails on it as
// well; without an unconditional leaf check a client writes *through* it.
func TestDanglingSymlinkLeafIsRefused(t *testing.T) {
	root := t.TempDir()
	mustSymlink(t, filepath.Join(root, "gone.txt"), filepath.Join(root, "dangling"))
	mustSymlink(t, filepath.Join(root, "sub", "gone.txt"), filepath.Join(root, "dangling2"))
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	hs, _ := newFSTestServer(t, []string{root})

	for _, p := range []string{"dangling", "dangling2"} {
		code, raw := fsDo(t, hs, "POST", "/api/fs/write", mustJSON(t, map[string]any{"root": root, "path": p, "text": "x"}))
		if code < 400 {
			t.Errorf("write through dangling symlink %q returned %d (%s)", p, code, raw)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "sub", "gone.txt")); err == nil {
		t.Error("a file was created through a dangling symlink")
	}
}

// "." is a legal path for the other routes (it means the root itself, for
// listing and stat), so rm {"path":".","recursive":true} was a one-call,
// no-CAS rm -rf of the whole authorized root — .git and the dotfiles the CAS
// machinery exists to protect included.
func TestRmAndRenameCannotTakeTheRootItself(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"keep.txt": "keep\n", ".git/config": "git\n"})
	hs, _ := newFSTestServer(t, []string{root})

	code, raw := fsDo(t, hs, "POST", "/api/fs/rm", mustJSON(t, map[string]any{"root": root, "path": ".", "recursive": true}))
	if code < 400 {
		t.Errorf("fs/rm on the root itself returned %d (%s); expected a refusal", code, raw)
	}
	code, raw = fsDo(t, hs, "POST", "/api/fs/rm", mustJSON(t, map[string]any{"root": root, "path": "./", "recursive": true}))
	if code < 400 {
		t.Errorf("fs/rm on %q returned %d (%s); expected a refusal", "./", code, raw)
	}
	code, raw = fsDo(t, hs, "POST", "/api/fs/rename", mustJSON(t, map[string]any{"root": root, "from": ".", "to": "elsewhere"}))
	if code < 400 {
		t.Errorf("fs/rename of the root itself returned %d (%s); expected a refusal", code, raw)
	}

	for _, keep := range []string{"keep.txt", filepath.Join(".git", "config")} {
		if _, err := os.Stat(filepath.Join(root, keep)); err != nil {
			t.Fatalf("%s was deleted by a request that should have been refused", keep)
		}
	}
}

// rename's sha256 is a compare-and-swap on the source, and an empty one meant
// "skip the check" — so a client that simply did not look the file up could
// move it out from under whoever was editing it, which is the same data loss
// the write CAS exists to prevent. Directories legitimately carry no hash, so
// the refusal is for regular files only.
func TestRenameOfAFileRequiresItsHash(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"a.txt": "mine\n", "dir/inner.txt": "x\n"})
	hs, _ := newFSTestServer(t, []string{root})

	code, raw := fsDo(t, hs, "POST", "/api/fs/rename", mustJSON(t, map[string]any{"root": root, "from": "a.txt", "to": "b.txt"}))
	if code < 400 {
		t.Fatalf("renaming a file with no base sha returned %d (%s); that is a CAS opt-out", code, raw)
	}
	if _, err := os.Stat(filepath.Join(root, "b.txt")); err == nil {
		t.Error("the file moved even though nobody claimed a base version")
	}

	// The legitimate path still works: present the hash, and move a directory.
	_, body := fsDo(t, hs, "GET", "/api/fs/stat?root="+url.QueryEscape(root)+"&path=a.txt", nil)
	var e struct {
		Sha256 string `json:"sha256"`
	}
	if err := json.Unmarshal(body, &e); err != nil || e.Sha256 == "" {
		t.Fatalf("stat gave no hash to rename with: %s", body)
	}
	if code, raw := fsDo(t, hs, "POST", "/api/fs/rename", mustJSON(t, map[string]any{"root": root, "from": "a.txt", "to": "b.txt", "sha256": e.Sha256})); code != 200 {
		t.Fatalf("rename with the hash: %d %s", code, raw)
	}
	if code, raw := fsDo(t, hs, "POST", "/api/fs/rename", mustJSON(t, map[string]any{"root": root, "from": "dir", "to": "dir2"})); code != 200 {
		t.Fatalf("a directory has no buffer to hash and must still move: %d %s", code, raw)
	}
}

// includeHidden=true is the explorer asking for dotfiles. It must not become
// a metadata oracle for the names read/stat refuse: the listing gave their
// size, mtime and a content hash, which answers "which secrets live here and
// did one change" by guessing and comparing.
func TestReaddirHiddenDoesNotLeakSensitiveNamesOrDotHashes(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		".env":       "API_KEY=super-secret\n",
		"id_rsa":     "PRIVATE KEY\n",
		".gitignore": "node_modules\n",
		"normal.txt": "fine\n",
	})
	if err := os.Mkdir(filepath.Join(root, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".ssh", "id_ed25519"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hs, _ := newFSTestServer(t, []string{root})

	code, raw := fsDo(t, hs, "GET", "/api/fs/readdir?root="+url.QueryEscape(root)+"&includeHidden=true", nil)
	if code != 200 {
		t.Fatalf("readdir: %d %s", code, raw)
	}
	var out struct {
		Entries []fsEntry `json:"entries"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range out.Entries {
		got[e.Name] = e.Sha256
	}
	for _, banned := range []string{".env", "id_rsa", ".ssh", "env", "passwd", "shadow"} {
		if _, ok := got[banned]; ok {
			t.Errorf("readdir listed %q, which read/stat refuse — the listing must not leak it", banned)
		}
	}
	if got["normal.txt"] == "" {
		t.Error("a normal file lost its sha256 (CAS writes depend on it)")
	}
	if sha, ok := got[".gitignore"]; ok && sha != "" {
		t.Errorf("dotfile .gitignore was hashed (%s…): its hash is a verify-the-guess oracle", sha[:12])
	}

	// Hidden is not enough: the same names must stay unreachable by stat too.
	for _, p := range []string{".env", "id_rsa", ".ssh/id_ed25519"} {
		if code, _ := fsDo(t, hs, "GET", "/api/fs/stat?root="+url.QueryEscape(root)+"&path="+url.QueryEscape(p), nil); code < 400 {
			t.Errorf("stat %q was not refused (%d)", p, code)
		}
	}
}

type fsEntry struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	Sha256 string `json:"sha256"`
}

// The listing hashed every file it listed with no size limit, so one readdir
// over a directory holding a large artifact (model weights, a dataset, a
// venv) allocated the whole file — per window, per refresh.
func TestReaddirDoesNotHashFilesItWouldNotRead(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"small.txt": "ok\n"})
	f, err := os.Create(filepath.Join(root, "big.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(3 << 20); err != nil { // over the 1 MiB read cap
		t.Fatal(err)
	}
	f.Close()
	hs, _ := newFSTestServer(t, []string{root})

	code, raw := fsDo(t, hs, "GET", "/api/fs/readdir?root="+url.QueryEscape(root), nil)
	if code != 200 {
		t.Fatalf("readdir: %d %s", code, raw)
	}
	var out struct {
		Entries []fsEntry `json:"entries"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	seen := map[string]fsEntry{}
	for _, e := range out.Entries {
		seen[e.Name] = e
	}
	if big, ok := seen["big.bin"]; !ok {
		t.Fatal("big.bin missing from the listing")
	} else if big.Size != 3<<20 {
		t.Errorf("big.bin size = %d; the size must be reported even when unhashed", big.Size)
	} else if big.Sha256 != "" {
		t.Error("big.bin was hashed although /api/fs/read could never return it")
	}
	if small, ok := seen["small.txt"]; !ok || small.Sha256 == "" {
		t.Error("small.txt lost its hash")
	}
}

// A diff base is only ever shown in a preview, and the apply path re-reads it
// through the capped read; an oversized base is therefore not displayable, and
// reading all of it into memory to build a preview nobody can render is a
// memory DoS with no upside.
func TestProposeRejectsAnOversizedBase(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"big.txt": strings.Repeat("x", (1<<20)+10)})
	hs, srv := newFSTestServer(t, nil)
	const id = "sess-bigbase"
	if err := srv.db.UpsertSession(&db.Session{
		ID: id, Mode: "hosted", Cwd: root, Status: "idle",
		CreatedAt: time.Now().Format(time.RFC3339Nano), LastActiveAt: time.Now().Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatal(err)
	}

	code, raw := fsDo(t, hs, "POST", "/api/sessions/"+id+"/changes/propose", mustJSON(t, map[string]any{
		"path": "big.txt", "content": strings.Repeat("y", 100),
	}))
	if code < 400 {
		t.Fatalf("propose over an oversized base returned %d (%s); expected a refusal", code, raw)
	}
}
