package db

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type DB struct{ *sql.DB }

const schema = `
PRAGMA journal_mode=WAL;
PRAGMA synchronous=NORMAL;
PRAGMA foreign_keys=ON;

CREATE TABLE IF NOT EXISTS sessions (
  id             TEXT PRIMARY KEY,
  mode           TEXT NOT NULL,            -- hosted | attached | history
  name           TEXT,
  cwd            TEXT NOT NULL,
  status         TEXT NOT NULL DEFAULT 'idle', -- idle|running|exited|detached|closed
  model          TEXT,
  provider       TEXT,
  pid            INTEGER,
  session_file   TEXT,
  created_at     TEXT NOT NULL,
  last_active_at TEXT NOT NULL,
  execution_mode   TEXT NOT NULL DEFAULT 'auto',     -- auto|involved (protocol-v2 §4)
  involved_strategy TEXT NOT NULL DEFAULT 'virtual'  -- virtual|worktree
);

CREATE TABLE IF NOT EXISTS messages (
  session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  entry_id   TEXT NOT NULL,
  role       TEXT,
  text       TEXT,
  entry      TEXT NOT NULL,                -- raw session entry JSON
  ts         TEXT NOT NULL,
  PRIMARY KEY (session_id, entry_id)
);
CREATE INDEX IF NOT EXISTS idx_messages_session ON messages(session_id);

CREATE TABLE IF NOT EXISTS files (
  path   TEXT PRIMARY KEY,
  offset INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS cron_jobs (
  id          TEXT PRIMARY KEY,
  session_id  TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  name        TEXT NOT NULL,
  prompt      TEXT NOT NULL,
  spec        TEXT NOT NULL,              -- schedule syntax (see cron pkg)
  enabled     INTEGER NOT NULL DEFAULT 1,
  one_shot    INTEGER NOT NULL DEFAULT 0,
  created_at  TEXT NOT NULL,
  next_run_at TEXT,                       -- RFC3339 UTC, null when disabled
  last_run_at TEXT,
  last_status TEXT
);
CREATE INDEX IF NOT EXISTS idx_cron_jobs_session ON cron_jobs(session_id);
CREATE INDEX IF NOT EXISTS idx_cron_jobs_due ON cron_jobs(enabled, next_run_at);

CREATE TABLE IF NOT EXISTS cron_runs (
  id       INTEGER PRIMARY KEY AUTOINCREMENT,
  job_id   TEXT NOT NULL REFERENCES cron_jobs(id) ON DELETE CASCADE,
  fired_at TEXT NOT NULL,
  status   TEXT NOT NULL,                 -- started|ok|error|skipped
  detail   TEXT
);
CREATE INDEX IF NOT EXISTS idx_cron_runs_job ON cron_runs(job_id);

CREATE TABLE IF NOT EXISTS goals (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  session_id TEXT NOT NULL,
  text       TEXT NOT NULL,
  done       INTEGER NOT NULL DEFAULT 0,
  note       TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_goals_session ON goals(session_id, id);
`

type Session struct {
	ID           string  `json:"id"`
	Mode         string  `json:"mode"`
	Name         *string `json:"name"`
	Cwd          string  `json:"cwd"`
	Status       string  `json:"status"`
	Model        *string `json:"model"`
	Provider     *string `json:"provider"`
	Pid          *int    `json:"pid"`
	SessionFile  *string `json:"session_file"`
	CreatedAt    string  `json:"created_at"`
	LastActiveAt string  `json:"last_active_at"`
	MessageCount int64   `json:"message_count"`
	Archived     bool    `json:"archived"`
	// ExecutionMode/InvolvedStrategy: protocol-v2 §4 involved mode. "auto" is
	// today's behaviour; "involved" routes agent writes through review.
	ExecutionMode     string `json:"execution_mode"`
	InvolvedStrategy  string `json:"involved_strategy"`
}

type Message struct {
	EntryID string          `json:"entry_id"`
	Role    string          `json:"role"`
	Text    string          `json:"text"`
	Entry   json.RawMessage `json:"entry"`
	Ts      string          `json:"ts"`
	Rowid   int64           `json:"rowid"`
}

