package cron

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/jbutlerdev/pidux/daemon/internal/db"
)

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Job is a persisted scheduled prompt against a session.
type Job struct {
	ID         string  `json:"id"`
	SessionID  string  `json:"session_id"`
	Name       string  `json:"name"`
	Prompt     string  `json:"prompt"`
	Spec       string  `json:"spec"`
	Enabled    bool    `json:"enabled"`
	OneShot    bool    `json:"one_shot"`
	CreatedAt  string  `json:"created_at"`
	NextRunAt  *string `json:"next_run_at"` // RFC3339 UTC
	LastRunAt  *string `json:"last_run_at"` // RFC3339 UTC
	LastStatus *string `json:"last_status"` // ok|error|skipped|started
}

// Run is one firing of a job.
type Run struct {
	ID      int64  `json:"id"`
	JobID   string `json:"job_id"`
	FiredAt string `json:"fired_at"`
	Status  string `json:"status"` // started|ok|error|skipped
	Detail  string `json:"detail"`
}

// Store is the cron persistence layer (shares the daemon's sqlite handle).
type Store struct{ d *db.DB }

func NewStore(d *db.DB) *Store { return &Store{d: d} }

func nullStr(s *string) any {
	if s == nil || *s == "" {
		return nil
	}
	return *s
}

func scanNullStr(v any) *string {
	if v == nil {
		return nil
	}
	s, ok := v.(string)
	if !ok {
		return nil
	}
	if s == "" {
		return nil
	}
	return &s
}

// Create validates the schedule, computes the first fire time, and inserts.
func (s *Store) Create(sessionID, name, prompt, spec string) (*Job, error) {
	sess, err := s.d.GetSession(sessionID)
	if err != nil || sess == nil {
		return nil, errors.New("session not found")
	}
	name = strings.TrimSpace(name)
	prompt = strings.TrimSpace(prompt)
	if name == "" || prompt == "" {
		return nil, errors.New("name and prompt are required")
	}
	if len(name) > 80 {
		name = name[:80]
	}
	sched, err := Parse(spec)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	next, done, err := sched.Next(now)
	if err != nil {
		return nil, err
	}
	id := "cj_" + randHex(8)
	job := &Job{
		ID: id, SessionID: sessionID, Name: name, Prompt: prompt,
		Spec: strings.TrimSpace(spec), Enabled: !done, OneShot: sched.IsOneShot(),
		CreatedAt: now.Format(time.RFC3339Nano),
	}
	var nextStr *string
	if !done {
		ns := next.Format(time.RFC3339)
		nextStr = &ns
		job.NextRunAt = &ns
	}
	_, err = s.d.Exec(`INSERT INTO cron_jobs
		(id, session_id, name, prompt, spec, enabled, one_shot, created_at, next_run_at)
		VALUES (?,?,?,?,?,?,?,?,?)`,
		id, sessionID, name, prompt, job.Spec, b2i(job.Enabled), b2i(job.OneShot),
		job.CreatedAt, nullStr(nextStr))
	if err != nil {
		return nil, err
	}
	return job, nil
}

func (s *Store) Get(id string) (*Job, error) {
	row := s.d.QueryRow(`SELECT id, session_id, name, prompt, spec, enabled, one_shot,
		created_at, next_run_at, last_run_at, last_status FROM cron_jobs WHERE id=?`, id)
	return scanJob(row)
}

// GetByName finds a job by (session, name) — the extension addresses jobs
// by human name rather than id.
func (s *Store) GetByName(sessionID, name string) (*Job, error) {
	row := s.d.QueryRow(`SELECT id, session_id, name, prompt, spec, enabled, one_shot,
		created_at, next_run_at, last_run_at, last_status FROM cron_jobs
		WHERE session_id=? AND name=? COLLATE NOCASE`, sessionID, name)
	return scanJob(row)
}

