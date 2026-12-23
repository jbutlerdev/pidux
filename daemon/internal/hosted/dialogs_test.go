package hosted

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
	"github.com/jbutlerdev/pidux/daemon/internal/tail"
)

// A ctx.ui request is broadcast and remembered nowhere, which reads as a fine design
// until the client was not listening: the hub's own delivery policy is "never drop a
// frame; disconnect the slow client so it reconnects and re-hydrates from the daemon's
// records", and a dialog had no record to re-hydrate from. So the agent sat blocked on
// a question no window could show, and the window could not tell — from its side
// nothing had happened. It surfaced as an intermittently failing e2e test, which is the
// same bug with a nicer name.
//
// These are written against readLoop, not against rememberDialog, because the thing
// worth pinning is that the record is taken on the same path the frame is broadcast on
// — a future refactor that broadcasts without storing brings the bug straight back.
func TestPendingDialogsFollowWhatTheChildAskedFor(t *testing.T) {
	dir := t.TempDir()
	d, err := db.Open(filepath.Join(dir, "d.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.UpsertSession(&db.Session{ID: "s1", Mode: "hosted", Cwd: dir, Status: "idle",
		CreatedAt: "2026-12-22T00:00:00Z", LastActiveAt: "2026-12-22T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}

	newManager := func() *Manager {
		return &Manager{
			procs:          map[string]*Proc{},
			pendingDialogs: map[string]map[string]json.RawMessage{},
			db:             d,
			hub:            hub.New(),
			tails:          tail.NewManager(d, hub.New()),
		}
	}
	ask := func(m *Manager, lines ...string) {
		p := &Proc{SessionID: "s1", stdout: strings.NewReader(strings.Join(lines, "\n") + "\n"),
			pending: map[string]chan *Response{}}
		m.readLoop(p) // returns at EOF
	}
	ids := func(m *Manager) []string {
		var out []string
		for _, raw := range m.PendingDialogs("s1") {
			var rec struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(raw, &rec)
			out = append(out, rec.ID)
		}
		return out
	}

	t.Run("both questions survive the frame they were broadcast on", func(t *testing.T) {
		m := newManager()
		ask(m,
			`{"type":"extension_ui_request","id":"dlg-zeta","method":"select","title":"z"}`,
			`{"type":"extension_ui_request","id":"dlg-alpha","method":"confirm","title":"a"}`)
		got := ids(m)
		// Sorted, because the route hands this list straight to a pane and a pane that
		// reorders questions between reads is a pane nobody can screenshot reliably.
		if len(got) != 2 || got[0] != "dlg-alpha" || got[1] != "dlg-zeta" {
			t.Fatalf("pending = %v, want [dlg-alpha dlg-zeta]", got)
		}
	})

	t.Run("a question with no id cannot be answered, so it is not stored", func(t *testing.T) {
		m := newManager()
		ask(m, `{"type":"extension_ui_request","method":"notify","title":"no id"}`)
		if got := m.PendingDialogs("s1"); len(got) != 0 {
			t.Fatalf("stored %v for a dialog no response could name", got)
		}
	})

	t.Run("answering takes the record with it", func(t *testing.T) {
		m := newManager()
		ask(m,
			`{"type":"extension_ui_request","id":"dlg-colour","method":"select","title":"colour"}`,
			`{"type":"extension_ui_request","id":"dlg-path","method":"input","title":"path"}`)
		var toChild []byte
		p := &Proc{SessionID: "s1", stdin: writerFunc(func(b []byte) (int, error) {
			toChild = append(toChild, b...)
			return len(b), nil
		}), pending: map[string]chan *Response{}, alive: true}
		m.procs["s1"] = p

		if err := m.UiResponse("s1", map[string]any{"id": "dlg-colour", "value": "red"}); err != nil {
			t.Fatalf("UiResponse: %v", err)
		}
		if got := ids(m); len(got) != 1 || got[0] != "dlg-path" {
			t.Fatalf("after answering, pending = %v, want [dlg-path]", got)
		}
		if !strings.Contains(string(toChild), `"type":"extension_ui_response"`) ||
			!strings.Contains(string(toChild), "dlg-colour") {
			t.Fatalf("the child got %q; the answer must reach it or the agent waits forever", toChild)
		}
	})

	t.Run("a dead child's questions go with it", func(t *testing.T) {
		m := newManager()
		ask(m, `{"type":"extension_ui_request","id":"dlg-colour","method":"select"}`)
		cmd := exec.Command("/bin/true")
		if err := cmd.Start(); err != nil {
			t.Skip("no /bin/true on this platform")
		}
		p := &Proc{SessionID: "s1", cmd: cmd, stdin: writerFunc(func([]byte) (int, error) { return 0, nil }), pending: map[string]chan *Response{}, alive: true}
		m.procs["s1"] = p
		m.waitExit(p)
		if got := m.PendingDialogs("s1"); len(got) != 0 {
			t.Fatalf("a pane would still offer %v for a child that has exited", got)
		}
	})
}

// writerFunc lets a test watch what the daemon writes to the child's stdin without a
// real process.
type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(p []byte) (int, error) { return w(p) }
func (w writerFunc) Close() error                { return nil }
