package changes

import (
	"strings"
	"testing"
)

// Hunks are computed by the daemon ONLY, via `git diff --no-index`. These
// tests pin the header parsing and the byte-exact reconstruction, because the
// numbers stored here are the numbers the UI shows and `apply` consumes.

func TestParseHunkHeaders(t *testing.T) {
	in := strings.Join([]string{
		"diff --git a/base b/proposed",
		"index b64b08c..6f9d749 100644",
		"--- a/base",
		"+++ b/proposed",
		"@@ -1,5 +1,5 @@",
		" a",
		"-b",
		"+B",
		" c",
		" d",
		"@@ -15,6 +15,6 @@",
		" o",
		" p",
		" q",
		"-r",
		"+R",
		" s",
		" t",
		"",
	}, "\n")

	hs := ParseHunks(in)
	if len(hs) != 2 {
		t.Fatalf("want 2 hunks, got %d: %+v", len(hs), hs)
	}
	if hs[0].ID != 0 || hs[0].OldStart != 1 || hs[0].OldLines != 5 || hs[0].NewStart != 1 || hs[0].NewLines != 5 {
		t.Errorf("hunk0 header: %+v", hs[0])
	}
	if hs[1].ID != 1 || hs[1].OldStart != 15 || hs[1].OldLines != 6 || hs[1].NewStart != 15 || hs[1].NewLines != 6 {
		t.Errorf("hunk1 header: %+v", hs[1])
	}
	if len(hs[0].Lines) != 5 || hs[0].Lines[1] != "-b" || hs[0].Lines[2] != "+B" {
		t.Errorf("hunk0 body: %q", hs[0].Lines)
	}
}

// git omits ",count" when the count is 1 — "@@ -1 +1 @@" — which used to be
// parsed as count 0, silently dropping the whole hunk's worth of lines.
func TestParseHunkSingleLineCounts(t *testing.T) {
	hs := ParseHunks("@@ -1 +1 @@\n-x\n+y\n")
	if len(hs) != 1 {
		t.Fatalf("want 1 hunk, got %d", len(hs))
	}
	if hs[0].OldLines != 1 || hs[0].NewLines != 1 {
		t.Errorf("omitted count must mean 1: %+v", hs[0])
	}
}

func TestParseHunkNoNewlineMarkerKept(t *testing.T) {
	hs := ParseHunks("@@ -1,2 +1,2 @@\n x\n-y\n\\ No newline at end of file\n+Z\n\\ No newline at end of file\n")
	if len(hs) != 1 {
		t.Fatalf("want 1 hunk, got %d", len(hs))
	}
	if hs[0].OldLines != 2 || hs[0].NewLines != 2 {
		t.Errorf("counts: %+v", hs[0])
	}
	if want := []string{" x", "-y", `\ No newline at end of file`, "+Z", `\ No newline at end of file`}; len(hs[0].Lines) != len(want) || strings.Join(hs[0].Lines, "|") != strings.Join(want, "|") {
		t.Errorf("marker must stay in the body (it is part of the diff): %q", hs[0].Lines)
	}
}

func TestComputeHunksCreate(t *testing.T) {
	hs, err := ComputeHunks("", "one\ntwo\nthree\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(hs) != 1 {
		t.Fatalf("create must be one hunk, got %d", len(hs))
	}
	h := hs[0]
	if h.OldStart != 0 || h.OldLines != 0 || h.NewStart != 1 || h.NewLines != 3 {
		t.Errorf("create header: %+v", h)
	}
	if strings.Join(h.Lines, "|") != "+one|+two|+three" {
		t.Errorf("create body: %q", h.Lines)
	}
}

