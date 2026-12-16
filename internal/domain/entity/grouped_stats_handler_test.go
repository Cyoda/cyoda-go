package entity_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/internal/domain/entity"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
)

// decodeProblemErrorCode pulls properties.errorCode out of the RFC 9457
// problem+json response that common.WriteError produces.
func decodeProblemErrorCode(t *testing.T, body []byte) string {
	t.Helper()
	var pd struct {
		Properties struct {
			ErrorCode string `json:"errorCode"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(body, &pd); err != nil {
		t.Fatalf("decode problem detail: %v\nbody: %s", err, body)
	}
	return pd.Properties.ErrorCode
}

// newHandlerWithoutResolver builds a handler with a nil resolver, used for
// the early-rejection tests (body-size, malformed JSON, validation).
func newHandlerWithoutResolver() *entity.GroupedStatsHandler {
	return entity.NewGroupedStatsHandler(nil, 10000, newFixedConsistency())
}

func TestGroupedStatsHandler_Returns400OnMissingGroupBy(t *testing.T) {
	h := newHandlerWithoutResolver()
	body := bytes.NewBufferString(`{}`)
	req := httptest.NewRequest(http.MethodPost, "/api/entity/stats/X/1/query", body)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 (body: %s)", rec.Code, rec.Body.String())
	}
	if got := decodeProblemErrorCode(t, rec.Body.Bytes()); got != "MISSING_GROUP_BY" {
		t.Fatalf("errorCode=%s, want MISSING_GROUP_BY (body: %s)", got, rec.Body.String())
	}
}

func TestGroupedStatsHandler_Returns413OnLargeBody(t *testing.T) {
	h := newHandlerWithoutResolver()
	body := bytes.NewBuffer(make([]byte, 11*1024*1024)) // 11 MiB > 10 MiB cap
	req := httptest.NewRequest(http.MethodPost, "/api/entity/stats/X/1/query", body)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d, want 413 (body: %s)", rec.Code, rec.Body.String())
	}
}

func TestGroupedStatsHandler_RejectsMalformedJSON(t *testing.T) {
	h := newHandlerWithoutResolver()
	body := strings.NewReader(`{not json}`)
	req := httptest.NewRequest(http.MethodPost, "/api/entity/stats/X/1/query", body)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 (body: %s)", rec.Code, rec.Body.String())
	}
	if got := decodeProblemErrorCode(t, rec.Body.Bytes()); got != "MALFORMED_REQUEST" {
		t.Fatalf("errorCode=%s, want MALFORMED_REQUEST (body: %s)", got, rec.Body.String())
	}
}

func TestGroupedStatsHandler_RejectsUnknownTopLevelField(t *testing.T) {
	// Strict decode: an undeclared top-level member => 400 MALFORMED_REQUEST.
	h := newHandlerWithoutResolver()
	body := strings.NewReader(`{"groupBy":["state"],"nope":1}`)
	req := httptest.NewRequest(http.MethodPost, "/api/entity/stats/X/1/query", body)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 (body: %s)", rec.Code, rec.Body.String())
	}
	if got := decodeProblemErrorCode(t, rec.Body.Bytes()); got != "MALFORMED_REQUEST" {
		t.Fatalf("errorCode=%s, want MALFORMED_REQUEST (body: %s)", got, rec.Body.String())
	}
}

func TestGroupedStatsHandler_Returns404OnUnknownModel(t *testing.T) {
	resolver := func(_ *http.Request, _, _ string) (spi.EntityStore, spi.ModelRef, map[string]schema.FieldDescriptor, spi.ModelStore, bool, error) {
		return nil, spi.ModelRef{}, nil, nil, false, nil
	}
	h := entity.NewGroupedStatsHandler(resolver, 10000, newFixedConsistency())
	body := strings.NewReader(`{"groupBy":["state"]}`)
	req := httptest.NewRequest(http.MethodPost, "/api/entity/stats/X/1/query", body)
	req.SetPathValue("entityName", "X")
	req.SetPathValue("modelVersion", "1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404 (body: %s)", rec.Code, rec.Body.String())
	}
	if got := decodeProblemErrorCode(t, rec.Body.Bytes()); got != "MODEL_NOT_FOUND" {
		t.Fatalf("errorCode=%s, want MODEL_NOT_FOUND (body: %s)", got, rec.Body.String())
	}
}

func TestGroupedStatsHandler_GroupCardinalityExceededReturns422(t *testing.T) {
	// Stream three rows with a maxBuckets=1 ceiling — second distinct state trips the SPI sentinel.
	rows := []*spi.Entity{
		{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{}`)},
		{Meta: spi.EntityMeta{State: "allocated"}, Data: []byte(`{}`)},
	}
	store := &fakeIterable{entities: rows}
	resolver := func(_ *http.Request, _, _ string) (spi.EntityStore, spi.ModelRef, map[string]schema.FieldDescriptor, spi.ModelStore, bool, error) {
		return store, spi.ModelRef{EntityName: "X", ModelVersion: "1"}, nil, nil, true, nil
	}
	h := entity.NewGroupedStatsHandler(resolver, 1, newFixedConsistency())
	body := strings.NewReader(`{"groupBy":["state"]}`)
	req := httptest.NewRequest(http.MethodPost, "/api/entity/stats/X/1/query", body)
	req.SetPathValue("entityName", "X")
	req.SetPathValue("modelVersion", "1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status %d, want 422 (body: %s)", rec.Code, rec.Body.String())
	}
	if got := decodeProblemErrorCode(t, rec.Body.Bytes()); got != "GROUP_CARDINALITY_EXCEEDED" {
		t.Fatalf("errorCode=%s, want GROUP_CARDINALITY_EXCEEDED (body: %s)", got, rec.Body.String())
	}
}

