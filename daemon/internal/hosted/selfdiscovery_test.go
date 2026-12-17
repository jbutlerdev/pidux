package hosted

// Review mode depends on the child being able to reach the daemon that owns it:
// pidux-approval.ts (the pi extension that turns a write into a proposal) reads
// PIDUX_URL, and its fallback is the *packaged* daemon's address. A daemon on
// any other port that never says who it is leaves the gate unable to ask for the
// session's mode — and the gate fails OPEN on that, so "involved" sessions edit
// the repo unreviewed and look healthy. These tests pin that the daemon tells
// its children where it is, and never overwrites an explicit choice.

import (
	"strings"
	"testing"
)

// envValue is the last assignment of key, the way a child process would see it.
// An empty assignment counts as absent: every consumer of PIDUX_URL treats ""
// as unset, and t.Setenv leaves empty assignments behind.
func envValue(env []string, key string) string {
	got := ""
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, key+"="); ok && v != "" {
			got = v
		}
	}
	return got
}

func TestChildDaemonURL(t *testing.T) {
	cases := []struct {
		name string
		addr string
		want string
	}{
		{"wildcard v4 becomes loopback", "0.0.0.0:8790", "http://127.0.0.1:8790"},
		{"wildcard v6 becomes loopback", "[::]:8790", "http://127.0.0.1:8790"},
		{"bare port has no host", ":8790", "http://127.0.0.1:8790"},
		{"explicit loopback is kept", "127.0.0.1:8891", "http://127.0.0.1:8891"},
		{"a lan address is kept", "10.10.199.177:8790", "http://10.10.199.177:8790"},
		{"an existing scheme is kept", "http://127.0.0.1:8790", "http://127.0.0.1:8790"},
		{"https is kept", "https://pidux.example:8790", "https://pidux.example:8790"},
		{"empty has nothing to say", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ChildDaemonURL(tc.addr); got != tc.want {
				t.Errorf("ChildDaemonURL(%q) = %q, want %q", tc.addr, got, tc.want)
			}
		})
	}
}

// A child that cannot find its daemon does not merely lose the review UI — it
// silently loses review. So the URL and the token must both be handed over.
func TestChildEnvTellsTheChildWhereHomeIs(t *testing.T) {
	t.Setenv("PIDUX_URL", "")
	t.Setenv("PIDUX_TOKEN", "")
	m := &Manager{selfURL: "http://127.0.0.1:8891", selfToken: "manual-token-123"}
	env := m.childEnv("")
	for _, tc := range []struct{ key, want string }{
		{"PIDUX_HOSTED", "1"},
		{"PIDUX_URL", "http://127.0.0.1:8891"},
		{"PIDUX_TOKEN", "manual-token-123"},
	} {
		if got := envValue(env, tc.key); got != tc.want {
			t.Errorf("child env %s = %q, want %q", tc.key, got, tc.want)
		}
	}
}

// An explicit PIDUX_URL/PIDUX_TOKEN in the daemon's environment is an operator
// decision (tests, multi-daemon hosts, containerised deployments) and the
// daemon's own address must not silently replace it.
func TestChildEnvRespectsExplicitOverrides(t *testing.T) {
	t.Setenv("PIDUX_URL", "http://127.0.0.1:9999")
	t.Setenv("PIDUX_TOKEN", "operator-token")
	m := &Manager{selfURL: "http://127.0.0.1:8891", selfToken: "daemon-token"}
	env := m.childEnv("")
	if got := envValue(env, "PIDUX_URL"); got != "http://127.0.0.1:9999" {
		t.Errorf("the daemon overrode the operator's PIDUX_URL, got %q", got)
	}
	if got := envValue(env, "PIDUX_TOKEN"); got != "operator-token" {
		t.Errorf("the daemon overrode the operator's PIDUX_TOKEN, got %q", got)
	}
}

// Unset discovery (every test that constructs a Manager directly) must not start
// inventing values, or unrelated tests would suddenly see a token they never set.
func TestChildEnvWithoutDiscoveryIsUnchanged(t *testing.T) {
	t.Setenv("PIDUX_URL", "")
	t.Setenv("PIDUX_TOKEN", "")
	env := (&Manager{}).childEnv("")
	if got := envValue(env, "PIDUX_URL"); got != "" {
		t.Errorf("an unconfigured manager invented a PIDUX_URL: %q", got)
	}
	if got := envValue(env, "PIDUX_TOKEN"); got != "" {
		t.Errorf("an unconfigured manager invented a PIDUX_TOKEN: %q", got)
	}
	if got := envValue(env, "PIDUX_HOSTED"); got != "1" {
		t.Errorf("PIDUX_HOSTED must always be set — the gate keys off it, got %q", got)
	}
}

// envCount is how many times a key was assigned. Duplicates matter: two
// PIDUX_TOKEN entries leave the child guessing, and guessing wrong means the
// daemon's own token.
func envCount(env []string, key string) int {
	n := 0
	for _, kv := range env {
		if strings.HasPrefix(kv, key+"=") {
			n++
		}
	}
	return n
}

/**
 * The child inherits the daemon's environment, which usually contains the real
 * PIDUX_TOKEN. Leaving that in place would let an involved agent POST
 * /changes/apply and approve its own proposal, so the scoped credential must
 * replace it outright rather than sit alongside it.
 */
func TestChildEnvScopedCredentialReplacesTheMasterToken(t *testing.T) {
	t.Setenv("PIDUX_TOKEN", "the-real-daemon-token")
	env := (&Manager{selfURL: "http://127.0.0.1:8891"}).childEnv("pidux-child-abc123")
	if got := envValue(env, "PIDUX_TOKEN"); got != "pidux-child-abc123" {
		t.Errorf("child PIDUX_TOKEN = %q, want the scoped credential", got)
	}
	if n := envCount(env, "PIDUX_TOKEN"); n != 1 {
		t.Errorf("PIDUX_TOKEN assigned %d times; the inherited master token must be gone, not shadowed", n)
	}
	if got := envValue(env, "PIDUX_URL"); got != "http://127.0.0.1:8891" {
		t.Errorf("child PIDUX_URL = %q; scoping must not cost the child its way home", got)
	}
}

func TestChildScopeKnowsOnlyItsOwnChildren(t *testing.T) {
	m := &Manager{childTokens: map[string]string{"s1": "pidux-child-a"}}
	cases := []struct {
		name  string
		token string
		want  string
		ok    bool
	}{
		{"a minted credential belongs to its session", "pidux-child-a", "s1", true},
		{"the daemon token is not a child credential", "the-real-daemon-token", "", false},
		{"an empty header is not one either", "", "", false},
		{"a guessed value in the right shape is not one", "pidux-child-zzz", "", false},
	}
	for _, tc := range cases {
		sid, ok := m.ChildScope(tc.token)
		if sid != tc.want || ok != tc.ok {
			t.Errorf("ChildScope(%q) = (%q, %v), want (%q, %v)", tc.token, sid, ok, tc.want, tc.ok)
		}
	}
}
