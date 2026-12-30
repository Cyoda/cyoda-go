// Package sidecar is a compute node for an application that speaks only HTTP:
// it takes callouts from a cyoda node over a gRPC stream and posts them to the
// application.
package sidecar

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	"github.com/cyoda/cyoda-go/internal/calloutstream"
	"github.com/cyoda/cyoda-go/internal/common"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
)

// responseTypes gives the type of the answer to each type of callout.
var responseTypes = map[string]string{
	internalgrpc.EntityProcessorCalculationRequest: internalgrpc.EntityProcessorCalculationResponse,
	internalgrpc.EntityCriteriaCalculationRequest:  internalgrpc.EntityCriteriaCalculationResponse,
	internalgrpc.EntityFunctionCalculationRequest:  internalgrpc.EntityFunctionCalculationResponse,
}

// checkWork refuses an event that no request to the application can stand for:
// one of an unknown type, or with an attribute name that CloudEvents does not
// allow, which might be no header name either.
func checkWork(ce *cepb.CloudEvent) error {
	if _, known := responseTypes[ce.GetType()]; !known {
		return errors.New("not a callout of a known type")
	}
	for name := range ce.Attributes {
		if name == "" || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789") != "" {
			return errors.New("an attribute name is not made of lower-case letters and digits")
		}
	}
	return nil
}

// Application is the web service that does the work.
type Application struct {
	url       *url.URL
	transport *http.Transport

	refusedOnce sync.Once
	refused     chan struct{}
}

// NewApplication returns the application to which callouts are posted at
// address, an http or https URL with a host and without a user. The error does
// not repeat the address, which may hold a password.
func NewApplication(address string) (*Application, error) {
	u, err := parseServerURL(address)
	if err != nil {
		return nil, err
	}
	var http1 http.Protocols
	http1.SetHTTP1(true)
	dialer := net.Dialer{Timeout: probeTimeout}
	return &Application{
		url: u,
		transport: &http.Transport{
			// Every callout gets a connection of its own. An application may
			// close an idle one at any time, and a callout sent on it at that
			// moment would be lost without a way to tell whether it ran.
			// HTTP/2 is left out because its connections are kept for reuse
			// whatever DisableKeepAlives says.
			DisableKeepAlives: true,
			Protocols:         &http1,
			// An application that cannot be reached has not seen the callout.
			// Another try may still have the time.
			DialContext:         dialer.DialContext,
			TLSHandshakeTimeout: probeTimeout,
			// The answer is passed on as the application wrote it.
			DisableCompression: true,
		},
		refused: make(chan struct{}),
	}, nil
}

// parseServerURL parses the address of a server: an http or https URL with a
// host, without a user, and with a port that exists if it has one. No error
// repeats a part of address, which may hold a password.
func parseServerURL(address string) (*url.URL, error) {
	u, err := url.Parse(address)
	if err != nil {
		return nil, errors.New("not a valid URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, errors.New("the URL must begin with http:// or https://")
	}
	if u.Hostname() == "" {
		return nil, errors.New("the URL names no host")
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return nil, errors.New("the port in the URL is not between 1 and 65535")
		}
	}
	if u.User != nil {
		return nil, errors.New("the URL must not name a user")
	}
	return u, nil
}

// Refused returns a channel that is closed once the application has refused a
// connection for a callout, which says that it no longer runs.
func (a *Application) Refused() <-chan struct{} { return a.refused }

// server returns the application's address without its path and query, which may
// hold a secret.
func (a *Application) server() string { return a.url.Scheme + "://" + a.url.Host }

const (
	// probePause is the time between two attempts to connect to an application
	// that does not listen yet. probeTimeout bounds one attempt, and connecting
	// for a callout.
	probePause   = 100 * time.Millisecond
	probeTimeout = 5 * time.Second
)

// awaitListening returns nil once the application accepts a connection, or the
// error of ctx when that ends first.
func (a *Application) awaitListening(ctx context.Context) error {
	port := a.url.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[a.url.Scheme]
	}
	dialer := net.Dialer{Timeout: probeTimeout}
	for logged := false; ; logged = true {
		conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(a.url.Hostname(), port))
		if err == nil {
			_ = conn.Close()
			return nil
		}
		if ctx.Err() == nil && !logged {
			slog.Info("waiting for the application to accept connections", "pkg", "sidecar", "application", a.server(), "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(probePause):
		}
	}
}

