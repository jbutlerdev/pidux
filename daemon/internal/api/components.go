package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jbutlerdev/pidux/daemon/internal/components"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
)

// humanNext turns a stored RFC3339 next-run into something a chat card can
// show ("in 2h", "due") — raw ISO timestamps read like a crash log.
func humanNext(iso string) string {
	if iso == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, iso)
	if err != nil {
		return iso
	}
	d := time.Until(t)
	switch {
	case d <= 0:
		return "due"
	case d < time.Minute:
		return "in <1m"
	case d < time.Hour:
		return "in " + strconv.Itoa(int(d.Minutes())) + "m"
	case d < 48*time.Hour:
		h := int(d.Hours())
		if m := int(d.Minutes()) - h*60; m >= 30 {
			return fmt.Sprintf("in %dh%02dm", h, m)
		}
		return fmt.Sprintf("in %dh", h)
	default:
		return "in " + strconv.Itoa(int(d.Hours()/24)) + "d"
	}
}

// handleComponents returns a session's currently-published components so a
// client that just opened the chat renders the live state before any delta
// arrives. GET /api/sessions/{id}/components
func (s *Server) handleComponents(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	// keep the daemon-owned cards fresh on open (cron list + goal checklist)
	s.publishCronComponent(id)
	s.publishGoalComponent(id)
	writeJSON(w, 200, map[string]any{"components": s.comps.List(id)})
}

