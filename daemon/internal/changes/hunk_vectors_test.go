package changes

// Byte-for-byte agreement with the IDE. pidux-ide's diffWorkbench renders its
// preview with its own applyHunks over the SAME hunks the daemon stores, so a
// one-byte disagreement — always at the final newline — means the user
// accepted a preview that is not what landed on disk. These are agent E's
// hand-computed vectors from
// pidux-ide/src/vs/workbench/contrib/pidux/diffWorkbench/hunks.test.ts, run
// through the Go side. Change one side, change the other.

import "testing"

func TestApplyHunksMatchesTheIDERows(t *testing.T) {
	const noNL = "one\ntwo\nthree" // deliberately no trailing newline

	tests := []struct {
		name  string
		base  string
		hunks []Hunk
		sel   []int
		want  string
	}{
		{
			name: "base without a trailing newline stays without one",
			base: noNL,
			hunks: []Hunk{{ID: 0, OldStart: 3, OldLines: 1, NewStart: 3, NewLines: 1,
				Lines: []string{"-three", `\ No newline at end of file`, "+THREE", `\ No newline at end of file`}}},
			sel:  []int{0},
			want: "one\ntwo\nTHREE",
		},
		{
			name: "a proposal that adds the missing final newline is honoured",
			base: noNL,
			hunks: []Hunk{{ID: 0, OldStart: 3, OldLines: 1, NewStart: 3, NewLines: 1,
				Lines: []string{"-three", `\ No newline at end of file`, "+THREE"}}},
			sel:  []int{0},
			want: "one\ntwo\nTHREE\n",
		},
		{
			name:  "an untouched final line keeps the base's missing newline",
			base:  noNL,
			hunks: []Hunk{{ID: 0, OldStart: 1, OldLines: 1, NewStart: 1, NewLines: 1, Lines: []string{"-one", "+ONE"}}},
			sel:   []int{0},
			want:  "ONE\ntwo\nthree",
		},
		{
			name:  "empty base + insertion produces exactly the added bytes",
			base:  "",
			hunks: []Hunk{{ID: 0, OldStart: 0, OldLines: 0, NewStart: 1, NewLines: 2, Lines: []string{"+a", "+b"}}},
			sel:   []int{0},
			want:  "a\nb\n",
		},
		{
			name: "a subset leaves the unselected hunk at base",
			base: "a\nb\nc\nd\n",
			hunks: []Hunk{
				{ID: 0, OldStart: 1, OldLines: 1, NewStart: 1, NewLines: 1, Lines: []string{"-a", "+A"}},
				{ID: 1, OldStart: 4, OldLines: 1, NewStart: 4, NewLines: 1, Lines: []string{"-d", "+D"}},
			},
			sel:  []int{1},
			want: "a\nb\nc\nD\n",
		},
		// agent E's hunks.test.ts:72 and :78 — the two insertion shapes. The
		// -N,0 case is the one git itself rarely emits (it pads context), so
		// nothing but the UI's own vectors exercises it, and the daemon had it
		// wrong: "old_lines: 0" inserts AFTER old_start, not before it.
		{
			name:  "insertion after line 8 (-8,0)",
			base:  "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nten\n",
			hunks: []Hunk{{ID: 3, OldStart: 8, OldLines: 0, NewStart: 9, NewLines: 1, Lines: []string{"+extra"}}},
			sel:   []int{3},
			want:  "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nextra\nnine\nten\n",
		},
		{
			name:  "insertion before the first line of a non-empty file (-0,1)",
			base:  "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nten\n",
			hunks: []Hunk{{ID: 9, OldStart: 0, OldLines: 0, NewStart: 1, NewLines: 1, Lines: []string{"+zero"}}},
			sel:   []int{9},
			want:  "zero\none\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nten\n",
		},
		// git emits "@@ -1 +1 @@" — the count is omitted when it is 1, and a
		// parser that assumes it is always present silently drops every
		// single-line hunk.
		{
			name:  "single-line hunk header without a count",
			base:  "only\n",
			hunks: []Hunk{{ID: 0, OldStart: 1, OldLines: 1, NewStart: 1, NewLines: 1, Lines: []string{"-only", "+ONLY"}}},
			sel:   []int{0},
			want:  "ONLY\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ApplyHunks(tc.hunks, tc.base, tc.sel)
			if err != nil {
				t.Fatalf("ApplyHunks: %v", err)
			}
			if got != tc.want {
				t.Fatalf("preview/apply disagreement with the IDE\n base=%q\n got =%q\n want=%q", tc.base, got, tc.want)
			}
		})
	}
}

// §4: `hunks` omitted or empty means the whole change, which the route
// implements as "write the stored buffer". ApplyHunks itself refuses an empty
// selection rather than guessing, so the two layers must not be confused —
// this pins the boundary E asked about.
func TestApplyHunksRefusesAnEmptySelection(t *testing.T) {
	_, err := ApplyHunks([]Hunk{{ID: 0, OldStart: 1, OldLines: 1, NewStart: 1, NewLines: 1,
		Lines: []string{"-a", "+A"}}}, "a\n", nil)
	if err == nil {
		t.Fatal("ApplyHunks accepted an empty selection; the route layer is the only thing that means 'whole buffer'")
	}
	if _, err := ApplyHunks([]Hunk{{ID: 0}}, "a\n", []int{7}); err == nil {
		t.Fatal("an unknown hunk id must be an error, not a silent no-op")
	}
}
