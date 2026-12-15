package api

// REST tests for involved mode (docs/protocol-v2.md §4). Real sqlite, real
// HTTP through Handler() (so auth + routing + PathValue are exercised), real
// files on disk — the point of this surface is that nothing reaches the disk
// until a human applies it.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jbutlerdev/pidux/daemon/internal/config"
	"github.com/jbutlerdev/pidux/daemon/internal/cron"
	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"github.com/jbutlerdev/pidux/daemon/internal/hosted"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
	"github.com/jbutlerdev/pidux/daemon/internal/namegen"
	"github.com/jbutlerdev/pidux/daemon/internal/tail"
)

const testToken = "change-test-token"

type changeFixture struct {
	srv   *httptest.Server
	db    *db.DB
	hub   *hub.Hub
	cwd   string
	token string
}

func newChangeFixture(t *testing.T) *changeFixture {
	t.Helper()
	dir := t.TempDir()
	d, err := db.Open(filepath.Join(dir, "pidux.db"))
	if err != nil {
		t.Fatal(err)
	}
	h := hub.New()
	tails := tail.NewManager(d, h)
	hm := hosted.NewManager(d, h, tails, filepath.Join(dir, "pi-sessions"), "/bin/false")
	cfg := &config.Config{Token: testToken, DBPath: filepath.Join(dir, "pidux.db"),
		SessionsDir: filepath.Join(dir, "pi-sessions"), AttachmentsDir: filepath.Join(dir, "att")}
	srv := New(cfg, d, h, tails, hm, namegen.New("", ""), cron.NewStore(d), os.DirFS(dir))
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { ts.Close(); d.Close() })
	cwd := t.TempDir()
	return &changeFixture{srv: ts, db: d, hub: h, cwd: cwd, token: testToken}
}

