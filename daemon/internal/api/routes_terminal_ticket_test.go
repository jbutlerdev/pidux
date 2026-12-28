package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// The io ticket is what keeps the daemon's bearer token out of URL query strings — and therefore
// out of every intermediary access log between client and daemon. These tests are that promise or
// they are nothing: each one names a guard in authTicket/redeemTicket, and disabling that guard
// must turn exactly this test red.

// dialIO dials an io URL verbatim and reports the handshake status (101 when the socket opened).
func dialIO(t *testing.T, ts *httptest.Server, path string, header http.Header) int {
	t.Helper()
	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+path, header)
	if err != nil {
		if resp != nil {
			return resp.StatusCode
		}
		t.Fatalf("dial %s: %v", path, err)
	}
	conn.Close()
	if resp == nil {
		return 101
	}
	return resp.StatusCode
}

func mustCreateTerminal(t *testing.T, ts *httptest.Server, dir string) string {
	t.Helper()
	created := createTerminal(t, ts, map[string]any{"root": dir, "cols": 80, "rows": 24, "shell": "sh"})
	id, _ := created["id"].(string)
	if id == "" {
		t.Fatalf("no id: %v", created)
	}
	return id
}

// [Test] the io socket opens with nothing but a valid ticket, and refuses everything else: no
// query at all, and — the regression this file exists for — the bearer token in either of its old
// transports. If a fallback to `s.token` ever creeps back into authTicket, this is what goes red.
func TestTerminalIORequiresATicket(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()
	id := mustCreateTerminal(t, ts, dir)

	if code := dialIO(t, ts, "/api/terminals/"+id+"/io", nil); code != 409 {
		// 409, not 401: a dial with no ticket is the pre-ticket client's shape and gets the upgrade
		// sentence (see TestTerminalIOPreTicketClientIsToldToUpdate). Still a refusal — that is what
		// this test is for.
		t.Errorf("ticketless attach got %d, want 409", code)
	}
	if code := dialIO(t, ts, "/api/terminals/"+id+"/io", http.Header{"Authorization": []string{"Bearer sekret"}}); code != 409 {
		t.Errorf("Authorization-header attach got %d, want 409 — the ticket is the only key this door takes", code)
	}
	if code := dialIO(t, ts, "/api/terminals/"+id+"/io?ticket=0000000000000000000000000000000000000000000000000000000000000000", nil); code != 401 {
		t.Errorf("forged-ticket attach got %d, want 401", code)
	}
	if code := dialIO(t, ts, "/api/terminals/"+id+"/io?ticket="+ioTicket(t, ts, id), nil); code != 101 {
		t.Errorf("ticketed attach got %d, want 101", code)
	}
}

// [Test] ?token= on /io is refused even when it is the real daemon token. This is the exact URL
// shape that used to leak the full credential into proxy access logs; accepting it again — by
// deleting the ticket check or by re-adding the old authWS wrapper — must fail here. The status is
// the upgrade refusal rather than a plain 401 (that distinction is the next test's job); what this
// one guards is that the token never opens the door: anything other than 101 is a refusal.
func TestTerminalIORefusesTokenInQuery(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()
	id := mustCreateTerminal(t, ts, dir)

	if code := dialIO(t, ts, "/api/terminals/"+id+"/io?token=sekret", nil); code != 409 {
		t.Errorf("attach with the real bearer token in the query got %d, want 409 — the token must never open this door", code)
	}
}

// [Test] a ticket works exactly once. Someone who read the handshake URL off a proxy log while the
// real client was mid-dial must find the ticket already spent. Red when redeemTicket stops
// deleting the entry on successful validation.
func TestTerminalIOTicketIsSingleUse(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()
	id := mustCreateTerminal(t, ts, dir)

	ticket := ioTicket(t, ts, id)
	if code := dialIO(t, ts, "/api/terminals/"+id+"/io?ticket="+ticket, nil); code != 101 {
		t.Fatalf("first attach got %d, want 101", code)
	}
	if code := dialIO(t, ts, "/api/terminals/"+id+"/io?ticket="+ticket, nil); code != 401 {
		t.Errorf("second attach with the same ticket got %d, want 401 — it was supposed to be consumed", code)
	}
}

// [Test] a ticket dies on its own clock. The TTL is a var so this proves expiry rather than
// sleeping a production lifetime; the moment the window passes, the same string must not open the
// socket. Red when redeemTicket drops the expiry comparison.
func TestTerminalIOTicketExpires(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()
	id := mustCreateTerminal(t, ts, dir)

	old := terminalTicketTTL
	terminalTicketTTL = 50 * time.Millisecond
	defer func() { terminalTicketTTL = old }()

	ticket := ioTicket(t, ts, id)
	time.Sleep(150 * time.Millisecond)
	if code := dialIO(t, ts, "/api/terminals/"+id+"/io?ticket="+ticket, nil); code != 401 {
		t.Errorf("attach with an expired ticket got %d, want 401", code)
	}
}

// [Test] a ticket opens the terminal it was minted for and no other — a ticket for one shell must
// not buy a screen on somebody else's. Red when redeemTicket drops the terminalID comparison.
func TestTerminalIOTicketIsScopedToItsTerminal(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()
	a := mustCreateTerminal(t, ts, dir)
	b := mustCreateTerminal(t, ts, dir)

	ticket := ioTicket(t, ts, a)
	if code := dialIO(t, ts, "/api/terminals/"+b+"/io?ticket="+ticket, nil); code != 401 {
		t.Errorf("attach to terminal %s with %s's ticket got %d, want 401", b, a, code)
	}
	// And the cross-attempt consumed it: even the rightful owner must ask for a fresh one.
	if code := dialIO(t, ts, "/api/terminals/"+a+"/io?ticket="+ticket, nil); code != 401 {
		t.Errorf("attach to %s with its own already-misused ticket got %d, want 401", a, code)
	}
}

// [Test] minting is an authenticated, existing-terminal operation: no token, no ticket; unknown
// terminal, no ticket either. The whole scheme is worthless if anybody can ask for a pass.
func TestTerminalIOTicketMintIsAuthenticatedAndScoped(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newFSTestServer(t, []string{dir})
	defer ts.Close()
	id := mustCreateTerminal(t, ts, dir)

	resp, err := http.Post(ts.URL+"/api/terminals/"+id+"/io-ticket", "application/json", nil)
	if err != nil {
		t.Fatalf("unauthenticated mint: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Errorf("unauthenticated mint got %d, want 401", resp.StatusCode)
	}
	req, _ := http.NewRequest("POST", ts.URL+"/api/terminals/nope/io-ticket", nil)
	req.Header.Set("Authorization", "Bearer sekret")
	r2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	r2.Body.Close()
	if r2.StatusCode != 404 {
		t.Errorf("minting for an unknown terminal got %d, want 404", r2.StatusCode)
	}

	// The happy path carries an expiry the client can time itself against.
	req3, _ := http.NewRequest("POST", ts.URL+"/api/terminals/"+id+"/io-ticket", nil)
	req3.Header.Set("Authorization", "Bearer sekret")
	r3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	defer r3.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(r3.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	ticket, _ := out["ticket"].(string)
	expires, _ := out["expires_at"].(string)
	if len(ticket) < 32 || expires == "" {
		t.Errorf("mint returned %q/%q, want a long random ticket and an expiry", ticket, expires)
	}
}
