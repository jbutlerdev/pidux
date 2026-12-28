package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Build information, stamped at link time by the release build:
//
//	go build -ldflags "-X github.com/jbutlerdev/pidux/daemon/internal/config.Version=v1.3.0
//	  -X ...Commit=$(git rev-parse --short HEAD) -X ...BuildDate=$(date -u +%Y-%m-%dT%H:%M:%SZ)"
var (
	Version   = "dev"
	Commit    = "unknown"
	BuildDate = "unknown"
)

// Config is the daemon configuration, loaded from ~/.config/pidux/config.json
// with environment overrides (PIDUX_ADDR, PIDUX_TOKEN, PIDUX_DB, PI_SESSIONS_DIR,
// PIDUX_PI_BIN, PIDUX_ATTACHMENTS_DIR, PIDUX_FS_ROOTS).
type Config struct {
	// BindAddr is the host:port the daemon listens on.
	BindAddr string `json:"bind_addr"`
	// Token authenticates all API and websocket clients.
	Token string `json:"token"`
	// DBPath is the sqlite database location.
	DBPath string `json:"db_path"`
	// SessionsDir is the pi session jsonl root (default ~/.pi/agent/sessions).
	SessionsDir string `json:"sessions_dir"`
	// PiBin is the pi executable used for hosted sessions and name generation.
	// Empty means auto-discover (PATH, then mise shims and common install dirs).
	PiBin string `json:"pi_bin,omitempty"`
	// AttachmentsDir holds image blobs extracted from session messages
	// (default ~/.local/share/pidux/attachments; env PIDUX_ATTACHMENTS_DIR).
	AttachmentsDir string `json:"attachments_dir,omitempty"`
	// FSRoots are the directories the /api/fs* surfaces may serve in addition
	// to session cwds. Empty by default: an IDE can only see folders someone
	// opened a session in until an admin opts a path in (protocol-v2 §roots).
	// Set them in config.json under "fs_roots", or in PIDUX_FS_ROOTS (see Load:
	// a non-empty PIDUX_FS_ROOTS REPLACES the file's list).
	FSRoots []string `json:"fs_roots,omitempty"`
	// FSRootsSource names where FSRoots came from — "PIDUX_FS_ROOTS" or the
	// config.json path — so the startup log can name the source that decided.
	// Provenance, not a setting: never serialised, or config.json would gain a
	// key nobody reads back.
	FSRootsSource string `json:"-"`
}

func home() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return "/"
	}
	return h
}

func configDir() string {
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		return filepath.Join(x, "pidux")
	}
	return filepath.Join(home(), ".config", "pidux")
}

