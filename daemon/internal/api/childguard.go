package api

// Scoped credentials for hosted pi children (protocol-v2 §4).
//
// A hosted child is launched with an environment that includes how to reach its
// daemon, because the review gate inside pi (pidux-approval.ts) must ask
// "what mode am I in?" and file proposals. Handing it the daemon's own bearer
// token to do that would be handing it everything: an involved agent could POST
// /changes/apply and approve its own proposal, which makes review mode a
// suggestion the reviewed party is free to veto. It could also write files
// through /api/fs and skip the queue entirely.
//
// So children get a per-session credential that only the three routes the gate
// actually needs will accept.

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
)

// childAllowed is the whole policy, as a pure function: read your own session,
// read your own pending list, propose. Everything else belongs to the user.
func childAllowed(method, path, sessionID string) bool {
	decoded, err := url.PathUnescape(path)
	if err != nil {
		return false // a path we cannot name is a path we do not serve
	}
	segments := strings.Split(strings.Trim(decoded, "/"), "/")
	if len(segments) < 3 || segments[0] != "api" || segments[1] != "sessions" || segments[2] != sessionID {
		return false // never another session's data, never anything outside /api/sessions
	}
	switch {
	case method == http.MethodGet && len(segments) == 3:
		return true // the mode lookup
	case method == http.MethodGet && len(segments) == 4 && segments[3] == "changes":
		return true // the pending list the read overlay is checked against
	case method == http.MethodPost && len(segments) == 5 && segments[3] == "changes" && segments[4] == "propose":
		return true
	default:
		return false
	}
}

// ChildGuard lets a request carrying a hosted child's credential through only on
// the child's own routes, swapping the scoped value for the real one behind the
// scenes so the router keeps authorising exactly as before. Anything that is
// not a child credential — including the master token — is passed through
// untouched, so the normal 401 still comes from the router and no behaviour
// outside this file changes.
func ChildGuard(next http.Handler, master string, scope func(token string) (string, bool)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if token == "" || token == master {
			next.ServeHTTP(w, r)
			return
		}
		sessionID, known := scope(token)
		if !known {
			next.ServeHTTP(w, r)
			return
		}
		if !childAllowed(r.Method, r.URL.Path, sessionID) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error": "child credentials may only read their own session and propose changes",
			})
			return
		}
		r.Header.Set("Authorization", "Bearer " + master)
		next.ServeHTTP(w, r)
	})
}
