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
)

func (s *Server) registerPresenceRoutes(mux *http.ServeMux) {
	mgr := s.presence
	// Client→server presence frames + eviction on socket close.
	s.hub.SetClientHandler(mgr.OnClient, mgr.OnClosed)
	// Tool calls in the session jsonl publish synthetic agent presence. The
	// hook is a list and the manager ignores sessions it does not own, so
	// several daemons in one process each see only their own activity.
	ingest.AddEntriesHook(mgr.OnEntries)
	mux.Handle("GET /api/presence", s.auth(mgr.HandleSnapshot))
}
