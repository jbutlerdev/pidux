package api

// Presence — protocol-v2 §3 (ephemeral cursors + synthetic agent presence).
//
// OWNER: agent B. Placeholder; replace the bodies, keep the function name.
// Presence rides the existing /ws hub: the hub calls the handler installed
// with hub.SetClientHandler (hub.go is frozen — use that hook).

import (
	"net/http"
)

func (s *Server) registerPresenceRoutes(mux *http.ServeMux) {
	notImpl := func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, http.StatusNotImplemented, "presence: not implemented")
	}
	mux.Handle("GET /api/presence", s.auth(notImpl))
}
