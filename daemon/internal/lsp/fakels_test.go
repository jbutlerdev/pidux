package lsp

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

// fakeLSP is a language server that speaks the LSP base protocol over stdio.
// It is the ONLY language server the tests use — no real server needs to be
// installed. Behaviour:
//
//	initialize / shutdown  → ordinary responses (shutdown also drops a marker)
//	initialize             → also recorded in state["inits"] (the daemon must
//	                         let exactly one through per pooled server)
//	exit (notification)    → marker + orderly exit
//	crash (request)        → os._exit(7) with no response
//	hang (request)         → recorded, NEVER answered (a client that goes away
//	                         mid-request is the only way to leave a route behind)
//	echo (request)         → result {got_id, params, state} — got_id is the id
//	                         AS THE CHILD SAW IT, which is how the tests prove
//	                         the daemon rewrote it and un-rewrote the reply.
//	notify (request)       → one window/logMessage notification + a response
//	srvreq (request)       → a server→client request (workspace/applyEdit,
//	                         child-side id "srv-orig-1")
//	$/cancelRequest, any other notification → recorded in state
const fakeLSP = `import json, os, sys, time

MARK = sys.argv[1] if len(sys.argv) > 1 else None
INIT_DELAY = float(sys.argv[2]) if len(sys.argv) > 2 else 0.0
STUBBORN = len(sys.argv) > 3 and sys.argv[3] == "stubborn"
state = {"cancels": [], "notifs": [], "srv_replies": [], "inits": [], "hangs": []}


def mark(name):
    if MARK:
        open(os.path.join(MARK, name), "w").close()


def read_msg():
    length = 0
    while True:
        line = sys.stdin.buffer.readline()
        if not line:
            return None
        line = line.strip()
        if line == b"":
            break
        low = line.lower()
        if low.startswith(b"content-length:"):
            length = int(low.split(b":", 1)[1].strip())
    if length <= 0:
        return None
    return json.loads(sys.stdin.buffer.read(length))


def send(obj):
    body = json.dumps(obj).encode()
    sys.stdout.buffer.write(b"Content-Length: %d\r\n\r\n" % len(body) + body)
    sys.stdout.buffer.flush()


while True:
    msg = read_msg()
    if msg is None:
        break
    method = msg.get("method")
    if "id" in msg and method is not None:
        if method == "initialize":
            state["inits"].append(msg["id"])
            if INIT_DELAY:
                time.sleep(INIT_DELAY / 1000.0)
            send({"jsonrpc": "2.0", "id": msg["id"], "result": {"capabilities": {}}})
        elif method == "shutdown":
            mark("shutdown")
            if not STUBBORN:
                send({"jsonrpc": "2.0", "id": msg["id"], "result": None})
        elif method == "crash":
            mark("crash")
            sys.stdout.flush()
            os._exit(7)
        elif method == "hang":
            state["hangs"].append(msg["id"])
            # deliberately no response: the daemon must forget the route when
            # the client disappears, not when the answer eventually comes
        elif method == "echo":
            send({"jsonrpc": "2.0", "id": msg["id"],
                  "result": {"got_id": msg["id"], "state": state,
                             "params": msg.get("params")}})
        elif method == "notify":
            tag = (msg.get("params") or {}).get("tag", "")
            send({"jsonrpc": "2.0", "method": "window/logMessage",
                  "params": {"type": 3, "message": "hello " + str(tag)}})
            send({"jsonrpc": "2.0", "id": msg["id"], "result": {"ok": True}})
        elif method == "srvreq":
            send({"jsonrpc": "2.0", "id": "srv-orig-1",
                  "method": "workspace/applyEdit",
                  "params": {"edit": {"label": "x"}}})
        else:
            send({"jsonrpc": "2.0", "id": msg["id"],
                  "error": {"code": -32601, "message": "method not found"}})
    elif method is not None:
        if method == "exit":
            mark("exit")
            if not STUBBORN:
                break
        elif method == "$/cancelRequest":
            state["cancels"].append((msg.get("params") or {}).get("id"))
        else:
            state["notifs"].append({"method": method, "params": msg.get("params")})
    else:
        state["srv_replies"].append(msg.get("id"))
`

// fakeLS writes the fake language server under t.TempDir() and returns the
// absolute python3 binary, its args (script + marker dir) and a workspace cwd.
// An optional initDelayMs makes initialize answer slowly, which is the only
// deterministic way to test the window that queues behind another's
// initialize and then loses it. Skips when python3 is unavailable.
func fakeLS(t *testing.T, initDelayMs ...int) (cmd string, args []string, cwd, markDir string) {
	return fakeLSOpts(t, last(initDelayMs), false)
}

// fakeLSOpts is fakeLS with the two knobs some tests need: a slow initialize
// and a child that ignores the orderly shutdown so the SIGKILL-after-grace is
// the only thing that can stop it.
func fakeLSOpts(t *testing.T, initDelayMs int, stubborn bool) (cmd string, args []string, cwd, markDir string) {
	t.Helper()
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed — fake language server needs it")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "fake_ls.py")
	if err := os.WriteFile(script, []byte(fakeLSP), 0o644); err != nil {
		t.Fatal(err)
	}
	cwd = filepath.Join(dir, "ws")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	markDir = filepath.Join(dir, "marks")
	if err := os.MkdirAll(markDir, 0o755); err != nil {
		t.Fatal(err)
	}
	args = []string{script, markDir, strconv.Itoa(initDelayMs)}
	if stubborn {
		args = append(args, "stubborn")
	}
	return py, args, cwd, markDir
}

func last(xs []int) int {
	if len(xs) == 0 {
		return 0
	}
	return xs[len(xs)-1]
}

func markerExists(markDir, name string) bool {
	_, err := os.Stat(filepath.Join(markDir, name))
	return err == nil
}
