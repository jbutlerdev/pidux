package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fs_roots was the one setting with no PIDUX_* override, which is how onboarding
// kept losing an afternoon: an env-only spawn answers /api/health, logs you in
// and lists sessions, while every /api/fs/* read is a 403 and the Explorer shows
// an empty folder with a `!` on it. These tests are the difference between that
// being a daemon bug and being a documented two-minute fix.
//
// Load writes config.json when it has to generate a token, so every case here
// pins HOME and XDG_CONFIG_HOME at temp dirs: the assertions about what landed
// in cfg would otherwise be reading a real operator's config.
func loadWith(t *testing.T, configJSON, env string) *Config {
	t.Helper()
	home := t.TempDir()
	xdg := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("PIDUX_FS_ROOTS", "") // env unset means unset, not "serve nothing"
	if configJSON != "" {
		dir := filepath.Join(xdg, "pidux")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(configJSON), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if env != "" {
		t.Setenv("PIDUX_FS_ROOTS", env)
	}
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return cfg
}

// The whole point: a spawn with no config file at all gets working roots from
// the environment, split on the OS path-list delimiter.
func TestFSRootsFromEnvAlone(t *testing.T) {
	a := t.TempDir()
	b := t.TempDir()
	cfg := loadWith(t, "", a+string(filepath.ListSeparator)+b)
	if len(cfg.FSRoots) != 2 || cfg.FSRoots[0] != a || cfg.FSRoots[1] != b {
		t.Fatalf("FSRoots = %v, want exactly [%s %s]", cfg.FSRoots, a, b)
	}
	if cfg.FSRootsSource != "PIDUX_FS_ROOTS" {
		t.Errorf("FSRootsSource = %q, want PIDUX_FS_ROOTS; the startup log must name the source that decided", cfg.FSRootsSource)
	}
}

// Documented precedence: env WINS — it replaces the config file's list, it does
// not extend it. Flip this to an append and the second assertion goes red: the
// config-only root would still be exported, which is the surprising (and less
// safe) direction for an operator who named their roots on the command line.
func TestFSRootsEnvReplacesConfigFile(t *testing.T) {
	fromFile := t.TempDir()
	fromEnv := t.TempDir()
	file, err := json.Marshal(map[string]any{"fs_roots": []string{fromFile}})
	if err != nil {
		t.Fatal(err)
	}
	cfg := loadWith(t, string(file), fromEnv)
	if len(cfg.FSRoots) != 1 || cfg.FSRoots[0] != fromEnv {
		t.Fatalf("FSRoots = %v, want only the env root %s (env wins, does not extend)", cfg.FSRoots, fromEnv)
	}
	for _, r := range cfg.FSRoots {
		if r == fromFile {
			t.Errorf("the config-file root %s survived an explicit PIDUX_FS_ROOTS", fromFile)
		}
	}
	if cfg.FSRootsSource != "PIDUX_FS_ROOTS" {
		t.Errorf("FSRootsSource = %q", cfg.FSRootsSource)
	}
}

// Without the env var the file still decides, and the log names the file — the
// operator has to be able to tell the two sources apart from one log line.
func TestFSRootsFromFileNamesTheFile(t *testing.T) {
	fromFile := t.TempDir()
	file, err := json.Marshal(map[string]any{"fs_roots": []string{fromFile}})
	if err != nil {
		t.Fatal(err)
	}
	cfg := loadWith(t, string(file), "")
	if len(cfg.FSRoots) != 1 || cfg.FSRoots[0] != fromFile {
		t.Fatalf("FSRoots = %v, want the configured %s", cfg.FSRoots, fromFile)
	}
	if !strings.Contains(cfg.FSRootsSource, filepath.Join("pidux", "config.json")) {
		t.Errorf("FSRootsSource = %q, want the config.json path", cfg.FSRootsSource)
	}
}

// An unset and an empty PIDUX_FS_ROOTS are the same thing (every other override
// here behaves this way); "serve nothing" is done by leaving the key out, not by
// exporting the empty string.
func TestFSRootsEmptyEnvMeansUnset(t *testing.T) {
	fromFile := t.TempDir()
	file, err := json.Marshal(map[string]any{"fs_roots": []string{fromFile}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PIDUX_FS_ROOTS", "")
	cfg := loadWith(t, string(file), "")
	if len(cfg.FSRoots) != 1 || cfg.FSRoots[0] != fromFile {
		t.Fatalf("an empty PIDUX_FS_ROOTS discarded the configured roots: %v", cfg.FSRoots)
	}
}

// Empty fields are not roots. canonicalDir("") resolves to the daemon's own
// working directory, so `PIDUX_FS_ROOTS=/src/app:` — the trailing delimiter
// everyone types — must not quietly export wherever piduxd was started.
func TestFSRootsEnvDropsEmptyFields(t *testing.T) {
	sep := string(filepath.ListSeparator)
	real := t.TempDir()
	cfg := loadWith(t, "", sep+real+sep+sep)
	for _, r := range cfg.FSRoots {
		if strings.TrimSpace(r) == "" {
			t.Fatalf("FSRoots = %q: an empty entry means the daemon's working directory, which nobody exported", cfg.FSRoots)
		}
	}
	if len(cfg.FSRoots) != 1 || cfg.FSRoots[0] != real {
		t.Fatalf("FSRoots = %v, want exactly [%s]", cfg.FSRoots, real)
	}
}

// The env list is a one-off, so it must not be baked into the file Load writes
// on first start (no config.json yet, token generated): a single
// `PIDUX_FS_ROOTS=/tmp/x piduxd` would otherwise keep exporting /tmp/x after the
// env var is gone, with no key to delete.
func TestFSRootsFromEnvIsNotPersisted(t *testing.T) {
	cfg := loadWith(t, "", t.TempDir())
	written, err := os.ReadFile(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "pidux", "config.json"))
	if err != nil {
		t.Fatal(err) // the token still has to be generated and written
	}
	if strings.Contains(string(written), "fs_roots") {
		t.Errorf("env-supplied roots were written into config.json:\n%s", written)
	}
	var back Config
	if err := json.Unmarshal(written, &back); err != nil {
		t.Fatalf("the config.json Load wrote is not readable back: %v", err)
	}
	if len(back.FSRoots) != 0 {
		t.Errorf("config.json carries fs_roots %v from a one-off env spawn", back.FSRoots)
	}
	if back.Token == "" || back.Token != cfg.Token {
		t.Errorf("token was not generated-and-persisted alongside it")
	}
}
