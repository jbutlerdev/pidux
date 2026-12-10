// Package tts turns assistant replies into speech on the SERVER, so the
// experience is identical across every device: one upstream TTS endpoint
// (OpenAI-style /v1/audio/speech, e.g. the lab Kokoro CT), one on-disk
// audio cache, one prefetch worker — and the upstream token never leaves
// the host. The apps only ever talk to piduxd (POST /api/tts/speak);
// previously each device held its own URL/token and synthesised (and
// cached) independently, which meant configuring the phone did nothing for
// the tablet and every reinstall silently forgot everything.
package tts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Config is the server-side TTS configuration (persisted as tts.json next
// to the database; edited from Settings → Voice in any app).
type Config struct {
	Enabled bool    `json:"enabled"`
	URL     string  `json:"url"`   // full speech endpoint, e.g. http://10.10.199.51:8000/v1/audio/speech
	Token   string  `json:"token"` // upstream bearer; never returned to clients
	Voice   string  `json:"voice"` // empty = server default (Kokoro 400s on unknown voices)
	Speed   float64 `json:"speed"`
	Rewrite bool    `json:"rewrite"` // narrate via pi one-shot before speaking
	// RewritePrompt empty = built-in narrationInstructions.
	RewritePrompt string `json:"rewritePrompt"`
	Prefetch      bool   `json:"prefetch"`   // synthesise replies as they land
	CacheCount    int    `json:"cacheCount"` // per-session keep hint (cache pruning)
	// Voice calls (app CallScreen) switch the session to this model for
	// the duration of the call — a faster model keeps the conversation
	// responsive. Empty = keep the session's current model. The app
	// restores the previous model on hang-up.
	VoiceProvider string `json:"voiceProvider,omitempty"`
	VoiceModel    string `json:"voiceModel,omitempty"`
}

// DefaultConfig: prefetch on by default — the whole point of moving TTS
// server-side is that it just works everywhere without per-device setup.
func DefaultConfig() Config {
	return Config{Speed: 1, CacheCount: 5, Prefetch: true}
}

type Service struct {
	path     string // tts.json
	cacheDir string

	mu     sync.RWMutex
	cfg    Config
	client *http.Client
	queue  chan string
	once   sync.Once

	// in-flight syntheses by cache key: a speaker tap that lands while
	// the prefetch worker is mid-synthesis of the SAME reply joins that
	// job instead of paying for a second rewrite + second round of chunk
	// requests. Without this the two paths duplicated each other under
	// exactly the situation that matters — user taps a reply seconds
	// after it lands, before the worker has finished.
	flightMu sync.Mutex
	flying   map[string]*flight
}

type flight struct {
	wg   sync.WaitGroup
	data []byte
	err  error
}

// New loads (or initialises) the config and prepares the cache dir. The
// prefetch worker starts lazily on the first Enqueue.
func New(path, cacheDir string) *Service {
	s := &Service{
		path:     path,
		cacheDir: cacheDir,
		cfg:      DefaultConfig(),
		client:   &http.Client{Timeout: 120 * time.Second},
		queue:    make(chan string, 64),
		flying:   map[string]*flight{},
	}
	_ = os.MkdirAll(cacheDir, 0o755)
	if b, err := os.ReadFile(path); err == nil {
		var c Config
		if json.Unmarshal(b, &c) == nil {
			c.Prefetch = true // migration: prefetch was invisible client-side
			if c.Speed <= 0 {
				c.Speed = 1
			}
			if c.CacheCount <= 0 {
				c.CacheCount = 5
			}
			s.cfg = c
		}
	}
	return s
}

func (s *Service) Config() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

// Set persists a config update. An empty Token keeps the stored one (the
// token is never sent to clients, so edits must not accidentally clear it).
func (s *Service) Set(c Config) error {
	s.mu.Lock()
	if c.Token == "" {
		c.Token = s.cfg.Token
	}
	if c.Speed <= 0 {
		c.Speed = 1
	}
	if c.CacheCount <= 0 {
		c.CacheCount = 5
	}
	s.cfg = c
	s.mu.Unlock()
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *Service) Usable() bool {
	c := s.Config()
	return c.Enabled && c.URL != ""
}

// ── Prefetch ───────────────────────────────────────────────────────────────

// Enqueue queues a reply for eager synthesis (fire-and-forget, deduped by
// cache key inside Speak). Non-blocking: the prefetch path must never
// stall the turn that produced the text.
func (s *Service) Enqueue(text string) {
	if !s.Usable() {
		return
	}
	text = strings.TrimSpace(text)
	if len(text) < 40 { // greetings etc. — not worth a synthesis
		return
	}
	s.once.Do(func() {
		go s.worker()
	})
	select {
	case s.queue <- text:
		// Depth visibility: a long queue ahead of the CURRENT turn's
		// audio is what makes prefetch feel dead; log so a backlog is
		// measurable instead of mysterious.
		if n := len(s.queue); n > 4 {
			log.Printf("tts: prefetch queue depth %d — falling behind", n)
		}
	default:
		log.Printf("tts: prefetch queue full, dropping one")
	}
}

// worker is deliberately serial: self-hosted TTS engines (Kokoro on a
// single GPU/CPU box) handle one request at a time well and several badly.
func (s *Service) worker() {
	for text := range s.queue {
		c := s.Config()
		if _, err := s.Speak(text, c.Rewrite, c.Speed); err != nil {
			log.Printf("tts: prefetch failed: %v", err)
		}
		s.prune()
	}
}

// ── Speak ──────────────────────────────────────────────────────────────────

// Speak returns wav bytes for markdown reply text. rewrite=true runs the
// pi narration rewrite first (falls back to plain-stripped text when the
// rewrite fails — speaking something beats speaking nothing).
func (s *Service) Speak(md string, rewrite bool, speed float64) ([]byte, error) {
	c := s.Config()
	if !c.Enabled || c.URL == "" {
		return nil, fmt.Errorf("tts not configured")
	}
	if speed <= 0 {
		speed = c.Speed
	}
	text := Plain(md) // normalise FIRST: the prefetch worker enqueues raw
	// markdown while the app sends already-stripped text — normalising at
	// the door means both paths hash to the same flight and the same
	// audio key, so a tap landing mid-prefetch JOINS it instead of paying
	// for a second rewrite + second batch of engine chunks.
	fkey := s.flightKey(text, rewrite, speed)

	s.flightMu.Lock()
	if f, ok := s.flying[fkey]; ok {
		s.flightMu.Unlock()
		f.wg.Wait()
		return f.data, f.err
	}
	f := &flight{}
	f.wg.Add(1)
	s.flying[fkey] = f
	s.flightMu.Unlock()

	f.data, f.err = s.speakPipeline(text, rewrite, speed)

	s.flightMu.Lock()
	delete(s.flying, fkey)
	s.flightMu.Unlock()
	f.wg.Done()
	return f.data, f.err
}

// speakPipeline is the flight owner's work: warm-cache check, narration
// rewrite, synthesis. The rewrite lives INSIDE the flight because it is
// the expensive step that competes with live agent turns for the GPU —
// two concurrent rewrites of the same reply doubles exactly the latency
// the user is waiting on.
func (s *Service) speakPipeline(text string, rewrite bool, speed float64) ([]byte, error) {
	c := s.Config()
	if rewrite {
		if rw, err := s.Rewrite(context.Background(), text, c.RewritePrompt); err == nil && rw != "" {
			text = rw
		}
	}
	key := s.key(text, speed)
	file := filepath.Join(s.cacheDir, key+".wav")
	if b, err := os.ReadFile(file); err == nil && len(b) > 44 {
		return b, nil
	}
	return s.synthesize(text, speed)
}

func (s *Service) flightKey(text string, rewrite bool, speed float64) string {
	h := sha256.New()
	fmt.Fprintf(h, "f|%v|%.2f\x00%s", rewrite, speed, text)
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// synthesize is the actual pipeline: split → per-chunk request (+retry) →
// silence-compress → edge-fade → stitch → cache write. Timings are logged
// because the rewrite step competes for the same GPU as live agent turns,
// and "prefetch feels broken" turned out to be that contention — the log
// line is what distinguishes stuck from slow.
func (s *Service) synthesize(text string, speed float64) ([]byte, error) {
	c := s.Config()
	t0 := time.Now()
	parts := Split(text, 180)
	var fmtChunk []byte
	var pcms [][]byte
	var gaps []int // ms of deliberate pause AFTER piece i (last piece unused)
	for _, p := range parts {
		wav, err := s.requestWav(c, p, speed)
		if err != nil {
			// The engine may be mid-recycle (it restarts itself under
			// allocator pressure); give it a beat and try once more.
			time.Sleep(6 * time.Second)
			wav, err = s.requestWav(c, p, speed)
			if err != nil {
				return nil, fmt.Errorf("chunk failed (%d/%d): %w", len(pcms)+1, len(parts), err)
			}
		}
		f, pcm, ok := wavPCM(wav)
		if !ok {
			return nil, fmt.Errorf("chunk %d/%d: not a usable wav", len(pcms)+1, len(parts))
		}
		if fmtChunk == nil {
			fmtChunk = f
		}
		// Every standalone engine request carries its own leading and
		// trailing silence (and the prosody of a "complete" utterance).
		// Stitching those tails verbatim inserts fake periods mid-sentence
		// — the operator's complaint. Strip the engine's silence and
		// re-insert a pause only where the TEXT calls for one: full stop
		// after real sentence ends, short one after comma-ish breaks,
		// nothing at all where we hard-cut a long sentence mid-flow.
		if pcm = CompressSilence(pcm); len(pcm) == 0 {
			continue // chunk turned out to be pure silence
		}
		pcms = append(pcms, edgeFade(pcm))
		gaps = append(gaps, gapAfter(p))
	}
	out := writeWav(fmtChunk, pcms, gaps)
	file := filepath.Join(s.cacheDir, s.key(text, speed)+".wav")
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, out, 0o644); err == nil {
		_ = os.Rename(tmp, file)
	}
	log.Printf("tts: synthesised %d chunks in %v (%d bytes)", len(pcms), time.Since(t0).Round(time.Millisecond), len(out))
	return out, nil
}

func (s *Service) key(text string, speed float64) string {
	c := s.Config()
	h := sha256.New()
	// seed bumps when the stitch pipeline changes meaningfully, so stale
	// caches synthesized the old way are not served forever (v2: silence
	// trimming + punctuation-aware gaps).
	fmt.Fprintf(h, "v2\x00%s\x00%s\x00%.2f\x00%s", c.URL, c.Voice, speed, text)
	return hex.EncodeToString(h.Sum(nil))[:32]
}

func (s *Service) requestWav(c Config, text string, speed float64) ([]byte, error) {
	body := map[string]any{
		"model":           "tts-1",
		"input":           text,
		"response_format": "wav",
		"speed":           speed,
	}
	if c.Voice != "" {
		body["voice"] = c.Voice // many self-hosted servers (incl. lab Kokoro) 400 on unknown voices
	}
	b, _ := json.Marshal(body)
	req, err := http.NewRequest("POST", c.URL, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	wav, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 || len(wav) < 44 {
		return nil, fmt.Errorf("upstream %d: %.120s", resp.StatusCode, string(wav))
	}
	return wav, nil
}

// ── Rewrite ────────────────────────────────────────────────────────────────

const narrationInstructions = `You convert one assistant chat reply into text that a text-to-speech voice will read aloud to the user.

Rules:
- Be concise: aim for clearly shorter than the original. Drop greetings, boilerplate, and anything that adds nothing when spoken aloud.
- Keep the same language as the reply.
- Plain conversational sentences only: no markdown, no bullet markers, no headings, no tables, no emoji.
- Never read code verbatim. Briefly say what code/files/commands do instead (e.g. "a small Python script that renames the files"), and spell paths and commands as words where short, or name what they are where long.
- Read URLs by their site name ("the pidux docs page"), not character by character.
- Preserve every substantive fact, decision and question.
- Do not add commentary, framing or your own opinions. Output only the narration text.`

// Rewrite turns narration text via a stateless one-shot pi. Cached on
// (prompt,text): the same reply re-narrated across devices costs one call.
func (s *Service) Rewrite(ctx context.Context, text, prompt string) (string, error) {
	key := s.rwKey(prompt, text)
	file := filepath.Join(s.cacheDir, key+".txt")
	if b, err := os.ReadFile(file); err == nil && len(b) > 0 {
		return string(b), nil
	}
	if len(text) > 24000 {
		text = text[:24000]
	}
	instructions := narrationInstructions
	if p := strings.TrimSpace(prompt); p != "" {
		instructions = p
	}
	full := instructions + "\n\nText to narrate:\n---\n" + text + "\n---"
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	t0 := time.Now()
	cmd := exec.CommandContext(ctx, "pi", "--no-session", "-p", full)
	cmd.Dir = os.TempDir() // neutral cwd: no repo/AGENTS.md context in a TTS prompt
	// Strip PIDUX_* so the pi extension stays inert: without this the
	// one-shot registers itself with the daemon as a real session.
	env := make([]string, 0, 32)
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "PIDUX_") {
			env = append(env, e)
		}
	}
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("rewrite: %v (%.200s)", err, strings.TrimSpace(stderr.String()))
	}
	rewritten := strings.TrimSpace(stdout.String())
	if rewritten == "" {
		return "", fmt.Errorf("empty rewrite")
	}
	_ = os.WriteFile(file, []byte(rewritten), 0o644)
	// Timing matters: this LLM call shares the GPU with live agent turns,
	// and "prefetch feels broken" was this step queueing behind a busy
	// model. The log distinguishes stuck from contended.
	log.Printf("tts: narration rewritten in %v (%d→%d chars)",
		time.Since(t0).Round(time.Millisecond), len(text), len(rewritten))
	return rewritten, nil
}

