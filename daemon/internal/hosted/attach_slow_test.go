/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See License.txt in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package hosted

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
	"github.com/jbutlerdev/pidux/daemon/internal/tail"
)

// pi creates its jsonl when the first turn lands — after it has loaded a model and had that
// model answer. On a warm box that is a few seconds; on a cold one, or with a model that
// thinks, it is tens of seconds. attachTail used to stop looking after 20 s, and a session
// whose transcript appeared after that never streamed at all: the row stayed RUNNING with
// nothing under it. Measured on the beta laptop against its own pi, where the first turn
// took long enough to fall on the wrong side of that deadline.
func TestTranscriptIsAttachedEvenWhenTheFirstTurnIsSlow(t *testing.T) {
	dir := t.TempDir()
	sessions := filepath.Join(dir, "sessions")
	cwd := filepath.Join(dir, "repo")
	for _, d := range []string{sessions, cwd} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// The child answers no RPC and stays quiet past the grace period the code used to
	// carry, then writes the file pi would have written, where pi would have written it.
	// Its session id is argv 4 (--mode rpc --session-id <id>) because only pi gets told.
	proj := mangle(cwd)
	pi := filepath.Join(dir, "pi")
	script := fmt.Sprintf("#!/bin/sh\nid=$4\nsleep 24\nmkdir -p \"$PI_CODING_AGENT_SESSION_DIR/%s\"\n"+
		"printf '%%s\\n' '{\"type\":\"message\",\"message\":{\"role\":\"user\",\"content\":\"hi\"}}' "+
		"> \"$PI_CODING_AGENT_SESSION_DIR/%s/2026_$id.jsonl\"\nsleep 40\n", proj, proj)
	if err := os.WriteFile(pi, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	d, err := db.Open(filepath.Join(dir, "d.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	m := NewManager(d, hub.New(), tail.NewManager(d, hub.New()), sessions, pi)
	id, err := m.Start(cwd, "slow first turn", "", "", "", "", "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	deadline := time.Now().Add(50 * time.Second)
	for time.Now().Before(deadline) {
		if s, _ := d.GetSession(id); s != nil && s.SessionFile != nil {
			m.Stop(id)
			return // the transcript was found, however long pi took to write it
		}
		time.Sleep(250 * time.Millisecond)
	}
	m.Stop(id)
	t.Errorf("the transcript was never attached: attachTail gave up before pi's first turn arrived, "+
		"so the pane would show a running session with no turns under it (sessions dir %s, project dir %s)",
		sessions, proj)
}

// The layout above is only half the story. pi's own --session-dir / PI_CODING_AGENT_SESSION_DIR
// is documented as "directory for session storage and lookup" — pi treats it as the directory
// for the project it was started in and writes the jsonl straight into it, with no project
// subdirectory. The daemon's tail and sweep assume the layout of pi's default
// (~/.pi/agent/sessions/<mangled cwd>/), which nests. Hand pi a configured directory and the
// transcript lands one level up, where nothing is looking: the turns still stream over RPC, so
// the pane even looks alive for a while, but session_file stays null, nothing is resumable and
// the record is not durable. Seen against the machine's own pi on the beta laptop.
func TestTranscriptIsFoundInPiOwnSessionDirectory(t *testing.T) {
	dir := t.TempDir()
	sessions := filepath.Join(dir, "sessions")
	cwd := filepath.Join(dir, "repo")
	for _, d := range []string{sessions, cwd} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	pi := filepath.Join(dir, "pi")
	script := "#!/bin/sh\nid=$4\n" +
		"printf '%s\\n' '{\"type\":\"message\",\"message\":{\"role\":\"user\",\"content\":\"hi\"}}' " +
		"> \"$PI_CODING_AGENT_SESSION_DIR/2026_$id.jsonl\"\nsleep 40\n"
	if err := os.WriteFile(pi, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	d, err := db.Open(filepath.Join(dir, "d.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	m := NewManager(d, hub.New(), tail.NewManager(d, hub.New()), sessions, pi)
	id, err := m.Start(cwd, "project scoped dir", "", "", "", "", "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if s, _ := d.GetSession(id); s != nil && s.SessionFile != nil {
			m.Stop(id)
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	m.Stop(id)
	t.Errorf("pi wrote its transcript into the directory it was given, and the daemon did not find it "+
		"(it only looks under %s/<mangled cwd>/), so the row keeps session_file null and the session cannot be resumed",
		sessions)
}
