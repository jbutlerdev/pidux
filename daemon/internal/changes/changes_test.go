package changes

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jbutlerdev/pidux/daemon/internal/db"
)

// newStore follows the internal/goals pattern: a real sqlite handle from
// db.Open, one session row, and the package's own table.
func newStore(t *testing.T) (*Store, string, string) {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	cwd := t.TempDir()
	if err := d.UpsertSession(&db.Session{
		ID: "s1", Mode: "hosted", Cwd: cwd, Status: "idle",
		CreatedAt: time.Now().Format(time.RFC3339), LastActiveAt: time.Now().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	return NewStore(d), "s1", cwd
}

func write(t *testing.T, cwd, rel, content string) string {
	t.Helper()
	full := filepath.Join(cwd, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return full
}

func TestProposeCreateHasNoBase(t *testing.T) {
	s, sid, cwd := newStore(t)
	c, err := s.Propose(sid, filepath.Join(cwd, "new.txt"), ProposeReq{
		Path: "new.txt", Op: "create", Content: strPtr("hello\nworld\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if c.BaseSHA256 != nil {
		t.Errorf("create must have base_sha256 null, got %v", *c.BaseSHA256)
	}
	if c.Status != "pending" || c.ID == "" || c.CreatedAt == "" {
		t.Errorf("row: %+v", c)
	}
	if len(c.Hunks) != 1 || c.Hunks[0].NewLines != 2 {
		t.Fatalf("hunks: %+v", c.Hunks)
	}
	if c.Content == nil || *c.Content != "hello\nworld\n" {
		t.Errorf("content: %v", c.Content)
	}
}

func TestProposeEditParsesTwoSeparatedHunks(t *testing.T) {
	s, sid, cwd := newStore(t)
	base := strings.Join(lines(20, ""), "\n") + "\n"
	write(t, cwd, "two.txt", base)
	proposed := lines(20, "")
	proposed[1] = "B"
	proposed[17] = "R"
	c, err := s.Propose(sid, filepath.Join(cwd, "two.txt"), ProposeReq{
		Path: "two.txt", Op: "edit", Content: strPtr(strings.Join(proposed, "\n") + "\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if c.BaseSHA256 == nil || *c.BaseSHA256 != sha256Hex(base) {
		t.Fatalf("base_sha256 must be the sha256 of the base buffer, got %v", c.BaseSHA256)
	}
	if len(c.Hunks) != 2 {
		t.Fatalf("want 2 hunks, got %+v", c.Hunks)
	}
}

func TestProposeDeleteStoresNullContent(t *testing.T) {
	s, sid, cwd := newStore(t)
	write(t, cwd, "gone.txt", "a\nb\n")
	c, err := s.Propose(sid, filepath.Join(cwd, "gone.txt"), ProposeReq{Path: "gone.txt", Op: "delete"})
	if err != nil {
		t.Fatal(err)
	}
	if c.Content != nil {
		t.Errorf("delete must have content null, got %q", *c.Content)
	}
	if len(c.Hunks) != 1 || c.Hunks[0].OldLines != 2 {
		t.Fatalf("hunks: %+v", c.Hunks)
	}
}

// The stored hunk ids are the contract's numbers: they must never be
// recomputed (a re-diff after the file moved under us would renumber them and
// break "apply hunk #2" in an already-open review pane).
func TestHunkNumberingIsStableAcrossReads(t *testing.T) {
	s, sid, cwd := newStore(t)
	base := strings.Join(lines(20, ""), "\n") + "\n"
	write(t, cwd, "stable.txt", base)
	proposed := lines(20, "")
	proposed[1] = "B"
	proposed[17] = "R"
	c, err := s.Propose(sid, filepath.Join(cwd, "stable.txt"), ProposeReq{
		Path: "stable.txt", Op: "edit", Content: strPtr(strings.Join(proposed, "\n") + "\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	before := c.Hunks
	// Move the file on disk: a re-diff here would produce different hunks.
	write(t, cwd, "stable.txt", "totally different\n")

	ls, err := s.List(sid)
	if err != nil {
		t.Fatal(err)
	}
	if len(ls) != 1 {
		t.Fatalf("list: %+v", ls)
	}
	got := ls[0].Hunks
	if len(got) != len(before) {
		t.Fatalf("hunk count changed: %+v", got)
	}
	for i := range got {
		if got[i].ID != before[i].ID || got[i].OldStart != before[i].OldStart ||
			got[i].OldLines != before[i].OldLines || got[i].NewStart != before[i].NewStart ||
			strings.Join(got[i].Lines, "|") != strings.Join(before[i].Lines, "|") {
			t.Fatalf("hunk %d changed: %+v vs %+v", i, got[i], before[i])
		}
	}
	if got[0].ID != 0 || got[1].ID != 1 {
		t.Fatalf("ids: %+v", got)
	}
}

func TestProposeValidates(t *testing.T) {
	s, sid, cwd := newStore(t)
	if _, err := s.Propose(sid, filepath.Join(cwd, "x.txt"), ProposeReq{Path: "x", Op: "bogus", Content: strPtr("a")}); err == nil {
		t.Error("unknown op must error")
	}
	if _, err := s.Propose(sid, filepath.Join(cwd, "x.txt"), ProposeReq{Path: "x", Op: "edit", Content: strPtr("a")}); err == nil {
		t.Error("edit on a missing file must error")
	}
	if _, err := s.Propose(sid, filepath.Join(cwd, "x.txt"), ProposeReq{Path: "x", Op: "edit"}); err == nil {
		t.Error("edit without content must error")
	}
	if _, err := s.Propose(sid, filepath.Join(cwd, "x.txt"), ProposeReq{Path: "x", Op: "create", Content: strPtr("a")}); err != nil {
		t.Errorf("create must not need a file: %v", err)
	}

	// "create" over a file that exists is really an overwrite: the row must
	// carry the base hash so apply CAS-checks it instead of clobbering blind.
	write(t, cwd, "clash.txt", "someone else's work\n")
	c, err := s.Propose(sid, filepath.Join(cwd, "clash.txt"), ProposeReq{
		Path: "clash.txt", Op: "create", Content: strPtr("mine\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if c.BaseSHA256 == nil || *c.BaseSHA256 == "" {
		t.Fatal("create over an existing file must record the base hash")
	}
	if len(c.Hunks) != 1 || c.Hunks[0].OldLines == 0 {
		t.Fatalf("overwrite must show the old lines: %+v", c.Hunks)
	}

	// A client that read the file earlier sends the hash it saw. Keeping that
	// claim (not today's disk hash) is what makes apply 409 "stale" later.
	claimed := "deadbeef"
	write(t, cwd, "claim.txt", "current\n")
	c, err = s.Propose(sid, filepath.Join(cwd, "claim.txt"), ProposeReq{
		Path: "claim.txt", Op: "edit", Content: strPtr("current\nmore\n"), BaseSHA256: &claimed,
	})
	if err != nil {
		t.Fatal(err)
	}
	if c.BaseSHA256 == nil || *c.BaseSHA256 != "deadbeef" {
		t.Fatalf("client-claimed base hash must survive, got %v", c.BaseSHA256)
	}

	// Empty op means edit (the extension's write tool does not always say).
	if _, err := s.Propose(sid, filepath.Join(cwd, "claim.txt"), ProposeReq{Path: "claim.txt", Content: strPtr("current\nx\n")}); err != nil {
		t.Errorf("op should default to edit: %v", err)
	}
}

// List returns every row for the session (the app filters by status) oldest
// first, and never leaks another session's rows.
func TestListScopedAndOrdered(t *testing.T) {
	s, sid, cwd := newStore(t)
	s.Propose(sid, filepath.Join(cwd, "a.txt"), ProposeReq{Path: "a.txt", Op: "create", Content: strPtr("a\n")})
	s.Propose(sid, filepath.Join(cwd, "b.txt"), ProposeReq{Path: "b.txt", Op: "create", Content: strPtr("b\n")})
	other, err := s.d.GetSession(sid)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.d.UpsertSession(&db.Session{ID: "s2", Mode: "hosted", Cwd: cwd, Status: "idle",
		CreatedAt: other.CreatedAt, LastActiveAt: other.LastActiveAt}); err != nil {
		t.Fatal(err)
	}
	s.Propose("s2", filepath.Join(cwd, "c.txt"), ProposeReq{Path: "c.txt", Op: "create", Content: strPtr("c\n")})

	ls, err := s.List(sid)
	if err != nil {
		t.Fatal(err)
	}
	if len(ls) != 2 || ls[0].Path != "a.txt" || ls[1].Path != "b.txt" {
		t.Fatalf("list: %+v", ls)
	}
}

func TestGetRejectsOtherSession(t *testing.T) {
	s, sid, cwd := newStore(t)
	c, _ := s.Propose(sid, filepath.Join(cwd, "a.txt"), ProposeReq{Path: "a.txt", Op: "create", Content: strPtr("a\n")})
	// db.GetSession's convention: a row outside the session reads as "no such
	// row" (nil, nil) so the handler 404s instead of leaking someone else's
	// change.
	if got, err := s.Get("nope", c.ID); err != nil || got != nil {
		t.Fatalf("cross-session read must come back empty: %+v %v", got, err)
	}
	if _, err := s.Get(sid, "no-such-id"); err != nil {
		t.Fatalf("missing id must not error: %v", err)
	}
}

func TestSetStatusTransitions(t *testing.T) {
	s, sid, cwd := newStore(t)
	c, _ := s.Propose(sid, filepath.Join(cwd, "a.txt"), ProposeReq{Path: "a.txt", Op: "create", Content: strPtr("a\n")})
	got, err := s.SetStatus(sid, c.ID, "applied", "")
	if err != nil || got == nil || got.Status != "applied" {
		t.Fatalf("apply: %+v %v", got, err)
	}
	if got.ResolvedAt == "" {
		t.Error("applied rows must carry resolved_at")
	}
	// idempotent transitions keep the first resolution stamp
	time.Sleep(10 * time.Millisecond)
	again, _ := s.SetStatus(sid, c.ID, "applied", "")
	if again.ResolvedAt != got.ResolvedAt {
		t.Errorf("resolved_at moved: %q → %q", got.ResolvedAt, again.ResolvedAt)
	}
	// unknown id / wrong session are a no-op, not a panic
	if g, err := s.SetStatus(sid, "missing", "rejected", ""); err != nil || g != nil {
		t.Errorf("missing id: %+v %v", g, err)
	}
	if g, err := s.SetStatus("other", c.ID, "rejected", ""); err != nil || g != nil {
		t.Errorf("wrong session: %+v %v", g, err)
	}
	// errors are recorded for the UI
	if g, err := s.SetStatus(sid, c.ID, "pending", "disk full"); err != nil || g == nil || g.Error != "disk full" {
		t.Errorf("error field: %+v %v", g, err)
	}
}

func TestSteerPromptShape(t *testing.T) {
	c := &Change{Path: "src/a.ts", Hunks: []Hunk{{ID: 0}, {ID: 1}, {ID: 2}}}
	got := SteerPrompt(c, []int{0, 2}, "use a map here")
	want := "Change to `src/a.ts` hunk #0 rejected: use a map here. Please redo it. " +
		"Change to `src/a.ts` hunk #2 rejected: use a map here. Please redo it."
	if got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	// no hunk selection → the whole change is steered, so the sentence drops
	// the hunk reference rather than inventing "#0".
	got = SteerPrompt(c, nil, "wrong shape")
	if want := "Change to `src/a.ts` rejected: wrong shape. Please redo it."; got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	// an unknown hunk id is dropped rather than prompting about nothing
	if got := SteerPrompt(c, []int{9}, "x"); !strings.Contains(got, "rejected: x") {
		t.Errorf("unknown id should still steer the change: %q", got)
	}
}

func strPtr(s string) *string { return &s }
