/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See License.txt in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package hosted

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jbutlerdev/pidux/daemon/internal/changes"
	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
	"github.com/jbutlerdev/pidux/daemon/internal/tail"
)

// The residue net exists so that work an agent wrote without asking is never invisible. The
// queue is half of that; the other half is that the window in front of the person is *told*.
//
// On the beta laptop the review pane sat empty for a minute against a daemon that was holding
// the change, and a window reload — a fresh hydrate — painted it. That says the row is stored
// and readable and that something between "the daemon broadcast it" and "the pane folded it"
// lost the frame. This test pins the first of those claims from the daemon's own side, over a
// real websocket rather than a call: a client that is connected when the residue is proposed
// is handed a `proposed_change` for it. If this ever fails, the frame never left the process
// and the client code is not where to look.
func TestResidueIsBroadcastToAConnectedClient(t *testing.T) {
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

	// Writes the file, answers the prompt, then sits: the residue check runs when the turn
	// settles, and it must broadcast to whoever is already connected rather than to whoever
	// asks afterwards.
	pi := filepath.Join(dir, "pi")
	script := "#!/bin/sh\n" +
		"printf 'written without asking\\n' > NOTES.md\n" +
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

	h := hub.New()
	m := NewManager(d, h, tail.NewManager(d, h), sessions, pi)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.AddClient(w, r)
	}))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?token="
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dialling the hub: %v", err)
	}
	defer conn.Close()
	// The hub counts a client once the upgrade completes; give the registration a beat so the
	// broadcast cannot slip between the dial and the map write.
	time.Sleep(300 * time.Millisecond)

	id, err := m.Start(repo, "broadcaster", "", "", "add a line", "involved", "worktree")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer m.Stop(id)

	_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	for {
		var frame map[string]any
		if err := conn.ReadJSON(&frame); err != nil {
			t.Fatalf("no proposed_change frame reached a connected client within 30s: %v", err)
		}
		if frame["type"] != "proposed_change" {
			continue
		}
		if frame["session_id"] != id {
			continue
		}
		data, _ := json.Marshal(frame["data"])
		var change struct {
			Path   string `json:"path"`
			Status string `json:"status"`
			ID     string `json:"id"`
			Hunks  []struct {
				OldStart int `json:"old_start"`
				NewStart int `json:"new_start"`
				Lines    any `json:"lines"`
			} `json:"hunks"`
		}
		if err := json.Unmarshal(data, &change); err != nil {
			t.Fatalf("the proposed_change frame carries data nobody can parse: %v (%s)", err, data)
		}
		if change.Path != "NOTES.md" || change.Status != "pending" || change.ID == "" {
			t.Errorf("the frame names %s/%s (id %q); the client needs the row it can offer to accept", change.Path, change.Status, change.ID)
		}
		// The row is not the whole promise. What a person reviews, and what Accept writes, is
		// the hunk list — and a residue proposal reads its base from the disk, which by then
		// already holds the agent's own write, so the diff is empty: the rail lists a change
		// whose Accept is a button that applies nothing.
		if len(change.Hunks) == 0 {
			t.Errorf("the caught change %s carries no hunks, so there is nothing to review and Accept applies nothing (frame: %s)", change.Path, data)
		}
		// The property that matters at the button. Accept reads the file where the person is
		// working (the checkout, still holding what HEAD held), refuses if it no longer matches
		// `base_sha256`, and applies the hunks to what it found. A base taken from the agent's
		// own worktree copy satisfies neither: the CAS fails with "stale" and the queue never
		// drains, which is what Accept did for the whole life of the residue net.
		var full struct {
			BaseSHA256 *string `json:"base_sha256"`
		}
		_ = json.Unmarshal(data, &full)
		// Where Accept will look: the checkout, not the child's worktree. An absent file is the
		// create path, and its CAS expectation is the empty hash rather than the hash of an
		// empty file — the route treats "no base recorded" and "nothing there" as the same
		// answer, and anything else is a change nobody can accept.
		var want string
		if onDisk, err := os.ReadFile(filepath.Join(repo, "NOTES.md")); err == nil {
			want = sha256hexBytes(onDisk)
		}
		if derefOr(full.BaseSHA256, "") != want {
			t.Errorf("Accept would refuse this change as stale: base_sha256 is %q and the file the person is looking at hashes to %q",
				derefOr(full.BaseSHA256, ""), want)
		}
		// And the hunks have to produce the agent's work when applied to what is there.
		out, err := (&changes.Change{Op: "create", Hunks: hunksOf(data)}).Apply(mustRead(repo, "NOTES.md"), allHunks(data))
		if err != nil || out != "written without asking\n" {
			t.Errorf("applying the caught change to the checkout yields %q (err %v), not what the agent wrote", out, err)
		}
		return
	}
}

func sha256hexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return fmt.Sprintf("%x", sum)
}

func derefOr(s *string, or string) string {
	if s == nil {
		return or
	}
	return *s
}

func mustRead(dir, name string) string {
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return ""
	}
	return string(b)
}

func allHunks(data []byte) []int {
	var raw struct {
		Hunks []struct {
			Index int `json:"index"`
		} `json:"hunks"`
	}
	_ = json.Unmarshal(data, &raw)
	ids := make([]int, 0, len(raw.Hunks))
	for i := range raw.Hunks {
		ids = append(ids, i)
	}
	return ids
}

func hunksOf(data []byte) []changes.Hunk {
	var raw struct {
		Hunks []changes.Hunk `json:"hunks"`
	}
	_ = json.Unmarshal(data, &raw)
	return raw.Hunks
}
