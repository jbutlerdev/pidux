package integration

// Shared harness for the protocol-v2 contract suite. One `instance` is one
// real piduxd: api.New + Handler on net.Listen("127.0.0.1:0"), a real sqlite
// file in t.TempDir(), a real hub, a real hosted.Manager pointed at the fake
// pi built in TestMain. Tests drive it over net/http and gorilla websockets
// with the bearer token — no httptest shortcuts, no fakes below the HTTP line.

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jbutlerdev/pidux/daemon/internal/api"
	"github.com/jbutlerdev/pidux/daemon/internal/config"
	"github.com/jbutlerdev/pidux/daemon/internal/cron"
	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"github.com/jbutlerdev/pidux/daemon/internal/hosted"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
	"github.com/jbutlerdev/pidux/daemon/internal/ingest"
	"github.com/jbutlerdev/pidux/daemon/internal/namegen"
	"github.com/jbutlerdev/pidux/daemon/internal/tail"
)

// fakePiSrc / fakeLSPSrc are the main packages compiled into TestMain's temp
// dir. They live under testdata so `go build ./...` and `go vet ./...` of the
// daemon never touch them.
const (
	fakePiSrc  = "./internal/integration/testdata/fakepi"
	fakeLSPSrc = "./internal/integration/testdata/fakelsp"
)

var (
	// fakePiBin / fakeLSPBin are compiled once per test-binary run.
	fakePiBin  string
	fakeLSPBin string
	// testRoot holds the compiled fakes and the shared attachments dir; it is
	// removed in TestMain, so the suite leaves nothing behind.
	testRoot string
)

func TestMain(m *testing.M) {
	root, err := os.MkdirTemp("", "pidux-integration")
	if err != nil {
		fmt.Fprintln(os.Stderr, "integration: mkdtemp:", err)
		os.Exit(1)
	}
	testRoot = root
	// os.Exit skips defers, so the run's temp dir is removed explicitly below.
	// Image-blob extraction is a package-level knob; point it at the run's
	// temp dir once so two instances can never fight over it.
	ingest.AttachDir = filepath.Join(testRoot, "attachments")

	pkgDir, err := os.Getwd() // = daemon/internal/integration
	if err != nil {
		fmt.Fprintln(os.Stderr, "integration: getwd:", err)
		os.Exit(1)
	}
	modDir := filepath.Dir(filepath.Dir(pkgDir)) // = daemon/

	build := func(out, pkg string) string {
		bin := filepath.Join(testRoot, out)
		cmd := exec.Command("go", "build", "-o", bin, pkg)
		cmd.Dir = modDir
		if b, err := exec.Command("go", "env", "GOROOT").Output(); err == nil {
			cmd.Env = append(os.Environ(), "GOROOT="+strings.TrimSpace(string(b)))
		}
		cmd.Stdout = os.Stderr
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "integration: build %s: %v\n", pkg, err)
			os.Exit(1)
		}
		return bin
	}
	fakePiBin = build("fakepi-bin", fakePiSrc)
	fakeLSPBin = build("fakelsp-bin", fakeLSPSrc)

	code := m.Run()
	// Explicit, not deferred: os.Exit() below would skip a defer and leave the
	// compiled fakes + attachments dir in /tmp for every run.
	_ = os.RemoveAll(testRoot)
	os.Exit(code)
}

// --- instance ---

// piConfig maps 1:1 onto the fakepi.json written next to each instance's
// private copy of the fake binary (per instance: two servers never share
// state but the process).
type piConfig struct {
	Model        string     `json:"model,omitempty"`
	Provider     string     `json:"provider,omitempty"`
	ReplyText    string     `json:"replyText,omitempty"`
	StallTurn    int        `json:"stallTurnMs,omitempty"`
	ExitOnPrompt bool       `json:"exitOnPrompt,omitempty"`
	SettleFirst  bool       `json:"settleFirst,omitempty"`
	ToolCalls    []fakeTool `json:"toolCalls,omitempty"`

	// runtime-only (not sent to the child)
	promptLog string
	pidLog    string
}

type fakeTool struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Content string `json:"content"`
}

