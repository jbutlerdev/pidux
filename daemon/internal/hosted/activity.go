package hosted

import (
	"encoding/json"
	"strings"

	"github.com/jbutlerdev/pidux/daemon/internal/hub"
)

// Activity distinguishes what the agent is DOING while its status is
// "running": waiting on the LLM vs executing a tool. pi gives us both as
// separate RPC events (text_delta/thinking_delta vs tool_execution_*);
// the daemon folds them into one small state and re-broadcasts it only
// when it actually changes, so the app's working bubble can say
// "Thinking…" or "Running bash · ls -la" instead of a bare "working…".
type Activity struct {
	Kind   string `json:"kind"` // "thinking" | "tool" | "idle"
	Name   string `json:"name,omitempty"`   // tool name when Kind == "tool"
	Detail string `json:"detail,omitempty"` // short arg summary (command/path/pattern)
}

// activityFor maps one pi RPC record to the activity it implies, or nil
// when the record says nothing about what the agent is doing. Streaming
// deltas need no mapping: agent_start already put us in "thinking" and
// tool_execution_end returns us there.
func activityFor(recType, toolName string, args json.RawMessage) *Activity {
	switch recType {
	case "agent_start", "tool_execution_end":
		// After a tool ends the agent is back to generating (next message
		// or next tool call) until pi tells us otherwise.
		return &Activity{Kind: "thinking"}
	case "tool_execution_start":
		return &Activity{Kind: "tool", Name: toolName, Detail: ToolDetail(args)}
	}
	return nil
}

// noteActivity broadcasts an activity hub event only on real state
// changes, so per-token deltas do not spam every websocket client.
func (m *Manager) noteActivity(p *Proc, a *Activity) {
	if a == nil {
		return
	}
	p.mu.Lock()
	same := p.activity != nil && *p.activity == *a
	if !same {
		p.activity = a
	}
	p.mu.Unlock()
	if !same {
		m.hub.Broadcast(hub.NewEvent("activity", p.SessionID, a))
	}
}

// clearActivity ends the activity for a settled turn. The idle status
// event already lands alongside it, but clients key the working bubble's
// label off the activity, so retire it explicitly.
func (m *Manager) clearActivity(p *Proc) {
	p.mu.Lock()
	had := p.activity != nil
	p.activity = nil
	p.mu.Unlock()
	if had {
		m.hub.Broadcast(hub.NewEvent("activity", p.SessionID, &Activity{Kind: "idle"}))
	}
}

// ToolDetail picks a human-meaningful one-liner out of a tool call's
// arguments — the command, path or pattern rather than raw JSON. Also
// used for attached sessions, where the extension forwards the args.
func ToolDetail(args json.RawMessage) string {
	var m map[string]any
	if json.Unmarshal(args, &m) != nil {
		return ""
	}
	for _, k := range []string{"command", "path", "file_path", "filePath", "pattern", "query", "url", "task", "question", "prompt"} {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return clipOneLine(s, 80)
		}
	}
	return clipOneLine(string(args), 80)
}

func clipOneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}
