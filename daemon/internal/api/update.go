package api

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jbutlerdev/pidux/daemon/internal/config"
)

// Self-update: pull the official daemon release for this platform from the
// GitHub repo, validate it, swap the binary, refresh the bundled pi
// extension, and exit(0)-via-SIGTERM so the supervisor (systemd
// Restart=always) starts the new version. Only ever installs the *latest*
// tagged release the daemon itself discovered — no arbitrary URLs.

func updateRepo() string {
	if r := os.Getenv("PIDUX_REPO"); r != "" {
		return r
	}
	return "jbutlerdev/pidux"
}

type updateStatus struct {
	Current   string `json:"current"`
	Latest    string `json:"latest"`
	Available bool   `json:"available"`
	URL       string `json:"url,omitempty"`
	Supported bool   `json:"supported"`
	Reason    string `json:"reason,omitempty"`
	Tag       string `json:"tag,omitempty"`
	Channel   string `json:"channel,omitempty"`
	fetched   time.Time
}

var (
	updMu    sync.Mutex
	updCache = map[string]*updateStatus{} // by channel
)

const updCacheTTL = 10 * time.Minute

var versionRE = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)`)
var anyVersionRE = regexp.MustCompile(`v?(\d+\.\d+\.\d+)`)

// parseVersion extracts the numeric triple from "v1.5.2-3df35a9-dirty".
func parseVersion(s string) [3]int {
	m := versionRE.FindStringSubmatch(strings.TrimSpace(s))
	var v [3]int
	if m != nil {
		v[0], _ = strconv.Atoi(m[1])
		v[1], _ = strconv.Atoi(m[2])
		v[2], _ = strconv.Atoi(m[3])
	}
	return v
}

func versionGreater(a, b string) bool {
	pa, pb := parseVersion(a), parseVersion(b)
	for i := range pa {
		if pa[i] != pb[i] {
			return pa[i] > pb[i]
		}
	}
	return false
}

func supervised() bool {
	// Precise question: "if I exit, will systemd bring me back?" — true only
	// if this PID is the MainPID of the service we sit in. Looser checks
	// (env markers, ppid==1) misfire for daemons spawned *by* the service,
	// which inherit both its cgroup and its environment.
	// debug escape hatch for non-systemd supervisors (s6, runit, docker
	// healthcheck loops): self-update will SIGTERM itself and expect the
	// caller to restart it — the operator opts in deliberately.
	if os.Getenv("PIDUX_DEBUG_ASSUME_SUPERVISED") == "1" {
		return true
	}
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return false
	}
	unit := ""
	for _, line := range strings.Split(string(b), "\n") {
		if i := strings.LastIndex(line, "/"); i >= 0 {
			if name := line[i+1:]; strings.HasSuffix(name, ".service") {
				unit = name
				break
			}
		}
	}
	if unit == "" {
		return false
	}
	for _, args := range [][]string{
		{"systemctl", "show", unit, "--property=MainPID", "--value"},
		{"systemctl", "--user", "show", unit, "--property=MainPID", "--value"},
	} {
		out, err := exec.Command(args[0], args[1:]...).Output()
		if err != nil {
			continue
		}
		if n, e := strconv.Atoi(strings.TrimSpace(string(out))); e == nil && n == os.Getpid() {
			return true
		}
	}
	return false
}

// applyable reports whether self-update can work in this environment.
func applyable() (bool, string) {
	if runtime.GOOS != "linux" || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		return false, fmt.Sprintf("no official builds for %s/%s — update manually", runtime.GOOS, runtime.GOARCH)
	}
	if !supervised() {
		return false, "daemon is not running under a supervisor (systemd) — restart manually after updating"
	}
	if _, err := os.Executable(); err != nil {
		return false, "cannot locate own binary: " + err.Error()
	}
	return true, ""
}

func ghClient() *http.Client { return &http.Client{Timeout: 5 * time.Minute} }

// fetchLatest asks GitHub for the newest tagged release and merges it into
// the cached status (which carries the live current version).
func fetchLatest(force bool, channel string) (*updateStatus, error) {
	if channel != "main" {
		channel = "releases"
	}
	updMu.Lock()
	defer updMu.Unlock()
	cur := config.Version
	if c := updCache[channel]; c != nil && !force && time.Since(c.fetched) < updCacheTTL {
		cc := *c
		cc.Current = cur
		cc.Available = versionGreater(cc.Latest, cur)
		updCache[channel] = &cc
		return &cc, nil
	}

	url := "https://api.github.com/repos/" + updateRepo() + "/releases/latest"
	if channel == "main" {
		// rolling prerelease: tag "main"; its version lives in the release
		// name ("pidux main v1.5.40 (rolling build)") — CI publishes it.
		url = "https://api.github.com/repos/" + updateRepo() + "/releases/tags/main"
	}
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "piduxd")
	resp, err := ghClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("github said %d", resp.StatusCode)
	}
	var rel struct {
		TagName string `json:"tag_name"`
		Name    string `json:"name"`
		Body    string `json:"body"`
		HTMLURL string `json:"html_url"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&rel); err != nil {
		return nil, err
	}
	if rel.TagName == "" {
		return nil, fmt.Errorf("no latest release found")
	}
	version, tag := rel.TagName, rel.TagName
	if channel == "main" {
		m := anyVersionRE.FindStringSubmatch(rel.Name)
		if m == nil {
			m = anyVersionRE.FindStringSubmatch(rel.Body)
		}
		if m == nil {
			// rolling release published without a version in its name —
			// never offer an update we cannot version-compare
			version = "0.0.0"
		} else {
			version = m[1]
		}
		tag = "main"
	}
	st := &updateStatus{
		Current: cur, Latest: version, Tag: tag, Channel: channel,
		Available: versionGreater(version, cur),
		URL:       rel.HTMLURL, fetched: time.Now(),
	}
	st.Supported, st.Reason = applyable()
	updCache[channel] = st
	cp := *st
	return &cp, nil
}

