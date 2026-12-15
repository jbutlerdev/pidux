package integration

// Presence — protocol-v2 §3. OWNER of the implementation: agent B (rides the
// existing hub fan-out on GET /ws; ephemeral, memory only).

import (
	"testing"
	"time"
)

const presenceOwner = "agent B"

// requirePresence probes the presence surface's REST endpoint and RED-skips
// when agent B has not landed it, so a missing feature shows up as a named
// gap instead of a 30s read timeout.
func requirePresence(t *testing.T, i *instance, sid string) {
	t.Helper()
	i.call(t, presenceOwner, "GET /api/presence", "GET", "/api/presence?session="+sid, nil, 200)
}

// presenceFrame is the client→server frame from §3.
func presenceFrame(sid, actorID, name, kind, color, file string, line, char int) map[string]any {
	return map[string]any{
		"type": "presence", "session_id": sid,
		"actor":  map[string]any{"id": actorID, "name": name, "kind": kind, "color": color},
		"file":   file,
		"cursor": map[string]any{"line": line, "character": char},
		"selection": map[string]any{
			"start": map[string]any{"line": line, "character": char},
			"end":   map[string]any{"line": line, "character": char + 4},
		},
	}
}

func actorOf(f frame) map[string]any {
	a, _ := f["actor"].(map[string]any)
	return a
}

func actorsOf(f frame) []any {
	a, _ := f["actors"].([]any)
	return a
}

// hasActor finds an actor id in a presence_state snapshot.
func hasActor(f frame, id string) bool {
	for _, a := range actorsOf(f) {
		if m, _ := a.(map[string]any); m["id"] == id {
			return true
		}
	}
	return false
}

