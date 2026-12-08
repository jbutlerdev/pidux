package cron

import (
	"testing"
	"time"
)

func mustNext(t *testing.T, spec string, after time.Time) time.Time {
	t.Helper()
	s, err := Parse(spec)
	if err != nil {
		t.Fatalf("Parse(%q): %v", spec, err)
	}
	n, done, err := s.Next(after)
	if err != nil {
		t.Fatalf("Next(%q): %v", spec, err)
	}
	if done {
		t.Fatalf("Next(%q): unexpectedly done", spec)
	}
	return n
}

func TestCronFields(t *testing.T) {
	// anchor: a Tuesday 2026-12-08 10:30 local
	base := time.Date(2026, 12, 8, 10, 30, 0, 0, time.UTC)

	cases := []struct {
		spec string
		want time.Time
	}{
		{"*/15 * * * *", time.Date(2026, 12, 8, 10, 45, 0, 0, time.UTC)},
		{"0 * * * *", time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC)},
		{"30 7 * * *", time.Date(2026, 12, 9, 7, 30, 0, 0, time.UTC)},   // tomorrow 07:30
		{"0 0 1 * *", time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)},      // first of next month
		{"0 9 * * 1", time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)},    // next Monday 09:00
		{"0 0 * * 0", time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)},    // next Sunday
		{"0 12 * * 1-5", time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}, // tuesday weekday noon
	}
	for _, c := range cases {
		got := mustNext(t, c.spec, base)
		// compare in UTC since Next returns UTC
		if !got.UTC().Equal(c.want.UTC()) {
			t.Errorf("%q: got %s want %s", c.spec, got.UTC().Format(time.RFC3339), c.want.UTC().Format(time.RFC3339))
		}
	}
}

func TestInterval(t *testing.T) {
	base := time.Date(2026, 12, 8, 10, 30, 0, 0, time.UTC)
	s, err := Parse("@every 20m")
	if err != nil {
		t.Fatal(err)
	}
	n, done, err := s.Next(base)
	if err != nil || done {
		t.Fatalf("interval next: %v %v", err, done)
	}
	if !n.Equal(base.Add(20 * time.Minute)) {
		t.Errorf("interval: got %s", n)
	}
}

func TestOneShot(t *testing.T) {
	future := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
	s, err := Parse("@at " + future)
	if err != nil {
		t.Fatal(err)
	}
	if !s.IsOneShot() {
		t.Fatal("expected one-shot")
	}
	if _, done, err := s.Next(time.Now()); err != nil || done {
		t.Fatalf("future @at: %v %v", err, done)
	}
	// after the time, done
	if _, done, _ := s.Next(time.Now().Add(3 * time.Hour)); !done {
		t.Fatal("expected done after @at time passed")
	}
}

func TestMacros(t *testing.T) {
	base := time.Date(2026, 12, 8, 10, 30, 0, 0, time.UTC)
	hourly := mustNext(t, "@hourly", base)
	if hourly.Minute() != 0 || hourly.Hour() != 11 {
		t.Errorf("@hourly: got %s", hourly)
	}
	daily := mustNext(t, "@daily", base)
	if daily.Hour() != 0 || daily.Minute() != 0 || daily.Day() != 9 {
		t.Errorf("@daily: got %s", daily)
	}
}

func TestImpossibleTerminates(t *testing.T) {
	// Feb 30 never occurs; Next must report done, not hang.
	s, err := Parse("0 0 30 2 *")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan bool, 1)
	go func() {
		_, d, _ := s.Next(time.Now())
		done <- d
	}()
	select {
	case d := <-done:
		if !d {
			t.Fatal("expected done=true for impossible schedule")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Next hung on impossible schedule")
	}
}

func TestBadSpecs(t *testing.T) {
	for _, bad := range []string{"", "@every", "@every -5m", "@at nope", "* * * *", "60 * * * *", "* 24 * * *", "*/0 * * * *"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}