func TestGroupedStatsHandler_InvalidConditionReturns400(t *testing.T) {
	rows := []*spi.Entity{
		{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{}`)},
	}
	store := &fakeIterable{entities: rows}
	resolver := func(_ *http.Request, _, _ string) (spi.EntityStore, spi.ModelRef, map[string]schema.FieldDescriptor, spi.ModelStore, bool, error) {
		return store, spi.ModelRef{EntityName: "X", ModelVersion: "1"}, nil, nil, true, nil
	}
	h := entity.NewGroupedStatsHandler(resolver, 10000, newFixedConsistency())
	// Condition with bogus "type" — predicate.ParseCondition rejects it.
	body := strings.NewReader(`{"groupBy":["state"],"condition":{"type":"bogus"}}`)
	req := httptest.NewRequest(http.MethodPost, "/api/entity/stats/X/1/query", body)
	req.SetPathValue("entityName", "X")
	req.SetPathValue("modelVersion", "1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 (body: %s)", rec.Code, rec.Body.String())
	}
	if got := decodeProblemErrorCode(t, rec.Body.Bytes()); got != "INVALID_CONDITION" {
		t.Fatalf("errorCode=%s, want INVALID_CONDITION (body: %s)", got, rec.Body.String())
	}
}

// A refusal inside the condition names its location from the top of the
// request body, /condition included.
func TestGroupedStatsHandler_ConditionRefusalNamesItsLocation(t *testing.T) {
	store := &fakeIterable{}
	resolver := func(_ *http.Request, _, _ string) (spi.EntityStore, spi.ModelRef, map[string]schema.FieldDescriptor, spi.ModelStore, bool, error) {
		return store, spi.ModelRef{EntityName: "X", ModelVersion: "1"}, nil, nil, true, nil
	}
	h := entity.NewGroupedStatsHandler(resolver, 10000, newFixedConsistency())
	body := strings.NewReader(`{"groupBy":["state"],"condition":{"type":"simple","JsonPath":"$.a","operatorType":"EQUALS","value":1}}`)
	req := httptest.NewRequest(http.MethodPost, "/api/entity/stats/X/1/query", body)
	req.SetPathValue("entityName", "X")
	req.SetPathValue("modelVersion", "1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if want := `invalid JSON at \"/condition\": unknown member name \"JsonPath\"`; rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), want) {
		t.Fatalf("status %d body %s; want 400 containing %s", rec.Code, rec.Body.String(), want)
	}
}

func TestGroupedStatsHandler_LifecycleTemporalTypeMismatchReturns400(t *testing.T) {
	rows := []*spi.Entity{
		{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{}`)},
	}
	store := &fakeIterable{entities: rows}
	resolver := func(_ *http.Request, _, _ string) (spi.EntityStore, spi.ModelRef, map[string]schema.FieldDescriptor, spi.ModelStore, bool, error) {
		return store, spi.ModelRef{EntityName: "X", ModelVersion: "1"}, nil, nil, true, nil
	}
	h := entity.NewGroupedStatsHandler(resolver, 10000, newFixedConsistency())
	// An operand that is no date-time on creationDate is a
	// CONDITION_TYPE_MISMATCH, as on /search.
	body := strings.NewReader(`{"groupBy":["state"],"condition":{"type":"lifecycle","field":"creationDate","operatorType":"GREATER_THAN","value":"not-a-date"}}`)
	req := httptest.NewRequest(http.MethodPost, "/api/entity/stats/X/1/query", body)
	req.SetPathValue("entityName", "X")
	req.SetPathValue("modelVersion", "1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 (body: %s)", rec.Code, rec.Body.String())
	}
	if got := decodeProblemErrorCode(t, rec.Body.Bytes()); got != "CONDITION_TYPE_MISMATCH" {
		t.Fatalf("errorCode=%s, want CONDITION_TYPE_MISMATCH (body: %s)", got, rec.Body.String())
	}
}

func TestGroupedStatsHandler_UnknownMetaFieldReturns400(t *testing.T) {
	rows := []*spi.Entity{
		{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{}`)},
	}
	store := &fakeIterable{entities: rows}
	resolver := func(_ *http.Request, _, _ string) (spi.EntityStore, spi.ModelRef, map[string]schema.FieldDescriptor, spi.ModelStore, bool, error) {
		return store, spi.ModelRef{EntityName: "X", ModelVersion: "1"}, nil, nil, true, nil
	}
	h := entity.NewGroupedStatsHandler(resolver, 10000, newFixedConsistency())
	// "bogus" is not a recognized meta filter field — parity with /search's
	// INVALID_FIELD_PATH.
	body := strings.NewReader(`{"groupBy":["state"],"condition":{"type":"lifecycle","field":"bogus","operatorType":"EQUALS","value":"x"}}`)
	req := httptest.NewRequest(http.MethodPost, "/api/entity/stats/X/1/query", body)
	req.SetPathValue("entityName", "X")
	req.SetPathValue("modelVersion", "1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 (body: %s)", rec.Code, rec.Body.String())
	}
	if got := decodeProblemErrorCode(t, rec.Body.Bytes()); got != "INVALID_FIELD_PATH" {
		t.Fatalf("errorCode=%s, want INVALID_FIELD_PATH (body: %s)", got, rec.Body.String())
	}
}