func (s *Service) rwKey(prompt, text string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s", prompt, text)
	return "rw-" + hex.EncodeToString(h.Sum(nil))[:32]
}

// ── Cache maintenance ──────────────────────────────────────────────────────

// prune bounds the cache dir (audio is ~10 KB/s of speech; a few hundred
// files is plenty) keeping the newest by mtime.
func (s *Service) prune() {
	ents, err := os.ReadDir(s.cacheDir)
	if err != nil || len(ents) <= 300 {
		return
	}
	type fm struct {
		name string
		mod  time.Time
	}
	var all []fm
	for _, e := range ents {
		if info, err := e.Info(); err == nil {
			all = append(all, fm{e.Name(), info.ModTime()})
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].mod.After(all[j].mod) })
	for _, e := range all[300:] {
		_ = os.Remove(filepath.Join(s.cacheDir, e.name))
	}
}

// ── Text processing (ported from the Android Tts.kt) ──────────────────────

var (
	reFence  = regexp.MustCompile("(?s)```[\\s\\S]*?```")
	reInline = regexp.MustCompile("`([^`]*)`")
	reLink   = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	reHead   = regexp.MustCompile("(?m)^\\s{0,3}#{1,6}\\s*")
	reBullet = regexp.MustCompile("(?m)^\\s*[-*+]\\s")
	reRow    = regexp.MustCompile("(?m)^\\s*\\|.*\\|\\s*$")
	reRule   = regexp.MustCompile("(?m)^\\s*\\|?[-: |]+\\|?\\s*$")
	reEmph   = regexp.MustCompile("[*_]{1,3}")
	reQuote  = regexp.MustCompile("(?m)^\\s*>+\\s?")
	reSpace  = regexp.MustCompile("\\s{2,}")
)

