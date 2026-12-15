// Command fakelsp is the fake language server used by the integration suite's
// /api/lsp pooling test (protocol-v2 §2). It is compiled by TestMain and
// handed to POST /api/lsp/ensure as the "cmd".
//
// It speaks real LSP over stdio (Content-Length framing, JSON-RPC 2.0) — the
// daemon strips the framing for websocket clients, so what matters here is
// that request ids are answered per-connection by the daemon's muxer:
//
//	initialize      → capabilities (hover + definition + diagnosticProvider)
//	initialized     → publishes one diagnostic for the opened document
//	didOpenTextDocument → remembers the uri
//	textDocument/hover  → markdown "FAKE-HOVER <uri> <line> <char>"
//	textDocument/definition → one Location at line 0
//	$/cancelRequest → acknowledged by doing nothing
//	shutdown/exit   → result null, then exit 0
//
// Each start appends its pid to pidLog (fakelsp.json next to this binary) so
// the test can prove ONE process served TWO clients.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

type cfg struct {
	PidLog string `json:"pidLog"`
}

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

func main() {
	_ = syscall.Setpgid(0, 0)
	var c cfg
	if b, err := os.ReadFile(filepath.Join(filepath.Dir(os.Args[0]), "fakelsp.json")); err == nil {
		_ = json.Unmarshal(b, &c)
	}
	if c.PidLog != "" {
		f, err := os.OpenFile(c.PidLog, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err == nil {
			fmt.Fprintf(f, "%d\n", os.Getpid())
			f.Close()
		}
	}

	r := bufio.NewReader(os.Stdin)
	for {
		var length int
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				break
			}
			if v, ok := strings.CutPrefix(line, "Content-Length:"); ok {
				length, _ = strconv.Atoi(strings.TrimSpace(v))
			}
		}
		if length <= 0 {
			continue
		}
		buf := make([]byte, length)
		if _, err := io.ReadFull(r, buf); err != nil {
			return
		}
		var req rpcReq
		if json.Unmarshal(buf, &req) != nil {
			continue
		}
		handle(req)
	}
}

var lastURI string

func handle(req rpcReq) {
	switch req.Method {
	case "initialize":
		result(wireID(req.ID), map[string]any{
			"capabilities": map[string]any{
				"hoverProvider":      true,
				"definitionProvider": true,
				"diagnosticProvider": map[string]any{"interFileDependencies": false, "workspaceDiagnostics": false},
				"textDocumentSync":   1,
				"completionProvider": map[string]any{"triggerCharacters": []string{"."}},
			},
			"serverInfo": map[string]any{"name": "fakelsp", "version": "0"},
		})
	case "shutdown":
		result(wireID(req.ID), nil)
	case "exit":
		os.Exit(0)
	case "initialized":
		notify("textDocument/publishDiagnostics", map[string]any{
			"uri":         orDefault(lastURI, "file:///fake.ts"),
			"diagnostics": []any{diag("fake diagnostic")},
		})
	case "textDocument/didOpen":
		var p struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
		}
		_ = json.Unmarshal(req.Params, &p)
		lastURI = p.TextDocument.URI
		// Prove notifications reach attached clients too.
		notify("textDocument/publishDiagnostics", map[string]any{
			"uri":         lastURI,
			"diagnostics": []any{diag("fake diagnostic: " + lastURI)},
		})
	case "textDocument/hover":
		var p struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
			Position struct {
				Line      int `json:"line"`
				Character int `json:"character"`
			} `json:"position"`
		}
		_ = json.Unmarshal(req.Params, &p)
		result(wireID(req.ID), map[string]any{
			"contents": map[string]any{"kind": "markdown", "value": fmt.Sprintf(
				"FAKE-HOVER %s %d:%d", p.TextDocument.URI, p.Position.Line, p.Position.Character)},
		})
	case "textDocument/definition":
		var p struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
		}
		_ = json.Unmarshal(req.Params, &p)
		result(wireID(req.ID), []any{map[string]any{
			"uri":   orDefault(p.TextDocument.URI, "file:///fake.ts"),
			"range": rng(0, 0, 0, 4),
		}})
	case "$/cancelRequest":
		// forwarded verbatim by the daemon; nothing to do
	default:
		if len(req.ID) > 0 && string(req.ID) != "null" {
			errResp(wireID(req.ID), -32601, "fakelsp: unhandled method "+req.Method)
		}
	}
}

func diag(msg string) map[string]any {
	return map[string]any{
		"range":    rng(0, 0, 0, 4),
		"severity": 2,
		"source":   "fakelsp",
		"message":  msg,
	}
}

func rng(a, b, c, d int) map[string]any {
	return map[string]any{
		"start": map[string]any{"line": a, "character": b},
		"end":   map[string]any{"line": c, "character": d},
	}
}

// wireID keeps the id exactly as the client sent it (number or string).
func wireID(id json.RawMessage) json.RawMessage {
	if len(id) == 0 {
		return json.RawMessage(`null`)
	}
	return id
}

func result(id json.RawMessage, res any) {
	write(map[string]any{"jsonrpc": "2.0", "id": id, "result": res})
}

func errResp(id json.RawMessage, code int, msg string) {
	write(map[string]any{"jsonrpc": "2.0", "id": id,
		"error": map[string]any{"code": code, "message": msg}})
}

func notify(method string, params any) {
	write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func write(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	fmt.Fprintf(os.Stdout, "Content-Length: %d\r\n\r\n%s", len(b), b)
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
