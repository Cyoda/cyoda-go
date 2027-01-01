package messaging

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/strictjson"

	genapi "github.com/cyoda/cyoda-go/api"
	"github.com/cyoda/cyoda-go/internal/common"
)

// Handler implements the edge messaging endpoints.
type Handler struct {
	factory spi.StoreFactory
	uuids   spi.UUIDGenerator
}

// New creates a Handler with the given StoreFactory and UUIDGenerator.
func New(factory spi.StoreFactory, uuids spi.UUIDGenerator) *Handler {
	return &Handler{factory: factory, uuids: uuids}
}

// NewMessage creates and stores a new edge message.
func (h *Handler) NewMessage(w http.ResponseWriter, r *http.Request, subject string, params genapi.NewMessageParams) {
	r.Body = http.MaxBytesReader(w, r.Body, 10*1024*1024)

	// Messaging has no transaction and no joined path of its own, but the
	// txjoin middleware is global — a routed compute-node callback can still
	// present a joined tx on ctx here, so the reject-on-joined rule (spec D7)
	// applies uniformly even though this handler never begins a tx.
	opCtx := r.Context()
	if params.TransactionTimeoutMillis != nil {
		if appErr := common.ValidateRequestTimeoutMillis(*params.TransactionTimeoutMillis); appErr != nil {
			common.WriteError(w, r, appErr)
			return
		}
		if spi.GetTransaction(opCtx) != nil {
			common.WriteError(w, r, common.Operational(http.StatusBadRequest, common.ErrCodeBadRequest,
				"transactionTimeoutMillis is not supported on a request that joins an open transaction"))
			return
		}
		var cancel context.CancelFunc
		opCtx, cancel = common.WithRequestTimeout(opCtx, *params.TransactionTimeoutMillis)
		defer cancel()
	}

	rawBody, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			common.WriteError(w, r, common.Operational(http.StatusRequestEntityTooLarge, common.ErrCodeBadRequest, "request payload exceeds maximum allowed limit of 10MB"))
			return
		}
		common.WriteError(w, r, common.Internal("failed to read request body", err))
		return
	}

	var envelope struct {
		Payload  json.RawMessage `json:"payload"`
		MetaData map[string]any  `json:"metaData"`
	}
	if err := strictjson.Decode(rawBody, &envelope); err != nil {
		common.WriteError(w, r, common.InvalidBody(err))
		return
	}

	if envelope.Payload == nil {
		common.WriteError(w, r, common.Operational(http.StatusBadRequest, common.ErrCodeBadRequest, "missing required field: payload"))
		return
	}

	// Compact the payload JSON to normalize whitespace (matches Cyoda Cloud
	// behavior). strictjson.Decode above validated envelope.Payload as one
	// JSON value, so Compact cannot fail.
	var compacted bytes.Buffer
	_ = json.Compact(&compacted, envelope.Payload)
	payloadString := compacted.String()

	attributed, executor := spi.AttributionFor(opCtx)
	header := spi.MessageHeader{
		Subject:         subject,
		ContentType:     params.ContentType,
		ContentLength:   params.ContentLength,
		ContentEncoding: "UTF-8",
		MessageID:       derefStr(params.XMessageID),
		UserID:          attributed.ID,
		AttributedKind:  attributed.Kind,
		Executor:        executor,
		Recipient:       derefStr(params.XRecipient),
		ReplyTo:         derefStr(params.XReplyTo),
		CorrelationID:   derefStr(params.XCorrelationID),
	}
	if params.ContentEncoding != nil {
		header.ContentEncoding = *params.ContentEncoding
	}

	metaData := spi.MessageMetaData{
		Values:        make(map[string]any),
		IndexedValues: make(map[string]any),
	}
	for k, v := range envelope.MetaData {
		metaData.IndexedValues[k] = v
	}

	id := uuid.UUID(h.uuids.NewTimeUUID())
	txID := uuid.UUID(h.uuids.NewTimeUUID())

	store, err := h.factory.MessageStore(opCtx)
	if err != nil {
		if appErr := common.ClassifyRequestTimeout(opCtx, err, common.ErrCodeTransactionTimeout); appErr != nil {
			common.WriteError(w, r, appErr)
			return
		}
		common.WriteError(w, r, common.Internal("failed to get message store", err))
		return
	}

	// Spec D2: the Save is this path's commit boundary — pre-check then shield,
	// so a 408 can only mean the save never began (save-wins). The pre-check's
	// ClassifyRequestTimeout returns nil for a bare context.Canceled (only
	// DeadlineExceeded qualifies for 408); that case falls back to a 500 —
	// the client disconnecting is not "nothing was committed by design", it's
	// an aborted request.
	if err := opCtx.Err(); err != nil {
		if appErr := common.ClassifyRequestTimeout(opCtx, err, common.ErrCodeTransactionTimeout); appErr != nil {
			common.WriteError(w, r, appErr)
			return
		}
		common.WriteError(w, r, common.Internal("request cancelled before save", err))
		return
	}
	saveErr := common.ShieldedCommit(opCtx, func(saveCtx context.Context) error {
		return store.Save(saveCtx, id.String(), header, metaData, strings.NewReader(payloadString))
	})
	if saveErr != nil {
		common.WriteError(w, r, common.Internal("failed to save message", saveErr))
		return
	}

	resp := []map[string]any{
		{
			"entityIds":     []string{id.String()},
			"transactionId": txID.String(),
		},
	}
	common.WriteJSON(w, http.StatusOK, resp)
}

