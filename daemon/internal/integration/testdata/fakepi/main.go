// Command fakepi is the fake `pi --mode rpc` child used by the integration
// suite (daemon/internal/integration). It is NOT part of the product: it is
// compiled by TestMain into a temp dir and handed to hosted.NewManager as
// piBin.
//
// It speaks the subset of pi's rpc line protocol that hosted.readLoop /
// hosted.Command actually depends on (see internal/hosted/hosted.go):
//
//	stdin  : one JSON object per line, each carrying "id" ("pidux-N"):
//	         get_state | prompt | abort | get_commands | get_available_models
//	stdout : {"type":"response","id":...,"command":...,"success":bool,"data":...}
//	         {"type":"agent_start"} / {"type":"agent_settled"}
//	         {"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":...}}
//
// and it appends a pi-shaped session jsonl (session header + user/assistant
// message entries, assistant carrying toolCall blocks) under
// <sessionsDir>/<mangled cwd>/<ts>_<session id>.jsonl so the tailer +
// ingest + synthetic agent presence have real bytes to work on.
//
// Per-instance config lives in fakepi.json NEXT TO THE BINARY (the harness
// copies this binary into the instance's own temp dir), so two instances
// never share env vars or files.
package main

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

type cfg struct {
	// SessionsDir is where the pi-shaped session jsonl is written.
	SessionsDir string `json:"sessionsDir"`
	// PromptLog: every accepted prompt is appended here as one JSON line,
	// so tests can prove the child really received what the daemon sent
	// (steer, prompt routing, followUp delivery…).
	PromptLog string `json:"promptLog"`
	// PidLog: our pid is appended here so the harness can kill our process
	// group on teardown (no orphans on the CI box).
	PidLog string `json:"pidLog"`
	// Model reported by get_state.
	Model    string `json:"model"`
	Provider string `json:"provider"`
	// ToolCalls are appended to every assistant message (drives ingest and
	// synthetic agent presence: kind "agent", file = path).
	ToolCalls []toolCall `json:"toolCalls"`
	// ReplyText is the text_delta / assistant text for each turn.
	ReplyText string `json:"replyText"`
	// StallTurn delays agent_settled (ms) — used to observe the running state.
	StallTurn int `json:"stallTurnMs"`
	// SettleFirst writes agent_start…agent_settled BEFORE the prompt's RPC
	// response. That is not a contrivance: pi emits event frames and command
	// responses on separate paths, so a fast local turn really can settle
	// before the response lands — and a daemon that stamps the row "running"
	// after Command() returns then leaves it there forever.
	SettleFirst bool `json:"settleFirst"`
	// ExitOnPrompt makes the child exit right after answering a prompt
	// (exercises the dead-child / resume path).
	ExitOnPrompt bool `json:"exitOnPrompt"`
}

type toolCall struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Content string `json:"content"`
}

var askUIRe = regexp.MustCompile(`ASK-UI-([A-Za-z0-9_-]+)`)

