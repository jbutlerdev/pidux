package integration

// /api/lsp/* — protocol-v2 §2. OWNER of the implementation: agent B.
// Until it lands, these fail with RED(agent B).

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const lspOwner = "agent B"

// lspClient is one websocket attached to /api/lsp/{id}. The daemon strips the
// Content-Length framing, so a client sends/receives ONE bare JSON object per
// websocket message.
type lspClient struct {
	t    *testing.T
	conn *websocket.Conn
	// uri this client pretends to have open — used to prove responses are
	// routed back to the right client (id rewriting works).
	uri string
}

func (c *lspClient) send(v any) {
	c.t.Helper()
	b, err := json.Marshal(v)
	must(c.t, err)
	if err := c.conn.WriteMessage(websocket.TextMessage, b); err != nil {
		c.t.Fatalf("lsp ws write: %v", err)
	}
}

// readOne reads the next non-notification frame.
func (c *lspClient) readResponse(id any, timeout time.Duration) map[string]any {
	c.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			c.t.Fatalf("timeout waiting for lsp response id %v", id)
		}
		_ = c.conn.SetReadDeadline(time.Now().Add(left))
		_, raw, err := c.conn.ReadMessage()
		if err != nil {
			c.t.Fatalf("lsp ws read while waiting for id %v: %v", id, err)
		}
		var m map[string]any
		if json.Unmarshal(raw, &m) != nil {
			c.t.Fatalf("lsp frame is not a bare json object: %s", truncate(raw))
		}
		if m["method"] != nil { // server→client request or notification: ignore here
			continue
		}
		if fmt.Sprint(m["id"]) == fmt.Sprint(id) {
			return m
		}
	}
}

// readNotification waits for a server→client notification with the given method.
func (c *lspClient) readNotification(method string, timeout time.Duration) map[string]any {
	c.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			c.t.Fatalf("timeout waiting for lsp notification %s", method)
		}
		_ = c.conn.SetReadDeadline(time.Now().Add(left))
		_, raw, err := c.conn.ReadMessage()
		if err != nil {
			c.t.Fatalf("lsp ws read while waiting for %s: %v", method, err)
		}
		var m map[string]any
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		if m["method"] == method {
			return m
		}
	}
}

func (i *instance) lspEnsure(t *testing.T, cmd string, args []string, cwd string, langs []string) (string, bool) {
	t.Helper()
	out := i.call(t, lspOwner, "POST /api/lsp/ensure", "POST", "/api/lsp/ensure",
		map[string]any{"cmd": cmd, "args": args, "cwd": cwd, "languages": langs}, http.StatusOK)
	id, _ := out["lsp_id"].(string)
	if id == "" {
		t.Fatalf("ensure returned no lsp_id: %v", out)
	}
	reused, _ := out["reused"].(bool)
	return id, reused
}

// lspPids counts the fake language server processes that actually started.
func (i *instance) lspPids(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(i.lspLog)
	if err != nil {
		return nil
	}
	return strings.Fields(string(b))
}

