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
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/cyoda/cyoda-go/internal/calloutstream"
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
	// Forget is told a token of Bearer that cyoda did not accept. It is set when
	// Bearer is.
	Forget func(token string)
}

// NewCallbacks returns the handler for the callbacks of an application, REST
// and gRPC. Whoever reaches it acts as this compute node, so its server listens
// on loopback only. The server needs HTTP/1.1 and unencrypted HTTP/2, and no
// read or write timeout: cyoda and the application decide how long a callback
// may take.
func NewCallbacks(o CallbackOptions) http.Handler {
	return &callbacks{o, newRESTConns(), newGRPCConns(), http.NewCrossOriginProtection()}
}

type callbacks struct {
	CallbackOptions
	rest, grpc  conns
	crossOrigin *http.CrossOriginProtection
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
	rc := http.NewResponseController(w)
	// An HTTP/1.1 server otherwise reads what is left of the request itself when
	// the answer begins: that part would never reach cyoda, and the answer would
	// wait for it. HTTP/2 has no such mode and needs none.
	_ = rc.EnableFullDuplex()
	if r.ContentLength != 0 {
		body := newCallbackBody(r.Body)
		defer body.finish(rc)
		r = r.WithContext(r.Context())
		r.Body = body
	}

	if refused := c.refuse(r); refused != nil {
		refused.write(w, r)
		return
	}
	address, public := c.CyodaURL, c.rest
	if internalgrpc.IsGRPC(r) {
		address, public = c.GRPCURL, c.grpc
	}
	pass, valid := passOf(r.Header)
	if !valid {
		badRequest("a callback carries one transaction token, which is not empty, or none").write(w, r)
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
		// A callout is taken out of Streams before its connection is closed. A
		// connection that breaks has an error before its callbacks fail, except
		// for one that breaks while a callback is sent: that callback's answer can
		// end first, with the error of the send. If none of these is so, cyoda
		// dropped this one callback.
		if now, open := c.Streams.find(pass); open && now == stream && stream.Err() == nil && !errors.Is(err, calloutstream.ErrSend) {
			return lost(err)
		}
		return superseded(err)
	})
}

// refuse returns the answer to a request that is not one of an application or
// cannot be passed on, nil for any other.
//
// A web page that is open on the same machine can send requests to this door
// too, and must not act as the compute node. Its browser marks them with
// Sec-Fetch-Site, or Origin if it is an old one. An address that a person typed
// is marked too: a page of cyoda opened through this door could act as the
// compute node, with every script it loads. A page whose host name is made to
// lead here has that name in Host.
func (c *callbacks) refuse(r *http.Request) *refusal {
	if !isLoopback(r.Host) {
		return forbidden("the Host of a callback must be localhost or a loopback address; call the sidecar by one of these")
	}
	// The protection lets reads pass, whose answers a page must not get either:
	// cyoda's CORS headers can allow it.
	probe := r.WithContext(r.Context())
	probe.Method = http.MethodPost
	_, browser := r.Header["Sec-Fetch-Site"]
	if browser || c.crossOrigin.Check(probe) != nil {
		return forbidden("a callback must not come from a browser; an application that passes on the headers of its own requests must leave out Origin and Sec-Fetch-Site")
	}
	// The proxy and the HTTP clients refuse these with an error that reads like a
	// lost connection.
	if r.Method == http.MethodConnect || r.URL.Opaque != "" {
		return badRequest("a callback names a path of cyoda, and its method is not CONNECT")
	}
	for _, v := range r.Header.Values("Upgrade") {
		if strings.ContainsFunc(v, func(c rune) bool { return c < ' ' || c > '~' }) {
			return badRequest("the Upgrade header has a character that is not printable ASCII")
		}
	}
	return nil
}

// isLoopback reports whether host, with a port or without, is localhost or a
// loopback address.
func isLoopback(host string) bool {
	u := url.URL{Host: host}
	return common.IsLoopbackHost(u.Hostname())
}

func forbidden(message string) *refusal {
	return &refusal{common.Operational(http.StatusForbidden, common.ErrCodeForbidden, message), codes.PermissionDenied}
}

