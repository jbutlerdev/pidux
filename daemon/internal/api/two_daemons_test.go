package api

// Two daemons in one process is not hypothetical — the integration harness
// boots a pair, and any test that wants two servers talking needs it too. Both
// the LSP pool and the presence hook started out process-global, which made
// that configuration quietly wrong in two ways: closing one daemon closed the
// other's pooled language servers, and the daemon registered *last* received
// the other's agent activity, so presence showed up on the wrong server and
// never on the right one.

import (
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jbutlerdev/pidux/daemon/internal/config"
	"github.com/jbutlerdev/pidux/daemon/internal/cron"
	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"github.com/jbutlerdev/pidux/daemon/internal/hosted"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
	"github.com/jbutlerdev/pidux/daemon/internal/ingest"
	"github.com/jbutlerdev/pidux/daemon/internal/namegen"
	"github.com/jbutlerdev/pidux/daemon/internal/tail"
)

func newDaemon(t *testing.T) (*httptest.Server, *Server) {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{Token: "sekret", DBPath: filepath.Join(dir, "d.db"),
		SessionsDir: filepath.Join(dir, "sessions"), BindAddr: "127.0.0.1:0"}
	d, err := db.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	h := hub.New()
	tails := tail.NewManager(d, h)
	hm := hosted.NewManager(d, h, tails, cfg.SessionsDir, "")
	srv := New(cfg, d, h, tails, hm, namegen.New("", ""), cron.NewStore(d), nil)
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(hs.Close)
	t.Cleanup(srv.Close)
	return hs, srv
}

func snapshotHas(t *testing.T, hs *httptest.Server, session, want string) bool {
	t.Helper()
	_, raw := v2Do(t, hs, "GET", "/api/presence?session="+session, "sekret", nil)
	return strings.Contains(string(raw), want)
}

func TestTwoDaemonsInOneProcessDoNotShareState(t *testing.T) {
	hsA, a := newDaemon(t)
	hsB, b := newDaemon(t)

	const sess = "sess-shared-name" // the same id on both, to catch a copy-paste
	for _, s := range []*Server{a, b} {
		if err := s.db.UpsertSession(&db.Session{ID: sess, Mode: "hosted",
			Cwd: t.TempDir(), Status: "idle"}); err != nil {
			t.Fatal(err)
		}
	}

	// A tool call in A's session jsonl is A's agent activity, and B's must
	// stay empty: the entries hook is process-wide, so the manager has to
	// ignore sessions its own daemon does not have. ParseLine, not a literal:
	// the tool-call scan reads the entry's raw line, which only the parser
	// fills — a hand-built Entry looks like a message with no content.
	e := ingest.ParseLine([]byte(`{"type":"message","message":{"role":"assistant",` +
		`"content":[{"type":"toolCall","name":"write","arguments":{"path":"private.txt"}}]}}`))
	if e == nil {
		t.Fatal("the fixture line does not parse")
	}
	ingest.ProcessEntries(a.db, a.hub, sess, "/tmp/a.jsonl", "live", []*ingest.Entry{e})

	deadline := time.Now().Add(5 * time.Second)
	for !snapshotHas(t, hsA, sess, "agent:"+sess) {
		if time.Now().After(deadline) {
			t.Fatal("daemon A never published its own agent presence — the entries hook was taken by another server")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if snapshotHas(t, hsB, sess, "agent:"+sess) {
		t.Error("daemon B published another daemon's agent presence")
	}

	// And shutting A down must leave B's language servers alone.
	a.Close()
	if _, err := b.LSPPool().Ensure("/bin/sleep", []string{"30"}, t.TempDir(), nil); err != nil {
		t.Fatalf("daemon B cannot start a language server after daemon A closed: %v", err)
	}
}