// GetMessage retrieves an edge message by ID.
func (h *Handler) GetMessage(w http.ResponseWriter, r *http.Request, messageId uuid.UUID) {
	store, err := h.factory.MessageStore(r.Context())
	if err != nil {
		common.WriteError(w, r, common.Internal("failed to get message store", err))
		return
	}

	msgIDStr := messageId.String()
	header, metaData, payloadReader, err := store.Get(r.Context(), msgIDStr)
	if err != nil {
		if errors.Is(err, spi.ErrNotFound) {
			appErr := common.Operational(http.StatusNotFound, common.ErrCodeEntityNotFound, fmt.Sprintf("message id=%s not found", msgIDStr))
			appErr.Props = map[string]any{"messageId": msgIDStr}
			common.WriteError(w, r, appErr)
			return
		}
		common.WriteError(w, r, common.Internal("failed to get message", err))
		return
	}
	defer payloadReader.Close()

	payloadBytes, err := io.ReadAll(payloadReader)
	if err != nil {
		common.WriteError(w, r, common.Internal("failed to read message payload", err))
		return
	}

	respHeader := map[string]any{
		"subject":         header.Subject,
		"contentType":     header.ContentType,
		"contentLength":   header.ContentLength,
		"contentEncoding": header.ContentEncoding,
	}
	if header.MessageID != "" {
		respHeader["messageId"] = header.MessageID
	}
	if header.UserID != "" {
		respHeader["userId"] = header.UserID
	}
	if header.AttributedKind != "" {
		respHeader["attributedKind"] = header.AttributedKind
	}
	if header.Executor.ID != "" {
		respHeader["executedBy"] = map[string]any{
			"id":   header.Executor.ID,
			"kind": header.Executor.Kind,
		}
	}
	if header.Recipient != "" {
		respHeader["recipient"] = header.Recipient
	}
	if header.ReplyTo != "" {
		respHeader["replyTo"] = header.ReplyTo
	}
	if header.CorrelationID != "" {
		respHeader["correlationId"] = header.CorrelationID
	}

	// Flat metadata map — symmetric with the submitted `metaData`. The
	// values/indexedValues split and the injected typeReferences were
	// cyoda-cloud indexing artifacts, not part of the cyoda-go contract.
	metaMap := map[string]any{}
	// IndexedValues is merged last, so it wins on a key collision — which is
	// currently impossible: cyoda-go routes all client metaData to IndexedValues,
	// leaving Values empty.
	for k, v := range metaData.Values {
		metaMap[k] = v
	}
	for k, v := range metaData.IndexedValues {
		metaMap[k] = v
	}

	resp := map[string]any{
		"header":   respHeader,
		"metaData": metaMap,
		// json.RawMessage embeds the payload as-is (fixes the JSON-in-string defect).
		"content": json.RawMessage(payloadBytes),
	}

	common.WriteJSON(w, http.StatusOK, resp)
}

// DeleteMessage deletes a single edge message by ID.
func (h *Handler) DeleteMessage(w http.ResponseWriter, r *http.Request, messageId uuid.UUID) {
	store, err := h.factory.MessageStore(r.Context())
	if err != nil {
		common.WriteError(w, r, common.Internal("failed to get message store", err))
		return
	}

	msgIDStr := messageId.String()
	// Check existence by trying to get first
	_, _, rc, err := store.Get(r.Context(), msgIDStr)
	if err != nil {
		if errors.Is(err, spi.ErrNotFound) {
			appErr := common.Operational(http.StatusNotFound, common.ErrCodeEntityNotFound, fmt.Sprintf("message id=%s not found", msgIDStr))
			appErr.Props = map[string]any{"messageId": msgIDStr}
			common.WriteError(w, r, appErr)
			return
		}
		common.WriteError(w, r, common.Internal("failed to check message", markClientGone(r.Context(), err)))
		return
	}
	rc.Close()

	if err := store.Delete(r.Context(), msgIDStr); err != nil {
		common.WriteError(w, r, common.Internal("failed to delete message", markClientGone(r.Context(), err)))
		return
	}

	common.WriteJSON(w, http.StatusOK, map[string]any{
		"entityIds": []string{msgIDStr},
	})
}

