package hosted

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jbutlerdev/pidux/daemon/internal/db"
)

// involved+worktree puts the child in an ephemeral git worktree (protocol-v2
// §4) without moving sessions.cwd. If this silently falls back to the real
// cwd, the agent edits the user's tree with no sandbox and no warning, so the
// "it exists and is a worktree" assertions matter more than the cleanup ones.

func gitOrSkip(t *testing.T, dir string, args ...string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v (%s)", args, err, out)
	}
	return string(out)
}

func newRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	gitOrSkip(t, repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOrSkip(t, repo, "add", "a.txt")
	gitOrSkip(t, repo, "commit", "-q", "-m", "one")
	return repo
}

func mgrWithSession(t *testing.T, id, cwd, mode, strategy string) *Manager {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	if err := d.UpsertSession(&db.Session{ID: id, Mode: "hosted", Cwd: cwd, Status: "idle",
		CreatedAt: time.Now().Format(time.RFC3339), LastActiveAt: time.Now().Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	if mode != "" || strategy != "" {
		if err := d.SetExecutionMode(id, mode, strategy); err != nil {
			t.Fatal(err)
		}
	}
	return &Manager{db: d, procs: map[string]*Proc{}, queued: map[string][]*queuedPrompt{}, compacting: map[string]bool{}}
}

func TestChildCwdUsesWorktreeOnlyForInvolvedWorktree(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	repo := newRepo(t)

	// auto (and involved+virtual) must run in the real cwd, untouched.
	for _, tc := range []struct{ mode, strategy string }{
		{"auto", "virtual"}, {"involved", "virtual"}, {"", ""},
	} {
		m := mgrWithSession(t, "s-auto", repo, tc.mode, tc.strategy)
		if got := m.childCwd("s-auto", repo, "", ""); got != repo {
			t.Fatalf("%+v: childCwd = %q, want the session cwd", tc, got)
		}
	}

	m := mgrWithSession(t, "s-wt", repo, "involved", "worktree")
	got := m.childCwd("s-wt", repo, "", "")
	if want := WorktreePath("s-wt"); got != want {
		t.Fatalf("childCwd = %q, want %q", got, want)
	}
	if got == repo {
		t.Fatal("fell back to the real cwd — the agent would be unsandboxed")
	}
	if st, err := os.Stat(got); err != nil || !st.IsDir() {
		t.Fatalf("worktree dir missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(got, ".git")); err != nil {
		t.Errorf("worktree has no .git: %v", err)
	}
	if p := gitOrSkip(t, got, "rev-parse", "--show-toplevel"); strings.TrimSpace(p) != got {
		t.Errorf("toplevel %q != %q", p, got)
	}
	// the parent repo must still have its own working tree and list the child
	if out := gitOrSkip(t, repo, "rev-parse", "--show-toplevel"); strings.TrimSpace(out) != repo {
		t.Errorf("main repo toplevel moved: %q", out)
	}
	if out := gitOrSkip(t, repo, "worktree", "list"); !strings.Contains(out, got) {
		t.Errorf("worktree not registered:\n%s", out)
	}
	// idempotent: launching again (Resume) reuses it instead of failing
	if again := m.childCwd("s-wt", repo, "", ""); again != got {
		t.Errorf("second launch: %q != %q", again, got)
	}

	m.RemoveWorktree("s-wt")
	if _, err := os.Stat(got); !os.IsNotExist(err) {
		t.Errorf("worktree still there: %v", err)
	}
	if out := gitOrSkip(t, repo, "worktree", "list"); strings.Contains(out, got) {
		t.Errorf("worktree still registered:\n%s", out)
	}
}

// A non-repo directory cannot host a worktree. The agent must still start —
// in the real cwd — rather than fail to launch.
func TestChildCwdFallsBackOutsideARepo(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	plain := t.TempDir()
	m := mgrWithSession(t, "s-plain", plain, "involved", "worktree")
	if got := m.childCwd("s-plain", plain, "", ""); got != plain {
		t.Fatalf("want the real cwd, got %q", got)
	}
	if _, err := os.Stat(WorktreePath("s-plain")); !os.IsNotExist(err) {
		t.Error("a partial worktree was left behind")
	}
}

func TestPruneWorktreesDropsGoneSessions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	repo := newRepo(t)

	m := mgrWithSession(t, "keep", repo, "involved", "worktree")
	if m.childCwd("keep", repo, "", "") != WorktreePath("keep") {
		t.Fatal("setup: worktree not created")
	}
	// A directory whose session no longer exists (deleted while the daemon
	// was down, or a crash between create and launch).
	if err := os.MkdirAll(WorktreePath("ghost"), 0o755); err != nil {
		t.Fatal(err)
	}
	m.PruneWorktrees()
	if _, err := os.Stat(WorktreePath("keep")); err != nil {
		t.Errorf("live session's worktree was pruned: %v", err)
	}
	if _, err := os.Stat(WorktreePath("ghost")); !os.IsNotExist(err) {
		t.Errorf("ghost worktree survived: %v", err)
	}
}
