package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A sessions_dir that does not exist is the most expensive typo in this file.
// The daemon reads pi's transcripts back from it, so every hosted session
// starts, runs, and shows an empty conversation — with no error anywhere, and
// no hint that a config line is responsible. This is the difference between a
// five-minute fix and a day spent suspecting the agent.

func TestSessionsDirProblem(t *testing.T) {
	existing := t.TempDir()
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		dir      string
		wantMsg  bool
		contains string
	}{
		{name: "a directory that exists is fine", dir: existing, wantMsg: false},
		{
			name:     "a missing directory is named, with the default to fall back on",
			dir:      filepath.Join(t.TempDir(), "never-created"),
			wantMsg:  true,
			contains: "does not exist",
		},
		{
			name:     "a file where a directory should be",
			dir:      file,
			wantMsg:  true,
			contains: "not a directory",
		},
		{
			name:     "unset",
			dir:      "",
			wantMsg:  true,
			contains: "unset",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := &Config{SessionsDir: c.dir}
			got := cfg.SessionsDirProblem()
			if !c.wantMsg {
				if got != "" {
					t.Fatalf("want no problem, got %q", got)
				}
				return
			}
			if got == "" {
				t.Fatalf("want a warning for %q, got none", c.dir)
			}
			if !strings.Contains(got, c.contains) {
				t.Fatalf("warning %q does not say %q", got, c.contains)
			}
			// The whole point of the message is that an operator can act on it
			// without reading this source file.
			if !strings.Contains(got, "sessions_dir") {
				t.Fatalf("warning %q never names the setting to change", got)
			}
		})
	}
}

// The default has to be where pi actually writes, not where we wish it did — a
// default that disagrees with pi is how every hosted session ends up with an
// empty conversation on a machine with no config file at all.
func TestDefaultSessionsDirIsPiLocation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // no config.json: pure defaults
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load with no config: %v", err)
	}
	want := filepath.Join(home, ".pi", "agent", "sessions")
	if cfg.SessionsDir != want {
		t.Fatalf("default sessions dir is %q, want pi's own location %q", cfg.SessionsDir, want)
	}
}
