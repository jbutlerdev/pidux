package tail

import (
	"log"
	"os"
	"sync"
	"time"

	"github.com/jbutlerdev/pidux/daemon/internal/db"
	"github.com/jbutlerdev/pidux/daemon/internal/hub"
	"github.com/jbutlerdev/pidux/daemon/internal/ingest"
)

// Manager follows session jsonl files for live sessions (attached pi
// processes and daemon-hosted pi children), ingesting appended entries.
type Manager struct {
	db       *db.DB
	hub      *hub.Hub
	mu       sync.Mutex
	watching map[string]*watch // by session id
}

type watch struct {
	path   string
	mode   string
	cancel chan struct{}
	done   chan struct{}
}

func NewManager(d *db.DB, h *hub.Hub) *Manager {
	return &Manager{db: d, hub: h, watching: map[string]*watch{}}
}

// Watch starts (or restarts) tailing path for sessionID.
func (m *Manager) Watch(sessionID, path, mode string) {
	m.mu.Lock()
	if w, ok := m.watching[sessionID]; ok {
		if w.path == path {
			m.mu.Unlock()
			return
		}
		w.cancelClose()
		delete(m.watching, sessionID)
	}
	w := &watch{path: path, mode: mode, cancel: make(chan struct{}), done: make(chan struct{})}
	m.watching[sessionID] = w
	m.mu.Unlock()

	go m.run(sessionID, w)
}

// Unwatch stops tailing a session.
func (m *Manager) Unwatch(sessionID string) {
	m.mu.Lock()
	if w, ok := m.watching[sessionID]; ok {
		w.cancelClose()
		delete(m.watching, sessionID)
	}
	m.mu.Unlock()
}

func (w *watch) cancelClose() {
	select {
	case <-w.cancel:
	default:
		close(w.cancel)
	}
}

func (m *Manager) run(sessionID string, w *watch) {
	defer close(w.done)
	t := time.NewTicker(300 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-w.cancel:
			return
		case <-t.C:
			if _, err := os.Stat(w.path); err != nil {
				continue // file not created yet
			}
			off, err := m.db.GetFileOffset(w.path)
			if err != nil {
				continue
			}
			entries, newOff, err := ingest.ReadLines(w.path, off)
			if err != nil {
				log.Println("tail", w.path, err)
				continue
			}
			if len(entries) == 0 && newOff == off {
				continue
			}
			if err := m.db.SetFileOffset(w.path, newOff); err != nil {
				log.Println("tail offset:", err)
			}
			ingest.ProcessEntries(m.db, m.hub, sessionID, w.path, w.mode, entries)
		}
	}
}
