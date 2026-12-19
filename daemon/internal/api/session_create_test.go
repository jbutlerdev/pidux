package api

// POST /api/sessions is the only way anything creates an agent, and until now it
// read five fields: cwd, name, model, provider, prompt. protocol-v2 §4 promises
// creation-time mode ("New session with execution_mode:"involved" +
// involved_strategy:"worktree": hosted.launch runs the child in a worktree"),
// so an involved session started by the API came back `auto` — the agent's first
// writes landed on the real tree until a human noticed — and Tier 2 (worktree)
// could not be asked for at all, because the worktree is chosen at launch.
//
// The other half of this file is about cwd. A token holder could create a session
// with cwd=/etc and a child was launched there; and every refusal came back as
// 500, which is the status a client reads as "the daemon broke", not "you asked
// for something illegal".

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbutlerdev/pidux/daemon/internal/config"
	"github.com/jbutlerdev/pidux/daemon/internal/cron"
	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"github.com/jbutlerdev/pidux/daemon/internal/hosted"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
	"github.com/jbutlerdev/pidux/daemon/internal/namegen"
	"github.com/jbutlerdev/pidux/daemon/internal/tail"
)

type createFixture struct {
	srv *httptest.Server
	db  *db.DB
}

// newCreateFixture builds a server whose pi is /bin/false: these tests judge what
// the API accepts and records, not what an agent does afterwards.
func newCreateFixture(t *testing.T) *createFixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home) // WorktreePath is under ~/.local/share/pidux
	dir := t.TempDir()
	d, err := db.Open(filepath.Join(dir, "pidux.db"))
	if err != nil {
		t.Fatal(err)
	}
	h := hub.New()
	tails := tail.NewManager(d, h)
	sessionsDir := filepath.Join(dir, "pi-sessions")
	hm := hosted.NewManager(d, h, tails, sessionsDir, "/bin/false")
	cfg := &config.Config{Token: testToken, DBPath: filepath.Join(dir, "pidux.db"), SessionsDir: sessionsDir}
	srv := New(cfg, d, h, tails, hm, namegen.New("", ""), cron.NewStore(d), os.DirFS(dir))
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { ts.Close(); d.Close() })
	return &createFixture{srv: ts, db: d}
}

func (f *createFixture) create(t *testing.T, body map[string]any) (*http.Response, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest("POST", f.srv.URL+"/api/sessions", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("authorization", "Bearer "+testToken)
	req.Header.Set("content-type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res, out
}

func gitRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	repo := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "a.txt")
	run("commit", "-q", "-m", "one")
	return repo
}

// The contract's promise, asserted where it was broken: asking for involved at
// creation must produce an involved row, and asking for the worktree tier must
// actually put the child in a worktree while the row keeps the real cwd.
func TestCreateSessionHonoursExecutionMode(t *testing.T) {
	f := newCreateFixture(t)
	repo := gitRepo(t)

	res, body := f.create(t, map[string]any{
		"cwd": repo, "name": "gate me",
		"execution_mode": "involved", "involved_strategy": "worktree",
	})
	if res.StatusCode != 201 {
		t.Fatalf("status = %d (%v), want 201", res.StatusCode, body)
	}
	id, _ := body["id"].(string)
	if id == "" {
		t.Fatalf("no session id in %v", body)
	}
	sess, err := f.db.GetSession(id)
	if err != nil || sess == nil {
		t.Fatalf("row missing: %v", err)
	}
	if sess.ExecutionMode != "involved" {
		t.Errorf("execution_mode = %q, want involved — an involved session that starts in auto lets the agent write the real tree", sess.ExecutionMode)
	}
	if sess.InvolvedStrategy != "worktree" {
		t.Errorf("involved_strategy = %q, want worktree", sess.InvolvedStrategy)
	}
	if sess.Cwd != repo {
		t.Errorf("cwd = %q, want the real project path %q (the row is the user's project, not the sandbox)", sess.Cwd, repo)
	}
	// The proof the tier is real: a registered git worktree at the contract's path.
	path := hosted.WorktreePath(id)
	if st, err := os.Stat(path); err != nil || !st.IsDir() {
		t.Fatalf("no worktree at %s: %v — the child ran unsandboxed in the user's tree", path, err)
	}
	if _, err := os.Stat(filepath.Join(path, ".git")); err != nil {
		t.Errorf("worktree has no .git: %v", err)
	}
}

