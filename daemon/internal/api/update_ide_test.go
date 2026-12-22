package api

// GET /api/update/ide — "is there a newer pidux-ide than the one I am running?"
//
// The daemon answers this rather than the client because the daemon already
// talks to GitHub for its own self-update (same host, same cache discipline,
// same User-Agent), and because a beta tester's IDE should not acquire a second
// outbound destination that nobody configured. The IDE's build identity comes
// from a small `build-info.json` asset the publish step uploads next to the
// tarball; without it there is nothing honest to compare, and the route says so
// instead of guessing from a version string that never changes.
//
// A failed check is a 200 with `checkError`, exactly like /api/update/status:
// "could not reach GitHub" is news for the user, not a server fault, and a
// client that cannot tell those apart shows a scary error for a laptop with no
// network.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const buildInfo = `{"commit":"a1b2c3d4e5f60718293a4b5c6d7e8f9012345678","version":"1.152.0","platform":"linux-x64","publishedAt":"2026-12-19T20:00:05Z"}`

// ghStub serves the two GitHub shapes this route needs. `release` is built with
// the stub's own URL in hand, because GitHub's asset documents carry absolute
// download URLs and the test has to point at itself.
func ghStub(t *testing.T, release func(base string) string, assets map[string]string) (*httptest.Server, *int) {
	t.Helper()
	hits := 0
	mux := http.NewServeMux()
	var hs *httptest.Server
	mux.HandleFunc("/repos/", func(w http.ResponseWriter, r *http.Request) {
		hits++
		if release == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(release(hs.URL)))
	})
	for name, body := range assets {
		b := body
		mux.HandleFunc("/dl/"+name, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(b))
		})
	}
	hs = httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	return hs, &hits
}

// getIDE asks the *daemon* (not the GitHub stub) about an IDE update. `gh` is
// the stub the daemon has been pointed at by withStub; `daemon` is a real Server
// over a throwaway db, so the route table and the token gate are exercised too.
func getIDE(t *testing.T, daemonURL, path string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest("GET", daemonURL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer sekret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("body was not JSON: %v", err)
	}
	return resp.StatusCode, out
}

// ideSetup wires a GitHub stub to a real daemon and returns the daemon's URL.
func ideSetup(t *testing.T, release func(base string) string, assets map[string]string) (string, *int) {
	t.Helper()
	gh, hits := ghStub(t, release, assets)
	t.Setenv("PIDUX_UPDATE_BASE", gh.URL)
	t.Setenv("PIDUX_IDE_REPO", "o/r")
	// The cache is deliberately process-wide (that is the point of it), so each
	// test has to start from an empty one or it asserts on its neighbour's answer.
	ideMu.Lock()
	ideCache = nil
	ideMu.Unlock()
	daemon, _ := newTestServer(t)
	return daemon.URL, hits
}

// rollingRelease is GitHub's rolling-release document: one tarball asset whose
// download URL is the real github.com one (that is what the user is sent to),
// plus the tiny build-info.json asset this route reads.
func rollingRelease(base string) string {
	return `{"tag_name":"main","name":"pidux-ide main (rolling build)","html_url":"https://github.com/o/r/releases/tag/main",` +
		`"published_at":"2026-12-19T20:00:00Z","assets":[` +
		`{"name":"pidux-ide-1.152.0-linux-x64.tar.gz","size":832000000,"browser_download_url":"https://github.com/o/r/releases/download/main/pidux-ide-1.152.0-linux-x64.tar.gz"},` +
		`{"name":"build-info.json","size":120,"browser_download_url":"` + base + `/dl/build-info.json"}]}`
}

func TestUpdateIDEReadsTheBuildInfoAsset(t *testing.T) {
	daemon, _ := ideSetup(t, rollingRelease, map[string]string{"build-info.json": buildInfo})
	code, out := getIDE(t, daemon, "/api/update/ide?platform=linux-x64")
	if code != 200 {
		t.Fatalf("status %d (%v)", code, out)
	}
	if out["commit"] != "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678" {
		t.Errorf("commit = %v, want the sha build-info.json carried — without it no client can tell old from new", out["commit"])
	}
	if out["version"] != "1.152.0" {
		t.Errorf("version = %v, want the version build-info.json carried", out["version"])
	}
	if out["url"] != "https://github.com/o/r/releases/download/main/pidux-ide-1.152.0-linux-x64.tar.gz" {
		t.Errorf("url = %v, want the tarball the user downloads, not the release page", out["url"])
	}
	if out["publishedAt"] != "2026-12-19T20:00:05Z" {
		t.Errorf("publishedAt = %v, want the build's own time so the notice can say how new it is", out["publishedAt"])
	}
}

