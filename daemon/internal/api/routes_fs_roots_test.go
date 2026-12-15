package api

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
)

// Every fs call needs TWO things: the configured absolute root and a path
// under it. The client URI (pidux://server/<path>) carries one string, so
// without a way to ask which roots exist the client can only guess — and the
// guess it made was to send the same path twice, which resolveRoot rejects.
// This route is what removes the guess.
func TestFSRootsListsWhatIsConfigured(t *testing.T) {
	a := canon(t, t.TempDir())
	b := canon(t, t.TempDir())
	hs, _ := newFSTestServer(t, []string{a, b, "/does/not/exist/anymore"})

	code, body := fsDo(t, hs, "GET", "/api/fs/roots", nil)
	if code != 200 {
		t.Fatalf("GET /api/fs/roots = %d %s", code, body)
	}
	var res struct {
		Roots []struct {
			Path string `json:"path"`
			Name string `json:"name"`
		} `json:"roots"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	got := map[string]string{}
	for _, r := range res.Roots {
		got[r.Path] = r.Name
	}
	if len(got) != 3 {
		t.Fatalf("roots = %v, want all three configured entries", got)
	}
	if _, ok := got[a]; !ok {
		t.Errorf("configured root %q missing from %v", a, got)
	}
	if got[a] == "" {
		t.Errorf("root %q has no display name; the explorer needs one to label the tree", a)
	}
	// A root that vanished from disk still appears: the operator configured it,
	// and hiding it would make the daemon look broken rather than misconfigured.
	if _, ok := got["/does/not/exist/anymore"]; !ok {
		t.Errorf("unavailable root was hidden: %v", got)
	}
}

func TestFSRootsRequiresAuth(t *testing.T) {
	hs, _ := newFSTestServer(t, []string{t.TempDir()})
	req, _ := http.NewRequest("GET", hs.URL+"/api/fs/roots", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 401 && resp.StatusCode != 403 {
		t.Fatalf("unauthenticated /api/fs/roots = %d, want 401/403", resp.StatusCode)
	}
}

// TempDir can hand back a path behind a symlink; compare like the daemon does.
func canon(t *testing.T, p string) string {
	t.Helper()
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}