func Open(path string) (*DB, error) {
	d, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	// Single writer keeps things simple with the tailers.
	d.SetMaxOpenConns(1)
	for _, stmt := range strings.Split(schema, ";") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := d.Exec(stmt); err != nil {
			return nil, fmt.Errorf("schema: %w", err)
		}
	}
	// migration: archived flag
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('sessions') WHERE name='archived'`).Scan(&n); err != nil {
		return nil, err
	}
	if n == 0 {
		if _, err := d.Exec(`ALTER TABLE sessions ADD COLUMN archived INTEGER NOT NULL DEFAULT 0`); err != nil {
			return nil, err
		}
	}
	// migration: protocol-v2 involved mode
	for _, col := range []struct{ name, def string }{
		{"execution_mode", `TEXT NOT NULL DEFAULT 'auto'`},
		{"involved_strategy", `TEXT NOT NULL DEFAULT 'virtual'`},
	} {
		var have int
		if err := d.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('sessions') WHERE name=?`, col.name).Scan(&have); err != nil {
			return nil, err
		}
		if have == 0 {
			if _, err := d.Exec(`ALTER TABLE sessions ADD COLUMN ` + col.name + ` ` + col.def); err != nil {
				return nil, err
			}
		}
	}
	return &DB{d}, nil
}

func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func (d *DB) UpsertSession(s *Session) error {
	if s.CreatedAt == "" {
		s.CreatedAt = now()
	}
	if s.LastActiveAt == "" {
		s.LastActiveAt = now()
	}
	_, err := d.Exec(`INSERT INTO sessions(id,mode,name,cwd,status,model,provider,pid,session_file,created_at,last_active_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET
		  mode=excluded.mode,
		  name=COALESCE(excluded.name, sessions.name),
		  cwd=excluded.cwd,
		  status=excluded.status,
		  model=COALESCE(excluded.model, sessions.model),
		  provider=COALESCE(excluded.provider, sessions.provider),
		  pid=COALESCE(excluded.pid, sessions.pid),
		  session_file=COALESCE(excluded.session_file, sessions.session_file),
		  last_active_at=excluded.last_active_at`,
		s.ID, s.Mode, s.Name, s.Cwd, s.Status, s.Model, s.Provider, s.Pid, s.SessionFile, s.CreatedAt, s.LastActiveAt)
	return err
}

func (d *DB) GetSession(id string) (*Session, error) {
	row := d.QueryRow(`SELECT s.id,s.mode,s.name,s.cwd,s.status,s.model,s.provider,s.pid,s.session_file,s.created_at,s.last_active_at,
		(SELECT COUNT(*) FROM messages m WHERE m.session_id=s.id),s.archived,s.execution_mode,s.involved_strategy FROM sessions s WHERE s.id=?`, id)
	return scanSession(row)
}

