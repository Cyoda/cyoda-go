package parity

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/cyoda/cyoda-go/e2e/parity/client"
)

// meta_field_name.go pins that an entity's own top-level "_meta" data field is
// ordinary domain data on every backend: stored, returned, listed, searched,
// sorted and grouped like any other field, and never confused with the
// entity's metadata (state, creation date, transition, ...), which is read
// through the lifecycle surface.

// metaFieldSample declares a top-level "_meta" object with the same keys the
// storage metadata uses, so a backend that keeps its metadata under that key
// would collide with the data.
const metaFieldSample = `{"_meta":{"state":"s","deleted":true,"n":1},"a":1}`

func metaFieldDataEqual(t *testing.T, label string, got map[string]any, wantJSON string) {
	t.Helper()
	var want map[string]any
	if err := json.Unmarshal([]byte(wantJSON), &want); err != nil {
		t.Fatalf("[%s] unmarshal want: %v", label, err)
	}
	if !reflect.DeepEqual(got, want) {
		gb, _ := json.Marshal(got)
		t.Errorf("[%s] data = %s, want %s", label, gb, wantJSON)
	}
}

// RunEntityDataFieldNamedMetaRoundTrips pins that an entity whose data has a
// top-level "_meta" object (carrying the keys "state" and "deleted") reads
// back unchanged by id, as at a point in time and in a model listing, and that
// meta.state is the workflow's state, not the data's.
func RunEntityDataFieldNamedMetaRoundTrips(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)

	const modelName = "parity-meta-field-roundtrip"
	const modelVersion = 1
	setupModelWithWorkflow(t, c, modelName, modelVersion, metaFieldSample, searchWorkflowJSON)

	const payload = `{"_meta":{"state":"user","deleted":true,"n":7},"a":1}`
	id, err := c.CreateEntity(t, modelName, modelVersion, payload)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}

	got, err := c.GetEntity(t, id)
	if err != nil {
		t.Fatalf("GetEntity: %v", err)
	}
	metaFieldDataEqual(t, "GetEntity", got.Data, payload)
	if got.Meta.State == "user" || got.Meta.State == "" {
		t.Errorf("meta.state = %q, want the workflow's state", got.Meta.State)
	}
	wantState := got.Meta.State

	instant := LatestChangeTime(t, c, id)
	at, err := c.GetEntityAt(t, id, instant)
	if err != nil {
		t.Fatalf("GetEntityAt: %v", err)
	}
	metaFieldDataEqual(t, "GetEntityAt", at.Data, payload)
	if at.Meta.State != wantState {
		t.Errorf("GetEntityAt meta.state = %q, want %q", at.Meta.State, wantState)
	}

	listed, err := c.ListEntitiesByModelAt(t, modelName, modelVersion, instant)
	if err != nil {
		t.Fatalf("ListEntitiesByModelAt: %v", err)
	}
	if len(listed) != 1 {
		t.Fatalf("ListEntitiesByModelAt returned %d entities, want 1", len(listed))
	}
	metaFieldDataEqual(t, "ListEntitiesByModelAt", listed[0].Data, payload)
	if listed[0].Meta.State != wantState {
		t.Errorf("listed meta.state = %q, want %q", listed[0].Meta.State, wantState)
	}
}

// RunSearchDataPathUnderMeta pins that a data path under a model-declared
// "_meta" field is searched, null-tested, sorted and grouped as data, and that
// the entity's workflow state is not matched by "$._meta.state".
func RunSearchDataPathUnderMeta(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)

	const modelName = "parity-meta-field-search"
	const modelVersion = 1
	setupSortModelWithSample(t, c, modelName, modelVersion, metaFieldSample)

	id1, err := c.CreateEntity(t, modelName, modelVersion, `{"_meta":{"state":"user","n":1},"a":1}`)
	if err != nil {
		t.Fatalf("CreateEntity n=1: %v", err)
	}
	id2, err := c.CreateEntity(t, modelName, modelVersion, `{"_meta":{"state":"user","n":2},"a":2}`)
	if err != nil {
		t.Fatalf("CreateEntity n=2: %v", err)
	}
	idNone, err := c.CreateEntity(t, modelName, modelVersion, `{"_meta":{"state":"other"},"a":3}`)
	if err != nil {
		t.Fatalf("CreateEntity without n: %v", err)
	}

	simple := func(path, op string, value any) string {
		b, _ := json.Marshal(map[string]any{"type": "simple", "jsonPath": path, "operatorType": op, "value": value})
		return string(b)
	}
	for _, tc := range []struct {
		label string
		cond  string
		want  []string
	}{
		{"n EQUALS 2", simple("$._meta.n", "EQUALS", 2), []string{id2.String()}},
		{"n IS_NULL", simple("$._meta.n", "IS_NULL", nil), []string{idNone.String()}},
		{"n NOT_NULL", simple("$._meta.n", "NOT_NULL", nil), []string{id1.String(), id2.String()}},
		{"state EQUALS user", simple("$._meta.state", "EQUALS", "user"), []string{id1.String(), id2.String()}},
		{"state EQUALS workflow state", simple("$._meta.state", "EQUALS", "CREATED"), nil},
	} {
		results, err := c.SyncSearch(t, modelName, modelVersion, tc.cond)
		if err != nil {
			t.Fatalf("[%s] SyncSearch: %v", tc.label, err)
		}
		assertResultIDSet(t, tc.label, results, tc.want)
	}

	// Ascending by the data path; the entity without the value sorts last
	// (the same nulls-last rule as any other data field).
	asc, err := c.SyncSearchSorted(t, modelName, modelVersion, sortMatchAll, []string{"_meta.n:asc"})
	if err != nil {
		t.Fatalf("SyncSearchSorted: %v", err)
	}
	assertSortedIDs(t, "_meta.n:asc", asc, []string{id1.String(), id2.String(), idNone.String()})

	buckets, err := c.QueryGroupedStats(t, modelName, modelVersion, client.GroupedStatsRequest{
		GroupBy: []string{"$._meta.n"},
	})
	if err != nil {
		t.Fatalf("grouped stats by $._meta.n: %v", err)
	}
	if len(buckets) != 3 {
		t.Fatalf("grouped stats returned %d buckets, want 3 (1, 2, null): %+v", len(buckets), buckets)
	}
	seen := map[string]int64{}
	for _, b := range buckets {
		if len(b.GroupKey) != 1 {
			t.Fatalf("bucket group key = %+v, want one entry", b.GroupKey)
		}
		k := "null"
		if v := b.GroupKey[0].Value; v != nil {
			k = fmt.Sprint(v)
		}
		seen[k] = b.Count
	}
	for _, k := range []string{"1", "2", "null"} {
		if seen[k] != 1 {
			t.Errorf("bucket %q count = %d, want 1; buckets=%+v", k, seen[k], buckets)
		}
	}
}

