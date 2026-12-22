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
	"net/url"
	"os"
	"os/exec"
	"path"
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

	// extract this platform's binary + the pi extensions into the executable's
	// directory (same filesystem → atomic rename install)
	exe, _ := os.Executable()
	dir := filepath.Dir(exe)
	binName := fmt.Sprintf("piduxd-linux-%s", runtime.GOARCH)
	su, err := stageTar(bytes.NewReader(tgz), dir, binName)
	if err != nil {
		writeErr(w, 502, err.Error())
		return
	}
	defer su.Cleanup()

	// validate the fresh binary actually runs and reports the expected
	// version — compare the numeric triple with/without the v prefix
	// (main-channel tags are "main", CI stamps versions unprefixed).
	wantVer := strings.TrimPrefix(st.Latest, "v")
	out, err := exec.Command(su.bin, "version").CombinedOutput()
	verOut := strings.TrimSpace(string(out))
	if err != nil || (!strings.Contains(verOut, "piduxd "+wantVer) && !strings.Contains(verOut, "piduxd v"+wantVer)) {
		writeErr(w, 502, fmt.Sprintf("new binary failed validation: %s (%v)", verOut, err))
		return
	}

	// install: atomic in-place replace; the running process keeps its inode
	if err := os.Rename(su.bin, exe); err != nil {
		writeErr(w, 500, "install: "+err.Error())
		return
	}
	// The extensions go in only once the new binary is installed: a daemon that
	// failed validation must not leave the device half-updated.
	extNote := ""
	if home, _ := os.UserHomeDir(); home != "" {
		if n, err := installExtensions(su, home); err != nil {
			// The daemon itself updated, so the device is usable; say plainly
			// that the extensions did not, rather than reporting success.
			log.Printf("self-update: binary installed, extensions NOT: %v", err)
			extNote = fmt.Sprintf("extension update failed: %v", err)
		} else if n > 0 {
			extNote = fmt.Sprintf("%d extensions updated", n)
		}
	}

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

// stagedUpdate is a release tarball unpacked into staging files: this
// platform's binary, plus every pi extension the release ships, keyed by the
// file name pi will load it under.
type stagedUpdate struct {
	bin  string
	exts map[string]string
}

func (s *stagedUpdate) Cleanup() {
	if s == nil {
		return
	}
	os.Remove(s.bin)
	for _, p := range s.exts {
		os.Remove(p)
	}
}

// stageTar unpacks the platform binary and the pi extensions.
//
// Split out of the handler because the entry matching is the part that was
// wrong: it looked for "extension/pidux.ts", a path release.yml has never
// produced (it packages pidux-extensions/*.ts), so the extension branch could
// not fire, and every in-app update installed a new daemon over the extensions
// the device already had while answering "extension updated". A device that
// self-updated therefore never received a NEW extension file at all — which is
// exactly how pidux-extensions/pidux-approval.ts (the involved-mode gate) would
// have shipped: to fresh installs only. Names are pinned by a test now.
func stageTar(r io.Reader, dir, binName string) (*stagedUpdate, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("tarball unreadable: %w", err)
	}
	defer gz.Close()

	su := &stagedUpdate{exts: map[string]string{}}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("tar unreadable: %w", err)
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		// Clean first: it collapses any "../" the entry tries to smuggle in,
		// and the parent-directory test below then cannot be fooled.
		slash := filepath.ToSlash(filepath.Clean(h.Name))
		if strings.HasPrefix(slash, "../") || slash == ".." || strings.HasPrefix(slash, "/") {
			continue
		}
		base := path.Base(slash)
		parent := path.Base(strings.TrimSuffix(slash, "/"+base))

		switch {
		case base == binName:
			if su.bin != "" {
				continue // first entry wins, as before
			}
			if err := stageTo(tr, dir, ".piduxd.update-", 64<<20, &su.bin, 0o755); err != nil {
				return nil, fmt.Errorf("stage binary: %w", err)
			}
		case parent == "pidux-extensions" && strings.HasSuffix(base, ".ts"):
			// pi loads every .ts in the extensions dir, so a stray test file in
			// a hand-built tarball would be executed by the agent.
			if strings.HasSuffix(base, ".test.ts") {
				continue
			}
			if _, dup := su.exts[base]; dup {
				continue
			}
			var staged string
			if err := stageTo(tr, dir, ".piduxd.ext-", 4<<20, &staged, 0o644); err != nil {
				return nil, fmt.Errorf("stage extension %s: %w", base, err)
			}
			su.exts[base] = staged
		}
	}
	if su.bin == "" {
		su.Cleanup()
		return nil, fmt.Errorf("tarball missing %s", binName)
	}
	return su, nil
}