func main() {
	// Own process group so teardown can kill the whole subtree, and record
	// our pid for the harness.
	_ = syscall.Setpgid(0, 0)

	binDir := filepath.Dir(mustExecutable())
	var c cfg
	if b, err := os.ReadFile(filepath.Join(binDir, "fakepi.json")); err == nil {
		if err := json.Unmarshal(b, &c); err != nil {
			fmt.Fprintln(os.Stderr, "fakepi: bad fakepi.json:", err)
			os.Exit(2)
		}
	}
	if c.Model == "" {
		c.Model = "fake-model"
	}
	if c.Provider == "" {
		c.Provider = "fake"
	}
	if c.ReplyText == "" {
		c.ReplyText = "hello from fake pi"
	}
	if c.PidLog != "" {
		appendLine(c.PidLog, fmt.Sprint(os.Getpid()))
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		os.Exit(0)
	}()

	id, name := "", ""
	args := os.Args[1:]
	mode := ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--mode":
			if i+1 < len(args) {
				mode = args[i+1]
				i++
			}
		case "--session-id":
			if i+1 < len(args) {
				id = args[i+1]
				i++
			}
		case "--name":
			if i+1 < len(args) {
				name = args[i+1]
				i++
			}
		case "--provider", "--model":
			i++ // accepted and ignored (get_state reports the configured pair)
		}
	}
	if mode != "rpc" {
		fmt.Fprintln(os.Stderr, "fakepi: expected --mode rpc, got", mode)
		os.Exit(2)
	}
	if id == "" {
		fmt.Fprintln(os.Stderr, "fakepi: --session-id required")
		os.Exit(2)
	}
	cwd, _ := os.Getwd()

	out := bufio.NewWriter(os.Stdout)
	emit := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			return
		}
		out.Write(b)
		out.WriteByte('\n')
		_ = out.Flush()
	}

	sessFile := ""
	if c.SessionsDir != "" {
		dir := filepath.Join(c.SessionsDir, mangle(cwd))
		_ = os.MkdirAll(dir, 0o755)
		// Filename convention hosted.attachTail globs for: <ts>_<id>.jsonl
		sessFile = filepath.Join(dir, time.Now().UTC().Format("2006-01-02T15-04-05-000Z")+"_"+id+".jsonl")
		if _, err := os.Stat(sessFile); err != nil {
			writeJSONL(sessFile, map[string]any{
				"type": "session", "version": 3, "id": id,
				"timestamp": now(), "cwd": cwd, "name": name,
			})
		}
	}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 8*1024*1024), 8*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var cmd map[string]any
		if json.Unmarshal([]byte(line), &cmd) != nil {
			continue
		}
		rid, _ := cmd["id"].(string)
		typ, _ := cmd["type"].(string)
		switch typ {
		case "get_state":
			emit(resp(rid, typ, true, map[string]any{
				"sessionId": id, "cwd": cwd, "isStreaming": false,
				"model": map[string]any{"id": c.Model, "provider": c.Provider},
			}, ""))
		case "prompt":
			text, _ := cmd["message"].(string)
			if c.PromptLog != "" {
				appendLine(c.PromptLog, line)
			}
			if sessFile != "" {
				writeJSONL(sessFile, msg(id, "user", []any{
					map[string]any{"type": "text", "text": text},
				}))
			}
			promptResp := func() {
				emit(resp(rid, typ, true, map[string]any{"disposition": "started"}, ""))
			}
			reply := c.ReplyText
			turn := func() {
				emit(map[string]any{"type": "agent_start"})
				emit(map[string]any{
					"type":                  "message_update",
					"assistantMessageEvent": map[string]any{"type": "text_delta", "delta": reply},
				})
				if c.StallTurn > 0 {
					time.Sleep(time.Duration(c.StallTurn) * time.Millisecond)
				}
				blocks := []any{map[string]any{"type": "text", "text": reply}}
				for _, tc := range c.ToolCalls {
					// pi's canonical key is arguments.path; the top-level path is
					// a deliberate superset so either reader finds the file.
					blocks = append(blocks, map[string]any{
						"type": "toolCall", "id": "chatcmpl-tool-" + randHex(8),
						"name": tc.Name, "path": tc.Path,
						"arguments": map[string]any{"path": tc.Path, "content": tc.Content},
					})
				}
				if sessFile != "" {
					writeJSONL(sessFile, msg(id, "assistant", blocks))
				}
				emit(map[string]any{"type": "agent_settled"})
			}
			// A prompt containing ASK-UI-<tag> blocks on a ctx.ui dialog the way
			// pi's extension host does: print an extension_ui_request, then keep
			// reading our own stdin until the daemon forwards the client's answer
			// (POST /api/sessions/{id}/ui → UiResponse → our stdin). The chosen
			// value is folded into the reply, so a test that sees the value in the
			// transcript has proven the whole round trip, not just the frame.
			if tag := askUIRe.FindStringSubmatch(text); tag != nil {
				dialogID := "dlg-" + tag[1]
				emit(map[string]any{
					"type":    "extension_ui_request",
					"id":      dialogID,
					"method":  "select",
					"title":   "Pick a colour for the release",
					"options": []any{"red", "blue", "green"},
				})
				deadline := time.Now().Add(20 * time.Second)
				for time.Now().Before(deadline) {
					if !sc.Scan() {
						break
					}
					var resp map[string]any
					if json.Unmarshal([]byte(strings.TrimSpace(sc.Text())), &resp) != nil {
						continue
					}
					if resp["type"] != "extension_ui_response" || resp["id"] != dialogID {
						continue
					}
					switch {
					case resp["cancelled"] == true:
						reply = c.ReplyText + " answer=cancelled"
					case resp["confirmed"] != nil:
						reply = fmt.Sprintf("%s answer=%v", c.ReplyText, resp["confirmed"])
					default:
						reply = fmt.Sprintf("%s answer=%v", c.ReplyText, resp["value"])
					}
					break
				}
			}
			if c.SettleFirst {
				turn()
				promptResp()
			} else {
				promptResp()
				turn()
			}
			if c.ExitOnPrompt {
				time.Sleep(50 * time.Millisecond)
				os.Exit(0)
			}
		case "abort":
			emit(resp(rid, typ, true, map[string]any{"aborted": true}, ""))
			emit(map[string]any{"type": "agent_settled"})
		case "get_commands":
			emit(resp(rid, typ, true, map[string]any{
				"commands": []any{map[string]any{"name": "fakecmd", "description": "fake extension command", "source": "extension"}},
			}, ""))
		case "get_available_models":
			emit(resp(rid, typ, true, map[string]any{
				"models": []any{map[string]any{"id": c.Model, "provider": c.Provider, "contextWindow": 8192}},
			}, ""))
		case "get_session_stats":
			emit(resp(rid, typ, true, map[string]any{
				"contextUsage": map[string]any{"tokens": 42, "contextWindow": 8192, "percent": 0.5},
			}, ""))
		case "set_model":
			emit(resp(rid, typ, true, map[string]any{"model": map[string]any{
				"id": cmd["modelId"], "provider": cmd["provider"],
			}}, ""))
		default:
			emit(resp(rid, typ, false, nil, "fakepi: unsupported rpc command "+typ))
		}
	}
	// stdin closed (hosted.Manager.Stop) → exit like pi does.
}