func TestGroupedStatsHandler_MalformedBetweenArityReturns400(t *testing.T) {
	rows := []*spi.Entity{
		{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{"price":10}`)},
	}
	store := &fakeIterable{entities: rows}
	resolver := func(_ *http.Request, _, _ string) (spi.EntityStore, spi.ModelRef, map[string]schema.FieldDescriptor, spi.ModelStore, bool, error) {
		return store, spi.ModelRef{EntityName: "X", ModelVersion: "1"}, nil, nil, true, nil
	}
	h := entity.NewGroupedStatsHandler(resolver, 10000, newFixedConsistency())
	body := strings.NewReader(`{"groupBy":["state"],"condition":{"type":"simple","jsonPath":"$.price","operatorType":"BETWEEN","value":[10]}}`)
	req := httptest.NewRequest(http.MethodPost, "/api/entity/stats/X/1/query", body)
	req.SetPathValue("entityName", "X")
	req.SetPathValue("modelVersion", "1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 (body: %s)", rec.Code, rec.Body.String())
	}
	if got := decodeProblemErrorCode(t, rec.Body.Bytes()); got != "INVALID_CONDITION" {
		t.Fatalf("errorCode=%s, want INVALID_CONDITION (body: %s)", got, rec.Body.String())
	}
}

func TestGroupedStatsHandler_HappyPathReturns200(t *testing.T) {
	rows := []*spi.Entity{
		{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{}`)},
		{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{}`)},
		{Meta: spi.EntityMeta{State: "allocated"}, Data: []byte(`{}`)},
	}
	store := &fakeIterable{entities: rows}
	resolver := func(_ *http.Request, _, _ string) (spi.EntityStore, spi.ModelRef, map[string]schema.FieldDescriptor, spi.ModelStore, bool, error) {
		return store, spi.ModelRef{EntityName: "X", ModelVersion: "1"}, nil, nil, true, nil
	}
	h := entity.NewGroupedStatsHandler(resolver, 10000, newFixedConsistency())
	body := strings.NewReader(`{"groupBy":["state"]}`)
	req := httptest.NewRequest(http.MethodPost, "/api/entity/stats/X/1/query", body)
	req.SetPathValue("entityName", "X")
	req.SetPathValue("modelVersion", "1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("content-type %q, want application/json", ct)
	}
	var buckets []entity.GroupedStatsBucket
	if err := json.Unmarshal(rec.Body.Bytes(), &buckets); err != nil {
		t.Fatalf("decode buckets: %v\nbody: %s", err, rec.Body.String())
	}
	if len(buckets) != 2 {
		t.Fatalf("buckets len=%d, want 2 (body: %s)", len(buckets), rec.Body.String())
	}
	// D12 total order: count desc.
	if buckets[0].Count < buckets[1].Count {
		t.Fatalf("count not sorted desc: %v", buckets)
	}
}

func TestGroupedStatsHandler_ResolverError_Returns500(t *testing.T) {
	resolver := func(_ *http.Request, _, _ string) (spi.EntityStore, spi.ModelRef, map[string]schema.FieldDescriptor, spi.ModelStore, bool, error) {
		return nil, spi.ModelRef{}, nil, nil, false, errors.New("boom")
	}
	h := entity.NewGroupedStatsHandler(resolver, 10000, newFixedConsistency())
	body := strings.NewReader(`{"groupBy":["state"]}`)
	req := httptest.NewRequest(http.MethodPost, "/api/entity/stats/X/1/query", body)
	req.SetPathValue("entityName", "X")
	req.SetPathValue("modelVersion", "1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500 (body: %s)", rec.Code, rec.Body.String())
	}
}

// Compile-time sanity: confirm the StoreResolver signature is what the
// router-wiring site expects.
var _ entity.StoreResolver = func(_ *http.Request, _, _ string) (spi.EntityStore, spi.ModelRef, map[string]schema.FieldDescriptor, spi.ModelStore, bool, error) {
	return nil, spi.ModelRef{}, nil, nil, false, nil
}

// --- Schema-membership validation (grouped stats) ---
//
// /search/direct and conditional DELETE both reject a condition naming a field
// the model does not declare, with 400 INVALID_FIELD_PATH. Grouped stats
// refuses the same way for the condition, the groupBy paths and the aggregate
// fields; without the check an undeclared groupBy would bucket every entity
// together and an undeclared aggregate would report 0.

// declaredFieldsModelStore serves a descriptor declaring the given String
// leaves. Its refresh finds the same schema, so a miss on the cached read is
// confirmed by the refresh and the path is refused.
type declaredFieldsModelStore struct {
	ref    spi.ModelRef
	fields []string
}

func (s *declaredFieldsModelStore) Get(context.Context, spi.ModelRef) (*spi.ModelDescriptor, error) {
	node := schema.NewObjectNode()
	for _, f := range s.fields {
		dt := schema.String
		if f == "age" {
			dt = schema.Integer
		}
		node.SetChild(f, schema.NewLeafNode(dt))
	}
	raw, err := schema.Marshal(node)
	if err != nil {
		return nil, err
	}
	return &spi.ModelDescriptor{Ref: s.ref, State: spi.ModelLocked, Schema: raw}, nil
}

func (s *declaredFieldsModelStore) SchemaNode(ctx context.Context, ref spi.ModelRef) (*schema.ModelNode, error) {
	return s.RefreshSchemaNode(ctx, ref)
}

func (s *declaredFieldsModelStore) RefreshSchemaNode(ctx context.Context, ref spi.ModelRef) (*schema.ModelNode, error) {
	desc, err := s.Get(ctx, ref)
	if err != nil {
		return nil, err
	}
	return schema.Unmarshal(desc.Schema)
}

func (s *declaredFieldsModelStore) Save(context.Context, *spi.ModelDescriptor) error { return nil }
func (s *declaredFieldsModelStore) GetAll(context.Context) ([]spi.ModelRef, error)   { return nil, nil }
func (s *declaredFieldsModelStore) Delete(context.Context, spi.ModelRef) error       { return nil }
func (s *declaredFieldsModelStore) Lock(context.Context, spi.ModelRef) error         { return nil }
func (s *declaredFieldsModelStore) Unlock(context.Context, spi.ModelRef) error       { return nil }
func (s *declaredFieldsModelStore) IsLocked(context.Context, spi.ModelRef) (bool, error) {
	return true, nil
}
func (s *declaredFieldsModelStore) SetChangeLevel(context.Context, spi.ModelRef, spi.ChangeLevel) error {
	return nil
}
func (s *declaredFieldsModelStore) ExtendSchema(context.Context, spi.ModelRef, spi.SchemaDelta) error {
	return nil
}

var _ spi.ModelStore = (*declaredFieldsModelStore)(nil)

// groupedStatsPathReq drives one request against a model declaring "name",
// returning the recorder.
func groupedStatsPathReq(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	ref := spi.ModelRef{EntityName: "X", ModelVersion: "1"}
	ms := &declaredFieldsModelStore{ref: ref, fields: []string{"name", "age"}}
	fields := map[string]schema.FieldDescriptor{
		"$.name": {Path: "$.name", Types: []spi.DataType{spi.String}},
		"$.age":  {Path: "$.age", Types: []spi.DataType{spi.Integer}},
	}
	resolver := func(_ *http.Request, _, _ string) (spi.EntityStore, spi.ModelRef, map[string]schema.FieldDescriptor, spi.ModelStore, bool, error) {
		return &fakeIterable{}, ref, fields, ms, true, nil
	}
	h := entity.NewGroupedStatsHandler(resolver, 10000, newFixedConsistency())
	req := httptest.NewRequest(http.MethodPost, "/api/entity/stats/X/1/query", strings.NewReader(body))
	req.SetPathValue("entityName", "X")
	req.SetPathValue("modelVersion", "1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestGroupedStatsHandler_UnknownConditionPath_Rejected(t *testing.T) {
	rec := groupedStatsPathReq(t, `{"groupBy":["state"],"condition":{"type":"simple","jsonPath":"$.nope","operatorType":"EQUALS","value":"x"}}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 — /search/direct rejects this condition (body: %s)", rec.Code, rec.Body.String())
	}
	if got := decodeProblemErrorCode(t, rec.Body.Bytes()); got != "INVALID_FIELD_PATH" {
		t.Fatalf("errorCode=%s, want INVALID_FIELD_PATH", got)
	}
}

