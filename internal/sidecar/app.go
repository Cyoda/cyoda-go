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
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	"github.com/cyoda/cyoda-go/internal/calloutstream"
	internalgrpc "github.com/cyoda/cyoda-go/internal/grpc"
)

// responseTypes gives the type of the answer to each type of callout.
var responseTypes = map[string]string{
	internalgrpc.EntityProcessorCalculationRequest: internalgrpc.EntityProcessorCalculationResponse,
	internalgrpc.EntityCriteriaCalculationRequest:  internalgrpc.EntityCriteriaCalculationResponse,
	internalgrpc.EntityFunctionCalculationRequest:  internalgrpc.EntityFunctionCalculationResponse,
}

// Application is the web service that does the work.
type Application struct {
	url       string
	transport *http.Transport

	refusedOnce sync.Once
	refused     chan struct{}
}

// NewApplication returns the application to which callouts are posted at url.
func NewApplication(url string) *Application {
	return &Application{
		url: url,
		transport: &http.Transport{
			// Every callout gets a connection of its own. An application may
			// close an idle one at any time, and a callout sent on it at that
			// moment would be lost without a way to tell whether it ran.
			DisableKeepAlives: true,
			// The answer is passed on as the application wrote it.
			DisableCompression: true,
		},
		refused: make(chan struct{}),
	}
}

// Refused returns a channel that is closed once the application has refused a
// connection for a callout, which says that it no longer runs.
func (a *Application) Refused() <-chan struct{} { return a.refused }

// Post sends a callout to the application and returns the frame that ends the
// try: its answer, not_delivered if no connection to it could be made, so that
// it cannot have seen the callout, or app_failed. The type of ce is a key of
// responseTypes. When ctx ends, the request is cancelled and the frame says
// nothing about the application.
func (a *Application) Post(ctx context.Context, ce *cepb.CloudEvent) *cyodapb.CalloutFrame {
	connected := false
	resp, err := a.send(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		// Runs within send, before the first byte of the request is written.
		GotConn: func(httptrace.GotConnInfo) { connected = true },
	}), ce)
	if err != nil && !connected {
		if errors.Is(err, syscall.ECONNREFUSED) {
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
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.url, strings.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("failed to build the request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("ce-id", headerText(ce.Id))
	req.Header.Set("ce-type", headerText(ce.Type))
	req.Header.Set("ce-source", headerText(ce.Source))
	req.Header.Set("ce-specversion", headerText(ce.SpecVersion))
	for name, v := range ce.Attributes {
		req.Header.Set("ce-"+name, headerText(attributeText(v)))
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
