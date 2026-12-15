// Package changes stores proposed changes — the review queue behind
// protocol-v2 §4 "involved" mode. An agent in involved mode does not touch
// the working tree: its write/edit/delete calls land here as rows, and a human
// applies them (all of it, or individual hunks), rejects them, or steers the
// agent with a comment.
//
// State lives server-side (sqlite) for the same reasons goals do: it survives
// /reload, daemon restarts and reconnects, and the app and the IDE drive the
// same rows. The table is created HERE (internal/db is frozen for the v2
// build) with the same CREATE TABLE IF NOT EXISTS + guarded-ALTER pattern
// db.Open uses.
//
// Deliberately absent from this package: path resolution, atomic writes and
// hub broadcasts. Those are the api layer's job (resolveEditPath, the CAS
// writer in files.go, hub.NewEvent) and importing them here would put the
// daemon's path-security rules in two places.
package changes

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"github.com/jbutlerdev/pidux/daemon/internal/fsx"
)

// Status values, exactly as they cross the wire.
const (
	StatusPending  = "pending"
	StatusApplied  = "applied"
	StatusRejected = "rejected"
	StatusSteered  = "steered"
)

// Ops, likewise.
const (
	OpCreate = "create"
	OpEdit   = "edit"
	OpDelete = "delete"
)

// Hunk/oneOp live in diff.go.

// Change is one row of proposed_changes. Field names are the frozen wire
// names from docs/protocol-v2.md §4.
type Change struct {
	ID         string  `json:"id"`
	SessionID  string  `json:"session_id"`
	ToolCallID string  `json:"tool_call_id,omitempty"`
	Path       string  `json:"path"`
	Op         string  `json:"op"`
	BaseSHA256 *string `json:"base_sha256"`
	Content    *string `json:"content"`
	Hunks      []Hunk  `json:"hunks"`
	Status     string  `json:"status"`
	CreatedAt  string  `json:"created_at"`
	ResolvedAt string  `json:"resolved_at,omitempty"`
	Error      string  `json:"error,omitempty"`
}

// ProposeReq is the POST body of /api/sessions/{id}/changes/propose.
//
// Diff is accepted for wire compatibility but never trusted: hunks are always
// recomputed by the daemon (protocol-v2 §4 — a client-computed diff that
// disagrees with the UI is a bug, not a feature).
type ProposeReq struct {
	Path       string  `json:"path"`
	Op         string  `json:"op"`
	ToolCallID string  `json:"tool_call_id,omitempty"`
	BaseSHA256 *string `json:"base_sha256,omitempty"`
	Content    *string `json:"content,omitempty"`
	Diff       string  `json:"diff,omitempty"`
}

const ddl = `
CREATE TABLE IF NOT EXISTS proposed_changes (
  id           TEXT PRIMARY KEY,
  session_id   TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  tool_call_id TEXT,
  path         TEXT NOT NULL,
  op           TEXT NOT NULL,
  base_sha256  TEXT,
  content      TEXT,
  hunks        TEXT NOT NULL DEFAULT '[]',
  status       TEXT NOT NULL DEFAULT 'pending',
  created_at   TEXT NOT NULL,
  resolved_at  TEXT,
  error        TEXT
);
CREATE INDEX IF NOT EXISTS idx_proposed_changes_session ON proposed_changes(session_id);
`

// Store wraps the shared daemon DB handle (the internal/goals pattern).
type Store struct {
	d *db.DB
	// ddlErr is stashed rather than panicked at construction time so a
	// broken schema surfaces as an API error, not a dead daemon.
	ddlErr error
}

