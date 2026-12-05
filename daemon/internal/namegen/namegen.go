package namegen

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Generator produces short session titles by asking pi (print mode) to name
// the conversation. Uses the user's own pi installation: same providers,
// same auth, no extra configuration.
type Generator struct {
	piBin  string
	model  string
	mu     sync.Mutex
	busy   map[string]bool
}

func New(piBin, model string) *Generator {
	if piBin == "" {
		piBin = "pi"
	}
	return &Generator{piBin: piBin, model: model, busy: map[string]bool{}}
}

const promptTemplate = `You name conversations for an AI coding agent. From the user message(s) below, produce ONE short title of 2 to 5 words that captures the task. Rules:
- Reply with ONLY the title text.
- No quotes, no trailing punctuation, no trailing period.
- Capitalize like a title.
- Never reply with an explanation.

User message(s):
`

// Generate returns a title for the given user messages. key dedupes
// concurrent runs per session.
func (g *Generator) Generate(ctx context.Context, key, cwd string, userTexts []string) (string, bool) {
	g.mu.Lock()
	if g.busy[key] {
		g.mu.Unlock()
		return "", false
	}
	g.busy[key] = true
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		delete(g.busy, key)
		g.mu.Unlock()
	}()

	var sb strings.Builder
	sb.WriteString(promptTemplate)
	for i, t := range userTexts {
		if i >= 2 {
			break
		}
		if len(t) > 700 {
			t = t[:700]
		}
		fmt.Fprintf(&sb, "---\n%s\n", strings.TrimSpace(t))
	}

	cctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	args := []string{"--print", "--no-session", "--tools", ""}
	if g.model != "" {
		if p, m, ok := strings.Cut(g.model, "/"); ok {
			args = append(args, "--provider", p, "--model", m)
		} else {
			args = append(args, "--model", g.model)
		}
	}
	args = append(args, sb.String())

	cmd := exec.CommandContext(cctx, g.piBin, args...)
	if cwd != "" {
		if st, err := os.Stat(cwd); err == nil && st.IsDir() {
			cmd.Dir = cwd
		}
	}
	cmd.Env = append(os.Environ(), "PIDUX_HOSTED=1") // keep our own extension quiet
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return "", false
	}
	return sanitize(out.String()), true
}

func sanitize(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = strings.TrimSpace(s[:i]) // first line only
	}
	s = strings.Trim(s, `"'“”‘’*. `)
	if len(s) > 64 {
		s = s[:64]
	}
	return strings.TrimSpace(s)
}
