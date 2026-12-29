package api

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/jbutlerdev/pidux/daemon/internal/subagents"
)

// The subagent model mapping is server-owned: the phone edits it, the
// extension reads it. These tests pin the merge semantics the app relies
// on — a row edit must not clobber the rows it did not touch.
func TestSubagentsConfigRoutes(t *testing.T) {
	s := &Server{subagents: subagents.New(filepath.Join(t.TempDir(), "subagents.json"))}

	var got map[string]any
	w := httptest.NewRecorder()
	s.handleSubagentsConfigGet(w, httptest.NewRequest("GET", "/api/subagents/config", nil))
	if w.Code != 200 {
		t.Fatalf("GET: %d", w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	profiles := got["profiles"].(map[string]any)
	if profiles["default"] != "spark/qwen3.8-sglang" || profiles["quick"] != "glimmer/muse-glimmer-1.5-30b" {
		t.Fatalf("GET defaults: %+v", profiles)
	}

	put := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.handleSubagentsConfigPut(w, httptest.NewRequest("PUT", "/api/subagents/config", bytes.NewReader([]byte(body))))
		return w
	}

	// add a profile and point researcher at it; everything else untouched
	w = put(`{"profiles":{"deep":"proxy/fireworks/accounts/fireworks/models/glm-5p3-flash"},"agents":{"researcher":"deep"}}`)
	if w.Code != 200 {
		t.Fatalf("PUT add: %d %s", w.Code, w.Body.String())
	}
	var after map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &after); err != nil {
		t.Fatal(err)
	}
	if after["profiles"].(map[string]any)["deep"] == "" || after["agents"].(map[string]any)["researcher"] != "deep" {
		t.Fatalf("PUT add did not land: %+v", after)
	}
	if after["profiles"].(map[string]any)["default"] != "spark/qwen3.8-sglang" {
		t.Fatalf("PUT add clobbered an untouched profile: %+v", after["profiles"])
	}

	// explicit null leaves a value alone
	w = put(`{"profiles":{"default":null}}`)
	if w.Code != 200 {
		t.Fatalf("PUT null: %d", w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &after); err != nil {
		t.Fatal(err)
	}
	if after["profiles"].(map[string]any)["default"] != "spark/qwen3.8-sglang" {
		t.Fatalf("null should be a no-op: %+v", after["profiles"])
	}

	// empty string deletes
	w = put(`{"profiles":{"deep":""},"agents":{"researcher":""}}`)
	if w.Code != 200 {
		t.Fatalf("PUT delete: %d", w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &after); err != nil {
		t.Fatal(err)
	}
	if _, ok := after["profiles"].(map[string]any)["deep"]; ok {
		t.Fatalf("delete did not land: %+v", after["profiles"])
	}
	if _, ok := after["agents"].(map[string]any)["researcher"]; ok {
		t.Fatalf("agent delete did not land: %+v", after["agents"])
	}

	// a bad spec is a 400 and changes nothing
	w = put(`{"profiles":{"bad":"qwen3.8"}}`)
	if w.Code != 400 {
		t.Fatalf("bad spec: got %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	s.handleSubagentsConfigGet(w, httptest.NewRequest("GET", "/api/subagents/config", nil))
	if err := json.Unmarshal(w.Body.Bytes(), &after); err != nil {
		t.Fatal(err)
	}
	if _, ok := after["profiles"].(map[string]any)["bad"]; ok {
		t.Fatal("rejected update leaked into the stored config")
	}
}