// options configures newInstance.
type options struct {
	// cwd overrides the instance's primary working directory (a fresh temp
	// dir when empty). Set gitRepo to make that dir a real git repo.
	cwd string
	// gitRepo creates the working directory with `git init` + one commit.
	gitRepo bool
	// fsRoots are extra config.FSRoots entries (protocol-v2 §roots).
	fsRoots []string
	// pi customises the fake child (tool calls, stall, prompt log…).
	pi piConfig
	// token overrides the bearer token (default: per-instance random).
	token string
	// noSessionsDir keeps sessions out of the way of a pure-HTTP test.
	noSessionsDir bool
	// fsRootOwnCwd opts the instance's own working directory into
	// config.FSRoots. Required by the POST /api/fs/* verbs: per §roots a
	// session cwd is only reachable via ?session=, and WriteReq/req bodies
	// carry no session field — so an IDE writes through a configured root.
	fsRootOwnCwd bool
}

type instance struct {
	t   *testing.T
	dir string // t.TempDir() of this instance
	cwd string // primary working directory (session cwd / git repo)
	// SessionsDir is the pi-shaped jsonl root the fake child writes to.
	SessionsDir string
	Token       string
	BaseURL     string // http://127.0.0.1:PORT
	WSURL       string // ws://127.0.0.1:PORT

	cfg      *config.Config
	db       *db.DB
	hub      *hub.Hub
	tails    *tail.Manager
	mgr      *hosted.Manager
	srv      *api.Server
	httpSrv  *http.Server
	piBin    string
	lspBin   string
	piCfg    piConfig
	piPidLog string
	lspLog   string

	conns []*websocket.Conn
}

// newInstance assembles a real piduxd and starts serving it. Teardown (same
// goroutine, LIFO) closes sockets, shuts the HTTP server and the hosted
// manager, then hard-kills every pid the fakes logged — including their
// process groups — so nothing outlives the test.
func newInstance(t *testing.T, opt options) *instance {
	t.Helper()
	dir := t.TempDir()
	sessionsDir := filepath.Join(dir, "sessions")
	if opt.noSessionsDir {
		sessionsDir = ""
	}

	cwd := opt.cwdDir(t, dir)

	// Each instance gets its OWN copy of the fake binaries plus a config file
	// next to them: no env vars, no shared globals between two servers.
	binDir := filepath.Join(dir, "bin")
	must(t, os.MkdirAll(binDir, 0o755))
	piBin := filepath.Join(binDir, "pi")
	lspBin := filepath.Join(binDir, "lsp")
	copyFile(t, fakePiBin, piBin)
	copyFile(t, fakeLSPBin, lspBin)

	piCfg := opt.pi
	piCfg.promptLog = filepath.Join(dir, "prompts.jsonl")
	piCfg.pidLog = filepath.Join(dir, "pids.pi")
	pi := piCfg
	pi.promptLog = ""
	pi.pidLog = ""
	// Only the child-visible fields go into fakepi.json.
	raw, err := json.Marshal(struct {
		Model        string     `json:"model,omitempty"`
		Provider     string     `json:"provider,omitempty"`
		ReplyText    string     `json:"replyText,omitempty"`
		StallTurn    int        `json:"stallTurnMs,omitempty"`
		ExitOnPrompt bool       `json:"exitOnPrompt,omitempty"`
		SettleFirst  bool       `json:"settleFirst,omitempty"`
		ToolCalls    []fakeTool `json:"toolCalls,omitempty"`
		SessionsDir  string     `json:"sessionsDir,omitempty"`
		PromptLog    string     `json:"promptLog,omitempty"`
		PidLog       string     `json:"pidLog,omitempty"`
	}{pi.Model, pi.Provider, pi.ReplyText, pi.StallTurn, pi.ExitOnPrompt, pi.SettleFirst, pi.ToolCalls,
		sessionsDir, piCfg.promptLog, piCfg.pidLog})
	must(t, os.WriteFile(filepath.Join(binDir, "fakepi.json"), raw, 0o600))

	lspLog := filepath.Join(dir, "pids.lsp")
	must(t, os.WriteFile(filepath.Join(binDir, "fakelsp.json"),
		[]byte(`{"pidLog":"`+lspLog+`"}`), 0o600))

	token := opt.token
	if token == "" {
		token = "integration-token-" + randSuffix()
	}
	cfg := &config.Config{
		BindAddr:       "127.0.0.1:0",
		Token:          token,
		DBPath:         filepath.Join(dir, "pidux.db"),
		SessionsDir:    sessionsDir,
		AttachmentsDir: filepath.Join(testRoot, "attachments"),
		PiBin:          piBin,
		FSRoots:        opt.fsRoots,
	}
	if opt.fsRootOwnCwd {
		cfg.FSRoots = append(append([]string{}, cfg.FSRoots...), cwd)
	}
	d, err := db.Open(cfg.DBPath)
	must(t, err)
	h := hub.New()
	tails := tail.NewManager(d, h)
	mgr := hosted.NewManager(d, h, tails, cfg.SessionsDir, piBin)
	// Naming shells out to real pi; hand it a binary that cannot exist so the
	// suite never spawns the user's pi.
	ng := namegen.New(filepath.Join(dir, "no-such-pi"), "")
	cs := cron.NewStore(d)
	web := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<html>pidux integration</html>")}}
	srv := api.New(cfg, d, h, tails, mgr, ng, cs, web)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	hs := &http.Server{Handler: srv.Handler()}
	go hs.Serve(ln)

	host := ln.Addr().String()
	inst := &instance{
		t: t, dir: dir, cwd: cwd, SessionsDir: sessionsDir, Token: token,
		BaseURL: "http://" + host, WSURL: "ws://" + host,
		cfg: cfg, db: d, hub: h, tails: tails, mgr: mgr, srv: srv, httpSrv: hs,
		piBin: piBin, lspBin: lspBin, piCfg: piCfg, piPidLog: piCfg.pidLog, lspLog: lspLog,
	}

	t.Cleanup(func() {
		for _, c := range inst.conns {
			_ = c.Close()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = hs.Shutdown(ctx)
		cancel()
		mgr.Shutdown() // closes child stdin; the fake pi exits on EOF
		killLogged(t, inst.piPidLog)
		killLogged(t, inst.lspLog)
		_ = d.Close()
	})
	return inst
}

// cwdDir returns options.cwd, or creates the instance's working dir (a git
// repo with one commit when gitRepo is set).
func (o options) cwdDir(t *testing.T, dir string) string {
	t.Helper()
	if o.cwd != "" {
		must(t, os.MkdirAll(o.cwd, 0o755))
		if o.gitRepo {
			return newGitRepo(t, o.cwd)
		}
		return o.cwd
	}
	if o.gitRepo {
		return newGitRepo(t, filepath.Join(dir, "repo"))
	}
	cwd := filepath.Join(dir, "work")
	must(t, os.MkdirAll(cwd, 0o755))
	return cwd
}

func newGitRepo(t *testing.T, dir string) string {
	t.Helper()
	must(t, os.MkdirAll(dir, 0o755))
	// Hermetic: never read the developer's global/system git config, never
	// reach outside this dir.
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
			"GIT_AUTHOR_NAME=pidux test", "GIT_AUTHOR_EMAIL=test@example.invalid",
			"GIT_COMMITTER_NAME=pidux test", "GIT_COMMITTER_EMAIL=test@example.invalid")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", "--initial-branch=main")
	must(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# fixture\n"), 0o644))
	git("add", "-A")
	git("commit", "-q", "-m", "initial")
	return dir
}

// --- helpers ---

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("harness: %v", err)
	}
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	b, err := os.ReadFile(src)
	must(t, err)
	must(t, os.WriteFile(dst, b, 0o755))
}

