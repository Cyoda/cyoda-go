package entity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cyoda/cyoda-go/internal/domain/model/ingest"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
)

// recordingModelStore counts ExtendSchema and Save calls. Get returns the
// stored descriptor. Everything else is no-op or stub as the test needs.
type recordingModelStore struct {
	mu          sync.Mutex
	extendCalls int
	saveCalls   int
	lastDelta   spi.SchemaDelta
	descriptor  *spi.ModelDescriptor
}

func (s *recordingModelStore) Save(_ context.Context, d *spi.ModelDescriptor) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saveCalls++
	s.descriptor = d
	return nil
}
func (s *recordingModelStore) Get(_ context.Context, _ spi.ModelRef) (*spi.ModelDescriptor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.descriptor, nil
}

// RefreshAndGet is the read past the cache a request-scoped store offers; the
// fake has no cache, so it answers what Get answers.
func (s *recordingModelStore) RefreshAndGet(ctx context.Context, ref spi.ModelRef) (*spi.ModelDescriptor, error) {
	return s.Get(ctx, ref)
}
func (s *recordingModelStore) GetAll(context.Context) ([]spi.ModelRef, error)       { return nil, nil }
func (s *recordingModelStore) Delete(context.Context, spi.ModelRef) error           { return nil }
func (s *recordingModelStore) Lock(context.Context, spi.ModelRef) error             { return nil }
func (s *recordingModelStore) Unlock(context.Context, spi.ModelRef) error           { return nil }
func (s *recordingModelStore) IsLocked(context.Context, spi.ModelRef) (bool, error) { return true, nil }
func (s *recordingModelStore) SetChangeLevel(context.Context, spi.ModelRef, spi.ChangeLevel) error {
	return nil
}
func (s *recordingModelStore) ExtendSchema(_ context.Context, _ spi.ModelRef, delta spi.SchemaDelta) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.extendCalls++
	s.lastDelta = delta
	return nil
}

// Compile-time check that recordingModelStore satisfies the SPI contract.
var _ spi.ModelStore = (*recordingModelStore)(nil)

// descriptorWithChangeLevel builds a LOCKED descriptor with the given
// ChangeLevel and schema bytes derived from the given ModelNode.
func descriptorWithChangeLevel(t *testing.T, node *schema.ModelNode, cl spi.ChangeLevel) *spi.ModelDescriptor {
	t.Helper()
	raw, err := schema.Marshal(node)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	return &spi.ModelDescriptor{
		Ref:         spi.ModelRef{EntityName: "Book", ModelVersion: "1"},
		State:       spi.ModelLocked,
		ChangeLevel: cl,
		Schema:      raw,
		UpdateDate:  time.Now().UTC(),
	}
}

func TestValidateOrExtend_NoChangeLevel_ValidatesOnly(t *testing.T) {
	node := schema.NewObjectNode()
	node.SetChild("name", schema.NewLeafNode(schema.String))
	desc := descriptorWithChangeLevel(t, node, spi.ChangeLevel(""))
	ms := &recordingModelStore{descriptor: desc}

	var data any
	if err := json.Unmarshal([]byte(`{"name":"alice"}`), &data); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if _, err := ingest.ValidateOrExtend(context.Background(), ms, desc, data); err != nil {
		t.Fatalf("ValidateOrExtend: %v", err)
	}
	if ms.extendCalls != 0 || ms.saveCalls != 0 {
		t.Errorf("strict-validate path must not call ExtendSchema or Save; got extend=%d save=%d",
			ms.extendCalls, ms.saveCalls)
	}
}

func TestValidateOrExtend_NoChangeLevel_UnknownField_Fails(t *testing.T) {
	node := schema.NewObjectNode()
	node.SetChild("name", schema.NewLeafNode(schema.String))
	desc := descriptorWithChangeLevel(t, node, spi.ChangeLevel(""))
	ms := &recordingModelStore{descriptor: desc}

	var data any
	if err := json.Unmarshal([]byte(`{"name":"a","email":"b@c.d"}`), &data); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	_, err := ingest.ValidateOrExtend(context.Background(), ms, desc, data)
	if err == nil || !strings.Contains(err.Error(), "validation failed") {
		t.Errorf("expected validation failure, got %v", err)
	}
}

func TestValidateOrExtend_ChangeLevel_NoDelta_NoExtendCall(t *testing.T) {
	node := schema.NewObjectNode()
	node.SetChild("name", schema.NewLeafNode(schema.String))
	desc := descriptorWithChangeLevel(t, node, spi.ChangeLevelStructural)
	ms := &recordingModelStore{descriptor: desc}

	// Data uses only fields already in the schema — Diff should be nil.
	var data any
	if err := json.Unmarshal([]byte(`{"name":"alice"}`), &data); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if _, err := ingest.ValidateOrExtend(context.Background(), ms, desc, data); err != nil {
		t.Fatalf("ValidateOrExtend: %v", err)
	}
	if ms.extendCalls != 0 {
		t.Errorf("expected 0 ExtendSchema calls on no-op diff, got %d", ms.extendCalls)
	}
	if ms.saveCalls != 0 {
		t.Errorf("expected 0 Save calls; got %d", ms.saveCalls)
	}
}

