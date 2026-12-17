package api

// A hosted child must not be able to approve its own work. These pin the route
// policy itself and the guard that applies it: the gate needs three routes and
// an agent with the daemon's token needs none of these limits.

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestChildAllowed(t *testing.T) {
	cases := []struct {
		name   string
		method string
		path   string
		want   bool
	}{
		{"read own session", http.MethodGet, "/api/sessions/s1", true},
		{"read own pending list", http.MethodGet, "/api/sessions/s1/changes", true},
		{"propose", http.MethodPost, "/api/sessions/s1/changes/propose", true},

		{"approve own proposal", http.MethodPost, "/api/sessions/s1/changes/apply", false},
		{"reject own proposal", http.MethodPost, "/api/sessions/s1/changes/reject", false},
		{"steer own proposal", http.MethodPost, "/api/sessions/s1/changes/steer", false},
		{"list all sessions", http.MethodGet, "/api/sessions", false},
		{"prompt itself", http.MethodPost, "/api/sessions/s1/prompt", false},
		{"abort itself", http.MethodPost, "/api/sessions/s1/abort", false},
		{"patch its own mode", http.MethodPut, "/api/sessions/s1/mode", false},
		{"write a file", http.MethodPost, "/api/fs/write", false},
		{"read another session", http.MethodGet, "/api/sessions/s2", false},
		{"propose into another session", http.MethodPost, "/api/sessions/s2/changes/propose", false},
		{"traverse out with encoded dots", http.MethodGet, "/api/sessions/%2e%2e/changes", false},
		{"another session by encoded id", http.MethodGet, "/api/sessions/%73%32", false},
		{"delete anything", http.MethodDelete, "/api/sessions/s1/changes", false},
		{"propose without the changes segment", http.MethodPost, "/api/sessions/s1/propose", false},
		{"a malformed escape is refused, not guessed", http.MethodGet, "/api/sessions/%zz", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := childAllowed(tc.method, tc.path, "s1"); got != tc.want {
				t.Errorf("childAllowed(%s %s) = %v, want %v", tc.method, tc.path, got, tc.want)
			}
		})
	}
}

// The guard must be invisible to everyone except a request that presents a child
// credential: the router owns authentication, and this file only narrows it.
func TestChildGuard(t *testing.T) {
	const master = "master-token"
	const child = "pidux-child-abc"
	var sawAuth string
	var ran bool
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ran = true
		sawAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	})
	guard := ChildGuard(inner, master, func(token string) (string, bool) {
		if token == child {
			return "s1", true
		}
		return "", false
	})

	do := func(token, method, path string) int {
		ran, sawAuth = false, ""
		req := httptest.NewRequest(method, path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		guard.ServeHTTP(rec, req)
		return rec.Code
	}

	t.Run("the child's own routes reach the router with the real credential", func(t *testing.T) {
		if code := do(child, http.MethodGet, "/api/sessions/s1"); code != http.StatusOK {
			t.Fatalf("status = %d, want 200", code)
		}
		if !ran {
			t.Fatal("the router never ran")
		}
		if sawAuth != "Bearer "+master {
			t.Errorf("the router saw %q; the child credential must not leak to it", sawAuth)
		}
	})

	t.Run("self-approval is refused before the router sees it", func(t *testing.T) {
		if code := do(child, http.MethodPost, "/api/sessions/s1/changes/apply"); code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", code)
		}
		if ran {
			t.Error("the router ran for a refused child request; the credential was swapped anyway")
		}
	})

	t.Run("the master token is untouched", func(t *testing.T) {
		if code := do(master, http.MethodPost, "/api/sessions/s1/changes/apply"); code != http.StatusOK {
			t.Fatalf("status = %d, want 200", code)
		}
		if sawAuth != "Bearer "+master {
			t.Errorf("the master credential was rewritten to %q", sawAuth)
		}
	})

	t.Run("an unknown credential is left for the router to reject", func(t *testing.T) {
		if code := do("someone-elses-token", http.MethodGet, "/api/sessions/s1"); code != http.StatusOK {
			t.Fatalf("status = %d, want the router to answer (200 from the stub)", code)
		}
		if sawAuth != "Bearer someone-elses-token" {
			t.Errorf("the guard altered an unrelated credential: %q", sawAuth)
		}
	})

	t.Run("no credential at all is left for the router", func(t *testing.T) {
		if code := do("", http.MethodGet, "/api/sessions/s1"); code != http.StatusOK {
			t.Fatalf("status = %d, want the router to answer", code)
		}
	})
}
