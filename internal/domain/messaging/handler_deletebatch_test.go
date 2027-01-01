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
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	spi "github.com/cyoda/cyoda-go-spi"

	genapi "github.com/cyoda/cyoda-go/api"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/plugins/memory"
)

// --- fakes ---

// fakeDeleteBatchStore records every DeleteBatch call (as a defensive copy of
// the ids slice, since the handler must not retain aliasing across chunks)
// and fails the call whose 0-based index is present in failOn.
type fakeDeleteBatchStore struct {
	spi.MessageStore
	mu     sync.Mutex
	calls  [][]string
	failOn map[int]error
}

func (s *fakeDeleteBatchStore) DeleteBatch(_ context.Context, ids []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := len(s.calls)
	cp := append([]string(nil), ids...)
	s.calls = append(s.calls, cp)
	return s.failOn[idx]
}

func (s *fakeDeleteBatchStore) snapshot() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]string, len(s.calls))
	copy(out, s.calls)
	return out
}

// fixedDeleteBatchFactory hands out a fixed MessageStore; every other
// accessor delegates to the wrapped factory unchanged.
type fixedDeleteBatchFactory struct {
	spi.StoreFactory
	store spi.MessageStore
}

func (f *fixedDeleteBatchFactory) MessageStore(_ context.Context) (spi.MessageStore, error) {
	return f.store, nil
}

// --- helpers ---

func newDeleteBatchHandler(store spi.MessageStore) *Handler {
	factory := &fixedDeleteBatchFactory{StoreFactory: memory.NewStoreFactory(), store: store}
	return New(factory, common.NewDefaultUUIDGenerator())
}

func newDeleteMessagesRequest(ctx context.Context, body string) *http.Request {
	r := httptest.NewRequest(http.MethodDelete, "/message", strings.NewReader(body))
	if ctx != nil {
		r = r.WithContext(ctx)
	}
	return r
}

func genIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = uuid.New().String()
	}
	return ids
}

func idsBody(ids []string) string {
	b, _ := json.Marshal(ids)
	return string(b)
}

func int32ptr(v int32) *int32 { return &v }

// --- Step 1 (RED) tests ---

// (a1) transactionSize=0 -> 400.
func TestDeleteMessages_TransactionSizeZero_400(t *testing.T) {
	store := &fakeDeleteBatchStore{}
	h := newDeleteBatchHandler(store)

	ids := genIDs(3)
	w := httptest.NewRecorder()
	h.DeleteMessages(w, newDeleteMessagesRequest(nil, idsBody(ids)), genapi.DeleteMessagesParams{TransactionSize: int32ptr(0)})

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
	}
	if len(store.snapshot()) != 0 {
		t.Fatalf("DeleteBatch must not be called on validation failure; got %d calls", len(store.snapshot()))
	}
}

// (a2) joined transaction + transactionSize present -> 400 (uniform rule, spec D7).
func TestDeleteMessages_JoinedTransaction_Rejected400(t *testing.T) {
	store := &fakeDeleteBatchStore{}
	h := newDeleteBatchHandler(store)

	ids := genIDs(3)
	ctx := spi.WithTransaction(context.Background(), &spi.TransactionState{ID: "tx-1"})
	w := httptest.NewRecorder()
	h.DeleteMessages(w, newDeleteMessagesRequest(ctx, idsBody(ids)), genapi.DeleteMessagesParams{TransactionSize: int32ptr(2)})

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
	}
	if len(store.snapshot()) != 0 {
		t.Fatalf("DeleteBatch must not be called on validation failure; got %d calls", len(store.snapshot()))
	}
}

// (b) 5 ids, transactionSize=2 -> 3 calls [2,2,1], 200 with 3 elements all success:true.
func TestDeleteMessages_Batched_Success(t *testing.T) {
	store := &fakeDeleteBatchStore{}
	h := newDeleteBatchHandler(store)

	ids := genIDs(5)
	w := httptest.NewRecorder()
	h.DeleteMessages(w, newDeleteMessagesRequest(nil, idsBody(ids)), genapi.DeleteMessagesParams{TransactionSize: int32ptr(2)})

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}

	calls := store.snapshot()
	if len(calls) != 3 {
		t.Fatalf("DeleteBatch call count = %d, want 3", len(calls))
	}
	wantSizes := []int{2, 2, 1}
	for i, want := range wantSizes {
		if len(calls[i]) != want {
			t.Errorf("call %d size = %d, want %d", i, len(calls[i]), want)
		}
	}

	var resp []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v; body: %s", err, w.Body.String())
	}
	if len(resp) != 3 {
		t.Fatalf("response element count = %d, want 3", len(resp))
	}
	for i, el := range resp {
		if el["success"] != true {
			t.Errorf("element %d success = %v, want true", i, el["success"])
		}
		entityIds, ok := el["entityIds"].([]any)
		if !ok || len(entityIds) != wantSizes[i] {
			t.Errorf("element %d entityIds = %v, want %d ids", i, el["entityIds"], wantSizes[i])
		}
	}
}