// DeleteMessages deletes multiple edge messages by ID.
func (h *Handler) DeleteMessages(w http.ResponseWriter, r *http.Request, params genapi.DeleteMessagesParams) {
	r.Body = http.MaxBytesReader(w, r.Body, 10*1024*1024)

	rawBody, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			common.WriteError(w, r, common.Operational(http.StatusRequestEntityTooLarge, common.ErrCodeBadRequest, "request payload exceeds maximum allowed limit of 10MB"))
			return
		}
		common.WriteError(w, r, common.Internal("failed to read request body", err))
		return
	}

	var ids []string
	if err := strictjson.Decode(rawBody, &ids); err != nil {
		common.WriteError(w, r, common.InvalidBody(err))
		return
	}

	// The body declares `format: uuid`, which names the canonical hyphenated
	// form — and that is the only form any message is ever stored under, since
	// every save keys the blob or the row by uuid.UUID.String(). uuid.Parse is
	// laxer: it also accepts a braced form, a urn:uuid: prefix, an undashed
	// 32-hex run and uppercase hex. Those parsed cleanly and were then
	// forwarded verbatim to the store, where they matched nothing, so the
	// caller received 200 and success:true for a delete that removed nothing.
	// An id that cannot match is a client error, not a silent no-op. No
	// request that succeeded before is affected: a non-canonical id never
	// deleted anything on any backend.
	for _, id := range ids {
		if parsed, err := uuid.Parse(id); err != nil || parsed.String() != id {
			common.WriteError(w, r, common.Operational(http.StatusBadRequest, common.ErrCodeBadRequest,
				"id list contains a value that is not a canonical UUID"))
			return
		}
	}

	// Messaging has no transaction and no joined path of its own, but the
	// txjoin middleware is global — a routed compute-node callback can still
	// present a joined tx on ctx here, so the reject-on-joined rule (spec D7)
	// applies uniformly even though this handler never begins a tx.
	batchSize := 0
	if params.TransactionSize != nil {
		if *params.TransactionSize < 1 {
			common.WriteError(w, r, common.Operational(http.StatusBadRequest, common.ErrCodeBadRequest,
				"transactionSize must be a positive integer"))
			return
		}
		if spi.GetTransaction(r.Context()) != nil {
			common.WriteError(w, r, common.Operational(http.StatusBadRequest, common.ErrCodeBadRequest,
				"transactionSize is not supported on a request that joins an open transaction"))
			return
		}
		batchSize = int(*params.TransactionSize)
	}

	store, err := h.factory.MessageStore(r.Context())
	if err != nil {
		common.WriteError(w, r, common.Internal("failed to get message store", err))
		return
	}

	if batchSize == 0 {
		if err := store.DeleteBatch(r.Context(), ids); err != nil {
			common.WriteError(w, r, common.Internal("failed to delete messages", markClientGone(r.Context(), err)))
			return
		}

		resp := []map[string]any{
			{
				"entityIds": ids,
				"success":   true,
			},
		}
		common.WriteJSON(w, http.StatusOK, resp)
		return
	}

	// Spec D4: one store call per chunk of <=batchSize ids, one response
	// element per chunk; a failed chunk reports success:false but does not
	// stop later chunks from being attempted.
	resp := make([]map[string]any, 0, (len(ids)+batchSize-1)/batchSize)
	for start := 0; start < len(ids); start += batchSize {
		// Generic cancellation check between chunks (spec D9) — mirrors the
		// entity-side batch loop's between-batches check (deleteBatched in
		// internal/domain/entity/service.go). Unlike that path there is no
		// tx to roll back here and earlier chunks are already durable, but
		// the array response is the only channel to report progress, and an
		// aborted request's response likely never reaches the disconnected
		// client anyway. Fail closed: stop attempting further chunks and
		// error the whole request rather than fabricate elements — success
		// or failure — for chunks that were never attempted.
		if ctxErr := r.Context().Err(); ctxErr != nil {
			common.WriteError(w, r, common.Internal("delete aborted by context cancellation", common.ClientGone(ctxErr)))
			return
		}
		end := min(start+batchSize, len(ids))
		chunk := ids[start:end]
		err := store.DeleteBatch(r.Context(), chunk)
		if err != nil {
			// The element says only success:false, so this line is the one
			// report of the cause.
			appErr := common.Internal("failed to delete a batch of messages", markClientGone(r.Context(), err))
			if appErr.OperationalLogLevel() < slog.LevelWarn {
				appErr.WithLogLevel(slog.LevelWarn)
			}
			common.LogError(r.Context(), appErr, "pkg", "messaging", "batchStart", start)
		}
		resp = append(resp, map[string]any{"entityIds": chunk, "success": err == nil})
	}
	common.WriteJSON(w, http.StatusOK, resp)
}

// markClientGone marks the error of a store call that ran on the request's own
// context when that context's cancellation is what ended it: the client went
// away.
func markClientGone(ctx context.Context, err error) error {
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		return common.ClientGone(err)
	}
	return err
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
