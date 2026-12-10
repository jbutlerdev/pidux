package hosted

import (
	"io"
	"testing"
	"time"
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