// Plain strips markdown syntax so the engine reads prose, not soup.
func Plain(md string) string {
	t := reFence.ReplaceAllString(md, " ")
	t = reInline.ReplaceAllString(t, "$1")
	t = reLink.ReplaceAllString(t, "$1")
	t = reHead.ReplaceAllString(t, "")
	t = reBullet.ReplaceAllString(t, "")
	t = reRow.ReplaceAllString(t, " ")
	t = reRule.ReplaceAllString(t, " ")
	t = reEmph.ReplaceAllString(t, "")
	t = reQuote.ReplaceAllString(t, "")
	return strings.TrimSpace(reSpace.ReplaceAllString(t, " "))
}

// Split packs text into ≤limit-char pieces preferring sentence and word
// boundaries: real-world engines choke beyond ~200 chars despite
// advertising chunkers, and agent replies run to thousands.
func Split(text string, limit int) []string {
	if len([]rune(text)) <= limit {
		return []string{text}
	}
	// Sentence split on [.!?] followed by whitespace (ported from the
	// Kotlin lookbehind regex, which RE2 can't express).
	var sentences []string
	runes := []rune(text)
	start := 0
	for i := 0; i < len(runes); i++ {
		if (runes[i] == '.' || runes[i] == '!' || runes[i] == '?') &&
			i+1 < len(runes) && (runes[i+1] == ' ' || runes[i+1] == '\n' || runes[i+1] == '\t') {
			sentences = append(sentences, strings.TrimSpace(string(runes[start:i+1])))
			start = i + 1
		}
	}
	if start < len(runes) {
		sentences = append(sentences, strings.TrimSpace(string(runes[start:])))
	}

	var out []string
	cur := ""
	for _, sentence := range sentences {
		piece := sentence
		for len([]rune(piece)) > limit {
			if cur != "" {
				out = append(out, cur)
				cur = ""
			}
			rs := []rune(piece)
			cut := lastPunctSpace(rs, limit)
			if cut < limit/3 {
				cut = lastSpace(rs, limit)
			}
			if cut < limit/3 {
				cut = limit
			}
			out = append(out, strings.TrimSpace(string(rs[:cut])))
			piece = strings.TrimSpace(string(rs[cut:]))
		}
		if piece == "" {
			continue
		}
		if cur == "" {
			cur = piece
		} else if len([]rune(cur))+len([]rune(piece))+1 <= limit {
			cur = cur + " " + piece
		} else {
			out = append(out, cur)
			cur = piece
		}
		if len(out) >= 60 {
			break // cap absurd inputs (~10k chars)
		}
	}
	if strings.TrimSpace(cur) != "" {
		out = append(out, cur)
	}
	if len(out) == 0 {
		return []string{text}
	}
	return out
}