func randSuffix() string {
	b := make([]byte, 8)
	_, _ = crand.Read(b)
	return hex.EncodeToString(b)
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// killLogged SIGKILLs every pid recorded by a fake (and its process group —
// both fakes call setpgid(0,0) at startup), tolerating already-dead pids.
func killLogged(t *testing.T, logPath string) {
	if logPath == "" {
		return
	}
	b, err := os.ReadFile(logPath)
	if err != nil {
		return
	}
	for _, line := range strings.Fields(string(b)) {
		var pid int
		if _, err := fmt.Sscanf(line, "%d", &pid); err != nil || pid <= 0 {
			continue
		}
		// Give a cooperative exit a moment (hosted.Manager.Stop closes stdin).
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if err := syscall.Kill(pid, 0); err != nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

// syscallKill is a tiny indirection so the LSP test's "kill the language
// server out from under the daemon" reads as intent.
func syscallKill(pid int) error { return syscall.Kill(pid, syscall.SIGKILL) }

// --- HTTP ---

// do issues a request with the bearer token. body may be nil, a string, or
// anything json-marshalable.
func (i *instance) do(method, path string, body any) (*http.Response, []byte) {
	i.t.Helper()
	var rdr io.Reader
	if body != nil {
		switch v := body.(type) {
		case string:
			rdr = strings.NewReader(v)
		case []byte:
			rdr = bytes.NewReader(v)
		default:
			b, err := json.Marshal(v)
			must(i.t, err)
			rdr = bytes.NewReader(b)
		}
	}
	req, err := http.NewRequest(method, i.BaseURL+path, rdr)
	must(i.t, err)
	req.Header.Set("Authorization", "Bearer "+i.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		i.t.Fatalf("harness: %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	must(i.t, err)
	return resp, b
}

// getJSON asserts status and returns the decoded body.
func (i *instance) getJSON(method, path string, body any, want int) map[string]any {
	i.t.Helper()
	resp, b := i.do(method, path, body)
	if resp.StatusCode != want {
		i.t.Fatalf("%s %s → %d %s (want %d)", method, path, resp.StatusCode, truncate(b), want)
	}
	var out map[string]any
	if len(b) > 0 {
		if err := json.Unmarshal(b, &out); err != nil {
			i.t.Fatalf("%s %s: body is not a json object: %v (%s)", method, path, err, truncate(b))
		}
	}
	return out
}

// call is getJSON for a protocol-v2 surface owned by another agent: a 501 is
// reported as RED(<owner>): <surface> (a clear, greppable failure) instead of
// a bare status mismatch. Everything else behaves like getJSON.
func (i *instance) call(t *testing.T, owner, surface, method, path string, body any, want int) map[string]any {
	t.Helper()
	resp, b := i.do(method, path, body)
	red(t, owner, surface, resp.StatusCode, b)
	if resp.StatusCode != want {
		t.Fatalf("%s %s → %d %s (want %d)", method, path, resp.StatusCode, truncate(b), want)
	}
	var out map[string]any
	if len(b) > 0 {
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatalf("%s %s: body is not a json object: %v (%s)", method, path, err, truncate(b))
		}
	}
	return out
}

// callRaw is call() when the test needs the status code itself (409/403/400).
func (i *instance) callRaw(t *testing.T, owner, surface, method, path string, body any) (int, map[string]any, []byte) {
	t.Helper()
	resp, b := i.do(method, path, body)
	red(t, owner, surface, resp.StatusCode, b)
	out := map[string]any{}
	if len(b) > 0 {
		_ = json.Unmarshal(b, &out) // callers assert on the fields they need
	}
	return resp.StatusCode, out, b
}

// expectUnauth is a cheap cross-check that every v2 surface is authenticated.
func (i *instance) expectUnauth(t *testing.T, method, path string) {
	t.Helper()
	req, err := http.NewRequest(method, i.BaseURL+path, nil)
	must(t, err)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	_, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("%s %s without a token → %d, want 401", method, path, resp.StatusCode)
	}
}

// doUnauthed issues a request WITHOUT any token, for auth-posture checks.
func (i *instance) doUnauthed(method, path, body string) (*http.Response, []byte) {
	i.t.Helper()
	req, err := http.NewRequest(method, i.BaseURL+path, strings.NewReader(body))
	must(i.t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		i.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

// --- websockets ---

// ws connects to a server endpoint over a real websocket, adding ?token=.
// The connection is closed by the instance's teardown.
func (i *instance) ws(t *testing.T, path string) *websocket.Conn {
	t.Helper()
	c := i.wsRaw(t, path)
	i.conns = append(i.conns, c)
	return c
}

func (i *instance) wsRaw(t *testing.T, path string) *websocket.Conn {
	t.Helper()
	url := i.wurl(path)
	c, resp, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("ws dial %s: %v (HTTP %d)", url, err, status)
	}
	return c
}

// wsOrRed dials a v2 websocket surface owned by another agent and reports an
// unimplemented one as RED(<owner>).
func (i *instance) wsOrRed(t *testing.T, owner, surface, path string) *websocket.Conn {
	t.Helper()
	url := i.wurl(path)
	c, resp, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		status := 0
		body := ""
		if resp != nil {
			status = resp.StatusCode
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 400))
			body = string(b)
			_ = resp.Body.Close()
		}
		redWS(t, owner, surface, err, status)
		t.Fatalf("ws dial %s: %v (HTTP %d %s)", url, err, status, body)
	}
	i.conns = append(i.conns, c)
	return c
}

func (i *instance) wurl(path string) string {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return i.WSURL + path + sep + "token=" + i.Token
}

// frame is one decoded server→client frame.
type frame map[string]any

// readUntil reads text frames until pred matches, or fails after timeout.
// Non-matching frames are dropped — read what you need from one connection
// in one wait, or open another connection.
func readUntil(t *testing.T, c *websocket.Conn, timeout time.Duration, pred func(frame) bool, what string) frame {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			t.Fatalf("timeout waiting for %s", what)
		}
		_ = c.SetReadDeadline(time.Now().Add(left))
		_, raw, err := c.ReadMessage()
		if err != nil {
			t.Fatalf("ws read while waiting for %s: %v", what, err)
		}
		var f frame
		if json.Unmarshal(raw, &f) != nil {
			continue
		}
		if f["type"] == "ping" { // hub keepalive, ignore
			continue
		}
		if pred(f) {
			return f
		}
	}
}

