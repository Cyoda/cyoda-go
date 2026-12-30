package endpoint

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	"github.com/cyoda/cyoda-go/internal/calloutstream"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
)

// A gRPC message on the wire: one byte that says whether it is compressed, four
// for its length, and the message.
const messagePrefix = 5

var (
	errStreamClosed = errors.New("the callout stream is closed")
	errTooLarge     = fmt.Errorf("a message has more than %d bytes", calloutstream.MaxMessage)
)

// endedError says that the server ended the stream in good order.
type endedError struct{ code codes.Code }

// The server's own text is left out: it could repeat the token.
func (e endedError) Error() string {
	return "the server ended the stream with status " + e.code.String()
}

// stream is one callout stream, and implements internalgrpc.EndpointStream.
type stream struct {
	conns     *connections
	conn      *connection
	header    http.Header
	callbacks func(conn net.Conn, pass string) (stop func())
	log       *slog.Logger

	cancel context.CancelFunc
	// out takes one whole message per Write and passes them on one after
	// another. Closing it fails the Write in progress and every later one.
	out    *io.PipeWriter
	resp   *http.Response // nil until the server has answered
	broken bool           // the connection is not to be used again

	work        atomic.Pointer[work] // nil until the work is sent
	sawCallback atomic.Bool
	ended       chan struct{} // closed when the receive loop is done
	end         ending        // set before ended is closed
}

// open starts the stream and waits for ready. answered reports whether the
// server has answered on the connection. After an error the caller calls Close.
func (s *stream) open(ctx context.Context, u *url.URL) (answered bool, err error) {
	// The stream outlives ctx, which bounds only the opening.
	streamCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	s.cancel = cancel
	stop := context.AfterFunc(ctx, cancel)
	defer stop()

	body, out := io.Pipe()
	s.out = out
	req := (&http.Request{
		Method:        http.MethodPost,
		URL:           &url.URL{Scheme: u.Scheme, Host: u.Host, Path: cyodapb.CalloutService_Callout_FullMethodName},
		Header:        s.header,
		Body:          body,
		ContentLength: -1,
	}).WithContext(streamCtx)

	s.broken = true
	s.resp, err = s.conn.RoundTrip(req)
	if err != nil {
		return false, fmt.Errorf("failed to start the stream: %w", err)
	}
	s.conns.share(s.conn)
	if s.resp.StatusCode != http.StatusOK {
		return true, fmt.Errorf("the server answered with HTTP status %d", s.resp.StatusCode)
	}
	if !strings.HasPrefix(s.resp.Header.Get("Content-Type"), "application/grpc") {
		return true, errors.New("the server does not answer as a gRPC server")
	}
	first, err := s.receive()
	if err != nil {
		s.broken = !errors.As(err, new(endedError))
		return true, fmt.Errorf("the endpoint did not become ready: %w", err)
	}
	if first.GetReady() == nil {
		return true, errors.New("the first frame is not ready")
	}
	if !stop() {
		return true, context.Cause(ctx)
	}
	s.broken = false
	s.ended = make(chan struct{})
	go func() {
		s.end = s.receiveAll()
		close(s.ended)
		s.out.CloseWithError(errStreamClosed) // nothing more is to be sent
	}()
	return true, nil
}

// Deliver implements internalgrpc.EndpointStream.
func (s *stream) Deliver(ctx context.Context, ce *cepb.CloudEvent, pass string) internalgrpc.Delivery {
	end := s.deliver(ctx, ce, pass)
	end.SawCallback = s.sawCallback.Load()
	s.broken = end.cause != nil && !errors.As(end.cause, new(endedError))
	if end.cause != nil && (end.NotDelivered || end.Lost) {
		// The caller logs the failed try at ERROR. It does not know the cause.
		s.log.Warn("callout stream failed", "err", redact(end.cause, s.header, pass))
	}
	return end.Delivery
}

func (s *stream) deliver(ctx context.Context, ce *cepb.CloudEvent, pass string) ending {
	message, err := encode(&cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_Work{Work: ce}})
	if err != nil {
		return notDelivered(fmt.Errorf("the work cannot be sent: %w", err))
	}
	select {
	case <-s.ended:
		return notDelivered(s.end.cause)
	default:
	}

	w := &work{}
	if pass != "" {
		w.tunnel = calloutstream.New(s.sendTunnel)
		// Closed here and not by the receive loop, which may be waiting in Feed.
		defer w.tunnel.Close()
	}
	s.work.Store(w) // before the work is sent: the answer to it may follow at once

	stop := context.AfterFunc(ctx, func() { s.out.CloseWithError(errStreamClosed) })
	sent, err := s.out.Write(message)
	stop()
	if err != nil && sent == 0 && ctx.Err() == nil {
		return notDelivered(fmt.Errorf("the stream broke before the work: %w", err))
	}
	if err == nil && pass != "" {
		// Not earlier: the server end of an HTTP/2 connection begins with a
		// write, and nothing may come before the work.
		defer s.callbacks(w.tunnel, pass)()
	}

	select {
	case <-s.ended:
	case <-ctx.Done():
	}
	select {
	case <-s.ended:
		// The end of ctx breaks a send off, and the stream with it.
		if !s.end.Lost || ctx.Err() == nil {
			return s.end
		}
	default:
	}
	return ending{cause: ctx.Err()}
}

// work is what the receive loop must know of the work.
type work struct {
	tunnel *calloutstream.Conn // nil if the callout has no callbacks
}

// ending is how a stream ended. cause is set if that was not by a frame.
type ending struct {
	internalgrpc.Delivery
	cause error
}

func lost(cause error) ending {
	return ending{Delivery: internalgrpc.Delivery{Lost: true}, cause: cause}
}