// TestPresenceUpdateAndLeaveOnClose: a human cursor published by one client is
// fanned out to every other client in the session as presence_update, and
// leaving (socket close) triggers a presence_state snapshot without that
// actor.
func TestPresenceUpdateAndLeaveOnClose(t *testing.T) {
	inst := newInstance(t, options{})
	sid := "presence-" + randSuffix()
	inst.putSessionRow(t, sid, inst.cwd, "attached")
	requirePresence(t, inst, sid)

	watcher := inst.hubClient(t)
	mover := inst.hubClient(t)

	const actorID = "client-alice"
	mover.send(presenceFrame(sid, actorID, "alice", "human", "#7aa2f7", "src/a.ts", 10, 4))

	f := watcher.await(15*time.Second, func(f frame) bool {
		if f["type"] != "presence_update" || f["session_id"] != sid {
			return false
		}
		a := actorOf(f)
		return a != nil && a["id"] == actorID
	}, "presence_update for alice")

	a := actorOf(f)
	if a["kind"] != "human" || a["name"] != "alice" || a["color"] != "#7aa2f7" {
		t.Errorf("actor echoed wrong: %v", a)
	}
	if f["file"] != "src/a.ts" {
		t.Errorf("file = %v, want src/a.ts", f["file"])
	}
	cur, _ := f["cursor"].(map[string]any)
	if cur == nil || cur["line"] != float64(10) || cur["character"] != float64(4) {
		t.Errorf("cursor = %v, want {line:10,character:4}", f["cursor"])
	}
	if sel, _ := f["selection"].(map[string]any); sel == nil || sel["start"] == nil || sel["end"] == nil {
		t.Errorf("selection must be echoed: %v", f["selection"])
	}

	// `following` is client state but must be echoed so a peer can render it.
	withFollowing := presenceFrame(sid, actorID, "alice", "human", "#7aa2f7", "src/a.ts", 11, 0)
	withFollowing["following"] = "client-bob"
	mover.send(withFollowing)
	g := watcher.await(15*time.Second, func(f frame) bool {
		if f["type"] != "presence_update" {
			return false
		}
		ac := actorOf(f)
		if ac == nil || ac["id"] != actorID {
			return false
		}
		// Key on the cursor THIS frame moved: alice's previous update (10:4)
		// otherwise satisfies the predicate and the assertion races its own
		// earlier frame — it reads following:<nil> off the stale broadcast.
		cur, _ := f["cursor"].(map[string]any)
		return cur != nil && cur["line"] == float64(11)
	}, "presence_update carrying following")
	if g["following"] != "client-bob" {
		t.Errorf("presence_update did not echo `following` (§3 says it must): %v", g)
	}

	// Leaving on socket close → a presence_state snapshot without alice.
	mover.conn.Close()
	watcher.await(15*time.Second, func(f frame) bool {
		return f["type"] == "presence_state" && f["session_id"] == sid && !hasActor(f, actorID)
	}, "presence_state without alice after close")

	// Ephemeral by contract: nothing may be persisted to sqlite.
	var n int
	if err := inst.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE session_id=?`, sid).Scan(&n); err == nil && n != 0 {
		t.Errorf("presence leaked into sqlite (%d messages)", n)
	}
}

// TestPresenceAgentActorFromToolCall: §3 synthetic agent actors — a write /
// edit / bash tool_call in the session jsonl publishes {id:"agent:<session>",
// name:<session name>, kind:"agent"} for that file for 90s, derived from
// ingest.ProcessEntries (no new tailer).
func TestPresenceAgentActorFromToolCall(t *testing.T) {
	const target = "src/generated-by-agent.ts"
	inst := newInstance(t, options{
		pi: piConfig{
			ReplyText: "wrote the file",
			ToolCalls: []fakeTool{{Name: "write", Path: target, Content: "export const x = 1\n"}},
		},
	})
	id := inst.createSession(t, inst.cwd, "agent actor")
	inst.waitChildReady(t, id)
	requirePresence(t, inst, id)

	w := inst.hubClient(t)
	// Trigger a turn so the child appends the tool_call to its jsonl.
	inst.prompt(t, id, "write the file please")
	inst.waitAssistant(t, id)

	wantID := "agent:" + id
	f := w.await(30*time.Second, func(f frame) bool {
		if f["session_id"] != id {
			return false
		}
		switch f["type"] {
		case "presence_update":
			a := actorOf(f)
			return a != nil && a["id"] == wantID
		case "presence_state":
			return hasActor(f, wantID)
		}
		return false
	}, "synthetic agent presence actor "+wantID)

	// Pull the actor out of whichever frame type arrived.
	actor := actorOf(f)
	if actor == nil {
		for _, a := range actorsOf(f) {
			if m, _ := a.(map[string]any); m["id"] == wantID {
				actor = m
			}
		}
	}
	if actor == nil {
		t.Fatalf("no agent actor in %v", f)
	}
	if actor["kind"] != "agent" {
		t.Errorf("actor.kind = %v, want \"agent\"", actor["kind"])
	}
	if actor["name"] == nil || actor["name"] == "" {
		t.Errorf("agent actor must carry the session name: %v", actor)
	}
	if f["type"] == "presence_update" && f["file"] != target {
		t.Errorf("agent presence file = %v, want %s", f["file"], target)
	}
}

// TestPresenceTTLEviction: an actor is evicted after 60s of silence and the
// eviction broadcasts a presence_state snapshot. This really waits out the
// contract's 60s TTL — skipped under -short.
func TestPresenceTTLEviction(t *testing.T) {
	if testing.Short() {
		t.Skip("presence TTL is 60s by contract; skipped under -short")
	}
	inst := newInstance(t, options{})
	sid := "presence-ttl-" + randSuffix()
	inst.putSessionRow(t, sid, inst.cwd, "attached")
	requirePresence(t, inst, sid)

	watcher := inst.hubClient(t)
	mover := inst.hubClient(t)
	stop := make(chan struct{})
	defer close(stop)
	watcher.keepalive(stop)
	mover.keepalive(stop)

	const actorID = "client-ghost"
	mover.send(presenceFrame(sid, actorID, "ghost", "human", "#fff", "x.ts", 1, 1))
	watcher.await(15*time.Second, func(f frame) bool {
		a := actorOf(f)
		return f["type"] == "presence_update" && f["session_id"] == sid && a != nil && a["id"] == actorID
	}, "presence_update for ghost")

	// 60s TTL + slack. A presence_state snapshot only counts as an eviction
	// if it arrives AFTER the actor was known to be present — a join snapshot
	// (which also lacks the actor) must not satisfy this.
	mark := watcher.count()
	time.Sleep(50 * time.Second) // ~ the contract TTL, minus the grace below
	deadline := time.Now().Add(50 * time.Second)
	for time.Now().Before(deadline) {
		for _, f := range watcher.framesAfter(mark) {
			if f["type"] == "presence_state" && f["session_id"] == sid && !hasActor(f, actorID) {
				return // evicted, as specified
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Errorf("actor %s was not TTL-evicted within ~100s of silence (contract: 60s)", actorID)
}
