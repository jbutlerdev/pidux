// Package goals stores per-session goal checklists — the small "what this
// session is trying to achieve" ledger that the daemon renders into the
// chat as a live checkbox-list component. State lives server-side (sqlite)
// so it survives /reload, restarts and reconnects, and so both the pi
// extension (attached over WS, hosted over REST) and the app can drive it.
package goals

import (
	"errors"
	"strings"
	"time"

	"github.com/jbutlerdev/pidux/daemon/internal/db"
)

// Goal is one checklist entry. ID is the rowid; clients address entries by
// it (the UI shows 1-based positions, the extension resolves position→id).
type Goal struct {
	ID        int64  `json:"id"`
	SessionID string `json:"session_id"`
	Text      string `json:"text"`
	Done      bool   `json:"done"`
	Note      string `json:"note,omitempty"`
	CreatedAt string `json:"created_at"`
}

// Store wraps the shared daemon DB handle.
type Store struct{ d *db.DB }

func NewStore(d *db.DB) *Store { return &Store{d: d} }

func (s *Store) Add(sessionID, text string) (*Goal, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, errors.New("goal text is required")
	}
	if len(text) > 280 {
		text = text[:280]
	}
	created := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := s.d.Exec(`INSERT INTO goals (session_id, text, done, note, created_at) VALUES (?,?,0,'',?)`,
		sessionID, text, created)
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return &Goal{ID: id, SessionID: sessionID, Text: text, Done: false, CreatedAt: created}, nil
}

func (s *Store) List(sessionID string) ([]Goal, error) {
	rows, err := s.d.Query(`SELECT id, session_id, text, done, note, created_at FROM goals
		WHERE session_id=? ORDER BY done ASC, id ASC`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Goal
	for rows.Next() {
		var g Goal
		var done int
		if err := rows.Scan(&g.ID, &g.SessionID, &g.Text, &done, &g.Note, &g.CreatedAt); err != nil {
			return nil, err
		}
		g.Done = done == 1
		out = append(out, g)
	}
	return out, nil
}

// SetDone flips or sets an entry's state; also updates the free-form note
// when one is given (e.g. "in review"). Returns false when the id is not in
// this session.
func (s *Store) SetDone(sessionID string, id int64, done bool, note string) (bool, error) {
	res, err := s.d.Exec(`UPDATE goals SET done=?, note=CASE WHEN ?='' THEN note ELSE ? END
		WHERE id=? AND session_id=?`, b2i(done), note, note, id, sessionID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (s *Store) Remove(sessionID string, id int64) (bool, error) {
	res, err := s.d.Exec(`DELETE FROM goals WHERE id=? AND session_id=?`, id, sessionID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// Clear removes every entry (both done and open) and reports how many went.
func (s *Store) Clear(sessionID string) (int, error) {
	res, err := s.d.Exec(`DELETE FROM goals WHERE session_id=?`, sessionID)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
