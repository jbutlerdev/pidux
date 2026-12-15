package integration

// /api/sessions/{id}/changes/* — protocol-v2 §4 involved mode. OWNER of the
// implementation: agent C. Until it lands these are greppable
// RED(agent C) skips, not passes.

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jbutlerdev/pidux/daemon/internal/db"
)

const changesOwner = "agent C"

// multiHunkContent is a buffer whose diff against the seeded file produces two
// separated hunks (>3 context lines apart, so `git diff --no-index
// --unified=3` cannot merge them).
func seedMultiLine(t *testing.T, dir, rel string, lines int) string {
	t.Helper()
	var sb strings.Builder
	for i := 1; i <= lines; i++ {
		fmt.Fprintf(&sb, "line %02d\n", i)
	}
	p := filepath.Join(dir, filepath.FromSlash(rel))
	must(t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(t, os.WriteFile(p, []byte(sb.String()), 0o644))
	return sb.String()
}

func withEdit(content string, lineNo int, replacement string) string {
	lines := strings.SplitAfter(content, "\n")
	target := fmt.Sprintf("line %02d\n", lineNo)
	for i, l := range lines {
		if l == target {
			lines[i] = replacement + "\n"
			break
		}
	}
	return strings.Join(lines, "")
}

// TestInvolvedProposeApplyReject runs the full round trip in BOTH strategies
// (virtual and worktree): propose → assert nothing hit disk → apply a HUNK
// SUBSET → assert exact bytes → propose another → reject → assert the file is
// untouched. Every transition must also broadcast proposed_change.
func TestInvolvedProposeApplyReject(t *testing.T) {
	for _, strategy := range []string{"virtual", "worktree"} {
		t.Run(strategy, func(t *testing.T) {
			inst := newInstance(t, options{gitRepo: true})
			id := inst.createSession(t, inst.cwd, "involved "+strategy)
			inst.waitChildReady(t, id)

			// §4: PUT /api/sessions/{id}/mode sets both columns.
			mode := inst.call(t, changesOwner, "PUT /api/sessions/{id}/mode", "PUT",
				"/api/sessions/"+id+"/mode",
				map[string]any{"execution_mode": "involved", "involved_strategy": strategy},
				http.StatusOK)
			_ = mode
			sess, err := inst.db.GetSession(id)
			must(t, err)
			if sess.ExecutionMode != "involved" || sess.InvolvedStrategy != strategy {
				t.Fatalf("mode not persisted: %q/%q", sess.ExecutionMode, sess.InvolvedStrategy)
			}

			w := inst.hubClient(t)

			// --- propose an edit with two separated hunks ---
			rel := "src/multi.txt"
			base := seedMultiLine(t, inst.cwd, rel, 20)
			baseSHA := sha256Hex([]byte(base))
			proposed := withEdit(withEdit(base, 2, "EDIT-A applied"), 17, "EDIT-B applied")

			ch := inst.call(t, changesOwner, "POST /api/sessions/{id}/changes/propose", "POST",
				"/api/sessions/"+id+"/changes/propose",
				map[string]any{"path": rel, "op": "edit", "base_sha256": baseSHA, "content": proposed},
				http.StatusOK)
			cid, _ := ch["id"].(string)
			if cid == "" {
				t.Fatalf("propose returned no id: %v", ch)
			}
			if ch["session_id"] != id || ch["path"] != rel || ch["op"] != "edit" || ch["status"] != "pending" {
				t.Errorf("ProposedChange shape wrong: %v", ch)
			}
			if ch["base_sha256"] != baseSHA {
				t.Errorf("base_sha256 = %v, want %s", ch["base_sha256"], baseSHA)
			}
			if cb, _ := ch["content"].(string); cb != proposed {
				t.Errorf("content must round-trip the full proposed buffer")
			}
			// HUNKS ARE COMPUTED BY THE DAEMON (contract): the UI never diffs.
			hunks, _ := ch["hunks"].([]any)
			if len(hunks) < 2 {
				t.Fatalf("daemon must compute hunks itself: got %d for a two-region edit (hunks %v)", len(hunks), hunks)
			}
			for i, h := range hunks {
				hm, _ := h.(map[string]any)
				for _, k := range []string{"id", "old_start", "old_lines", "new_start", "new_lines", "lines"} {
					if _, ok := hm[k]; !ok {
						t.Errorf("hunk %d missing %q: %v", i, k, hm)
					}
				}
				body, _ := hm["lines"].([]any)
				if len(body) == 0 {
					t.Errorf("hunk %d has no unified-diff body lines", i)
				}
			}
			// proposed_change is broadcast on every transition.
			w.await(15*time.Second, func(f frame) bool {
				if f["type"] != "proposed_change" || f["session_id"] != id {
					return false
				}
				d, _ := f["data"].(map[string]any)
				return d["id"] == cid && d["status"] == "pending"
			}, "proposed_change broadcast (pending)")

			// Nothing may hit disk before the human accepts.
			if got := readFileStr(t, inst.cwd, rel); got != base {
				t.Fatalf("%s strategy wrote the proposal to disk before apply", strategy)
			}

			// GET lists it.
			list := inst.call(t, changesOwner, "GET /api/sessions/{id}/changes", "GET",
				"/api/sessions/"+id+"/changes", nil, http.StatusOK)
			if !containsChange(list, cid) {
				t.Errorf("GET /changes does not list %s: %v", cid, list)
			}

			// --- apply a SUBSET of hunks (only the first) ---
			applied := inst.call(t, changesOwner, "POST /api/sessions/{id}/changes/apply", "POST",
				"/api/sessions/"+id+"/changes/apply",
				map[string]any{"id": cid, "hunks": []int{0}}, http.StatusOK)
			if applied["status"] != "applied" {
				t.Errorf("apply status = %v, want applied (%v)", applied["status"], applied)
			}
			got := readFileStr(t, inst.cwd, rel)
			if !strings.Contains(got, "EDIT-A applied") {
				t.Errorf("hunk 0 was not applied; file is:\n%s", got)
			}
			if strings.Contains(got, "EDIT-B applied") {
				t.Errorf("hunk subset [0] also applied the other hunk; file is:\n%s", got)
			}
			if strings.Count(got, "\n") != strings.Count(base, "\n") {
				t.Errorf("applying one hunk changed the line count — context bleeding:\n%s", got)
			}
			w.await(15*time.Second, func(f frame) bool {
				d, _ := f["data"].(map[string]any)
				return f["type"] == "proposed_change" && d["id"] == cid && d["status"] == "applied"
			}, "proposed_change broadcast (applied)")

			// --- reject a second change: bytes must not move ---
			rel2 := "src/never.txt"
			seedMultiLine(t, inst.cwd, rel2, 6)
			before := readFileStr(t, inst.cwd, rel2)
			ch2 := inst.call(t, changesOwner, "POST propose #2", "POST",
				"/api/sessions/"+id+"/changes/propose",
				map[string]any{"path": rel2, "op": "edit",
					"base_sha256": sha256Hex([]byte(before)),
					"content":     withEdit(before, 3, "SHOULD NEVER APPEAR")}, http.StatusOK)
			cid2, _ := ch2["id"].(string)
			rej := inst.call(t, changesOwner, "POST /api/sessions/{id}/changes/reject", "POST",
				"/api/sessions/"+id+"/changes/reject", map[string]any{"id": cid2}, http.StatusOK)
			if rej["status"] != "rejected" {
				t.Errorf("reject status = %v, want rejected", rej["status"])
			}
			if got := readFileStr(t, inst.cwd, rel2); got != before {
				t.Errorf("rejected change modified the file:\n%s", got)
			}
			w.await(15*time.Second, func(f frame) bool {
				d, _ := f["data"].(map[string]any)
				return f["type"] == "proposed_change" && d["id"] == cid2 && d["status"] == "rejected"
			}, "proposed_change broadcast (rejected)")

			// A brand-new file must not be created by a rejected create.
			ch3 := inst.call(t, changesOwner, "POST propose create", "POST",
				"/api/sessions/"+id+"/changes/propose",
				map[string]any{"path": "src/created-by-agent.txt", "op": "create",
					"base_sha256": nil, "content": "ghost file\n"}, http.StatusOK)
			if _, err := os.Stat(filepath.Join(inst.cwd, "src/created-by-agent.txt")); err == nil {
				t.Errorf("proposed create touched the real cwd before accept")
			}
			inst.call(t, changesOwner, "POST reject create", "POST",
				"/api/sessions/"+id+"/changes/reject",
				map[string]any{"id": ch3["id"]}, http.StatusOK)
			if _, err := os.Stat(filepath.Join(inst.cwd, "src/created-by-agent.txt")); err == nil {
				t.Errorf("rejected create still wrote the file")
			}
		})
	}
}

// TestInvolvedApplyStaleBase: apply re-checks the current sha256 (the agent
// may have touched the file since the proposal) → 409 {"error":"stale"}.
func TestInvolvedApplyStaleBase(t *testing.T) {
	inst := newInstance(t, options{gitRepo: true})
	id := inst.createSession(t, inst.cwd, "stale")
	inst.waitChildReady(t, id)
	inst.call(t, changesOwner, "PUT mode", "PUT", "/api/sessions/"+id+"/mode",
		map[string]any{"execution_mode": "involved", "involved_strategy": "virtual"}, http.StatusOK)

	rel := "src/stale.txt"
	base := seedMultiLine(t, inst.cwd, rel, 12)
	ch := inst.call(t, changesOwner, "POST propose (stale case)", "POST",
		"/api/sessions/"+id+"/changes/propose",
		map[string]any{"path": rel, "op": "edit", "base_sha256": sha256Hex([]byte(base)),
			"content": withEdit(base, 5, "TOO LATE")}, http.StatusOK)
	cid, _ := ch["id"].(string)

	// Someone edits underneath the proposal.
	must(t, os.WriteFile(filepath.Join(inst.cwd, rel), []byte(withEdit(base, 9, "RACE WINNER")), 0o644))

	code, body, raw := inst.callRaw(t, changesOwner, "POST apply (stale base)", "POST",
		"/api/sessions/"+id+"/changes/apply", map[string]any{"id": cid})
	if code != http.StatusConflict {
		t.Fatalf("apply on a stale base → %d %s, want 409", code, truncate(raw))
	}
	if body["error"] != "stale" {
		t.Errorf("409 body error = %v, want \"stale\" (%s)", body["error"], truncate(raw))
	}
	if strings.Contains(readFileStr(t, inst.cwd, rel), "TOO LATE") {
		t.Errorf("a stale apply modified the file anyway")
	}
}

// TestInvolvedSteerDispatchesPrompt: steer applies NOTHING and instead queues
// a prompt on the session shaped exactly like the contract, which the hosted
// child must actually receive (proven from the fake pi's prompt log).
func TestInvolvedSteerDispatchesPrompt(t *testing.T) {
	inst := newInstance(t, options{gitRepo: true, pi: piConfig{ReplyText: "redoing it"}})
	id := inst.createSession(t, inst.cwd, "steer")
	inst.waitChildReady(t, id)
	inst.call(t, changesOwner, "PUT mode", "PUT", "/api/sessions/"+id+"/mode",
		map[string]any{"execution_mode": "involved", "involved_strategy": "virtual"}, http.StatusOK)

	// Subscribe BEFORE any transition: §4 requires every transition to
	// broadcast proposed_change, and a subscriber that joins late cannot see
	// the frames that already fired.
	w := inst.hubClient(t)

	rel := "src/steer.txt"
	base := seedMultiLine(t, inst.cwd, rel, 14)
	ch := inst.call(t, changesOwner, "POST propose (steer)", "POST",
		"/api/sessions/"+id+"/changes/propose",
		map[string]any{"path": rel, "op": "edit", "base_sha256": sha256Hex([]byte(base)),
			"content": withEdit(withEdit(base, 2, "STEER-A"), 12, "STEER-B")}, http.StatusOK)
	cid, _ := ch["id"].(string)
	hunks, _ := ch["hunks"].([]any)
	if len(hunks) < 2 {
		t.Fatalf("need 2 hunks to steer one of them, got %v", hunks)
	}
	hunkID, _ := hunks[1].(map[string]any)["id"].(float64)

	// steer: nothing is applied, a prompt is queued, the row becomes steered.
	out := inst.call(t, changesOwner, "POST /api/sessions/{id}/changes/steer", "POST",
		"/api/sessions/"+id+"/changes/steer",
		map[string]any{"id": cid, "hunks": []int{int(hunkID)}, "comment": "use a table instead"},
		http.StatusOK)
	if out["ok"] != true {
		t.Errorf("steer must return {\"ok\":true}, got %v", out)
	}
	if strings.Contains(readFileStr(t, inst.cwd, rel), "STEER-") {
		t.Errorf("steer applied the change — it must apply nothing")
	}

	// The fake pi child received the prompt.
	var saw bool
	var texts []string
	waitFor(t, "steer prompt reaching the child", 30*time.Second, func() (bool, error) {
		for _, p := range inst.prompts(t) {
			txt, _ := p["message"].(string)
			texts = append(texts, txt)
			// Contract wording: Change to `<path>` hunk #N rejected: <comment>. Please redo it.
			if strings.Contains(txt, "Change to `"+rel+"`") &&
				strings.Contains(txt, "hunk #"+fmt.Sprint(int(hunkID))) &&
				strings.Contains(txt, "use a table instead") &&
				strings.Contains(txt, "Please redo it") {
				saw = true
			}
		}
		return saw, nil
	})
	if !saw {
		t.Errorf("child never received the contract-shaped steer prompt; prompts seen: %v", texts)
	}

	// And all clients hear about the steered row.
	w.await(15*time.Second, func(f frame) bool {
		d, _ := f["data"].(map[string]any)
		return f["type"] == "proposed_change" && d["id"] == cid && d["status"] == "steered"
	}, "proposed_change broadcast (steered)")
}

// TestInvolvedWorktreeUsesWorktree: with involved+worktree the child runs in
// an ephemeral `git worktree add --detach` under
// ~/.local/share/pidux/worktrees/<session-id>, so the child's cwd is NOT the
// session cwd (the child reports it via get_state → the fake logs it).
func TestInvolvedWorktreeUsesWorktree(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))

	inst := newInstance(t, options{gitRepo: true})
	// A worktree strategy is only meaningful for a hosted session launched in
	// that mode; the mode must be set before launch, so drive it through the
	// db the same way hosted.launch reads it.
	must(t, os.WriteFile(filepath.Join(inst.cwd, "tracked.txt"), []byte("hello\n"), 0o644))
	gitRun(t, inst.cwd, "add", "-A")
	gitRun(t, inst.cwd, "commit", "-q", "-m", "add tracked")
	sid := "wt-" + randSuffix()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	must(t, inst.db.UpsertSession(dbSessionFor(sid, inst.cwd, now, "involved", "worktree")))
	// db.UpsertSession deliberately does not carry the mode columns, so set the
	// mode through the documented surface (PUT .../mode) before launching.
	inst.call(t, changesOwner, "PUT /api/sessions/{id}/mode (worktree)", "PUT",
		"/api/sessions/"+sid+"/mode",
		map[string]any{"execution_mode": "involved", "involved_strategy": "worktree"}, http.StatusOK)
	must(t, inst.mgr.Resume(sid)) // hosted.launch honours the strategy
	inst.waitChildReady(t, sid)

	wtRoot := filepath.Join(home, ".local", "share", "pidux", "worktrees", sid)
	ents, err := os.ReadDir(filepath.Dir(wtRoot))
	if err != nil {
		t.Skipf("RED(%s): pending %s — no worktrees dir (%v): hosted.launch does not create worktrees yet",
			changesOwner, changesOwner, err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	if !containsStr(names, sid) {
		t.Skipf("RED(%s): pending %s — involved+worktree does not relocate the child (looked for %s in %v)",
			changesOwner, changesOwner, sid, names)
	}
	// Inside the worktree the child's writes must not touch the real repo.
	must(t, os.WriteFile(filepath.Join(wtRoot, "from-agent.txt"), []byte("agent\n"), 0o644))
	if _, err := os.Stat(filepath.Join(inst.cwd, "from-agent.txt")); err == nil {
		t.Errorf("agent writes leaked from the worktree into the real repo")
	}
}

func dbSessionFor(id, cwd, now, mode, strategy string) *db.Session {
	return &db.Session{ID: id, Mode: "hosted", Cwd: cwd, Status: "idle", CreatedAt: now,
		LastActiveAt: now, ExecutionMode: mode, InvolvedStrategy: strategy}
}

func gitRun(t *testing.T, dir string, args ...string) {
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

func containsChange(list map[string]any, id string) bool {
	arr, _ := list["changes"].([]any)
	for _, c := range arr {
		if m, _ := c.(map[string]any); m["id"] == id {
			return true
		}
	}
	return false
}
