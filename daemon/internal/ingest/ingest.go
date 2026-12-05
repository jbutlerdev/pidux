package ingest

import (
	"encoding/json"
	"strings"

	"github.com/jbutlerdev/pidux/daemon/internal/db"
)

// Entry is a parsed session jsonl line.
type Entry struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	ParentID  *string         `json:"parentId"`
	Timestamp string          `json:"timestamp"`
	Message   json.RawMessage `json:"message"`

	// session header fields
	Version       int    `json:"version"`
	Cwd           string `json:"cwd"`
	Provider      string `json:"provider"`
	ModelID       string `json:"modelId"`
	ThinkingLevel string `json:"thinkingLevel"`
	Name          string `json:"name"`

	// helper, not in json
	raw json.RawMessage
}

func (e *Entry) Raw() json.RawMessage { return e.raw }

type messageShape struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
	Name    string          `json:"toolName"`
}

// RoleText extracts the role and a plain-text preview from a message entry.
func (e *Entry) RoleText() (role, text string) {
	if e.Type != "message" || len(e.Message) == 0 {
		return e.Type, ""
	}
	var m messageShape
	if err := json.Unmarshal(e.Message, &m); err != nil {
		return "unknown", ""
	}
	role = m.Role
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
		Name string `json:"name"`
	}
	if len(m.Content) > 0 && m.Content[0] == '[' {
		if json.Unmarshal(m.Content, &blocks) == nil {
			var parts []string
			for _, b := range blocks {
				switch b.Type {
				case "text":
					parts = append(parts, b.Text)
				case "thinking":
					// not shown in preview
				case "toolCall", "toolUse":
					parts = append(parts, "⟨tool:"+b.Name+"⟩")
				case "image":
					parts = append(parts, "⟨image⟩")
				}
			}
			text = strings.Join(parts, "\n")
		}
	} else if len(m.Content) > 0 {
		var s string
		if json.Unmarshal(m.Content, &s) == nil {
			text = s
		}
	}
	return role, text
}

// ParseLine parses one complete jsonl line. Returns nil for blank lines.
func ParseLine(line []byte) *Entry {
	line = trimLine(line)
	if len(line) == 0 {
		return nil
	}
	var e Entry
	if err := json.Unmarshal(line, &e); err != nil {
		return nil
	}
	e.raw = append(json.RawMessage(nil), line...)
	return &e
}

func trimLine(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == '\r') {
		b = b[:len(b)-1]
	}
	return b
}

// SessionFromHeader builds a Session row from a session header entry.
func SessionFromHeader(e *Entry, path, mode string) *db.Session {
	id := e.ID
	ts := e.Timestamp
	if ts == "" {
		ts = nowStr()
	}
	s := &db.Session{ID: id, Mode: mode, Cwd: e.Cwd, Status: "idle", SessionFile: &path, CreatedAt: ts, LastActiveAt: ts}
	if mode == "history" {
		s.Status = "closed"
	}
	return s
}
