// Package subagents holds the model mapping for pidux_subagent children:
// named profiles ("quick", "default", "deep", ...) that map to a
// "provider/model" spec, and which profile each agent kind starts with.
// The daemon is the owner because both the extension (which dispatches
// children) and the Android app (which edits the mapping) need the same
// answer, and because a mapping written from the phone has to reach a pi
// process that may already be running. Persisted as JSON next to the
// daemon's db, like the TTS config.
package subagents

import (
	"encoding/json"
	"errors"
	"os"
	"sync"
)

// Config is the whole mapping. Profiles maps a profile name to a
// "provider/model" spec; Agents maps an agent kind (scout, reviewer,
// researcher) to the profile it starts with. An agent whose profile is
// missing, or a profile that does not exist, degrades to the "default"
// profile and then to the dispatching session's own model — resolution
// lives in the extension, this package only stores and validates.
type Config struct {
	Profiles map[string]string `json:"profiles"`
	Agents   map[string]string `json:"agents"`
}

// DefaultConfig seeds the mapping with the lab's current workhorses:
// Qwen 3.8 for the general subagent, Muse glimmer 1.5 for the fast one.
// "deep" is deliberately absent — adding it is one row in Settings, and
// seeding it with a guess would hide that it has not been configured.
func DefaultConfig() Config {
	return Config{
		Profiles: map[string]string{
			"default": "spark/qwen3.8-sglang",
			"quick":   "glimmer/muse-glimmer-1.5-30b",
		},
		Agents: map[string]string{
			"scout":     "quick",
			"reviewer":  "default",
			"researcher": "default",
		},
	}
}

type Service struct {
	mu   sync.RWMutex
	path string
	cfg  Config
}

// New loads the config from path, seeding and persisting the defaults when
// the file does not exist yet (or cannot be parsed).
func New(path string) *Service {
	s := &Service{path: path, cfg: DefaultConfig()}
	if b, err := os.ReadFile(path); err == nil {
		var c Config
		if json.Unmarshal(b, &c) == nil {
			if c.Profiles == nil {
				c.Profiles = map[string]string{}
			}
			if c.Agents == nil {
				c.Agents = map[string]string{}
			}
			s.cfg = c
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		// unreadable: keep the defaults in memory and try to repair the file
	} else {
		_ = s.persistLocked()
	}
	return s
}

func (s *Service) Config() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := Config{
		Profiles: make(map[string]string, len(s.cfg.Profiles)),
		Agents:   make(map[string]string, len(s.cfg.Agents)),
	}
	for k, v := range s.cfg.Profiles {
		out.Profiles[k] = v
	}
	for k, v := range s.cfg.Agents {
		out.Agents[k] = v
	}
	return out
}

// Update merges a partial edit into the config. A nil entry leaves the
// value untouched; an empty string deletes the key. Profile values must be
// "provider/model" specs — a bare model id would silently resolve to
// whatever provider pi guesses at, so reject it here, once.
func (s *Service) Update(profiles, agents map[string]*string) (Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range profiles {
		if v == nil {
			continue
		}
		if *v == "" {
			delete(s.cfg.Profiles, k)
			continue
		}
		if !validSpec(*v) {
			return s.snapshotLocked(), errors.New("profile " + k + ": model must be provider/model, e.g. spark/qwen3.8-sglang")
		}
		s.cfg.Profiles[k] = *v
	}
	for k, v := range agents {
		if v == nil {
			continue
		}
		if *v == "" {
			delete(s.cfg.Agents, k)
			continue
		}
		s.cfg.Agents[k] = *v
	}
	if err := s.persistLocked(); err != nil {
		return s.snapshotLocked(), err
	}
	return s.snapshotLocked(), nil
}

func (s *Service) snapshotLocked() Config {
	out := Config{
		Profiles: make(map[string]string, len(s.cfg.Profiles)),
		Agents:   make(map[string]string, len(s.cfg.Agents)),
	}
	for k, v := range s.cfg.Profiles {
		out.Profiles[k] = v
	}
	for k, v := range s.cfg.Agents {
		out.Agents[k] = v
	}
	return out
}

func (s *Service) persistLocked() error {
	b, err := json.MarshalIndent(s.cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func validSpec(spec string) bool {
	for i := 0; i < len(spec); i++ {
		if spec[i] == '/' {
			return i > 0 && i < len(spec)-1
		}
	}
	return false
}