func randToken() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func Load() (*Config, error) {
	dir := configDir()
	dataDir := filepath.Join(home(), ".local", "share", "pidux")

	cfg := Config{
		BindAddr:       "0.0.0.0:8790",
		DBPath:         filepath.Join(dataDir, "pidux.db"),
		SessionsDir:    filepath.Join(home(), ".pi", "agent", "sessions"),
		AttachmentsDir: filepath.Join(dataDir, "attachments"),
	}

	cfgPath := filepath.Join(dir, "config.json")
	if b, err := os.ReadFile(cfgPath); err == nil {
		if err := json.Unmarshal(b, &cfg); err != nil {
			return nil, errors.New("bad config.json: " + err.Error())
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	if v := os.Getenv("PIDUX_ADDR"); v != "" {
		cfg.BindAddr = v
	}
	if v := os.Getenv("PIDUX_TOKEN"); v != "" {
		cfg.Token = v
	}
	if v := os.Getenv("PIDUX_DB"); v != "" {
		cfg.DBPath = v
	}
	if v := os.Getenv("PI_SESSIONS_DIR"); v != "" {
		cfg.SessionsDir = v
	}
	if v := os.Getenv("PIDUX_PI_BIN"); v != "" {
		cfg.PiBin = v
	}
	if v := os.Getenv("PIDUX_ATTACHMENTS_DIR"); v != "" {
		cfg.AttachmentsDir = v
	}

	changed := false
	if cfg.Token == "" {
		cfg.Token = randToken()
		changed = true
	}
	_, statErr := os.Stat(cfgPath)
	if changed || os.IsNotExist(statErr) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		b, _ := json.MarshalIndent(&cfg, "", "  ")
		if err := os.WriteFile(cfgPath, b, 0o600); err != nil {
			return nil, err
		}
	}

	// PIDUX_FS_ROOTS is the env source for fs_roots: the same values, the same
	// rules. Precedence: **env wins — a non-empty PIDUX_FS_ROOTS replaces the
	// config file's list, it does not extend it** (the same rule as every other
	// PIDUX_* override here, and an operator who names the roots on the command
	// line means exactly those, not those plus whatever a stale config.json
	// exports — a file they may not be able to read). An empty value means unset,
	// not "serve nothing".
	//
	// This changes only where the list comes from. Every check stays where it is
	// — api.resolveRoot/canonicalDir, per request — so `..`, symlinks, plain
	// files and missing directories are refused exactly as they are for a
	// config-file entry. Adding a check here, or dropping one, moves the trust
	// boundary.
	//
	// Applied after the write-back above on purpose: baking env-supplied roots
	// into a first-start config.json would make one
	// `PIDUX_FS_ROOTS=/tmp/x piduxd` export /tmp/x forever, with nothing to unset.
	if v := os.Getenv("PIDUX_FS_ROOTS"); v != "" {
		roots := make([]string, 0, 4)
		for _, r := range filepath.SplitList(v) { // os.PathListSeparator: ':' / ';'
			// An empty field must never reach FSRoots: canonicalDir("") resolves
			// it to the daemon's cwd, so a trailing ":" would quietly export
			// wherever piduxd happens to be running.
			if r = strings.TrimSpace(r); r != "" {
				roots = append(roots, r)
			}
		}
		cfg.FSRoots = roots
		cfg.FSRootsSource = "PIDUX_FS_ROOTS"
	} else {
		// No env list: the file decided — even when it decided nothing, which is
		// the case the startup warning has to name a path for.
		cfg.FSRootsSource = cfgPath
	}
	if err := os.MkdirAll(filepath.Dir(cfg.DBPath), 0o700); err != nil {
		return nil, err
	}
	if cfg.AttachmentsDir != "" {
		if err := os.MkdirAll(cfg.AttachmentsDir, 0o700); err != nil {
			return nil, err
		}
	}
	return &cfg, nil
}

// ResolvePiBin locates the pi executable. It honours an explicit config/env
// override, otherwise probes PATH and the places pi is commonly installed
// (mise shims included). systemd user services get a minimal boot-time PATH,
// so relying on exec.LookPath alone breaks hosted sessions.
func (c *Config) ResolvePiBin() string {
	if c.PiBin != "" {
		if p := expandHome(c.PiBin); p != "" && isExec(p) {
			return p
		}
		if p, err := exec.LookPath(c.PiBin); err == nil {
			return p
		}
	}
	if p, err := exec.LookPath("pi"); err == nil {
		return p
	}
	h := home()
	cands := []string{
		filepath.Join(h, ".local", "share", "mise", "shims", "pi"),
		filepath.Join(h, ".local", "share", "mise", "installs", "pi", "latest", "pi", "pi"),
		filepath.Join(h, ".local", "bin", "pi"),
		"/usr/local/bin/pi",
		"/usr/bin/pi",
	}
	for _, p := range cands {
		if isExec(p) {
			return p
		}
	}
	return ""
}

func expandHome(p string) string {
	if len(p) > 1 && p[0] == '~' && (p[1] == '/' || p[1] == '\\') {
		return filepath.Join(home(), p[2:])
	}
	return p
}

func isExec(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir() && fi.Mode().Perm()&0o111 != 0
}

// SessionsDirProblem explains why hosted agents' transcripts would not be
// found, or returns "" when the directory is there. pi writes its session jsonl
// under this root and the daemon reads them back from it: point sessions_dir at
// a path that does not exist and every hosted session runs perfectly and shows
// an empty conversation, with no error anywhere in sight. The daemon logs this
// at startup rather than letting an operator conclude the agent is broken.
func (c *Config) SessionsDirProblem() string {
	if c.SessionsDir == "" {
		return "sessions_dir is unset, so hosted agents' transcripts cannot be found (pi writes to ~/.pi/agent/sessions)"
	}
	fi, err := os.Stat(c.SessionsDir)
	if err != nil {
		return "sessions_dir " + c.SessionsDir + " does not exist, so hosted sessions will show an empty conversation " +
			"(pi writes its transcripts under this root; its own default is ~/.pi/agent/sessions — delete the " +
			"sessions_dir setting, or create the directory, to fix it)"
	}
	if !fi.IsDir() {
		return "sessions_dir " + c.SessionsDir + " is not a directory, so hosted sessions will show an empty conversation"
	}
	return ""
}
