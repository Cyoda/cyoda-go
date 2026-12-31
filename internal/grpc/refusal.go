package grpc

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	cyodapb "github.com/cyoda/cyoda-go/api/grpc/cyoda"
	"github.com/cyoda/cyoda-go/internal/common"
)

// WriteRefusal answers a request that goes no further than this HTTP handler,
// in the form its client expects: a REST request with the problem response of
// common.WriteError, an entity or search RPC with its own error envelope, any
// other RPC with the gRPC status code. It writes the refusal's one log line.
//
// The request's body is not read, so the envelope names no request id, as that
// of a stream refused before its message is read.
func WriteRefusal(w http.ResponseWriter, r *http.Request, appErr *common.AppError, code codes.Code) {
	if !IsGRPC(r) {
		common.WriteError(w, r, appErr)
		return
	}
	ctx := withRequestEvent(common.WithDiagnostics(r.Context()), rpcName(r.URL.Path), "", "")
	envelope := refusalEnvelope(r.URL.Path)
	if envelope == nil {
		writeGRPCStatus(w, code, common.ReportError(ctx, appErr, requestAttrs(ctx)...))
		return
	}
	message, err := envelopeMessage(ctx, envelope, appErr)
	if err != nil {
		writeInternal(ctx, w, common.Internal("failed to answer a refusal", err))
		return
	}
	w.Header().Set("Content-Type", "application/grpc")
	if _, err := w.Write(message); err != nil {
		// The client has gone.
		return
	}
	writeGRPCStatus(w, codes.OK, "")
}

// refusalEnvelope is the error envelope of an entity or search RPC, nil for any
// other.
func refusalEnvelope(fullMethod string) envelopeFn {
	switch fullMethod {
	case cyodapb.CloudEventsService_EntityManage_FullMethodName,
		cyodapb.CloudEventsService_EntityManageCollection_FullMethodName:
		return entityTransactionError
	case cyodapb.CloudEventsService_EntitySearch_FullMethodName,
		cyodapb.CloudEventsService_EntitySearchCollection_FullMethodName:
		return entityResponseError
	}
	return nil
}

// envelopeMessage is the envelope for err as one gRPC message on the wire: a
// byte that says it is not compressed, its length, and the message.
func envelopeMessage(ctx context.Context, envelope envelopeFn, err error) ([]byte, error) {
	ce, err := envelope(ctx, "", err)
	if err != nil {
		return nil, fmt.Errorf("failed to build the error envelope: %w", err)
	}
	body, err := proto.Marshal(ce)
	if err != nil {
		return nil, fmt.Errorf("failed to encode the error envelope: %w", err)
	}
	return append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(body))), body...), nil
}

// writeInternal answers with codes.Internal and logs appErr, both with the same
// ticket.
func writeInternal(ctx context.Context, w http.ResponseWriter, appErr *common.AppError) {
	writeGRPCStatus(w, codes.Internal, common.ReportError(ctx, appErr, requestAttrs(ctx)...))
}

// writeGRPCStatus ends a gRPC answer with its status.
func writeGRPCStatus(w http.ResponseWriter, code codes.Code, message string) {
	h := w.Header()
	h.Set("Content-Type", "application/grpc")
	h.Set(http.TrailerPrefix+"Grpc-Status", strconv.Itoa(int(code)))
	// gRPC sends the text percent-encoded.
	h.Set(http.TrailerPrefix+"Grpc-Message", url.PathEscape(message))
}
