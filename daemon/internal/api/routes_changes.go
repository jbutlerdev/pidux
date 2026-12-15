package api

// Involved mode — protocol-v2 §4 (proposed changes, apply/reject/steer).
//
// OWNER: agent C. The review queue for "involved" sessions: an agent's
// write/edit/delete is recorded as a row (daemon-computed hunks and nothing
// else), and a human applies it — whole buffer or selected hunks — rejects it,
// or steers the agent with a comment.
//
// This file owns the HTTP shape and everything that must be enforced at a
// trust boundary: path re-validation (resolveEditPath), the compare-and-swap
// on the base sha256, and the atomic write (writeFileAtomic, the same code
// path handleFileWrite uses). The diff/hunk math and the rows live in
// internal/changes; broadcasts go out here so every transition — propose,
// apply, reject, steer — reaches the app and the IDE identically.
//
// virtual vs worktree makes no difference to apply: the target is always the
// session cwd (protocol-v2 §4), so there is exactly one write path.

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"

	"github.com/jbutlerdev/pidux/daemon/internal/changes"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
	"github.com/jbutlerdev/pidux/daemon/internal/ingest"
)

// changeStore is the daemon-wide involved-mode queue. It hangs off Server
// (built in New) rather than a package-level cache: the old lazy sync.Map
// keyed by *db.DB kept a store alive per database handle for the life of the
// process, which is one permanent entry per test.
func (s *Server) changeStore() *changes.Store { return s.changes }

func (s *Server) registerChangeRoutes(mux *http.ServeMux) {
	mux.Handle("PUT /api/sessions/{id}/mode", s.auth(s.handleSessionMode))
	mux.Handle("GET /api/sessions/{id}/changes", s.auth(s.handleChangeList))
	mux.Handle("POST /api/sessions/{id}/changes/propose", s.auth(s.handleChangePropose))
	mux.Handle("POST /api/sessions/{id}/changes/apply", s.auth(s.handleChangeApply))
	mux.Handle("POST /api/sessions/{id}/changes/reject", s.auth(s.handleChangeReject))
	mux.Handle("POST /api/sessions/{id}/changes/steer", s.auth(s.handleChangeSteer))
}

// publishChange is the one fan-out point for the queue.
func (s *Server) publishChange(sessionID string, c *changes.Change) {
	s.hub.Broadcast(hub.NewEvent("proposed_change", sessionID, c))
}

// ── mode ───────────────────────────────────────────────────────────────────

