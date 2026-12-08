package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/jbutlerdev/pidux/daemon/internal/goals"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
)

// ── REST (app + hosted children) ──────────────────────────────────────────

// handleGoals lists a session's goals. GET /api/sessions/{id}/goals
func (s *Server) handleGoals(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	gs, err := s.goals.List(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if gs == nil {
		gs = []goals.Goal{}
	}
	writeJSON(w, 200, map[string]any{"goals": gs})
}

// handleGoalAdd POST /api/sessions/{id}/goals {text}
func (s *Server) handleGoalAdd(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "bad json")
		return
	}
	g, err := s.goals.Add(id, req.Text)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	s.publishGoalComponent(id)
	writeJSON(w, 200, g)
}

// handleGoalToggle POST /api/sessions/{id}/goals/toggle {id, done?, note?}
// done omitted → flip whatever it is now.
func (s *Server) handleGoalToggle(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		ID   int64  `json:"id"`
		Done *bool  `json:"done"`
		Note string `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "bad json")
		return
	}
	want := true
	if req.Done != nil {
		want = *req.Done
	} else {
		gs, _ := s.goals.List(id)
		for _, g := range gs {
			if g.ID == req.ID {
				want = !g.Done
				break
			}
		}
	}
	ok, err := s.goals.SetDone(id, req.ID, want, req.Note)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if !ok {
		writeErr(w, 404, "goal not found")
		return
	}
	s.publishGoalComponent(id)
	writeJSON(w, 200, map[string]any{"ok": true})
}

// handleGoalRemove POST /api/sessions/{id}/goals/remove {id}
func (s *Server) handleGoalRemove(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "bad json")
		return
	}
	ok, err := s.goals.Remove(id, req.ID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if !ok {
		writeErr(w, 404, "goal not found")
		return
	}
	s.publishGoalComponent(id)
	writeJSON(w, 200, map[string]any{"ok": true})
}

// handleGoalClear POST /api/sessions/{id}/goals/clear {}
func (s *Server) handleGoalClear(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	n, err := s.goals.Clear(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.publishGoalComponent(id)
	writeJSON(w, 200, map[string]any{"ok": true, "removed": n})
}

// ── extension WS (attached sessions; hosted children use the REST above) ──

// handleExtGoal serves {type:"goal", action, ...} from the extension and
// replies {type:"goal_result", req_id, ...}. Positions (1-based, as shown
// in /goal list) are resolved client-side to ids; the daemon only speaks ids.
func (s *Server) handleExtGoal(conn extWriter, m extMsg) {
	reply := func(v map[string]any) { _ = conn.WriteJSON(v) }
	base := map[string]any{"type": "goal_result", "req_id": m.ReqID, "session_id": m.SessionID}
	switch m.Action {
	case "add":
		g, err := s.goals.Add(m.SessionID, m.Text)
		if err != nil {
			reply(merge(base, map[string]any{"error": err.Error()}))
			return
		}
		s.publishGoalComponent(m.SessionID)
		reply(merge(base, map[string]any{"goal": g}))
	case "list":
		gs, err := s.goals.List(m.SessionID)
		if err != nil {
			reply(merge(base, map[string]any{"error": err.Error()}))
			return
		}
		if gs == nil {
			gs = []goals.Goal{}
		}
		reply(merge(base, map[string]any{"goals": gs}))
	case "toggle":
		id, err := strconv.ParseInt(m.Value, 10, 64)
		if err != nil {
			reply(merge(base, map[string]any{"error": "bad id"}))
			return
		}
		want := true
		gs, _ := s.goals.List(m.SessionID)
		for _, g := range gs {
			if g.ID == id {
				want = !g.Done
				break
			}
		}
		ok, err := s.goals.SetDone(m.SessionID, id, want, m.Note)
		if err != nil || !ok {
			reply(merge(base, map[string]any{"error": "goal not found"}))
			return
		}
		s.publishGoalComponent(m.SessionID)
		reply(merge(base, map[string]any{"ok": true, "done": want}))
	case "rm":
		id, err := strconv.ParseInt(m.Value, 10, 64)
		if err != nil {
			reply(merge(base, map[string]any{"error": "bad id"}))
			return
		}
		ok, err := s.goals.Remove(m.SessionID, id)
		if err != nil || !ok {
			reply(merge(base, map[string]any{"error": "goal not found"}))
			return
		}
		s.publishGoalComponent(m.SessionID)
		reply(merge(base, map[string]any{"ok": true}))
	case "clear":
		n, err := s.goals.Clear(m.SessionID)
		if err != nil {
			reply(merge(base, map[string]any{"error": err.Error()}))
			return
		}
		s.publishGoalComponent(m.SessionID)
		reply(merge(base, map[string]any{"ok": true, "removed": n}))
	default:
		reply(merge(base, map[string]any{"error": "unknown goal action: " + m.Action}))
	}
}

// ── daemon-owned component (consumer #2 of the component schema) ──────────

// publishGoalComponent renders the session's goals as a checkbox card with
// a progress bar and per-item toggle/remove buttons. Empty goal list drops
// the component entirely.
func (s *Server) publishGoalComponent(sessionID string) {
	gs, _ := s.goals.List(sessionID)
	if len(gs) == 0 {
		if s.comps.Remove(sessionID, "pidux:goal") {
			s.hub.Broadcast(hub.NewEvent("component_remove", sessionID, map[string]string{"id": "pidux:goal"}))
		}
		return
	}
	done := 0
	var fb strings.Builder
	rows := make([]any, 0, len(gs))
	for _, g := range gs {
		if g.Done {
			done++
		}
		if fb.Len() > 0 {
			fb.WriteString("; ")
		}
		mark := "☐"
		if g.Done {
			mark = "☑"
		}
		fb.WriteString(mark + " " + g.Text)
		row := map[string]any{
			"type": "row",
			"text": g.Text,
			"children": []any{
				map[string]any{"type": "status-chip",
					"text": map[bool]string{true: "done", false: "open"}[g.Done],
					"tone": map[bool]string{true: "ok", false: "info"}[g.Done]},
				map[string]any{"type": "text", "text": g.Text},
				map[string]any{"type": "button-row", "buttons": []any{
					map[string]any{"label": map[bool]string{true: "undo", false: "done"}[g.Done],
						"action": "toggle", "value": strconv.FormatInt(g.ID, 10)},
					map[string]any{"label": "rm", "action": "rm", "tone": "error",
						"value": strconv.FormatInt(g.ID, 10)},
				}},
			},
		}
		if g.Note != "" {
			row["note"] = g.Note
			fb.WriteString(" (" + g.Note + ")")
		}
		rows = append(rows, row)
	}
	children := append([]any{map[string]any{
		"type": "progress", "label": doneLabel(done, len(gs)),
		"value": done, "max": len(gs),
	}}, rows...)
	tree, _ := json.Marshal(map[string]any{
		"type": "card", "title": "Goals",
		"text": fb.String(), "children": children,
	})
	if c, err := s.comps.Set(sessionID, "pidux:goal", "Goals", tree); err == nil {
		s.hub.Broadcast(hub.NewEvent("component", sessionID, c))
	}
}

func doneLabel(done, total int) string {
	if done == total {
		return "all done"
	}
	return strconv.Itoa(done) + "/" + strconv.Itoa(total) + " done"
}

// goalAction handles presses on the pidux:goal card.
func (s *Server) goalAction(sessionID, action, value string) error {
	switch action {
	case "toggle":
		id, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return errBadRequest
		}
		gs, _ := s.goals.List(sessionID)
		want := true
		for _, g := range gs {
			if g.ID == id {
				want = !g.Done
				break
			}
		}
		if ok, err := s.goals.SetDone(sessionID, id, want, ""); err != nil {
			return err
		} else if !ok {
			return errNotFound
		}
		s.publishGoalComponent(sessionID)
		return nil
	case "rm":
		id, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return errBadRequest
		}
		if ok, err := s.goals.Remove(sessionID, id); err != nil {
			return err
		} else if !ok {
			return errNotFound
		}
		s.publishGoalComponent(sessionID)
		return nil
	case "clear":
		if _, err := s.goals.Clear(sessionID); err != nil {
			return err
		}
		s.publishGoalComponent(sessionID)
		return nil
	}
	return errBadRequest
}
