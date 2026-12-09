package tts

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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

	// Stub upstream: each chunk is 0.5 s of dead air, then 0.4 s of
	// "speech", then 0.8 s of dead air — exactly what Kokoro hands back.
	rt := &stubRT{fn: func(body string) ([]byte, error) { return fakeWav(), nil }}
	s.client = &http.Client{Transport: rt}

	if err := s.Set(Config{Enabled: true, URL: "http://stub.invalid/v1/audio/speech", Speed: 1, CacheCount: 5}); err != nil {
		t.Fatal(err)
	}
	// A sentence, an over-long run of words with NO internal punctuation
	// (forces a hard mid-sentence cut → seamless seam), and a final short
	// sentence (forces the punctuated seam). >180 chars guarantees chunking.
	long := "The daemon speaks now. " +
		strings.Repeat("independently synthesised sentences get stitched back together ", 5) +
		"Perfect."
	s.Enqueue(long)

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

	// The operator complaint: fake periods mid-sentence from engine
	// dead-air tails. Every chunk here carries 0.8 s of trailing silence
	// (19200 samples); the stitched output must not smuggle that through.
	_, pcm, ok := wavPCM(b)
	if !ok {
		t.Fatal("stitched output not a usable wav")
	}
	if maxRun := maxSilenceRunMs(pcm); maxRun > 300 {
		t.Errorf("stitched audio has a %dms silent run — engine dead air leaked into the seam", maxRun)
	}
	// Raw chunks would have been 3 × (0.5+0.4+0.8)s ≈ 5.1s of audio;
	// trimmed + deliberate gaps only should land far below that.
	if len(pcm)/2 > 24000*3 { // > 3 s at 24 kHz
		t.Errorf("stitched pcm too long (%d samples): trimming not applied?", len(pcm)/2)
	}
}

func TestTrimSilence(t *testing.T) {
	quiet := make([]byte, 24000*2) // 1 s of zeros
	loud := make([]byte, 2400)     // 100 ms of alternating full-scale-ish
	for i := 0; i+1 < len(loud); i += 2 {
		loud[i] = 0x00
		if (i/2)%2 == 0 {
			loud[i+1] = 0x7f
		} else {
			loud[i+1] = 0x80
		}
	}
	pcm := append(append(append([]byte{}, quiet...), loud...), quiet...)
	out, ok := TrimSilence(pcm)
	if !ok {
		t.Fatal("speech present but reported not ok")
	}
	if len(out) >= len(pcm)/4 {
		t.Fatalf("trim kept %d of %d bytes", len(out), len(pcm))
	}
	if len(out) < len(loud) {
		t.Fatalf("trim ate the speech: %d < %d", len(out), len(loud))
	}
	if _, ok := TrimSilence(make([]byte, 1000)); ok {
		t.Error("pure silence should report not ok")
	}
	// edgeFade keeps the span (no eaten onsets) and ramps the ends.
	ef := edgeFade(pcm)
	if len(ef) < len(loud) || len(ef) > len(out) {
		t.Fatalf("edgeFade span wrong: %d (span %d, loud %d)", len(ef), len(out), len(loud))
	}
	// The first and last sample of a faded chunk must be (near) silent —
	// that is what makes seams click-free.
	if v := int(int16(uint16(ef[0]) | uint16(ef[1])<<8)); v > 64 || v < -64 {
		t.Errorf("edgeFade did not ramp the head: %d", v)
	}
}

func TestCompressSilence(t *testing.T) {
	// loud 0.2s, silence 0.9s (engine artefact), loud 0.2s, silence 0.1s
	// (real prosody), loud 0.2s — all @24kHz s16le mono.
	loud := func(ms int) []byte {
		b := make([]byte, 24*ms*2*2/2)
		for i := 0; i+1 < len(b); i += 2 {
			b[i], b[i+1] = 0x00, 0x40
		}
		return b
	}
	quiet := func(ms int) []byte { return make([]byte, 24*ms*2) }
	var pcm []byte
	for _, seg := range [][]byte{loud(200), quiet(900), loud(200), quiet(100), loud(200)} {
		pcm = append(pcm, seg...)
	}

	out := CompressSilence(pcm)
	if maxRun := maxSilenceRunMs(out); maxRun > 200 {
		t.Errorf("900ms artefact compressed to only %dms", maxRun)
	}
	// total should have lost ~750ms but kept the short pause + speech
	if want := (200 + 150 + 200 + 100 + 200) * 24; len(out)/2 > want+2400 {
		t.Errorf("compressed too little: %d samples, want ~%d", len(out)/2, want)
	}
}