func resp(id, command string, ok bool, data any, errMsg string) map[string]any {
	m := map[string]any{"type": "response", "id": id, "command": command, "success": ok}
	if data != nil {
		m["data"] = data
	}
	if errMsg != "" {
		m["error"] = errMsg
	}
	return m
}

// msg builds a pi session-jsonl message entry. The id is a short hex string
// like pi's own entry ids (ingest keys messages on it).
func msg(sessionID, role string, content any) map[string]any {
	return map[string]any{
		"type": "message", "id": randHex(4), "parentId": nil,
		"timestamp": now(), "sessionId": sessionID,
		"message": map[string]any{"role": role, "content": content},
	}
}

// mangle mirrors hosted.mangle: the session dir name pi uses for a cwd.
func mangle(cwd string) string {
	r := strings.NewReplacer("/", "-", "\\", "-", ":", "-")
	return "--" + r.Replace(strings.TrimPrefix(cwd, "/")) + "--"
}

func writeJSONL(path string, v any) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fakepi:", err)
		return
	}
	defer f.Close()
	b, _ := json.Marshal(v)
	f.Write(append(b, '\n'))
}

func appendLine(path, line string) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	f.WriteString(line + "\n")
}

func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func mustExecutable() string {
	p, err := os.Executable()
	if err != nil {
		panic(err)
	}
	return p
}
