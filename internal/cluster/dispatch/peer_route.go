package dispatch

import (
	"log/slog"
	"net/http"
)

// handlePeerRoute registers a route that only the nodes of the cluster use, and
// refuses it over HTTP/2 before anything of the body is read.
//
// The envelope that says who sent a request is the whole body, so the body is
// read for a stranger too. Over HTTP/1.1 that is one body for each connection.
// One HTTP/2 connection would have many read at a time. Nodes speak HTTP/1.1
// (NewHTTPForwarder).
func handlePeerRoute(mux *http.ServeMux, path string, handle http.HandlerFunc) {
	mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 1 {
			slog.Warn("peer request refused: not HTTP/1.1", "pkg", "dispatch", "remoteAddr", r.RemoteAddr, "path", path, "proto", r.Proto)
			http.Error(w, "the routes between nodes take HTTP/1.1 only", http.StatusHTTPVersionNotSupported)
			return
		}
		handle(w, r)
	})
}
