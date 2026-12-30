package main

import (
	"net/http"
	"time"

	"github.com/cyoda/cyoda-go/app"
	"github.com/cyoda/cyoda-go/internal/common"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
)

// What an HTTP/2 connection to the API server holds of request bodies that no
// handler has read yet, for one request and for all of them.
const (
	http2RequestWindow    = 256 << 10
	http2ConnectionWindow = 4<<20 - 1 // the most net/http takes
)

// newAPIServer builds the server of the public HTTP port. When that port serves
// gRPC it takes HTTP/2 without TLS as well as HTTP/1.1, for any request.
//
// The time limits do not apply to gRPC requests of an authenticated client, so
// one that has gone is found as on the gRPC port, by a ping and with the same
// settings. A load balancer sends the requests of many clients over one
// connection, and a body that goes unread takes from the window they share. The
// window of one request is small enough that it takes about 16 of them to hold
// up the others, and large enough for a body to arrive fast from far away.
func newAPIServer(handler http.Handler, cfg app.Config) *http.Server {
	srv := newHTTPServer(handler, cfg.HTTP)
	if cfg.HTTP.ServeGRPC {
		srv.MaxHeaderBytes = internalgrpc.MaxHeader
		srv.Protocols = new(http.Protocols)
		srv.Protocols.SetHTTP1(true)
		srv.Protocols.SetUnencryptedHTTP2(true)
		srv.HTTP2 = &http.HTTP2Config{
			MaxReceiveBufferPerStream:     http2RequestWindow,
			MaxReceiveBufferPerConnection: http2ConnectionWindow,
			SendPingTimeout:               time.Duration(cfg.GRPC.KeepAliveInterval) * time.Second,
			PingTimeout:                   time.Duration(cfg.GRPC.KeepAliveTimeout) * time.Second,
			// A client that keeps sending gets no ping. If it reads nothing, its
			// connection is closed after one or two of these times, as part of a
			// write can still go through in the first.
			WriteByteTimeout: time.Duration(cfg.GRPC.KeepAliveInterval+cfg.GRPC.KeepAliveTimeout) * time.Second,
		}
		common.LimitUnverified(srv)
	}
	return srv
}

// newHTTPServer is the one place an http.Server is built for this binary, so
// the API server and the admin server carry the same receive-side timeouts.
// It carries no address: every server is served on a listener bound by the
// caller.
func newHTTPServer(handler http.Handler, t app.HTTPConfig) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: t.ReadHeaderTimeout,
		ReadTimeout:       t.ReadTimeout,
		WriteTimeout:      t.WriteTimeout,
		IdleTimeout:       t.IdleTimeout,
	}
}