func TestComputeHunksDelete(t *testing.T) {
	hs, err := ComputeHunks("one\ntwo\n", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(hs) != 1 || hs[0].OldStart != 1 || hs[0].OldLines != 2 || hs[0].NewLines != 0 {
		t.Fatalf("delete: %+v", hs)
	}
	if hs[0].Lines[0] != "-one" || hs[0].Lines[1] != "-two" {
		t.Errorf("delete body: %q", hs[0].Lines)
	}
}

// Two edits 16 lines apart must stay two hunks (unified=3 context), numbered
// 0 and 1 in file order.
func TestComputeHunksTwoSeparatedEdits(t *testing.T) {
	base := lines(20, "")
	proposed := lines(20, "")
	proposed[1] = "B"
	proposed[17] = "R"
	hs, err := ComputeHunks(strings.Join(base, "\n")+"\n", strings.Join(proposed, "\n")+"\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(hs) != 2 {
		t.Fatalf("want 2 separated hunks, got %d: %+v", len(hs), hs)
	}
	if hs[0].ID != 0 || hs[1].ID != 1 {
		t.Errorf("ids must be 0,1 in file order: %+v %+v", hs[0], hs[1])
	}
	if hs[0].OldStart != 1 || hs[1].OldStart != 15 {
		t.Errorf("starts: %+v %+v", hs[0], hs[1])
	}
}

// Identical buffers produce no hunks (git exits 0), which the store maps to a
// no-op change rather than an error.
func TestComputeHunksIdentical(t *testing.T) {
	hs, err := ComputeHunks("same\n", "same\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(hs) != 0 {
		t.Fatalf("want none, got %+v", hs)
	}
}

// Whole-buffer apply must hand back the stored buffer verbatim — no hunk
// math, no invented trailing newline, and nothing the client can steer.
func TestApplyWholeBufferIsNotHunkMath(t *testing.T) {
	c := &Change{Content: strPtr("brand new\n")}
	got, err := c.Apply("whatever\n", nil)
	if err != nil || got != "brand new\n" {
		t.Errorf("got %q err %v", got, err)
	}
	c = &Change{Content: strPtr("no trailing newline")}
	if got, _ := c.Apply("whatever\n", nil); got != "no trailing newline" {
		t.Errorf("trailing newline must not be invented: %q", got)
	}
	// delete carries no buffer; the caller unlinks instead of writing
	if got, err := (&Change{}).Apply("whatever\n", nil); err != nil || got != "" {
		t.Errorf("delete: %q %v", got, err)
	}
}

// The regression this package lives for: applying a SUBSET of hunks must
// reproduce exactly the bytes a normal patch run would produce — no dropped
// context, no invented trailing newline, no reordering.
func TestApplySubsetExactBytes(t *testing.T) {
	base := lines(20, "")
	proposed := lines(20, "")
	proposed[1] = "B"
	proposed[17] = "R"
	baseStr := strings.Join(base, "\n") + "\n"
	propStr := strings.Join(proposed, "\n") + "\n"

	hs, err := ComputeHunks(baseStr, propStr)
	if err != nil {
		t.Fatal(err)
	}
	c := &Change{Hunks: hs}

	// whole buffer, via the hunk path this time (both hunks selected)
	if got, err := c.Apply(baseStr, []int{0, 1}); err != nil || got != propStr {
		t.Fatalf("both hunks: %q err %v", got, err)
	}
	// hunk 1 only — everything else must be byte-identical to base
	want := strings.Join(func() []string {
		out := lines(20, "")
		out[17] = "R"
		return out
	}(), "\n") + "\n"
	if got, err := c.Apply(baseStr, []int{1}); err != nil || got != want {
		t.Errorf("subset {1}:\n got %q\nwant %q\nerr %v", got, want, err)
	}
	// hunk 0 only
	want = strings.Join(func() []string {
		out := lines(20, "")
		out[1] = "B"
		return out
	}(), "\n") + "\n"
	if got, err := c.Apply(baseStr, []int{0}); err != nil || got != want {
		t.Errorf("subset {0}:\n got %q\nwant %q\nerr %v", got, want, err)
	}
	// unsorted input still lands in file order
	if got, err := c.Apply(baseStr, []int{1, 0}); err != nil || got != propStr {
		t.Errorf("unsorted subset: %q err %v", got, err)
	}
	// an unknown hunk id is refused, not ignored
	if _, err := c.Apply(baseStr, []int{7}); err == nil {
		t.Error("unknown hunk id must error")
	}
}

// A file whose last line has no newline is where naive line-joining breaks.
func TestApplySubsetKeepsMissingFinalNewline(t *testing.T) {
	base := "x\ny"
	proposed := "x\nZ"
	hs, err := ComputeHunks(base, proposed)
	if err != nil {
		t.Fatal(err)
	}
	c := &Change{Hunks: hs}
	got, err := c.Apply(base, []int{0})
	if err != nil {
		t.Fatal(err)
	}
	if got != "x\nZ" {
		t.Errorf("got %q, want %q", got, "x\nZ")
	}
	// and the reverse direction (adding the newline back)
	hs, err = ComputeHunks(proposed, base)
	if err != nil {
		t.Fatal(err)
	}
	c = &Change{Hunks: hs}
	got, err = c.Apply(proposed, []int{0})
	if err != nil {
		t.Fatal(err)
	}
	if got != "x\ny" {
		t.Errorf("got %q, want %q", got, "x\ny")
	}
}

func TestApplyRejectsCorruptHunkBody(t *testing.T) {
	// Header promises 5 old lines, body carries 2 — the row was tampered with
	// (or git changed its mind); applying it would silently corrupt the file.
	c := &Change{Hunks: []Hunk{{ID: 0, OldStart: 1, OldLines: 5, NewStart: 1, NewLines: 1, Lines: []string{"-a", "-b"}}}}
	if _, err := c.Apply("a\nb\nc\nd\ne\n", []int{0}); err == nil {
		t.Fatal("corrupt hunk must error")
	}
}

func lines(n int, _ string) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = string(rune('a'+i%26)) + itoa(i+1)
	}
	return out
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