// TestLSPPoolingOneProcessTwoClients: the pool key is (abs(cmd), canonical
// cwd) — two clients on one cwd must share ONE language server process, and
// the daemon must route each response to exactly one client (request ids are
// rewritten per client, so both clients may use id 1).
func TestLSPPoolingOneProcessTwoClients(t *testing.T) {
	inst := newInstance(t, options{gitRepo: true})
	cwd := inst.cwd

	id1, reused1 := inst.lspEnsure(t, inst.lspBin, nil, cwd, []string{"typescript"})
	if reused1 {
		t.Errorf("first ensure must not report reused:true")
	}
	id2, reused2 := inst.lspEnsure(t, inst.lspBin, nil, cwd, []string{"typescript"})
	if id2 != id1 {
		t.Fatalf("second ensure on the same (cmd,cwd) got a different lsp_id: %s vs %s", id2, id1)
	}
	if !reused2 {
		t.Errorf("second ensure must report reused:true, got %v", reused2)
	}
	if langs, ok := inst.call(t, lspOwner, "POST /api/lsp/ensure", "POST", "/api/lsp/ensure",
		map[string]any{"cmd": inst.lspBin, "cwd": cwd, "languages": []string{"typescript"}},
		http.StatusOK)["languages"]; !ok {
		t.Errorf("ensure response must echo languages, got %v", langs)
	}

	a := &lspClient{t: t, conn: inst.wsOrRed(t, lspOwner, "GET /api/lsp/{lsp_id}", "/api/lsp/"+id1),
		uri: "file://" + cwd + "/a.ts"}
	b := &lspClient{t: t, conn: inst.wsOrRed(t, lspOwner, "GET /api/lsp/{lsp_id}", "/api/lsp/"+id1),
		uri: "file://" + cwd + "/b.ts"}

	// Both clients initialize with the SAME request id — only per-client id
	// rewriting makes this work.
	for _, c := range []*lspClient{a, b} {
		c.send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize",
			"params": map[string]any{"processId": nil, "capabilities": map[string]any{},
				"clientInfo": map[string]any{"name": "pidux-integration"}}})
		resp := c.readResponse(1, 20*time.Second)
		res, _ := resp["result"].(map[string]any)
		caps, _ := res["capabilities"].(map[string]any)
		if caps == nil || caps["hoverProvider"] != true {
			t.Fatalf("client %s got bad initialize result: %v", c.uri, resp)
		}
	}

	// Concurrent hovers: each client must get ITS OWN uri back, which is only
	// possible if responses are demultiplexed per client.
	a.send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "textDocument/hover",
		"params": map[string]any{"textDocument": map[string]any{"uri": a.uri},
			"position": map[string]any{"line": 3, "character": 5}}})
	b.send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "textDocument/hover",
		"params": map[string]any{"textDocument": map[string]any{"uri": b.uri},
			"position": map[string]any{"line": 7, "character": 1}}})
	for _, c := range []*lspClient{a, b} {
		resp := c.readResponse(2, 20*time.Second)
		res, _ := resp["result"].(map[string]any)
		contents, _ := res["contents"].(map[string]any)
		val, _ := contents["value"].(string)
		if !strings.Contains(val, "FAKE-HOVER") || !strings.Contains(val, c.uri) ||
			!strings.Contains(val, fmt.Sprintf("%d:%d", hoverLine(c), hoverChar(c))) {
			t.Fatalf("client %s got a response meant for someone else: %v", c.uri, resp)
		}
	}

	// goto-definition is demultiplexed the same way.
	a.send(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "textDocument/definition",
		"params": map[string]any{"textDocument": map[string]any{"uri": a.uri},
			"position": map[string]any{"line": 0, "character": 0}}})
	resp := a.readResponse(3, 20*time.Second)
	loc, ok := resp["result"].([]any)
	if !ok || len(loc) == 0 {
		t.Fatalf("definition result wrong: %v", resp)
	}
	if first, _ := loc[0].(map[string]any); first["uri"] != a.uri {
		t.Errorf("definition routed the wrong document: %v", loc)
	}

	// $/cancelRequest must be forwarded without wedging the muxer: cancel a
	// bogus id, then prove the same client still gets answers.
	a.send(map[string]any{"jsonrpc": "2.0", "method": "$/cancelRequest",
		"params": map[string]any{"id": 999}})
	a.send(map[string]any{"jsonrpc": "2.0", "id": 4, "method": "textDocument/hover",
		"params": map[string]any{"textDocument": map[string]any{"uri": a.uri},
			"position": map[string]any{"line": 1, "character": 1}}})
	if r := a.readResponse(4, 20*time.Second); r["result"] == nil {
		t.Errorf("client stopped being served after $/cancelRequest: %v", r)
	}

	// Server→client NOTIFICATIONS are broadcast to every attached client.
	a.send(map[string]any{"jsonrpc": "2.0", "method": "textDocument/didOpen",
		"params": map[string]any{"textDocument": map[string]any{
			"uri": a.uri, "languageId": "typescript", "version": 1, "text": "const x = 1\n"}}})
	_ = a.readNotification("textDocument/publishDiagnostics", 20*time.Second)
	_ = b.readNotification("textDocument/publishDiagnostics", 20*time.Second)

	// One process served all of it.
	if pids := inst.lspPids(t); len(pids) != 1 {
		t.Errorf("pooling failed: %d language server processes started for one (cmd,cwd): %v", len(pids), pids)
	}
}

