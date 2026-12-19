package integration

import (
	"strings"
	"testing"
	"time"

	"github.com/jbutlerdev/pidux/daemon/internal/hub"
)

// A subscriber that cannot keep up must not be allowed to keep a half-seen world.
//
// Broadcast used to answer "queue full" by dropping the frame and moving on. For a
// presence cursor that is a defensible policy; for the frames a human is waiting on
// it is not: a `session_ui` question dropped for a busy laptop leaves an agent
// blocked on a question no window can show, and the window looks perfectly healthy,
// because from its side nothing ever happened. Same for a transcript row — the pane
// quietly stops matching the daemon and there is no signal anywhere that it did.
//
// So the loss has to be loud. A client whose queue is full is disconnected, its own
// side reconnects, and re-hydration rebuilds it from the daemon's records — which
// are the only complete picture in the system anyway. This test is the difference
// between those two policies, and it fails against the dropping one.
func TestSlowHubClientIsEvictedNotIgnored(t *testing.T) {
	inst := newInstance(t, options{gitRepo: true})
	conn := inst.ws(t, "/ws")
	t.Cleanup(func() { conn.Close() })
	waitFor(t, "1 hub client", 5*time.Second, func() (bool, error) {
		return inst.hub.ClientCount() == 1, nil
	})

	// Nobody reads this socket. The daemon's write pump blocks in the kernel
	// buffer, the queue behind it fills, and every further broadcast forces the
	// hub to decide what a client that is not coming back is worth.
	// ~20 MB: loopback TCP buffers megabytes on each side, so "a few hundred frames
	// nobody read" is not yet a stalled client. The point at which the write pump
	// blocks is the point at which the queue behind it starts filling, and that is
	// the decision this test is about.
	for i := 0; i < 2048; i++ {
		inst.hub.Broadcast(hub.NewEvent("noise", "s1", map[string]any{"i": i, "pad": strings.Repeat("x", 8192)}))
	}

	waitFor(t, "the stalled client was evicted", 10*time.Second, func() (bool, error) {
		return inst.hub.ClientCount() == 0, nil
	})

	// And it is gone from the client's side too. It may still be holding frames the
	// daemon queued before it stalled — that data is already in the socket — but a
	// read loop on this connection has to END, because ending is what the client's
	// reconnect ladder waits for. A hub that unregistered the client while leaving
	// the socket open would pass the check above and still strand the window.
	deadline := time.Now().Add(15 * time.Second)
	for {
		_ = conn.SetReadDeadline(deadline)
		if _, _, err := conn.ReadMessage(); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the stalled socket is still readable after 15s — the client has no reason to reconnect and re-hydrate")
		}
	}
}
