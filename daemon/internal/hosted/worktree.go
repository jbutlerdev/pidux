package hosted

// protocol-v2 §4 "involved + worktree": the child's cwd is an ephemeral git
// worktree under ~/.local/share/pidux/worktrees/<session-id>, so anything the
// agent writes for real (bash, a tool that bypasses review) cannot touch the
// user's tree.
//
// The session row KEEPS the real cwd: apply always targets the session cwd
// (protocol-v2 §4), so a reviewed diff still lands where the human is working
// and `resolveEditPath` keeps sandboxing to the project, not to a scratch
// directory that gets thrown away.
//
// The worktree is disposable, not state: it is created on launch (idempotent,
// so Resume works), removed when the session goes away, and pruned at startup
// for anything left behind by a crash. Everything here degrades to "run in the
// real cwd" rather than refusing to start an agent — a broken git install must
// not wedge a session.

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// worktreesRoot is the contract's path, verbatim.
func worktreesRoot() string {
	return filepath.Join(os.Getenv("HOME"), ".local", "share", "pidux", "worktrees")
}

// WorktreePath is where a session's child runs when strategy=worktree.
// WorktreeRoot is the directory holding every session's ephemeral worktree. The
// API refuses it as a session cwd: an agent launched inside the daemon's own
// sandbox root would be working inside its own cage.
func WorktreeRoot() string { return worktreesRoot() }

func WorktreePath(sessionID string) string {
	return filepath.Join(worktreesRoot(), sessionID)
}

// childCwd returns the directory to launch the session's pi child in: an
// ephemeral worktree for involved+worktree sessions, the session cwd for
// everyone else.
//
// mode/strategy are passed in for a NEW session, because this runs before the row
// exists — reading the row alone meant a brand-new session always saw "auto" and
// launched in the user's tree no matter what its creator asked for. Pass empty
// strings to take the values from the row, which is what the resume path wants.
//
// Failures are logged and fall back to the real cwd — an agent that cannot get
// its sandbox should still run, loudly, rather than not run.
func (m *Manager) childCwd(id, cwd, mode, strategy string) string {
	mainCwd := cwd
	if mode == "" && strategy == "" {
		sess, _ := m.db.GetSession(id)
		if sess == nil {
			return cwd
		}
		mode, strategy = sess.ExecutionMode, sess.InvolvedStrategy
		mainCwd = sess.Cwd
	}
	if mode != "involved" || strategy != "worktree" {
		return cwd
	}
	if mainCwd == "" {
		mainCwd = cwd
	}
	path := WorktreePath(id)
	if st, err := os.Stat(path); err == nil && st.IsDir() {
		return path // resume / restart: git already knows about it
	}
	if _, err := os.Stat(mainCwd); err != nil {
		log.Printf("hosted %s: worktree: session cwd %s is gone, running in %s", id, mainCwd, cwd)
		return cwd
	}
	if out, err := gitRun(mainCwd, "rev-parse", "--git-dir"); err != nil {
		log.Printf("hosted %s: worktree: %s is not a git repo (%s), running in the real cwd", id, mainCwd, strings.TrimSpace(string(out)))
		return cwd
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		log.Printf("hosted %s: worktree mkdir: %v", id, err)
		return cwd
	}
	// `git worktree add --detach <path>` at HEAD. The contract writes the
	// arguments as "…--detach <main-cwd> <path>"; git's own CLI takes the path
	// first and finds the repo via -C, which is what runs here.
	if out, err := gitRun(mainCwd, "worktree", "add", "--detach", path); err != nil {
		log.Printf("hosted %s: worktree add: %v (%s), running in the real cwd", id, err, strings.TrimSpace(string(out)))
		_ = os.RemoveAll(path)
		return cwd
	}
	// The checkout is repo-wide and the carry is measured in repo-root
	// coordinates, so both run at the top of the worktree. Where the child is
	// *launched* is a separate decision: a session whose cwd was a subdirectory
	// should walk in through that subdirectory, or the agent starts every turn a
	// directory or two away from where the human was working.
	child := path
	if top, err := gitOut(mainCwd, "rev-parse", "--show-toplevel"); err == nil {
		if rel, rerr := filepath.Rel(strings.TrimSpace(string(top)), mainCwd); rerr == nil &&
			rel != "." && rel != "" && !filepath.IsAbs(rel) && !escapes(rel) {
			if st, serr := os.Stat(filepath.Join(path, rel)); serr == nil && st.IsDir() {
				child = filepath.Join(path, rel)
			}
		}
	}
	log.Printf("hosted %s: involved+worktree → child runs in %s (session cwd %s)", id, child, mainCwd)
	// A worktree is HEAD, and HEAD is a different program than the one the human
	// is editing. Without their uncommitted work the agent proposes diffs against
	// text that is no longer on their screen.
	if note, err := carryDirtyWork(mainCwd, path); err != nil {
		log.Printf("hosted %s: worktree: the agent will NOT see your uncommitted work (%s) — commit or stash it if the answer has to account for it", id, err)
	} else if note != "" {
		log.Printf("hosted %s: worktree: %s", id, note)
	}
	return child
}

