package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// §3's optional `viewport` ({start_line,end_line}, 1-based inclusive) is relayed
// verbatim by GET /api/presence: the daemon has no file, so clamping is the
// client's job and dropping a rect the actor really is looking at is not.

func TestPresenceRouteRelaysViewport(t *testing.T) {
	tests := []struct {
		name     string
		viewport any    // nil omits the key entirely
		want     string // substring of the snapshot body, "" = must be absent
		deny     string // substring that must never appear
	}{
		{
			name:     "a rect is relayed with snake_case keys",
			viewport: map[string]any{"start_line": 41, "end_line": 62},
			want:     `"viewport":{"start_line":41,"end_line":62}`,
		},
		{
			name:     "an over-long endLine survives the round trip",
			viewport: map[string]any{"start_line": 1, "end_line": 99999},
			want:     `"viewport":{"start_line":1,"end_line":99999}`,
		},
		{
			name: "no viewport is no viewport",
			deny: `"viewport"`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hs, h := newTestServer(t)
			_, conn := wsDial(t, hs, "/ws?token=sekret")
			frame := map[string]any{"type": "presence", "session_id": "s1",
				"actor": map[string]any{"id": "c1", "name": "jacob", "kind": "human"}, "file": "a.ts"}
			if tc.viewport != nil {
				frame["viewport"] = tc.viewport
			}
			if err := conn.WriteJSON(frame); err != nil {
				t.Fatal(err)
			}

			var raw []byte
			for deadline := time.Now().Add(5 * time.Second); ; {
				code, body := v2Do(t, hs, "GET", "/api/presence?session=s1", "sekret", nil)
				if code != http.StatusOK {
					t.Fatalf("presence: %d %s", code, body)
				}
				raw = body
				if strings.Contains(string(raw), `"jacob"`) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("presence frame on /ws never reached the manager: %s (clients=%d)",
						raw, h.ClientCount())
				}
				time.Sleep(20 * time.Millisecond)
			}

			if tc.want != "" && !strings.Contains(string(raw), tc.want) {
				t.Errorf("snapshot must carry %s, got %s", tc.want, raw)
			}
			if tc.deny != "" && strings.Contains(string(raw), tc.deny) {
				t.Errorf("snapshot must not carry %s, got %s", tc.deny, raw)
			}
			// The frame must still be decodable by a client that models the field.
			var body struct {
				Actors []struct {
					Viewport *struct {
						StartLine int `json:"start_line"`
						EndLine   int `json:"end_line"`
					} `json:"viewport"`
				} `json:"actors"`
			}
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatalf("body %s: %v", raw, err)
			}
			if len(body.Actors) != 1 {
				t.Fatalf("want 1 actor, got %s", raw)
			}
			got := body.Actors[0].Viewport
			if tc.viewport == nil {
				if got != nil {
					t.Errorf("absent viewport must decode to nil, got %+v", *got)
				}
				return
			}
			if got == nil {
				t.Fatalf("viewport lost through the REST snapshot: %s", raw)
			}
			if got.StartLine < 1 || got.EndLine < got.StartLine {
				t.Errorf("nonsense rect relayed as if it were real: %+v", *got)
			}
		})
	}
}