// (c) same as (b) but chunk index 1 (the second call) fails -> 200, elements
// success = [true, false, true], and the third chunk was STILL attempted.
func TestDeleteMessages_Batched_PartialFailure_LaterChunksStillAttempted(t *testing.T) {
	store := &fakeDeleteBatchStore{failOn: map[int]error{1: errors.New("boom")}}
	h := newDeleteBatchHandler(store)

	ids := genIDs(5)
	w := httptest.NewRecorder()
	h.DeleteMessages(w, newDeleteMessagesRequest(nil, idsBody(ids)), genapi.DeleteMessagesParams{TransactionSize: int32ptr(2)})

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}

	calls := store.snapshot()
	if len(calls) != 3 {
		t.Fatalf("DeleteBatch call count = %d, want 3 (later chunks must still be attempted)", len(calls))
	}

	var resp []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v; body: %s", err, w.Body.String())
	}
	if len(resp) != 3 {
		t.Fatalf("response element count = %d, want 3", len(resp))
	}
	wantSuccess := []bool{true, false, true}
	for i, want := range wantSuccess {
		if resp[i]["success"] != want {
			t.Errorf("element %d success = %v, want %v", i, resp[i]["success"], want)
		}
	}
}

// A failed chunk is answered success:false in a 200, so the log line is the
// only report of its cause.
func TestDeleteMessages_FailedChunkIsLoggedAtError(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)

	h := newDeleteBatchHandler(&fakeDeleteBatchStore{failOn: map[int]error{
		0: fmt.Errorf("%w: connection refused", spi.ErrStorageUnavailable),
	}})
	rec := httptest.NewRecorder()
	h.DeleteMessages(rec, newDeleteMessagesRequest(context.Background(), idsBody(genIDs(2))),
		genapi.DeleteMessagesParams{TransactionSize: int32ptr(1)})
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "connection refused") {
		t.Fatalf("answer = %d %s, want 200 without the cause", rec.Code, rec.Body.String())
	}
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], "level=ERROR") || !strings.Contains(lines[0], "connection refused") {
		t.Errorf("log = %q, want one ERROR line carrying the cause", lines)
	}
}

// (c2) ctx is cancelled by the store while chunk 1 is in flight -> the loop
// must not attempt chunk 2/3 (call count stays 1) and must fail the whole
// request (5xx), never fabricate elements for chunks that were never
// attempted. Mirrors the entity-side batch loop's between-batches ctx check
// (internal/domain/entity/service.go deleteBatched): fail closed on the
// response, even though chunk 1's delete is already durable.
func TestDeleteMessages_CtxCancelledBetweenChunks_AbortsRemainingChunks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	store := &cancelOnFirstCallDeleteBatchStore{cancel: cancel}
	h := newDeleteBatchHandler(store)

	ids := genIDs(5)
	w := httptest.NewRecorder()
	h.DeleteMessages(w, newDeleteMessagesRequest(ctx, idsBody(ids)), genapi.DeleteMessagesParams{TransactionSize: int32ptr(2)})

	if w.Code < 500 {
		t.Fatalf("status = %d, want 5xx (fail closed on cancellation); body: %s", w.Code, w.Body.String())
	}

	calls := store.snapshot()
	if len(calls) != 1 {
		t.Fatalf("DeleteBatch call count = %d, want 1 (chunks 2/3 must never be attempted after cancellation)", len(calls))
	}
}

// cancelOnFirstCallDeleteBatchStore records calls like fakeDeleteBatchStore
// but cancels the request ctx (via cancel) right after its first DeleteBatch
// call returns, simulating the client disconnecting mid-batch.
type cancelOnFirstCallDeleteBatchStore struct {
	spi.MessageStore
	cancel context.CancelFunc
	mu     sync.Mutex
	calls  [][]string
}

