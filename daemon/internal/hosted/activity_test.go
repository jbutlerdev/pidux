package hosted

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestActivityStateMachine(t *testing.T) {
	cases := []struct {
		name               string
		recType, toolName  string
		args               string
		wantKind, wantName string
	}{
		{"agent_start", "agent_start", "", "", "thinking", ""},
		{"tool start", "tool_execution_start", "bash", `{"command":"ls -la"}`, "tool", "bash"},
		{"tool end returns to thinking", "tool_execution_end", "bash", "", "thinking", ""},
		{"irrelevant record", "extension_ui_request", "", "", "", ""},
	}
	for _, c := range cases {
		a := activityFor(c.recType, c.toolName, json.RawMessage(c.args))
		if c.wantKind == "" {
			if a != nil {
				t.Fatalf("%s: expected nil, got %+v", c.name, a)
			}
			continue
		}
		if a == nil || a.Kind != c.wantKind || a.Name != c.wantName {
			t.Fatalf("%s: got %+v, want kind=%s name=%s", c.name, a, c.wantKind, c.wantName)
		}
	}
}

func TestToolDetailPicksMeaningfulArg(t *testing.T) {
	cases := map[string]string{
		`{"command":"git   status\n--porcelain"}`:  "git status --porcelain",
		`{"path":"/src/app/main.go"}`:               "/src/app/main.go",
		`{"pattern":"func \\w+"}`:                    "func \\w+",
		`{"unrelated":"x","command":"echo hi"}`:      "echo hi",
		`{"command":"` + strings.Repeat("a", 200) + `"}`: "", // length-checked below
	}
	for args, want := range cases {
		got := ToolDetail(json.RawMessage(args))
		if want == "" {
			// clipOneLine(max=80): 79 runes + ellipsis, and the ellipsis counts
			// toward the cap (rune-wise, not bytes).
			if got != strings.Repeat("a", 79)+"…" {
				t.Fatalf("clip failed for %s: %q", args, got)
			}
			continue
		}
		if got != want {
			t.Fatalf("ToolDetail(%s) = %q, want %q", args, got, want)
		}
	}
	if d := ToolDetail(json.RawMessage(`not json`)); d != "" {
		t.Fatalf("bad json must yield empty detail, got %q", d)
	}
}
