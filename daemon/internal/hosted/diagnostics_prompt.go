/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See License.txt in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package hosted

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// Requirements I6: the prompt a person types is handed to the agent blind — it
// never carried what the language server already knows is wrong in that
// session's project, so the agent re-discovered a missing semicolon by running
// the build. The fold below is the whole enrichment, kept pure so its shape is
// testable without a child process.

// Diagnostic is one publishDiagnostics entry in the shape the fold prints.
// Line/Col are 1-based: the lsp package converts the wire format's 0-based
// range at the door, so everything downstream — this fold, its tests, the
// model — reads the numbering a person sees in an editor.
type Diagnostic struct {
	File     string // absolute path; the fold shortens it relative to the session cwd
	Line     int    // 1-based
	Col      int    // 1-based
	Severity int    // LSP numbering: 1 error, 2 warning, 3 info, 4 hint
	Message  string
}

// DiagnosticsSource is the slice of the LSP multiplexer the prompt path needs.
// It is an interface rather than a *lsp.Pool because lsp already imports this
// package — naming the concrete type here would be an import cycle.
//
// Implementations must answer from memory: this is called on the way to a
// person's prompt, and a prompt must never be delayed by a language server.
type DiagnosticsSource interface {
	DiagnosticsForCwd(cwd string) ([]Diagnostic, error)
}

// SetDiagnosticsSource wires the LSP pool into the prompt fold. Left unset (the
// default until the server wires it), prompts go out exactly as they always
// did.
func (m *Manager) SetDiagnosticsSource(s DiagnosticsSource) { m.diags = s }

// DiagnosticsWired reports whether the prompt fold has a source at all. It exists because a fold
// that is never called is indistinguishable from one that is: the wiring test asks this before it
// substitutes its own source, which is the only way that test can fail.
func (m *Manager) DiagnosticsWired() bool { return m.diags != nil }

// MaxPromptDiagnostics bounds what is folded into a prompt. A project with a
// broken build config publishes thousands; the model gets the worst of them and
// a count of what was left out rather than 200 KB of noise.
const MaxPromptDiagnostics = 40

// foldDiagnostics wraps the person's prompt in the spec's
// `<PRE> … // Diagnostics: … <SUF>` shape (docs/pidux-ide-requirements.md I6)
// with the current diagnostics as a comment block.
//
// WHY this exact rendering: the tags and the `// Diagnostics:` marker are the
// spec's, and the tag names stay as written — the deviation table renames only
// the FIM completion tags (<fim_prefix>, a different prompt the client sends to
// a completion endpoint), and the contract is the arbiter, so nothing here says
// to rename these. The spec is silent on everything else, and the smallest
// thing that reads well to a model is an editor-style line per diagnostic
// (path:line:col: severity: message) inside one comment block, ordered worst
// first so the cap bites the hints.
//
// It returns the prompt untouched — byte-identical — whenever there is nothing
// to say: that identity is the "never change today's behaviour for nothing"
// guarantee, and the tests pin it.
func foldDiagnostics(prompt, cwd string, diags []Diagnostic) string {
	if prompt == "" || len(diags) == 0 {
		return prompt
	}
	// Collapsed to one line first: an LSP message may carry newlines, and a
	// continuation line without the `//` marker would break out of the block.
	// Anything left empty after that says nothing, so it is skipped rather than
	// printed as a blank bullet.
	keep := make([]Diagnostic, 0, len(diags))
	for _, d := range diags {
		d.Message = strings.Join(strings.Fields(d.Message), " ")
		if d.Message == "" {
			continue
		}
		// Shortened once here rather than at print time, so the "then file" half of
		// the ordering is over the path the model actually reads — sorting on the
		// absolute path while printing a relative one groups nothing.
		d.File = relPath(cwd, d.File)
		keep = append(keep, d)
	}
	if len(keep) == 0 {
		return prompt
	}
	slices.SortStableFunc(keep, func(a, b Diagnostic) int {
		if a.Severity != b.Severity {
			return a.Severity - b.Severity
		}
		if a.File != b.File {
			return strings.Compare(a.File, b.File)
		}
		if a.Line != b.Line {
			return a.Line - b.Line
		}
		return a.Col - b.Col
	})
	omitted := 0
	if len(keep) > MaxPromptDiagnostics {
		omitted = len(keep) - MaxPromptDiagnostics
		keep = keep[:MaxPromptDiagnostics]
	}

	var b strings.Builder
	b.WriteString("<PRE>\n")
	b.WriteString(prompt)
	b.WriteString("\n// Diagnostics:\n")
	for _, d := range keep {
		fmt.Fprintf(&b, "//   %s:%d:%d: %s: %s\n", d.File, d.Line, d.Col, severityName(d.Severity), d.Message)
	}
	if omitted > 0 {
		fmt.Fprintf(&b, "//   %d more omitted (cap %d)\n", omitted, MaxPromptDiagnostics)
	}
	b.WriteString("<SUF>")
	return b.String()
}

func severityName(sev int) string {
	switch sev {
	case 1:
		return "error"
	case 2:
		return "warning"
	case 3:
		return "info"
	case 4:
		return "hint"
	}
	return "diagnostic"
}

// relPath prints a path the way the person sees it in their own project tree;
// a diagnostic outside the session's directory keeps its absolute path, which
// is still the most informative thing to show.
func relPath(cwd, file string) string {
	if cwd == "" || file == "" {
		return file
	}
	if r, err := filepath.Rel(cwd, file); err == nil && r != ".." && !strings.HasPrefix(r, "../") {
		return r
	}
	return file
}
