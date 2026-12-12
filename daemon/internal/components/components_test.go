package components

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestValidateOK(t *testing.T) {
	ok := []string{
		`{"type":"text","text":"hi"}`,
		`{"type":"list","items":[{"type":"text","text":"a"}]}`,
		`{"type":"checkbox-list","items":[{"label":"x","done":true}]}`,
		`{"type":"progress","value":3,"max":5}`,
		`{"type":"button-row","buttons":[{"label":"run","action":"run","value":"j1"}]}`,
		`{"type":"custom-thing","text":"fallback for old apps"}`, // unknown but has fallback
	}
	for _, s := range ok {
		if _, err := Validate(json.RawMessage(s)); err != nil {
			t.Errorf("Validate(%s): %v", s, err)
		}
	}
}

func TestValidateRejects(t *testing.T) {
	bad := []string{
		``,
		`{"text":"no type"}`, // no type, root must have one
		`{"type":"mystery"}`, // unknown type, no text fallback
	}
	for _, s := range bad {
		if _, err := Validate(json.RawMessage(s)); err == nil {
			t.Errorf("expected error for %s", s)
		}
	}
}

func TestStoreSetGetListRemove(t *testing.T) {
	s := NewStore()
	c, err := s.Set("sess", "cron", "Scheduled jobs", json.RawMessage(`{"type":"list","items":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.ID != "cron" || c.Title != "Scheduled jobs" || c.UpdatedAt == "" {
		t.Fatalf("bad component %+v", c)
	}
	if s.Get("sess", "cron") == nil {
		t.Fatal("get nil")
	}
	// replace same id
	if _, err := s.Set("sess", "cron", "Renamed", json.RawMessage(`{"type":"text","text":"x"}`)); err != nil {
		t.Fatal(err)
	}
	list := s.List("sess")
	if len(list) != 1 || list[0].Title != "Renamed" {
		t.Fatalf("replace failed: %+v", list)
	}
	// second component
	s.Set("sess", "goal", "Goal", json.RawMessage(`{"type":"text","text":"g"}`))
	list = s.List("sess")
	if len(list) != 2 || list[0].ID != "cron" || list[1].ID != "goal" { // sorted by id
		t.Fatalf("sort/list wrong: %+v", list)
	}
	if !s.Remove("sess", "goal") {
		t.Fatal("remove returned false")
	}
	if s.Remove("sess", "goal") {
		t.Fatal("double remove should be false")
	}
	s.DropSession("sess")
	if len(s.List("sess")) != 0 {
		t.Fatal("drop failed")
	}
}

func TestTextFallback(t *testing.T) {
	s := NewStore()
	c, _ := s.Set("s", "pidux:cron", "Scheduled jobs", json.RawMessage(`{"type":"text","text":"3 jobs"}`))
	if TextFallback(c) != "3 jobs" {
		t.Fatalf("want root text, got %q", TextFallback(c))
	}
	c2, _ := s.Set("s", "pidux:cron", "Scheduled jobs", json.RawMessage(`{"type":"list","items":[]}`))
	if TextFallback(c2) != "Scheduled jobs" {
		t.Fatalf("want title fallback, got %q", TextFallback(c2))
	}
	c3, _ := s.Set("s", "pidux:foo", "", json.RawMessage(`{"type":"list","items":[]}`))
	if TextFallback(c3) != "foo" {
		t.Fatalf("want id-derived, got %q", TextFallback(c3))
	}
}

func TestDismissKeepsClosedCardClosed(t *testing.T) {
	s := NewStore()
	tree := json.RawMessage(`{"type":"thread","title":"Subagents · recent (1)","text":"scout: done"}`)
	if _, err := s.Set("s1", "subagent", "Subagents", tree); err != nil {
		t.Fatal(err)
	}
	if !s.Dismiss("s1", "subagent") {
		t.Fatal("Dismiss reported nothing to dismiss")
	}
	if got := s.List("s1"); len(got) != 0 {
		t.Fatalf("dismissed card still listed: %+v", got)
	}
	if _, err := s.Set("s1", "subagent", "Subagents", tree); !errors.Is(err, ErrDismissed) {
		t.Fatalf("identical republish: got %v, want ErrDismissed", err)
	}
	if got := s.List("s1"); len(got) != 0 {
		t.Fatalf("dismissed card came back: %+v", got)
	}
	changed := json.RawMessage(`{"type":"thread","title":"Subagents (2)","text":"scout: running"}`)
	if c, err := s.Set("s1", "subagent", "Subagents", changed); err != nil || c == nil {
		t.Fatalf("changed republish: c=%v err=%v", c, err)
	}
	if got := s.List("s1"); len(got) != 1 {
		t.Fatalf("changed card not listed: %+v", got)
	}
	if s.Dismiss("s1", "nope") {
		t.Fatal("Dismiss reported a card that does not exist")
	}
	// deleting the session forgets what was closed, too
	s.DropSession("s1")
	if _, err := s.Set("s1", "subagent", "Subagents", changed); err != nil {
		t.Fatalf("after DropSession: %v", err)
	}
}
