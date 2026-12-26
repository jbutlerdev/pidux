// Package presence is protocol-v2 §3: ephemeral, in-memory, per-session
// cursors. It rides the existing session hub (GET /ws) — nothing is ever
// written to sqlite.
package presence

import (
	"encoding/json"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
	"github.com/jbutlerdev/pidux/daemon/internal/ingest"
)

const (
	// ttl is how long a human actor survives without a frame; agentTTL is the
	// longer window for synthetic agent presence (a tool call is not a cursor
	// beat, it just says "the agent is in this file").
	ttl      = 60 * time.Second
	agentTTL = 90 * time.Second
	// sweepEvery bounds how long an expired actor can linger unannounced.
	sweepEvery = 10 * time.Second
)

type Position struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

type Selection struct {
	Start Position `json:"start"`
	End   Position `json:"end"`
}

// Viewport is the visible line range of the actor's active editor, 1-based and
// inclusive on both ends, so a one-line window is {1,1}.
type Viewport struct {
	StartLine int `json:"start_line"`
	EndLine   int `json:"end_line"`
}

type Actor struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Kind  string `json:"kind"` // human | agent
	Color string `json:"color,omitempty"`
}

// State is one actor as a snapshot (and as the presence_update payload) sees it.
type State struct {
	Actor     Actor      `json:"actor"`
	File      string     `json:"file,omitempty"`
	Cursor    *Position  `json:"cursor,omitempty"`
	Selection *Selection `json:"selection,omitempty"`
	Following *string    `json:"following,omitempty"`
	// Viewport is what the actor can see, not where the caret is: the drawer
	// paints it as a rect so a peer tells "reading line 40" from "idle at the
	// top of the file".
	Viewport *Viewport `json:"viewport,omitempty"`
}

// frame is the client→server wire shape (§3).
type frame struct {
	Type      string     `json:"type"`
	SessionID string     `json:"session_id"`
	Actor     Actor      `json:"actor"`
	File      string     `json:"file"`
	Cursor    *Position  `json:"cursor"`
	Selection *Selection `json:"selection"`
	Following *string    `json:"following"`
	// Raw, deliberately. A *Viewport would fold "the client said nothing" and "the client said
	// null" into the same nil, and those two mean opposite things to whoever draws this: keep
	// painting what the actor was reading, versus they are not reading anything at all. The
	// overlay sends null for exactly the second case (no active editor), so folding them made a
	// reported rect impossible to take back — it stood on peers' screens until the TTL expired.
	Viewport json.RawMessage `json:"viewport"`
}

type entry struct {
	State
	agent    bool
	lastSeen time.Time
}

// Manager owns the live actor tables. Zero state on restart by design.
type Manager struct {
	db *db.DB
	h  *hub.Hub
	mu sync.Mutex
	// bySession[sessionID][actorID]
	bySession map[string]map[string]*entry
	// byClient maps the hub connection to the actors it spoke, so a socket
	// close evicts exactly its own actors.
	byClient map[*hub.Client]map[string][]string

	nowFunc func() time.Time
	stop    chan struct{}
	stopOn  sync.Once
	// stopped is read separately from the channel because the entries hook can
	// arrive after Close: a closed daemon must keep its presence table still.
	stopped bool
}

func NewManager(d *db.DB, h *hub.Hub) *Manager {
	m := &Manager{db: d, h: h, bySession: map[string]map[string]*entry{},
		byClient: map[*hub.Client]map[string][]string{}, stop: make(chan struct{}),
		nowFunc: time.Now}
	go m.loop()
	return m
}

// SetClock swaps the clock (tests drive TTL by hand; the sweeper reads it
// under the manager lock, hence the accessor).
func (m *Manager) SetClock(f func() time.Time) {
	m.mu.Lock()
	m.nowFunc = f
	m.mu.Unlock()
}

func (m *Manager) clock() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.nowFunc()
}

// Close stops the background sweeper.
func (m *Manager) Close() {
	m.stopOn.Do(func() {
		m.mu.Lock()
		m.stopped = true
		m.mu.Unlock()
		close(m.stop)
	})
}

func (m *Manager) loop() {
	t := time.NewTicker(sweepEvery)
	defer t.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-t.C:
			m.Sweep()
		}
	}
}

func (m *Manager) now() time.Time { return m.clock() }

// ttlFor is the per-actor silence budget.
func (m *Manager) ttlFor(e *entry) time.Duration {
	if e.agent {
		return agentTTL
	}
	return ttl
}

// --- client → server -------------------------------------------------------

// OnClient is the hub.ClientHandler installed by registerPresenceRoutes. It
// returns true only for frames it owns, so the hub keeps dropping everything
// else exactly as before protocol v2.
func (m *Manager) OnClient(c *hub.Client, raw []byte) bool {
	// Cheap pre-filter: unmarshal only what is a presence frame.
	var head struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &head) != nil || head.Type != "presence" {
		return false
	}
	var f frame
	if json.Unmarshal(raw, &f) != nil || f.SessionID == "" {
		return true // malformed presence frame: handled (and ignored), like before
	}
	if f.Actor.ID == "" {
		f.Actor.ID = c.ID // the hub's connection id is the default actor id
	}
	if f.Actor.Kind == "" {
		f.Actor.Kind = "human"
	}
	m.upsert(c, f)
	return true
}