// session seeds a session row and returns its id.
func (f *changeFixture) session(t *testing.T, mode, strategy string) string {
	t.Helper()
	id := "sess-" + strings.ReplaceAll(t.Name(), "/", "_")
	if err := f.db.UpsertSession(&db.Session{
		ID: id, Mode: "hosted", Cwd: f.cwd, Status: "idle",
		CreatedAt: time.Now().Format(time.RFC3339Nano), LastActiveAt: time.Now().Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatal(err)
	}
	if mode != "" || strategy != "" {
		if err := f.db.SetExecutionMode(id, mode, strategy); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func (f *changeFixture) call(t *testing.T, method, path string, body any) (int, []byte) {
	t.Helper()
	var r *http.Request
	if body == nil {
		r, _ = http.NewRequest(method, f.srv.URL+path, nil)
	} else {
		b, _ := json.Marshal(body)
		r, _ = http.NewRequest(method, f.srv.URL+path, strings.NewReader(string(b)))
	}
	r.Header.Set("authorization", "Bearer "+f.token)
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	out := make([]byte, 0, 256)
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		out = append(out, buf[:n]...)
		if err != nil {
			break
		}
	}
	return resp.StatusCode, out
}

func (f *changeFixture) get(t *testing.T, path string) (int, []byte) {
	t.Helper()
	return f.call(t, "GET", path, nil)
}

func decode(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("json %q: %v", b, err)
	}
	return m
}

func (f *changeFixture) put(t *testing.T, rel, content string) string {
	t.Helper()
	full := filepath.Join(f.cwd, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return full
}

func (f *changeFixture) read(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.cwd, rel))
	if os.IsNotExist(err) {
		return "\x00missing"
	} else if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// ── mode ───────────────────────────────────────────────────────────────────

func TestModeRouteSetsBothColumns(t *testing.T) {
	f := newChangeFixture(t)
	id := f.session(t, "", "")
	code, body := f.call(t, "PUT", "/api/sessions/"+id+"/mode",
		map[string]any{"execution_mode": "involved", "involved_strategy": "worktree"})
	if code != 200 {
		t.Fatalf("code %d: %s", code, body)
	}
	s, _ := f.db.GetSession(id)
	if s.ExecutionMode != "involved" || s.InvolvedStrategy != "worktree" {
		t.Fatalf("columns: %+v", s)
	}
	// the response is the session itself (no envelope, v1 convention)
	m := decode(t, body)
	if m["id"] != id || m["execution_mode"] != "involved" || m["involved_strategy"] != "worktree" {
		t.Fatalf("body: %v", m)
	}
	// one field at a time: an empty field must leave the other alone
	if code, body := f.call(t, "PUT", "/api/sessions/"+id+"/mode",
		map[string]any{"involved_strategy": "virtual"}); code != 200 {
		t.Fatalf("code %d: %s", code, body)
	}
	s, _ = f.db.GetSession(id)
	if s.ExecutionMode != "involved" || s.InvolvedStrategy != "virtual" {
		t.Fatalf("partial update clobbered the pair: %+v", s)
	}
	// nonsense is refused before it reaches the DB
	if code, _ := f.call(t, "PUT", "/api/sessions/"+id+"/mode",
		map[string]any{"execution_mode": "yolo"}); code != 400 {
		t.Errorf("bad execution_mode: code %d", code)
	}
	if code, _ := f.call(t, "PUT", "/api/sessions/"+id+"/mode",
		map[string]any{"involved_strategy": "sandcastle"}); code != 400 {
		t.Errorf("bad involved_strategy: code %d", code)
	}
	// unknown session is 404, not a silent success
	if code, _ := f.call(t, "PUT", "/api/sessions/nope/mode",
		map[string]any{"execution_mode": "auto"}); code != 404 {
		t.Errorf("unknown session: code %d", code)
	}
}

// ── propose / list ─────────────────────────────────────────────────────────

func TestProposeListApplyRejectEndToEnd(t *testing.T) {
	f := newChangeFixture(t)
	id := f.session(t, "involved", "virtual")
	f.put(t, "src/a.ts", "one\ntwo\nthree\n")

	// The whole point of involved mode: the proposal alone must not touch disk.
	code, body := f.call(t, "POST", "/api/sessions/"+id+"/changes/propose", map[string]any{
		"path": "src/a.ts", "op": "edit", "content": "one\nTWO\nthree\nfour\n", "tool_call_id": "tc-1",
	})
	if code != 200 {
		t.Fatalf("propose %d: %s", code, body)
	}
	c := decode(t, body)
	if c["status"] != "pending" || c["path"] != "src/a.ts" || c["tool_call_id"] != "tc-1" {
		t.Fatalf("change: %v", c)
	}
	if c["base_sha256"] == "" || c["base_sha256"] == nil {
		t.Errorf("edit must carry base_sha256")
	}
	if got := f.read(t, "src/a.ts"); got != "one\ntwo\nthree\n" {
		t.Fatalf("propose wrote to disk: %q", got)
	}

	// list
	code, body = f.get(t, "/api/sessions/"+id+"/changes")
	if code != 200 {
		t.Fatalf("list %d: %s", code, body)
	}
	m := decode(t, body)
	list, _ := m["changes"].([]any)
	if len(list) != 1 {
		t.Fatalf("list: %v", m)
	}
	if got := list[0].(map[string]any)["id"]; got != c["id"] {
		t.Fatalf("list id %v != propose id %v", got, c["id"])
	}
	// hunks are the daemon's, present in the wire shape
	hunks, _ := list[0].(map[string]any)["hunks"].([]any)
	if len(hunks) == 0 {
		t.Fatalf("hunks missing: %v", list[0])
	}
	for _, k := range []string{"id", "old_start", "old_lines", "new_start", "new_lines", "lines"} {
		if _, ok := hunks[0].(map[string]any)[k]; !ok {
			t.Errorf("hunk missing %q: %v", k, hunks[0])
		}
	}

	// apply the whole buffer
	code, body = f.call(t, "POST", "/api/sessions/"+id+"/changes/apply",
		map[string]any{"id": c["id"]})
	if code != 200 {
		t.Fatalf("apply %d: %s", code, body)
	}
	if got := f.read(t, "src/a.ts"); got != "one\nTWO\nthree\nfour\n" {
		t.Fatalf("applied bytes: %q", got)
	}
	if got := decode(t, body)["status"]; got != "applied" {
		t.Fatalf("apply response: %v", body)
	}
	// applying twice is refused — the row is already resolved
	if code, body := f.call(t, "POST", "/api/sessions/"+id+"/changes/apply",
		map[string]any{"id": c["id"]}); code != 409 {
		t.Errorf("double apply: code %d %s", code, body)
	}
}

func TestProposeCreateAndDelete(t *testing.T) {
	f := newChangeFixture(t)
	id := f.session(t, "involved", "virtual")

	// create: the file must not exist until apply
	code, body := f.call(t, "POST", "/api/sessions/"+id+"/changes/propose", map[string]any{
		"path": "brand/new.txt", "op": "create", "content": "hello\n",
	})
	if code != 200 {
		t.Fatalf("propose create %d: %s", code, body)
	}
	cr := decode(t, body)
	if cr["base_sha256"] != nil {
		t.Errorf("create must have base_sha256 null: %v", cr["base_sha256"])
	}
	if f.read(t, "brand/new.txt") != "\x00missing" {
		t.Fatal("create hit the disk before apply")
	}
	if code, body := f.call(t, "POST", "/api/sessions/"+id+"/changes/apply", map[string]any{"id": cr["id"]}); code != 200 {
		t.Fatalf("apply create %d: %s", code, body)
	}
	if got := f.read(t, "brand/new.txt"); got != "hello\n" {
		t.Fatalf("created bytes: %q", got)
	}

	// delete: gone only after apply
	f.put(t, "doomed.txt", "a\nb\n")
	code, body = f.call(t, "POST", "/api/sessions/"+id+"/changes/propose", map[string]any{
		"path": "doomed.txt", "op": "delete",
	})
	if code != 200 {
		t.Fatalf("propose delete %d: %s", code, body)
	}
	del := decode(t, body)
	if del["content"] != nil {
		t.Errorf("delete must have content null: %v", del["content"])
	}
	if f.read(t, "doomed.txt") != "a\nb\n" {
		t.Fatal("delete hit the disk before apply")
	}
	if code, body := f.call(t, "POST", "/api/sessions/"+id+"/changes/apply", map[string]any{"id": del["id"]}); code != 200 {
		t.Fatalf("apply delete %d: %s", code, body)
	}
	if f.read(t, "doomed.txt") != "\x00missing" {
		t.Fatalf("delete did not remove the file: %q", f.read(t, "doomed.txt"))
	}
}

// ── apply: subsets, staleness, paths ───────────────────────────────────────

func TestApplySubsetWritesExactBytes(t *testing.T) {
	f := newChangeFixture(t)
	id := f.session(t, "involved", "virtual")
	base := make20Lines()
	f.put(t, "two.txt", strings.Join(base, "\n")+"\n")
	proposed := append([]string{}, base...)
	proposed[1] = "B"
	proposed[17] = "R"
	_, body := f.call(t, "POST", "/api/sessions/"+id+"/changes/propose", map[string]any{
		"path": "two.txt", "op": "edit", "content": strings.Join(proposed, "\n") + "\n",
	})
	c := decode(t, body)
	hunks, _ := c["hunks"].([]any)
	if len(hunks) != 2 {
		t.Fatalf("want 2 hunks: %v", c["hunks"])
	}

	// only hunk #1 → line 18 changes, line 2 must stay "b2"
	if code, body := f.call(t, "POST", "/api/sessions/"+id+"/changes/apply",
		map[string]any{"id": c["id"], "hunks": []int{1}}); code != 200 {
		t.Fatalf("apply subset %d: %s", code, body)
	}
	want := append([]string{}, base...)
	want[17] = "R"
	if got := f.read(t, "two.txt"); got != strings.Join(want, "\n")+"\n" {
		t.Fatalf("subset bytes:\n got %q\nwant %q", got, strings.Join(want, "\n")+"\n")
	}
}

func TestApplyStaleWhenFileMoved(t *testing.T) {
	f := newChangeFixture(t)
	id := f.session(t, "involved", "virtual")
	f.put(t, "racy.txt", "a\nb\nc\n")
	_, body := f.call(t, "POST", "/api/sessions/"+id+"/changes/propose", map[string]any{
		"path": "racy.txt", "op": "edit", "content": "a\nB\nc\n",
	})
	c := decode(t, body)

	// the agent (or another tab) edits underneath the proposal
	f.put(t, "racy.txt", "a\nb\nc\nd\n")

	code, body := f.call(t, "POST", "/api/sessions/"+id+"/changes/apply", map[string]any{"id": c["id"]})
	if code != 409 {
		t.Fatalf("want 409, got %d: %s", code, body)
	}
	m := decode(t, body)
	if m["error"] != "stale" {
		t.Errorf("want {\"error\":\"stale\"}, got %v", m)
	}
	// the file must still be what the other writer wrote, not the proposal
	if got := f.read(t, "racy.txt"); got != "a\nb\nc\nd\n" {
		t.Errorf("stale apply clobbered the file: %q", got)
	}
	// and the row is still pending, so the human can re-review
	code, body = f.get(t, "/api/sessions/"+id+"/changes")
	list := decode(t, must(t, code, body))["changes"].([]any)
	if got := list[0].(map[string]any)["status"]; got != "pending" {
		t.Errorf("stale apply resolved the row: %v", got)
	}
}

// Path rules are re-checked at apply time (the row could have been written
// when the session had a different cwd, or the client is simply hostile).
func TestApplyAndProposeRejectUnsafePaths(t *testing.T) {
	f := newChangeFixture(t)
	id := f.session(t, "involved", "virtual")
	for _, bad := range []string{"../escape.txt", ".env", "sub/../x", "/etc/passwd", "~/x", "a\\b", "id_rsa"} {
		if code, body := f.call(t, "POST", "/api/sessions/"+id+"/changes/propose",
			map[string]any{"path": bad, "op": "create", "content": "x\n"}); code != 400 {
			t.Errorf("propose %q: code %d %s", bad, code, body)
		}
	}
	// forge a row with a hostile path by proposing a good one then rewriting
	// the stored path — apply must still refuse it.
	_, body := f.call(t, "POST", "/api/sessions/"+id+"/changes/propose",
		map[string]any{"path": "ok.txt", "op": "create", "content": "x\n"})
	id2 := decode(t, body)["id"].(string)
	if _, err := f.db.Exec(`UPDATE proposed_changes SET path='../escaped.txt' WHERE id=?`, id2); err != nil {
		t.Fatal(err)
	}
	if code, body := f.call(t, "POST", "/api/sessions/"+id+"/changes/apply", map[string]any{"id": id2}); code != 400 {
		t.Fatalf("apply with a hostile path: code %d %s", code, body)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(f.cwd), "escaped.txt")); err == nil {
		t.Fatal("wrote outside the session cwd")
	}
}

