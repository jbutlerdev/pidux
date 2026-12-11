package api

import "testing"

func TestConvertTargetName(t *testing.T) {
	const id = "11111111-2222-3333-4444-555555555555"
	tests := []struct{ name, file, wantSuffix, wantDir string }{
		{
			"conventional pi file keeps its timestamp",
			"/home/u/.pi/agent/sessions/--root--/2026-12-11T11-24-43-537Z_f4be4449-ae3a-4568-938b-474a14b82081.jsonl",
			"_11111111-2222-3333-4444-555555555555.jsonl",
			"/home/u/.pi/agent/sessions/--root--",
		},
		{
			"already-named file is left alone",
			"/data/sessions/2026-12-11T11-24-43-537Z_" + id + ".jsonl",
			"_" + id + ".jsonl",
			"/data/sessions",
		},
		{
			"bare id file is left alone",
			"/data/sessions/" + id + ".jsonl",
			id + ".jsonl",
			"/data/sessions",
		},
		{
			"no underscore still yields <ts>_<id>.jsonl",
			"/data/weird.jsonl",
			"_" + id + ".jsonl",
			"/data",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := convertTargetName(tc.file, id)
			if !hasSuffix(got, tc.wantSuffix) {
				t.Errorf("got %q, want suffix %q", got, tc.wantSuffix)
			}
			if dir := dirOf(got); dir != tc.wantDir {
				t.Errorf("got dir %q, want %q", dir, tc.wantDir)
			}
		})
	}
}

func hasSuffix(s, suf string) bool {
	return len(s) >= len(suf) && s[len(s)-len(suf):] == suf
}

func dirOf(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			return p[:i]
		}
	}
	return ""
}