// OnClosed evicts everything a socket spoke, then snapshots the session.
func (m *Manager) OnClosed(c *hub.Client) {
	m.mu.Lock()
	owned := m.byClient[c]
	delete(m.byClient, c)
	emptied := make([]string, 0, len(owned))
	for session, ids := range owned {
		table := m.bySession[session]
		for _, id := range ids {
			delete(table, id)
		}
		if len(table) == 0 {
			delete(m.bySession, session)
		}
		emptied = append(emptied, session)
	}
	m.mu.Unlock()
	for _, s := range emptied {
		m.broadcastState(s)
	}
}

func (m *Manager) upsert(c *hub.Client, f frame) {
	vp, claimed := readViewport(f.Viewport)
	st := State{Actor: f.Actor, File: f.File, Cursor: f.Cursor, Selection: f.Selection,
		Following: f.Following, Viewport: vp}
	m.mu.Lock()
	table := m.bySession[f.SessionID]
	if table == nil {
		table = map[string]*entry{}
		m.bySession[f.SessionID] = table
	}
	e, existed := table[f.Actor.ID]
	if !existed {
		table[f.Actor.ID] = &entry{State: st, lastSeen: m.nowFunc()}
	} else {
		// Absent is not zero: a cursor beat that carries no viewport must not
		// blank the rect the peers are drawing, and a zeroed rect would look like
		// the actor is reading the whole file.
		//
		// But a viewport belongs to a *file*. Carried across a file change it paints a
		// rect in a document the actor never opened — lines 100-130 of b.ts because they
		// were reading a.ts — which is precisely the kind of confident lie this feature
		// exists to stop. Only the same file may inherit.
		if !claimed && st.File == e.State.File {
			st.Viewport = e.Viewport
		}
		e.State = st
		e.lastSeen = m.nowFunc()
	}
	if m.byClient[c] == nil {
		m.byClient[c] = map[string][]string{}
	}
	if !slices.Contains(m.byClient[c][f.SessionID], f.Actor.ID) {
		m.byClient[c][f.SessionID] = append(m.byClient[c][f.SessionID], f.Actor.ID)
	}
	m.mu.Unlock()

	m.broadcastUpdate(f.SessionID, st)
	if !existed {
		m.broadcastState(f.SessionID) // join → snapshot
	}
}

// validViewport refuses nonsense rather than inventing a range from it: the
// document's length is not checked because the daemon has no file here — the
// client clamps against the model it is painting.
// readViewport separates the three things a frame can say about a viewport: silence, a claim of
// "nothing visible" (null), and a rect. Only silence inherits; a claim — including null — replaces
// what is there. A nonsense rect counts as silence rather than a claim, because refusing nonsense
// must not also erase the last good rect (the storage table pins that behaviour).
func readViewport(raw json.RawMessage) (*Viewport, bool) {
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return nil, false
	}
	if s == "null" {
		return nil, true
	}
	var candidate Viewport
	if json.Unmarshal([]byte(s), &candidate) != nil {
		return nil, false
	}
	vp := validViewport(&candidate)
	if vp == nil {
		return nil, false
	}
	return vp, true
}

func validViewport(v *Viewport) *Viewport {
	if v == nil || v.StartLine < 1 || v.EndLine < v.StartLine {
		return nil
	}
	return v
}

// Sweep evicts actors that have been silent past their TTL. Called by the
// ticker and directly by tests with a fake clock.
func (m *Manager) Sweep() {
	now := m.now()
	m.mu.Lock()
	touched := map[string]bool{}
	for session, table := range m.bySession {
		for id, e := range table {
			if now.Sub(e.lastSeen) > m.ttlFor(e) {
				delete(table, id)
				touched[session] = true
				for c, owned := range m.byClient {
					if i := slices.Index(owned[session], id); i >= 0 {
						owned[session] = append(owned[session][:i], owned[session][i+1:]...)
					}
					if len(owned[session]) == 0 {
						delete(owned, session)
					}
					if len(owned) == 0 {
						delete(m.byClient, c)
					}
				}
			}
		}
		if len(table) == 0 {
			delete(m.bySession, session)
		}
	}
	m.mu.Unlock()
	for s := range touched {
		m.broadcastState(s)
	}
}

// Snapshot returns the live actors of a session, ordered for a stable UI.
func (m *Manager) Snapshot(sessionID string) []State {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]State, 0, len(m.bySession[sessionID]))
	for _, e := range m.bySession[sessionID] {
		out = append(out, e.State)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Actor.ID < out[j].Actor.ID })
	return out
}

