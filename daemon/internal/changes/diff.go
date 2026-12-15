package changes

// Unified-diff plumbing for proposed changes (docs/protocol-v2.md §4).
//
// The daemon is the ONLY thing that computes hunks: the numbers stored with a
// row are the numbers the UI shows and `apply` consumes, so a second
// implementation (or a diff library with different context rules) would let
// the two sides disagree. We therefore shell out to the same `git diff
// --no-index --unified=3` everyone else uses and parse its @@ headers — no
// hand-rolled diff algorithm, no new dependency.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Hunk is one contiguous run of changes. Starts are 1-based line numbers in
// the old/new file (0 with 0 lines, as git writes them for a pure insertion
// at the top); Lines is the unified-diff body, "+"/"-"/" " prefixed, with the
// "\ No newline at end of file" markers kept (they are part of the diff and
// decide whether the buffer ends in a newline).
type Hunk struct {
	ID       int      `json:"id"`
	OldStart int      `json:"old_start"`
	OldLines int      `json:"old_lines"`
	NewStart int      `json:"new_start"`
	NewLines int      `json:"new_lines"`
	Lines    []string `json:"lines"`
}

// git omits ",count" when the count is 1 ("@@ -1 +1 @@").
var hunkHeader = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// ParseHunks reads the @@ headers and bodies of a unified diff. Everything
// before the first header (the ---/+++ file lines, index/mode noise) is
// ignored: paths here are temp files, never meaningful.
func ParseHunks(diff string) []Hunk {
	var out []Hunk
	var cur *Hunk
	for _, line := range strings.Split(diff, "\n") {
		if m := hunkHeader.FindStringSubmatch(line); m != nil {
			if cur != nil {
				out = append(out, *cur)
			}
			cur = &Hunk{ID: len(out)}
			cur.OldStart, cur.OldLines = num(m[1], m[2])
			cur.NewStart, cur.NewLines = num(m[3], m[4])
			continue
		}
		if cur == nil || line == "" {
			continue
		}
		cur.Lines = append(cur.Lines, line)
	}
	if cur != nil {
		out = append(out, *cur)
	}
	return out
}

// num parses "<line>" / "<line>,<count>" the way git writes a range: an
// omitted count means 1, NOT 0 — reading it as 0 silently empties the hunk.
func num(line, count string) (int, int) {
	n, _ := strconv.Atoi(line)
	if count == "" {
		return n, 1
	}
	c, _ := strconv.Atoi(count)
	return n, c
}

