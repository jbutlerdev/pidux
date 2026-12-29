package api

import (
	"encoding/json"
	"net/http"
)

// handleSubagentsConfigGet GET /api/subagents/config — the model mapping for
// pidux_subagent children. The extension reads it before each dispatch; the
// app edits it in Settings → Subagents.
func (s *Server) handleSubagentsConfigGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.subagents.Config())
}

// handleSubagentsConfigPut PUT /api/subagents/config — partial update.
// Each map is merged per key: a null/absent key leaves the stored value
// alone, an empty string deletes the key, anything else replaces it. A
// profile value must be a "provider/model" spec; the store rejects the
// whole update (400) rather than keeping half of it.
func (s *Server) handleSubagentsConfigPut(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Profiles map[string]*string `json:"profiles"`
		Agents   map[string]*string `json:"agents"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "bad json")
		return
	}
	c, err := s.subagents.Update(req.Profiles, req.Agents)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, c)
}
