package api

// /api/lsp/* — protocol-v2 §2 (multiplexed remote language servers).
//
// OWNER: agent B.

import (
	"net/http"

	"github.com/jbutlerdev/pidux/daemon/internal/lsp"
)

// LSPPool exposes this daemon's pool (shutdown and tests).
func (s *Server) LSPPool() *lsp.Pool { return s.lspP }

func (s *Server) registerLSPRoutes(mux *http.ServeMux) {
	mux.Handle("POST /api/lsp/ensure", s.auth(s.lspP.HandleEnsure))
	mux.Handle("GET /api/lsp/{lsp_id}", s.authWS(s.lspP.Handle))
}