func TestValidateOrExtend_ChangeLevel_NewField_CallsExtendSchema(t *testing.T) {
	node := schema.NewObjectNode()
	node.SetChild("name", schema.NewLeafNode(schema.String))
	desc := descriptorWithChangeLevel(t, node, spi.ChangeLevelStructural)
	ms := &recordingModelStore{descriptor: desc}

	var data any
	if err := json.Unmarshal([]byte(`{"name":"alice","email":"a@b.c"}`), &data); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if _, err := ingest.ValidateOrExtend(context.Background(), ms, desc, data); err != nil {
		t.Fatalf("ValidateOrExtend: %v", err)
	}
	if ms.extendCalls != 1 {
		t.Errorf("expected exactly 1 ExtendSchema call, got %d", ms.extendCalls)
	}
	if ms.saveCalls != 0 {
		t.Errorf("expected 0 Save calls (hot-row regression), got %d", ms.saveCalls)
	}
	if !bytes.Contains(ms.lastDelta, []byte("add_property")) {
		t.Errorf("expected delta to contain add_property op; got %s", ms.lastDelta)
	}
}

// descriptorWithChangeLevelAndKeys builds a LOCKED descriptor with the given
// ChangeLevel, schema, and unique keys.
func descriptorWithChangeLevelAndKeys(t *testing.T, node *schema.ModelNode, cl spi.ChangeLevel, keys []spi.UniqueKey) *spi.ModelDescriptor {
	t.Helper()
	raw, err := schema.Marshal(node)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	return &spi.ModelDescriptor{
		Ref:         spi.ModelRef{EntityName: "Score", ModelVersion: "1"},
		State:       spi.ModelLocked,
		ChangeLevel: cl,
		Schema:      raw,
		UniqueKeys:  keys,
		UpdateDate:  time.Now().UTC(),
	}
}

// TestValidateOrExtend_WideningKeyedNullLeaf_Returns422 verifies that when a
// model has a null-only scalar leaf under a unique key, and an entity write
// would widen that field to an object (a TYPE-level change permitted by
// Structural ChangeLevel), ValidateOrExtend rejects the write with 422
// INVALID_UNIQUE_KEY_DEFINITION rather than silently widening the schema.
func TestValidateOrExtend_WideningKeyedNullLeaf_Returns422(t *testing.T) {

	// score is initially a null-only leaf (nullable marker).
	// A unique key on $.score is valid at declaration time (it is a scalar leaf).
	node := schema.NewObjectNode()
	node.SetChild("score", schema.NewLeafNode(schema.Null))
	desc := descriptorWithChangeLevelAndKeys(t, node, spi.ChangeLevelStructural, []spi.UniqueKey{
		{ID: "uk-score", Fields: []string{"$.score"}, DateTypes: []spi.DateTypeSet{{}}},
	})
	ms := &recordingModelStore{descriptor: desc}

	// Incoming entity widens $.score from leaf[NULL] to object.
	// Use a Go map directly so that we avoid float64 vs json.Number parsing
	// issues — importer.Walk handles map[string]any natively.
	data := map[string]any{
		"score": map[string]any{"sub": "val"},
	}
	_, err := ingest.ValidateOrExtend(context.Background(), ms, desc, data)
	if err == nil {
		t.Fatal("expected error for key-field widening, got nil")
	}
	appErr := classifyValidateOrExtendErr(err)
	if appErr.Status != http.StatusUnprocessableEntity {
		t.Errorf("status: got %d want %d", appErr.Status, http.StatusUnprocessableEntity)
	}
	if appErr.Code != common.ErrCodeInvalidUniqueKeyDefinition {
		t.Errorf("code: got %q want %q", appErr.Code, common.ErrCodeInvalidUniqueKeyDefinition)
	}
	if ms.extendCalls != 0 {
		t.Errorf("ExtendSchema must not be called when write is rejected; got %d calls", ms.extendCalls)
	}
}