// HandleSnapshot serves GET /api/presence?session=.
func (m *Manager) HandleSnapshot(w http.ResponseWriter, r *http.Request) {
	session := r.URL.Query().Get("session")
	actors := m.Snapshot(session)
	if actors == nil {
		actors = []State{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"session_id": session, "actors": actors})
}

// --- fan-out ---------------------------------------------------------------

func (m *Manager) broadcastUpdate(sessionID string, st State) {
	b, err := json.Marshal(map[string]any{
		"type": "presence_update", "session_id": sessionID,
		"actor": st.Actor, "file": st.File, "cursor": st.Cursor,
		"selection": st.Selection, "following": st.Following,
		"viewport": st.Viewport,
	})
	if err != nil {
		return
	}
	m.h.BroadcastRaw(b)
}

func (m *Manager) broadcastState(sessionID string) {
	actors := m.Snapshot(sessionID)
	if actors == nil {
		actors = []State{}
	}
	b, err := json.Marshal(map[string]any{
		"type": "presence_state", "session_id": sessionID, "actors": actors,
	})
	if err != nil {
		return
	}
	m.h.BroadcastRaw(b)
}

// --- synthetic agent presence (§3, derived from the session's own tool calls)

// agentTools publish presence; "read" deliberately does not (reading a file is
// not "being in" it), and bash keeps the current file because it has none.
var agentTools = map[string]bool{"write": true, "edit": true, "bash": true}

// OnEntries is wired to the ingest entries hook: every freshly parsed session
// jsonl batch is scanned for write/edit/bash tool calls, each of which
// publishes the session's synthetic agent actor on that file for agentTTL.
func (m *Manager) OnEntries(d *db.DB, _ *hub.Hub, sessionID, mode string, entries []*ingest.Entry) {
	m.mu.Lock()
	stopped := m.stopped
	m.mu.Unlock()
	if stopped || mode == "history" || len(entries) == 0 {
		return // importing old sessions must not resurrect ancient cursors
	}
	// The hook is process-wide, so this batch may belong to another daemon in
	// the same process (the integration harness boots two). Their session ids
	// can collide, so the only sound test is the store the batch was written
	// to — not the id inside it.
	if d != m.db {
		return
	}
	var last *State
	for _, e := range entries {
		if e.Type != "message" {
			continue
		}
		for _, tc := range toolCalls(e.Raw()) {
			if !agentTools[tc.name] {
				continue
			}
			if last == nil {
				last = &State{Actor: Actor{ID: "agent:" + sessionID, Kind: "agent", Name: m.sessionName(sessionID)}}
			}
			if tc.path != "" {
				last.File = tc.path
			}
		}
	}
	if last == nil {
		return
	}
	m.mu.Lock()
	table := m.bySession[sessionID]
	if table == nil {
		table = map[string]*entry{}
		m.bySession[sessionID] = table
	}
	id := last.Actor.ID
	prev, existed := table[id]
	changed := !existed || (last.File != "" && prev.File != last.File)
	file := last.File
	if existed {
		if file == "" {
			file = prev.File // bash has no path: the agent is still where it was
		}
		prev.File = file
		prev.lastSeen = m.nowFunc()
	} else {
		table[id] = &entry{State: State{Actor: last.Actor, File: file}, agent: true, lastSeen: m.nowFunc()}
	}
	m.mu.Unlock()
	if changed {
		m.broadcastUpdate(sessionID, State{Actor: last.Actor, File: file})
	}
}

func (m *Manager) sessionName(id string) string {
	if s, err := m.db.GetSession(id); err == nil && s != nil && s.Name != nil && *s.Name != "" {
		return *s.Name
	}
	return id
}

type toolCall struct{ name, path string }

// toolCalls pulls toolCall/toolUse blocks out of one raw session entry
// (same block shape ingest.RoleText and the Android client read).
func toolCalls(raw []byte) []toolCall {
	var e struct {
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(raw, &e) != nil || len(e.Message.Content) == 0 || e.Message.Content[0] != '[' {
		return nil
	}
	var blocks []struct {
		Type      string          `json:"type"`
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Input     json.RawMessage `json:"input"`
	}
	if json.Unmarshal(e.Message.Content, &blocks) != nil {
		return nil
	}
	var out []toolCall
	for _, b := range blocks {
		if b.Type != "toolCall" && b.Type != "toolUse" {
			continue
		}
		args := b.Arguments
		if len(args) == 0 {
			args = b.Input
		}
		out = append(out, toolCall{name: b.Name, path: argPath(args)})
	}
	return out
}

// argPath finds the file an edit/write/tool call targets.
func argPath(args json.RawMessage) string {
	if len(args) == 0 || args[0] != '{' {
		return ""
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(args, &m) != nil {
		return ""
	}
	for _, k := range []string{"path", "file_path", "filePath", "file", "target_file"} {
		if v, ok := m[k]; ok {
			var s string
			if json.Unmarshal(v, &s) == nil && s != "" {
				return s
			}
		}
	}
	return ""
}
