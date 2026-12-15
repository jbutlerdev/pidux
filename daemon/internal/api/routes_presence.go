package api

// Presence — protocol-v2 §3 (ephemeral cursors + synthetic agent presence).
//
// OWNER: agent B. Presence rides the existing /ws hub: the hub calls the
// handlers installed with hub.SetClientHandler (hub.go is frozen — that hook
// is the seam), and synthetic agent actors come from the ingest hook. Nothing
// here touches sqlite.

import (
	"net/http"

	"github.com/jbutlerdev/pidux/daemon/internal/ingest"
	"github.com/jbutlerdev/pidux/daemon/internal/presence"
)

// presenceMgr is daemon-scoped state (one sweeper goroutine per daemon), kept
// here so Server.Close can stop it — the Server struct itself is frozen.
var presenceMgr *presence.Manager

func (s *Server) registerPresenceRoutes(mux *http.ServeMux) {
	mgr := presence.NewManager(s.db, s.hub)
	presenceMgr = mgr
	// Client→server presence frames + eviction on socket close.
	s.hub.SetClientHandler(mgr.OnClient, mgr.OnClosed)
	// Tool calls in the session jsonl publish synthetic agent presence.
	ingest.OnEntries = mgr.OnEntries
	mux.Handle("GET /api/presence", s.auth(mgr.HandleSnapshot))
}