// stageTo copies one tar entry into a fresh file in dir (same filesystem as
// the eventual install target) with a hard byte cap.
func stageTo(tr io.Reader, dir, prefix string, cap int64, out *string, mode os.FileMode) error {
	f, err := os.CreateTemp(dir, prefix+"*")
	if err != nil {
		return err
	}
	defer f.Close()
	n, err := io.Copy(f, io.LimitReader(tr, cap+1))
	if err != nil {
		os.Remove(f.Name())
		return err
	}
	if n > cap {
		os.Remove(f.Name())
		return fmt.Errorf("entry exceeds %d bytes", cap)
	}
	if err := f.Chmod(mode); err != nil {
		os.Remove(f.Name())
		return err
	}
	*out = f.Name()
	return nil
}

// installExtensions drops the release's extensions into the user's extension
// dir. Each write is staged beside the target and renamed over it: os.WriteFile
// would follow a symlink, and install.sh symlinks these files out of the repo
// on dev boxes — writing through one would overwrite source with the packaged
// copy, which is how a self-update could eat someone's working tree.
func installExtensions(su *stagedUpdate, home string) (int, error) {
	if su == nil || home == "" || len(su.exts) == 0 {
		return 0, nil
	}
	dst := filepath.Join(home, ".pi", "agent", "extensions")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return 0, err
	}
	n := 0
	for name, staged := range su.exts {
		// names came from a tarball; only a plain .ts file name is trustworthy
		if name != path.Base(name) || !strings.HasSuffix(name, ".ts") || strings.HasPrefix(name, ".") {
			continue
		}
		b, err := os.ReadFile(staged)
		if err != nil {
			return n, err
		}
		tmp := filepath.Join(dst, "."+name+".new")
		if err := os.WriteFile(tmp, b, 0o644); err != nil {
			return n, err
		}
		if err := os.Rename(tmp, filepath.Join(dst, name)); err != nil {
			os.Remove(tmp)
			return n, err
		}
		n++
	}
	return n, nil
}

// ─── the IDE's own update check ────────────────────────────────────────────
//
// The IDE is an 800 MB app a beta tester installs by hand, so "update" here
// means *tell them there is one and hand them the link* — there is no in-place
// upgrade of the app you are running. The check runs here rather than in the
// client for two reasons: the daemon already talks to GitHub for its own
// self-update (so this adds no new destination to a user's network profile), and
// one cached answer serves every window on the daemon instead of one call each.
//
// The build identity is a tiny build-info.json asset the publish step uploads
// next to the tarball. Version strings alone are useless here — the fork's
// product version only moves when vscode's does — so a compare on that would
// tell everyone they are up to date forever.

func updateIDERepo() string {
	if r := os.Getenv("PIDUX_IDE_REPO"); r != "" {
		return r
	}
	return "jbutlerdev/pidux-ide"
}

// updateBase is the GitHub API origin. It is overrideable because the e2e suite
// must be able to answer "is there a newer build?" deterministically, and a
// test that depends on GitHub's rate limits is a test that fails on Tuesdays.
func updateBase() string {
	if b := strings.TrimRight(os.Getenv("PIDUX_UPDATE_BASE"), "/"); b != "" {
		return b
	}
	return "https://api.github.com"
}

type ideBuild struct {
	Version    string `json:"version,omitempty"`
	Commit     string `json:"commit,omitempty"`
	Platform   string `json:"platform,omitempty"`
	Published  string `json:"publishedAt,omitempty"`
	URL        string `json:"url,omitempty"`
	ReleaseURL string `json:"releaseUrl,omitempty"`
	Reason     string `json:"reason,omitempty"`
	fetched    time.Time
}

