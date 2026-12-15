package api

// /api/lsp/* — protocol-v2 §2 (multiplexed remote language servers).
//
// OWNER: agent B. The pool is daemon-scoped state (one daemon, one pool), so
// it lives here rather than on the frozen Server struct.

import (
	"net/http"

	"github.com/jbutlerdev/pidux/daemon/internal/lsp"
)

var lspPool = lsp.NewPool()

// LSPPool exposes the daemon-wide pool (shutdown and tests).
func LSPPool() *lsp.Pool { return lspPool }

func (s *Server) registerLSPRoutes(mux *http.ServeMux) {
	mux.Handle("POST /api/lsp/ensure", s.auth(lspPool.HandleEnsure))
	mux.Handle("GET /api/lsp/{lsp_id}", s.authWS(lspPool.Handle))
}