func hoverLine(c *lspClient) int {
	if strings.HasSuffix(c.uri, "a.ts") {
		return 3
	}
	return 7
}

func hoverChar(c *lspClient) int {
	if strings.HasSuffix(c.uri, "a.ts") {
		return 5
	}
	return 1
}

// TestLSPSeparateCwdsSeparateProcesses: a different cwd must NOT share the
// pool entry (two processes).
func TestLSPSeparateCwdsSeparateProcesses(t *testing.T) {
	inst := newInstance(t, options{})
	other := t.TempDir()
	idA, _ := inst.lspEnsure(t, inst.lspBin, nil, inst.cwd, []string{"typescript"})
	idB, reused := inst.lspEnsure(t, inst.lspBin, nil, other, []string{"typescript"})
	if idA == idB {
		t.Errorf("different cwd must not reuse the process (both got %s)", idA)
	}
	if reused {
		t.Errorf("ensure on a fresh cwd must report reused:false")
	}
	waitFor(t, "2 lsp processes", 20*time.Second, func() (bool, error) {
		return len(inst.lspPids(t)) == 2, nil
	})
}

// TestLSPDeathClosesClientsWith1011: a process that dies while clients are
// attached must close their sockets with 1011, and the next ensure starts a
// fresh process (protocol-v2 §2).
func TestLSPDeathClosesClientsWith1011(t *testing.T) {
	inst := newInstance(t, options{})
	id, _ := inst.lspEnsure(t, inst.lspBin, nil, inst.cwd, []string{"typescript"})
	c := inst.wsOrRed(t, lspOwner, "GET /api/lsp/{lsp_id}", "/api/lsp/"+id)
	_ = c.SetReadDeadline(time.Now().Add(30 * time.Second))

	pids := inst.lspPids(t)
	waitFor(t, "lsp process to start", 20*time.Second, func() (bool, error) {
		pids = inst.lspPids(t)
		return len(pids) >= 1, nil
	})
	var pid int
	if _, err := fmt.Sscanf(pids[0], "%d", &pid); err != nil {
		t.Fatalf("bad pid %q", pids[0])
	}
	// Kill it out from under the daemon (not via shutdown/exit).
	must(t, syscallKill(pid))

	_, _, err := c.ReadMessage()
	ne, ok := err.(*websocket.CloseError)
	if !ok {
		t.Fatalf("after the LSP died, client read err = %T %v, want a *websocket.CloseError", err, err)
	}
	if ne.Code != 1011 {
		t.Errorf("close code = %d, want 1011 (unexpected condition)", ne.Code)
	}

	// The next ensure must spawn a fresh process.
	if _, reused := inst.lspEnsure(t, inst.lspBin, nil, inst.cwd, []string{"typescript"}); reused {
		t.Errorf("ensure after a death must not report a dead process as reusable")
	}
	waitFor(t, "a second lsp process", 20*time.Second, func() (bool, error) {
		return len(inst.lspPids(t)) >= 2, nil
	})
}

// TestLSPEnsureRequiresToken keeps the auth posture on the new surface.
func TestLSPEnsureRequiresToken(t *testing.T) {
	inst := newInstance(t, options{})
	resp, body := inst.doUnauthed("POST", "/api/lsp/ensure", `{"cmd":"x","cwd":"`+inst.cwd+`"}`)
	// Auth must run before the handler: an unauthenticated ensure is a 401,
	// never a 501 ("not implemented" would mean it was reachable) and never 200.
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /api/lsp/ensure → %d %s, want 401", resp.StatusCode, truncate(body))
	}
}

// TestLSPEnsureRequiresToken keeps the auth posture on the new surface.
