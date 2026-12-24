/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See License.txt in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package hosted

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
	"github.com/jbutlerdev/pidux/daemon/internal/tail"
)

// Where pi puts its session jsonl is not a convention the daemon gets to invent. pi reads
// PI_CODING_AGENT_SESSION_DIR (pi --help: "Directory for session storage and lookup"), and
// the daemon tails the directory it was configured with. If the child is never told, pi
// writes to its own default and the daemon watches an empty tree: the row says RUNNING, the
// transcript stays empty, and nothing ever arrives. Every test that spawned the scripted
// agent passed, because the scripted agent reads the variable the tests gave it and not the
// one pi reads. Found by running the packaged app against the machine's own pi.
func TestHostedChildIsToldWherePiWritesItsSessions(t *testing.T) {
	dir := t.TempDir()
	sessions := filepath.Join(dir, "sessions")
	cwd := filepath.Join(dir, "repo")
	if err := os.MkdirAll(sessions, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}

	envFile := filepath.Join(dir, "child.env")
	// A child that reports its own environment and then stays alive long enough to be
	// measured. It answers no RPC, which is fine: the environment is on disk by then.
	pi := filepath.Join(dir, "pi")
	script := "#!/bin/sh\nenv > " + envFile + "\nsleep 5\n"
	if err := os.WriteFile(pi, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	d, err := db.Open(filepath.Join(dir, "d.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	m := NewManager(d, hub.New(), tail.NewManager(d, hub.New()), sessions, pi)
	id, err := m.Start(cwd, "env probe", "", "", "", "", ""); if err != nil {
		t.Fatalf("Start: %v", err)
	}

	env := waitForFile(t, envFile)
	if !strings.Contains(env, "PI_CODING_AGENT_SESSION_DIR="+sessions+"\n") {
		t.Errorf("the child was not told where pi writes sessions; the daemon tails %s and would have found nothing there.\nchild env was:\n%s",
			sessions, env)
	}
	// The scripted agent the e2e suite uses reads its own variable, and both must be set or
	// the suite's own hosted tests stop producing transcripts.
	if !strings.Contains(env, "PI_SESSIONS_DIR="+sessions+"\n") {
		t.Errorf("the scripted agent's variable went missing; the e2e suite's hosted sessions would write where the daemon does not look")
	}
	m.Stop(id)
}

func waitForFile(t *testing.T, path string) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil && len(b) > 0 {
			return string(b)
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("%s never appeared — the child never ran", path)
	return ""
}
