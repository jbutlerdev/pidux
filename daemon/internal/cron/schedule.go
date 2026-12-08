package cron

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// A schedule computes the next UTC fire time after a given instant. Three
// syntaxes are accepted:
//
//   - 5-field cron expression: "min hour dom month dow" (standard cron,
//     local-time semantics — see the package note). Supports *, a, a-b,
//     */n, a-b/n and comma lists.
//   - @every <dur>: recurring Go duration, e.g. "@every 20m", "@every 24h".
//   - @at <RFC3339>: one-shot at an absolute instant.
//   - macros: @hourly, @daily (00:00), @weekly (Sun 00:00).
//
// Times are interpreted in the daemon's local zone (time.Local); the
// schedule text carries no zone, matching how operators phrase "every
// morning". Store computed fire times as UTC.
type Schedule interface {
	// Next returns the next fire strictly after `after`. It reports
	// done=true when the schedule is exhausted (one-shot in the past).
	Next(after time.Time) (next time.Time, done bool, err error)
	// Describe renders a short human summary for the UI.
	Describe() string
	// IsOneShot reports whether the schedule fires at most once.
	IsOneShot() bool
}

// Parse compiles a schedule expression.
func Parse(spec string) (Schedule, error) {
	s := strings.TrimSpace(spec)
	if s == "" {
		return nil, fmt.Errorf("empty schedule")
	}
	switch {
	case s == "@hourly":
		return parseCron("0 * * * *")
	case s == "@daily":
		return parseCron("0 0 * * *")
	case s == "@weekly":
		return parseCron("0 0 * * 0")
	case strings.HasPrefix(s, "@every "):
		d, err := time.ParseDuration(strings.TrimSpace(strings.TrimPrefix(s, "@every ")))
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("invalid @every duration: %s", spec)
		}
		return &interval{every: d, spec: s}, nil
	case strings.HasPrefix(s, "@at "):
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(strings.TrimPrefix(s, "@at ")))
		if err != nil {
			return nil, fmt.Errorf("invalid @at time: %s", spec)
		}
		return &once{at: t.UTC(), spec: s}, nil
	}
	return parseCron(s)
}

// --- interval (@every) ---

type interval struct {
	every time.Duration
	spec  string
}

func (i *interval) Next(after time.Time) (time.Time, bool, error) {
	return after.UTC().Add(i.every), false, nil
}
func (i *interval) Describe() string { return "every " + i.every.String() }
func (i *interval) IsOneShot() bool  { return false }

// --- once (@at) ---

type once struct {
	at   time.Time
	spec string
}

func (o *once) Next(after time.Time) (time.Time, bool, error) {
	if o.at.After(after) {
		return o.at, false, nil
	}
	return time.Time{}, true, nil
}
func (o *once) Describe() string { return "once at " + o.at.Local().Format("2006-01-02 15:04 MST") }
func (o *once) IsOneShot() bool  { return true }

// --- cron expression ---

type cronExpr struct {
	min  map[int]bool
	hour map[int]bool
	dom  map[int]bool
	mon  map[int]bool
	dow  map[int]bool
	// day-of-month / day-of-week restriction rule (classic cron): when both
	// are restricted, a day matches if EITHER matches; otherwise AND.
	domStar bool
	dowStar bool
	text    string
}

func parseCron(spec string) (*cronExpr, error) {
	f := strings.Fields(spec)
	if len(f) != 5 {
		return nil, fmt.Errorf("schedule must be 5 fields (min hour dom month dow), got %q", spec)
	}
	mk := func(field string, lo, hi int) (map[int]bool, bool, error) {
		set, star, err := parseField(field, lo, hi)
		if err != nil {
			return nil, false, fmt.Errorf("field %q: %w", field, err)
		}
		return set, star, nil
	}
	min, _, err := mk(f[0], 0, 59)
	if err != nil {
		return nil, err
	}
	hour, _, err := mk(f[1], 0, 23)
	if err != nil {
		return nil, err
	}
	dom, domStar, err := mk(f[2], 1, 31)
	if err != nil {
		return nil, err
	}
	mon, _, err := mk(f[3], 1, 12)
	if err != nil {
		return nil, err
	}
	dow, dowStar, err := mk(f[4], 0, 7)
	if err != nil {
		return nil, err
	}
	// normalize Sunday=7 → 0
	if dow[7] {
		dow[0] = true
		delete(dow, 7)
	}
	return &cronExpr{min: min, hour: hour, dom: dom, mon: mon, dow: dow,
		domStar: domStar, dowStar: dowStar, text: spec}, nil
}

// parseField parses "*/n", "a", "a-b", "a-b/n", "a/n" and comma lists.
func parseField(field string, lo, hi int) (map[int]bool, bool, error) {
	set := map[int]bool{}
	star := field == "*" || strings.HasPrefix(field, "*/")
	for _, part := range strings.Split(field, ",") {
		step := 1
		body := part
		if i := strings.Index(part, "/"); i >= 0 {
			var err error
			step, err = strconv.Atoi(part[i+1:])
			if err != nil || step <= 0 {
				return nil, false, fmt.Errorf("bad step in %q", part)
			}
			body = part[:i]
		}
		start, end := lo, hi
		if body != "*" {
			if i := strings.Index(body, "-"); i >= 0 {
				var e1, e2 int
				var err error
				if e1, err = strconv.Atoi(body[:i]); err != nil {
					return nil, false, fmt.Errorf("bad range %q", part)
				}
				if e2, err = strconv.Atoi(body[i+1:]); err != nil {
					return nil, false, fmt.Errorf("bad range %q", part)
				}
				start, end = e1, e2
			} else {
				v, err := strconv.Atoi(body)
				if err != nil {
					return nil, false, fmt.Errorf("bad value %q", part)
				}
				start, end = v, v
			}
		}
		if start < lo || end > hi || start > end {
			return nil, false, fmt.Errorf("value out of range [%d,%d] in %q", lo, hi, part)
		}
		for v := start; v <= end; v += step {
			set[v] = true
		}
	}
	if len(set) == 0 {
		return nil, false, fmt.Errorf("empty set in %q", field)
	}
	return set, star, nil
}

func (c *cronExpr) dayMatches(t time.Time) bool {
	dayOk := c.dom[t.Day()]
	dowOk := c.dow[int(t.Weekday())]
	if !c.domStar && !c.dowStar {
		return dayOk || dowOk
	}
	return dayOk && dowOk
}

func (c *cronExpr) Next(after time.Time) (time.Time, bool, error) {
	// search minute-by-minute with day/hour/month skipping; bounded to ~5
	// years so impossible specs (Feb 30) terminate with done.
	t := after.Truncate(time.Minute).Add(time.Minute)
	limit := after.AddDate(5, 0, 0)
	for t.Before(limit) {
		if !c.mon[int(t.Month())] {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, t.Location())
			continue
		}
		if !c.dayMatches(t) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, t.Location())
			continue
		}
		if !c.hour[t.Hour()] {
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, t.Location())
			continue
		}
		if !c.min[t.Minute()] {
			t = t.Add(time.Minute)
			continue
		}
		return t.UTC(), false, nil
	}
	return time.Time{}, true, fmt.Errorf("schedule never fires: %q", c.text)
}

func (c *cronExpr) Describe() string { return c.text }
func (c *cronExpr) IsOneShot() bool  { return false }
