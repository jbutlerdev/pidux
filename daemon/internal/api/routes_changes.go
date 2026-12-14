package api

// Involved mode — protocol-v2 §4 (proposed changes, apply/reject/steer).
//
// OWNER: agent C. Placeholder; replace the bodies, keep the function name.
// db.go already carries the sessions.execution_mode / sessions.involved_strategy
// columns and db.SetExecutionMode; the proposed_changes table lives in your
// own package (see internal/goals for the "store over *db.DB" pattern).

import (
	"net/http"
)

func (s *Server) registerChangeRoutes(mux *http.ServeMux) {
	notImpl := func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, http.StatusNotImplemented, "changes: not implemented")
	}
	mux.Handle("PUT /api/sessions/{id}/mode", s.auth(notImpl))
	mux.Handle("GET /api/sessions/{id}/changes", s.auth(notImpl))
	mux.Handle("POST /api/sessions/{id}/changes/propose", s.auth(notImpl))
	mux.Handle("POST /api/sessions/{id}/changes/apply", s.auth(notImpl))
	mux.Handle("POST /api/sessions/{id}/changes/reject", s.auth(notImpl))
	mux.Handle("POST /api/sessions/{id}/changes/steer", s.auth(notImpl))
}