func (s *cancelOnFirstCallDeleteBatchStore) DeleteBatch(_ context.Context, ids []string) error {
	s.mu.Lock()
	cp := append([]string(nil), ids...)
	s.calls = append(s.calls, cp)
	s.mu.Unlock()
	s.cancel()
	return nil
}

func (s *cancelOnFirstCallDeleteBatchStore) snapshot() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]string, len(s.calls))
	copy(out, s.calls)
	return out
}

// disconnectingStore fails its call with the canceled request context, as a
// store does when the client goes away while the call runs.
type disconnectingStore struct {
	spi.MessageStore
	cancel context.CancelFunc
}

func (s *disconnectingStore) DeleteBatch(ctx context.Context, _ []string) error {
	s.cancel()
	return fmt.Errorf("failed to delete: %w", ctx.Err())
}

// disconnectingSingleStore is disconnectingStore for the calls of a single
// delete: the client goes away during Get, or during Delete.
type disconnectingSingleStore struct {
	spi.MessageStore
	cancel   context.CancelFunc
	onDelete bool
}

func (s *disconnectingSingleStore) Get(ctx context.Context, _ string) (spi.MessageHeader, spi.MessageMetaData, io.ReadCloser, error) {
	if s.onDelete {
		return spi.MessageHeader{}, spi.MessageMetaData{}, io.NopCloser(strings.NewReader("")), nil
	}
	s.cancel()
	return spi.MessageHeader{}, spi.MessageMetaData{}, nil, fmt.Errorf("failed to get: %w", ctx.Err())
}

func (s *disconnectingSingleStore) Delete(ctx context.Context, _ string) error {
	s.cancel()
	return fmt.Errorf("failed to delete: %w", ctx.Err())
}

func TestDeleteMessage_ClientGoneIsNotAServerError(t *testing.T) {
	for name, onDelete := range map[string]bool{"during the check": false, "during the delete": true} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			defer slog.SetDefault(prev)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			newDeleteBatchHandler(&disconnectingSingleStore{cancel: cancel, onDelete: onDelete}).
				DeleteMessage(httptest.NewRecorder(), newDeleteMessagesRequest(ctx, ""), uuid.New())
			if logs.Len() != 0 {
				t.Errorf("log = %q, want nothing at INFO or above", logs.String())
			}
		})
	}
}

// Only a cancellation of the request's own, ended context is the client
// having left: anything else stays a fault.
func TestMarkClientGone_KeepsFaults(t *testing.T) {
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if err := markClientGone(context.Background(), context.Canceled); errors.Is(err, common.ErrClientGone) {
		t.Error("a cancellation under a live request was filed as a departed client")
	}
	if err := markClientGone(ended, errors.New("disk on fire")); errors.Is(err, common.ErrClientGone) {
		t.Error("a store fault was filed as a departed client")
	}
	if err := markClientGone(ended, fmt.Errorf("x: %w", context.Canceled)); !errors.Is(err, common.ErrClientGone) {
		t.Error("a departed client was not marked")
	}
}

// A client that disconnects during a chunk is not a server failure, and a
// chunk that loses a write race is not an outage.
func TestDeleteMessages_LogLevelOfOtherFailedChunks(t *testing.T) {
	run := func(t *testing.T, ctx context.Context, store spi.MessageStore, size *int32) string {
		var logs bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
		defer slog.SetDefault(prev)
		newDeleteBatchHandler(store).DeleteMessages(httptest.NewRecorder(), newDeleteMessagesRequest(ctx, idsBody(genIDs(2))),
			genapi.DeleteMessagesParams{TransactionSize: size})
		return logs.String()
	}
	for name, size := range map[string]*int32{"client gone": int32ptr(1), "client gone, unbatched": nil} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if got := run(t, ctx, &disconnectingStore{cancel: cancel}, size); got != "" {
				t.Errorf("log = %q, want nothing at INFO or above", got)
			}
		})
	}
	t.Run("conflict", func(t *testing.T) {
		got := run(t, context.Background(), &fakeDeleteBatchStore{failOn: map[int]error{0: spi.ErrConflict}}, int32ptr(1))
		if strings.Count(got, "level=") != 1 || !strings.Contains(got, "level=WARN") {
			t.Errorf("log = %q, want one WARN line", got)
		}
	})
}