func TestApplyUnknownChangeIs404(t *testing.T) {
	f := newChangeFixture(t)
	id := f.session(t, "involved", "virtual")
	if code, body := f.call(t, "POST", "/api/sessions/"+id+"/changes/apply", map[string]any{"id": "nope"}); code != 404 {
		t.Errorf("apply unknown id: %d %s", code, body)
	}
	if code, body := f.call(t, "POST", "/api/sessions/"+id+"/changes/reject", map[string]any{"id": "nope"}); code != 404 {
		t.Errorf("reject unknown id: %d %s", code, body)
	}
	if code, body := f.call(t, "POST", "/api/sessions/"+id+"/changes/steer", map[string]any{"id": "nope", "comment": "x"}); code != 404 {
		t.Errorf("steer unknown id: %d %s", code, body)
	}
}

// ── reject / steer ─────────────────────────────────────────────────────────

func TestRejectLeavesFileAlone(t *testing.T) {
	f := newChangeFixture(t)
	id := f.session(t, "involved", "virtual")
	f.put(t, "keep.txt", "original\n")
	_, body := f.call(t, "POST", "/api/sessions/"+id+"/changes/propose", map[string]any{
		"path": "keep.txt", "op": "edit", "content": "vandalised\n",
	})
	c := decode(t, body)
	code, body := f.call(t, "POST", "/api/sessions/"+id+"/changes/reject", map[string]any{"id": c["id"]})
	if code != 200 {
		t.Fatalf("reject %d: %s", code, body)
	}
	if decode(t, body)["status"] != "rejected" {
		t.Fatalf("status: %s", body)
	}
	if got := f.read(t, "keep.txt"); got != "original\n" {
		t.Fatalf("reject wrote to disk: %q", got)
	}
}

