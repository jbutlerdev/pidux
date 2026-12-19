package hosted

// involved+worktree puts the child at HEAD of the repo, which without the
// human's uncommitted work is a different program than the one they are
// looking at. The agent then proposes diffs against text that no longer exists
// in the user's tree: the review pane shows a diff of something the human has
// already changed, and accepting it walks on that change. Carrying the dirty
// tree across is what makes "work alongside me" mean anything.
//
// The main tree must not be touched by the carry — the human's working copy is
// the one thing here that is not disposable.

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readOrEmpty(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return string(b)
}

func TestWorktreeCarriesTheHumansUncommittedWork(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	repo := newRepo(t) // a.txt = "hello\n" at HEAD

	// What a person mid-edit actually has: a modified tracked file, an added
	// tracked file, a deleted tracked file, an untracked scratch file, an
	// ignored file, and a binary whose bytes changed.
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("hello\nhuman edit 4471\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// b.txt is staged but never committed: `git diff HEAD` is the only thing that
	// can bring it, and a worktree checkout alone would not have it.
	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("new tracked file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOrSkip(t, repo, "add", "b.txt")
	if err := os.WriteFile(filepath.Join(repo, "c.txt"), []byte("to be deleted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOrSkip(t, repo, "add", "c.txt")
	// A pathspec commit leaves b.txt staged instead of quietly committing it too.
	gitOrSkip(t, repo, "commit", "-q", "-m", "two", "c.txt")
	if err := os.Remove(filepath.Join(repo, "c.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "scratch.txt"), []byte("untracked 9932\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "pkg", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "pkg", "deep", "nested.ts"), []byte("export const x = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("*.gen\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOrSkip(t, repo, "add", ".gitignore")
	// Pathspec commits from here on: a plain commit would sweep the staged b.txt
	// into HEAD and quietly turn the assertion below it into a test of nothing.
	gitOrSkip(t, repo, "commit", "-q", "-m", "ignore", ".gitignore")
	if err := os.WriteFile(filepath.Join(repo, "secret.gen"), []byte("do not copy me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A tracked binary, dirty in a way only a --binary diff can carry.
	if err := os.WriteFile(filepath.Join(repo, "blob.bin"), []byte{0x00, 0x01, 0xff, 0xfe, 'a'}, 0o644); err != nil {
		t.Fatal(err)
	}
	gitOrSkip(t, repo, "add", "blob.bin")
	gitOrSkip(t, repo, "commit", "-q", "-m", "bin", "blob.bin")
	if err := os.WriteFile(filepath.Join(repo, "blob.bin"), []byte{0x00, 0x01, 0xff, 0xfe, 'Z'}, 0o644); err != nil {
		t.Fatal(err)
	}

	before := readOrEmpty(t, filepath.Join(repo, "a.txt"))
	m := mgrWithSession(t, "sess-dirty", repo, "involved", "worktree")
	path := m.childCwd("sess-dirty", repo, "involved", "worktree")
	if path == repo {
		t.Fatal("no worktree was created, so the carry cannot be judged")
	}

	// Modified and added tracked content, from the diff.
	if got := readOrEmpty(t, filepath.Join(path, "a.txt")); !strings.Contains(got, "human edit 4471") {
		t.Errorf("the agent sees %q, not the human's edit — it would answer about code that is not on their screen", got)
	}
	if got := readOrEmpty(t, filepath.Join(path, "b.txt")); !strings.Contains(got, "new tracked file") {
		t.Errorf("a staged new file did not travel: %q", got)
	}
	// A deletion the human made must not reappear as a file to edit.
	if _, err := os.Stat(filepath.Join(path, "c.txt")); err == nil {
		t.Error("the human deleted c.txt and the agent was handed it back")
	}
	// Untracked work travels too — it is often where the answer lives.
	if got := readOrEmpty(t, filepath.Join(path, "scratch.txt")); !strings.Contains(got, "untracked 9932") {
		t.Errorf("untracked scratch file missing from the worktree: %q", got)
	}
	if got := readOrEmpty(t, filepath.Join(path, "pkg", "deep", "nested.ts")); !strings.Contains(got, "export const x") {
		t.Errorf("untracked file in a subdirectory missing: the copy is not creating parents")
	}
	// .gitignore is the human's own "not source" list; honoring it is also what
	// keeps build output and stray secrets out of the agent's context.
	if got := readOrEmpty(t, filepath.Join(path, "secret.gen")); got != "" {
		t.Error("an ignored file was carried into the agent's tree")
	}
	// Binary diffing is not optional: without --binary the patch is corrupt and
	// `git apply` refuses the whole thing, which would silently drop every edit.
	if got, err := os.ReadFile(filepath.Join(path, "blob.bin")); err != nil || !bytes.Equal(got, []byte{0x00, 0x01, 0xff, 0xfe, 'Z'}) {
		t.Errorf("the dirty bytes of a binary did not travel (got %v, err %v)", got, err)
	}

	// The carry reads the main tree; it must never write it.
	if got := readOrEmpty(t, filepath.Join(repo, "a.txt")); got != before {
		t.Errorf("the human's working copy was modified by the carry: %q → %q", before, got)
	}
	if out := gitOrSkip(t, repo, "status", "--porcelain"); !strings.Contains(out, "M a.txt") || !strings.Contains(out, "?? scratch.txt") {
		t.Errorf("the main tree's git state changed under the human:\n%s", out)
	}
}

// A tree dirtier than the cap is a judgment call, and the wrong one is a
// half-carried tree: an agent that sees three of the human's five edits
// produces diffs that look plausible and are wrong. Skipping the carry whole
// and saying so is the honest failure.
func TestWorktreeCapSkipsTheCarryRatherThanHalfDoingIt(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	repo := newRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte(strings.Repeat("lots of uncommitted text\n", 50)), 0o644); err != nil {
		t.Fatal(err)
	}

	saved := maxDirtyPatchBytes
	maxDirtyPatchBytes = 64 // a patch this tree certainly exceeds
	t.Cleanup(func() { maxDirtyPatchBytes = saved })

	m := mgrWithSession(t, "sess-big", repo, "involved", "worktree")
	path := m.childCwd("sess-big", repo, "involved", "worktree")
	if path == repo {
		t.Fatal("the worktree itself must not depend on the carry succeeding")
	}
	if got := readOrEmpty(t, filepath.Join(path, "a.txt")); strings.Contains(got, "uncommitted") {
		t.Error("the cap was not honoured — a partial carry is the thing being prevented")
	}
	if got := readOrEmpty(t, filepath.Join(path, "a.txt")); !strings.Contains(got, "hello") {
		t.Error("skipping the carry must still leave the agent a tree at HEAD, not a broken one")
	}
}

// `git apply` can create a symlink (mode 120000), and the copy step runs after
// it. Without a containment check, an untracked `pkg/deep/x.ts` would be written
// through a `pkg -> /somewhere/else` symlink and land outside the worktree — the
// daemon writing as the human, into a directory nobody meant to hand it.
func TestCarryStaysInsideTheWorktree(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	repo := newRepo(t)
	if err := os.MkdirAll(filepath.Join(repo, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "pkg", "x.ts"), []byte("export const a = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()

	m := mgrWithSession(t, "sess-sym", repo, "involved", "worktree")
	path := m.childCwd("sess-sym", repo, "involved", "worktree")
	if path == repo {
		t.Fatal("no worktree was created")
	}
	// The planted symlink stands in for one a patch could have just created.
	if err := os.RemoveAll(filepath.Join(path, "pkg")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(path, "pkg")); err != nil {
		t.Fatal(err)
	}

	if _, err := carryDirtyWork(repo, path); err != nil {
		t.Fatalf("the carry should skip what it cannot do safely, not fail the launch: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "x.ts")); err == nil {
		t.Error("the copy followed a symlink out of the worktree and wrote as the human somewhere else")
	}
}

// The log line is the only thing a human sees about what the agent could not
// see, so the count has to be the number of files and not the number of patch
// invocations — "1 patched" for five files is how a warning stops being read.
func TestCarryNoteCountsFilesNotPatchInvocations(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	repo := newRepo(t)
	for _, n := range []string{"d.txt", "e.txt"} {
		if err := os.WriteFile(filepath.Join(repo, n), []byte("committed "+n+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitOrSkip(t, repo, "add", n)
	}
	gitOrSkip(t, repo, "commit", "-q", "-m", "three files")
	m := mgrWithSession(t, "sess-note", repo, "involved", "worktree")
	path := m.childCwd("sess-note", repo, "involved", "worktree")
	// Dirtied after the worktree exists: the carry runs once per worktree (a
	// resume returns early rather than re-exporting over the agent's own edits),
	// so a second call on the same state is not a thing the code ever does.
	for _, n := range []string{"a.txt", "d.txt", "e.txt"} {
		if err := os.WriteFile(filepath.Join(repo, n), []byte("dirty "+n+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	note, err := carryDirtyWork(repo, path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(note, "3 tracked") {
		t.Errorf("the note under-reports what travelled, so a human cannot tell what the agent was shown: %q", note)
	}
}