// A rolling release published without build-info.json is the likely state of the
// world right now (older publishes). The honest answer is "I cannot tell", not a
// version comparison against a number that never changes.
func TestUpdateIDEWithoutBuildInfoSaysItCannotTell(t *testing.T) {
	daemon, _ := ideSetup(t, func(base string) string { return `{"tag_name":"main","name":"pidux-ide main","assets":[]}` }, nil)
	code, out := getIDE(t, daemon, "/api/update/ide?platform=linux-x64")
	if code != 200 {
		t.Fatalf("status %d, want 200 — not having the information is not a server fault", code)
	}
	if c, _ := out["commit"].(string); c != "" {
		t.Errorf("invented a commit out of a release with no build-info.json: %q", c)
	}
	why, _ := out["reason"].(string)
	check, _ := out["checkError"].(string)
	if !strings.Contains(strings.ToLower(why+check), "build-info") {
		t.Errorf("the answer should name what is missing so a maintainer fixes the publish, got reason=%q checkError=%q", why, check)
	}
}

func TestUpdateIDEGitHubUnreachableIsNotA500(t *testing.T) {
	daemon, _ := ideSetup(t, nil, nil) // every /repos/ call 404s
	code, out := getIDE(t, daemon, "/api/update/ide?platform=linux-x64")
	if code != 200 {
		t.Fatalf("status %d, want 200 with checkError", code)
	}
	check, _ := out["checkError"].(string)
	if check == "" {
		t.Error("a failed check must carry a reason; a client that sees only silence says \"no updates\"")
	}
}

// The download URL is handed to the user's browser, and the release document
// comes from a third party. A non-https download URL is refused outright — the
// same rule the daemon enforces on its own binary download.
func TestUpdateIDERefusesANonHTTPSDownloadURL(t *testing.T) {
	daemon, _ := ideSetup(t, func(base string) string {
		return `{"tag_name":"main","name":"pidux-ide main","assets":[
			{"name":"pidux-ide-1.152.0-linux-x64.tar.gz","browser_download_url":"http://evil.example/pidux-ide.tar.gz"},
			{"name":"build-info.json","browser_download_url":"` + base + `/dl/build-info.json"}]}`
	}, map[string]string{"build-info.json": buildInfo})
	_, out := getIDE(t, daemon, "/api/update/ide?platform=linux-x64")
	if url, ok := out["url"].(string); ok && url != "" {
		t.Errorf("offered a plain-http download URL to the user's browser: %q", url)
	}
	why, _ := out["reason"].(string)
	check, _ := out["checkError"].(string)
	if !strings.Contains(strings.ToLower(why+check), "refus") {
		t.Errorf("the refusal has to be explained, got reason=%q checkError=%q", why, check)
	}
}

// Two windows on one daemon is the normal case, and a check is a call to
// someone else's rate-limited API. The cache is the difference between one call
// and one per window per start — and `refresh=1` is the escape hatch, or a user
// who just published waits out the TTL wondering whether it worked.
func TestUpdateIDECachesAndRefreshes(t *testing.T) {
	daemon, hits := ideSetup(t, rollingRelease, map[string]string{"build-info.json": buildInfo})
	getIDE(t, daemon, "/api/update/ide?platform=linux-x64")
	first := *hits
	getIDE(t, daemon, "/api/update/ide?platform=linux-x64")
	if *hits != first {
		t.Errorf("the second call hit GitHub again (%d → %d)", first, *hits)
	}
	getIDE(t, daemon, "/api/update/ide?platform=linux-x64&refresh=1")
	if *hits == first {
		t.Error("refresh=1 must actually re-check")
	}
}

func TestUpdateIDERequiresTheToken(t *testing.T) {
	daemon, _ := ideSetup(t, rollingRelease, map[string]string{"build-info.json": buildInfo})
	resp, err := http.Get(daemon + "/api/update/ide")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status %d, want 401 — an anonymous caller should not learn what we serve", resp.StatusCode)
	}
}