func notDelivered(cause error) ending {
	return ending{Delivery: internalgrpc.Delivery{NotDelivered: true}, cause: cause}
}

// receiveAll receives until a frame or a failure ends the try.
func (s *stream) receiveAll() ending {
	var watch requestWatch
	for {
		f, err := s.receive()
		if errors.Is(err, errTooLarge) {
			// Nothing but an answer is ever as large.
			return ending{Delivery: internalgrpc.Delivery{AppFailed: true, Reason: cyodapb.AppFailed_TOO_LARGE}, cause: err}
		}
		if err != nil {
			return lost(err)
		}
		w := s.work.Load()
		if w == nil {
			return lost(errors.New("a frame came before the work was sent"))
		}
		switch frame := f.GetFrame().(type) {
		case *cyodapb.CalloutFrame_Answer:
			return ending{Delivery: internalgrpc.Delivery{Answer: frame.Answer}}
		case *cyodapb.CalloutFrame_NotDelivered:
			return ending{Delivery: internalgrpc.Delivery{NotDelivered: true}}
		case *cyodapb.CalloutFrame_AppFailed:
			return ending{Delivery: internalgrpc.Delivery{
				AppFailed: true, Reason: frame.AppFailed.GetReason(), Status: int(frame.AppFailed.GetStatus())}}
		case *cyodapb.CalloutFrame_Tunnel:
			if w.tunnel == nil {
				return lost(errors.New("callback bytes came for a callout without callbacks"))
			}
			if watch.sees(frame.Tunnel) {
				s.sawCallback.Store(true)
			}
			// It fails only when the callbacks have ended. An answer can still
			// come.
			_ = w.tunnel.Feed(frame.Tunnel)
		default:
			return lost(errors.New("a frame came that may not follow the work"))
		}
	}
}

func (s *stream) sendTunnel(p []byte) error {
	message, err := encode(&cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_Tunnel{Tunnel: p}})
	if err != nil {
		return err
	}
	_, err = s.out.Write(message)
	return err
}

// Close implements internalgrpc.EndpointStream.
func (s *stream) Close() {
	s.cancel()
	s.out.CloseWithError(errStreamClosed)
	if s.broken {
		s.conns.retire(s.conn) // before the callout's next try looks for one
	}
	// Closing the body waits for the connection while another stream writes to
	// it, and the callout does not.
	go func() {
		if s.resp != nil {
			_ = s.resp.Body.Close()
		}
		s.conns.release(s.conn)
	}()
}

// encode returns f as a message on the wire.
func encode(f *cyodapb.CalloutFrame) ([]byte, error) {
	b, err := proto.MarshalOptions{}.MarshalAppend(make([]byte, messagePrefix, messagePrefix+proto.Size(f)), f)
	if err != nil {
		return nil, fmt.Errorf("failed to encode a frame: %w", err)
	}
	size := len(b) - messagePrefix
	if size > calloutstream.MaxMessage {
		return nil, errTooLarge
	}
	binary.BigEndian.PutUint32(b[1:], uint32(size))
	return b, nil
}

// receive returns the next frame.
func (s *stream) receive() (*cyodapb.CalloutFrame, error) {
	var prefix [messagePrefix]byte
	if _, err := io.ReadFull(s.resp.Body, prefix[:]); err == io.EOF {
		return nil, endedError{s.status()}
	} else if err != nil {
		return nil, err
	}
	if prefix[0] != 0 {
		return nil, errors.New("a message is compressed")
	}
	size := binary.BigEndian.Uint32(prefix[1:])
	if size > calloutstream.MaxMessage {
		return nil, errTooLarge
	}
	message := make([]byte, size)
	if _, err := io.ReadFull(s.resp.Body, message); err != nil {
		return nil, fmt.Errorf("a message is cut off: %w", err)
	}
	f := new(cyodapb.CalloutFrame)
	if err := proto.Unmarshal(message, f); err != nil {
		return nil, errors.New("a message is not a frame")
	}
	return f, nil
}

// status is the gRPC status at the end of the stream. A server that sent nothing
// else puts it in the header.
func (s *stream) status() codes.Code {
	text := s.resp.Trailer.Get("Grpc-Status")
	if text == "" {
		text = s.resp.Header.Get("Grpc-Status")
	}
	code, err := strconv.ParseUint(text, 10, 32)
	if err != nil {
		return codes.Unknown
	}
	return codes.Code(code)
}

// requestWatch reads along with what an HTTP/2 client sends and tells when a
// request begins. The connection itself opens without one.
type requestWatch struct {
	begun  bool   // the client's preface is behind
	skip   int    // bytes to pass over before the next frame's header
	header []byte // the part of that header that has come
}

// The parts of HTTP/2 a requestWatch knows.
const (
	http2Preface     = len("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n")
	http2FrameHeader = 9
	http2HeadersType = 1 // the frame that begins a request
)

// sees takes the next bytes and reports whether a request begins in them.
func (w *requestWatch) sees(p []byte) bool {
	if !w.begun {
		w.begun, w.skip = true, http2Preface
	}
	for len(p) > 0 {
		if w.skip > 0 {
			n := min(w.skip, len(p))
			w.skip, p = w.skip-n, p[n:]
			continue
		}
		n := min(http2FrameHeader-len(w.header), len(p))
		w.header, p = append(w.header, p[:n]...), p[n:]
		if len(w.header) < http2FrameHeader {
			break
		}
		if w.header[3] == http2HeadersType {
			return true
		}
		w.skip = int(w.header[0])<<16 | int(w.header[1])<<8 | int(w.header[2])
		w.header = w.header[:0]
	}
	return false
}
