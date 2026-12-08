package goals

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/jbutlerdev/pidux/daemon/internal/db"
)

func newStore(t *testing.T) (*Store, string) {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "g.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	if err := d.UpsertSession(&db.Session{
		ID: "s1", Mode: "hosted", Cwd: "/tmp", Status: "idle",
		CreatedAt: time.Now().Format(time.RFC3339), LastActiveAt: time.Now().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	return NewStore(d), "s1"
}

func TestAddListOrder(t *testing.T) {
	s, sid := newStore(t)
	a, _ := s.Add(sid, "ship schema")
	b, _ := s.Add(sid, "ship renderer")
	c, _ := s.Add(sid, "ship goal cmd")
	if a.ID == 0 || b.ID == 0 || c.ID == 0 {
		t.Fatal("expected rowids")
	}
	gs, _ := s.List(sid)
	if len(gs) != 3 || gs[0].Text != "ship schema" { // insertion order while all open
		t.Fatalf("order: %+v", gs)
	}
	// done entries sort to the bottom
	if ok, _ := s.SetDone(sid, a.ID, true, ""); !ok {
		t.Fatal("setdone not applied")
	}
	gs, _ = s.List(sid)
	if gs[len(gs)-1].Text != "ship schema" {
		t.Fatalf("done should sink: %+v", gs)
	}
}

func TestSetDoneNoteAndOwnership(t *testing.T) {
	s, sid := newStore(t)
	g, _ := s.Add(sid, "x")
	if ok, _ := s.SetDone(sid, g.ID, true, "in review"); !ok {
		t.Fatal("not applied")
	}
	gs, _ := s.List(sid)
	if !gs[0].Done || gs[0].Note != "in review" {
		t.Fatalf("state: %+v", gs[0])
	}
	// empty note keeps the old one
	if ok, _ := s.SetDone(sid, g.ID, false, ""); !ok {
		t.Fatal("toggle back failed")
	}
	gs, _ = s.List(sid)
	if gs[0].Done || gs[0].Note != "in review" {
		t.Fatalf("note should persist: %+v", gs[0])
	}
	// wrong session is a no-op
	other, _ := newStore(t)
	if ok, _ := other.SetDone("nope", g.ID, true, ""); ok {
		t.Fatal("cross-session mutation allowed")
	}
}

func TestRemoveClear(t *testing.T) {
	s, sid := newStore(t)
	g1, _ := s.Add(sid, "one")
	s.Add(sid, "two")
	if ok, _ := s.Remove(sid, g1.ID); !ok {
		t.Fatal("remove failed")
	}
	if ok, _ := s.Remove(sid, g1.ID); ok {
		t.Fatal("double remove true")
	}
	n, _ := s.Clear(sid)
	if n != 1 {
		t.Fatalf("clear removed %d", n)
	}
	gs, _ := s.List(sid)
	if len(gs) != 0 {
		t.Fatalf("clear left %+v", gs)
	}
}

func TestAddValidates(t *testing.T) {
	s, sid := newStore(t)
	if _, err := s.Add(sid, "   "); err == nil {
		t.Fatal("empty text should error")
	}
	long := make([]byte, 400)
	for i := range long {
		long[i] = 'a'
	}
	g, err := s.Add(sid, string(long))
	if err != nil || len(g.Text) != 280 {
		t.Fatalf("long text should truncate to 280, got %v %v", len(g.Text), err)
	}
}