// lastPunctSpace finds the space just after a , ; : within upTo — cutting
// a over-long sentence on a clause boundary makes the hard seam read as
// the comma it actually is, instead of the engine inventing a period.
func lastPunctSpace(rs []rune, upTo int) int {
	end := min(upTo, len(rs)-1)
	for i := end; i > 0; i-- {
		if rs[i] == ' ' && (rs[i-1] == ',' || rs[i-1] == ';' || rs[i-1] == ':') {
			return i
		}
	}
	return -1
}

func lastSpace(rs []rune, upTo int) int {
	for i := min(upTo, len(rs)-1); i > 0; i-- {
		if rs[i] == ' ' {
			return i
		}
	}
	return -1
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// ── WAV plumbing ───────────────────────────────────────────────────────────

// wavPCM extracts (fmt chunk, data) from a canonical RIFF wav.
func wavPCM(b []byte) ([]byte, []byte, bool) {
	if len(b) < 44 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return nil, nil, false
	}
	var fmtChunk []byte
	for i := 12; i+8 <= len(b); {
		id := string(b[i : i+4])
		l := int(b[i+4]) | int(b[i+5])<<8 | int(b[i+6])<<16 | int(b[i+7])<<24
		switch {
		case id == "fmt " && i+8+l <= len(b):
			fmtChunk = b[i+8 : i+8+l]
		case id == "data":
			end := i + 8 + l
			if end > len(b) {
				end = len(b)
			}
			if fmtChunk == nil {
				return nil, nil, false
			}
			return fmtChunk, b[i+8 : end], true
		}
		i += 8 + l
		if l%2 == 1 {
			i++ // chunks are word-aligned
		}
	}
	return nil, nil, false
}

