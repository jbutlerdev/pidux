package api

// File editing REST (docs/BACKLOG.md item 5). Deliberately thin: read and
// CAS (compare-and-swap) write, always inside the session's working
// directory. The only client is the Android editor (WebView + CodeMirror),
// but every rule is enforced HERE — the client is never trusted.
//
// Security posture (open questions from the backlog, settled):
//   - Scope: the session's cwd, full stop. No per-server allow-list yet;
//     that can widen additively later without breaking clients.
//   - Conflict: ETag-style. Reads return sha256; writes must present it.
//     A stale base means the agent (or another tab) edited underneath the
//     user — we 409 rather than clobber, and hand back the current hash.
//   - Atomicity: temp file in the same directory + rename.
//   - Text only (NUL sniff), 1 MB both ways, no dotfiles/dot-dirs, no
//     symlinks in, no symlinks out, no absolute paths, no traversal.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/jbutlerdev/pidux/daemon/internal/fsx"
)

const editMaxBytes = fsx.MaxBytes // 1 MB, read and write alike (fsx owns the number)

// The never-readable/writable/listable names live in fsx, shared with the
// explorer listing, so the read rule and the listing rule cannot drift.

func hashBytes(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// resolveEditPath maps a client-relative path onto a safe absolute path
// under the session cwd. Every rejection is a distinct, learnable message.
func resolveEditPath(cwd, rel string) (string, error) {
	if cwd == "" {
		return "", errors.New("session has no working directory")
	}
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return "", errors.New("path required")
	}
	if filepath.IsAbs(rel) || strings.HasPrefix(rel, "~") {
		return "", errors.New("path must be relative to the session directory")
	}
	if strings.ContainsRune(rel, '\\') {
		return "", errors.New("path must use / separators")
	}
	// Explicit over clever: "../" is a rejected request, not a silently
	// re-based one — an editor that quietly writes somewhere else is worse
	// than one that says no.
	for _, comp := range strings.Split(filepath.ToSlash(rel), "/") {
		if comp == ".." {
			return "", errors.New("parent-directory references are not allowed")
		}
	}
	clean := filepath.Clean("/" + filepath.FromSlash(rel))
	for _, comp := range strings.Split(strings.TrimPrefix(clean, "/"), "/") {
		if comp == "" || comp == "." {
			continue
		}
		if strings.HasPrefix(comp, ".") {
			return "", fmt.Errorf("dotfiles and dot-directories are off-limits (%s)", comp)
		}
		if fsx.IsSensitiveName(comp) {
			return "", fmt.Errorf("%s is off-limits", comp)
		}
	}
	full := filepath.Join(cwd, strings.TrimPrefix(clean, "/"))

	rcwd, rerr := filepath.EvalSymlinks(cwd)
	if rerr != nil {
		return "", errors.New("session directory unavailable")
	}
	if st, serr := os.Lstat(full); serr == nil {
		if st.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("symlinks cannot be edited")
		}
		// A HARD link is not a symlink: it is a real file whose inode also
		// lives outside the session. Same escape, same refusal — but only for
		// existing files (a fresh multi-link file is still ours).
		if st.Mode().IsRegular() {
			if sys, ok := st.Sys().(*syscall.Stat_t); ok && sys.Nlink > 1 {
				return "", errors.New("hard-linked files cannot be edited")
			}
		}
	}

	// Gate the longest *existing* ancestor rather than only the fully
	// resolved path: EvalSymlinks fails as soon as the leaf is missing, which
	// is the normal case when a client creates a file — so resolving only
	// `full` let writes, mkdirs and rename destinations go *through* a
	// symlinked parent directory. One symlinked dir inside a root (a git clone
	// that carries one, or the hosted agent's own `ln -s /etc sshd`) would
	// otherwise be an arbitrary-write primitive outside that root. Whatever
	// exists of the path must stay under the root; what does not exist yet can
	// hop nowhere.
	for cur := full; ; {
		real, err := filepath.EvalSymlinks(cur)
		if err == nil {
			if real != rcwd && !strings.HasPrefix(real, rcwd+string(filepath.Separator)) {
				return "", errors.New("path escapes the session directory via symlink")
			}
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break // nothing of the path exists yet
		}
		cur = parent
	}
	return full, nil
}

func binarySniff(b []byte) bool {
	head := b
	if len(head) > 8192 {
		head = head[:8192]
	}
	for _, c := range head {
		if c == 0 {
			return true
		}
	}
	return !utf8.Valid(b)
}

// sessionCwd looks the session up and hands back its working directory.
func (s *Server) sessionCwd(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	sess, err := s.db.GetSession(id)
	if err != nil || sess == nil {
		http.Error(w, "session not found", http.StatusNotFound)
		return "", false
	}
	if strings.TrimSpace(sess.Cwd) == "" {
		http.Error(w, "session has no working directory", http.StatusConflict)
		return "", false
	}
	if _, err := os.Stat(sess.Cwd); err != nil {
		http.Error(w, "session directory no longer exists", http.StatusNotFound)
		return "", false
	}
	return sess.Cwd, true
}