func TestGroupedStatsHandler_UnknownGroupByPath_Rejected(t *testing.T) {
	rec := groupedStatsPathReq(t, `{"groupBy":["$.nope"]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400: grouping by a field the model does not declare "+
			"buckets every entity under \"absent\" and reports it as a result (body: %s)",
			rec.Code, rec.Body.String())
	}
	if got := decodeProblemErrorCode(t, rec.Body.Bytes()); got != "INVALID_FIELD_PATH" {
		t.Fatalf("errorCode=%s, want INVALID_FIELD_PATH", got)
	}
}

func TestGroupedStatsHandler_UnknownAggregateField_Rejected(t *testing.T) {
	rec := groupedStatsPathReq(t, `{"groupBy":["state"],"aggregations":[{"op":"sum","field":"$.nope","as":"s"}]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400: summing a field the model does not declare "+
			"reports 0 as though it were the total (body: %s)", rec.Code, rec.Body.String())
	}
	if got := decodeProblemErrorCode(t, rec.Body.Bytes()); got != "INVALID_FIELD_PATH" {
		t.Fatalf("errorCode=%s, want INVALID_FIELD_PATH", got)
	}
}

// The accept side: a declared path on every surface still runs.
func TestGroupedStatsHandler_DeclaredPaths_StillAccepted(t *testing.T) {
	rec := groupedStatsPathReq(t, `{"groupBy":["$.name"],"condition":{"type":"simple","jsonPath":"$.name","operatorType":"EQUALS","value":"x"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 for paths the model declares (body: %s)", rec.Code, rec.Body.String())
	}
}

// TestGroupedStatsHandler_ConditionTypeMismatch_Rejected: an operand with no
// type on its data field is refused as on /search/direct.
func TestGroupedStatsHandler_ConditionTypeMismatch_Rejected(t *testing.T) {
	rec := groupedStatsPathReq(t, `{"groupBy":["state"],"condition":{"type":"simple","jsonPath":"$.age","operatorType":"GREATER_THAN","value":"not-a-number"}}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 (body: %s)", rec.Code, rec.Body.String())
	}
	if got := decodeProblemErrorCode(t, rec.Body.Bytes()); got != "CONDITION_TYPE_MISMATCH" {
		t.Fatalf("errorCode=%s, want CONDITION_TYPE_MISMATCH", got)
	}
}