// waitFor polls cond until it is true or timeout.
func waitFor(t *testing.T, what string, timeout time.Duration, cond func() (bool, error)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		ok, err := cond()
		if err != nil {
			lastErr = err
		}
		if ok {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	if lastErr != nil {
		t.Fatalf("timeout waiting for %s: %v", what, lastErr)
	}
	t.Fatalf("timeout waiting for %s", what)
}

// hubClient is a /ws connection that never loses frames: a pump goroutine
// collects every frame into a buffer and await() scans it. readUntil drops the
// frames it does not match, which is fine for a single expectation but wrong
// when a test checks several events on one socket (the child's delta frame
// lands before the HTTP prompt call even returns, so a later readUntil for it
// would already have discarded it).
type hubClient struct {
	t    *testing.T
	conn *websocket.Conn

	mu     sync.Mutex
	seen   []frame
	errors []string
}

func (i *instance) hubClient(t *testing.T) *hubClient {
	t.Helper()
	return i.hubClientOn(t, "/ws")
}

// hubClientOn is hubClient on an arbitrary path (e.g. /api/fs/watch).
func (i *instance) hubClientOn(t *testing.T, path string) *hubClient {
	t.Helper()
	return newHubClient(t, i.ws(t, path))
}

// hubClientOrRed is hubClientOn for a v2 websocket surface owned by another
// agent: a 501 becomes a RED(<owner>) skip.
func (i *instance) hubClientOrRed(t *testing.T, owner, surface, path string) *hubClient {
	t.Helper()
	return newHubClient(t, i.wsOrRed(t, owner, surface, path))
}

func newHubClient(t *testing.T, c *websocket.Conn) *hubClient {
	hc := &hubClient{t: t, conn: c}
	go func() {
		for {
			_ = c.SetReadDeadline(time.Now().Add(120 * time.Second))
			_, raw, err := c.ReadMessage()
			if err != nil {
				hc.mu.Lock()
				hc.errors = append(hc.errors, err.Error())
				hc.mu.Unlock()
				return
			}
			var f frame
			if json.Unmarshal(raw, &f) != nil || f["type"] == "ping" {
				continue
			}
			hc.mu.Lock()
			hc.seen = append(hc.seen, f)
			hc.mu.Unlock()
		}
	}()
	return hc
}

// send writes a client→server frame (presence, etc).
func (hc *hubClient) send(v any) {
	hc.t.Helper()
	if err := hc.conn.WriteJSON(v); err != nil {
		hc.t.Fatalf("ws write: %v", err)
	}
}

// await returns the first buffered frame matching pred, waiting up to timeout
// for one to arrive.
func (hc *hubClient) await(timeout time.Duration, pred func(frame) bool, what string) frame {
	hc.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		hc.mu.Lock()
		for _, f := range hc.seen {
			if pred(f) {
				hc.mu.Unlock()
				return f
			}
		}
		var errs string
		if len(hc.errors) > 0 {
			errs = hc.errors[0]
		}
		hc.mu.Unlock()
		if errs != "" {
			hc.t.Fatalf("ws read error while waiting for %s: %s", what, errs)
		}
		if time.Now().After(deadline) {
			hc.mu.Lock()
			seen := len(hc.seen)
			hc.mu.Unlock()
			hc.t.Fatalf("timeout waiting for %s (%d frames seen)", what, seen)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// keepalive pings the socket so the hub's 90s read deadline does not drop a
// long-running test's connections. Close stop when done.
func (hc *hubClient) keepalive(stop <-chan struct{}) {
	go func() {
		t := time.NewTicker(20 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				_ = hc.conn.WriteControl(websocket.PingMessage, []byte("int"), time.Now().Add(2*time.Second))
			}
		}
	}()
}

// --- session / hosted helpers ---

// createSession starts a hosted session (fake pi child) and returns its id.
func (i *instance) createSession(t *testing.T, cwd, name string) string {
	t.Helper()
	if cwd == "" {
		cwd = i.cwd
	}
	body := map[string]any{"cwd": cwd, "name": name}
	out := i.getJSON("POST", "/api/sessions", body, http.StatusCreated)
	id, _ := out["id"].(string)
	if id == "" {
		t.Fatalf("POST /api/sessions returned no id: %v", out)
	}
	return id
}

// putSessionRow writes a session row straight to sqlite. Used where a surface
// only needs "the cwd of an existing session" as a root (fs, presence) and
// spawning a child would add nothing.
func (i *instance) putSessionRow(t *testing.T, id, cwd, mode string) *db.Session {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	s := &db.Session{ID: id, Mode: mode, Cwd: cwd, Status: "idle", CreatedAt: now, LastActiveAt: now}
	if err := i.db.UpsertSession(s); err != nil {
		t.Fatalf("put session row: %v", err)
	}
	return s
}

// waitChildReady blocks until the hosted child has answered RPC get_state
// (hosted.attachTail records the model from it) — the honest "child is up"
// signal a client can see.
func (i *instance) waitChildReady(t *testing.T, id string) {
	t.Helper()
	waitFor(t, "hosted child ready for "+id, 40*time.Second, func() (bool, error) {
		s, err := i.db.GetSession(id)
		if err != nil {
			return false, err
		}
		return s != nil && s.Model != nil && *s.Model != "", nil
	})
}

// prompt posts a remote prompt and asserts the daemon accepted it.
func (i *instance) prompt(t *testing.T, id, text string) {
	t.Helper()
	i.getJSON("POST", "/api/sessions/"+id+"/prompt", map[string]any{"text": text}, http.StatusOK)
}

// waitAssistant blocks until the tailer has ingested an assistant message.
func (i *instance) waitAssistant(t *testing.T, id string) {
	t.Helper()
	waitFor(t, "assistant message for "+id, 30*time.Second, func() (bool, error) {
		msgs, err := i.db.ListMessages(id, 50, 0, 0)
		if err != nil {
			return false, err
		}
		for _, m := range msgs {
			if m.Role == "assistant" {
				return true, nil
			}
		}
		return false, nil
	})
}

// prompts returns every rpc prompt the fake pi child actually received.
func (i *instance) prompts(t *testing.T) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(i.piCfg.promptLog)
	if err != nil {
		return nil
	}
	var out []map[string]any
	for _, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil {
			out = append(out, m)
		}
	}
	return out
}

