package api

// Guards for POST /api/sessions — the route that decides where an agent gets to
// live and how much of the user's tree it may touch without anyone looking.
//
// What this is not: a sandbox. A holder of the daemon token can already make any
// session run any command pi can run, and pi's own write/edit tools take absolute
// paths, so a cwd check stops none of that. The real boundary is the token, and
// the real control over agent writes is involved mode. This is the sanity check
// that belongs in the code that starts a process: it turns "the client sent /etc"
// (a 201 until today, with a child launched there) into a refusal with a reason,
// and it keeps a mistyped or buggy cwd from putting an agent inside the system
// tree or inside the daemon's own state.
//
// It is deliberately NOT an allow-list of exported roots. fs_roots is opt-in for
// the *file* surface; the Android app creates sessions in ordinary working
// directories nobody exported, and refusing those would break the product to buy
// a control the token already implies.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/jbutlerdev/pidux/daemon/internal/hosted"
)

// systemTrees are directories no session should be launched in: booting, devices,
// process/kernel state, the package tree, and the root account's home. /var is
// split because real repositories do live under /var/www while /var/lib and
// friends are system state.
var systemTrees = []string{
	"/", "/bin", "/boot", "/dev", "/etc", "/lib", "/lib32", "/lib64",
	"/proc", "/root", "/run", "/sbin", "/sys", "/usr",
	"/var/lib", "/var/log", "/var/cache", "/var/spool", "/var/backups", "/var/opt",
}

// resolveSessionCwd turns the client's cwd into a path that is safe to hand to
// exec.Cmd.Dir, or explains why it is not. Every refusal is a client error: the
// caller answers 400, because "you asked for something illegal" must never look
// like "the daemon crashed" — that distinction is the whole reason the panels
// have empty-state messages.
func resolveSessionCwd(raw string) (string, error) {
	cwd := strings.TrimSpace(raw)
	if cwd == "" {
		return "", errors.New("cwd is required: the absolute path of the project directory")
	}
	if !filepath.IsAbs(cwd) {
		// ~ is a courtesy for a human typing into a client that forwards the string
		// verbatim; anything still relative after that is a client bug, not a
		// relative-to-what guess on our side.
		if strings.HasPrefix(cwd, "~") {
			if expanded, err := expandPath(cwd); err == nil {
				cwd = expanded
			}
		}
	}
	if !filepath.IsAbs(cwd) {
		return "", fmt.Errorf("cwd must be an absolute path, got %q", cwd)
	}
	// Clean before checking, so a literal ".." can't be smuggled past a prefix
	// comparison ("/var/www/../../etc" is /etc).
	cwd = filepath.Clean(cwd)
	for _, el := range strings.Split(cwd, string(os.PathSeparator)) {
		if el == ".." {
			return "", fmt.Errorf("cwd must not traverse above its own tree: %q", raw)
		}
	}
	// Resolve symlinks too: /tmp/link -> /etc would otherwise pass every string
	// check below and still put the child in /etc.
	resolved := cwd
	if r, err := filepath.EvalSymlinks(cwd); err == nil {
		resolved = filepath.Clean(r)
	}
	for _, denied := range append(systemTrees, hosted.WorktreeRoot()) {
		if denied == "" {
			continue
		}
		if under(resolved, denied) {
			return "", fmt.Errorf("cwd %q is inside %s, which is not a project directory", raw, denied)
		}
	}
	st, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("cwd does not exist: %s", cwd)
	}
	if !st.IsDir() {
		return "", fmt.Errorf("cwd is not a directory: %s", cwd)
	}
	return resolved, nil
}

// under reports whether p is dir or beneath it — on path-element boundaries, so
// "/usr/sharex" is not under "/usr/share" and "/var/libx" is not under "/var/lib".
// "/" is the exception that proves the rule: it is refused as ITSELF (launching an
// agent at the filesystem root), not as an ancestor, or every path on the machine
// would match it and no session could start.
func under(p, dir string) bool {
	if dir == "/" {
		return p == "/"
	}
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

// validateExecution checks the protocol-v2 §4 pair. Both values are optional:
// for PUT "" means "leave this column alone", for POST it means "the default".
// PUT and POST share this so the two routes can never disagree about what a legal
// mode is — one of them accepted "involved" while the other silently dropped it.
func validateExecution(mode, strategy string) error {
	switch mode {
	case "", "auto", "involved":
	default:
		return fmt.Errorf(`execution_mode must be "auto" or "involved", got %q`, mode)
	}
	switch strategy {
	case "", "virtual", "worktree":
	default:
		return fmt.Errorf(`involved_strategy must be "virtual" or "worktree", got %q`, strategy)
	}
	return nil
}