// Steer applies nothing, marks the row steered, and asks the hosted agent for
// a redo. No child is running here, so the prompt cannot be delivered — the
// route must still succeed rather than wedge the review UI.
func TestSteerMarksSteeredAndChangesNothing(t *testing.T) {
	f := newChangeFixture(t)
	id := f.session(t, "involved", "virtual")
	f.put(t, "steer.txt", "a\nb\n")
	_, body := f.call(t, "POST", "/api/sessions/"+id+"/changes/propose", map[string]any{
		"path": "steer.txt", "op": "edit", "content": "a\nB\n",
	})
	c := decode(t, body)
	code, body := f.call(t, "POST", "/api/sessions/"+id+"/changes/steer",
		map[string]any{"id": c["id"], "hunks": []int{0}, "comment": "use a map here"})
	if code != 200 {
		t.Fatalf("steer %d: %s", code, body)
	}
	if decode(t, body)["ok"] != true {
		t.Fatalf("steer body: %s", body)
	}
	if got := f.read(t, "steer.txt"); got != "a\nb\n" {
		t.Fatalf("steer touched the file: %q", got)
	}
	code, body = f.get(t, "/api/sessions/"+id+"/changes")
	list := decode(t, must(t, code, body))["changes"].([]any)
	if got := list[0].(map[string]any)["status"]; got != "steered" {
		t.Fatalf("status after steer: %v", got)
	}
	// the prompt text is the contract's sentence (asserted verbatim in the
	// changes package); here: no comment must not 400
	if code, body := f.call(t, "POST", "/api/sessions/"+id+"/changes/steer",
		map[string]any{"id": c["id"]}); code != 200 {
		t.Errorf("steer without comment: %d %s", code, body)
	}
}