// refreshFailingModelStore serves a warm-but-stale cached descriptor (Get
// always succeeds, declaring only "name") and always FAILS its
// RefreshSchemaNode — modelling a genuine model-store outage discovered while
// confirming a possibly-stale field-path miss.
type refreshFailingModelStore struct {
	ref spi.ModelRef
}

func (s *refreshFailingModelStore) Get(context.Context, spi.ModelRef) (*spi.ModelDescriptor, error) {
	node := schema.NewObjectNode()
	node.SetChild("name", schema.NewLeafNode(schema.String))
	raw, err := schema.Marshal(node)
	if err != nil {
		return nil, err
	}
	return &spi.ModelDescriptor{Ref: s.ref, State: spi.ModelLocked, Schema: raw}, nil
}

func (s *refreshFailingModelStore) refreshDescriptor(context.Context, spi.ModelRef) (*spi.ModelDescriptor, error) {
	return nil, errors.New("connection refused")
}

func (s *refreshFailingModelStore) SchemaNode(ctx context.Context, ref spi.ModelRef) (*schema.ModelNode, error) {
	desc, err := s.Get(ctx, ref)
	if err != nil || desc == nil || len(desc.Schema) == 0 {
		return nil, err
	}
	return schema.Unmarshal(desc.Schema)
}