// FsEntry is one listing row (picker).
type FsEntry struct {
	Name string `json:"name"`
	Size int64  `json:"size,omitempty"`
	Dir  bool   `json:"dir"`
}

// handleFileList GET /api/sessions/{id}/files?path=rel → {path,entries}.
// The picker's view of the session cwd: directories first, alphabetical,
// dotfiles/sensitive/symlinks/oversized files omitted (same rules as the
// editor itself — the picker never offers what cannot be opened).
func (s *Server) handleFileList(w http.ResponseWriter, r *http.Request) {
	cwd, ok := s.sessionCwd(w, r)
	if !ok {
		return
	}
	rel := r.URL.Query().Get("path")
	if strings.TrimSpace(rel) == "" {
		rel = "."
	}
	full, err := resolveEditPath(cwd, rel)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	des, err := os.ReadDir(full)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	dirs, files := []FsEntry{}, []FsEntry{}
	for _, de := range des {
		name := de.Name()
		if strings.HasPrefix(name, ".") {
			continue // dotfiles and .git, .pi, .ssh alike
		}
		if fsx.IsSensitiveName(name) {
			continue
		}
		if de.IsDir() {
			dirs = append(dirs, FsEntry{Name: name, Dir: true})
			continue
		}
		if de.Type()&os.ModeSymlink != 0 {
			continue // the editor refuses symlinks; don't dangle them
		}
		if info, serr := de.Info(); serr == nil && info.Size() <= editMaxBytes {
			files = append(files, FsEntry{Name: name, Size: info.Size()})
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].Name < dirs[j].Name })
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	entries := append(dirs, files...)
	if len(entries) > 500 {
		entries = entries[:500]
	}
	writeJSON(w, 200, map[string]any{"path": rel, "entries": entries})
}

// handleFileRead GET /api/sessions/{id}/file?path=rel → {path,content,hash,size,mtime}
func (s *Server) handleFileRead(w http.ResponseWriter, r *http.Request) {
	cwd, ok := s.sessionCwd(w, r)
	if !ok {
		return
	}
	rel := r.URL.Query().Get("path")
	full, err := resolveEditPath(cwd, rel)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	st, err := os.Stat(full)
	if err != nil {
		if os.IsNotExist(err) {
			// A brand-new file is a legitimate editor target.
			writeJSON(w, 200, map[string]any{"path": rel, "content": "", "hash": "", "size": 0, "new": true})
			return
		}
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if st.IsDir() {
		http.Error(w, "path is a directory", http.StatusBadRequest)
		return
	}
	if st.Size() > editMaxBytes {
		http.Error(w, fmt.Sprintf("file is %d bytes — editing is capped at %d", st.Size(), editMaxBytes), http.StatusRequestEntityTooLarge)
		return
	}
	b, err := os.ReadFile(full)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if binarySniff(b) {
		http.Error(w, "file is not editable text", http.StatusBadRequest)
		return
	}
	writeJSON(w, 200, map[string]any{
		"path": rel, "content": string(b), "hash": hashBytes(b),
		"size": st.Size(), "mtime": st.ModTime().UTC().Format("2006-01-02T15:04:05Z"),
	})
}

// handleFileWrite POST /api/sessions/{id}/file {path,content,baseHash}
// 200 {path,hash} on success; 409 {error:"conflict",hash:<current>} when
// the file changed underneath the editor.
func (s *Server) handleFileWrite(w http.ResponseWriter, r *http.Request) {
	cwd, ok := s.sessionCwd(w, r)
	if !ok {
		return
	}
	var req struct {
		Path     string `json:"path"`
		Content  string `json:"content"`
		BaseHash string `json:"baseHash"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, editMaxBytes+1024)).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if len(req.Content) > editMaxBytes {
		http.Error(w, "content exceeds the 1 MB editing cap", http.StatusRequestEntityTooLarge)
		return
	}
	full, err := resolveEditPath(cwd, req.Path)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	cur := ""
	if b, err := os.ReadFile(full); err == nil {
		cur = hashBytes(b)
	} else if !os.IsNotExist(err) {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	if cur != req.BaseHash {
		// cur=="" & base=="" is the new-file path and passes; anything else
		// mismatched means someone (the agent, another client) got there first.
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "conflict", "hash": cur,
			"detail": "the file changed since it was opened — reload before saving",
		})
		return
	}
	if err := writeFileAtomic(full, req.Content); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, 200, map[string]any{"path": req.Path, "hash": hashBytes([]byte(req.Content))})
}

// writeFileAtomic puts content at full by writing a temp file in the same
// directory and renaming over it — a reader never sees a half-written file,
// and a failed write leaves the old bytes intact. Permissions of an existing
// file are preserved. Shared with the proposed-changes apply path (protocol-v2
// §4) so there is exactly one way a daemon write reaches disk.
func writeFileAtomic(full, content string) error {
	dir := filepath.Dir(full)
	tmp, err := os.CreateTemp(dir, ".pidux-edit-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename
	mode := os.FileMode(0o644)
	if st, serr := os.Stat(full); serr == nil {
		mode = st.Mode().Perm()
	}
	if _, err := tmp.Write([]byte(content)); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, full)
}
