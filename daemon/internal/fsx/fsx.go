// Package fsx implements the logic behind protocol-v2 §1 (filesystem).
// It receives already-resolved absolute paths — path safety (resolveEditPath)
// and root authorization are the caller's (routes_fs.go) responsibility.
package fsx

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

// SearchTimeout bounds one rg run. Contract §1 says 20 s; without it a
// pathological tree (or a --glob that walks somewhere enormous) pins a request
// goroutine and a child process for the life of the daemon. A var, not a
// const, so tests can drive the expired-deadline path without waiting.
var SearchTimeout = 20 * time.Second

// rgRun is one bounded rg child. CommandContext kills it at the deadline and
// WaitDelay stops us hanging on a pipe a killed child still holds open (both
// loops here break out early, so the pipe is routinely left unread).
type rgRun struct {
	cmd     *exec.Cmd
	cancel  func()
	expired func() bool
}

func rgCmd(args ...string) *rgRun {
	ctx, cancel := context.WithTimeout(context.Background(), SearchTimeout)
	cmd := exec.CommandContext(ctx, "rg", args...)
	cmd.Cancel = func() error { return cmd.Process.Kill() }
	cmd.WaitDelay = 2 * time.Second
	cmd.Stderr = io.Discard
	return &rgRun{cmd: cmd, cancel: cancel, expired: func() bool { return ctx.Err() != nil }}
}

// ---------- Types (wire shapes) ----------

type Entry struct {
	Path   string `json:"path"`
	Name   string `json:"name"`
	Type   string `json:"type"`
	Size   int64  `json:"size"`
	Mtime  string `json:"mtime"`
	Sha256 string `json:"sha256,omitempty"`
}

type FileBody struct {
	Path   string `json:"path"`
	Text   string `json:"text"`
	Sha256 string `json:"sha256"`
	Mtime  string `json:"mtime"`
}

type WriteReq struct {
	Root   string `json:"root"`
	Path   string `json:"path"`
	Text   string `json:"text"`
	Sha256 string `json:"sha256,omitempty"`
	Mkdir  bool   `json:"mkdir,omitempty"`
}

type Hit struct {
	Path   string `json:"path"`
	Line   int    `json:"line"`
	Column int    `json:"column"`
	Text   string `json:"text"`
}

type SearchRes struct {
	Result       []Hit `json:"result"`
	LimitReached bool  `json:"limitReached"`
}

type FindRes struct {
	Paths []string `json:"paths"`
}

type WatchEvent struct {
	Op   string `json:"op"`
	Path string `json:"path"`
}

type WatchFrame struct {
	Type   string       `json:"type"`
	Root   string       `json:"root"`
	Events []WatchEvent `json:"events"`
}

// refuseRoot guards the destructive operations. "." is a legal path for the
// listing and stat routes (it means the root), so without this, rm
// {"path":".","recursive":true} was a one-call, no-CAS rm -rf of the entire
// authorized root — .git and the dotfiles included.
func refuseRoot(root, abs string) error {
	if filepath.Clean(abs) == filepath.Clean(root) {
		return fmt.Errorf("the root itself cannot be removed or renamed")
	}
	return nil
}

// ---------- Errors ----------

// ErrNeedBaseSha is returned when a regular file is moved without the hash
// that makes the move a compare-and-swap. It is a typed error so the route can
// answer 400 — the client omitted something it was given — rather than 500.
var ErrNeedBaseSha = errors.New("sha256 of the source is required to move a file")

// ConflictErr signals a CAS mismatch; routes_fs.go translates it to 409.
type ConflictErr struct {
	CurrentSha   string
	CurrentMtime string
}

func (e *ConflictErr) Error() string {
	return "conflict"
}

// ---------- Logic ----------

// MaxBytes is the one editing cap for the whole filesystem surface: read,
// write, and every hash that implies a readable file. api and changes alias
// it rather than restating 1<<20, so "what can the client actually read" has
// a single answer.
const MaxBytes = 1 << 20

// SensitiveNames are off-limits even inside an authorized root: never read,
// never written, never listed. Each spelling is listed literally rather than
// derived, so hiding ".env" does not silently hide "env" (or ".ssh" hide
// "ssh") at the other end of the shared rule — api's path resolver matches
// components against this same list, and the two must not drift.
var SensitiveNames = []string{
	"id_rsa", "id_ed25519", "id_dsa", "id_ecdsa",
	"env", ".env", "shadow", "passwd", "credentials", "netrc", ".git-credentials",
	".ssh", ".aws", ".gnupg",
}

