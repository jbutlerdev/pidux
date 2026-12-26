package api

// /api/fs/* — protocol-v2 §1 (filesystem, search, watch).
// Routes are thin: root authorization + resolveEditPath here, logic in fsx.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/gorilla/websocket"
	"github.com/jbutlerdev/pidux/daemon/internal/fsx"
)

// ---------- Root authorization (the trust boundary) ----------

func (s *Server) resolveRoot(w http.ResponseWriter, r *http.Request, rootRaw string) (string, bool) {
	if sid := r.URL.Query().Get("session"); sid != "" {
		sess, err := s.db.GetSession(sid)
		if err != nil || sess == nil {
			writeErr(w, http.StatusNotFound, "session not found")
			return "", false
		}
		if strings.TrimSpace(sess.Cwd) == "" {
			writeErr(w, http.StatusForbidden, "session has no working directory")
			return "", false
		}
		canon, err := canonicalDir(sess.Cwd)
		if err != nil {
			writeErr(w, http.StatusForbidden, "session directory unavailable")
			return "", false
		}
		return canon, true
	}
	if rootRaw == "" {
		writeErr(w, http.StatusForbidden, "root or session required")
		return "", false
	}
	if len(s.cfg.FSRoots) == 0 {
		writeErr(w, http.StatusForbidden, "no filesystem roots configured")
		return "", false
	}
	canon, err := canonicalDir(rootRaw)
	if err != nil {
		writeErr(w, http.StatusForbidden, "root unavailable")
		return "", false
	}
	for _, allowed := range s.cfg.FSRoots {
		ac, err := canonicalDir(allowed)
		if err != nil {
			continue
		}
		if canon == ac || strings.HasPrefix(canon, ac+string(filepath.Separator)) {
			return canon, true
		}
	}
	writeErr(w, http.StatusForbidden, "root not authorized")
	return "", false
}

func canonicalDir(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(real)
	if err != nil || !st.IsDir() {
		return "", fmt.Errorf("not a directory")
	}
	return real, nil
}

// ---------- Error helpers (writeErr is frozen) ----------

func writeFSErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func writeConflict(w http.ResponseWriter, currentSha, currentMtime string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusConflict)
	json.NewEncoder(w).Encode(map[string]string{
		"error":  "conflict",
		"sha256": currentSha,
		"mtime":  currentMtime,
	})
}

// ---------- Route registration ----------

func (s *Server) registerFSRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/fs/roots", s.auth(s.handleFSRoots))
	mux.Handle("GET /api/fs/stat", s.auth(s.handleFSStat))
	mux.Handle("GET /api/fs/readdir", s.auth(s.handleFSReaddir))
	mux.Handle("GET /api/fs/read", s.auth(s.handleFSRead))
	mux.Handle("POST /api/fs/write", s.auth(s.handleFSWrite))
	mux.Handle("POST /api/fs/rm", s.auth(s.handleFSRm))
	mux.Handle("POST /api/fs/rename", s.auth(s.handleFSRename))
	mux.Handle("POST /api/fs/mkdir", s.auth(s.handleFSMkdir))
	mux.Handle("GET /api/fs/search", s.auth(s.handleFSSearch))
	mux.Handle("GET /api/fs/find", s.auth(s.handleFSFind))
	mux.Handle("GET /api/fs/watch", s.authWS(s.handleFSWatch))
}

// ---------- Handlers ----------