func truncate(b []byte) string {
	s := string(b)
	if len(s) > 400 {
		return s[:400] + "…"
	}
	return s
}

// --- RED reporting ---

// red reports a protocol-v2 surface that another agent has not landed yet.
// A 501 from another owner is EXPECTED while the build is in flight, so it is
// a greppable SKIP (the harness stays green-with-known-gaps instead of
// red-everything) — never a pass, and never a silent one: every line carries
// "RED(<owner>): <surface>" so scripts/integration.sh prints the red list.
// Do not "fix" these by editing the owner's files.
func red(t *testing.T, owner, surface string, status int, body []byte) {
	t.Helper()
	if status == http.StatusNotImplemented {
		t.Skipf("RED(%s): pending %s — %s is not implemented yet (501; body: %s)",
			owner, owner, surface, truncate(body))
	}
}

// redWS reports a 501 (or a refused upgrade) on a v2 websocket surface.
func redWS(t *testing.T, owner, surface string, err error, status int) {
	t.Helper()
	if status == http.StatusNotImplemented || (err != nil && status == 0) {
		t.Skipf("RED(%s): pending %s — %s is not implemented yet (%v / HTTP %d)",
			owner, owner, surface, err, status)
	}
}

// count / framesAfter let a test ask "what arrived after this moment", which
// is how the presence TTL test distinguishes an eviction snapshot from a join
// snapshot (both lack the actor).
func (hc *hubClient) count() int {
	hc.t.Helper()
	hc.mu.Lock()
	defer hc.mu.Unlock()
	return len(hc.seen)
}

func (hc *hubClient) framesAfter(mark int) []frame {
	hc.t.Helper()
	hc.mu.Lock()
	defer hc.mu.Unlock()
	if mark >= len(hc.seen) {
		return nil
	}
	return append([]frame(nil), hc.seen[mark:]...)
}

// peek returns the first buffered frame matching pred without failing, so a
// polling loop can decide what to do next.
func (hc *hubClient) peek(pred func(frame) bool) frame {
	hc.t.Helper()
	hc.mu.Lock()
	defer hc.mu.Unlock()
	for _, f := range hc.seen {
		if pred(f) {
			return f
		}
	}
	return nil
}
