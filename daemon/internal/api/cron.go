package api

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/jbutlerdev/pidux/daemon/internal/cron"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
)

// extWriter is the slice of the ext websocket connection handleExtCron needs.
type extWriter interface {
	WriteJSON(v any) error
}

// describeSchedule renders a schedule spec for the UI (best-effort).
func describeSchedule(spec string) string {
	if s, err := cron.Parse(spec); err == nil {
		return s.Describe()
	}
	return spec
}

// handleCronList lists a session's jobs. GET /api/sessions/{id}/cron
func (s *Server) handleCronList(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	jobs, err := s.cron.List(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if jobs == nil {
		jobs = []cron.Job{}
	}
	writeJSON(w, 200, map[string]any{"jobs": jobs})
}

// handleCronListAll lists every job across sessions. GET /api/cron/jobs
func (s *Server) handleCronListAll(w http.ResponseWriter, r *http.Request) {
	jobs, err := s.cron.List("")
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if jobs == nil {
		jobs = []cron.Job{}
	}
	writeJSON(w, 200, map[string]any{"jobs": jobs})
}

// handleCronCreate adds a job. POST /api/sessions/{id}/cron {name,prompt,spec}
func (s *Server) handleCronCreate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Name   string `json:"name"`
		Prompt string `json:"prompt"`
		Spec   string `json:"spec"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "bad json")
		return
	}
	job, err := s.cron.Create(id, req.Name, req.Prompt, req.Spec)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	// a new job changes the panel → poke clients so the list refreshes
	s.hub.Broadcast(hub.NewEvent("cron_changed", id, map[string]string{"job_id": job.ID}))
	writeJSON(w, 200, job)
}

// handleCronRun fires a job immediately without disturbing its schedule.
// POST /api/cron/jobs/{id}/run
func (s *Server) handleCronRun(w http.ResponseWriter, r *http.Request) {
	jid := r.PathValue("id")
	job, err := s.cron.Get(jid)
	if err != nil || job == nil {
		writeErr(w, 404, "job not found")
		return
	}
	disp, err := s.FirePrompt(r.Context(), job.SessionID, job.Prompt)
	if err != nil {
		_ = s.cron.LogRun(jid, "error", err.Error())
		writeErr(w, 502, err.Error())
		return
	}
	_ = s.cron.LogRun(jid, "manual", disp)
	s.hub.Broadcast(hub.NewEvent("cron_changed", job.SessionID, map[string]string{"job_id": jid}))
	writeJSON(w, 200, map[string]any{"ok": true, "disposition": disp})
}

// handleCronEnable enables/disables. POST /api/cron/jobs/{id}/enable {enabled}
func (s *Server) handleCronEnable(w http.ResponseWriter, r *http.Request) {
	jid := r.PathValue("id")
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "bad json")
		return
	}
	job, err := s.cron.Get(jid)
	if err != nil || job == nil {
		writeErr(w, 404, "job not found")
		return
	}
	if err := s.cron.SetEnabled(jid, req.Enabled); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	s.hub.Broadcast(hub.NewEvent("cron_changed", job.SessionID, map[string]string{"job_id": jid}))
	writeJSON(w, 200, map[string]any{"ok": true})
}

// handleCronDelete removes a job. DELETE /api/cron/jobs/{id}
func (s *Server) handleCronDelete(w http.ResponseWriter, r *http.Request) {
	jid := r.PathValue("id")
	job, _ := s.cron.Get(jid)
	if err := s.cron.Delete(jid); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if job != nil {
		s.hub.Broadcast(hub.NewEvent("cron_changed", job.SessionID, map[string]string{"job_id": jid}))
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// handleCronRuns lists recent firings. GET /api/cron/jobs/{id}/runs
func (s *Server) handleCronRuns(w http.ResponseWriter, r *http.Request) {
	runs, err := s.cron.Runs(r.PathValue("id"), 20)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if runs == nil {
		runs = []cron.Run{}
	}
	writeJSON(w, 200, map[string]any{"runs": runs})
}

// --- extension-facing cron (over the ext WS, so a hosted child's /cron
// command can manage schedules without the child holding an HTTP token) ---

// handleExtCron is invoked from the extension WS read loop on messages like
// {type:"cron", action:"add"|"list"|"rm"|"enable"|"run", ...}. It replies on
// the same connection with {type:"cron_result", req_id, ...}.
func (s *Server) handleExtCron(conn extWriter, m extMsg) {
	reply := func(v map[string]any) { _ = conn.WriteJSON(v) }
	base := map[string]any{"type": "cron_result", "req_id": m.ReqID, "session_id": m.SessionID}
	switch m.Action {
	case "add":
		job, err := s.cron.Create(m.SessionID, m.Name, m.Text, m.Spec)
		if err != nil {
			reply(merge(base, map[string]any{"error": err.Error()}))
			return
		}
		s.hub.Broadcast(hub.NewEvent("cron_changed", m.SessionID, map[string]string{"job_id": job.ID}))
		reply(merge(base, map[string]any{"job": job}))
	case "list":
		jobs, err := s.cron.List(m.SessionID)
		if err != nil {
			reply(merge(base, map[string]any{"error": err.Error()}))
			return
		}
		if jobs == nil {
			jobs = []cron.Job{}
		}
		reply(merge(base, map[string]any{"jobs": jobs}))
	case "rm":
		job, _ := s.cron.GetByName(m.SessionID, m.Name)
		if job == nil {
			reply(merge(base, map[string]any{"error": "no such job: " + m.Name}))
			return
		}
		if err := s.cron.Delete(job.ID); err != nil {
			reply(merge(base, map[string]any{"error": err.Error()}))
			return
		}
		s.hub.Broadcast(hub.NewEvent("cron_changed", m.SessionID, map[string]string{"job_id": job.ID}))
		reply(merge(base, map[string]any{"ok": true}))
	case "enable":
		job, _ := s.cron.GetByName(m.SessionID, m.Name)
		if job == nil {
			reply(merge(base, map[string]any{"error": "no such job: " + m.Name}))
			return
		}
		if err := s.cron.SetEnabled(job.ID, m.Enabled); err != nil {
			reply(merge(base, map[string]any{"error": err.Error()}))
			return
		}
		s.hub.Broadcast(hub.NewEvent("cron_changed", m.SessionID, map[string]string{"job_id": job.ID}))
		reply(merge(base, map[string]any{"ok": true}))
	case "run":
		job, _ := s.cron.GetByName(m.SessionID, m.Name)
		if job == nil {
			reply(merge(base, map[string]any{"error": "no such job: " + m.Name}))
			return
		}
		disp, err := s.FirePrompt(context.Background(), job.SessionID, job.Prompt)
		if err != nil {
			_ = s.cron.LogRun(job.ID, "error", err.Error())
			reply(merge(base, map[string]any{"error": err.Error()}))
			return
		}
		_ = s.cron.LogRun(job.ID, "manual", disp)
		s.hub.Broadcast(hub.NewEvent("cron_changed", m.SessionID, map[string]string{"job_id": job.ID}))
		reply(merge(base, map[string]any{"ok": true, "disposition": disp}))
	default:
		reply(merge(base, map[string]any{"error": "unknown cron action: " + m.Action}))
	}
}

func merge(a, b map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}
