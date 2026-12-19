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
	log.Printf("hosted %s: involved+worktree → child runs in %s (session cwd %s)", id, path, mainCwd)
	return path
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
