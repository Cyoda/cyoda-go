package sidecar

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"time"

	"golang.org/x/net/http2"
	"google.golang.org/grpc/codes"

	"github.com/cyoda/cyoda-go/internal/cluster/proxy"
	"github.com/cyoda/cyoda-go/internal/common"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
)

// CallbackOptions says where the callbacks of an application go.
type CallbackOptions struct {
	// Streams holds the open callouts, each of which takes the callbacks that
	// carry its pass.
	Streams *Streams
	// CyodaURL and GRPCURL are cyoda's public addresses for REST and gRPC, which
	// take the callbacks without a pass. Only their scheme and host are used: the
	// path of a callback is cyoda's own and has the context path in it.
	CyodaURL, GRPCURL *url.URL
	// Bearer returns the token for a callback without an Authorization. If it is
	// nil, such a callback is passed on as it is. No error of it may hold a
	// secret or a token.
	Bearer func(context.Context) (string, error)
}

// NewCallbacks returns the handler for the callbacks of an application, REST
// and gRPC. Whoever reaches it acts as this compute node, so its server listens
// on loopback only. The server needs HTTP/1.1 and unencrypted HTTP/2, and no
// read or write timeout: cyoda and the application decide how long a callback
// may take.
func NewCallbacks(o CallbackOptions) http.Handler {
	return &callbacks{o, newRESTConns(), newGRPCConns()}
}

type callbacks struct {
	CallbackOptions
	rest, grpc conns
}

// refusal is the answer to a callback that cyoda did not answer.
type refusal struct {
	err  *common.AppError
	code codes.Code // for the RPCs without an error envelope
}

func (f refusal) write(w http.ResponseWriter, r *http.Request) {
	internalgrpc.WriteRefusal(w, r, f.err, f.code)
}

func (c *callbacks) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	address, public := c.CyodaURL, c.rest
	if internalgrpc.IsGRPC(r) {
		address, public = c.GRPCURL, c.grpc
	}
	pass, valid := passOf(r.Header)
	if !valid {
		refusal{common.Operational(http.StatusBadRequest, common.ErrCodeBadRequest,
			"a callback carries one transaction token, which is not empty, or none"), codes.InvalidArgument}.write(w, r)
		return
	}
	if pass == "" {
		c.forward(w, r, address, public, publicFailure)
		return
	}
	stream, open := c.Streams.find(pass)
	if !open {
		superseded(nil).write(w, r)
		return
	}
	c.forward(w, r, address, stream, func(err error) refusal {
		// cyoda can drop one callback while the callout goes on. Any other
		// error is one of the stream.
		var dropped http2.StreamError
		if now, open := c.Streams.find(pass); open && now == stream && errors.As(err, &dropped) {
			return lost(err)
		}
		return superseded(err)
	})
}

// passOf returns the pass in h, empty if there is none. REST and gRPC name it
// differently. It is not valid if it is empty, if one name has more than one,
// or if the two names have different ones: which of them cyoda would read is
// not for the sidecar to guess.
func passOf(h http.Header) (pass string, valid bool) {
	rest, rpc := h.Values(proxy.TxTokenHeader), h.Values(proxy.GRPCTxTokenKey)
	all := slices.Concat(rest, rpc)
	if len(all) == 0 {
		return "", true
	}
	if len(rest) > 1 || len(rpc) > 1 || all[0] == "" || all[0] != all[len(all)-1] {
		return "", false
	}
	return all[0], true
}

// forward sends r to cyoda by way of to and passes the answer on. address is the
// public address, whose host the request names. failure turns the error of a
// callback that got no answer into the one the application gets.
func (c *callbacks) forward(w http.ResponseWriter, r *http.Request, address *url.URL, to http.RoundTripper, failure func(error) refusal) {
	var authorization string
	if _, sent := r.Header["Authorization"]; !sent && c.Bearer != nil {
		token, err := c.Bearer(r.Context())
		if err != nil {
			answerFailure(w, r, err, tokenFailure)
			return
		}
		authorization = "Bearer " + token
	}

	// An HTTP/1.1 server otherwise reads what is left of the request itself when
	// the answer begins, and that part would never reach cyoda. HTTP/2 has no
	// such mode and needs none.
	_ = http.NewResponseController(w).EnableFullDuplex()

	p := &httputil.ReverseProxy{
		Transport: to,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL.Scheme, p.Out.URL.Host, p.Out.Host = address.Scheme, address.Host, ""
			// The proxy leaves out what it cannot parse.
			p.Out.URL.RawQuery = p.In.URL.RawQuery
			// The trailers are filled in at the end of the body, in the map of
			// the request that came.
			p.Out.Trailer = p.In.Trailer
			if p.Out.Body != nil {
				p.Out.Body = callbackBody{p.Out.Body}
			}
			// An offer to go on in another protocol is for this server, which
			// does not take it. HTTP/2 does not allow it to be passed on.
			p.Out.Header.Del("Connection")
			p.Out.Header.Del("Upgrade")
			if authorization != "" {
				p.Out.Header.Set("Authorization", authorization)
			}
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) { answerFailure(w, r, err, failure) },
		// Its text can hold what cyoda sent. The errors are logged here.
		ErrorLog: log.New(io.Discard, "", 0),
	}
	// Each part of an answer goes on as it comes. In gRPC the proxy does that by
	// itself, and an answer without a message must not be flushed: its header
	// carries the status, and is a trailer only as long as nothing was sent.
	if !internalgrpc.IsGRPC(r) {
		p.FlushInterval = -1
	}
	p.ServeHTTP(w, r)
}

