package api

// /api/fs/* — protocol-v2 §1 (filesystem, search, watch).
//
// OWNER: agent A. This file is a placeholder so the tree builds while the
// surfaces land; replace the bodies, keep the function name. Do NOT edit
// server.go, hub.go or db.go — they are frozen for this build; if you need a
// richer error shape (e.g. 409 + current sha256) add a local helper here.

import (
	"net/http"
)

func (s *Server) registerFSRoutes(mux *http.ServeMux) {
	notImpl := func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, http.StatusNotImplemented, "fs: not implemented")
	}
	mux.Handle("GET /api/fs/stat", s.auth(notImpl))
	mux.Handle("GET /api/fs/readdir", s.auth(notImpl))
	mux.Handle("GET /api/fs/read", s.auth(notImpl))
	mux.Handle("POST /api/fs/write", s.auth(notImpl))
	mux.Handle("POST /api/fs/rm", s.auth(notImpl))
	mux.Handle("POST /api/fs/rename", s.auth(notImpl))
	mux.Handle("POST /api/fs/mkdir", s.auth(notImpl))
	mux.Handle("GET /api/fs/search", s.auth(notImpl))
	mux.Handle("GET /api/fs/find", s.auth(notImpl))
	mux.Handle("GET /api/fs/watch", s.authWS(notImpl))
}