// handleFSRoots answers "which absolute directories may you ask me about".
//
// It exists because the client URI carries ONE path (pidux://server/some/path)
// while every other fs route needs TWO: the configured root and a path under
// it. Without this, a client has to guess where the split is — and the first
// guess, sending the same string as both, is rejected by resolveRoot. Listing
// them also gives the explorer something to hang a tree on.
//
// An entry that no longer exists on disk is still listed: the operator
// configured it, and silence would read as "the daemon is broken" instead of
// "one of your roots is gone".
func (s *Server) handleFSRoots(w http.ResponseWriter, r *http.Request) {
	type rootEntry struct {
		Path string `json:"path"`
		Name string `json:"name"`
	}
	roots := make([]rootEntry, 0, len(s.cfg.FSRoots))
	for _, raw := range s.cfg.FSRoots {
		// The path a client gets back must be one the client can hand back to us:
		// §1 defines a root as absolute, and resolveRoot happily accepts a
		// relative fs_roots entry (canonicalDir resolves it against the daemon's
		// cwd). Reporting it raw would mean a client can never split a pidux://
		// path under that root — the explorer cannot mount it, and the error
		// blames the user's path. Abs works even when the directory is missing or
		// a symlink we cannot evaluate, which is exactly when canonicalDir fails.
		abs, err := filepath.Abs(raw)
		if err != nil {
			abs = filepath.Clean(raw)
		}
		if c, err := canonicalDir(raw); err == nil {
			abs = c
		}
		roots = append(roots, rootEntry{Path: abs, Name: filepath.Base(abs)})
	}
	writeJSON(w, 200, map[string]any{"roots": roots})
}

func (s *Server) handleFSStat(w http.ResponseWriter, r *http.Request) {
	root, ok := s.resolveRoot(w, r, r.URL.Query().Get("root"))
	if !ok {
		return
	}
	rel := r.URL.Query().Get("path")
	if rel == "" {
		rel = "."
	}
	abs, err := resolveEditPath(root, rel)
	if err != nil {
		writeFSErr(w, http.StatusBadRequest, err.Error())
		return
	}
	e, err := fsx.Stat(abs, rel)
	if err != nil {
		writeFSErr(w, statusFromErr(err), err.Error())
		return
	}
	writeJSON(w, 200, e)
}

func (s *Server) handleFSReaddir(w http.ResponseWriter, r *http.Request) {
	root, ok := s.resolveRoot(w, r, r.URL.Query().Get("root"))
	if !ok {
		return
	}
	rel := r.URL.Query().Get("path")
	if rel == "" {
		rel = "."
	}
	abs, err := resolveEditPath(root, rel)
	if err != nil {
		writeFSErr(w, http.StatusBadRequest, err.Error())
		return
	}
	includeHidden := r.URL.Query().Get("includeHidden") == "true"
	entries, err := fsx.Readdir(abs, rel, includeHidden)
	if err != nil {
		writeFSErr(w, statusFromErr(err), err.Error())
		return
	}
	if entries == nil {
		entries = []fsx.Entry{}
	}
	writeJSON(w, 200, map[string]any{"entries": entries})
}

func (s *Server) handleFSRead(w http.ResponseWriter, r *http.Request) {
	root, ok := s.resolveRoot(w, r, r.URL.Query().Get("root"))
	if !ok {
		return
	}
	rel := r.URL.Query().Get("path")
	if rel == "" {
		writeFSErr(w, http.StatusBadRequest, "path required")
		return
	}
	abs, err := resolveEditPath(root, rel)
	if err != nil {
		writeFSErr(w, http.StatusBadRequest, err.Error())
		return
	}
	fb, err := fsx.Read(abs, rel)
	if err != nil {
		writeFSErr(w, statusFromErr(err), err.Error())
		return
	}
	// ETag / If-None-Match: editor polls cheaply without re-transferring unchanged text.
	etag := `"` + fb.Sha256 + `"`
	w.Header().Set("ETag", etag)
	if inm := r.Header.Get("If-None-Match"); inm != "" && matchETag(inm, fb.Sha256) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	writeJSON(w, 200, fb)
}