func (s *Server) handleUpdateStatus(w http.ResponseWriter, r *http.Request) {
	st, err := fetchLatest(r.URL.Query().Get("refresh") == "1",
		r.URL.Query().Get("channel"))
	if err != nil {
		// still tell the client what we run, plus the check error
		writeJSON(w, 200, map[string]any{
			"current": config.Version, "checkError": err.Error(),
			"supported": func() bool { ok, _ := applyable(); return ok }(),
		})
		return
	}
	writeJSON(w, 200, st)
}

// handleUpdateApply downloads the latest release tarball, swaps in the
// matching platform binary, refreshes the pi extension copy, and SIGTERMs
// itself so systemd restarts the new version.
func (s *Server) handleUpdateApply(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Version string `json:"version"`
		Channel string `json:"channel"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	st, err := fetchLatest(true, req.Channel)
	if err != nil {
		writeErr(w, 502, "update check failed: "+err.Error())
		return
	}
	if req.Version != "" && req.Version != st.Latest {
		writeErr(w, 400, fmt.Sprintf("only the latest release (%s) can be installed; got %q", st.Latest, req.Version))
		return
	}
	if !st.Available {
		writeErr(w, 409, "already on the latest release ("+st.Current+")")
		return
	}
	if ok, why := applyable(); !ok {
		writeErr(w, 409, why)
		return
	}

	// locate the tarball asset for this tag
	tag := st.Tag
	if tag == "" {
		tag = st.Latest
	}
	resp, err := func() (*http.Response, error) {
		rq, _ := http.NewRequest("GET", "https://api.github.com/repos/"+updateRepo()+"/releases/tags/"+tag, nil)
		rq.Header.Set("User-Agent", "piduxd")
		return ghClient().Do(rq)
	}()
	if err != nil {
		writeErr(w, 502, "release lookup failed: "+err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		writeErr(w, 502, fmt.Sprintf("release lookup said %d", resp.StatusCode))
		return
	}
	var rel struct {
		Assets []struct {
			Name               string `json:"name"`
			BrowserDownloadURL string `json:"browser_download_url"`
			Size               int64  `json:"size"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&rel); err != nil {
		writeErr(w, 502, "release decode failed: "+err.Error())
		return
	}
	wanted := fmt.Sprintf("piduxd-%s.tar.gz", tag)
	asset, assetURL, assetSize := "", "", int64(0)
	for _, a := range rel.Assets {
		if a.Name == wanted {
			asset, assetURL, assetSize = a.Name, a.BrowserDownloadURL, a.Size
		}
	}
	if asset == "" {
		writeErr(w, 502, fmt.Sprintf("release %s has no %s", tag, wanted))
		return
	}
	if !strings.HasPrefix(assetURL, "https://github.com/") && !strings.HasPrefix(assetURL, "https://objects.githubusercontent.com/") {
		writeErr(w, 502, "refusing non-github download URL")
		return
	}

	// download (bounded)
	dresp, err := func() (*http.Response, error) {
		rq, _ := http.NewRequest("GET", assetURL, nil)
		rq.Header.Set("User-Agent", "piduxd")
		return ghClient().Do(rq)
	}()
	if err != nil {
		writeErr(w, 502, "download failed: "+err.Error())
		return
	}
	defer dresp.Body.Close()
	if dresp.StatusCode != 200 {
		writeErr(w, 502, fmt.Sprintf("download said %d", dresp.StatusCode))
		return
	}
	limit := int64(64 << 20)
	if assetSize > 0 && assetSize < limit {
		limit = assetSize + (1 << 20)
	}
	tgz, err := io.ReadAll(io.LimitReader(dresp.Body, limit))
	if err != nil {
		writeErr(w, 502, "download truncated: "+err.Error())
		return
	}

	// extract this platform's binary + the extension into the executable's
	// directory (same filesystem → atomic rename install)
	exe, _ := os.Executable()
	dir := filepath.Dir(exe)
	binName := fmt.Sprintf("piduxd-linux-%s", runtime.GOARCH)
	extName := "extension/pidux.ts"
	tmpBin := filepath.Join(dir, ".piduxd.update-"+strconv.Itoa(os.Getpid()))
	tmpExt := filepath.Join(dir, ".piduxd.ext-"+strconv.Itoa(os.Getpid()))
	defer func() { os.Remove(tmpBin); os.Remove(tmpExt) }()

	gz, err := gzip.NewReader(bytes.NewReader(tgz))
	if err != nil {
		writeErr(w, 502, "tarball unreadable: "+err.Error())
		return
	}
	defer gz.Close()
	gotBin, gotExt := false, false
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			writeErr(w, 502, "tar unreadable: "+err.Error())
			return
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		name := filepath.Clean(h.Name)
		if strings.HasPrefix(name, "..") || filepath.IsAbs(name) {
			continue
		}
		switch {
		case strings.HasSuffix(name, "/"+binName) || name == "bin/"+binName || name == binName:
			if gotBin {
				continue
			}
			f, err := os.OpenFile(tmpBin, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
			if err != nil {
				writeErr(w, 500, "stage binary: "+err.Error())
				return
			}
			if _, err := io.Copy(f, io.LimitReader(tr, 64<<20)); err != nil {
				f.Close()
				writeErr(w, 502, "extract binary: "+err.Error())
				return
			}
			f.Close()
			gotBin = true
		case strings.HasSuffix(name, "/"+extName) || name == extName:
			if gotExt {
				continue
			}
			f, err := os.OpenFile(tmpExt, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
			if err == nil {
				if _, err := io.Copy(f, io.LimitReader(tr, 4<<20)); err == nil {
					gotExt = true
				}
				f.Close()
			}
		}
		if gotBin {
			// keep reading a bit for the extension, but stop once both are in
			if gotExt {
				break
			}
		}
	}
	if !gotBin {
		writeErr(w, 502, "tarball missing "+binName)
		return
	}

	// validate the fresh binary actually runs and reports the expected
	// version — compare the numeric triple with/without the v prefix
	// (main-channel tags are "main", CI stamps versions unprefixed).
	wantVer := strings.TrimPrefix(st.Latest, "v")
	out, err := exec.Command(tmpBin, "version").CombinedOutput()
	verOut := strings.TrimSpace(string(out))
	if err != nil || (!strings.Contains(verOut, "piduxd "+wantVer) && !strings.Contains(verOut, "piduxd v"+wantVer)) {
		writeErr(w, 502, fmt.Sprintf("new binary failed validation: %s (%v)", verOut, err))
		return
	}

	// install: atomic in-place replace; the running process keeps its inode
	if err := os.Rename(tmpBin, exe); err != nil {
		writeErr(w, 500, "install: "+err.Error())
		return
	}
	extNote := ""
	if gotExt {
		home, _ := os.UserHomeDir()
		if home != "" {
			dst := filepath.Join(home, ".pi", "agent", "extensions")
			if err := os.MkdirAll(dst, 0o755); err == nil {
				if err := copyFile(tmpExt, filepath.Join(dst, "pidux.ts"), 0o644); err == nil {
					extNote = "extension updated"
				}
			}
		}
	}
	os.Remove(tmpExt)

	log.Printf("self-update: %s -> %s installed; restarting", config.Version, tag)
	writeJSON(w, 200, map[string]any{"ok": true, "from": config.Version, "to": tag, "extension": extNote})
	// respond first, then exit gracefully — the supervisor restarts us
	// (RestartSec=3) and hosted sessions auto-resume. Drain first: an
	// agent turn may be mid-flight (possibly the very session that
	// triggered this update via the app); killing it produces the
	// zombie-session dance. Bounded so a stuck dialog can't block the
	// update forever.
	go func() {
		deadline := time.Now().Add(10 * time.Minute)
		for s.hosted.RunningCount() > 0 && time.Now().Before(deadline) {
			time.Sleep(2 * time.Second)
		}
		time.Sleep(500 * time.Millisecond)
		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
	}()
}

func copyFile(src, dst string, mode os.FileMode) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, b, mode)
}
