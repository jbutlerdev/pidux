/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See License.txt in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package lsp

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/jbutlerdev/pidux/daemon/internal/hosted"
)

// Requirements I6 needs the daemon to retain what each pooled language server
// last published, so the hosted prompt fold can ask "what is broken in this
// project right now?" from a code path that has no client socket to read from.
//
// The store is tested from both ends: the retention rules themselves
// (publishDiagnostics semantics: replace per file, an empty array means clean)
// and the relay path that feeds it, over a real child — a unit test of the map
// alone would keep passing if dispatchChild stopped calling it.

// --- the store's rules ------------------------------------------------------

func TestRememberDiagnosticsFollowsLSPPublishSemantics(t *testing.T) {
	tests := []struct {
		name    string
		publish []string // publishDiagnostics params, in order, as JSON
		want    map[string][]hosted.Diagnostic
	}{
		{
			name:    "one file, positions become 1-based and file:// becomes a path",
			publish: []string{`{"uri":"file:///repo/a.ts","diagnostics":[{"range":{"start":{"line":11,"character":3}},"severity":1,"message":"boom"}]}`},
			want:    map[string][]hosted.Diagnostic{"/repo/a.ts": {{File: "/repo/a.ts", Line: 12, Col: 4, Severity: 1, Message: "boom"}}},
		},
		{
			name:    "an absent severity is the least severe, so real errors survive the fold's cap",
			publish: []string{`{"uri":"file:///repo/a.ts","diagnostics":[{"range":{"start":{"line":0,"character":0}},"message":"unsure"}]}`},
			want:    map[string][]hosted.Diagnostic{"/repo/a.ts": {{File: "/repo/a.ts", Line: 1, Col: 1, Severity: 4, Message: "unsure"}}},
		},
		{
			name: "a re-publish replaces the file's list — a fixed diagnostic is not reported forever",
			publish: []string{
				`{"uri":"file:///repo/a.ts","diagnostics":[{"range":{"start":{"line":0,"character":0}},"severity":1,"message":"old"}]}`,
				`{"uri":"file:///repo/a.ts","diagnostics":[{"range":{"start":{"line":4,"character":0}},"severity":2,"message":"new"}]}`,
			},
			want: map[string][]hosted.Diagnostic{"/repo/a.ts": {{File: "/repo/a.ts", Line: 5, Col: 1, Severity: 2, Message: "new"}}},
		},
		{
			name: "an empty array means the file is clean, and it leaves the store",
			publish: []string{
				`{"uri":"file:///repo/a.ts","diagnostics":[{"range":{"start":{"line":0,"character":0}},"severity":1,"message":"old"}]}`,
				`{"uri":"file:///repo/a.ts","diagnostics":[]}`,
			},
			want: map[string][]hosted.Diagnostic{},
		},
		{
			name: "two files both survive",
			publish: []string{
				`{"uri":"file:///repo/a.ts","diagnostics":[{"range":{"start":{"line":0,"character":0}},"severity":1,"message":"a"}]}`,
				`{"uri":"file:///repo/b.ts","diagnostics":[{"range":{"start":{"line":1,"character":1}},"severity":3,"message":"b"}]}`,
			},
			want: map[string][]hosted.Diagnostic{
				"/repo/a.ts": {{File: "/repo/a.ts", Line: 1, Col: 1, Severity: 1, Message: "a"}},
				"/repo/b.ts": {{File: "/repo/b.ts", Line: 2, Col: 2, Severity: 3, Message: "b"}},
			},
		},
		{
			// The store is fed from a child's output; params it cannot read are
			// noise, not a reason to lose the last good answer.
			name:    "params nobody can parse change nothing",
			publish: []string{`not json`},
			want:    map[string][]hosted.Diagnostic{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pr := &proc{diags: map[string][]hosted.Diagnostic{}}
			for _, raw := range tc.publish {
				pr.rememberDiagnostics(json.RawMessage(raw))
			}
			pr.mu.Lock()
			got := map[string][]hosted.Diagnostic{}
			for k, v := range pr.diags {
				got[k] = v
			}
			pr.mu.Unlock()
			if len(got) != len(tc.want) {
				t.Fatalf("store holds %d files, want %d: %v", len(got), len(tc.want), got)
			}
			for file, wantDs := range tc.want {
				gotDs := got[file]
				if len(gotDs) != len(wantDs) {
					t.Errorf("%s: %d diagnostics, want %d (%v)", file, len(gotDs), len(wantDs), gotDs)
					continue
				}
				for i := range wantDs {
					if gotDs[i] != wantDs[i] {
						t.Errorf("%s[%d] = %+v, want %+v", file, i, gotDs[i], wantDs[i])
					}
				}
			}
		})
	}
}

// --- the relay path feeds it, and the pool answers by cwd -------------------

// publishingLS is the language server these tests use: it echoes whatever
// publishDiagnostics params it is handed back as a real notification, which is
// how the daemon sees a server that publishes on its own.
const publishingLS = `import json, sys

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
    if msg.get("method") == "publish":
        send({"jsonrpc": "2.0", "method": "textDocument/publishDiagnostics",
              "params": (msg.get("params") or {}).get("publish", {})})
    elif "id" in msg:
        send({"jsonrpc": "2.0", "id": msg["id"], "result": {}})
`