// IsSensitiveName is exported for api, which refuses these in resolveEditPath.
func IsSensitiveName(name string) bool {
	lower := strings.ToLower(name)
	for _, s := range SensitiveNames {
		if lower == s {
			return true
		}
	}
	return false
}

// HashBytes is the sha256 the CAS works in, exported because api's v1 file
// editor and the proposed-change store must answer with exactly this hash and
// not a near-copy of it.
func HashBytes(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func hashBytes(b []byte) string { return HashBytes(b) }

// FmtMtime is how an mtime crosses the wire: nanosecond UTC RFC 3339. It was
// copy-pasted six times, and a change to it is a change to the contract.
func FmtMtime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000000Z") }

func BinarySniff(b []byte) bool {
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

func entryType(mode os.FileMode) string {
	switch {
	case mode.IsDir():
		return "dir"
	case mode&os.ModeSymlink != 0:
		return "symlink"
	case mode.IsRegular():
		return "file"
	default:
		return "other"
	}
}

func fileEntry(abs, rel string) (Entry, error) {
	// Use Lstat so we can classify symlinks; stat for the rest.
	li, err := os.Lstat(abs)
	if err != nil {
		return Entry{}, err
	}
	e := Entry{
		Path:  rel,
		Name:  filepath.Base(abs),
		Type:  entryType(li.Mode()),
		Size:  li.Size(),
		Mtime: FmtMtime(li.ModTime()),
	}
	if e.Type == "file" && li.Size() <= MaxBytes && !strings.HasPrefix(e.Name, ".") && !IsSensitiveName(e.Name) {
		// Hashed only when the client could actually read the file (§1 caps
		// read at 1 MiB — hashing a 2 GB artifact per directory refresh, per
		// window, is a memory DoS with no upside) and never for a dotfile:
		// the explorer needs the name and mtime of a .env, but a content hash
		// of a file read/stat refuses is a verify-the-guess oracle.
		if b, err := os.ReadFile(abs); err == nil {
			e.Sha256 = hashBytes(b)
		}
	}
	return e, nil
}

func Stat(abs, rel string) (Entry, error) {
	return fileEntry(abs, rel)
}

func Readdir(abs, rel string, includeHidden bool) ([]Entry, error) {
	des, err := os.ReadDir(abs)
	if err != nil {
		return nil, err
	}
	var entries []Entry
	for _, de := range des {
		name := de.Name()
		if !includeHidden && strings.HasPrefix(name, ".") {
			continue
		}
		if IsSensitiveName(name) {
			// read and stat refuse these, so listing them would leak which
			// secrets sit here and whether one changed.
			continue
		}
		childAbs := filepath.Join(abs, name)
		childRel := rel
		if childRel == "." {
			childRel = name
		} else {
			childRel = childRel + "/" + name
		}
		e, err := fileEntry(childAbs, childRel)
		if err != nil {
			continue
		}
		entries = append(entries, e)
	}
	// dirs first, then alpha
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Type == "dir" && entries[j].Type != "dir" {
			return true
		}
		if entries[j].Type == "dir" && entries[i].Type != "dir" {
			return false
		}
		return entries[i].Name < entries[j].Name
	})
	if len(entries) > 5000 {
		entries = entries[:5000]
	}
	return entries, nil
}

func Read(abs, rel string) (FileBody, error) {
	st, err := os.Stat(abs)
	if err != nil {
		return FileBody{}, err
	}
	if st.IsDir() {
		return FileBody{}, fmt.Errorf("path is a directory")
	}
	if st.Size() > MaxBytes {
		return FileBody{}, fmt.Errorf("file exceeds the 1 MiB cap")
	}
	b, err := os.ReadFile(abs)
	if err != nil {
		return FileBody{}, err
	}
	if BinarySniff(b) {
		return FileBody{}, fmt.Errorf("file is not editable text")
	}
	return FileBody{
		Path:   rel,
		Text:   string(b),
		Sha256: hashBytes(b),
		Mtime:  FmtMtime(st.ModTime()),
	}, nil
}