func (s *refreshFailingModelStore) RefreshSchemaNode(ctx context.Context, ref spi.ModelRef) (*schema.ModelNode, error) {
	desc, err := s.refreshDescriptor(ctx, ref)
	if err != nil || desc == nil || len(desc.Schema) == 0 {
		return nil, err
	}
	return schema.Unmarshal(desc.Schema)
}

func (s *refreshFailingModelStore) Save(context.Context, *spi.ModelDescriptor) error { return nil }
func (s *refreshFailingModelStore) GetAll(context.Context) ([]spi.ModelRef, error)   { return nil, nil }
func (s *refreshFailingModelStore) Delete(context.Context, spi.ModelRef) error       { return nil }
func (s *refreshFailingModelStore) Lock(context.Context, spi.ModelRef) error         { return nil }
func (s *refreshFailingModelStore) Unlock(context.Context, spi.ModelRef) error       { return nil }
func (s *refreshFailingModelStore) IsLocked(context.Context, spi.ModelRef) (bool, error) {
	return true, nil
}
func (s *refreshFailingModelStore) SetChangeLevel(context.Context, spi.ModelRef, spi.ChangeLevel) error {
	return nil
}
func (s *refreshFailingModelStore) ExtendSchema(context.Context, spi.ModelRef, spi.SchemaDelta) error {
	return nil
}

var _ spi.ModelStore = (*refreshFailingModelStore)(nil)

// TestGroupedStatsHandler_SchemaRefreshFailure_Returns5xxNot400 pins the
// review-round finding that grouped stats shares the same 400→5xx flip as
// /search/direct and conditional DELETE: a condition naming a field absent
// from the cached schema, whose confirming RefreshSchemaNode call itself FAILS,
// must be reported as infrastructure — not folded into the same 400
// INVALID_FIELD_PATH TestGroupedStatsHandler_UnknownConditionPath_Rejected
// pins for a genuinely-unknown path.
func TestGroupedStatsHandler_SchemaRefreshFailure_Returns5xxNot400(t *testing.T) {
	ref := spi.ModelRef{EntityName: "X", ModelVersion: "1"}
	ms := &refreshFailingModelStore{ref: ref}
	fields := map[string]schema.FieldDescriptor{
		"$.name": {Path: "$.name", Types: []spi.DataType{spi.String}},
	}
	resolver := func(_ *http.Request, _, _ string) (spi.EntityStore, spi.ModelRef, map[string]schema.FieldDescriptor, spi.ModelStore, bool, error) {
		return &fakeIterable{}, ref, fields, ms, true, nil
	}
	h := entity.NewGroupedStatsHandler(resolver, 10000, newFixedConsistency())
	body := `{"groupBy":["state"],"condition":{"type":"simple","jsonPath":"$.zz","operatorType":"EQUALS","value":"x"}}`
	req := httptest.NewRequest(http.MethodPost, "/api/entity/stats/X/1/query", strings.NewReader(body))
	req.SetPathValue("entityName", "X")
	req.SetPathValue("modelVersion", "1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code < http.StatusInternalServerError {
		t.Fatalf("status %d, want 5xx: a failed schema refresh is infrastructure, not a client fault (body: %s)",
			rec.Code, rec.Body.String())
	}
	if got := decodeProblemErrorCode(t, rec.Body.Bytes()); got == "INVALID_FIELD_PATH" {
		t.Errorf("errorCode=%s, must NOT be INVALID_FIELD_PATH — that is the genuine-unknown-path classification", got)
	}
}

// The condition is validated by the one sequence every surface shares, so a
// fault the service layer used to catch on its own is answered here.
func TestGroupedStatsHandler_ConditionFaults_ClassifiedLikeSearch(t *testing.T) {
	for _, tc := range []struct{ name, cond, code string }{
		{"malformed regex", `{"type":"simple","jsonPath":"$.color","operatorType":"MATCHES_PATTERN","value":"["}`, "INVALID_CONDITION"},
		{"string operator on a temporal meta field", `{"type":"lifecycle","field":"creationDate","operatorType":"CONTAINS","value":"2021"}`, "CONDITION_TYPE_MISMATCH"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeIterable{entities: []*spi.Entity{{Meta: spi.EntityMeta{State: "available"}, Data: []byte(`{"color":"red"}`)}}}
			fields := map[string]schema.FieldDescriptor{"$.color": {Types: []spi.DataType{spi.String}}}
			resolver := func(_ *http.Request, _, _ string) (spi.EntityStore, spi.ModelRef, map[string]schema.FieldDescriptor, spi.ModelStore, bool, error) {
				return store, spi.ModelRef{EntityName: "X", ModelVersion: "1"}, fields, nil, true, nil
			}
			h := entity.NewGroupedStatsHandler(resolver, 10000, newFixedConsistency())
			req := httptest.NewRequest(http.MethodPost, "/api/entity/stats/X/1/query",
				strings.NewReader(`{"groupBy":["state"],"condition":`+tc.cond+`}`))
			req.SetPathValue("entityName", "X")
			req.SetPathValue("modelVersion", "1")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400 (body: %s)", rec.Code, rec.Body.String())
			}
			if got := decodeProblemErrorCode(t, rec.Body.Bytes()); got != tc.code {
				t.Fatalf("errorCode=%s, want %s (body: %s)", got, tc.code, rec.Body.String())
			}
		})
	}
}

