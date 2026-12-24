/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See License.txt in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package hosted

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/jbutlerdev/pidux/daemon/internal/changes"
	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
	"github.com/jbutlerdev/pidux/daemon/internal/tail"
)

// involved+worktree makes a promise: nothing reaches the repository until a person clicks
// Accept. The thing that keeps the promise lives in the agent — pi's pidux extension hands a
// write to the daemon instead of performing it — and when the agent simply writes the file
// instead, the promise is quietly broken. It happened twice on the beta laptop with the real
// pi: README.md was edited inside the worktree, the review queue stayed empty, the pane said
// there was nothing to review, and no log line said otherwise. The work was there the whole
// time; the product just never looked.
//
// So the daemon looks. When a turn settles, whatever the worktree holds that nobody proposed
// is proposed from here, and Accept means what it says either way.
func TestWorktreeWorkIsProposedWhenTheAgentJustWroteIt(t *testing.T) {
	dir := t.TempDir()
	sessions := filepath.Join(dir, "sessions")
	repo := filepath.Join(dir, "repo")
	for _, d := range []string{sessions, repo} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", ".")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "-A")
	git("-c", "user.email=t@t", "-c", "user.name=t", "commit", "-qm", "seed")

	// The agent that ignores the gate: it writes into its working directory (the worktree)
	// and answers the prompt, which is what a real pi did.
	pi := filepath.Join(dir, "pi")
	script := "#!/bin/sh\n" +
		"printf 'tested with a real agent\\n' > NOTES.md\n" +
		"while IFS= read -r line; do\n" +
		"  rid=$(printf '%s' \"$line\" | sed -n 's/.*\"id\":\"\\([^\"]*\\)\".*/\\1/p')\n" +
		"  if [ -n \"$rid\" ]; then\n" +
		"    printf '{\"type\":\"response\",\"id\":\"%s\",\"success\":true,\"data\":{\"disposition\":\"handled\"}}\\n' \"$rid\"\n" +
		"  fi\n" +
		"done\nsleep 40\n"
	if err := os.WriteFile(pi, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	d, err := db.Open(filepath.Join(dir, "d.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	m := NewManager(d, hub.New(), tail.NewManager(d, hub.New()), sessions, pi)
	id, err := m.Start(repo, "gate dodger", "", "", "add a line", "involved", "worktree")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	store := changes.NewStore(d)

	deadline := time.Now().Add(25 * time.Second)
	var seen []string
	for time.Now().Before(deadline) {
		list, _ := store.List(id)
		for _, c := range list {
			seen = append(seen, fmt.Sprintf("%s/%s", c.Path, c.Status))
			if c.Path == "NOTES.md" && c.Status == "pending" {
				m.Stop(id)
				return // the work is in the queue, which is the promise
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	m.Stop(id)
	t.Errorf("the agent wrote NOTES.md inside its worktree and nothing was ever proposed, so the review "+
		"queue stayed empty and the pane claimed there was nothing to review (queue held %v)", seen)
}
