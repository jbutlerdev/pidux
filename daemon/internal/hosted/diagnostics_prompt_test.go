/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See License.txt in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package hosted

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
	"github.com/jbutlerdev/pidux/daemon/internal/tail"
)

// Requirements I6: a person's prompt has to carry what the language server
// currently believes is wrong in that session's project. The fold is pure, so
// its shape is pinned here rather than through a child process, and it is
// asserted EXACTLY (not "contains") — a model reads this text, so the layout is
// the contract, and a silent reformat is a silent behaviour change.

func diag(file string, sev, line, col int, msg string) Diagnostic {
	return Diagnostic{File: file, Severity: sev, Line: line, Col: col, Message: msg}
}

func TestFoldDiagnosticsShape(t *testing.T) {
	const cwd = "/repo"

	// capLines builds the expected body for a run that hits the cap.
	capLines := func(n int) string {
		var b strings.Builder
		for i := 1; i <= n; i++ {
			b.WriteString("//   f.go:" + strconv.Itoa(i) + ":1: error: m\n")
		}
		return b.String()
	}
	many := func(n int) []Diagnostic {
		var ds []Diagnostic
		for i := 0; i < n; i++ {
			ds = append(ds, diag("/repo/f.go", 1, i+1, 1, "m"))
		}
		return ds
	}

	tests := []struct {
		name   string
		prompt string
		cwd    string
		diags  []Diagnostic
		want   string
	}{
		{
			// Nothing to add ⇒ the prompt leaves the daemon byte-identical. That
			// identity is the whole "nothing changes when there is nothing to
			// say" guarantee, so it is compared, not sampled.
			name:   "no diagnostics is the input, unchanged",
			prompt: "fix the build",
			cwd:    cwd,
			diags:  nil,
			want:   "fix the build",
		},
		{
			name:   "one diagnostic takes the spec shape",
			prompt: "fix the build",
			cwd:    cwd,
			diags:  []Diagnostic{diag("/repo/src/a.ts", 1, 12, 4, "Cannot find name 'x'.")},
			want: "<PRE>\nfix the build\n" +
				"// Diagnostics:\n" +
				"//   src/a.ts:12:4: error: Cannot find name 'x'.\n" +
				"<SUF>",
		},
		{
			name:   "severity orders before file, then position; outside the cwd stays absolute",
			prompt: "p",
			cwd:    cwd,
			diags: []Diagnostic{
				diag("/repo/z.go", 2, 1, 1, "w1"),
				diag("/repo/a.go", 3, 1, 1, "i1"),
				diag("/etc/other.go", 1, 9, 2, "e1"),
				diag("/repo/a.go", 1, 5, 1, "e2"),
				diag("/repo/a.go", 1, 2, 8, "e3"),
			},
			want: "<PRE>\np\n" +
				"// Diagnostics:\n" +
				// Sorted by what the model reads: the displayed path, so the
				// absolute one sorts with the others instead of in a block of its
				// own that matches nothing on screen.
				"//   /etc/other.go:9:2: error: e1\n" +
				"//   a.go:2:8: error: e3\n" +
				"//   a.go:5:1: error: e2\n" +
				"//   z.go:1:1: warning: w1\n" +
				"//   a.go:1:1: info: i1\n" +
				"<SUF>",
		},
		{
			name:   "an empty message is skipped, not printed",
			prompt: "p",
			cwd:    cwd,
			diags: []Diagnostic{
				diag("/repo/a.go", 1, 1, 1, ""),
				diag("/repo/b.go", 1, 2, 3, "   \n\t "),
				diag("/repo/c.go", 2, 4, 5, "real"),
			},
			want: "<PRE>\np\n" +
				"// Diagnostics:\n" +
				"//   c.go:4:5: warning: real\n" +
				"<SUF>",
		},
		{
			name:   "every diagnostic empty leaves the prompt untouched",
			prompt: "p",
			cwd:    cwd,
			diags:  []Diagnostic{diag("/repo/a.go", 1, 1, 1, "  \n ")},
			want:   "p",
		},
		{
			name:   "over the cap is truncated, and the cap is stated",
			prompt: "p",
			cwd:    cwd,
			diags:  many(MaxPromptDiagnostics + 5),
			want:   "<PRE>\np\n// Diagnostics:\n" + capLines(MaxPromptDiagnostics) + "//   5 more omitted (cap 40)\n<SUF>",
		},
		{
			name:   "exactly at the cap is not truncated",
			prompt: "p",
			cwd:    cwd,
			diags:  many(MaxPromptDiagnostics),
			want:   "<PRE>\np\n// Diagnostics:\n" + capLines(MaxPromptDiagnostics) + "<SUF>",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := foldDiagnostics(tc.prompt, tc.cwd, tc.diags); got != tc.want {
				t.Errorf("foldDiagnostics() =\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
}

// A multi-line LSP message must not break out of the comment block it is
// folded into — the shape above is what a model is promised.
func TestFoldDiagnosticsKeepsMultiLineMessageInsideTheBlock(t *testing.T) {
	got := foldDiagnostics("p", "/repo", []Diagnostic{diag("/repo/a.go", 1, 1, 1, "line one\nline two")})
	want := "<PRE>\np\n// Diagnostics:\n//   a.go:1:1: error: line one line two\n<SUF>"
	if got != want {
		t.Errorf("got %q want %q", got, want)
	}
}

// --- the fold reaches the child --------------------------------------------

type stubSource struct {
	byCwd map[string][]Diagnostic
	err   error
}

func (s *stubSource) DiagnosticsForCwd(cwd string) ([]Diagnostic, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.byCwd[cwd], nil
}

// launchChild is the scripted-agent harness the hosted tests already use: a
// /bin/sh script standing in for pi. It appends every line the daemon writes to
// its stdin to a file, which is exactly the byte stream pi would read.
func launchChild(t *testing.T, dir string) (sessions, cwd, gotFile, pi string) {
	t.Helper()
	sessions = filepath.Join(dir, "sessions")
	cwd = filepath.Join(dir, "repo")
	gotFile = filepath.Join(dir, "child.stdin")
	if err := os.MkdirAll(sessions, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	// Reads the RPC lines the daemon writes and keeps them; answers none of them,
	// so nothing but the write itself matters here.
	script := "#!/bin/sh\nwhile IFS= read -r line; do printf '%s\\n' \"$line\" >> " + gotFile + "; done\nsleep 30\n"
	pi = filepath.Join(dir, "pi")
	if err := os.WriteFile(pi, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return
}

// promptLine reads back the prompt record the daemon wrote to the child.
func promptLine(t *testing.T, gotFile string) string {
	t.Helper()
	raw := waitForFile(t, gotFile)
	for _, line := range strings.Split(raw, "\n") {
		var rec struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		}
		if json.Unmarshal([]byte(line), &rec) != nil || rec.Type != "prompt" {
			continue
		}
		return rec.Message
	}
	t.Fatalf("no prompt record reached the child; it read:\n%s", raw)
	return ""
}

func newMgr(t *testing.T, sessions, pi, dir string) *Manager {
	t.Helper()
	d, err := db.Open(filepath.Join(dir, "d.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return NewManager(d, hub.New(), tail.NewManager(d, hub.New()), sessions, pi)
}

// The fold only matters if it is in the bytes pi actually reads. Asserting on
// foldDiagnostics alone would still pass if Prompt folded into a local copy, so
// this drives a real child and reads back its stdin.
func TestDiagnosticsReachTheChildOnThePromptPath(t *testing.T) {
	dir := t.TempDir()
	sessions, cwd, gotFile, pi := launchChild(t, dir)
	m := newMgr(t, sessions, pi, dir)
	m.SetDiagnosticsSource(&stubSource{byCwd: map[string][]Diagnostic{
		cwd: {diag(filepath.Join(cwd, "src/a.ts"), 1, 12, 4, "Cannot find name 'x'.")},
	}})

	id, err := m.Start(cwd, "folded", "", "", "fix the build", "", "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer m.Stop(id)

	got := promptLine(t, gotFile)
	want := "<PRE>\nfix the build\n// Diagnostics:\n//   src/a.ts:12:4: error: Cannot find name 'x'.\n<SUF>"
	if got != want {
		t.Fatalf("the child read\n%q\nwant\n%q", got, want)
	}
}

// The other half of the promise: with nothing to add — no source wired, a
// source holding nothing for this session's cwd, a lookup that errored, or
// nothing printable — the prompt the child reads must be exactly what the
// person typed. This is the guard against the fold ever emitting an empty
// <PRE>/<SUF> pair.
func TestPromptIsUntouchedWhenThereIsNothingToFold(t *testing.T) {
	tests := []struct {
		name string
		src  func(cwd string) DiagnosticsSource
	}{
		{name: "no diagnostics source wired", src: func(string) DiagnosticsSource { return nil }},
		{name: "the LSP holds nothing for this cwd", src: func(string) DiagnosticsSource {
			return &stubSource{byCwd: map[string][]Diagnostic{}}
		}},
		{name: "the LSP lookup errored", src: func(string) DiagnosticsSource {
			return &stubSource{err: os.ErrNotExist}
		}},
		{name: "every held diagnostic is unprintable", src: func(cwd string) DiagnosticsSource {
			return &stubSource{byCwd: map[string][]Diagnostic{cwd: {diag(filepath.Join(cwd, "x.go"), 1, 1, 1, "  ")}}}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			sessions, cwd, gotFile, pi := launchChild(t, dir)
			m := newMgr(t, sessions, pi, dir)
			if src := tc.src(cwd); src != nil {
				m.SetDiagnosticsSource(src)
			}
			id, err := m.Start(cwd, "plain", "", "", "fix the build", "", "")
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			defer m.Stop(id)
			if got := promptLine(t, gotFile); got != "fix the build" {
				t.Errorf("the child read %q, want the prompt byte-identical to what was typed", got)
			}
		})
	}
}

// pi runs extension commands, prompt templates and skills itself over the
// prompt channel and Prompt's own contract says that text goes through
// verbatim; a diagnostics block appended to "/skill:name" would become part of
// its arguments.
func TestSlashCommandIsNotEnriched(t *testing.T) {
	dir := t.TempDir()
	sessions, cwd, gotFile, pi := launchChild(t, dir)
	m := newMgr(t, sessions, pi, dir)
	m.SetDiagnosticsSource(&stubSource{byCwd: map[string][]Diagnostic{
		cwd: {diag(filepath.Join(cwd, "a.ts"), 1, 1, 1, "boom")},
	}})
	id, err := m.Start(cwd, "cmd", "", "", "/skill:review", "", "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer m.Stop(id)
	if got := promptLine(t, gotFile); got != "/skill:review" {
		t.Errorf("a slash command reached the child enriched: %q", got)
	}
}
