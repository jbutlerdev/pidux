package ingest

import (
	"encoding/json"

	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
)

// OnNewMessage, when set, is called for every freshly stored message
// (live sessions only). Used for auto-naming.
var OnNewMessage func(sessionID, role, mode string)

// OnEntries, when set, is called once per ProcessEntries batch with the
// entries as parsed. Protocol-v2 §3 presence derives synthetic agent actors
// from tool calls here, so no second jsonl tailer is needed. It also sees
// history imports — callers filter on mode.
var OnEntries func(sessionID, mode string, entries []*Entry)

// ProcessEntries stores parsed entries and broadcasts realtime events.
// The session row is created on the fly from the header entry if missing.
// Returns the number of new messages stored.
func ProcessEntries(d *db.DB, h *hub.Hub, sessionID, path, mode string, entries []*Entry) int {
	stored := 0
	for _, e := range entries {
		switch e.Type {
		case "session":
			if e.ID == "" {
				continue
			}
			if cur, err := d.GetSession(e.ID); err == nil && cur != nil {
				sessionID = e.ID
				continue
			}
			s := SessionFromHeader(e, path, mode)
			sessionID = s.ID
			_ = d.UpsertSession(s)
			if h != nil {
				broadcastSession(d, h, s.ID)
			}
		case "message":
			if e.ID == "" || sessionID == "" {
				continue
			}
			role, text := e.RoleText()
			// Pull base64 image blobs out to the attachments dir before
			// storing/broadcasting: transcripts stay lean, clients fetch
			// pixels lazily by url. Fails soft to the original raw.
			raw, _ := extractImageBlobs(sessionID, e.Raw())
			new, err := d.InsertMessage(sessionID, e.ID, role, text, e.Timestamp, raw)
			if err != nil || !new {
				continue
			}
			stored++
			_ = d.TouchSession(sessionID)
			if h != nil {
				h.Broadcast(hub.NewEvent("message", sessionID, json.RawMessage(raw)))
			}
			if OnNewMessage != nil && mode != "history" {
				OnNewMessage(sessionID, role, mode)
			}
		case "model_change":
			if sessionID == "" {
				continue
			}
			if s, _ := d.GetSession(sessionID); s != nil {
				s.Model = &e.ModelID
				s.Provider = &e.Provider
				_ = d.UpsertSession(s)
				if h != nil {
					broadcastSession(d, h, sessionID)
				}
			}
		case "session_info":
			if sessionID == "" || e.Name == "" {
				continue
			}
			_ = d.SetSessionName(sessionID, e.Name)
			if h != nil {
				broadcastSession(d, h, sessionID)
			}
		}
	}
	if OnEntries != nil && len(entries) > 0 {
		OnEntries(sessionID, mode, entries)
	}
	return stored
}

func broadcastSession(d *db.DB, h *hub.Hub, id string) {
	s, err := d.GetSession(id)
	if err != nil || s == nil {
		return
	}
	h.Broadcast(hub.NewEvent("session", id, s))
}

// BroadcastSession is the exported helper for other packages.
func BroadcastSession(d *db.DB, h *hub.Hub, id string) { broadcastSession(d, h, id) }

// MarshalEntry helper keeps raw json usable by callers.
func MarshalEntry(e *Entry) json.RawMessage { return e.Raw() }
