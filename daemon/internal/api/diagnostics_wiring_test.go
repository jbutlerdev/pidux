/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See License.txt in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/jbutlerdev/pidux/daemon/internal/config"
	"github.com/jbutlerdev/pidux/daemon/internal/cron"
	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"github.com/jbutlerdev/pidux/daemon/internal/hosted"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
	"github.com/jbutlerdev/pidux/daemon/internal/namegen"
	"github.com/jbutlerdev/pidux/daemon/internal/tail"
)

// fakeDiagSource is the LSP multiplexer as the prompt path sees it: an answer from memory, no child
// process, and a record of whether anyone asked.
type fakeDiagSource struct {
	asked []string
}

func (f *fakeDiagSource) DiagnosticsForCwd(cwd string) ([]hosted.Diagnostic, error) {
	f.asked = append(f.asked, cwd)
	return []hosted.Diagnostic{{File: filepath.Join(cwd, "main.go"), Line: 3, Col: 1, Severity: 1, Message: "undefined: x"}}, nil
}

// The fold is only worth having if the server that main() builds asks the language server on the
// way to the agent. It did not: the fold had its own tests, passed them, and every prompt still
// left blind, because SetDiagnosticsSource was never called. That is a wiring question, and no test
// of the fold itself can answer it — so this one asks a server built the production way.
func TestServerAsksTheLanguageServerBeforeAPromptReachesTheAgent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home) // hosted worktrees and the session dir hang off $HOME
	dir := t.TempDir()
	d, err := db.Open(filepath.Join(dir, "pidux.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	h := hub.New()
	tails := tail.NewManager(d, h)
	// /bin/false as pi: the prompt path is what is under test, and it folds before it writes, so a
	// child that dies immediately still exercises the order a real prompt travels in.
	hm := hosted.NewManager(d, h, tails, filepath.Join(dir, "pi-sessions"), "/bin/false")
	cfg := &config.Config{Token: "sekret", DBPath: filepath.Join(dir, "pidux.db"), SessionsDir: filepath.Join(dir, "pi-sessions"), FSRoots: []string{dir}}
	s := New(cfg, d, h, tails, hm, namegen.New("", ""), cron.NewStore(d), os.DirFS(dir))
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)

	body, _ := json.Marshal(map[string]any{"cwd": dir, "name": "blind"})
	req, _ := http.NewRequest("POST", ts.URL+"/api/sessions", bytes.NewReader(body))
	req.Header.Set("authorization", "Bearer sekret")
	req.Header.Set("content-type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var created struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(res.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	if created.ID == "" {
		t.Fatalf("no session id was returned (status %d) — the test cannot aim a prompt", res.StatusCode)
	}

	// Asked of the server as New() built it, before this test substitutes its own source: this is
	// the assertion that fails when the wiring line in server.go goes missing, which is the bug this
	// file exists for.
	if !s.hosted.DiagnosticsWired() {
		t.Fatal("a server built the production way has no diagnostics source — New() must hand the hosted manager the LSP pool, or every prompt reaches the agent blind")
	}
	src := &fakeDiagSource{}
	s.hosted.SetDiagnosticsSource(src)
	// The child is /bin/false, so the write itself is expected to fail. That is past the point of
	// interest: the fold runs first, and what is being judged here is whether anyone asked.
	if _, err := s.hosted.Prompt(created.ID, "does it compile", ""); err == nil {
		t.Log("the /bin/false child accepted a prompt, which it should not have — harmless for this test")
	}
	if len(src.asked) == 0 {
		t.Fatal("the prompt went out blind: nothing consulted the language server, so the agent was handed the sentence and nothing it already knew was wrong")
	}
	if src.asked[0] != dir {
		t.Errorf("diagnostics were asked for %q, want the session's own project %q — asking for another directory would hand the agent someone else's errors", src.asked[0], dir)
	}
}
