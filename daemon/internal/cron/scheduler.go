package cron

import (
	"context"
	"log"
	"time"
)

// Firer delivers a job's prompt to its session. Implemented by the api
// server, which reuses the exact hosted/attached dispatch a remote prompt
// takes — so a fired check-in looks and behaves like a user message.
type Firer interface {
	FirePrompt(ctx context.Context, sessionID, prompt string) (disposition string, err error)
}

// StatusFunc reports a session's current status (used for skip-if-running).
type StatusFunc func(sessionID string) string

// Scheduler is the daemon's timer: a single goroutine that wakes on an
// interval and fires any due jobs. It lives in the daemon (not pi) so
// schedules survive pi restarts and fire even when no session is running.
type Scheduler struct {
	store    *Store
	firer    Firer
	status   StatusFunc
	interval time.Duration
	stop     chan struct{}
	// onChange is called with each session whose jobs the tick mutated
	// (fires, skips) — the api server re-renders the cron card through it.
	onChange func(sessionID, jobID string)
}

// OnJobsChanged installs the mutation callback (usually the server's
// cronChanged fan-out). Optional; the scheduler runs without it.
func (s *Scheduler) OnJobsChanged(fn func(sessionID, jobID string)) { s.onChange = fn }

func NewScheduler(store *Store, firer Firer, status StatusFunc, interval time.Duration) *Scheduler {
	if interval <= 0 {
		interval = 15 * time.Second
	}
	return &Scheduler{store: store, firer: firer, status: status, interval: interval, stop: make(chan struct{})}
}

// Start runs the loop in the background until Stop.
func (s *Scheduler) Start() {
	go s.loop()
	log.Printf("cron: scheduler started (interval %s)", s.interval)
}

func (s *Scheduler) Stop() { close(s.stop) }

func (s *Scheduler) loop() {
	t := time.NewTicker(s.interval)
	defer t.Stop()
	// fire once shortly after boot so nothing waits a full interval
	time.Sleep(2 * time.Second)
	s.tick()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
			s.tick()
		}
	}
}

// tick fires every due job once. A fire that fails is recorded but never
// crashes the loop; the job stays scheduled for its next slot.
func (s *Scheduler) tick() {
	due, err := s.store.Due(time.Now())
	if err != nil {
		log.Printf("cron: due scan: %v", err)
		return
	}
	// Sessions the tick touched (fires and skips alike); their cards get
	// re-rendered once at the end so "next …" / "last …" never lie.
	type touched struct{ sessionID, jobID string }
	var changed []touched
	note := func(j *Job) {
		if s.onChange != nil {
			changed = append(changed, touched{j.SessionID, j.ID})
		}
	}
	for i := range due {
		j := &due[i]
		if j.Enabled && s.status != nil && s.status(j.SessionID) == "running" {
			// Open question from the backlog (max concurrency when a fire
			// lands mid-run): we SKIP rather than queue — a check-in that
			// finds the agent already working is redundant, and piling up
			// follow-ups would spam the transcript. The next slot retries.
			_ = s.store.MarkFired(j.ID, time.Now(), "skipped", "session running")
			note(j)
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		disp, err := s.firer.FirePrompt(ctx, j.SessionID, j.Prompt)
		cancel()
		if err != nil {
			_ = s.store.MarkFired(j.ID, time.Now(), "error", err.Error())
			log.Printf("cron: job %s (%s) fire failed: %v", j.ID, j.Name, err)
			note(j)
			continue
		}
		_ = s.store.MarkFired(j.ID, time.Now(), "ok", disp)
		log.Printf("cron: job %s (%s) fired (%s)", j.ID, j.Name, disp)
		note(j)
	}
	for _, c := range changed {
		s.onChange(c.sessionID, c.jobID)
	}
}