var (
	ideMu     sync.Mutex
	ideCache  *ideBuild
	ideTTL    = 10 * time.Minute
	ideClient = &http.Client{Timeout: 20 * time.Second}
)

// githubGET is the shared shape for the two API calls this needs. A separate
// client with a real timeout: the self-update download uses ghClient()'s
// five-minute patience, and a *check* that hangs for five minutes would leave a
// user wondering whether the app is broken.
func githubGET(url string) ([]byte, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "piduxd")
	resp, err := ideClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("github said %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}

// downloadAllowed guards the link we hand to the user's browser. The release
// document arrives from a third party, so only GitHub's own hosts are trusted —
// plus the configured API origin, which is how the lab and the test suite get a
// local stub through the same code path production runs.
func downloadAllowed(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" {
		if b, err2 := url.Parse(updateBase()); err2 == nil && b.Host != "" {
			return u != nil && u.Host == b.Host
		}
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, suffix := range []string{"github.com", "githubusercontent.com"} {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return true
		}
	}
	return false
}

func fetchIDEBuild(force bool, platform string) (*ideBuild, error) {
	if platform == "" {
		platform = "linux-" + map[bool]string{true: "x64", false: "arm64"}[runtime.GOARCH == "amd64"]
	}
	ideMu.Lock()
	defer ideMu.Unlock()
	if ideCache != nil && !force && time.Since(ideCache.fetched) < ideTTL {
		cp := *ideCache
		return &cp, nil
	}
	body, err := githubGET(updateBase() + "/repos/" + updateIDERepo() + "/releases/tags/main")
	if err != nil {
		return nil, err
	}
	var rel struct {
		TagName string `json:"tag_name"`
		Name    string `json:"name"`
		HTMLURL string `json:"html_url"`
		Assets  []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(body, &rel); err != nil {
		return nil, fmt.Errorf("the release document was not json: %w", err)
	}
	out := &ideBuild{Platform: platform, ReleaseURL: rel.HTMLURL, fetched: time.Now()}
	var infoURL, tarURL string
	for _, a := range rel.Assets {
		switch {
		case a.Name == "build-info.json":
			infoURL = a.URL
		case strings.HasPrefix(a.Name, "pidux-ide-") && strings.HasSuffix(a.Name, "-"+platform+".tar.gz"):
			tarURL = a.URL
		}
	}
	if infoURL == "" {
		// No identity to compare. Say what is missing rather than reporting a
		// version match that would be an accident of the asset naming.
		out.Reason = "the rolling release carries no build-info.json asset, so there is no build to compare against — publish one from the Release workflow"
		ideCache = out
		cp := *out
		return &cp, nil
	}
	raw, err := githubGET(infoURL)
	if err != nil {
		return nil, fmt.Errorf("build-info.json could not be fetched: %w", err)
	}
	var info struct {
		Commit      string `json:"commit"`
		Version     string `json:"version"`
		Platform    string `json:"platform"`
		PublishedAt string `json:"publishedAt"`
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, fmt.Errorf("build-info.json was not json: %w", err)
	}
	out.Commit, out.Version, out.Published = info.Commit, info.Version, info.PublishedAt
	if info.Platform != "" {
		out.Platform = info.Platform
	}
	if tarURL == "" {
		out.Reason = "no " + platform + " build is published for this release"
	} else if !downloadAllowed(tarURL) {
		out.Reason = "refusing a download URL that is not https on github: " + tarURL
	} else {
		out.URL = tarURL
	}
	ideCache = out
	cp := *out
	return &cp, nil
}

func (s *Server) handleUpdateIDE(w http.ResponseWriter, r *http.Request) {
	b, err := fetchIDEBuild(r.URL.Query().Get("refresh") == "1", r.URL.Query().Get("platform"))
	if err != nil {
		// 200, not 500: "could not reach GitHub" is news the user is owed, and a
		// client that sees a server error cannot tell it from "no update exists".
		writeJSON(w, 200, map[string]any{"checkError": err.Error()})
		return
	}
	writeJSON(w, 200, b)
}