// Write performs atomic CAS write. Returns ConflictErr on mismatch.
// If the file exists and caller passes empty sha256 → conflict.
// If content is byte-identical → success without sha required.
// WriteFileAtomic writes content to full through a temp file in the same
// directory plus a rename, keeping an existing file's mode. It is the only way
// a daemon write reaches disk: api's v1 editor carried a near-copy of this
// block, which meant a fix to one had to be remembered for the other.
func WriteFileAtomic(full, content string) error {
	dir := filepath.Dir(full)
	tmp, err := os.CreateTemp(dir, ".pidux-write-*")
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

func Write(abs, rel, text, sha256 string, mkdir bool) (newSha, newMtime string, err error) {
	if len(text) > MaxBytes {
		return "", "", fmt.Errorf("content exceeds the 1 MiB cap")
	}
	curBytes, readErr := os.ReadFile(abs)
	exists := readErr == nil
	curSha := ""
	if exists {
		curSha = hashBytes(curBytes)
	}
	// CAS: existing file requires matching sha. Exception: byte-identical
	// content is an idempotent save and succeeds without a sha.
	if exists && curSha != sha256 {
		if sha256 == "" && string(curBytes) == text {
			// idempotent: same bytes, no sha needed — skip write entirely
			st, _ := os.Stat(abs)
			mt := ""
			if st != nil {
				mt = FmtMtime(st.ModTime())
			}
			return curSha, mt, nil
		}
		st, _ := os.Stat(abs)
		mt := ""
		if st != nil {
			mt = FmtMtime(st.ModTime())
		}
		return "", "", &ConflictErr{CurrentSha: curSha, CurrentMtime: mt}
	}
	dir := filepath.Dir(abs)
	if mkdir {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", "", err
		}
	}
	if err := WriteFileAtomic(abs, text); err != nil {
		return "", "", err
	}
	st, _ := os.Stat(abs)
	mt := ""
	if st != nil {
		mt = FmtMtime(st.ModTime())
	}
	return hashBytes([]byte(text)), mt, nil
}

func Rm(root, abs string, recursive bool) error {
	if err := refuseRoot(root, abs); err != nil {
		return err
	}
	if recursive {
		return os.RemoveAll(abs)
	}
	st, err := os.Lstat(abs)
	if err != nil {
		return err
	}
	if st.IsDir() {
		entries, err := os.ReadDir(abs)
		if err != nil {
			return err
		}
		if len(entries) > 0 {
			return fmt.Errorf("directory not empty")
		}
		return os.Remove(abs)
	}
	return os.Remove(abs)
}