func (s *Server) handleFSWrite(w http.ResponseWriter, r *http.Request) {
	var req fsx.WriteReq
	if err := json.NewDecoder(io.LimitReader(r.Body, (1<<20)+1024)).Decode(&req); err != nil {
		writeFSErr(w, http.StatusBadRequest, "bad json")
		return
	}
	root, ok := s.resolveRoot(w, r, req.Root)
	if !ok {
		return
	}
	abs, err := resolveEditPath(root, req.Path)
	if err != nil {
		writeFSErr(w, http.StatusBadRequest, err.Error())
		return
	}
	newSha, newMtime, err := fsx.Write(abs, req.Path, req.Text, req.Sha256, req.Mkdir)
	if err != nil {
		if ce, ok := err.(*fsx.ConflictErr); ok {
			writeConflict(w, ce.CurrentSha, ce.CurrentMtime)
			return
		}
		writeFSErr(w, statusFromErr(err), err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "sha256": newSha, "mtime": newMtime})
}

func (s *Server) handleFSRm(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Root      string `json:"root"`
		Path      string `json:"path"`
		Recursive bool   `json:"recursive"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		writeFSErr(w, http.StatusBadRequest, "bad json")
		return
	}
	root, ok := s.resolveRoot(w, r, req.Root)
	if !ok {
		return
	}
	abs, err := resolveEditPath(root, req.Path)
	if err != nil {
		writeFSErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := fsx.Rm(root, abs, req.Recursive); err != nil {
		writeFSErr(w, statusFromErr(err), err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleFSRename(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Root   string `json:"root"`
		From   string `json:"from"`
		To     string `json:"to"`
		Sha256 string `json:"sha256"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		writeFSErr(w, http.StatusBadRequest, "bad json")
		return
	}
	root, ok := s.resolveRoot(w, r, req.Root)
	if !ok {
		return
	}
	fromAbs, err := resolveEditPath(root, req.From)
	if err != nil {
		writeFSErr(w, http.StatusBadRequest, err.Error())
		return
	}
	toAbs, err := resolveEditPath(root, req.To)
	if err != nil {
		writeFSErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := fsx.Rename(root, fromAbs, toAbs, req.Sha256); err != nil {
		if ce, ok := err.(*fsx.ConflictErr); ok {
			writeConflict(w, ce.CurrentSha, ce.CurrentMtime)
			return
		}
		writeFSErr(w, statusFromErr(err), err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleFSMkdir(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Root string `json:"root"`
		Path string `json:"path"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		writeFSErr(w, http.StatusBadRequest, "bad json")
		return
	}
	root, ok := s.resolveRoot(w, r, req.Root)
	if !ok {
		return
	}
	abs, err := resolveEditPath(root, req.Path)
	if err != nil {
		writeFSErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := fsx.Mkdir(abs); err != nil {
		writeFSErr(w, statusFromErr(err), err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleFSSearch(w http.ResponseWriter, r *http.Request) {
	root, ok := s.resolveRoot(w, r, r.URL.Query().Get("root"))
	if !ok {
		return
	}
	query := r.URL.Query().Get("query")
	if query == "" {
		writeFSErr(w, http.StatusBadRequest, "query required")
		return
	}
	isRegex := r.URL.Query().Get("regex") == "true"
	include := r.URL.Query().Get("include")
	max := 500
	if m := r.URL.Query().Get("max"); m != "" {
		if v, err := strconv.Atoi(m); err == nil && v > 0 {
			max = v
		}
	}
	hits, limitReached, err := fsx.Search(root, query, isRegex, include, max)
	if err != nil {
		writeFSErr(w, 500, err.Error())
		return
	}
	if hits == nil {
		hits = []fsx.Hit{}
	}
	writeJSON(w, 200, fsx.SearchRes{Result: hits, LimitReached: limitReached})
}

func (s *Server) handleFSFind(w http.ResponseWriter, r *http.Request) {
	root, ok := s.resolveRoot(w, r, r.URL.Query().Get("root"))
	if !ok {
		return
	}
	query := r.URL.Query().Get("query")
	max := 500
	if m := r.URL.Query().Get("max"); m != "" {
		if v, err := strconv.Atoi(m); err == nil && v > 0 {
			max = v
		}
	}
	paths, err := fsx.Find(root, query, max)
	if err != nil {
		writeFSErr(w, 500, err.Error())
		return
	}
	if paths == nil {
		paths = []string{}
	}
	writeJSON(w, 200, fsx.FindRes{Paths: paths})
}

// ---------- Watch (websocket + fsnotify) ----------

var watchUpgrader = websocket.Upgrader{
	CheckOrigin: func(*http.Request) bool { return true },
}

func (s *Server) handleFSWatch(w http.ResponseWriter, r *http.Request) {
	root, ok := s.resolveRoot(w, r, r.URL.Query().Get("root"))
	if !ok {
		return
	}
	conn, err := watchUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return
	}
	defer watcher.Close()
	walkAdd(root, watcher)

	type pending struct {
		op string
		at time.Time
	}
	var mu sync.Mutex
	debounce := map[string]*pending{}

	// Reader detects close
	closed := make(chan struct{})
	var closeOnce sync.Once
	shutdown := func() { closeOnce.Do(func() { close(closed) }) }

	go func() {
		conn.SetReadLimit(1024)
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				shutdown()
				return
			}
		}
	}()

	ping := time.NewTicker(30 * time.Second)
	defer ping.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-closed:
			return
		case ev, ok := <-watcher.Events:
			if !ok {
				return
			}
			if ev.Op&fsnotify.Create != 0 {
				if st, serr := os.Stat(ev.Name); serr == nil && st.IsDir() {
					walkAdd(ev.Name, watcher)
				}
			}
			rel := rootRel(root, ev.Name)
			op := opName(ev.Op)
			if op != "" {
				mu.Lock()
				debounce[rel] = &pending{op: op, at: time.Now()}
				mu.Unlock()
			}
		case <-watcher.Errors:
			return
		case <-ticker.C:
			mu.Lock()
			var flush []fsx.WatchEvent
			now := time.Now()
			for p, pe := range debounce {
				if now.Sub(pe.at) >= 50*time.Millisecond {
					flush = append(flush, fsx.WatchEvent{Op: pe.op, Path: p})
					delete(debounce, p)
				}
			}
			mu.Unlock()
			if len(flush) > 0 {
				frame := fsx.WatchFrame{Type: "fs_event", Root: root, Events: flush}
				conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
				if err := conn.WriteJSON(frame); err != nil {
					return
				}
			}
		case <-ping.C:
			conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"ping"}`)); err != nil {
				return
			}
		}
	}
}