func (s *Store) List(sessionID string) ([]Job, error) {
	q := `SELECT id, session_id, name, prompt, spec, enabled, one_shot,
		created_at, next_run_at, last_run_at, last_status FROM cron_jobs`
	var args []any
	if sessionID != "" {
		q += ` WHERE session_id=?`
		args = append(args, sessionID)
	}
	q += ` ORDER BY enabled DESC, (next_run_at IS NULL), next_run_at ASC, created_at ASC`
	rows, err := s.d.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		j, err := scanJobRows(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	return out, nil
}

// Due returns enabled jobs whose next_run_at has come.
func (s *Store) Due(now time.Time) ([]Job, error) {
	rows, err := s.d.Query(`SELECT id, session_id, name, prompt, spec, enabled, one_shot,
		created_at, next_run_at, last_run_at, last_status FROM cron_jobs
		WHERE enabled=1 AND next_run_at IS NOT NULL AND next_run_at <= ?
		ORDER BY next_run_at ASC`, now.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		j, err := scanJobRows(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	return out, nil
}

// SetEnabled enables/disables a job; disabling clears next_run_at.
func (s *Store) SetEnabled(id string, enabled bool) error {
	if !enabled {
		_, err := s.d.Exec(`UPDATE cron_jobs SET enabled=0, next_run_at=NULL WHERE id=?`, id)
		return err
	}
	j, err := s.Get(id)
	if err != nil {
		return err
	}
	next, done, err := reschedule(j)
	if err != nil {
		return err
	}
	if done {
		return s.SetEnabled(id, false)
	}
	_, err = s.d.Exec(`UPDATE cron_jobs SET enabled=1, next_run_at=? WHERE id=?`, next, id)
	return err
}

// MarkFired records that a job fired now, updates last_run/status, and
// advances (or retires) its next_run_at.
func (s *Store) MarkFired(id string, now time.Time, status, detail string) error {
	j, err := s.Get(id)
	if err != nil {
		return err
	}
	_, _ = s.d.Exec(`INSERT INTO cron_runs (job_id, fired_at, status, detail) VALUES (?,?,?,?)`,
		id, now.UTC().Format(time.RFC3339Nano), status, detail)
	lastRun := now.UTC().Format(time.RFC3339)
	if status == "error" || status == "skipped" {
		// keep the job scheduled; only the run failed — but a one-shot is done
	}
	if j.OneShot {
		_, err = s.d.Exec(`UPDATE cron_jobs SET last_run_at=?, last_status=?, enabled=0, next_run_at=NULL WHERE id=?`,
			lastRun, status, id)
		return err
	}
	next, done, err := reschedule(j)
	if err != nil || done {
		if err != nil {
			return err
		}
		_, err = s.d.Exec(`UPDATE cron_jobs SET last_run_at=?, last_status=?, enabled=0, next_run_at=NULL WHERE id=?`,
			lastRun, status, id)
		return err
	}
	_, err = s.d.Exec(`UPDATE cron_jobs SET last_run_at=?, last_status=?, next_run_at=? WHERE id=?`,
		lastRun, status, next, id)
	return err
}

func (s *Store) Delete(id string) error {
	// Delete runs explicitly too — ON DELETE CASCADE needs the FK pragma, and
	// being defensive costs one statement.
	_, _ = s.d.Exec(`DELETE FROM cron_runs WHERE job_id=?`, id)
	_, err := s.d.Exec(`DELETE FROM cron_jobs WHERE id=?`, id)
	return err
}

// LogRun records an ad-hoc run (e.g. a manual "run now") without touching
// the job's schedule.
func (s *Store) LogRun(jobID, status, detail string) error {
	_, err := s.d.Exec(`INSERT INTO cron_runs (job_id, fired_at, status, detail) VALUES (?,?,?,?)`,
		jobID, time.Now().UTC().Format(time.RFC3339Nano), status, detail)
	return err
}

// Runs lists a job's recent firings, newest first.
func (s *Store) Runs(jobID string, limit int) ([]Run, error) {
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	rows, err := s.d.Query(`SELECT id, job_id, fired_at, status, detail FROM cron_runs
		WHERE job_id=? ORDER BY id DESC LIMIT ?`, jobID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		var r Run
		if err := rows.Scan(&r.ID, &r.JobID, &r.FiredAt, &r.Status, &r.Detail); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// reschedule computes a job's next fire from its spec, anchored at now.
func reschedule(j *Job) (next string, done bool, err error) {
	sched, err := Parse(j.Spec)
	if err != nil {
		return "", false, err
	}
	t, done, err := sched.Next(time.Now())
	if err != nil || done {
		return "", done, err
	}
	return t.UTC().Format(time.RFC3339), false, nil
}

func scanJob(row *sql.Row) (*Job, error) {
	var j Job
	var enabled, oneShot int
	var next, last, lastStat sql.NullString
	if err := row.Scan(&j.ID, &j.SessionID, &j.Name, &j.Prompt, &j.Spec,
		&enabled, &oneShot, &j.CreatedAt, &next, &last, &lastStat); err != nil {
		return nil, err
	}
	j.Enabled = enabled == 1
	j.OneShot = oneShot == 1
	j.NextRunAt = nullStrOrNil(next)
	j.LastRunAt = nullStrOrNil(last)
	j.LastStatus = nullStrOrNil(lastStat)
	return &j, nil
}

func scanJobRows(rows *sql.Rows) (*Job, error) {
	var j Job
	var enabled, oneShot int
	var next, last, lastStat sql.NullString
	if err := rows.Scan(&j.ID, &j.SessionID, &j.Name, &j.Prompt, &j.Spec,
		&enabled, &oneShot, &j.CreatedAt, &next, &last, &lastStat); err != nil {
		return nil, err
	}
	j.Enabled = enabled == 1
	j.OneShot = oneShot == 1
	j.NextRunAt = nullStrOrNil(next)
	j.LastRunAt = nullStrOrNil(last)
	j.LastStatus = nullStrOrNil(lastStat)
	return &j, nil
}

func nullStrOrNil(s sql.NullString) *string {
	if !s.Valid || s.String == "" {
		return nil
	}
	return &s.String
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