// Rename moves fromAbs to toAbs. Two rules the first cut left out:
//
//   - It never overwrites. The destination name is reserved with O_EXCL
//     *before* the rename, because "Lstat then Rename" is a race in which the
//     file another tab saved a moment ago is silently replaced.
//   - When the caller supplies baseSha it is a compare-and-swap on the source,
//     exactly like Write (§1): a stale explorer tree must not be able to move
//     a file somebody has edited since they listed it.
//
// Directories carry no sha (there is no buffer to hash), so CAS applies to
// regular files only.
func Rename(root, fromAbs, toAbs, baseSha string) error {
	if err := refuseRoot(root, fromAbs); err != nil {
		return err
	}
	if err := refuseRoot(root, toAbs); err != nil {
		return err
	}
	st, err := os.Lstat(fromAbs)
	if err != nil {
		return fmt.Errorf("source does not exist")
	}
	if st.Mode().IsRegular() && baseSha == "" {
		// An absent sha has to mean "not checked", and for a move that is not
		// an option: a stale explorer tree (or a client that simply never
		// looked) would move a file somebody has open. Directories have no
		// buffer to hash and are exempt — that is what the flag on the client
		// helper exists for, rather than passing "".
		return ErrNeedBaseSha
	}
	if st.Mode().IsRegular() {
		buf, rerr := os.ReadFile(fromAbs)
		if rerr != nil {
			return fmt.Errorf("source does not exist")
		}
		if cur := hashBytes(buf); baseSha != "" && baseSha != cur {
			mt := ""
			if cst, cerr := os.Stat(fromAbs); cerr == nil {
				mt = FmtMtime(cst.ModTime())
			}
			return &ConflictErr{CurrentSha: cur, CurrentMtime: mt}
		}
		// Reserve the name so nothing can appear between check and rename.
		f, oerr := os.OpenFile(toAbs, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if oerr != nil {
			if os.IsExist(oerr) {
				return fmt.Errorf("destination already exists")
			}
			return oerr
		}
		f.Close()
		if rerr := os.Rename(fromAbs, toAbs); rerr != nil {
			os.Remove(toAbs) // undo the reservation, leave the destination alone
			return rerr
		}
		return nil
	}
	if _, err := os.Lstat(toAbs); err == nil {
		return fmt.Errorf("destination already exists")
	}
	return os.Rename(fromAbs, toAbs)
}

func Mkdir(abs string) error {
	return os.MkdirAll(abs, 0o755)
}

// Search shells out to rg --json and parses hits.
func Search(root, query string, isRegex bool, include string, max int) ([]Hit, bool, error) {
	if max <= 0 {
		max = 500
	}
	if max > 5000 {
		max = 5000
	}
	args := []string{"--json", "--max-count", fmt.Sprintf("%d", max)}
	if !isRegex {
		args = append(args, "--fixed-strings")
	}
	if include != "" {
		args = append(args, "--glob", include)
	}
	// Exclude hidden by default (rg does .git/node_modules already)
	args = append(args, "--no-hidden")
	args = append(args, "--", query, root)
	run := rgCmd(args...)
	defer run.cancel()
	cmd := run.cmd
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, err
	}
	if err := cmd.Start(); err != nil {
		return nil, false, err
	}
	var hits []Hit
	dec := json.NewDecoder(stdout)
	for {
		var msg struct {
			Type string `json:"type"`
			Data *struct {
				Path struct {
					Text string `json:"text"`
				} `json:"path"`
				LineNumber int                   `json:"line_number"`
				Lines      struct{ Text string } `json:"lines"`
				Submatches []struct {
					Start int `json:"start"`
					End   int `json:"end"`
				} `json:"submatches"`
			} `json:"data"`
		}
		if err := dec.Decode(&msg); err != nil {
			break
		}
		if msg.Type != "match" || msg.Data == nil {
			continue
		}
		relPath := strings.TrimPrefix(msg.Data.Path.Text, root+"/")
		col := 0
		if len(msg.Data.Submatches) > 0 {
			start := msg.Data.Submatches[0].Start
			if start > len(msg.Data.Lines.Text) {
				start = len(msg.Data.Lines.Text)
			}
			col = utf16Len(msg.Data.Lines.Text[:start])
		}
		hits = append(hits, Hit{
			Path:   relPath,
			Line:   msg.Data.LineNumber,
			Column: col,
			Text:   strings.TrimRight(msg.Data.Lines.Text, "\n"),
		})
		if len(hits) >= max {
			break
		}
	}
	cmd.Wait()
	if run.expired() {
		// Half a result set presented as a full one is worse than an error:
		// the IDE would render it as "these are all the matches".
		return nil, false, fmt.Errorf("search timed out after %v", SearchTimeout)
	}
	limitReached := len(hits) >= max
	return hits, limitReached, nil
}

// Find shells out to rg --files --glob.
func Find(root, query string, max int) ([]string, error) {
	if max <= 0 {
		max = 500
	}
	if max > 5000 {
		max = 5000
	}
	args := []string{"--files"}
	if query != "" {
		args = append(args, "--glob", query)
	}
	run := rgCmd(args...)
	defer run.cancel()
	cmd := run.cmd
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		if run.expired() {
			// A timeout is not "no files" — reporting an empty list would let
			// the IDE quietly conclude the workspace is empty.
			return nil, fmt.Errorf("find timed out after %v", SearchTimeout)
		}
		return nil, nil // rg's other non-zero exits (no matches) are an empty result
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	var paths []string
	for _, l := range lines {
		if l == "" {
			continue
		}
		paths = append(paths, filepath.ToSlash(l))
	}
	// rg's walker is parallel, so its order is whichever files came off the disk
	// first. Sorting BEFORE the cap is what makes the truncation a prefix rather
	// than a lottery: without it, a file that exists is simply missing from Quick
	// Open on a big tree, differently every time and with nothing said about it.
	sort.Strings(paths)
	if len(paths) > max {
		paths = paths[:max]
	}
	return paths, nil
}

// utf16Len counts UTF-16 code units in a Go string prefix (byte-safe by UTF-8 boundary).
func utf16Len(s string) int {
	return len(utf16.Encode([]rune(s)))
}