// RemoveWorktree tears down a session's worktree and unregisters it from the
// parent repo. Best-effort: if git refuses (dirty, moved away), the directory
// is still removed and the repo is pruned, because the next launch must not
// inherit an old tree.
func (m *Manager) RemoveWorktree(id string) {
	path := WorktreePath(id)
	if _, err := os.Stat(path); err != nil {
		return // nothing to do (and never run git in a dir we never made)
	}
	mainCwd := ""
	if s, _ := m.db.GetSession(id); s != nil {
		mainCwd = s.Cwd
	}
	if mainCwd != "" {
		if out, err := gitRun(mainCwd, "worktree", "remove", "--force", path); err != nil {
			log.Printf("hosted %s: worktree remove: %v (%s)", id, err, strings.TrimSpace(string(out)))
		}
	}
	if err := os.RemoveAll(path); err != nil {
		log.Printf("hosted %s: worktree rmdir: %v", id, err)
	}
	if mainCwd != "" {
		_, _ = gitRun(mainCwd, "worktree", "prune")
	}
}

// PruneWorktrees deletes worktrees whose session is gone, archived or closed.
// Called from ResumeAll at daemon start: it is what catches the case where the
// daemon died between a delete and the child's exit.
func (m *Manager) PruneWorktrees() {
	des, err := os.ReadDir(worktreesRoot())
	if err != nil {
		return // never used worktrees yet
	}
	for _, de := range des {
		if !de.IsDir() || strings.HasPrefix(de.Name(), ".") {
			continue
		}
		s, _ := m.db.GetSession(de.Name())
		if s == nil || s.Archived || s.Status == "closed" {
			log.Printf("worktree prune: dropping %s", de.Name())
			m.RemoveWorktree(de.Name())
		}
	}
}

func gitRun(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	return cmd.CombinedOutput()
}

// The carry's caps.
//
// shortcut: 32 MB of uncommitted diff and 2000 untracked files / 64 MB copied.
// A tree dirtier than that is a checkout of generated output or a build dir
// someone forgot to ignore; the agent starts at HEAD and the log says so.
// Upgrading means a commit-or-stash handoff, not a bigger buffer.
var (
	maxDirtyPatchBytes int   = 32 << 20
	maxUntrackedFiles  int   = 2000
	maxUntrackedBytes  int64 = 64 << 20
)

// gitOut returns stdout only. gitRun uses CombinedOutput, which for a `git diff`
// would fold git's warnings into the patch bytes and corrupt the thing being
// piped into `git apply` — the failure looks like a clean tree, not a bad patch.
func gitOut(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	return cmd.Output()
}

func gitWithStdin(dir string, stdin []byte, args ...string) ([]byte, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	cmd.Stdin = bytes.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	return out, err
}