func TestSpeakDeduplicatesConcurrentRequests(t *testing.T) {
	// The operator scenario: prefetch worker mid-synthesis while the
	// user taps the speaker on the SAME reply. Two Speak calls (one with
	// raw markdown, one pre-stripped — the two real entry points) must
	// produce exactly one pipeline run, not two competing ones.
	dir := t.TempDir()
	s := New(filepath.Join(dir, "t.json"), filepath.Join(dir, "cache"))
	var calls int32
	rt := &stubRT{fn: func(body string) ([]byte, error) {
		atomic.AddInt32(&calls, 1)
		time.Sleep(150 * time.Millisecond) // hold the flight open
		return fakeWav(), nil
	}}
	s.client = &http.Client{Transport: rt}
	if err := s.Set(Config{Enabled: true, URL: "http://stub.invalid/x", Speed: 1}); err != nil {
		t.Fatal(err)
	}
	md := "**Bold claim** about the daemon. `code` and prose combine in one reply."
	var wg sync.WaitGroup
	var b1, b2 []byte
	var e1, e2 error
	wg.Add(2)
	go func() { defer wg.Done(); b1, e1 = s.Speak(md, false, 1) }()        // worker path (raw md)
	go func() { defer wg.Done(); b2, e2 = s.Speak(Plain(md), false, 1) }() // app path (pre-stripped)
	wg.Wait()
	if e1 != nil || e2 != nil {
		t.Fatalf("speak failed: %v / %v", e1, e2)
	}
	if !bytes.Equal(b1, b2) || len(b1) < 44 {
		t.Fatal("joiner got different bytes than the owner")
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("concurrent identical speaks hit the engine %d times; flight dedup broken", n)
	}
}

func TestGapAfter(t *testing.T) {
	if gapAfter("Great, got it.") != 90 {
		t.Error("sentence end should pause")
	}
	if gapAfter(`ends with a quote,"`) != 45 {
		t.Error("comma should pause briefly, quotes and all")
	}
	if gapAfter("cut right here mid") != 0 {
		t.Error("mid-sentence seam must glue seamlessly")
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

// fakeWav: 0.5 s leading dead air, 0.4 s of square "speech", 0.8 s trailing.
func fakeWav() []byte {
	fmtC := []byte{1, 0, 1, 0, 0x44, 0x1f, 0, 0, 0x44, 0x1f, 0, 0, 2, 0, 0x10, 0}
	lead := make([]byte, 24000*2/2)        // 0.5 s
	talk := make([]byte, 24000*2*400/1000) // 0.4 s
	tail := make([]byte, 24000*2*800/1000) // 0.8 s
	for i := 0; i < len(talk); i += 2 {
		if (i/2)%2 == 0 {
			talk[i] = 0x00
			talk[i+1] = 0x40
		} else {
			talk[i] = 0x00
			talk[i+1] = 0xC0
		}
	}
	pcm := append(append(lead, talk...), tail...)
	u32 := func(v int) []byte {
		return []byte{byte(v), byte(v >> 8), byte(v >> 16), byte(v >> 24)}
	}
	out := []byte("RIFF")
	out = append(out, u32(36+len(fmtC)+len(pcm))...)
	out = append(out, []byte("WAVEfmt ")...)
	out = append(out, u32(len(fmtC))...)
	out = append(out, fmtC...)
	out = append(out, []byte("data")...)
	out = append(out, u32(len(pcm))...)
	return append(out, pcm...)
}

// maxSilenceRunMs returns the longest run of near-zero samples, in ms.
func maxSilenceRunMs(pcm []byte) int {
	best, cur := 0, 0
	for i := 0; i+1 < len(pcm); i += 2 {
		v := int(int16(uint16(pcm[i]) | uint16(pcm[i+1])<<8))
		if v < 0 {
			v = -v
		}
		if v < 2000 {
			cur++
		} else {
			if cur > best {
				best = cur
			}
			cur = 0
		}
	}
	if cur > best {
		best = cur
	}
	return best * 1000 / 24000
}