// Post sends a callout to the application and returns the frame that ends the
// try: its answer, not_delivered if no connection to it could be made, so that
// it cannot have seen the callout, or app_failed. ce has passed checkWork. When
// ctx ends, the request is cancelled and the frame says nothing about the
// application.
func (a *Application) Post(ctx context.Context, ce *cepb.CloudEvent) *cyodapb.CalloutFrame {
	connected := false
	resp, err := a.send(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		// Runs within send, before the first byte of the request is written.
		GotConn: func(httptrace.GotConnInfo) { connected = true },
	}), ce)
	if err != nil && !connected {
		if errors.Is(err, common.ConnRefused) {
			a.refusedOnce.Do(func() { close(a.refused) })
		}
		if ctx.Err() == nil {
			slog.Error("callout not delivered: cannot connect to the application", "pkg", "sidecar", "type", ce.Type, "eventId", ce.Id, "err", err)
		}
		return &cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_NotDelivered{NotDelivered: &cyodapb.NotDelivered{}}}
	}
	if err != nil {
		return appFailure(ctx, ce, &cyodapb.AppFailed{Reason: cyodapb.AppFailed_CONNECTION_LOST}, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return appFailure(ctx, ce, &cyodapb.AppFailed{Reason: cyodapb.AppFailed_STATUS, Status: int32(resp.StatusCode)}, nil)
	}
	if mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mediaType != "application/json" {
		return appFailure(ctx, ce, &cyodapb.AppFailed{Reason: cyodapb.AppFailed_NOT_JSON}, errors.New("the Content-Type is not application/json"))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, calloutstream.MaxMessage))
	if err != nil {
		return appFailure(ctx, ce, &cyodapb.AppFailed{Reason: cyodapb.AppFailed_CONNECTION_LOST}, err)
	}
	answer := &cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_Answer{Answer: &cepb.CloudEvent{
		Id:          uuid.NewString(),
		Source:      "cyoda-sidecar",
		SpecVersion: "1.0",
		Type:        responseTypes[ce.Type],
		Data:        &cepb.CloudEvent_TextData{TextData: string(body)},
	}}}
	// The envelope counts too, so a body cut off at the limit is always refused.
	if proto.Size(answer) > calloutstream.MaxMessage {
		return appFailure(ctx, ce, &cyodapb.AppFailed{Reason: cyodapb.AppFailed_TOO_LARGE}, nil)
	}
	if !utf8.Valid(body) || !json.Valid(body) {
		return appFailure(ctx, ce, &cyodapb.AppFailed{Reason: cyodapb.AppFailed_NOT_JSON}, errors.New("the body is not JSON"))
	}
	return answer
}

// send posts ce in the binary mode of the CloudEvents HTTP binding and returns
// the application's response. It follows no redirect.
func (a *Application) send(ctx context.Context, ce *cepb.CloudEvent) (*http.Response, error) {
	data := ce.GetTextData()
	if b := ce.GetBinaryData(); b != nil {
		data = string(b)
	}
	body := io.NopCloser(strings.NewReader(data))
	if data == "" {
		body = http.NoBody // any other body of length 0 counts as one of unknown length
	}
	req := (&http.Request{
		Method:        http.MethodPost,
		URL:           a.url,
		Header:        http.Header{},
		Body:          body,
		ContentLength: int64(len(data)),
	}).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("ce-id", headerText(ce.Id))
	req.Header.Set("ce-type", headerText(ce.Type))
	req.Header.Set("ce-source", headerText(ce.Source))
	req.Header.Set("ce-specversion", headerText(ce.SpecVersion))
	for name, v := range ce.Attributes {
		// The binding gives this one as Content-Type only.
		if name != "datacontenttype" {
			req.Header.Set("ce-"+name, headerText(attributeText(v)))
		}
	}
	return a.transport.RoundTrip(req)
}

// appFailure logs what the application did wrong and returns the frame that
// reports it.
func appFailure(ctx context.Context, ce *cepb.CloudEvent, f *cyodapb.AppFailed, cause error) *cyodapb.CalloutFrame {
	if ctx.Err() == nil {
		slog.Error("the application gave no answer to a callout", "pkg", "sidecar", "type", ce.Type, "eventId", ce.Id, "reason", f.Reason.String(), "status", f.Status, "err", cause)
	}
	return &cyodapb.CalloutFrame{Frame: &cyodapb.CalloutFrame_AppFailed{AppFailed: f}}
}

// attributeText returns the CloudEvents canonical string of an attribute.
func attributeText(v *cepb.CloudEvent_CloudEventAttributeValue) string {
	switch a := v.GetAttr().(type) {
	case *cepb.CloudEvent_CloudEventAttributeValue_CeBoolean:
		return strconv.FormatBool(a.CeBoolean)
	case *cepb.CloudEvent_CloudEventAttributeValue_CeInteger:
		return strconv.Itoa(int(a.CeInteger))
	case *cepb.CloudEvent_CloudEventAttributeValue_CeBytes:
		return base64.StdEncoding.EncodeToString(a.CeBytes)
	case *cepb.CloudEvent_CloudEventAttributeValue_CeUri:
		return a.CeUri
	case *cepb.CloudEvent_CloudEventAttributeValue_CeUriRef:
		return a.CeUriRef
	case *cepb.CloudEvent_CloudEventAttributeValue_CeTimestamp:
		return a.CeTimestamp.AsTime().Format(time.RFC3339Nano)
	default:
		return v.GetCeString()
	}
}

// headerText percent-encodes what the CloudEvents HTTP binding does not allow
// in a header value: a space, a double quote, a percent sign, and everything
// outside printable ASCII.
func headerText(s string) string {
	var b strings.Builder
	for i := range len(s) {
		if c := s[i]; c <= ' ' || c >= 0x7f || c == '"' || c == '%' {
			fmt.Fprintf(&b, "%%%02X", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}
