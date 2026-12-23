package api

// GET /api/sessions/{id}/dialogs — the ctx.ui questions a hosted agent is blocked on.
// Route is thin: the record lives in hosted.Manager, taken as the frame is broadcast.

import (
	"encoding/json"
	"net/http"
)

// handleSessionDialogs lists the ctx.ui questions this session is blocked on.
//
// The frames themselves go out over the hub as `session_ui`. This route exists because
// a frame only reaches whoever is connected at the instant it is sent, and the hub's
// delivery policy promises the opposite of a lost frame: "never drop; disconnect the
// slow client so it reconnects and re-hydrates from the daemon's records". A dialog was
// the one event with no record behind it, so a window opened after the agent asked —
// reconnecting mid-turn, or simply opened on a session another client had been watching
// — showed nothing, and the agent waited forever for an answer nobody could see. The
// pane's answer to "what is this session waiting for" has to be a question the daemon
// can still answer after a reboot of the *client*.
//
// Records are the child's own JSON, passed through: the id in them is what a client must
// echo back to POST /api/sessions/{id}/extension_ui_response, and rewriting the shape
// here would only invent a place for the two to disagree.
func (s *Server) handleSessionDialogs(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if sess, _ := s.db.GetSession(id); sess == nil {
		writeErr(w, 404, "no such session")
		return
	}
	dialogs := s.hosted.PendingDialogs(id)
	if dialogs == nil {
		// An empty list, not null: a client folding these rows into the same state as the
		// live frames should not have to handle two kinds of "nothing".
		dialogs = []json.RawMessage{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"dialogs": dialogs})
}
