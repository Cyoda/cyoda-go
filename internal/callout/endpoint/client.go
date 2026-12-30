package endpoint

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"

	"github.com/cyoda/cyoda-go/internal/calloutstream"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
)

// serverlessKey is the metadata key of the login to Google's serverless
// platform. The platform reads it in place of Authorization.
const serverlessKey = "x-serverless-authorization"

// Options is what a Client needs from the server around it.
type Options struct {
	// Token returns the callout token for an endpoint's URL and tenant. Nil: no
	// token is sent.
	Token func(ctx context.Context, aud string, tenant spi.TenantID) (string, error)
	// Callbacks serves the callbacks of one try, which come over conn and must
	// carry pass, until stop is called. It keeps reading conn: while it does
	// not, an answer behind a callback cannot arrive. Required if callouts carry
	// a pass.
	Callbacks func(conn net.Conn, pass string) (stop func())
}

// Client opens callout streams to the operator's endpoints. It does nothing
// while no callout runs, but keeps connections open for a while.
//
// It speaks gRPC over HTTP/2 connections it manages itself, because a
// grpc.ClientConn fails a try on an earlier attempt's error, and queues a stream
// unseen when the server's limit of streams is reached. Proxy settings of the
// environment are not used.
type Client struct {
	options Options
	conns   *connections
	google  *googleLogin
}

var _ internalgrpc.EndpointDialer = (*Client)(nil)

// NewClient returns a client that holds no connection yet.
func NewClient(o Options) *Client {
	return &Client{options: o, conns: newConnections(), google: newGoogleLogin(googleMetadataServer)}
}

// Close breaks off every open stream and every Open in progress, and lets no
// new stream open.
func (c *Client) Close() error {
	c.conns.close()
	return nil
}

// Open implements internalgrpc.EndpointDialer.
func (c *Client) Open(ctx context.Context, ep *internalgrpc.Endpoint) (internalgrpc.EndpointStream, error) {
	log := slog.With("pkg", "callout", "tenantId", string(ep.TenantID), "memberId", ep.Name)
	header := http.Header{
		"Content-Type": {"application/grpc"},
		"Te":           {"trailers"},
	}
	openCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(c.conns.closing, cancel)()
	s, err := c.open(openCtx, ep, header, log)
	if err == nil {
		return s, nil
	}
	if c.conns.closed() {
		return nil, fmt.Errorf("failed to open a callout stream: %w", internalgrpc.ErrDialerClosed)
	}
	// A connection attempt ends by a timer of its own, which can be ahead of the
	// context's. The caller reads from the context that the time is up.
	if end, ok := ctx.Deadline(); ok && !time.Now().Before(end) { // realtime: ready budget
		<-ctx.Done()
	}
	// Not wrapped: a cause can repeat what the other end sent.
	cause := redact(err, header)
	switch ctx.Err() {
	case nil:
		err = fmt.Errorf("failed to open a callout stream: %s", cause)
	case context.Canceled:
		log.Debug("caller left while an endpoint was not ready yet")
		return nil, fmt.Errorf("the endpoint was not ready yet: %w", ctx.Err())
	default:
		err = fmt.Errorf("the endpoint was not ready in time (%s): %w", cause, ctx.Err())
	}
	log.Error("endpoint could not be reached", "err", err)
	return nil, err
}

func (c *Client) open(ctx context.Context, ep *internalgrpc.Endpoint, header http.Header, log *slog.Logger) (*stream, error) {
	u, err := ParseURL(ep.URL)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}
	if err := c.addLogins(ctx, ep, header); err != nil {
		return nil, err
	}
	for {
		conn, kept, err := c.conns.take(ctx, u)
		if err != nil {
			return nil, err
		}
		s := &stream{conns: c.conns, conn: conn, header: header, callbacks: c.options.Callbacks, log: log}
		answered, err := s.open(ctx, u)
		if err == nil {
			return s, nil
		}
		s.Close()
		// A kept connection may have broken unnoticed. It is not used again, so
		// this ends with a new connection at the latest.
		if !kept || answered || ctx.Err() != nil {
			return nil, err
		}
	}
}

// addLogins adds what proves to the endpoint, and to the platform it runs on,
// who calls.
func (c *Client) addLogins(ctx context.Context, ep *internalgrpc.Endpoint, header http.Header) error {
	if c.options.Token != nil {
		token, err := c.options.Token(ctx, ep.URL, ep.TenantID)
		if err != nil {
			return fmt.Errorf("failed to get a callout token: %w", err)
		}
		header.Set(calloutstream.TokenKey, token)
	}
	if ep.Login == LoginGoogle {
		token, err := c.google.token(ctx, ep.URL)
		if err != nil {
			return fmt.Errorf("failed to get a Google ID token: %w", err)
		}
		header.Set(serverlessKey, "Bearer "+token)
	}
	return nil
}

// redact returns err's text without the logins in header and the other secrets.
// The other end knows them, and an error can hold text it chose.
func redact(err error, header http.Header, secrets ...string) string {
	secrets = append(secrets, header.Get(calloutstream.TokenKey), strings.TrimPrefix(header.Get(serverlessKey), "Bearer "))
	text := err.Error()
	for _, secret := range secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[redacted]")
		}
	}
	return text
}
