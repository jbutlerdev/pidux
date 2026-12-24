package api

// routes_bulk.go — the whole fleet's pane state in three calls.
//
// The desktop pane needs every session's pending changes, published cards and blocked
// questions before it can paint. It used to ask per session, because that is the only
// route the protocol had: on a real person's box, where the sweep adopts every pi session
// in ~/.pi/agent/sessions as a `history` row, one window's first paint cost three HTTP
// requests for each of 371 sessions and the panels stayed empty for minutes. The daemon
// already holds all of it in memory, so the loop belongs here, where it costs microseconds,
// and the client gets one request per thing it renders.
//
// Shapes are the per-session routes' shapes plus session_id: a pane that cannot tell which
// session a change or a card belongs to cannot put it on screen.

import (
	"encoding/json"
	"net/http"
)

func (s *Server) registerBulkHydrateRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/changes", s.auth(s.handleAllChanges))
	mux.Handle("GET /api/components", s.auth(s.handleAllComponents))
	mux.Handle("GET /api/dialogs", s.auth(s.handleAllDialogs))
}

// sessions is every row the daemon knows, in one read. Iterating the DB rather than any
// store's own keys is what keeps a deleted session's leftovers out of the reply: the row is
// gone, so nothing asks its store.
func (s *Server) sessions() []dbSession {
	list, err := s.db.ListSessions(nil)
	if err != nil {
		return nil
	}
	out := make([]dbSession, 0, len(list))
	for _, sess := range list {
		out = append(out, dbSession{ID: sess.ID, Mode: sess.Mode})
	}
	return out
}

// dbSession is the two fields this file reads. Naming them beats reaching for the db type
// everywhere the fleet-wide list is walked.
type dbSession struct {
	ID   string
	Mode string
}

// handleAllChanges GET /api/changes — every session's proposed changes at once.
func (s *Server) handleAllChanges(w http.ResponseWriter, r *http.Request) {
	all := []any{}
	for _, sess := range s.sessions() {
		list, err := s.changeStore().List(sess.ID)
		if err != nil {
			// One session's store failing must not cost the pane the other sessions'
			// reviews: skip it, keep answering. The per-session route still says why.
			continue
		}
		for _, c := range list {
			all = append(all, c)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"changes": all})
}

// handleAllComponents GET /api/components — every session's published cards at once.
func (s *Server) handleAllComponents(w http.ResponseWriter, r *http.Request) {
	all := []any{}
	for _, sess := range s.sessions() {
		for _, card := range s.comps.List(sess.ID) {
			// The stored card does not carry its session (it lives in a per-session
			// namespace), and the pane needs the owner to route it to the right strip.
			all = append(all, map[string]any{
				"id":         card.ID,
				"session_id": sess.ID,
				"title":      card.Title,
				"tree":       card.Tree,
				"updated_at": card.UpdatedAt,
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"components": all})
}

// handleAllDialogs GET /api/dialogs — every question a hosted agent is blocked on.
//
// Only hosted sessions are asked: an attached one answers its own prompts in the TUI it was
// started in, so it cannot be blocked on us, and asking would make this call cost one lookup
// per terminal session on the box.
func (s *Server) handleAllDialogs(w http.ResponseWriter, r *http.Request) {
	all := []any{}
	for _, sess := range s.sessions() {
		if sess.Mode != "hosted" {
			continue
		}
		for _, raw := range s.hosted.PendingDialogs(sess.ID) {
			var obj map[string]any
			if err := json.Unmarshal(raw, &obj); err != nil {
				continue
			}
			obj["session_id"] = sess.ID
			all = append(all, obj)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"dialogs": all})
}