// gapAfter decides the pause (ms) between stitched chunks from how the
// earlier chunk's TEXT ends — punctuation prosody belongs to the words,
// not to the transport boundary.
func gapAfter(part string) int {
	t := strings.TrimRight(part, " \"')\u201d\u2019")
	if t == "" {
		return 0
	}
	switch rune(t[len(t)-1]) {
	case '.', '!', '?', '\u2026':
		return 90 // real sentence end: a breath (the engine adds one anyway)
	case ',', ';', ':':
		return 45 // clause break: a comma's worth of pause
	default:
		return 0 // hard mid-sentence cut: glue it back seamlessly
	}
}

// writeWav stitches PCM chunks back into one wav sharing fmt, inserting
// gaps[i] ms of silence between piece i and piece i+1.
func writeWav(fmtChunk []byte, pcms [][]byte, gaps []int) []byte {
	// gaps may be shorter than pcms-1; pad with 0 rather than crash.
	for len(gaps) < len(pcms) {
		gaps = append(gaps, 0)
	}
	total := 0
	for i, p := range pcms {
		total += len(p)
		if i < len(pcms)-1 {
			total += gapMsSamples(gaps[i]) * 2 // s16le mono
		}
	}
	out := make([]byte, 0, 44+total)
	u32 := func(v int) []byte {
		return []byte{byte(v), byte(v >> 8), byte(v >> 16), byte(v >> 24)}
	}
	out = append(out, []byte("RIFF")...)
	out = append(out, u32(4+8+8+len(fmtChunk)+total)...)
	out = append(out, []byte("WAVE")...)
	out = append(out, []byte("fmt ")...)
	out = append(out, u32(len(fmtChunk))...)
	out = append(out, fmtChunk...)
	out = append(out, []byte("data")...)
	out = append(out, u32(total)...)
	for i, p := range pcms {
		out = append(out, p...)
		if i < len(pcms)-1 && gaps[i] > 0 {
			out = append(out, make([]byte, gapMsSamples(gaps[i])*2)...)
		}
	}
	return out
}