// ── hub fan-out + auth ─────────────────────────────────────────────────────

// Every transition must broadcast proposed_change so the app and the IDE stay
// in sync without polling.
func TestTransitionsBroadcastProposedChange(t *testing.T) {
	f := newChangeFixture(t)
	id := f.session(t, "involved", "virtual")
	wsURL := "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/ws?token=" + f.token
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	got := make(chan map[string]any, 32)
	go func() {
		for {
			var m map[string]any
			if err := conn.ReadJSON(&m); err != nil {
				return
			}
			got <- m
		}
	}()

	f.put(t, "bc.txt", "a\n")
	want := []string{}
	code, body := f.call(t, "POST", "/api/sessions/"+id+"/changes/propose", map[string]any{
		"path": "bc.txt", "op": "edit", "content": "b\n",
	})
	if code != 200 {
		t.Fatalf("propose: %d %s", code, body)
	}
	cid := decode(t, body)["id"].(string)
	want = append(want, "pending")
	if code, body := f.call(t, "POST", "/api/sessions/"+id+"/changes/reject", map[string]any{"id": cid}); code != 200 {
		t.Fatalf("reject: %d %s", code, body)
	}
	want = append(want, "rejected")

	seen := map[string]bool{}
	deadline := time.After(3 * time.Second)
	for len(seen) < len(want) {
		select {
		case m := <-got:
			if m["type"] != "proposed_change" || m["session_id"] != id {
				continue
			}
			data, _ := m["data"].(map[string]any)
			if data == nil {
				t.Fatalf("event carries no change payload: %v", m)
			}
			if data["id"] != cid {
				t.Fatalf("event is for another change: %v", data)
			}
			seen[data["status"].(string)] = true
		case <-deadline:
			t.Fatalf("timed out; seen %v want %v", seen, want)
		}
	}
}

func TestChangeRoutesRequireAuth(t *testing.T) {
	f := newChangeFixture(t)
	id := f.session(t, "involved", "virtual")
	for _, r := range [][2]string{
		{"GET", "/api/sessions/" + id + "/changes"},
		{"POST", "/api/sessions/" + id + "/changes/propose"},
		{"POST", "/api/sessions/" + id + "/changes/apply"},
		{"POST", "/api/sessions/" + id + "/changes/reject"},
		{"POST", "/api/sessions/" + id + "/changes/steer"},
		{"PUT", "/api/sessions/" + id + "/mode"},
	} {
		req, _ := http.NewRequest(r[0], f.srv.URL+r[1], strings.NewReader("{}"))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 401 {
			t.Errorf("%s %s: want 401, got %d", r[0], r[1], resp.StatusCode)
		}
	}
}

// ── helpers ────────────────────────────────────────────────────────────────

func must(t *testing.T, code int, body []byte) []byte {
	t.Helper()
	if code != 200 {
		t.Fatalf("want 200, got %d: %s", code, body)
	}
	return body
}

func make20Lines() []string {
	out := make([]string, 20)
	for i := range out {
		out[i] = string(rune('a'+i%26)) + itoa(i+1)
	}
	return out
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
