package api

// Text-to-speech narration rewrites (Settings → Voice → "LLM speech rewrite").
//
// TTS engines read markdown literally, which turns agent replies into
// "asterisk asterisk bullet pipe table" soup. The Android speaker optionally
// asks the daemon to rewrite a reply into natural spoken narration first —
// done here with a one-shot `pi -p` so there is zero extra model plumbing:
// whatever provider/auth the host's pi is configured for just works. The call
// is stateless (no session row, no transcript); cwd is a temp dir so pi
// doesn't slurp some repo's AGENTS.md into a TTS prompt.

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
)

const narrationInstructions = `You convert one assistant chat reply into text that a text-to-speech voice will read aloud to the user.

Rules:
- Be concise: aim for clearly shorter than the original. Drop greetings, boilerplate, and anything that adds nothing when spoken aloud.
- Keep the same language as the reply.
- Plain conversational sentences only: no markdown, no bullet markers, no headings, no tables, no emoji.
- Never read code verbatim. Briefly say what code/files/commands do instead (e.g. "a small Python script that renames the files"), and spell paths and commands as words where short, or name what they are where long.
- Read URLs by their site name ("the pidux docs page"), not character by character.
- Preserve every substantive fact, decision and question.
- Do not add commentary, framing or your own opinions. Output only the narration text.`

// handleTtsRewrite POST /api/tts/rewrite {"text": "..."} -> {"rewritten": "..."}.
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
	if len(text) > 24000 {
		text = text[:24000] // bound the prompt; longer replies get the head
	}

	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()

	instructions := narrationInstructions
	if p := strings.TrimSpace(body.Prompt); p != "" {
		instructions = p // Settings → Voice → Rewrite prompt
	}
	prompt := instructions + "\n\nText to narrate:\n---\n" + text + "\n---"
	cmd := exec.CommandContext(ctx, "pi", "--no-session", "-p", prompt)
	cmd.Dir = os.TempDir() // neutral cwd: no repo/AGENTS.md context in a TTS prompt
	// Strip PIDUX_* so the pi extension stays inert: without this the
	// one-shot registers itself with the daemon as a real session and
	// pollutes the user's session list with TTS plumbing.
	env := make([]string, 0, len(os.Environ()))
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
		log.Printf("tts rewrite failed: %v (%s)", err, strings.TrimSpace(stderr.String()))
		http.Error(w, "rewrite failed", http.StatusBadGateway)
		return
	}
	rewritten := strings.TrimSpace(stdout.String())
	if rewritten == "" {
		http.Error(w, "empty rewrite", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"rewritten": rewritten})
}
