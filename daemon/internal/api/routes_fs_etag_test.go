package api

// C3b: GET /api/fs/read must carry ETag and honour If-None-Match so the
// editor can cheaply poll without re-transferring unchanged file content.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// fsDoWithHeaders is fsDo but sends extra request headers and returns the
// response headers so callers can inspect ETag / Cache-Control etc.
func fsDoWithHeaders(t *testing.T, hs *httptest.Server, method, path string, body []byte, hdrs map[string]string) (int, http.Header, []byte) {
	t.Helper()
	var r *http.Request
	if body != nil {
		r, _ = http.NewRequest(method, hs.URL+path, bytes.NewReader(body))
	} else {
		r, _ = http.NewRequest(method, hs.URL+path, nil)
	}
	r.Header.Set("Authorization", "Bearer sekret")
	for k, v := range hdrs {
		r.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := new(bytes.Buffer)
	buf.ReadFrom(resp.Body)
	return resp.StatusCode, resp.Header, buf.Bytes()
}

func TestFSReadETag(t *testing.T) {
	root := t.TempDir()
	content := []byte("hello etag world\n")
	os.WriteFile(filepath.Join(root, "f.txt"), content, 0o644)
	hs, _ := newFSTestServer(t, []string{root})

	// First read to discover the sha from the body.
	code, _, body := fsDoWithHeaders(t, hs, "GET", "/api/fs/read?root="+root+"&path=f.txt", nil, nil)
	if code != 200 {
		t.Fatalf("precondition: %d %s", code, body)
	}
	var fb struct {
		Sha256 string `json:"sha256"`
	}
	if err := json.Unmarshal(body, &fb); err != nil || fb.Sha256 == "" {
		t.Fatalf("no sha in body: %s", body)
	}
	sha := fb.Sha256

	tests := []struct {
		name     string
		inm      string // If-None-Match value; empty means no header sent
		wantCode int
		wantETag bool // response must carry ETag header
		wantBody bool // response body must be non-empty
	}{
		{"ETag present on normal read", "", 200, true, true},
		{"exact match → 304", `"` + sha + `"`, 304, false, false},
		{"stale token → 200", `"deadbeef"`, 200, true, true},
		{"weak validator → 304", `W/"` + sha + `"`, 304, false, false},
		{"whitespace tolerated → 304", "  \"" + sha + "\"  ", 304, false, false},
		{"bare sha (no quotes) → 304", sha, 304, false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var hdrs map[string]string
			if tc.inm != "" {
				hdrs = map[string]string{"If-None-Match": tc.inm}
			}
			code, rhdr, rbody := fsDoWithHeaders(t, hs, "GET", "/api/fs/read?root="+root+"&path=f.txt", nil, hdrs)
			if code != tc.wantCode {
				t.Fatalf("code = %d, want %d (body=%s)", code, tc.wantCode, rbody)
			}
			if tc.wantETag {
				etag := rhdr.Get("ETag")
				if etag != `"`+sha+`"` {
					t.Errorf("ETag = %q, want %q", etag, `"`+sha+`"`)
				}
			}
			if !tc.wantBody && len(bytes.TrimSpace(rbody)) != 0 {
				t.Errorf("expected empty body, got %d bytes", len(rbody))
			}
			if tc.wantBody && len(rbody) == 0 {
				t.Error("expected non-empty body")
			}
		})
	}
}

func TestFSReadETagMissingFile(t *testing.T) {
	root := t.TempDir()
	hs, _ := newFSTestServer(t, []string{root})
	code, _, _ := fsDoWithHeaders(t, hs, "GET", "/api/fs/read?root="+root+"&path=nope.txt", nil, nil)
	if code != 404 {
		t.Fatalf("missing file: want 404, got %d", code)
	}
}

func TestFSReadETagUnauthenticated(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "f.txt"), []byte("x"), 0o644)
	hs, _ := newFSTestServer(t, []string{root})
	req, _ := http.NewRequest("GET", hs.URL+"/api/fs/read?root="+root+"&path=f.txt", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 401 && resp.StatusCode != 403 {
		t.Fatalf("unauthenticated: want 401/403, got %d", resp.StatusCode)
	}
}