// carryDirtyWork copies the human's uncommitted state — tracked edits and
// untracked files alike — into a freshly created worktree, so the child reads
// the code as the human left it rather than as the last commit left it.
//
// Everything is checked before anything is written: a tree that only half-carries
// is worse than one that did not carry at all, because the agent's diffs then
// look plausible against three of five edits. On any error the caller leaves the
// child at HEAD and says so in the log.
func carryDirtyWork(mainCwd, worktree string) (string, error) {
	// One coordinate system. A session's cwd is often a subdirectory, and git
	// answers `ls-files` relative to the process cwd while `git diff` answers
	// repo-root-relative — mixing them copied sub/scratch.txt onto the worktree's
	// root scratch.txt, replacing a committed file with unrelated content while
	// the counts stayed healthy. Everything below is measured and joined at the
	// top level.
	top, err := gitOut(mainCwd, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("git rev-parse --show-toplevel failed: %v", err)
	}
	root := strings.TrimSpace(string(top))

	patch, err := gitOut(root, "diff", "HEAD", "--binary")
	if err != nil {
		return "", fmt.Errorf("git diff HEAD failed (unborn branch?): %v", err)
	}
	if len(patch) > maxDirtyPatchBytes {
		return "", fmt.Errorf("%d bytes of uncommitted diff is over the %d byte cap", len(patch), maxDirtyPatchBytes)
	}

	// The untracked list is measured first, so an over-cap tree is rejected
	// before a patch has been applied on top of it.
	listed, err := gitOut(root, "ls-files", "--others", "--exclude-standard", "--full-name", "-z")
	if err != nil {
		return "", fmt.Errorf("git ls-files failed: %v", err)
	}
	type carryFile struct {
		name string
		size int64
	}
	var files []carryFile
	var total int64
	rejected := 0
	for _, name := range strings.Split(string(listed), "\x00") {
		if name == "" {
			continue
		}
		// --exclude-standard already honours the human's .gitignore, which is both
		// the right semantic and the thing that keeps build output and stray
		// secrets out of the agent's context.
		if filepath.IsAbs(name) || escapes(name) {
			rejected++ // a path we may not write, counted rather than swallowed
			continue
		}
		st, err := os.Lstat(filepath.Join(root, name))
		if err != nil || !st.Mode().IsRegular() {
			continue // symlinks and sockets are not what the agent needs to read
		}
		total += st.Size()
		files = append(files, carryFile{name: name, size: st.Size()})
		if len(files) > maxUntrackedFiles || total > maxUntrackedBytes {
			return "", fmt.Errorf("%d untracked files / %d bytes is over the carry cap", len(files), total)
		}
	}

	patched := 0
	if len(bytes.TrimSpace(patch)) > 0 {
		if out, err := gitWithStdin(worktree, patch, "apply", "--whitespace=nowarn", "-"); err != nil {
			return "", fmt.Errorf("git apply refused the patch: %v (%s)", err, strings.TrimSpace(string(out)))
		}
		// Files, not invocations: this count is the only thing telling a human what
		// their agent was shown, and "1 patched" for five files is how a warning
		// stops being read.
		patched = bytes.Count(patch, []byte("diff --git "))
	}

	copied, skipped := 0, rejected
	for _, f := range files {
		src := filepath.Join(root, f.name)
		// The human's tree is not frozen between the two loops: a file measured as
		// regular can be replaced by a build with a FIFO (which would hang the
		// launch forever inside ReadFile) or grow past what we agreed to copy. A
		// moving target is skipped, not chased.
		st, err := os.Lstat(src)
		if err != nil || !st.Mode().IsRegular() || st.Size() != f.size {
			skipped++
			continue
		}
		data, err := os.ReadFile(src)
		if err != nil {
			skipped++
			continue
		}
		dst := filepath.Join(worktree, f.name)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			skipped++
			continue
		}
		// The patch has already run, so a directory here may be a symlink the patch
		// itself created (mode 120000). Writing through it would put the daemon, as
		// the human, somewhere outside the worktree — so the resolved parent has to
		// still be inside the resolved worktree, and an existing symlink at the
		// destination is not ours to overwrite.
		if st, err := os.Lstat(dst); err == nil && st.Mode()&os.ModeSymlink != 0 {
			skipped++
			continue
		}
		inside, err := within(worktree, filepath.Dir(dst))
		if err != nil || !inside {
			skipped++
			continue
		}
		mode := st.Mode().Perm()
		if err := os.WriteFile(dst, data, mode); err != nil {
			skipped++
			continue
		}
		copied++
	}

	if patched == 0 && copied == 0 && skipped == 0 {
		return "", nil // a clean tree: nothing to say
	}
	return fmt.Sprintf("carried the human's uncommitted work: %d tracked file(s) patched, %d untracked copied, %d skipped", patched, copied, skipped), nil
}

// escapes reports whether any path element is `..`. The whole-string test a
// reader might reach for is wrong: `a..b.ts` and `draft..v2.md` are filenames
// people actually have, and dropping them silently is the half-carry again.
func escapes(name string) bool {
	for _, part := range strings.Split(filepath.ToSlash(name), "/") {
		if part == ".." {
			return true
		}
	}
	return false
}

// within reports whether resolved-target sits under resolved-root. Both sides
// are resolved because a lexical compare is exactly what a symlink defeats.
func within(root, target string) (bool, error) {
	r, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false, err
	}
	t, err := filepath.EvalSymlinks(target)
	if err != nil {
		return false, err
	}
	return t == r || strings.HasPrefix(t, r+string(filepath.Separator)), nil
}