func badRequest(message string) *refusal {
	return &refusal{common.Operational(http.StatusBadRequest, common.ErrCodeBadRequest, message), codes.InvalidArgument}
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
	var token string // empty if the request goes out with what it has
	if _, sent := r.Header["Authorization"]; !sent && c.Bearer != nil {
		var err error
		token, err = c.Bearer(r.Context())
		if err != nil {
			answerFailure(w, r, err, tokenFailure)
			return
		}
	}

	p := &httputil.ReverseProxy{
		Transport: to,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL.Scheme, p.Out.URL.Host, p.Out.Host = address.Scheme, address.Host, ""
			// The proxy leaves out what it cannot parse.
			p.Out.URL.RawQuery = p.In.URL.RawQuery
			// The trailers are filled in at the end of the body, in the map of
			// the request that came.
			p.Out.Trailer = p.In.Trailer
			// An offer to go on in another protocol is for this server, which
			// does not take it. HTTP/2 does not allow it to be passed on.
			p.Out.Header.Del("Connection")
			p.Out.Header.Del("Upgrade")
			if token != "" {
				p.Out.Header.Set("Authorization", "Bearer "+token)
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			if _, named := resp.Header["Content-Type"]; !named {
				w.Header()["Content-Type"] = nil // or the server guesses one
			}
			// Before the answer goes on: the application can try again at once.
			refused := token != "" && unauthenticated(resp)
			if refused {
				c.Forget(token)
			}
			answer := &cyodaAnswer{ReadCloser: resp.Body}
			answer.ended = func(err error) {
				// The status of an RPC can come after the body.
				if token != "" && !refused && unauthenticated(resp) {
					c.Forget(token)
				}
				if err != io.EOF && !givenUp(r, err) {
					logBrokenAnswer(r, failure(err).err)
				}
			}
			resp.Body = answer
			return nil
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
	if givenUp(r, err) {
		// Nobody waits for an answer, and the connection must not say that there
		// was one.
		panic(http.ErrAbortHandler)
	}
	failure(err).write(w, r)
}

// givenUp reports whether the callback r failed with err because the
// application gave it up.
func givenUp(r *http.Request, err error) bool {
	return r.Context().Err() != nil || errors.Is(err, errCallbackBody)
}

// unauthenticated reports whether resp says that cyoda did not accept the
// request's token. The status of an RPC is a trailer, which is there once the
// body has been read, or, if nothing else was sent, a header.
func unauthenticated(resp *http.Response) bool {
	const status = "Grpc-Status"
	refused := strconv.Itoa(int(codes.Unauthenticated))
	return resp.StatusCode == http.StatusUnauthorized || resp.Header.Get(status) == refused || resp.Trailer.Get(status) == refused
}

// cyodaAnswer is the body of cyoda's answer. It calls ended once, with the error
// that ends it, which is io.EOF at its regular end.
type cyodaAnswer struct {
	io.ReadCloser
	ended func(error)
}

func (b *cyodaAnswer) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && b.ended != nil {
		b.ended(err)
		b.ended = nil
	}
	return n, err
}

// logBrokenAnswer logs that the answer to r broke off after a part of it was
// passed on. why is what the application would have been told before that.
func logBrokenAnswer(r *http.Request, why *common.AppError) {
	slog.Log(r.Context(), why.OperationalLogLevel(), "an answer of cyoda broke off",
		"pkg", "sidecar", "path", common.ShortenPath(r.URL.Path), "code", why.Code, "err", why.Err)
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

// bodyGrace is how long a callback that has its answer waits for the rest of its
// body, which has mostly arrived by then. If it has, the application's
// connection stays usable.
const bodyGrace = 100 * time.Millisecond

// callbackBody is the body of a callback on its way to cyoda. A goroutine reads
// it from the application, so that Close ends a Read at once: the body of an
// HTTP/1.1 request cannot be closed while a read of it waits for the application,
// and neither the proxy nor the client would return before that.
type callbackBody struct {
	from  io.Reader
	in    *io.PipeWriter
	out   *io.PipeReader
	begin sync.Once
	done  chan struct{} // closed when nothing reads from, now or later
}

func newCallbackBody(from io.Reader) *callbackBody {
	b := &callbackBody{from: from, done: make(chan struct{})}
	b.out, b.in = io.Pipe()
	return b
}

// Read begins to read from the application when it is first called. The
// request's trailers change when that reaches the end, so it must not begin
// before the request has been copied.
func (b *callbackBody) Read(p []byte) (int, error) {
	b.begin.Do(func() {
		go func() {
			defer close(b.done)
			_, err := io.Copy(b.in, b.from)
			if err != nil {
				err = fmt.Errorf("%w: %w", errCallbackBody, err)
			}
			_ = b.in.CloseWithError(err) // never fails
		}()
	})
	return b.out.Read(p)
}

func (b *callbackBody) Close() error { return b.out.Close() }

// finish ends the reading, which must be over when the handler returns. The
// limit also holds for the server, which then looks for the end of the body.
func (b *callbackBody) finish(rc *http.ResponseController) {
	_ = b.Close()
	b.begin.Do(func() { close(b.done) })
	_ = rc.SetReadDeadline(time.Now().Add(bodyGrace)) // realtime: I/O deadline
	<-b.done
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
	if r.Body != nil {
		// An HTTP/1.1 connection that fails while it waits for more of the body
		// goes on waiting for it.
		conn.SetStateHook(func(conn *http.ClientConn) {
			if conn.Err() != nil {
				_ = r.Body.Close()
			}
		})
	}
	resp, err := conn.RoundTrip(r)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	resp.Body = &connBody{resp.Body, conn}
	return resp, nil
}

// hostPort returns the host and port of u. The port is empty if u has none,
// which stands for that of its scheme.
func hostPort(u *url.URL) string { return net.JoinHostPort(u.Hostname(), u.Port()) }

// connBody is a response body that closes the connection it came on.
type connBody struct {
	io.ReadCloser
	conn *http.ClientConn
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
