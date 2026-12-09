package tts

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestEnqueueWorkerPrefetch drives the real prefetch path (Enqueue → worker
// → Speak → cache). The field failure it guards against: rw-*.txt narration
// files appeared but no .wav, with no error logged — a silent no-op is the
// worst possible failure mode for a background worker.
func TestEnqueueWorkerPrefetch(t *testing.T) {
	dir := t.TempDir()
	s := New(filepath.Join(dir, "tts.json"), filepath.Join(dir, "cache"))

	// Stub upstream: two canned wavs so the stitch path runs too.
	rt := &stubRT{fn: func(body string) ([]byte, error) { return fakeWav(320), nil }}
	s.client = &http.Client{Transport: rt}

	if err := s.Set(Config{Enabled: true, URL: "http://stub.invalid/v1/audio/speech", Speed: 1, CacheCount: 5}); err != nil {
		t.Fatal(err)
	}
	// rewrite stays off (no pi dependency in unit tests)
	long := "First sentence about speech. " + strings.Repeat("Another plain sentence here. ", 12)
	s.Enqueue(long)

	// worker: request + stitch is near-instant against the stub
	deadline := time.Now().Add(20 * time.Second)
	var wavs []string
	for time.Now().Before(deadline) {
		ents, _ := os.ReadDir(filepath.Join(dir, "cache"))
		for _, e := range ents {
			if strings.HasSuffix(e.Name(), ".wav") {
				wavs = append(wavs, e.Name())
			}
		}
		if len(wavs) > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(wavs) == 0 {
		t.Fatalf("worker produced no wav (upstream calls=%d)", len(rt.got))
	}
	if len(rt.got) < 2 {
		t.Errorf("expected long text to be chunked, upstream calls=%d", len(rt.got))
	}
	b, err := os.ReadFile(filepath.Join(dir, "cache", wavs[0]))
	if err != nil || len(b) < 44 || string(b[0:4]) != "RIFF" {
		t.Fatalf("cached wav not a riff: %v len=%d", err, len(b))
	}
}

// ── helpers ────────────────────────────────────────────────────────────────

type stubRT struct {
	mu  sync.Mutex
	got []string
	fn  func(body string) ([]byte, error)
}

func (r *stubRT) RoundTrip(req *http.Request) (*http.Response, error) {
	b, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	r.got = append(r.got, string(b))
	r.mu.Unlock()
	wav, err := r.fn(string(b))
	if err != nil {
		return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader("stub fail"))}, nil
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(wav))}, nil
}

// fakeWav builds a minimal canonical RIFF wav with n bytes of PCM.
func fakeWav(n int) []byte {
	fmtC := []byte{1, 0, 1, 0, 0x44, 0x1f, 0, 0, 0x44, 0x1f, 0, 0, 2, 0, 0x10, 0}
	u32 := func(v int) []byte {
		return []byte{byte(v), byte(v >> 8), byte(v >> 16), byte(v >> 24)}
	}
	out := []byte("RIFF")
	out = append(out, u32(36+len(fmtC)+n)...)
	out = append(out, []byte("WAVEfmt ")...)
	out = append(out, u32(len(fmtC))...)
	out = append(out, fmtC...)
	out = append(out, []byte("data")...)
	out = append(out, u32(n)...)
	out = append(out, make([]byte, n)...)
	return out
}