// ListSessions returns sessions newest-first. archived=nil -> non-archived only,
// archived=&true -> archived only, archived=&false same as nil.
func (d *DB) ListSessions(archived *bool) ([]Session, error) {
	where := "WHERE s.archived=0"
	if archived != nil && *archived {
		where = "WHERE s.archived=1"
	}
	rows, err := d.Query(`SELECT s.id,s.mode,s.name,s.cwd,s.status,s.model,s.provider,s.pid,s.session_file,s.created_at,s.last_active_at,
		(SELECT COUNT(*) FROM messages m WHERE m.session_id=s.id),s.archived,s.execution_mode,s.involved_strategy FROM sessions s ` + where + ` ORDER BY s.last_active_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		s, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *s)
	}
	return out, rows.Err()
}

type scanner interface{ Scan(dest ...any) error }

func scanSession(row scanner) (*Session, error) {
	var s Session
	var arch int
	err := row.Scan(&s.ID, &s.Mode, &s.Name, &s.Cwd, &s.Status, &s.Model, &s.Provider, &s.Pid, &s.SessionFile, &s.CreatedAt, &s.LastActiveAt, &s.MessageCount, &arch, &s.ExecutionMode, &s.InvolvedStrategy)
	s.Archived = arch != 0
	if s.ExecutionMode == "" {
		s.ExecutionMode = "auto"
	}
	if s.InvolvedStrategy == "" {
		s.InvolvedStrategy = "virtual"
	}
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &s, err
}

func (d *DB) SetSessionStatus(id, status string) error {
	_, err := d.Exec(`UPDATE sessions SET status=?, last_active_at=? WHERE id=?`, status, now(), id)
	return err
}

func (d *DB) TouchSession(id string) error {
	_, err := d.Exec(`UPDATE sessions SET last_active_at=? WHERE id=?`, now(), id)
	return err
}

func (d *DB) SetSessionName(id, name string) error {
	_, err := d.Exec(`UPDATE sessions SET name=?, last_active_at=? WHERE id=?`, name, now(), id)
	return err
}

// SetSessionModel records the active model ("provider/modelId") and, when
// known, its provider. Keeps the picker and session cards truthful after
// /model, model cycling, or a remote switch.
func (d *DB) SetSessionModel(id, model, provider string) error {
	if provider == "" {
		_, err := d.Exec(`UPDATE sessions SET model=? WHERE id=?`, model, id)
		return err
	}
	_, err := d.Exec(`UPDATE sessions SET model=?, provider=? WHERE id=?`, model, provider, id)
	return err
}

func (d *DB) SetArchived(id string, archived bool) error {
	v := 0
	if archived {
		v = 1
	}
	_, err := d.Exec(`UPDATE sessions SET archived=?, last_active_at=? WHERE id=?`, v, now(), id)
	return err
}

// SetExecutionMode sets protocol-v2 involved mode. Empty string means "leave
// this column alone" so a client can change one field of the pair.
func (d *DB) SetExecutionMode(id, mode, strategy string) error {
	if mode == "" && strategy == "" {
		return nil
	}
	_, err := d.Exec(`UPDATE sessions SET
		execution_mode=CASE WHEN ?='' THEN execution_mode ELSE ? END,
		involved_strategy=CASE WHEN ?='' THEN involved_strategy ELSE ? END,
		last_active_at=? WHERE id=?`, mode, mode, strategy, strategy, now(), id)
	return err
}

func (d *DB) DeleteSession(id string) error {
	_, err := d.Exec(`DELETE FROM sessions WHERE id=?`, id)
	return err
}

// InsertMessage stores one raw session entry. Returns true if it was new.
func (d *DB) InsertMessage(sessionID, entryID, role, text, ts string, entry []byte) (bool, error) {
	if ts == "" {
		ts = now()
	}
	res, err := d.Exec(`INSERT OR IGNORE INTO messages(session_id,entry_id,role,text,entry,ts) VALUES(?,?,?,?,?,?)`,
		sessionID, entryID, role, text, string(entry), ts)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ListMessages returns messages ordered chronologically. If before > 0, returns
// the `limit` messages strictly older than that rowid (for chat scrollback,
// re-reversed by caller semantics: always returned ascending). If after > 0,
// returns the newest `limit` messages with rowid > after (live tail sync).
func (d *DB) ListMessages(sessionID string, limit int, before, after int64) ([]Message, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var rows *sql.Rows
	var err error
	switch {
	case before > 0:
		rows, err = d.Query(`SELECT entry_id,role,text,entry,ts,rowid FROM messages
			WHERE session_id=? AND rowid<? ORDER BY rowid DESC LIMIT ?`, sessionID, before, limit)
	case after > 0:
		rows, err = d.Query(`SELECT entry_id,role,text,entry,ts,rowid FROM messages
			WHERE session_id=? AND rowid>? ORDER BY rowid ASC LIMIT ?`, sessionID, after, limit)
	default:
		rows, err = d.Query(`SELECT entry_id,role,text,entry,ts,rowid FROM messages
			WHERE session_id=? ORDER BY rowid DESC LIMIT ?`, sessionID, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		var raw string
		if err := rows.Scan(&m.EntryID, &m.Role, &m.Text, &raw, &m.Ts, &m.Rowid); err != nil {
			return nil, err
		}
		m.Entry = json.RawMessage(raw)
		out = append(out, m)
	}
	// Return ascending.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, rows.Err()
}

// UserTexts returns the plain-text preview of the oldest `n` user messages.
func (d *DB) UserTexts(sessionID string, n int) ([]string, error) {
	rows, err := d.Query(`SELECT text FROM messages WHERE session_id=? AND role='user' ORDER BY rowid ASC LIMIT ?`, sessionID, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var t sql.NullString
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		if t.String != "" {
			out = append(out, t.String)
		}
	}
	return out, rows.Err()
}

func (d *DB) CountRole(sessionID, role string) (int, error) {
	var c int
	err := d.QueryRow(`SELECT COUNT(*) FROM messages WHERE session_id=? AND role=?`, sessionID, role).Scan(&c)
	return c, err
}

func (d *DB) GetFileOffset(path string) (int64, error) {
	var off int64
	err := d.QueryRow(`SELECT offset FROM files WHERE path=?`, path).Scan(&off)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return off, err
}

func (d *DB) SetFileOffset(path string, off int64) error {
	_, err := d.Exec(`INSERT INTO files(path,offset) VALUES(?,?) ON CONFLICT(path) DO UPDATE SET offset=excluded.offset`, path, off)
	return err
}
