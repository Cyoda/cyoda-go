package search

import (
	"context"
	"errors"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
)

// failingRefreshStore is a minimal spi.ModelStore fake whose Get always
// serves a warm (but stale) cached descriptor and whose RefreshSchemaNode always
// fails with a caller-supplied error — modelling a genuine model-store
// outage discovered while trying to confirm a possibly-stale path miss.
type failingRefreshStore struct {
	warm    *spi.ModelDescriptor
	failErr error
}

func (s *failingRefreshStore) Get(context.Context, spi.ModelRef) (*spi.ModelDescriptor, error) {
	return s.warm, nil
}

func (s *failingRefreshStore) refreshDescriptor(context.Context, spi.ModelRef) (*spi.ModelDescriptor, error) {
	return nil, s.failErr
}

func (s *failingRefreshStore) SchemaNode(ctx context.Context, ref spi.ModelRef) (*schema.ModelNode, error) {
	desc, err := s.Get(ctx, ref)
	if err != nil || desc == nil || len(desc.Schema) == 0 {
		return nil, err
	}
	return schema.Unmarshal(desc.Schema)
}

func (s *failingRefreshStore) RefreshSchemaNode(ctx context.Context, ref spi.ModelRef) (*schema.ModelNode, error) {
	desc, err := s.refreshDescriptor(ctx, ref)
	if err != nil || desc == nil || len(desc.Schema) == 0 {
		return nil, err
	}
	return schema.Unmarshal(desc.Schema)
}

func (s *failingRefreshStore) Save(context.Context, *spi.ModelDescriptor) error { return nil }
func (s *failingRefreshStore) GetAll(context.Context) ([]spi.ModelRef, error)   { return nil, nil }
func (s *failingRefreshStore) Delete(context.Context, spi.ModelRef) error       { return nil }
func (s *failingRefreshStore) Lock(context.Context, spi.ModelRef) error         { return nil }
func (s *failingRefreshStore) Unlock(context.Context, spi.ModelRef) error       { return nil }
func (s *failingRefreshStore) IsLocked(context.Context, spi.ModelRef) (bool, error) {
	return true, nil
}
func (s *failingRefreshStore) SetChangeLevel(context.Context, spi.ModelRef, spi.ChangeLevel) error {
	return nil
}
func (s *failingRefreshStore) ExtendSchema(context.Context, spi.ModelRef, spi.SchemaDelta) error {
	return nil
}

var _ spi.ModelStore = (*failingRefreshStore)(nil)

// TestCheckPaths_FailedRefreshIsInfraNotClientFault pins the fix for
// review round 1's Important-1 finding: a failed schema refresh cannot tell
// "this field is genuinely undeclared" from "the cache is merely stale", so
// per correctness-over-availability it must be reported as infrastructure —
// distinct from the genuine-unknown-path 400 INVALID_FIELD_PATH case — and
// with the underlying failure still reachable via errors.Is/errors.As (a
// context.DeadlineExceeded riding inside the refresh failure must still be
// detectable by a caller further up the chain).
func TestCheckPaths_FailedRefreshIsInfraNotClientFault(t *testing.T) {
	ref := spi.ModelRef{EntityName: "person", ModelVersion: "1"}
	node := schema.NewObjectNode()
	node.SetChild("a", schema.NewLeafNode(schema.String))
	raw, err := schema.Marshal(node)
	if err != nil {
		t.Fatalf("schema.Marshal: %v", err)
	}
	warm := &spi.ModelDescriptor{Ref: ref, Schema: raw}

	wantCause := errors.New("connection refused")
	store := &failingRefreshStore{warm: warm, failErr: wantCause}

	fields, ffErr := loadFieldsMap(context.Background(), store, ref)
	if ffErr != nil {
		t.Fatalf("loadFieldsMap: %v", ffErr)
	}

	_, err = checkPaths(context.Background(), store, ref, []string{"$.peer_field"}, fields)
	if err == nil {
		t.Fatal("expected an error: the refresh failed, so the path's status is unknown")
	}
	if !errors.Is(err, ErrPathRefreshInfra) {
		t.Errorf("expected errors.Is(err, ErrPathRefreshInfra), got: %v", err)
	}
	if !errors.Is(err, wantCause) {
		t.Errorf("expected the underlying refresh error to still be reachable via errors.Is, got: %v", err)
	}
	var appErr *common.AppError
	if errors.As(err, &appErr) {
		t.Errorf("expected a plain error (callers classify it themselves), got a pre-classified *common.AppError: %+v", appErr)
	}
}

