package integration

// Found by the harness flaking: hosted.Prompt wrote status="running" AFTER
// the RPC response came back, but pi writes event frames and command
// responses on separate paths — so a fast child's agent_settled can land
// first, and the row is then stamped "running" over the "idle" the settled
// handler just wrote. Nothing else ever sets it back: the client's spinner
// never ends. This test drives exactly that ordering (settleFirst) instead of
// hoping to lose the race.

import (
	"fmt"
	"testing"
	"time"
)

func TestFastTurnDoesNotStickTheRowOnRunning(t *testing.T) {
	inst := newInstance(t, options{pi: piConfig{SettleFirst: true}})
	id := inst.createSession(t, inst.cwd, "settle-first")
	inst.waitChildReady(t, id)

	inst.prompt(t, id, "settle before the response lands")

	waitFor(t, "session back to idle after a turn that settled first", 20*time.Second, func() (bool, error) {
		s, err := inst.db.GetSession(id)
		if err != nil {
			return false, err
		}
		if s == nil {
			return false, fmt.Errorf("session row vanished")
		}
		return s.Status == "idle", nil
	})
}
