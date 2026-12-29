package subagents

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func strp(s string) *string { return &s }

func TestNewSeedsDefaultsAndPersists(t *testing.T) {
	p := filepath.Join(t.TempDir(), "subagents.json")
	s := New(p)
	c := s.Config()
	if c.Profiles["default"] != "spark/qwen3.8-sglang" || c.Profiles["quick"] != "glimmer/muse-glimmer-1.5-30b" {
		t.Fatalf("defaults: %+v", c.Profiles)
	}
	if c.Agents["scout"] != "quick" || c.Agents["researcher"] != "default" {
		t.Fatalf("agent defaults: %+v", c.Agents)
	}
	// seeded to disk, so a restart does not reseed over a user's edits
	if _, err := os.Stat(p); err != nil {
		t.Fatal("defaults not persisted:", err)
	}
	// and the second open reads the file, not the seed
	s2 := New(p)
	if s2.Config().Profiles["default"] != c.Profiles["default"] {
		t.Fatal("second New did not load the persisted file")
	}
}

func TestUpdateMergesAndDeletes(t *testing.T) {
	p := filepath.Join(t.TempDir(), "subagents.json")
	s := New(p)
	c, err := s.Update(
		map[string]*string{"deep": strp("proxy/fireworks/accounts/fireworks/models/glm-5p3-flash"), "quick": strp("glimmer/muse-glimmer-1.5-30b")},
		map[string]*string{"researcher": strp("deep")},
	)
	if err != nil {
		t.Fatal(err)
	}
	if c.Profiles["deep"] == "" || c.Profiles["default"] != "spark/qwen3.8-sglang" {
		t.Fatalf("merge lost a profile: %+v", c.Profiles)
	}
	if c.Agents["researcher"] != "deep" || c.Agents["scout"] != "quick" {
		t.Fatalf("merge lost an agent: %+v", c.Agents)
	}
	// nil leaves a value alone; "" deletes it
	c, err = s.Update(map[string]*string{"deep": nil, "quick": strp("")}, map[string]*string{"researcher": strp("")})
	if err != nil {
		t.Fatal(err)
	}
	if c.Profiles["quick"] != "" || c.Profiles["deep"] != "proxy/fireworks/accounts/fireworks/models/glm-5p3-flash" {
		t.Fatalf("delete/nil wrong: %+v", c.Profiles)
	}
	if _, ok := c.Agents["researcher"]; ok {
		t.Fatalf("agent delete did not land: %+v", c.Agents)
	}
	// round-trip: a fresh service sees the same config
	if got := New(p).Config(); got.Profiles["default"] != "spark/qwen3.8-sglang" || got.Profiles["quick"] != "" {
		t.Fatalf("persisted config drifted: %+v", got)
	}
}

func TestUpdateRejectsBareModelIDs(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "subagents.json"))
	if _, err := s.Update(map[string]*string{"bad": strp("qwen3.8")}, nil); err == nil {
		t.Fatal("bare model id accepted")
	}
	if _, err := s.Update(map[string]*string{"bad": strp("/qwen")}, nil); err == nil {
		t.Fatal("leading-slash spec accepted")
	}
	if _, err := s.Update(map[string]*string{"bad": strp("spark/")}, nil); err == nil {
		t.Fatal("trailing-slash spec accepted")
	}
	if c := s.Config(); len(c.Profiles) != 2 {
		t.Fatalf("rejected updates mutated the config: %+v", c.Profiles)
	}
}

func TestCorruptFileFallsBackToDefaults(t *testing.T) {
	p := filepath.Join(t.TempDir(), "subagents.json")
	_ = os.WriteFile(p, []byte("{not json"), 0o600)
	c := New(p).Config()
	if c.Profiles["default"] != "spark/qwen3.8-sglang" {
		t.Fatalf("corrupt file: %+v", c.Profiles)
	}
	// a config with only one map still gets the other initialised
	_ = os.WriteFile(p, []byte(`{"profiles":{"only":"a/b"}}`), 0o600)
	c = New(p).Config()
	if c.Profiles["only"] != "a/b" || c.Agents == nil {
		t.Fatalf("partial config: %+v", c)
	}
}

func TestConfigReturnsACopy(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "subagents.json"))
	c := s.Config()
	c.Profiles["default"] = "evil/model"
	if s.Config().Profiles["default"] == "evil/model" {
		t.Fatal("Config() leaked the live map")
	}
}

func TestPersistIsJSON(t *testing.T) {
	p := filepath.Join(t.TempDir(), "subagents.json")
	New(p)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatalf("persisted file is not valid JSON: %v", err)
	}
}