// legacyRefreshOnlyStore refreshes through RefreshAndGet alone: it has no
// RefreshSchemaNode, so it is not a store the model cache hands out.
type legacyRefreshOnlyStore struct {
	spi.ModelStore
	fresh *spi.ModelDescriptor
}

func (s legacyRefreshOnlyStore) RefreshAndGet(context.Context, spi.ModelRef) (*spi.ModelDescriptor, error) {
	return s.fresh, nil
}

// TestCheckPaths_StoreThatCannotRefreshFailsClosed pins that a store
// without RefreshSchemaNode is a wiring defect, answered as infrastructure: the
// miss is neither refused as the client's fault nor resolved through some other
// read the store happens to offer.
func TestCheckPaths_StoreThatCannotRefreshFailsClosed(t *testing.T) {
	ref := spi.ModelRef{EntityName: "person", ModelVersion: "1"}
	node := schema.NewObjectNode()
	node.SetChild("peer_field", schema.NewLeafNode(schema.String))
	raw, err := schema.Marshal(node)
	if err != nil {
		t.Fatalf("schema.Marshal: %v", err)
	}
	store := legacyRefreshOnlyStore{fresh: &spi.ModelDescriptor{Ref: ref, State: spi.ModelLocked, Schema: raw}}

	_, err = checkPaths(context.Background(), store, ref, []string{"$.peer_field"}, map[string]schema.FieldDescriptor{})
	if !errors.Is(err, ErrPathRefreshInfra) {
		t.Fatalf("err = %v, want one wrapping ErrPathRefreshInfra", err)
	}
	var appErr *common.AppError
	if errors.As(err, &appErr) {
		t.Fatalf("a wiring defect is not a client error, got %v", appErr)
	}
}

// TestLoadFieldsMap_StoreWithoutSchemaNodeFailsClosed pins that a store the
// model cache did not hand out is a wiring defect: the schema is not read
// through some other route the store happens to offer, and no map is returned.
func TestLoadFieldsMap_StoreWithoutSchemaNodeFailsClosed(t *testing.T) {
	ref := spi.ModelRef{EntityName: "person", ModelVersion: "1"}
	node := schema.NewObjectNode()
	node.SetChild("a", schema.NewLeafNode(schema.String))
	raw, err := schema.Marshal(node)
	if err != nil {
		t.Fatalf("schema.Marshal: %v", err)
	}
	store := &failingRefreshStore{warm: &spi.ModelDescriptor{Ref: ref, State: spi.ModelLocked, Schema: raw}}

	fields, err := loadFieldsMap(context.Background(), struct{ spi.ModelStore }{store}, ref)
	if err == nil {
		t.Fatalf("loadFieldsMap read the schema through Get, got %d field(s); want an error", len(fields))
	}
	if fields != nil {
		t.Errorf("fields = %v, want nil alongside the error", fields)
	}
}

// checkPaths runs the path step of the shared validation sequence on paths,
// for a node that has read fields.
func checkPaths(ctx context.Context, ms spi.ModelStore, ref spi.ModelRef, paths []string, fields map[string]schema.FieldDescriptor) (map[string]schema.FieldDescriptor, error) {
	return ValidateConditionForModel(ctx, ms, ref, nil, paths,
		func() (map[string]schema.FieldDescriptor, error) { return fields, nil })
}