// TestValidateOrExtend_WideningKeyedScalarLeaf_Returns422 is the case that
// matters most, because a schema extension commits on its own and stays when
// the write is refused. A keyed path that gains a container branch keeps its
// scalar branch, so it still looks like a scalar leaf — but a claim cannot be
// computed for an object value, so the write is refused anyway. The entity
// service's write doors refuse such a value before ValidateOrExtend
// (checkUniqueKeys); data a workflow processor returns reaches ValidateOrExtend
// unchecked, and this guard is what refuses it there. If the widening were let
// through, the model would be left permanently declaring a kind that every
// later write of that kind is refused for, with nothing to roll it back.
func TestValidateOrExtend_WideningKeyedScalarLeaf_Returns422(t *testing.T) {
	node := schema.NewObjectNode()
	node.SetChild("score", schema.NewLeafNode(schema.String))
	desc := descriptorWithChangeLevelAndKeys(t, node, spi.ChangeLevelStructural, []spi.UniqueKey{
		{ID: "uk-score", Fields: []string{"$.score"}, DateTypes: []spi.DateTypeSet{{}}},
	})
	ms := &recordingModelStore{descriptor: desc}

	data := map[string]any{"score": map[string]any{"sub": "val"}}

	_, err := ingest.ValidateOrExtend(context.Background(), ms, desc, data)
	if err == nil {
		t.Fatal("expected error for a keyed field gaining a container branch, got nil")
	}
	appErr := classifyValidateOrExtendErr(err)
	if appErr.Status != http.StatusUnprocessableEntity {
		t.Errorf("status: got %d want %d", appErr.Status, http.StatusUnprocessableEntity)
	}
	if appErr.Code != common.ErrCodeInvalidUniqueKeyDefinition {
		t.Errorf("code: got %q want %q", appErr.Code, common.ErrCodeInvalidUniqueKeyDefinition)
	}
	// The whole point: nothing was persisted.
	if ms.extendCalls != 0 {
		t.Errorf("ExtendSchema must not be called when the write is rejected; got %d calls", ms.extendCalls)
	}
}

// TestValidateOrExtend_AddNewField_NotTouchingKeyedField_Succeeds verifies that
// a normal additive extension (new field added, keyed field untouched) is
// accepted and ExtendSchema is called exactly once.
func TestValidateOrExtend_AddNewField_NotTouchingKeyedField_Succeeds(t *testing.T) {

	node := schema.NewObjectNode()
	node.SetChild("score", schema.NewLeafNode(schema.Null))
	desc := descriptorWithChangeLevelAndKeys(t, node, spi.ChangeLevelStructural, []spi.UniqueKey{
		{ID: "uk-score", Fields: []string{"$.score"}, DateTypes: []spi.DateTypeSet{{}}},
	})
	ms := &recordingModelStore{descriptor: desc}

	// Incoming entity keeps score as null (scalar leaf unchanged) and adds a
	// brand-new string field — a pure structural extension that does not touch
	// the keyed field.
	data := map[string]any{
		"score":    nil,
		"category": "sports",
	}
	if _, err := ingest.ValidateOrExtend(context.Background(), ms, desc, data); err != nil {
		t.Fatalf("ValidateOrExtend unexpected error: %v", err)
	}
	if ms.extendCalls != 1 {
		t.Errorf("expected 1 ExtendSchema call for the new field; got %d", ms.extendCalls)
	}
}

// schemaExtendOutageErr carries the storage layer's transient-unavailability
// marker, the shape a plugin returns when the pool could not supply a connection.
type schemaExtendOutageErr struct{}

func (schemaExtendOutageErr) Error() string        { return "acquire timed out: postgres://u:p@db/cyoda" }
func (schemaExtendOutageErr) Is(target error) bool { return target == spi.ErrStorageUnavailable }

// A schema extension that failed because storage was unavailable is retryable,
// and must be reported as such even though ingest tags it ErrInternalSchema on
// the way out. The tag and the cause are chained with a double %w, so errors.As
// still reaches the marker and common.Internal routes it to 503 rather than
// burning a ticket on a transient outage.
//
// This is the domain half of a two-part contract, and only the half that lives
// here. The plugin has to put the marker in the chain in the first place — see
// plugins/postgres/self_wrap_acquire_test.go, which drives a real saturated pool
// through ExtendSchema. Passing here says the tag does not swallow a marker that
// is present; it does not say one is.
func TestClassifyValidateOrExtendErr_StorageOutage_Is503Retryable(t *testing.T) {
	err := fmt.Errorf("%w: failed to extend schema: %w", ingest.ErrInternalSchema, schemaExtendOutageErr{})

	appErr := classifyValidateOrExtendErr(err)
	if appErr.Status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; err: %v", appErr.Status, appErr)
	}
	if appErr.Code != common.ErrCodeStorageUnavailable {
		t.Errorf("code = %q, want %q", appErr.Code, common.ErrCodeStorageUnavailable)
	}
	if !appErr.Retryable {
		t.Errorf("503 is not advertised as retryable: %v", appErr)
	}
	if strings.Contains(appErr.Message, "postgres://") {
		t.Errorf("client-facing message leaked the DSN: %s", appErr.Message)
	}
}

// The other direction: a schema-processing failure with no storage marker keeps
// the ticketed 500 it has always had.
func TestClassifyValidateOrExtendErr_SchemaFailure_Still500(t *testing.T) {
	err := fmt.Errorf("%w: failed to compute schema delta: %w", ingest.ErrInternalSchema, errors.New("bad delta"))

	appErr := classifyValidateOrExtendErr(err)
	if appErr.Status != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; err: %v", appErr.Status, appErr)
	}
}