// --- One refresh per request ---
//
// The condition check, the path table and a group key that the request's
// schema cannot type share one read of the model as stored.

// widenedModelStore is a model store whose stored schema is fresh, newer than
// what the node has cached. It counts the reads of the stored schema, and a
// read fails with err when err is set.
type widenedModelStore struct {
	spi.ModelStore
	fresh     *schema.ModelNode
	err       error
	refreshes int
}

func (s *widenedModelStore) RefreshSchemaNode(context.Context, spi.ModelRef) (*schema.ModelNode, error) {
	s.refreshes++
	if s.err != nil {
		return nil, s.err
	}
	return s.fresh, nil
}

// modelOf returns a model whose fields are the named leaves with their types.
func modelOf(leaves map[string][]schema.DataType) *schema.ModelNode {
	root := schema.NewObjectNode()
	for name, types := range leaves {
		leaf := schema.NewLeafNode(types[0])
		leaf.AddScalarTypes(types[1:]...)
		root.SetChild(name, leaf)
	}
	return root
}

// statsOnStaleNode sends body to a node that has cached the schema cached
// while the stored one is fresh, over rows, and returns the response and the
// number of reads of the stored schema.
func statsOnStaleNode(t *testing.T, cached, fresh *schema.ModelNode, rows []*spi.Entity, body string) (*httptest.ResponseRecorder, int) {
	t.Helper()
	return statsOnNode(t, cached, &widenedModelStore{fresh: fresh}, rows, body)
}