func walkAdd(root string, w *fsnotify.Watcher) {
	filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && !strings.HasPrefix(d.Name(), ".") {
			w.Add(path)
		}
		return nil
	})
}

func rootRel(root, abs string) string {
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return abs
	}
	return filepath.ToSlash(rel)
}

func opName(op fsnotify.Op) string {
	switch {
	case op&fsnotify.Create != 0:
		return "create"
	case op&fsnotify.Write != 0:
		return "write"
	case op&fsnotify.Remove != 0:
		return "remove"
	case op&fsnotify.Rename != 0:
		return "rename"
	}
	return ""
}

func statusFromErr(err error) int {
	if os.IsNotExist(err) {
		return http.StatusNotFound
	}
	if os.IsPermission(err) {
		return http.StatusForbidden
	}
	if errors.Is(err, fsx.ErrNeedBaseSha) {
		return http.StatusBadRequest
	}
	msg := err.Error()
	if strings.Contains(msg, "not empty") || strings.Contains(msg, "already exists") {
		return http.StatusConflict
	}
	if strings.Contains(msg, "exceeds") {
		return http.StatusRequestEntityTooLarge
	}
	return http.StatusInternalServerError
}

// matchETag normalises an If-None-Match token (strip W/, quotes, whitespace)
// and compares to the blob sha.
// shortcut: one token only; a comma list or "*" falls through to a 200 body, which is the safe
// direction (a missed optimisation, never a wrong 304). Upgrade if a client ever sends lists.
func matchETag(inm, sha string) bool {
	t := strings.TrimSpace(inm)
	t = strings.TrimPrefix(t, "W/")
	t = strings.Trim(t, "\"")
	return t == sha
}