// (d) no transactionSize param + store error -> 500 (unchanged existing behavior).
func TestDeleteMessages_NoParam_StoreError_500(t *testing.T) {
	store := &fakeDeleteBatchStore{failOn: map[int]error{0: errors.New("boom")}}
	h := newDeleteBatchHandler(store)

	ids := genIDs(3)
	w := httptest.NewRecorder()
	h.DeleteMessages(w, newDeleteMessagesRequest(nil, idsBody(ids)), genapi.DeleteMessagesParams{})

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body: %s", w.Code, w.Body.String())
	}
	calls := store.snapshot()
	if len(calls) != 1 {
		t.Fatalf("DeleteBatch call count = %d, want 1 (single-call path, unchanged)", len(calls))
	}
}

// (e) no transactionSize param + success -> single DeleteBatch call, single
// response element echoing all ids — unchanged response shape.
func TestDeleteMessages_NoParam_Success_SingleCallSingleElement(t *testing.T) {
	store := &fakeDeleteBatchStore{}
	h := newDeleteBatchHandler(store)

	ids := genIDs(3)
	w := httptest.NewRecorder()
	h.DeleteMessages(w, newDeleteMessagesRequest(nil, idsBody(ids)), genapi.DeleteMessagesParams{})

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	calls := store.snapshot()
	if len(calls) != 1 {
		t.Fatalf("DeleteBatch call count = %d, want 1", len(calls))
	}
	if len(calls[0]) != 3 {
		t.Fatalf("single call ids count = %d, want 3", len(calls[0]))
	}

	var resp []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v; body: %s", err, w.Body.String())
	}
	if len(resp) != 1 {
		t.Fatalf("response element count = %d, want 1", len(resp))
	}
	if resp[0]["success"] != true {
		t.Errorf("success = %v, want true", resp[0]["success"])
	}
	entityIds, ok := resp[0]["entityIds"].([]any)
	if !ok || len(entityIds) != 3 {
		t.Errorf("entityIds = %v, want 3 ids", resp[0]["entityIds"])
	}
}

// The request body declares `format: uuid`, which names the canonical
// hyphenated form. uuid.Parse is laxer than that: it also accepts a braced
// form, a urn:uuid: prefix and an undashed 32-hex run. Those were validated
// and then forwarded verbatim, so the store looked up a key no save had ever
// written — the memory backend a filename, the SQL backends a message_id
// column — and the caller got 200 with success:true for a delete that removed
// nothing. Reject them instead: an id that cannot match is a client error, not
// a silent no-op.
func TestDeleteMessages_NonCanonicalUUIDForms_400(t *testing.T) {
	canonical := uuid.NewString()

	for name, id := range map[string]string{
		"braced":    "{" + canonical + "}",
		"urn":       "urn:uuid:" + canonical,
		"undashed":  strings.ReplaceAll(canonical, "-", ""),
		"uppercase": strings.ToUpper(canonical),
	} {
		t.Run(name, func(t *testing.T) {
			store := &fakeDeleteBatchStore{}
			h := newDeleteBatchHandler(store)

			w := httptest.NewRecorder()
			h.DeleteMessages(w, newDeleteMessagesRequest(nil, idsBody([]string{id})), genapi.DeleteMessagesParams{})

			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 for %q; body: %s", w.Code, id, w.Body.String())
			}
			if len(store.snapshot()) != 0 {
				t.Fatalf("DeleteBatch must not be called for %q; got %d calls", id, len(store.snapshot()))
			}
		})
	}
}

// The canonical form stays accepted, and reaches the store unaltered.
func TestDeleteMessages_CanonicalUUID_ReachesStoreUnaltered(t *testing.T) {
	store := &fakeDeleteBatchStore{}
	h := newDeleteBatchHandler(store)

	id := uuid.NewString()
	w := httptest.NewRecorder()
	h.DeleteMessages(w, newDeleteMessagesRequest(nil, idsBody([]string{id})), genapi.DeleteMessagesParams{})

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	calls := store.snapshot()
	if len(calls) != 1 || len(calls[0]) != 1 || calls[0][0] != id {
		t.Fatalf("store received %v, want [[%s]]", calls, id)
	}
}