// handleComponentPublish lets a hosted pi child publish a component tree.
// Hosted children run with PIDUX_HOSTED=1 and never open the extension WS,
// so they reach the same store over REST (the same split as /goal and /cron).
// POST /api/sessions/{id}/component {id, title?, tree}
func (s *Server) handleComponentPublish(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	if sess, _ := s.db.GetSession(sid); sess == nil {
		writeErr(w, 404, "no such session")
		return
	}
	var req struct {
		ID    string          `json:"id"`
		Title string          `json:"title"`
		Tree  json.RawMessage `json:"tree"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "bad json")
		return
	}
	if req.ID == "" || len(req.Tree) == 0 {
		writeErr(w, 400, "id and tree are required")
		return
	}
	if err := s.publishComponent(sid, req.ID, req.Title, req.Tree); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// handleComponentRemove drops a component a hosted child published earlier.
// POST /api/sessions/{id}/component_remove {id}
func (s *Server) handleComponentRemove(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("id")
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" {
		writeErr(w, 400, "id is required")
		return
	}
	s.removeComponent(sid, req.ID)
	writeJSON(w, 200, map[string]any{"ok": true})
}

// publishComponent is the single funnel for extension-owned component
// writes — the extension WS and the hosted REST route both come through
// here: validate + cache the tree, then fan the update out to clients.
// "pidux:" ids stay off-limits: the daemon answers button presses on those
// itself, so an extension publishing one would own a card it cannot drive.
func (s *Server) publishComponent(sessionID, id, title string, tree json.RawMessage) error {
	if strings.HasPrefix(id, "pidux:") {
		return errors.New("component id prefix \"pidux:\" is reserved for daemon cards")
	}
	c, err := s.comps.Set(sessionID, id, title, tree)
	if errors.Is(err, components.ErrDismissed) {
		return nil // the user closed this card and nothing about it has changed
	}
	if err != nil {
		return err
	}
	s.hub.Broadcast(hub.NewEvent("component", sessionID, c))
	return nil
}

// removeComponent drops a component and tells clients about it. Daemon-owned
// "pidux:" cards are not extensions' to delete.
func (s *Server) removeComponent(sessionID, id string) {
	if strings.HasPrefix(id, "pidux:") {
		return
	}
	if s.comps.Remove(sessionID, id) {
		s.hub.Broadcast(hub.NewEvent("component_remove", sessionID, map[string]string{"id": id}))
	}
}

// handleComponentAction routes an interaction from a button-row back to its
// owner. Daemon-owned components (the cron list) are handled here; anything
// else is relayed over the extension WS to the publishing extension, which
// registered an onAction handler for that component id.
// POST /api/sessions/{id}/component_action {id, action, value}
func (s *Server) handleComponentAction(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		ID     string `json:"id"`
		Action string `json:"action"`
		Value  string `json:"value"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "bad json")
		return
	}
	if req.ID == "" || req.Action == "" {
		writeErr(w, 400, "id and action are required")
		return
	}
	// The app's ✕. Handled by the daemon rather than by the component's owner
	// because a hosted pi child has no extension WS to ask, and this way it
	// works for daemon-rendered cards too. Store.Dismiss remembers the tree
	// that was showing, so a repaint or reconnect of the same content does not
	// resurrect a card the user closed; changed content shows up again.
	if req.Action == "dismiss" {
		if s.comps.Dismiss(id, req.ID) {
			s.hub.Broadcast(hub.NewEvent("component_remove", id, map[string]string{"id": req.ID}))
		}
		// Best effort: an attached extension may want to drop its own state.
		_ = s.hub.SendToExt(id, map[string]any{
			"type": "component_action", "component_id": req.ID, "action": "dismiss", "value": req.Value,
		})
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}
	if strings.HasPrefix(req.ID, "pidux:") {
		// daemon-owned components: the cron and goal cards act in-daemon.
		if strings.HasPrefix(req.ID, "pidux:goal") {
			if err := s.goalAction(id, req.Action, req.Value); err != nil {
				writeErr(w, 400, err.Error())
				return
			}
			writeJSON(w, 200, map[string]any{"ok": true})
			return
		}
		if handled, err := s.daemonComponentAction(id, req.ID, req.Action, req.Value); handled {
			if err != nil {
				writeErr(w, 400, err.Error())
				return
			}
			writeJSON(w, 200, map[string]any{"ok": true})
			return
		}
		writeErr(w, 400, "unknown daemon component: "+req.ID)
		return
	}
	// extension-owned: relay to the child; it re-publishes an updated tree.
	cmd := map[string]any{
		"type":         "component_action",
		"component_id": req.ID,
		"action":       req.Action,
		"value":        req.Value,
	}
	if err := s.hub.SendToExt(id, cmd); err != nil {
		writeErr(w, 502, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// daemonComponentAction handles button presses on components the daemon
// renders itself (prefixed "pidux:"). Returns handled=false for ids it does
// not own so the caller can fall through.
func (s *Server) daemonComponentAction(sessionID, compID, action, value string) (bool, error) {
	if compID != "pidux:cron" {
		return false, nil
	}
	switch action {
	case "run":
		job, err := s.cron.Get(value)
		if err != nil || job == nil {
			return true, errNotFound
		}
		disp, err := s.FirePrompt(context.Background(), job.SessionID, job.Prompt)
		_ = s.cron.LogRun(job.ID, "manual", dispOr(disp, err))
		s.publishCronComponent(sessionID)
		return true, err
	case "enable":
		job, err := s.cron.Get(value)
		if err != nil || job == nil {
			return true, errNotFound
		}
		want := job.Enabled
		if err := s.cron.SetEnabled(job.ID, !want); err != nil {
			return true, err
		}
		s.publishCronComponent(sessionID)
		return true, nil
	case "rm":
		job, err := s.cron.Get(value)
		if err != nil || job == nil {
			return true, errNotFound
		}
		if err := s.cron.Delete(job.ID); err != nil {
			return true, err
		}
		s.publishCronComponent(sessionID)
		return true, nil
	}
	return true, nil
}

// cronChanged is the single fan-out for any cron mutation: it pokes clients
// with a cron_changed event AND re-renders the daemon-owned cron component
// so the chat list stays in sync with the schedule.
func (s *Server) cronChanged(sessionID, jobID string) {
	s.hub.Broadcast(hub.NewEvent("cron_changed", sessionID, map[string]string{"job_id": jobID}))
	s.publishCronComponent(sessionID)
}

// CronJobsChanged is the exported fan-out for the scheduler's tick: fired
// or skipped jobs mutate next_run_at/last_status, and the chat card must
// stop showing the pre-fire truth.
func (s *Server) CronJobsChanged(sessionID, jobID string) {
	s.cronChanged(sessionID, jobID)
}

// publishCronComponent renders a session's scheduled jobs as a component
// tree and (re)publishes it, so scheduled check-ins are visible in the chat
// with run / pause / remove controls — the first consumer of the component
// schema and the cron UI that closed out backlog item 3.
func (s *Server) publishCronComponent(sessionID string) {
	jobs, err := s.cron.List(sessionID)
	if err != nil || len(jobs) == 0 {
		if s.comps.Remove(sessionID, "pidux:cron") {
			s.hub.Broadcast(hub.NewEvent("component_remove", sessionID, map[string]string{"id": "pidux:cron"}))
		}
		return
	}
	items := make([]any, 0, len(jobs))
	var fb strings.Builder
	for _, j := range jobs {
		enabled := "off"
		tone := "muted"
		toggle := "on"
		if j.Enabled {
			enabled, tone, toggle = "on", "ok", "off"
		}
		next := ""
		if j.Enabled && j.NextRunAt != nil {
			next = humanNext(*j.NextRunAt)
		}
		last := ""
		if j.LastStatus != nil {
			last = *j.LastStatus
		}
		spec := j.Spec
		if j.OneShot {
			spec = "once"
		}
		fb.WriteString(j.Name + " — " + spec + " (" + enabled + ")\n")
		children := []any{
			map[string]any{"type": "status-chip", "text": enabled, "tone": tone},
			map[string]any{"type": "text", "text": j.Name},
			map[string]any{"type": "text", "text": spec, "style": "muted"},
		}
		if next != "" {
			children = append(children, map[string]any{"type": "text", "text": "next " + next, "style": "muted"})
		}
		children = append(children, map[string]any{"type": "button-row", "buttons": []any{
			map[string]any{"label": "run", "action": "run", "value": j.ID},
			map[string]any{"label": toggle, "action": "enable", "value": j.ID},
			map[string]any{"label": "rm", "action": "rm", "value": j.ID, "tone": "error"},
		}})
		items = append(items, map[string]any{
			"type":     "row",
			"children": children,
			// per-row text fallback for older clients
			"text": j.Name + " — " + spec + " (" + enabled + ")" +
				orEmpty(next, " next "+next) + orEmpty(last, " last "+last),
		})
	}
	tree, _ := json.Marshal(map[string]any{
		"type":     "card",
		"title":    "Scheduled jobs",
		"children": items,
		"text":     strings.TrimSpace(fb.String()),
	})
	if c, err := s.comps.Set(sessionID, "pidux:cron", "Scheduled jobs", tree); err == nil {
		s.hub.Broadcast(hub.NewEvent("component", sessionID, c))
	}
}

var errNotFound = errors.New("job not found")

var errBadRequest = errors.New("bad request")

func orEmpty(v, suffix string) string {
	if v == "" {
		return ""
	}
	return suffix
}

func dispOr(disp string, err error) string {
	if err != nil {
		return "error: " + err.Error()
	}
	return disp
}