// statsOnNode sends body to a node that has cached the schema cached and
// reads the stored one from ms, over rows, and returns the response and the
// number of reads of the stored schema.
func statsOnNode(t *testing.T, cached *schema.ModelNode, ms *widenedModelStore, rows []*spi.Entity, body string) (*httptest.ResponseRecorder, int) {
	t.Helper()
	ref := spi.ModelRef{EntityName: "X", ModelVersion: "1"}
	resolver := func(_ *http.Request, _, _ string) (spi.EntityStore, spi.ModelRef, map[string]schema.FieldDescriptor, spi.ModelStore, bool, error) {
		return &fakeIterable{entities: rows}, ref, cached.FieldsMap(), ms, true, nil
	}
	h := entity.NewGroupedStatsHandler(resolver, 10000, newFixedConsistency())
	req := httptest.NewRequest(http.MethodPost, "/api/entity/stats/X/1/query", strings.NewReader(body))
	req.SetPathValue("entityName", "X")
	req.SetPathValue("modelVersion", "1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec, ms.refreshes
}

var datedRows = []*spi.Entity{
	{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"d":"2024-06-01","z":"a"}`)},
	{Meta: spi.EntityMeta{State: "x"}, Data: []byte(`{"d":"2024-06-01","z":"a"}`)},
}

// TestGroupedStatsHandler_StaleGroupKey_RefreshesOnce: a stored date the
// cached schema does not type is keyed on the stored schema, read once.
func TestGroupedStatsHandler_StaleGroupKey_RefreshesOnce(t *testing.T) {
	cached := modelOf(map[string][]schema.DataType{"d": {schema.Integer}, "z": {schema.String}})
	fresh := modelOf(map[string][]schema.DataType{"d": {schema.Integer, schema.LocalDate}, "z": {schema.String}})
	rec, refreshes := statsOnStaleNode(t, cached, fresh, datedRows, `{"groupBy":["$.d"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	if refreshes != 1 {
		t.Errorf("read the stored schema %d times, want 1", refreshes)
	}
	if !strings.Contains(rec.Body.String(), `"value":"2024-06-01"`) {
		t.Errorf("body %s, want the group 2024-06-01", rec.Body.String())
	}
}

// TestGroupedStatsHandler_StaleGroupKey_AfterConditionRefresh_500: when the
// condition has spent the request's refresh, a group key the refreshed schema
// cannot type either fails the request at once, without a second read.
func TestGroupedStatsHandler_StaleGroupKey_AfterConditionRefresh_500(t *testing.T) {
	cached := modelOf(map[string][]schema.DataType{"d": {schema.Integer}})
	fresh := modelOf(map[string][]schema.DataType{"d": {schema.Integer}, "z": {schema.String}})
	rec, refreshes := statsOnStaleNode(t, cached, fresh, datedRows,
		`{"groupBy":["$.d"],"condition":{"type":"simple","jsonPath":"$.z","operatorType":"EQUALS","value":"a"}}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500 (body: %s)", rec.Code, rec.Body.String())
	}
	if refreshes != 1 {
		t.Errorf("read the stored schema %d times, want 1", refreshes)
	}
	if strings.Contains(rec.Body.String(), "LOCAL_DATE") || strings.Contains(rec.Body.String(), `\"d\"`) {
		t.Errorf("body %s repeats the detail; it goes to the log only", rec.Body.String())
	}
}

// TestGroupedStatsHandler_StaleGroupKey_RefreshFails_500: a stored date the
// cached schema does not type, where the read of the stored schema fails,
// fails the request as an internal error after that one read. Neither the
// cause nor the stored value is answered.
func TestGroupedStatsHandler_StaleGroupKey_RefreshFails_500(t *testing.T) {
	cached := modelOf(map[string][]schema.DataType{"d": {schema.Integer}})
	ms := &widenedModelStore{err: errors.New("connection refused")}
	rec, refreshes := statsOnNode(t, cached, ms, datedRows, `{"groupBy":["$.d"]}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500 (body: %s)", rec.Code, rec.Body.String())
	}
	if refreshes != 1 {
		t.Errorf("read the stored schema %d times, want 1", refreshes)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"ticket"`) {
		t.Errorf("body %s carries no ticket", body)
	}
	for _, detail := range []string{"connection refused", "2024-06-01", "LOCAL_DATE", `\"d\"`} {
		if strings.Contains(body, detail) {
			t.Errorf("body %s holds %q; the detail goes to the log only", body, detail)
		}
	}
}

// TestGroupedStatsHandler_PathTable_DecidedOnStoredSchema: a groupBy path
// that holds only null in the cached schema is decided on the stored one,
// where another node has added a type; one that holds only null there too is
// refused.
func TestGroupedStatsHandler_PathTable_DecidedOnStoredSchema(t *testing.T) {
	cached := modelOf(map[string][]schema.DataType{"d": {schema.Null}})
	t.Run("widened", func(t *testing.T) {
		fresh := modelOf(map[string][]schema.DataType{"d": {schema.Null, schema.LocalDate}})
		rec, refreshes := statsOnStaleNode(t, cached, fresh, datedRows, `{"groupBy":["$.d"]}`)
		if rec.Code != http.StatusOK || refreshes != 1 {
			t.Fatalf("status %d after %d reads, want 200 after 1 (body: %s)", rec.Code, refreshes, rec.Body.String())
		}
	})
	t.Run("still NULL only", func(t *testing.T) {
		rec, refreshes := statsOnStaleNode(t, cached, cached, nil, `{"groupBy":["$.d"]}`)
		if rec.Code != http.StatusBadRequest || refreshes != 1 {
			t.Fatalf("status %d after %d reads, want 400 after 1 (body: %s)", rec.Code, refreshes, rec.Body.String())
		}
		if got := decodeProblemErrorCode(t, rec.Body.Bytes()); got != "INVALID_GROUP_BY_PATH" {
			t.Fatalf("errorCode=%s, want INVALID_GROUP_BY_PATH", got)
		}
	})
	t.Run("aggregation without a number", func(t *testing.T) {
		text := modelOf(map[string][]schema.DataType{"d": {schema.String}})
		rec, refreshes := statsOnStaleNode(t, text, text, nil,
			`{"groupBy":["state"],"aggregations":[{"op":"sum","field":"$.d"}]}`)
		if rec.Code != http.StatusBadRequest || refreshes != 1 {
			t.Fatalf("status %d after %d reads, want 400 after 1 (body: %s)", rec.Code, refreshes, rec.Body.String())
		}
		if got := decodeProblemErrorCode(t, rec.Body.Bytes()); got != "INVALID_AGGREGATION_FIELD" {
			t.Fatalf("errorCode=%s, want INVALID_AGGREGATION_FIELD", got)
		}
	})
}
