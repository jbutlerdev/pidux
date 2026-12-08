package cron

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/jbutlerdev/pidux/daemon/internal/db"
)

type fakeFirer struct {
	calls []string
	err   error
}

func (f *fakeFirer) FirePrompt(_ context.Context, sessionID, prompt string) (string, error) {
	f.calls = append(f.calls, sessionID+"|"+prompt)
	if f.err != nil {
		return "", f.err
	}
	return "queued", nil
}

func newTestStore(t *testing.T) (*Store, *db.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cron.db")
	d, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	if err := d.UpsertSession(&db.Session{
		ID: "s1", Mode: "hosted", Cwd: t.TempDir(), Status: "idle",
		CreatedAt: time.Now().Format(time.RFC3339), LastActiveAt: time.Now().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	return NewStore(d), d, "s1"
}

func TestCreateListDue(t *testing.T) {
	s, _, sid := newTestStore(t)
	job, err := s.Create(sid, "standup", "summarize PRs", "@every 24h")
	if err != nil {
		t.Fatal(err)
	}
	if job.NextRunAt == nil {
		t.Fatal("expected next_run_at set")
	}
	if job.OneShot {
		t.Fatal("@every should not be one-shot")
	}
	jobs, err := s.List(sid)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("list: %v %d", err, len(jobs))
	}
	// not due yet
	due, _ := s.Due(time.Now())
	if len(due) != 0 {
		t.Fatalf("expected nothing due, got %d", len(due))
	}
	// force due by backdating next_run_at
	if _, err := s.d.Exec(`UPDATE cron_jobs SET next_run_at=? WHERE id=?`,
		time.Now().Add(-time.Minute).UTC().Format(time.RFC3339), job.ID); err != nil {
		t.Fatal(err)
	}
	due, _ = s.Due(time.Now())
	if len(due) != 1 || due[0].ID != job.ID {
		t.Fatalf("expected job due, got %+v", due)
	}
}

func TestOneShotPastIsDisabledOnCreate(t *testing.T) {
	s, _, sid := newTestStore(t)
	past := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	job, err := s.Create(sid, "missed", "hi", "@at "+past)
	if err != nil {
		t.Fatal(err)
	}
	if job.Enabled {
		t.Fatal("a one-shot in the past should be created disabled")
	}
	if job.NextRunAt != nil {
		t.Fatal("past one-shot has no next run")
	}
}

func TestSchedulerFiresAndAdvances(t *testing.T) {
	s, d, sid := newTestStore(t)
	job, err := s.Create(sid, "beat", "check ci", "@every 24h")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE cron_jobs SET next_run_at=? WHERE id=?`,
		time.Now().Add(-time.Minute).UTC().Format(time.RFC3339), job.ID); err != nil {
		t.Fatal(err)
	}
	f := &fakeFirer{}
	sched := NewScheduler(s, f, func(string) string { return "idle" }, time.Second)
	sched.tick()

	if len(f.calls) != 1 || f.calls[0] != sid+"|check ci" {
		t.Fatalf("firer calls: %+v", f.calls)
	}
	// next_run_at advanced to the future; last_status ok
	got, _ := s.Get(job.ID)
	if got.LastStatus == nil || *got.LastStatus != "ok" {
		t.Fatalf("expected last_status ok, got %v", got.LastStatus)
	}
	if got.NextRunAt == nil {
		t.Fatal("recurring job should be rescheduled")
	}
	if nt, _ := time.Parse(time.RFC3339, *got.NextRunAt); !nt.After(time.Now()) {
		t.Fatalf("next_run_at not in future: %s", *got.NextRunAt)
	}
	runs, _ := s.Runs(job.ID, 10)
	if len(runs) != 1 || runs[0].Status != "ok" {
		t.Fatalf("runs: %+v", runs)
	}
}

func TestSchedulerSkipsRunning(t *testing.T) {
	s, d, sid := newTestStore(t)
	job, err := s.Create(sid, "beat", "check ci", "@every 24h")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE cron_jobs SET next_run_at=? WHERE id=?`,
		time.Now().Add(-time.Minute).UTC().Format(time.RFC3339), job.ID); err != nil {
		t.Fatal(err)
	}
	f := &fakeFirer{}
	sched := NewScheduler(s, f, func(string) string { return "running" }, time.Second)
	sched.tick()
	if len(f.calls) != 0 {
		t.Fatalf("should not fire when running, got %+v", f.calls)
	}
	got, _ := s.Get(job.ID)
	if got.LastStatus == nil || *got.LastStatus != "skipped" {
		t.Fatalf("expected skipped, got %v", got.LastStatus)
	}
}

func TestOneShotDisablesAfterFire(t *testing.T) {
	s, _, sid := newTestStore(t)
	future := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339) // already due
	job, err := s.Create(sid, "remind", "call", "@at "+time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	if err != nil {
		t.Fatal(err)
	}
	if !job.OneShot {
		t.Fatal("expected one-shot")
	}
	if _, err := s.d.Exec(`UPDATE cron_jobs SET next_run_at=? WHERE id=?`, future, job.ID); err != nil {
		t.Fatal(err)
	}
	f := &fakeFirer{}
	sched := NewScheduler(s, f, func(string) string { return "idle" }, time.Second)
	sched.tick()
	if len(f.calls) != 1 {
		t.Fatalf("expected one fire, got %+v", f.calls)
	}
	got, _ := s.Get(job.ID)
	if got.Enabled {
		t.Fatal("one-shot should disable after firing")
	}
	// second tick should not fire it again
	f.calls = nil
	sched.tick()
	if len(f.calls) != 0 {
		t.Fatalf("one-shot refired: %+v", f.calls)
	}
}

func TestEnableDisable(t *testing.T) {
	s, _, sid := newTestStore(t)
	job, _ := s.Create(sid, "j", "p", "@every 1h")
	if err := s.SetEnabled(job.ID, false); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Get(job.ID)
	if got.Enabled || got.NextRunAt != nil {
		t.Fatal("disable should clear enabled + next_run_at")
	}
	if err := s.SetEnabled(job.ID, true); err != nil {
		t.Fatal(err)
	}
	got, _ = s.Get(job.ID)
	if !got.Enabled || got.NextRunAt == nil {
		t.Fatal("enable should reschedule")
	}
}