// ComputeHunks diffs base against proposed with git, in a throwaway
// directory. Equal buffers yield no hunks (git exits 0); a differing pair that
// produces no hunks is refused rather than stored as a silently-empty change
// (that is what binary content looks like to git).
func ComputeHunks(base, proposed string) ([]Hunk, error) {
	dir, err := os.MkdirTemp("", "pidux-diff-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	basePath := filepath.Join(dir, "base")
	newPath := filepath.Join(dir, "proposed")
	// 0600: this can be a buffer the user has not published yet.
	if err := os.WriteFile(basePath, []byte(base), 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(newPath, []byte(proposed), 0o600); err != nil {
		return nil, err
	}
	args := []string{"-c", "core.quotepath=false", "-c", "diff.external=", "diff",
		"--no-index", "--no-color", "--no-ext-diff", "--no-renames", "--unified=3", "--", basePath, newPath}
	cmd := exec.Command("git", args...)
	cmd.Env = append(os.Environ(), "GIT_EXTERNAL_DIFF=", "GIT_ATTR_NOSYSTEM=1", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.Output()
	if err != nil {
		// git exits 1 when the files differ; anything else is a real failure.
		if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 1 {
			_ = ee
		} else {
			stderr := ""
			if ee, ok := err.(*exec.ExitError); ok {
				stderr = string(ee.Stderr)
			}
			return nil, fmt.Errorf("git diff: %w %s", err, stderr)
		}
	}
	hunks := ParseHunks(string(out))
	if len(hunks) == 0 && base != proposed {
		return nil, fmt.Errorf("git produced no hunks (binary content?)")
	}
	return hunks, nil
}

// oneOp is one body line of a hunk: kind is '+', '-' or ' ', text is the
// content without that prefix, and noNL marks the git "\ No newline at end of
// file" trailer belonging to that line.
type oneOp struct {
	kind byte
	text string
	noNL bool
}

// pureInsertion reports a hunk that adds lines and consumes none — "@@ -N,0",
// which is positioned after line N.
func pureInsertion(ops []oneOp) bool {
	for _, o := range ops {
		if o.kind == ' ' || o.kind == '-' {
			return false
		}
	}
	return len(ops) > 0
}

func hunkOps(h Hunk) ([]oneOp, error) {
	var ops []oneOp
	for _, l := range h.Lines {
		if l == "" {
			continue
		}
		switch l[0] {
		case '+', '-', ' ':
			ops = append(ops, oneOp{kind: l[0], text: l[1:]})
		case '\\':
			if len(ops) == 0 {
				return nil, fmt.Errorf(`no-newline marker without a line`)
			}
			ops[len(ops)-1].noNL = true
		default:
			return nil, fmt.Errorf("unexpected diff body line %q", l)
		}
	}
	return ops, nil
}

func lineText(o oneOp) string {
	if o.noNL {
		return o.text
	}
	return o.text + "\n"
}

// ApplyHunks rebuilds the buffer from base by applying exactly the hunks
// named in hunkIDs (in file order, whatever order the client sent). It is a
// pure function of (stored hunks, base bytes) — the caller has already
// verified base's sha256 matches the row's base_sha256, which is what makes
// the context-line checks below a corruption check rather than a race.
//
// Reconstruction is byte-level (lines keep their "\n") precisely so a file
// whose last line has no trailing newline comes back unchanged.
func ApplyHunks(hunks []Hunk, base string, hunkIDs []int) (string, error) {
	if len(hunkIDs) == 0 {
		return "", fmt.Errorf("no hunks selected")
	}
	want := make(map[int]bool, len(hunkIDs))
	for _, id := range hunkIDs {
		want[id] = false
	}
	var sel []Hunk
	for _, h := range hunks {
		if _, ok := want[h.ID]; ok {
			want[h.ID] = true
			sel = append(sel, h)
		}
	}
	for id, seen := range want {
		if !seen {
			return "", fmt.Errorf("unknown hunk id %d", id)
		}
	}
	sort.Slice(sel, func(i, j int) bool { return sel[i].OldStart < sel[j].OldStart })

	baseLines := splitKeepEndings(base)
	var sb strings.Builder
	cursor := 0
	for _, h := range sel {
		ops, err := hunkOps(h)
		if err != nil {
			return "", fmt.Errorf("hunk %d: %w", h.ID, err)
		}
		start := h.OldStart - 1
		if h.OldStart > 0 && pureInsertion(ops) {
			// "@@ -N,0 @@" is a pure insertion AFTER line N (git/patch
			// convention, which the IDE's applyHunks implements and §4
			// documents). Inserting at N-1 silently put the added line one
			// early: the preview the user accepted was not the bytes that
			// landed. Decided from the ops, not the header count, so a hunk
			// lying about old_lines cannot move the insertion point.
			start = h.OldStart
		}
		if start < 0 {
			start = 0 // "@@ -0,0" (pure insertion at the top)
		}
		if start < cursor {
			return "", fmt.Errorf("hunk %d overlaps the previous hunk", h.ID)
		}
		consumed := 0
		for _, o := range ops {
			switch o.kind {
			case ' ', '-':
				if start+consumed >= len(baseLines) {
					return "", fmt.Errorf("hunk %d runs past the end of the file", h.ID)
				}
				if o.kind == ' ' && baseLines[start+consumed] != lineText(o) {
					return "", fmt.Errorf("hunk %d context does not match the file on disk", h.ID)
				}
				consumed++
			}
		}
		if consumed != h.OldLines {
			return "", fmt.Errorf("hunk %d header says %d old lines, body has %d", h.ID, h.OldLines, consumed)
		}
		if start+consumed > len(baseLines) {
			return "", fmt.Errorf("hunk %d runs past the end of the file", h.ID)
		}
		sb.WriteString(strings.Join(baseLines[cursor:start], ""))
		for _, o := range ops {
			if o.kind == '+' || o.kind == ' ' {
				sb.WriteString(lineText(o))
			}
		}
		cursor = start + consumed
	}
	sb.WriteString(strings.Join(baseLines[cursor:], ""))
	return sb.String(), nil
}

func splitKeepEndings(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	for {
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			return append(out, s)
		}
		out = append(out, s[:i+1])
		s = s[i+1:]
		if s == "" {
			return out
		}
	}
}