// gapMsSamples converts ms to s16le mono sample count at the fmt's rate
// when known; the engines here are all 24 kHz (Kokoro) — parsing fmt for
// odd servers is not worth the misalignment risk, and 20 ms granularity
// is inaudible either way.
func gapMsSamples(ms int) int { return ms * 24 }

// CompressSilence caps long silent runs in s16le mono 24 kHz PCM.
//
// The complaint this exists for: Kokoro's own sentence tokenizer
// synthesizes every clause of a request separately and concatenates them
// with ~400–700 ms of dead air — the user hears "a period where there is
// no period", mid-sentence, even though our chunking is seamless (proved
// on-device: one plain 150-char request to the engine, two 400 ms+ runs
// inside it). Real prosodic pauses are under ~300 ms, so runs longer than
// that are engine artefact: we keep a natural 150 ms of them and drop
// the rest. Engine-agnostic — any OpenAI-shaped server gets the same
// rhythm, including ones that stitch sentences the naive way.
func CompressSilence(pcm []byte) []byte {
	const th = 2000 // near-silence threshold, ~6% full scale
	const maxRun = 320 * 24
	const keep = 150 * 24 // ms of pause to preserve (samples @24kHz s16le mono)
	samples := len(pcm) / 2
	quiet := func(i int) bool {
		v := int(int16(uint16(pcm[2*i]) | uint16(pcm[2*i+1])<<8))
		if v < 0 {
			v = -v
		}
		return v < th
	}
	out := make([]byte, 0, len(pcm))
	i := 0
	for i < samples {
		if !quiet(i) {
			start := i
			for i < samples && !quiet(i) {
				i++
			}
			out = append(out, pcm[start*2:i*2]...)
			continue
		}
		start := i
		for i < samples && quiet(i) {
			i++
		}
		run := i - start
		if run > maxRun {
			run = keep
		}
		out = append(out, pcm[start*2:(start+run)*2]...)
	}
	return out
}

// TrimSilence returns the span of s16le mono PCM between the first and
// last sample above a low threshold (≈1.5% full scale), plus a 10 ms
// guard band on each side so soft consonant energy survives. Used to find
// where the engine's real speech actually starts and ends.
func TrimSilence(pcm []byte) (span []byte, ok bool) {
	const th = 512
	const padSamples = 240 // 10 ms @24kHz
	samples := len(pcm) / 2
	amp := func(i int) int {
		v := int(int16(uint16(pcm[2*i]) | uint16(pcm[2*i+1])<<8))
		if v < 0 {
			return -v
		}
		return v
	}
	first, last := -1, -1
	for i := 0; i < samples; i++ {
		if amp(i) >= th {
			first = i
			break
		}
	}
	if first < 0 {
		return nil, false // pure silence: nothing to glue
	}
	for i := samples - 1; i >= first; i-- {
		if amp(i) >= th {
			last = i
			break
		}
	}
	lo := first - padSamples
	if lo < 0 {
		lo = 0
	}
	hi := last + 1 + padSamples
	if hi > samples {
		hi = samples
	}
	return pcm[lo*2 : hi*2], true
}

// edgeFade drops the engine's dead air OUTSIDE the speech span but keeps
// the span intact — the 10 ms guard bands are ramped to zero (fade-in /
// fade-out) instead of being hard-cut, so seams never click. Crucially
// this does NOT eat speech: the first version trimmed the guard band
// away and clipped soft onsets like the leading "P" of "Perfect".
func edgeFade(pcm []byte) []byte {
	span, ok := TrimSilence(pcm)
	if !ok {
		return nil
	}
	out := make([]byte, len(span))
	copy(out, span)
	samples := len(out) / 2
	ramp := 240 // 10 ms @24kHz
	if samples < 2 {
		return out
	}
	at := func(i int) int {
		return int(int16(uint16(out[2*i]) | uint16(out[2*i+1])<<8))
	}
	put := func(i, v int) {
		out[2*i] = byte(uint16(v))
		out[2*i+1] = byte(uint16(v) >> 8)
	}
	for i := 0; i < ramp && i < samples/2; i++ {
		put(i, at(i)*i/ramp)
	}
	for i := 0; i < ramp && i < samples/2; i++ {
		j := samples - 1 - i
		put(j, at(j)*i/ramp)
	}
	return out
}
