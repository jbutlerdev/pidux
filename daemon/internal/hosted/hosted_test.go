package hosted

import (
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
)

// A hosted child that dies while a command is in flight used to nil-panic
// the HTTP handler: waitExit CLOSES pending response chans, and the closed
// chan read yielded a nil *Response that Command dereferenced.
func TestCommandSurvivesDeathMidFlight(t *testing.T) {
	pr, pw := io.Pipe()
	go io.Copy(io.Discard, pr) // keep writes unblocked; never respond

	p := &Proc{
		SessionID: "s1",
		stdin:     pw,
		pending:   map[string]chan *Response{},
		alive:     true,
	}
	m := &Manager{procs: map[string]*Proc{"s1": p}}

	// Simulate waitExit landing after Command registers its pending chan.
	go func() {
		time.Sleep(50 * time.Millisecond)
		p.mu.Lock()
		p.alive = false
		for _, ch := range p.pending {
			close(ch)
		}
		p.pending = map[string]chan *Response{}
		p.mu.Unlock()
	}()

	done := make(chan error, 1)
	go func() {
		_, err := m.Command("s1", map[string]any{"type": "prompt"}, 2*time.Second)
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected an error, got nil response")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Command did not return")
	}
}

// The stamp-"running"-before-the-command fix (96b26ff) closed the success path
// and left the error path wide open: a Command that fails — dead child, 30s
// timeout — returned with the row pinned on "running", and nothing ever set it
// back. That is the same permanent spinner, now reachable through the branch
// that actually breaks in production.
func TestPromptErrorDoesNotStickTheRowOnRunning(t *testing.T) {
	dir := t.TempDir()
	d, err := db.Open(filepath.Join(dir, "d.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.UpsertSession(&db.Session{ID: "s1", Mode: "hosted", Cwd: dir,
		Status: "idle", CreatedAt: "2026-12-15T00:00:00Z", LastActiveAt: "2026-12-15T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	m := &Manager{procs: map[string]*Proc{"s1": nil}, db: d, hub: hub.New()}

	pr, pw := io.Pipe()
	pr.Close() // the child's stdin reader is gone: every write fails at once
	m.procs["s1"] = &Proc{SessionID: "s1", stdin: pw, pending: map[string]chan *Response{}, alive: true}

	if _, err := m.Prompt("s1", "hello", ""); err == nil {
		t.Fatal("the dead child should have failed the prompt")
	}
	s, err := d.GetSession("s1")
	if err != nil {
		t.Fatal(err)
	}
	if s.Status == "running" {
		t.Fatalf("a prompt that never reached pi left the session spinning on %q forever", s.Status)
	}
}

// A prompt that is never accepted because the child was slow to wake is a lost
// message, not a slow turn: the row goes back to idle and nothing retries it. The
// number used to be a bare 30s inline. Pin the intent so nobody tightens it back
// while chasing a hang.
func TestPromptIsGivenMinutesToBeAccepted(t *testing.T) {
	if PromptCommandTimeout < time.Minute {
		t.Errorf("PromptCommandTimeout = %v, want at least a minute — a child that has to load a model before it reaches its read loop is not dead", PromptCommandTimeout)
	}
}