// answerFailure answers a callback for which cyoda gave no answer.
func answerFailure(w http.ResponseWriter, r *http.Request, err error, failure func(error) refusal) {
	if r.Context().Err() != nil || errors.Is(err, errCallbackBody) {
		// The application gave the callback up. Nobody waits for an answer, and
		// the connection must not say that there was one.
		panic(http.ErrAbortHandler)
	}
	failure(err).write(w, r)
}

func superseded(cause error) refusal {
	err := common.Operational(http.StatusGone, common.ErrCodeCalloutSuperseded,
		"the callout this transaction token belongs to has ended or was given to another compute node; stop working on it")
	if cause != nil {
		err = err.WithCause(withoutPeerText(cause))
	}
	return refusal{err, codes.FailedPrecondition}
}

func publicFailure(err error) refusal {
	if errors.Is(err, errNotConnected) {
		return notSent("could not connect to cyoda; the callback was not sent", err)
	}
	return lost(err)
}

func tokenFailure(err error) refusal {
	const message = "could not get a token for this compute node; the callback was not sent"
	if errors.Is(err, errTokenRefused) {
		return refusal{forwardFailed(message, err), codes.Unknown}
	}
	return notSent(message, err)
}

// notSent is the failure of a callback that a repeat cannot carry out twice.
func notSent(message string, cause error) refusal {
	return refusal{forwardFailed(message, cause).AsRetryable(), codes.Unavailable}
}

// lost is the failure of a callback that cyoda may have carried out.
func lost(cause error) refusal {
	return refusal{forwardFailed("cyoda gave no answer; it may have carried out the callback", withoutPeerText(cause)), codes.Unknown}
}

func forwardFailed(message string, cause error) *common.AppError {
	return common.Operational(http.StatusBadGateway, common.ErrCodeCallbackForwardFailed, message).
		WithCause(cause).WithLogLevel(slog.LevelError)
}

// errCallbackBody marks a failure to read the body of a callback, which is the
// application's doing.
var errCallbackBody = errors.New("failed to read the callback")

// callbackBody marks the errors of a body with errCallbackBody.
type callbackBody struct{ io.ReadCloser }

func (b callbackBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		err = fmt.Errorf("%w: %w", errCallbackBody, err)
	}
	return n, err
}

// connectTimeout bounds the TCP connect and the TLS handshake with cyoda, each.
const connectTimeout = 10 * time.Second

// errNotConnected marks the failure of a request that was not sent, because no
// connection could be made.
var errNotConnected = errors.New("could not connect to cyoda")

// conns is a transport that gives every request a connection of its own. A
// pooled one can be closed by the other end at the moment a request is sent on
// it, and then nobody knows whether the request was carried out. A pool also
// repeats some requests by itself. Here a request is sent once or, if no
// connection could be made, not at all, and the error says which. It follows no
// redirect and uses no proxy.
type conns struct{ transport *http.Transport }

// newRESTConns returns the transport for REST: HTTP/1.1, or HTTP/2 where the
// other end offers it over TLS.
func newRESTConns() conns {
	var p http.Protocols
	p.SetHTTP1(true)
	p.SetHTTP2(true)
	return newConns(&p)
}

// newGRPCConns returns the transport for gRPC: HTTP/2, over TLS or not.
func newGRPCConns() conns {
	var p http.Protocols
	p.SetHTTP2(true)
	p.SetUnencryptedHTTP2(true)
	return newConns(&p)
}

func newConns(p *http.Protocols) conns {
	return conns{&http.Transport{
		Protocols:           p,
		DialContext:         (&net.Dialer{Timeout: connectTimeout}).DialContext,
		TLSHandshakeTimeout: connectTimeout,
		DisableCompression:  true, // a response is passed on as cyoda wrote it
	}}
}

func (c conns) RoundTrip(r *http.Request) (*http.Response, error) {
	conn, err := c.transport.NewClientConn(r.Context(), r.URL.Scheme, hostPort(r.URL))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errNotConnected, err)
	}
	resp, err := conn.RoundTrip(r)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	resp.Body = &connBody{resp.Body, conn, r}
	return resp, nil
}

// hostPort returns the host and port of u. The port is empty if u has none,
// which stands for that of its scheme.
func hostPort(u *url.URL) string { return net.JoinHostPort(u.Hostname(), u.Port()) }

// connBody is the body of the answer to request. Its Close closes the connection
// it came on too.
type connBody struct {
	io.ReadCloser
	conn    *http.ClientConn
	request *http.Request
}

func (b *connBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF && b.request.Context().Err() == nil && !errors.Is(err, errCallbackBody) {
		slog.Error("an answer of cyoda broke off", "pkg", "sidecar", "path", b.request.URL.Path, "err", withoutPeerText(err))
	}
	return n, err
}

func (b *connBody) Close() error {
	err := b.ReadCloser.Close()
	_ = b.conn.Close()
	return err
}

// withoutPeerText returns err if its text is that of this end or of the
// network. The error of a broken protocol can repeat what the other end sent,
// so another one stands for it.
func withoutPeerText(err error) error {
	var network net.Error
	switch {
	case errors.Is(err, errNotConnected), errors.As(err, &network), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return err
	default:
		return errors.New("the other end broke off or did not keep to the protocol")
	}
}
