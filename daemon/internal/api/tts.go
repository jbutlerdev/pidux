package api

// Text-to-speech HTTP surface. The engine itself (upstream request,
// chunking, wav stitching, on-disk cache, prefetch worker, narration
// rewrite) lives in internal/tts — this file is just its REST skin.
//
// Why server-side: the apps used to own the whole pipeline (URL, token,
// chunking, caching), which meant per-device setup, total amnesia on
// reinstall, and a phone that had TTS configured telling the tablet
// nothing. Now Settings → Voice edits the daemon's config; every device
// speaks with the same voice off the same warm cache.

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"
)

// handleTtsRewrite POST /api/tts/rewrite {"text": "...", "prompt": "..."}
// → {"rewritten": "..."}. Kept for older apps that predate server-side
// TTS (they asked for a rewrite, then synthesised it themselves); it now
// rides the same cached service path /api/tts/speak uses.
func (s *Server) handleTtsRewrite(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text   string `json:"text"`
		Prompt string `json:"prompt"` // optional: user's custom narration instructions
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	text := strings.TrimSpace(body.Text)
	if text == "" {
		http.Error(w, "text required", http.StatusBadRequest)
		return
	}
	rewritten, err := s.ttsS.Rewrite(context.Background(), text, body.Prompt)
	if err != nil {
		log.Printf("tts rewrite failed: %v", err)
		http.Error(w, "rewrite failed", http.StatusBadGateway)
		return
	}
	writeJSON(w, 200, map[string]string{"rewritten": rewritten})
}

// handleTtsConfigGet GET /api/tts/config — the token is write-only.
func (s *Server) handleTtsConfigGet(w http.ResponseWriter, r *http.Request) {
	c := s.ttsS.Config()
	writeJSON(w, 200, map[string]any{
		"enabled":       c.Enabled,
		"url":           c.URL,
		"tokenSet":      c.Token != "",
		"voice":         c.Voice,
		"speed":         c.Speed,
		"rewrite":       c.Rewrite,
		"rewritePrompt": c.RewritePrompt,
		"prefetch":      c.Prefetch,
		"cacheCount":    c.CacheCount,
	})
}

// handleTtsConfigPut PUT /api/tts/config — partial update; absent fields
// keep their current values, and an absent/empty token never clears a
// stored one (it is never shown to clients, so an edit round-trip must
// not wipe it).
func (s *Server) handleTtsConfigPut(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled       *bool    `json:"enabled"`
		URL           *string  `json:"url"`
		Token         *string  `json:"token"`
		Voice         *string  `json:"voice"`
		Speed         *float64 `json:"speed"`
		Rewrite       *bool    `json:"rewrite"`
		RewritePrompt *string  `json:"rewritePrompt"`
		Prefetch      *bool    `json:"prefetch"`
		CacheCount    *int     `json:"cacheCount"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	c := s.ttsS.Config()
	if body.Enabled != nil {
		c.Enabled = *body.Enabled
	}
	if body.URL != nil {
		c.URL = strings.TrimSpace(*body.URL)
	}
	if body.Token != nil && strings.TrimSpace(*body.Token) != "" {
		c.Token = strings.TrimSpace(*body.Token)
	}
	if body.Voice != nil {
		c.Voice = strings.TrimSpace(*body.Voice)
	}
	if body.Speed != nil && *body.Speed >= 0.5 && *body.Speed <= 2.0 {
		c.Speed = *body.Speed
	}
	if body.Rewrite != nil {
		c.Rewrite = *body.Rewrite
	}
	if body.RewritePrompt != nil {
		c.RewritePrompt = *body.RewritePrompt
	}
	if body.Prefetch != nil {
		c.Prefetch = *body.Prefetch
	}
	if body.CacheCount != nil && *body.CacheCount > 0 && *body.CacheCount <= 50 {
		c.CacheCount = *body.CacheCount
	}
	if err := s.ttsS.Set(c); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	log.Printf("tts: config updated (enabled=%v url=%q prefetch=%v rewrite=%v)", c.Enabled, c.URL, c.Prefetch, c.Rewrite)
	writeJSON(w, 200, map[string]any{"ok": true})
}

// handleTtsSpeak POST /api/tts/speak {"text":"markdown…","rewrite":true,"speed":1.1}
// → audio/wav. Serves from the on-disk cache when warm (prefetch or an
// earlier device already paid for it).
func (s *Server) handleTtsSpeak(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text    string   `json:"text"`
		Rewrite *bool    `json:"rewrite"`
		Speed   *float64 `json:"speed"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(body.Text) == "" {
		http.Error(w, "text required", http.StatusBadRequest)
		return
	}
	if !s.ttsS.Usable() {
		http.Error(w, "tts not configured on this server (Settings → Voice)", http.StatusConflict)
		return
	}
	// The daemon decides how replies should sound unless the client
	// overrides — "rewrite on" is the house style for narration.
	rewrite := s.ttsS.Config().Rewrite
	if body.Rewrite != nil {
		rewrite = *body.Rewrite
	}
	speed := 0.0 // 0 = server default speed
	if body.Speed != nil {
		speed = *body.Speed
	}
	wav, err := s.ttsS.Speak(body.Text, rewrite, speed)
	if err != nil {
		log.Printf("tts: speak failed: %v", err)
		http.Error(w, "synthesis failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Cache-Control", "private, max-age=86400")
	_, _ = w.Write(wav)
}

// ttsPrefetchLast is called on EVERY agent_settled — including the
// message-boundary settles that fire mid-tool-loop. Each call therefore
// COALESCES rather than enqueues: the session's timer is reset, and only
// the final settle before 45 s of quiet actually synthesises anything.
// Without this, every "let me check X" fragment between tool calls paid
// for a full rewrite + chunk batch (proved on-device: a 122-char
// mid-turn fragment was narrated at 23:21) and — worse — queued ahead
// of the turn's real final reply in the serial worker, delaying the one
// audio the user might actually tap.
func (s *Server) ttsPrefetchLast(sessionID string) {
	if !s.ttsS.Usable() || !s.ttsS.Config().Prefetch {
		return
	}
	s.ptmu.Lock()
	defer s.ptmu.Unlock()
	if s.ptimers == nil {
		s.ptimers = map[string]*time.Timer{}
	}
	if t, ok := s.ptimers[sessionID]; ok {
		t.Stop()
	}
	s.ptimers[sessionID] = time.AfterFunc(45*time.Second, func() {
		s.ptmu.Lock()
		delete(s.ptimers, sessionID)
		s.ptmu.Unlock()
		s.ttsPrefetchNow(sessionID)
	})
}

// ttsPrefetchNow enqueues the session's newest assistant reply once.
// Reads are retried for ~6 s because the tail watcher may still be
// ingesting the jsonl when the timer fires; we enqueue whatever was
// newest at the end of that window (last writer wins), which covers
// both the fast-ingest and slow-ingest orderings without the old
// baseline-diff skip that silently swallowed already-ingested replies.
func (s *Server) ttsPrefetchNow(sessionID string) {
	if !s.ttsS.Usable() || !s.ttsS.Config().Prefetch {
		return
	}
	latest := ""
	for attempt := 0; attempt < 8; attempt++ {
		if msgs, err := s.db.ListMessages(sessionID, 10, 0, 0); err == nil {
			for _, m := range msgs {
				if m.Role == "assistant" && strings.TrimSpace(m.Text) != "" {
					if m.Text != latest {
						latest = m.Text
					}
					break
				}
			}
		}
		time.Sleep(750 * time.Millisecond)
	}
	if latest != "" {
		s.ttsS.Enqueue(latest)
	}
}
