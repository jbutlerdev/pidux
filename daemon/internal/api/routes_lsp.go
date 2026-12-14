package api

// /api/lsp/* — protocol-v2 §2 (multiplexed remote language servers).
//
// OWNER: agent B. Placeholder; replace the bodies, keep the function name.
// server.go / hub.go / db.go are frozen for this build.

import (
	"net/http"
)

func (s *Server) registerLSPRoutes(mux *http.ServeMux) {
	notImpl := func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, http.StatusNotImplemented, "lsp: not implemented")
	}
	mux.Handle("POST /api/lsp/ensure", s.auth(notImpl))
	mux.Handle("GET /api/lsp/{lsp_id}", s.authWS(notImpl))
}
