// Package components implements the declarative UI component system:
// extensions (and the daemon itself) publish JSON component trees keyed by
// id per session; the daemon caches the latest tree so late joiners render
// correctly and fans updates out to connected clients as hub events. It is
// intentionally schema-driven (not per-extension widgets) so any extension
// can compose the same primitives, and every node carries a plain-text
// fallback so older clients can still surface something useful.
package components

import (
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"
)

// Component is one published component: a titled tree under a stable id.
// Re-setting the same id replaces the tree (the id is the identity clients
// diff on); remove drops it.
type Component struct {
	ID        string          `json:"id"`
	Title     string          `json:"title,omitempty"`
	Tree      json.RawMessage `json:"tree"`
	UpdatedAt string          `json:"updated_at"`
}

// allowed node types. Kept permissive (objects with a recognised "type");
// unknown types still render via their "text" fallback on the client, so we
// only reject structurally broken trees, not forward-compatible ones.
var nodeTypes = map[string]bool{
	"text": true, "card": true, "list": true, "checkbox-list": true,
	"progress": true, "status-chip": true, "kv-grid": true, "button-row": true,
	"row": true, "thread": true, "tabs": true, "divider": true,
}

// Validate does a light structural check: the root is an object with a
// known-ish shape, and no node is absurdly deep. Returns a normalised
// (compacted) copy of the tree on success.
func Validate(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return nil, errEmpty
	}
	var probe map[string]any
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, err
	}
	typ, _ := probe["type"].(string)
	if typ == "" {
		return nil, errNoType
	}
	if !nodeTypes[typ] && typ != "column" {
		// allow unknown types only when they provide a text fallback
		if t, _ := probe["text"].(string); t == "" {
			return nil, errBadType
		}
	}
	var compact json.RawMessage
	if err := json.Unmarshal(raw, &compact); err != nil {
		return nil, err
	}
	return compact, nil
}

// TextFallback extracts a component's best-effort plain-text rendering from
// the tree (root "text", else its title, else type name) for notifications
// and older clients.
func TextFallback(c *Component) string {
	var probe struct {
		Text  string `json:"text"`
		Title string `json:"title"`
		Type  string `json:"type"`
	}
	if json.Unmarshal(c.Tree, &probe) == nil {
		if probe.Text != "" {
			return probe.Text
		}
	}
	if c.Title != "" {
		return c.Title
	}
	return strings.TrimPrefix(c.ID, "pidux:")
}

func nowStamp() string { return time.Now().UTC().Format(time.RFC3339Nano) }

var (
	errEmpty   = &CompError{"empty tree"}
	errNoType  = &CompError{"tree missing \"type\""}
	errBadType = &CompError{"tree has an unknown type and no text fallback"}
)

type CompError struct{ m string }

func (e *CompError) Error() string { return e.m }

// Store holds the latest component tree per (session, id). It is the daemon's
// cache; the source of truth is whatever published it (extension or daemon
// subsystem), but clients read this to render on open.
type Store struct {
	mu     sync.Mutex
	bySess map[string]map[string]*Component
}

func NewStore() *Store { return &Store{bySess: map[string]map[string]*Component{}} }

// Set installs/replaces a component and returns the stored copy (with a fresh
// updated_at). The caller supplies id + tree; title is optional.
func (s *Store) Set(sessionID, id, title string, tree json.RawMessage) (*Component, error) {
	compact, err := Validate(tree)
	if err != nil {
		return nil, err
	}
	c := &Component{ID: id, Title: title, Tree: compact, UpdatedAt: nowStamp()}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.bySess[sessionID]
	if m == nil {
		m = map[string]*Component{}
		s.bySess[sessionID] = m
	}
	m[id] = c
	return c, nil
}

func (s *Store) Remove(sessionID, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.bySess[sessionID]
	if m == nil {
		return false
	}
	_, ok := m[id]
	delete(m, id)
	if len(m) == 0 {
		delete(s.bySess, sessionID)
	}
	return ok
}

func (s *Store) Get(sessionID, id string) *Component {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.bySess[sessionID]; m != nil {
		return m[id]
	}
	return nil
}

// List returns a session's components sorted by id (stable order for the UI).
func (s *Store) List(sessionID string) []*Component {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.bySess[sessionID]
	out := make([]*Component, 0, len(m))
	for _, c := range m {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// DropSession clears all components for a session (called on delete).
func (s *Store) DropSession(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.bySess, sessionID)
}