// RunSearchLifecycleBesideDataMetaFields pins that lifecycle conditions read
// the entity's metadata even when the data carries "_meta.creationDate" and
// "_meta.transitionForLatestSave" fields of its own.
func RunSearchLifecycleBesideDataMetaFields(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)

	const modelName = "parity-meta-field-lifecycle"
	const modelVersion = 1
	setupSortModelWithSample(t, c, modelName, modelVersion,
		`{"_meta":{"creationDate":"2000-01-01T00:00:00Z","transitionForLatestSave":"x"},"a":1}`)

	id, err := c.CreateEntity(t, modelName, modelVersion,
		`{"_meta":{"creationDate":"1999-01-01T00:00:00Z","transitionForLatestSave":"not-a-transition"},"a":1}`)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	got, err := c.GetEntity(t, id)
	if err != nil {
		t.Fatalf("GetEntity: %v", err)
	}
	transition := got.Meta.TransitionForLatestSave
	if transition == "" || transition == "not-a-transition" {
		t.Fatalf("meta.transitionForLatestSave = %q, want the engine's transition", transition)
	}

	for _, tc := range []struct {
		label string
		cond  string
		want  []string
	}{
		{"transition is the engine's", lifecycleTemporalCond(t, "transitionForLatestSave", "EQUALS", transition), []string{id.String()}},
		// The data says 1999; the real creation date is later than 2000.
		{"creationDate after 2000", lifecycleTemporalCond(t, "creationDate", "GREATER_THAN", "2000-01-01T00:00:00Z"), []string{id.String()}},
		{"transition is not the data's", lifecycleTemporalCond(t, "transitionForLatestSave", "EQUALS", "not-a-transition"), nil},
	} {
		results, err := c.SyncSearch(t, modelName, modelVersion, tc.cond)
		if err != nil {
			t.Fatalf("[%s] SyncSearch: %v", tc.label, err)
		}
		assertResultIDSet(t, tc.label, results, tc.want)
	}
}

// RunGetEntityAtAfterDelete pins that an as-at read of a deleted entity
// answers the entity at an instant before the delete and 404 ENTITY_NOT_FOUND
// at an instant after it — never an empty entity.
func RunGetEntityAtAfterDelete(t *testing.T, fixture BackendFixture) {
	tenant := fixture.NewTenant(t)
	c := client.NewClient(fixture.BaseURL(), tenant.Token)

	const modelName = "parity-get-at-after-delete"
	const modelVersion = 1
	setupTemporalWorkflow(t, c, modelName, modelVersion)

	id, err := c.CreateEntity(t, modelName, modelVersion, `{"name":"Temporal","amount":0,"status":"init"}`)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	t1 := LatestChangeTime(t, c, id)

	// Space the delete past t1 so the two instants are distinct even on a
	// millisecond-precision backend.
	time.Sleep(2 * time.Millisecond)
	if err := c.DeleteEntity(t, id); err != nil {
		t.Fatalf("DeleteEntity: %v", err)
	}
	t2 := LatestChangeTime(t, c, id)

	at, err := c.GetEntityAt(t, id, t1)
	if err != nil {
		t.Fatalf("GetEntityAt(before delete): %v", err)
	}
	if at.Meta.ID != id.String() {
		t.Errorf("GetEntityAt(before delete) id = %q, want %q", at.Meta.ID, id)
	}
	if at.Data["name"] != "Temporal" {
		t.Errorf("GetEntityAt(before delete) data = %v, want the entity's data", at.Data)
	}

	status, body, err := c.GetEntityAtRaw(t, id, t2)
	if err != nil {
		t.Fatalf("GetEntityAtRaw(after delete): %v", err)
	}
	if status != http.StatusNotFound {
		t.Fatalf("GetEntityAt(after delete) status = %d, want 404; body=%s", status, body)
	}
	if !containsErrorCode(body, "ENTITY_NOT_FOUND") {
		t.Errorf("GetEntityAt(after delete) expected errorCode ENTITY_NOT_FOUND, body=%s", body)
	}
}