func publishingLSPath(t *testing.T) (cmd string, args []string, cwd string) {
	t.Helper()
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed — the publishing fake language server needs it")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "publishing_ls.py")
	if err := os.WriteFile(script, []byte(publishingLS), 0o644); err != nil {
		t.Fatal(err)
	}
	cwd = filepath.Join(dir, "ws")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	return py, []string{script}, cwd
}

// publish writes one frame straight to the child's stdin — the same path a
// client frame takes once ids are rewritten.
func publish(t *testing.T, pr *proc, params string) {
	t.Helper()
	pr.toChild([]byte(`{"jsonrpc":"2.0","id":1,"method":"publish","params":{"publish":` + params + `}}`))
}

func TestDiagnosticsAreRetainedFromTheChildAndFoundByCwd(t *testing.T) {
	p := NewPool()
	defer p.Close()
	py, args, cwd := publishingLSPath(t)

	es, err := p.Ensure(py, args, cwd, nil)
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	pr := p.get(es.LSPID)
	if pr == nil {
		t.Fatal("the pooled server is not alive")
	}

	// Nothing published yet: the fold must be skipped, not fed an empty block.
	if got, err := p.DiagnosticsForCwd(cwd); err != nil || len(got) != 0 {
		t.Fatalf("a server that published nothing must yield nothing, got %v (%v)", got, err)
	}

	publish(t, pr, `{"uri":"file:///repo/a.ts","diagnostics":[{"range":{"start":{"line":11,"character":3}},"severity":1,"message":"boom"}]}`)
	waitFor(t, "publishDiagnostics to be retained", func() bool {
		got, err := p.DiagnosticsForCwd(cwd)
		return err == nil && len(got) == 1 && got[0].Message == "boom"
	})
	got, err := p.DiagnosticsForCwd(cwd)
	if err != nil {
		t.Fatal(err)
	}
	if got[0].File != "/repo/a.ts" || got[0].Line != 12 || got[0].Col != 4 || got[0].Severity != 1 {
		t.Errorf("retained diagnostic is wrong: %+v", got[0])
	}

	// A different project's cwd is a different server, and holds nothing of this
	// one — that is the "skip entirely when the LSP manager holds nothing for
	// that session's cwd" case.
	other := filepath.Join(filepath.Dir(cwd), "other")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := p.DiagnosticsForCwd(other); err != nil || len(got) != 0 {
		t.Errorf("another cwd must not inherit this server's diagnostics: %v (%v)", got, err)
	}

	// A cwd the daemon cannot canonicalise is an answer of "nothing", not a
	// prompt failure.
	if got, _ := p.DiagnosticsForCwd(filepath.Join(cwd, "nope-does-not-exist")); len(got) != 0 {
		t.Errorf("a missing cwd yielded %v", got)
	}

	// A dead server's last-known errors must stop being folded into prompts:
	// the store belongs to the pooled process, not to the pool entry's lifetime
	// in some longer-lived map.
	pr.killGroup()
	waitFor(t, "the pooled server to exit", func() bool {
		got, _ := p.DiagnosticsForCwd(cwd)
		return len(got) == 0
	})
}

// A URI is not a path. Half of real checkouts live under a directory with a space in it, and the
// fold prints this string to the model as the place the error is — so an undecoded value hands the
// agent a file it cannot open, and quietly defeats the shortening to the session cwd as well.
func TestRememberDiagnosticsDecodesTheURI(t *testing.T) {
	pr := &proc{diags: map[string][]hosted.Diagnostic{}}
	pr.rememberDiagnostics(json.RawMessage(`{"uri":"file:///repo/My%20Project/a.ts","diagnostics":[` +
		`{"range":{"start":{"line":11,"character":3}},"severity":1,"message":"boom"}]}`))

	pr.mu.Lock()
	ds, ok := pr.diags["/repo/My Project/a.ts"]
	keys := make([]string, 0, len(pr.diags))
	for k := range pr.diags {
		keys = append(keys, k)
	}
	pr.mu.Unlock()

	if !ok {
		t.Fatalf("the store is keyed by the percent-encoded path; the agent would be told to open a file that does not exist. keys=%v", keys)
	}
	if len(ds) != 1 || ds[0].Line != 12 || ds[0].Col != 4 || ds[0].Severity != 1 || ds[0].Message != "boom" {
		t.Fatalf("the diagnostic itself changed on the way through the door: %+v", ds)
	}
}

// A malformed escape is a weird filename, not a reason to stop reporting: keep the bytes we got.
func TestRememberDiagnosticsKeepsAnUndecodableURI(t *testing.T) {
	pr := &proc{diags: map[string][]hosted.Diagnostic{}}
	pr.rememberDiagnostics(json.RawMessage(`{"uri":"file:///repo/100%zz/a.ts","diagnostics":[` +
		`{"range":{"start":{"line":0,"character":0}},"message":"hmm"}]}`))
	pr.mu.Lock()
	_, ok := pr.diags["/repo/100%zz/a.ts"]
	pr.mu.Unlock()
	if !ok {
		t.Fatal("a filename the decoder disliked lost its diagnostics entirely")
	}
}
