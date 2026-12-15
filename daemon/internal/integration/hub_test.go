package integration

// Hub fan-out + hosted child round trips (protocol-v2 §conventions, v1 hub
// contract). These are the surfaces that already ship: they must stay green,
// and they prove the harness really drives a hosted `pi` child.

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// TestWSFanOutThreeClients: three concurrent websocket clients on GET /ws
// must each receive the identical broadcast for the same event (the hub
// marshals once; every client sees byte-equal frames).
func TestWSFanOutThreeClients(t *testing.T) {
	// stallTurnMs only has to keep the frame ORDER comfortable here: the
	// settle-before-response race it used to paper over is fixed in
	// hosted.Prompt and pinned by TestFastTurnDoesNotStickTheRowOnRunning.
	inst := newInstance(t, options{gitRepo: true, pi: piConfig{StallTurn: 300}})
	var clients []*hubClient
	for n := 0; n < 3; n++ {
		clients = append(clients, inst.hubClient(t))
	}
	// All three must be registered before anything is broadcast.
	waitFor(t, "3 hub clients", 5*time.Second, func() (bool, error) {
		return inst.hub.ClientCount() == 3, nil
	})

	id := inst.createSession(t, inst.cwd, "fan-out")
	inst.waitChildReady(t, id)

	const text = "fan-out probe"
	inst.prompt(t, id, text)

	// user_prompt (broadcast by deliverPrompt) must reach all three clients
	// with the same payload.
	var payloads []string
	for _, c := range clients {
		f := c.await(20*time.Second, func(f frame) bool {
			if f["type"] != "user_prompt" || f["session_id"] != id {
				return false
			}
			d, _ := f["data"].(map[string]any)
			return d["text"] == text
		}, "user_prompt broadcast")
		b, err := json.Marshal(f["data"])
		must(t, err)
		payloads = append(payloads, string(b))
	}
	for _, p := range payloads[1:] {
		if p != payloads[0] {
			t.Errorf("clients received different payloads: %s vs %s", payloads[0], p)
		}
	}

	// The fake child emits agent_start → message_update(text_delta) →
	// agent_settled; each maps to a hub event. All three clients must see the
	// delta and the settle — the same broadcast path the IDE relies on.
	for _, c := range clients {
		c.await(20*time.Second, func(f frame) bool {
			return f["type"] == "delta" && f["session_id"] == id
		}, "delta broadcast")
		c.await(20*time.Second, func(f frame) bool {
			return f["type"] == "agent_settled" && f["session_id"] == id
		}, "agent_settled broadcast")
		c.await(20*time.Second, func(f frame) bool {
			if f["type"] != "status" || f["session_id"] != id {
				return false
			}
			d, _ := f["data"].(map[string]any)
			return d["status"] == "idle"
		}, "status idle broadcast")
	}

	// The ingested transcript frame itself must fan out too (message events
	// come from the tailer, a different code path than the RPC readLoop).
	for _, c := range clients {
		c.await(20*time.Second, func(f frame) bool {
			return f["type"] == "message" && f["session_id"] == id
		}, "message broadcast")
	}

	// The session row must settle back to idle once the child reports
	// agent_settled.
	waitFor(t, "session idle", 10*time.Second, func() (bool, error) {
		s, err := inst.db.GetSession(id)
		return s != nil && s.Status == "idle", err
	})
}

// TestIngestFromChildSessionJSONL: the hosted child's session jsonl is tailed
// and ingested — a client that connects after the fact reads the same
// transcript through GET /api/sessions/{id}/messages.
func TestIngestFromChildSessionJSONL(t *testing.T) {
	inst := newInstance(t, options{})
	id := inst.createSession(t, inst.cwd, "ingest")
	inst.waitChildReady(t, id)
	inst.prompt(t, id, "hello fake pi")
	inst.waitAssistant(t, id)

	_, body := inst.do("GET", "/api/sessions/"+id+"/messages", nil)
	var msgs []map[string]any
	must(t, json.Unmarshal(body, &msgs))
	var roles []string
	for _, m := range msgs {
		roles = append(roles, m["role"].(string))
	}
	t.Logf("ingested roles: %v", roles)
	if len(msgs) < 2 {
		t.Fatalf("want ≥2 ingested messages (user + assistant), got %d", len(msgs))
	}
	var sawUser, sawAssistant bool
	for _, m := range msgs {
		switch m["role"] {
		case "user":
			sawUser = true
		case "assistant":
			sawAssistant = true
		}
	}
	if !sawUser || !sawAssistant {
		t.Fatalf("want both roles ingested, got %v", roles)
	}
}

// TestWSTokenRequired: /ws and the v2 surfaces all sit behind the bearer
// token (?token= for websockets, Authorization: for HTTP).
func TestWSTokenRequired(t *testing.T) {
	inst := newInstance(t, options{})
	c, resp, err := websocket.DefaultDialer.Dial(inst.WSURL+"/ws", nil)
	if err == nil {
		c.Close()
		t.Fatalf("unauthenticated /ws was accepted")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /ws: got %v (%v), want 401", resp, err)
	}
	inst.expectUnauth(t, "GET", "/api/sessions")
}
