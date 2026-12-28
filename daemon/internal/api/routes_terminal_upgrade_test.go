package api

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

// A thin client packaged before the io ticket (pidux-ide #74) dials /io with `?token=` and knows
// nothing about minting. Before this file it got a bare 401 — honest, but it reads as "your token is
// wrong", so a person regenerates a credential that was never the problem and reopens a dead
// terminal. These tests pin the three-way distinction the route now makes:
//
//	no ticket at all (the pre-ticket shape, with or without ?token=) → 409 + a sentence naming the fix
//	a ticket that is forged / spent / expired / for another terminal → plain 401 (wrong secret)
//	a valid ticket                                                   → 101 (see TestTerminalIORequiresATicket)
//
// Each names one guard, and disabling that guard is what turns it red.

// dialIOResult dials an io URL verbatim and reports the refusal status plus the body the client
// would have read — the body is the whole point: a status nobody can print is still a mystery.
func dialIOResult(t *testing.T, ts *httptest.Server, path string) (int, string) {
	t.Helper()
	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+path, nil)
	if err == nil {
		conn.Close()
		return 101, ""
	}
	if resp == nil {
		t.Fatalf("dial %s: %v (no response at all)", path, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var parsed struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &parsed) != nil || parsed.Error == "" {
		// Not the daemon's writeErr shape: hand back the raw bytes rather than an empty string, so
		// the failure is quotable.
		return resp.StatusCode, string(body)
	}
	return resp.StatusCode, parsed.Error
}

// [Test] the pre-#74 client shape — `?token=`, the real token and all — is answered with the fix in
// words, at a status that means "your client is too old for this daemon" rather than "bad secret".
// Guard: the `ticket == ""` branch of authTicket. Delete it and the dial falls through to the ticket
// check, which answers a generic 401 with no sentence in it: red here.
func TestTerminalIOPreTicketClientIsToldToUpdate(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()
	id := mustCreateTerminal(t, ts, dir)

	for _, path := range []string{
		"/api/terminals/" + id + "/io?token=sekret", // the pre-#74 client, verbatim
		"/api/terminals/" + id + "/io",              // any client that has never heard of a ticket
	} {
		code, said := dialIOResult(t, ts, path)
		if code != http.StatusConflict {
			t.Errorf("%s got %d, want 409 — an upgrade refusal must not wear the wrong-secret status", path, code)
		}
		for _, want := range []string{"updated pidux-ide", "io-ticket"} {
			if !strings.Contains(said, want) {
				t.Errorf("%s said %q, want it to name %q — the person has to be able to act on this", path, said, want)
			}
		}
		if strings.Contains(strings.ToLower(said), "bad token") {
			t.Errorf("%s said %q — the token is not what is wrong here", path, said)
		}
	}
}

// [Test] a genuine wrong secret is still a plain unauthorized, and must not borrow the upgrade
// sentence. A person with a rotated token who is told to update pidux-ide updates it and is still
// locked out. Guard: the 401 branch of authTicket (fed by redeemTicket); make that branch answer 409
// with ioUpgradeRequired and this goes red.
func TestTerminalIOWrongTicketIsStillPlainUnauthorized(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()
	id := mustCreateTerminal(t, ts, dir)

	code, said := dialIOResult(t, ts, "/api/terminals/"+id+"/io?ticket="+strings.Repeat("0", 64))
	if code != http.StatusUnauthorized {
		t.Errorf("forged-ticket attach got %d, want 401", code)
	}
	if !strings.Contains(said, "ticket") {
		t.Errorf("forged-ticket attach said %q, want it to say where the ticket should come from", said)
	}
	if strings.Contains(said, "updated pidux-ide") {
		t.Errorf("forged-ticket attach said %q — that client DID ask for a ticket, so its build is not the problem", said)
	}
}

// [Test] the upgrade refusal belongs to /io and nowhere else: a wrong bearer token on an
// authenticated API route is still a plain unauthorized, exactly as it was before tickets existed.
// Guards two things: the `!s.token(r)` guard in s.auth (delete it and this request reaches the
// handler and answers 200), and the scope of the new 409 — widen ioUpgradeRequired into s.auth and
// the message assertion goes red.
func TestTerminalIOWrongTokenOnAPIRouteStaysPlainUnauthorized(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()

	for _, tc := range []struct {
		name, path string
		header     string
	}{
		{"query token", "/api/terminals?token=not-the-token", ""},
		{"authorization header", "/api/terminals", "Bearer not-the-token"},
	} {
		req, _ := http.NewRequest("GET", ts.URL+tc.path, nil)
		if tc.header != "" {
			req.Header.Set("Authorization", tc.header)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: got %d, want 401 — a wrong secret is unauthorized, whatever else the daemon has learned to say", tc.name, resp.StatusCode)
		}
		if strings.Contains(string(body), "updated pidux-ide") {
			t.Errorf("%s: body %q carries the io upgrade sentence — that is /io's answer, not this route's", tc.name, string(body))
		}
	}
}

// [Test] the refusal path logs one line and no secret. The token value and the raw query must never
// reach the journal — the same reason logMiddleware prints path.Clean(r.URL.Path) instead of r.URL.
// Guard: the log.Printf in authTicket. Change it to log r.URL (or r.URL.RawQuery) and the token
// assertion is red; delete the line entirely and the "did log" assertion is red.
func TestTerminalIOUpgradeRefusalLogsNoSecret(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()
	id := mustCreateTerminal(t, ts, dir)

	var buf bytes.Buffer
	// No test in this package runs in parallel, so swapping the process logger is safe; restore it
	// before the test ends so a later failure is still visible in `go test` output.
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	code, _ := dialIOResult(t, ts, "/api/terminals/"+id+"/io?token=sekret")
	if code != http.StatusConflict {
		t.Fatalf("pre-ticket attach got %d, want 409", code)
	}
	log.SetOutput(old)

	line := buf.String()
	if !strings.Contains(line, "terminal io refused") {
		t.Errorf("the refusal logged %q, want one line naming it", line)
	}
	// "sekret" is newFSTestServer's configured token, so any line that echoed the token value or the
	// raw query (the two shapes this route is named for) would contain exactly this. The word
	// `?token=` appearing in the line is the daemon's own description of the client shape, not a leak
	// — which is why the assertion is on the value, never on the parameter name.
	if strings.Contains(line, "sekret") {
		t.Errorf("the refusal logged the token value or the query string: %q", line)
	}
	// The terminal id is fine to log — it is not a credential — and it is the only handle an
	// operator has when several terminals are dialing from old builds.
	if !strings.Contains(line, id) {
		t.Errorf("the refusal logged %q, want the terminal id %s so the operator can tell which", line, id)
	}
}