// `involved` without a strategy is involved + virtual (the default column value),
// and auto must never grow a worktree: a strategy is only a strategy for the mode
// that uses it.
func TestCreateSessionModeDefaultsAndLimits(t *testing.T) {
	f := newCreateFixture(t)

	res, body := f.create(t, map[string]any{"cwd": t.TempDir(), "execution_mode": "involved"})
	if res.StatusCode != 201 {
		t.Fatalf("status = %d (%v)", res.StatusCode, body)
	}
	sess, _ := f.db.GetSession(body["id"].(string))
	if sess == nil || sess.ExecutionMode != "involved" || sess.InvolvedStrategy != "virtual" {
		t.Fatalf("row = %+v, want involved+virtual", sess)
	}

	res, body = f.create(t, map[string]any{"cwd": t.TempDir(), "involved_strategy": "worktree"})
	if res.StatusCode != 201 {
		t.Fatalf("status = %d (%v)", res.StatusCode, body)
	}
	id, _ := body["id"].(string)
	sess, _ = f.db.GetSession(id)
	if sess == nil || sess.ExecutionMode != "auto" {
		t.Fatalf("row = %+v, want auto", sess)
	}
	if _, err := os.Stat(hosted.WorktreePath(id)); err == nil {
		t.Error("a worktree was created for an auto session — the tier is chosen by the mode, not by the strategy alone")
	}
}

// Client errors are 400s. They used to be 500s (or, for cwd=/etc, a 201), which
// makes an illegal request indistinguishable from a daemon crash — to the client,
// to the panel's empty-state messages, and to whoever reads the logs.
func TestCreateSessionRejectsBadInputWithFourHundred(t *testing.T) {
	f := newCreateFixture(t)
	existing := t.TempDir()

	cases := []struct {
		name     string
		body     map[string]any
		wantBody string // the field the error must name
	}{
		{"empty cwd", map[string]any{"cwd": ""}, "cwd"},
		{"relative cwd", map[string]any{"cwd": "projects/thing"}, "cwd"},
		{"dot-dot cwd", map[string]any{"cwd": existing + "/../etc"}, "cwd"},
		{"missing cwd", map[string]any{"cwd": filepath.Join(existing, "not-there")}, "cwd"},
		{"cwd is a file", map[string]any{"cwd": func() string {
			p := filepath.Join(existing, "f.txt")
			if err := os.WriteFile(p, []byte("x\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			return p
		}()}, "cwd"},
		{"the filesystem root", map[string]any{"cwd": "/"}, "cwd"},
		{"etc", map[string]any{"cwd": "/etc"}, "cwd"},
		{"a system subtree", map[string]any{"cwd": "/usr/lib"}, "cwd"},
		{"proc", map[string]any{"cwd": "/proc"}, "cwd"},
		{"dev", map[string]any{"cwd": "/dev"}, "cwd"},
		{"bogus execution_mode", map[string]any{"cwd": existing, "execution_mode": "banana"}, "execution_mode"},
		{"bogus strategy", map[string]any{"cwd": existing, "execution_mode": "involved", "involved_strategy": "bubblewrap"}, "involved_strategy"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, body := f.create(t, tc.body)
			if res.StatusCode != 400 {
				t.Fatalf("status = %d (%v), want 400", res.StatusCode, body)
			}
			errMsg, _ := body["error"].(string)
			if !strings.Contains(strings.ToLower(errMsg), tc.wantBody) {
				t.Errorf("error = %q, want it to name %q", errMsg, tc.wantBody)
			}
		})
	}
}

// The guard is a sanity check, not an allow-list: the Android app creates sessions
// in ordinary working directories that no admin ever exported, and the fs surface
// is the part that is opt-in. Refusing those would break the product to buy a
// control the token already implies.
func TestCreateSessionStillAcceptsAnOrdinaryDirectory(t *testing.T) {
	f := newCreateFixture(t)
	home := os.Getenv("HOME")
	work := filepath.Join(home, "projects", "plain")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	res, body := f.create(t, map[string]any{"cwd": work})
	if res.StatusCode != 201 {
		t.Fatalf("status = %d (%v), want 201 — an unexported but ordinary working directory must still start a session", res.StatusCode, body)
	}
}

// The id in the create response is how the caller addresses the session for the
// rest of its life: prompt, /messages, /ui, DELETE. Answering 201 with whatever a
// failed read returned (which is what `sess, _ := GetSession(id)` did) handed the
// client a session with no id — the child ran, the pane listed the row, and every
// request the client then made went to "" and was told "not found", with nothing
// pointing at the response as the place it went wrong.
func TestCreateSessionAnswersWithTheRowItNamesItBy(t *testing.T) {
	f := newCreateFixture(t)
	res, body := f.create(t, map[string]any{"cwd": t.TempDir()})
	if res.StatusCode != 201 {
		t.Fatalf("status = %d (%v), want 201", res.StatusCode, body)
	}
	id, _ := body["id"].(string)
	if id == "" {
		t.Fatalf("201 carried no id the caller could use: %v", body)
	}
	sess, err := f.db.GetSession(id)
	if err != nil || sess == nil {
		t.Fatalf("the id in the response does not address a row: %v (%v)", err, body)
	}
	if sess.ID != id {
		t.Errorf("response id %q is not the row's id %q", id, sess.ID)
	}
}