func NewStore(d *db.DB) *Store {
	s := &Store{d: d}
	for _, stmt := range strings.Split(ddl, ";") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := d.Exec(stmt); err != nil {
			s.ddlErr = fmt.Errorf("proposed_changes schema: %w", err)
			break
		}
	}
	// migration: columns added after the first v2 cut. Same guarded-ALTER
	// shape db.Open uses for sessions.archived / execution_mode.
	if s.ddlErr == nil {
		for _, col := range []struct{ name, def string }{
			{"error", "TEXT"},
		} {
			var have int
			if err := d.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('proposed_changes') WHERE name=?`, col.name).Scan(&have); err != nil {
				s.ddlErr = err
				break
			}
			if have == 0 {
				if _, err := d.Exec(`ALTER TABLE proposed_changes ADD COLUMN ` + col.name + ` ` + col.def); err != nil {
					s.ddlErr = err
					break
				}
			}
		}
	}
	return s
}

// Propose records one proposed change and computes its hunks ONCE, here.
//
// full is the already-resolved absolute target path (the api layer ran
// resolveEditPath against the session cwd); Path stays the client-relative
// form because that is what the review UI and `apply` re-validate later.
//
// base_sha256 is what apply will demand of the file on disk. A client that
// knows the hash (it read the file) sends it; otherwise we hash what is on
// disk now, so the row is always self-consistent with its hunks.
func (s *Store) Propose(sessionID, full string, req ProposeReq) (*Change, error) {
	if s.ddlErr != nil {
		return nil, s.ddlErr
	}
	if strings.TrimSpace(sessionID) == "" || strings.TrimSpace(req.Path) == "" {
		return nil, errors.New("session and path are required")
	}
	op := req.Op
	if op == "" {
		op = OpEdit
	}
	switch op {
	case OpCreate, OpEdit, OpDelete:
	default:
		return nil, fmt.Errorf("op must be create, edit or delete (got %q)", req.Op)
	}

	baseOnDisk, exists, hashed, err := readBase(full, op)
	if err != nil {
		return nil, err
	}
	// baseSHA is what apply will demand of the file on disk; baseContent is
	// what the hunks are computed against. Conflating them (storing the buffer
	// in base_sha256) makes every apply 409 "stale" — and would have let a
	// client that sends the buffer itself bypass the CAS entirely.
	var baseSHA, content *string
	base := &baseOnDisk
	switch op {
	case OpCreate:
		if req.Content == nil {
			return nil, errors.New("content is required for create")
		}
		if exists {
			// Re-creating over an existing file is an edit; the hunks must
			// show what the human is about to overwrite, and apply must CAS
			// on it rather than clobber blind.
			baseSHA = &hashed
		}
		content = req.Content
	case OpEdit:
		if req.Content == nil {
			return nil, errors.New("content is required for edit")
		}
		if !exists {
			return nil, fmt.Errorf("file does not exist: %s", req.Path)
		}
		baseSHA = &hashed
		content = req.Content
	case OpDelete:
		if !exists {
			return nil, fmt.Errorf("file does not exist: %s", req.Path)
		}
		baseSHA = &hashed
		content = nil
	}
	if req.BaseSHA256 != nil && *req.BaseSHA256 != "" {
		// A client that read the file earlier sends the hash it saw; keeping
		// that claim (rather than today's disk hash) is what makes a later
		// apply report "stale" instead of overwriting someone's work.
		b := *req.BaseSHA256
		baseSHA = &b
	}

	baseStr := ""
	if base != nil {
		baseStr = *base
	}
	proposedStr := ""
	if content != nil {
		proposedStr = *content
	}
	hunks, err := ComputeHunks(baseStr, proposedStr)
	if err != nil {
		return nil, err
	}
	hj, err := json.Marshal(hunks)
	if err != nil {
		return nil, err
	}
	if hunks == nil {
		hj = []byte("[]")
	}
	c := &Change{
		ID:         uuid.NewString(),
		SessionID:  sessionID,
		ToolCallID: req.ToolCallID,
		Path:       req.Path,
		Op:         op,
		BaseSHA256: baseSHA,
		Content:    content,
		Hunks:      hunks,
		Status:     StatusPending,
		CreatedAt:  time.Now().UTC().Format(time.RFC3339Nano),
	}
	var tc, anyBase, anyContent any
	if c.ToolCallID != "" {
		tc = c.ToolCallID
	}
	if c.BaseSHA256 != nil {
		anyBase = *c.BaseSHA256
	}
	if c.Content != nil {
		anyContent = *c.Content
	}
	if _, err := s.d.Exec(`INSERT INTO proposed_changes
		(id,session_id,tool_call_id,path,op,base_sha256,content,hunks,status,created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?)`,
		c.ID, c.SessionID, tc, c.Path, c.Op, anyBase, anyContent, string(hj), c.Status, c.CreatedAt); err != nil {
		return nil, err
	}
	return c, nil
}

// List returns every change for the session, oldest first. Resolved rows are
// included (the review UI keeps them visible until the session goes away);
// callers filter on status.
func (s *Store) List(sessionID string) ([]Change, error) {
	if s.ddlErr != nil {
		return nil, s.ddlErr
	}
	rows, err := s.d.Query(`SELECT `+cols+` FROM proposed_changes WHERE session_id=? ORDER BY rowid ASC`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Change
	for rows.Next() {
		c, err := scanChange(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// Get fetches one change scoped to its session — a change from another
// session reads as "not found", never as someone else's data.
func (s *Store) Get(sessionID, id string) (*Change, error) {
	if s.ddlErr != nil {
		return nil, s.ddlErr
	}
	row := s.d.QueryRow(`SELECT `+cols+` FROM proposed_changes WHERE session_id=? AND id=?`, sessionID, id)
	c, err := scanChange(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

const cols = `id,session_id,tool_call_id,path,op,base_sha256,content,hunks,status,created_at,resolved_at,error`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanChange(row rowScanner) (*Change, error) {
	var c Change
	var tc, base, content, resolved, errs sql.NullString
	var hunks string
	if err := row.Scan(&c.ID, &c.SessionID, &tc, &c.Path, &c.Op, &base, &content, &hunks,
		&c.Status, &c.CreatedAt, &resolved, &errs); err != nil {
		return nil, err
	}
	c.ToolCallID = tc.String
	c.Error = errs.String
	c.ResolvedAt = resolved.String
	if base.Valid {
		c.BaseSHA256 = &base.String
	}
	if content.Valid {
		c.Content = &content.String
	}
	if err := json.Unmarshal([]byte(hunks), &c.Hunks); err != nil {
		return nil, fmt.Errorf("hunks for %s: %w", c.ID, err)
	}
	return &c, nil
}

// SetStatus moves a row to applied/rejected/steered (or back to pending with
// an error message for the UI) and stamps resolved_at the first time it is
// resolved. Returns (nil, nil) when the id is not in this session.
func (s *Store) SetStatus(sessionID, id, status, errMsg string) (*Change, error) {
	if s.ddlErr != nil {
		return nil, s.ddlErr
	}
	switch status {
	case StatusPending, StatusApplied, StatusRejected, StatusSteered:
	default:
		return nil, fmt.Errorf("bad status %q", status)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res := status != StatusPending
	var resAt any
	if res {
		resAt = now
	}
	if _, err := s.d.Exec(`UPDATE proposed_changes SET status=?,
		resolved_at=COALESCE(resolved_at, ?),
		error=CASE WHEN ?='' THEN error ELSE ? END
		WHERE session_id=? AND id=?`, status, resAt, errMsg, errMsg, sessionID, id); err != nil {
		return nil, err
	}
	return s.Get(sessionID, id)
}

// Apply returns the buffer to write, from the stored hunks. With no hunk ids
// it is the stored proposed buffer verbatim (contract: "apply with no hunks
// applies the whole buffer"); with ids it patches just those hunks onto base,
// which the caller has just confirmed matches BaseSHA256 byte for byte.
//
// The whole-buffer path deliberately has no content parameter: what gets
// written is what was reviewed, never what a caller re-sends.
func (c *Change) Apply(base string, hunkIDs []int) (string, error) {
	if len(hunkIDs) == 0 {
		if c.Content == nil {
			return "", nil // delete: nothing to write, the caller unlinks
		}
		return *c.Content, nil
	}
	return ApplyHunks(c.Hunks, base, hunkIDs)
}

// SteerPrompt renders the prompt steer queues on the session. One sentence
// per selected hunk, in the contract's exact shape; with no hunk selection
// the hunk reference is dropped rather than invented as "#0".
func SteerPrompt(c *Change, hunkIDs []int, comment string) string {
	comment = strings.TrimSpace(comment)
	if comment == "" {
		comment = "the change is wrong"
	}
	valid := make(map[int]bool, len(c.Hunks))
	for _, h := range c.Hunks {
		valid[h.ID] = true
	}
	var parts []string
	seen := map[int]bool{}
	for _, id := range hunkIDs {
		if !valid[id] || seen[id] {
			continue
		}
		seen[id] = true
		parts = append(parts, fmt.Sprintf("Change to `%s` hunk #%d rejected: %s. Please redo it.", c.Path, id, comment))
	}
	if len(parts) == 0 {
		parts = append(parts, fmt.Sprintf("Change to `%s` rejected: %s. Please redo it.", c.Path, comment))
	}
	return strings.Join(parts, " ")
}

// Remove drops a session's rows. Not called by the api today: the FK's
// ON DELETE CASCADE covers purge-deletes, so this only serves callers that
// clear the queue without deleting the session.
func (s *Store) Remove(sessionID string) (int, error) {
	if s.ddlErr != nil {
		return 0, s.ddlErr
	}
	res, err := s.d.Exec(`DELETE FROM proposed_changes WHERE session_id=?`, sessionID)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// sha256Hex is api.hashBytes (files.go) — the api layer enforces the CAS with
// it at apply time; this is the same function, kept local because importing
// internal/api from here would be a cycle.
func sha256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// maxBaseBytes is the editing cap itself (fsx owns the number); a base above
// it cannot be previewed anyway.
const maxBaseBytes = fsx.MaxBytes

// readBase returns the file's current text, whether it exists, and the sha256
// apply will demand of it.
//
// A base over the cap is refused rather than slurped: the text exists only to
// build a preview and apply re-reads it through the capped read path, so
// reading a 2 GB artifact (a model file, a dataset, a lockfile somebody
// committed) into memory to diff it is a memory DoS on the one box that runs
// the daemon. Delete is exempt because it needs no text — only the hash, which
// is streamed.
//
// shortcut: an oversized delete therefore carries no hunk preview (its base
// text is empty); the UI shows the path and the delete op. Upgrade by showing
// a "file too large to preview" state if that ever reads as broken.
func readBase(full, op string) (string, bool, string, error) {
	st, err := os.Stat(full)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, sha256Hex(""), nil
	}
	if err != nil {
		return "", false, "", err
	}
	if st.Size() > maxBaseBytes {
		if op != OpDelete {
			return "", false, "", fmt.Errorf("file is %d bytes, over the %d byte preview cap", st.Size(), maxBaseBytes)
		}
		f, err := os.Open(full)
		if err != nil {
			return "", false, "", err
		}
		defer f.Close()
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			return "", false, "", err
		}
		return "", true, hex.EncodeToString(h.Sum(nil)), nil
	}
	b, err := os.ReadFile(full)
	if err != nil {
		return "", false, "", err
	}
	return string(b), true, sha256Hex(string(b)), nil
}
