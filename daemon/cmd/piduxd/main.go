package main

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/jbutlerdev/pidux/daemon/internal/api"
	"github.com/jbutlerdev/pidux/daemon/internal/config"
	"github.com/jbutlerdev/pidux/daemon/internal/cron"
	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"github.com/jbutlerdev/pidux/daemon/internal/hosted"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
	"github.com/jbutlerdev/pidux/daemon/internal/ingest"
	"github.com/jbutlerdev/pidux/daemon/internal/namegen"
	"github.com/jbutlerdev/pidux/daemon/internal/tail"
)

//go:embed all:webui
var webFS embed.FS

// importHistory ingests all existing pi session jsonl files not yet known.
func importHistory(d *db.DB, h *hub.Hub, dir string) {
	count := 0
	filepath.WalkDir(dir, func(p string, ent fs.DirEntry, err error) error {
		if err != nil || ent.IsDir() || !strings.HasSuffix(p, ".jsonl") {
			return nil
		}
		off, _ := d.GetFileOffset(p)
		entries, newOff, err := ingest.ReadLines(p, off)
		if err != nil {
			log.Println("import", p, err)
			return nil
		}
		if len(entries) > 0 {
			d.SetFileOffset(p, newOff)
			var sid string
			for _, e := range entries {
				if e.Type == "session" && e.ID != "" {
					sid = e.ID
					break
				}
			}
			count += ingest.ProcessEntries(d, h, sid, p, "history", entries)
		}
		return nil
	})
	if count > 0 {
		log.Printf("imported %d history messages from %s", count, dir)
	}
}

func main() {
	log.SetPrefix("piduxd: ")

	if len(os.Args) > 1 && os.Args[1] == "token" {
		cfg, err := config.Load()
		if err != nil {
			log.Fatal(err)
		}
		fmt.Print(cfg.Token)
		return
	}

	if len(os.Args) > 1 && os.Args[1] == "version" {
		fmt.Printf("piduxd %s (commit %s, built %s)\n", config.Version, config.Commit, config.BuildDate)
		return
	}

	cfg, err := config.Load()
	if err != nil {
		log.Fatal(err)
	}
	d, err := db.Open(cfg.DBPath)
	if err != nil {
		log.Fatal(err)
	}
	defer d.Close()

	// Any session marked running but not actually live should settle.
	d.Exec(`UPDATE sessions SET status='closed' WHERE mode='history' AND status NOT IN ('closed','idle')`)

	h := hub.New()
	tails := tail.NewManager(d, h)
	// Image blobs extracted during ingest land here (see ingest/blobs.go).
	ingest.AttachDir = cfg.AttachmentsDir
	piBin := cfg.ResolvePiBin()
	if piBin == "" {
		log.Printf("warning: pi executable not found — hosted sessions and LLM naming disabled; set pi_bin in config.json or install pi")
	} else {
		log.Printf("using pi at %s", piBin)
	}
	// The same class of silent failure: with a sessions_dir that is not there,
	// hosted agents run, edit files and answer — and every conversation the IDE
	// shows is empty, which reads as a broken agent rather than a bad config line.
	if problem := cfg.SessionsDirProblem(); problem != "" {
		log.Printf("warning: %s", problem)
	}
	// The same silent failure on the file surface, which is the one onboarding
	// trips over: no roots means every /api/fs/* read is a 403, the Explorer
	// carries a `!` badge and searches find nothing — while /api/health, login
	// and the session list all work, so nothing looks broken. Name the source
	// that decided, because there are two of them and the env one wins.
	if len(cfg.FSRoots) == 0 {
		log.Printf("warning: no filesystem roots (fs_roots in %s, or PIDUX_FS_ROOTS) — every /api/fs/* read is refused and the Explorer lists nothing; only directories a session was opened in are reachable. Confirm with GET /api/fs/roots", cfg.FSRootsSource)
	} else {
		log.Printf("filesystem roots from %s: %s", cfg.FSRootsSource, strings.Join(cfg.FSRoots, ", "))
	}

	hm := hosted.NewManager(d, h, tails, cfg.SessionsDir, piBin)
	// Children run the review gate, which must be able to ask this daemon what
	// mode its session is in. Without this they guess, and the guess is the
	// packaged daemon's address — see hosted.childEnv.
	hm.SetSelfDiscovery(hosted.ChildDaemonURL(cfg.BindAddr), cfg.Token)
	ng := namegen.New(piBin, os.Getenv("PIDUX_NAMEGEN_MODEL"))
	cronStore := cron.NewStore(d)

	web, err := fs.Sub(webFS, "webui")
	if err != nil {
		log.Fatal(err)
	}
	srv := api.New(cfg, d, h, tails, hm, ng, cronStore, web)
	ingest.OnNewMessage = srv.MaybeAutoName

	// cron scheduler: wakes on an interval and fires due jobs through the
	// api server's prompt path, so scheduled check-ins are ordinary messages.
	// Schedules live in the db, so they survive pi/daemon restarts.
	cronSched := cron.NewScheduler(cronStore, srv, srv.CronStatus, 15*time.Second)
	cronSched.OnJobsChanged(srv.CronJobsChanged)
	cronSched.Start()

	// Hosted children carry a scoped credential (see hosted.ChildScope): the
	// review gate needs three routes, and the daemon's own token in every agent
	// environment would let an involved session approve its own proposal.
	httpSrv := &http.Server{Addr: cfg.BindAddr, Handler: api.ChildGuard(srv.Handler(), cfg.Token, hm.ChildScope)}
	go func() {
		log.Printf("listening on http://%s (token: %s…)", cfg.BindAddr, tokenPrefix(cfg.Token))
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()

	// History import can be large; do it after we are listening.
	go func() {
		importHistory(d, h, cfg.SessionsDir)
		// Wake hosted sessions that were alive when we last died, then sweep.
		hm.ResumeAll()
		srv.SweepLoop(10 * time.Second)
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	log.Println("shutting down")
	cronSched.Stop()
	hm.Shutdown()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	httpSrv.Shutdown(ctx)
	// After the drain: no websocket can re-attach to a pooled language server
	// now, so the children and the presence sweeper can go.
	srv.Close()
}

// tokenPrefix returns up to 8 chars of the token for the startup log —
// short operator-set tokens must not panic the daemon at boot.
func tokenPrefix(t string) string {
	if len(t) > 8 {
		return t[:8]
	}
	return t
}