// handleSessionMode PUT /api/sessions/{id}/mode {execution_mode, involved_strategy}
// Either field may be omitted ("" = leave that column alone, per
// db.SetExecutionMode). The session is re-broadcast so open clients re-render
// their review affordances immediately.
func (s *Server) handleSessionMode(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		ExecutionMode    string `json:"execution_mode"`
		InvolvedStrategy string `json:"involved_strategy"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	switch req.ExecutionMode {
	case "", "auto", "involved":
	default:
		writeErr(w, http.StatusBadRequest, `execution_mode must be "auto" or "involved"`)
		return
	}
	switch req.InvolvedStrategy {
	case "", "virtual", "worktree":
	default:
		writeErr(w, http.StatusBadRequest, `involved_strategy must be "virtual" or "worktree"`)
		return
	}
	sess, err := s.db.GetSession(id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if sess == nil {
		writeErr(w, http.StatusNotFound, "session not found")
		return
	}
	if err := s.db.SetExecutionMode(id, req.ExecutionMode, req.InvolvedStrategy); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	sess, _ = s.db.GetSession(id)
	ingest.BroadcastSession(s.db, s.hub, id)
	writeJSON(w, http.StatusOK, sess)
}

// ── list ───────────────────────────────────────────────────────────────────

// handleChangeList GET /api/sessions/{id}/changes → {"changes":[...]}
// Resolved rows are included (oldest first); the review UI filters on status.
func (s *Server) handleChangeList(w http.ResponseWriter, r *http.Request) {
	list, err := s.changeStore().List(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if list == nil {
		list = []changes.Change{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"changes": list})
}

// ── propose ────────────────────────────────────────────────────────────────

// handleChangePropose POST /api/sessions/{id}/changes/propose
// Records the change and its hunks. Nothing touches disk here — that is the
// entire point of involved mode.
func (s *Server) handleChangePropose(w http.ResponseWriter, r *http.Request) {
	cwd, ok := s.sessionCwd(w, r)
	if !ok {
		return
	}
	var req changes.ProposeReq
	// +1024 slack mirrors handleFileWrite so a body exactly at the cap still
	// decodes and gets the clearer 413 below rather than a json error.
	if err := json.NewDecoder(io.LimitReader(r.Body, editMaxBytes+1024)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json: "+err.Error())
		return
	}
	if req.Content != nil && len(*req.Content) > editMaxBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "content exceeds the 1 MB editing cap")
		return
	}
	full, err := resolveEditPath(cwd, req.Path)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	c, err := s.changeStore().Propose(r.PathValue("id"), full, req)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.publishChange(c.SessionID, c)
	writeJSON(w, http.StatusOK, c)
}

// ── apply ──────────────────────────────────────────────────────────────────

// handleChangeApply POST /api/sessions/{id}/changes/apply {id, hunks?}
//
// Re-validated at apply time, never at trust-me time: the path is resolved
// against the session cwd again, and the file on disk must still hash to the
// row's base_sha256 — the agent may have edited it since the proposal, and a
// stale base means we would clobber someone's work. That is 409 "stale".
func (s *Server) handleChangeApply(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cwd, ok := s.sessionCwd(w, r)
	if !ok {
		return
	}
	var req struct {
		ID    string `json:"id"`
		Hunks []int  `json:"hunks"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	st := s.changeStore()
	c, err := st.Get(id, req.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if c == nil {
		writeErr(w, http.StatusNotFound, "change not found")
		return
	}
	if c.Status != changes.StatusPending {
		writeErr(w, http.StatusConflict, "change is already "+c.Status)
		return
	}
	full, err := resolveEditPath(cwd, c.Path)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// CAS: compare the disk against the base the hunks were computed from.
	// Read ONCE — hashing one read and writing from another would leave a
	// window where the agent's write slips in between the two.
	var baseBytes []byte
	base := ""
	if b, err := os.ReadFile(full); err == nil {
		if len(b) > editMaxBytes {
			writeErr(w, http.StatusRequestEntityTooLarge, "file on disk exceeds the editing cap")
			return
		}
		baseBytes = b
		base = string(b)
	} else if !os.IsNotExist(err) {
		writeErr(w, http.StatusForbidden, err.Error())
		return
	}
	cur := ""
	if baseBytes != nil {
		cur = hashBytes(baseBytes)
	}
	want := ""
	if c.BaseSHA256 != nil {
		want = *c.BaseSHA256
	}
	if cur != want {
		// cur=="" && want=="" is the create path and passes; anything else
		// means the file moved (or vanished) since the review.
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "stale", "sha256": cur,
			"detail": "the file changed since this was proposed — reload and re-propose",
		})
		return
	}

	out, err := c.Apply(base, req.Hunks)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if c.Op == changes.OpDelete {
		if err := os.Remove(full); err != nil && !os.IsNotExist(err) {
			if upd, uerr := st.SetStatus(id, c.ID, changes.StatusPending, err.Error()); uerr == nil && upd != nil {
				s.publishChange(id, upd)
			}
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	} else {
		// A create may introduce a new directory tree; the atomic writer puts
		// its temp file next to the target, so the parent has to exist.
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if err := writeFileAtomic(full, out); err != nil {
			// Keep the row pending and tell the reviewer why, rather than
			// marking a change applied that never reached disk.
			if upd, uerr := st.SetStatus(id, c.ID, changes.StatusPending, err.Error()); uerr == nil && upd != nil {
				s.publishChange(id, upd)
			}
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	done, err := st.SetStatus(id, c.ID, changes.StatusApplied, "")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if done == nil {
		writeErr(w, http.StatusNotFound, "change not found")
		return
	}
	s.publishChange(id, done)
	writeJSON(w, http.StatusOK, done)
}

// ── reject / steer ─────────────────────────────────────────────────────────

// handleChangeReject POST /api/sessions/{id}/changes/reject {id}
// Drops the proposal; the file is left exactly as it is.
func (s *Server) handleChangeReject(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	st := s.changeStore()
	c, err := st.Get(id, req.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if c == nil {
		writeErr(w, http.StatusNotFound, "change not found")
		return
	}
	done, err := st.SetStatus(id, c.ID, changes.StatusRejected, "")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if done == nil {
		writeErr(w, http.StatusNotFound, "change not found")
		return
	}
	s.publishChange(id, done)
	writeJSON(w, http.StatusOK, done)
}

// handleChangeSteer POST /api/sessions/{id}/changes/steer {id, hunks?, comment}
// Applies nothing and asks the agent for a redo: the prompt described in the
// contract is queued on the hosted session. Delivery is best-effort — a
// session with no live child still gets its row marked, because a review pane
// that fails to update is worse than one that silently cannot steer.
func (s *Server) handleChangeSteer(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		ID      string `json:"id"`
		Hunks   []int  `json:"hunks"`
		Comment string `json:"comment"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	st := s.changeStore()
	c, err := st.Get(id, req.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if c == nil {
		writeErr(w, http.StatusNotFound, "change not found")
		return
	}
	text := changes.SteerPrompt(c, req.Hunks, req.Comment)
	done, err := st.SetStatus(id, c.ID, changes.StatusSteered, "")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if done == nil {
		writeErr(w, http.StatusNotFound, "change not found")
		return
	}
	s.publishChange(id, done)
	delivered := false
	if s.hosted != nil && s.hosted.IsHosted(id) {
		if _, err := s.hosted.Prompt(id, text, ""); err != nil {
			log.Printf("steer %s %s: prompt: %v", id, c.ID, err)
		} else {
			delivered = true
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "delivered": delivered, "prompt": text})
}
