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
}

// DefaultConfig: prefetch on by default — the whole point of moving TTS
// server-side is that it just works everywhere without per-device setup.
func DefaultConfig() Config {
	return Config{Speed: 1, CacheCount: 5, Prefetch: true}
}

type Service struct {
	path     string // tts.json
	cacheDir string

	mu      sync.RWMutex
	cfg     Config
	client  *http.Client
	queue   chan string
	once    sync.Once
	dequeue sync.Once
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
	text := Plain(md)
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

	parts := Split(text, 180)
	var fmtChunk []byte
	var pcms [][]byte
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
		pcms = append(pcms, pcm)
	}
	out := writeWav(fmtChunk, pcms)
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, out, 0o644); err == nil {
		_ = os.Rename(tmp, file)
	}
	return out, nil
}

func (s *Service) key(text string, speed float64) string {
	c := s.Config()
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%.2f\x00%s", c.URL, c.Voice, speed, text)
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
			cut := lastSpace(rs, limit)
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

// writeWav stitches PCM chunks back into one wav sharing fmt.
func writeWav(fmtChunk []byte, pcms [][]byte) []byte {
	total := 0
	for _, p := range pcms {
		total += len(p)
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
	for _, p := range pcms {
		out = append(out, p...)
	}
	return out
}
