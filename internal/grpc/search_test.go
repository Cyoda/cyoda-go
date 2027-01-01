package grpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	cepb "github.com/cyoda/cyoda-go/api/grpc/cloudevents"
	events "github.com/cyoda/cyoda-go/api/grpc/events"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
	"github.com/cyoda/cyoda-go/internal/domain/search"
	"github.com/cyoda/cyoda-go/internal/platformclock"
	"github.com/cyoda/cyoda-go/plugins/memory"
)

// TestEntityStatsByStateGet_UnknownModel_ModelNotFound verifies that
// EntityStatsByStateGetRequest for an unregistered model returns a CLIENT_ERROR
// envelope response with MODEL_NOT_FOUND in the message, not a zero-count success.
func TestEntityStatsByStateGet_UnknownModel_ModelNotFound(t *testing.T) {
	svc, ctx := newTestEnv(t)

	ce := makeCE(EntityStatsByStateGetRequest, map[string]any{
		"id":    "stats-state-unknown",
		"model": map[string]any{"name": "does-not-exist", "version": 1},
	})
	stream := &mockEntityStream{ctx: ctx}
	if err := svc.EntitySearchCollection(ce, stream); err != nil {
		t.Fatalf("unexpected stream-level error (errors should be envelope responses): %v", err)
	}
	if len(stream.sent) == 0 {
		t.Fatal("expected an error response on the stream, got empty stream")
	}
	var typed events.EntityStatsByStateResponseJson
	validateResponse(t, stream.sent[0], &typed)
	if typed.Success {
		t.Fatal("expected success=false for unknown model")
	}
	if typed.Error == nil {
		t.Fatal("expected error block in response")
	}
	if typed.Error.Code != "CLIENT_ERROR" {
		t.Errorf("expected code=CLIENT_ERROR, got %q", typed.Error.Code)
	}
	if !strings.Contains(typed.Error.Message, "MODEL_NOT_FOUND") {
		t.Errorf("expected MODEL_NOT_FOUND in message, got %q", typed.Error.Message)
	}
}

// TestEntityStatsGet_UnknownModel_ModelNotFound verifies that EntityStatsGetRequest
// for an unregistered model returns a CLIENT_ERROR envelope response with
// MODEL_NOT_FOUND in the message, not a zero-count success.
func TestEntityStatsGet_UnknownModel_ModelNotFound(t *testing.T) {
	svc, ctx := newTestEnv(t)

	ce := makeCE(EntityStatsGetRequest, map[string]any{
		"id":    "stats-unknown",
		"model": map[string]any{"name": "does-not-exist", "version": 1},
	})
	stream := &mockEntityStream{ctx: ctx}
	if err := svc.EntitySearchCollection(ce, stream); err != nil {
		t.Fatalf("unexpected stream-level error (errors should be envelope responses): %v", err)
	}
	if len(stream.sent) == 0 {
		t.Fatal("expected an error response on the stream, got empty stream")
	}
	var typed events.EntityStatsResponseJson
	validateResponse(t, stream.sent[0], &typed)
	if typed.Success {
		t.Fatal("expected success=false for unknown model")
	}
	if typed.Error == nil {
		t.Fatal("expected error block in response")
	}
	if typed.Error.Code != "CLIENT_ERROR" {
		t.Errorf("expected code=CLIENT_ERROR, got %q", typed.Error.Code)
	}
	if !strings.Contains(typed.Error.Message, "MODEL_NOT_FOUND") {
		t.Errorf("expected MODEL_NOT_FOUND in message, got %q", typed.Error.Message)
	}
}

// TestEntityGetAll_UnknownModel_ModelNotFound verifies that EntityGetAllRequest
// for an unregistered model returns a CLIENT_ERROR envelope response with
// MODEL_NOT_FOUND in the message, not an empty stream.
func TestEntityGetAll_UnknownModel_ModelNotFound(t *testing.T) {
	svc, ctx := newTestEnv(t)

	ce := makeCE(EntityGetAllRequest, map[string]any{
		"id":    "getall-unknown",
		"model": map[string]any{"name": "does-not-exist", "version": 1},
	})
	stream := &mockEntityStream{ctx: ctx}
	if err := svc.EntitySearchCollection(ce, stream); err != nil {
		t.Fatalf("unexpected stream-level error (errors should be envelope responses): %v", err)
	}
	if len(stream.sent) == 0 {
		t.Fatal("expected an error response on the stream, got empty stream")
	}
	var typed events.EntityResponseJson
	validateResponse(t, stream.sent[0], &typed)
	if typed.Success {
		t.Fatal("expected success=false for unknown model")
	}
	if typed.Error == nil {
		t.Fatal("expected error block in response")
	}
	if typed.Error.Code != "CLIENT_ERROR" {
		t.Errorf("expected code=CLIENT_ERROR, got %q", typed.Error.Code)
	}
	if !strings.Contains(typed.Error.Message, "MODEL_NOT_FOUND") {
		t.Errorf("expected MODEL_NOT_FOUND in message, got %q", typed.Error.Message)
	}
}

// TestEntitySearch_DirectSearch_OrderBy_SourceMeta verifies that a direct search
// with source:"meta" on the canonical meta field "creationDate" succeeds,
// exercising the SourceMeta mapping branch in handleDirectSearchRequest.
func TestEntitySearch_DirectSearch_OrderBy_SourceMeta(t *testing.T) {
	svc, ctx := newTestEnv(t)
	importAndLockModel(t, svc, ctx, "person", "1", map[string]any{"surname": "Smith"})

	_, err := svc.EntityManage(ctx, makeCE(EntityCreateRequest, map[string]any{
		"id": "c-meta-1", "dataFormat": "JSON",
		"payload": map[string]any{
			"model": map[string]any{"name": "person", "version": 1},
			"data":  map[string]any{"surname": "Smith"},
		},
	}))
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}

	ce := makeCE(EntitySearchRequest, map[string]any{
		"id":    "s-meta-1",
		"model": map[string]any{"name": "person", "version": 1},
		"condition": map[string]any{
			"type": "group", "operator": "AND", "conditions": []any{},
		},
		"orderBy": []any{
			map[string]any{"path": "creationDate", "source": "meta"},
		},
	})
	stream := &mockEntityStream{ctx: ctx}
	if err := svc.EntitySearchCollection(ce, stream); err != nil {
		t.Fatalf("unexpected stream error: %v", err)
	}
	if len(stream.sent) == 0 {
		t.Fatal("expected at least one response")
	}
	var typed events.EntityResponseJson
	validateResponse(t, stream.sent[0], &typed)
	if !typed.Success {
		t.Errorf("expected success=true with source:meta; error: %v", typed.Error)
	}
}

// TestEntitySearch_SnapshotSearch_OrderBy_SourceMeta verifies that an async
// snapshot search with source:"meta" on the canonical meta field "creationDate"
// is accepted and returns a snapshot ID, exercising the SourceMeta mapping
// branch in handleSnapshotSearchRequest.
func TestEntitySearch_SnapshotSearch_OrderBy_SourceMeta(t *testing.T) {
	svc, ctx := newTestEnv(t)
	importAndLockModel(t, svc, ctx, "person", "1", map[string]any{"surname": "Smith"})

	ce := makeCE(EntitySnapshotSearchRequest, map[string]any{
		"id":    "snap-meta-1",
		"model": map[string]any{"name": "person", "version": 1},
		"condition": map[string]any{
			"type": "group", "operator": "AND", "conditions": []any{},
		},
		"orderBy": []any{
			map[string]any{"path": "creationDate", "source": "meta"},
		},
	})
	resp, err := svc.EntitySearch(ctx, ce)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var typed events.EntitySnapshotSearchResponseJson
	validateResponse(t, resp, &typed)
	if !typed.Success {
		t.Fatalf("expected success=true with source:meta; error: %v", typed.Error)
	}
	if typed.Status.SnapshotID == "" {
		t.Error("expected non-empty snapshotId")
	}
}

// TestEntitySearch_DirectSearch_OrderBy_DescOrdering verifies that Path and
// Desc are wired end-to-end through the real search engine: two entities with
// distinct "tag" values are seeded and the streamed result order must reflect
// the requested direction (desc, then asc).
func TestEntitySearch_DirectSearch_OrderBy_DescOrdering(t *testing.T) {
	svc, ctx := newTestEnv(t)
	importAndLockModel(t, svc, ctx, "item", "1", map[string]any{"tag": "x"})

	for _, tag := range []string{"aaa", "zzz"} {
		_, err := svc.EntityManage(ctx, makeCE(EntityCreateRequest, map[string]any{
			"id": "c-ord-" + tag, "dataFormat": "JSON",
			"payload": map[string]any{
				"model": map[string]any{"name": "item", "version": 1},
				"data":  map[string]any{"tag": tag},
			},
		}))
		if err != nil {
			t.Fatalf("create %q failed: %v", tag, err)
		}
	}

	getTagOrder := func(t *testing.T, desc bool) []string {
		t.Helper()
		ce := makeCE(EntitySearchRequest, map[string]any{
			"id":    "s-ord-desc",
			"model": map[string]any{"name": "item", "version": 1},
			"condition": map[string]any{
				"type": "group", "operator": "AND", "conditions": []any{},
			},
			"orderBy": []any{
				map[string]any{"path": "tag", "desc": desc},
			},
		})
		stream := &mockEntityStream{ctx: ctx}
		if err := svc.EntitySearchCollection(ce, stream); err != nil {
			t.Fatalf("unexpected stream error: %v", err)
		}
		if len(stream.sent) != 2 {
			t.Fatalf("expected 2 results, got %d", len(stream.sent))
		}
		var tags []string
		for _, sent := range stream.sent {
			var typed events.EntityResponseJson
			validateResponse(t, sent, &typed)
			if !typed.Success {
				t.Fatalf("expected success=true; error: %v", typed.Error)
			}
			dataMap, ok := typed.Payload.Data.(map[string]interface{})
			if !ok {
				t.Fatalf("Payload.Data is not map[string]interface{}: %T", typed.Payload.Data)
			}
			tag, ok := dataMap["tag"].(string)
			if !ok {
				t.Fatalf("tag field is not a string: %T", dataMap["tag"])
			}
			tags = append(tags, tag)
		}
		return tags
	}

	// desc:true — lexicographically larger value must come first.
	if got := getTagOrder(t, true); len(got) == 2 && (got[0] != "zzz" || got[1] != "aaa") {
		t.Errorf("desc order: expected [zzz aaa], got %v", got)
	}

	// desc:false — lexicographically smaller value must come first.
	if got := getTagOrder(t, false); len(got) == 2 && (got[0] != "aaa" || got[1] != "zzz") {
		t.Errorf("asc order: expected [aaa zzz], got %v", got)
	}
}

// TestEntitySearch_DirectSearch_OrderBy_ValidField verifies that a direct
// search with a valid orderBy path resolves successfully.
func TestEntitySearch_DirectSearch_OrderBy_ValidField(t *testing.T) {
	svc, ctx := newTestEnv(t)
	importAndLockModel(t, svc, ctx, "person", "1", map[string]any{"surname": "Smith"})

	// Create an entity so search has something to return.
	_, err := svc.EntityManage(ctx, makeCE(EntityCreateRequest, map[string]any{
		"id": "c1", "dataFormat": "JSON",
		"payload": map[string]any{
			"model": map[string]any{"name": "person", "version": 1},
			"data":  map[string]any{"surname": "Smith"},
		},
	}))
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}

	ce := makeCE(EntitySearchRequest, map[string]any{
		"id":    "s1",
		"model": map[string]any{"name": "person", "version": 1},
		"condition": map[string]any{
			"type": "group", "operator": "AND", "conditions": []any{},
		},
		"orderBy": []any{
			map[string]any{"path": "surname", "desc": true},
		},
	})
	stream := &mockEntityStream{ctx: ctx}
	if err := svc.EntitySearchCollection(ce, stream); err != nil {
		t.Fatalf("unexpected stream error: %v", err)
	}
	if len(stream.sent) == 0 {
		t.Fatal("expected at least one response")
	}
	var typed events.EntityResponseJson
	validateResponse(t, stream.sent[0], &typed)
	if !typed.Success {
		t.Errorf("expected success=true; error: %v", typed.Error)
	}
}

// TestEntitySearch_DirectSearch_OrderBy_InvalidField verifies that a direct
// search with an unknown sort path returns CLIENT_ERROR / INVALID_FIELD_PATH.
func TestEntitySearch_DirectSearch_OrderBy_InvalidField(t *testing.T) {
	svc, ctx := newTestEnv(t)
	importAndLockModel(t, svc, ctx, "person", "1", map[string]any{"surname": "Smith"})

	ce := makeCE(EntitySearchRequest, map[string]any{
		"id":    "s2",
		"model": map[string]any{"name": "person", "version": 1},
		"condition": map[string]any{
			"type": "group", "operator": "AND", "conditions": []any{},
		},
		"orderBy": []any{
			map[string]any{"path": "nope"},
		},
	})
	stream := &mockEntityStream{ctx: ctx}
	if err := svc.EntitySearchCollection(ce, stream); err != nil {
		t.Fatalf("unexpected stream error (errors should be envelope responses): %v", err)
	}
	if len(stream.sent) == 0 {
		t.Fatal("expected an error response on the stream")
	}
	var typed events.EntityResponseJson
	validateResponse(t, stream.sent[0], &typed)
	if typed.Success {
		t.Fatal("expected success=false for unknown sort field")
	}
	if typed.Error == nil {
		t.Fatal("expected error block in response")
	}
	if typed.Error.Code != "CLIENT_ERROR" {
		t.Errorf("expected code=CLIENT_ERROR, got %q", typed.Error.Code)
	}
	if !strings.Contains(typed.Error.Message, "INVALID_FIELD_PATH") {
		t.Errorf("expected INVALID_FIELD_PATH in message, got %q", typed.Error.Message)
	}
}

// TestEntitySearch_SnapshotSearch_OrderBy_ResultsOrdered is the gRPC cell of
// design §9 row 19 ("Async result ordering respected end-to-end"): it drives
// the whole async round-trip over the gRPC door — EntitySnapshotSearchRequest
// (submit) -> SnapshotGetStatusRequest (poll to SUCCESSFUL) ->
// SnapshotGetRequest (stream results) — and asserts the STREAMED RESULT ORDER
// matches the requested orderBy.
//
// The sibling _OrderBy_ValidField / _OrderBy_SourceMeta tests assert only
// that the orderBy payload is ACCEPTED (success + a snapshot id); neither
// reads a single result back, so neither can tell an honoured orderBy from
// an ignored one. This one can.
//
// Non-vacuous by construction: the same seeded model is searched twice, asc
// and desc, and both directions are asserted. The seed order ("bbb","ccc",
// "aaa") matches neither, so an implementation that dropped orderBy on the
// floor — returning canonical entity-ID or insertion order — fails at least
// one of the two assertions whatever that canonical order happens to be.
func TestEntitySearch_SnapshotSearch_OrderBy_ResultsOrdered(t *testing.T) {
	svc, ctx := newTestEnv(t)
	importAndLockModel(t, svc, ctx, "person", "1", map[string]any{"surname": "Smith"})

	for _, surname := range []string{"bbb", "ccc", "aaa"} {
		if _, err := svc.EntityManage(ctx, makeCE(EntityCreateRequest, map[string]any{
			"id": "c-snap-ord-" + surname, "dataFormat": "JSON",
			"payload": map[string]any{
				"model": map[string]any{"name": "person", "version": 1},
				"data":  map[string]any{"surname": surname},
			},
		})); err != nil {
			t.Fatalf("create %q failed: %v", surname, err)
		}
	}

	// snapshotSurnames runs one full submit/poll/read round-trip and returns
	// the surnames in the order the results stream delivered them.
	snapshotSurnames := func(t *testing.T, desc bool) []string {
		t.Helper()
		tag := fmt.Sprintf("snap-ord-%v", desc)

		submitResp, err := svc.EntitySearch(ctx, makeCE(EntitySnapshotSearchRequest, map[string]any{
			"id":    tag,
			"model": map[string]any{"name": "person", "version": 1},
			"condition": map[string]any{
				"type": "group", "operator": "AND", "conditions": []any{},
			},
			"orderBy": []any{
				map[string]any{"path": "surname", "desc": desc},
			},
		}))
		if err != nil {
			t.Fatalf("submit (desc=%v): %v", desc, err)
		}
		var submitted events.EntitySnapshotSearchResponseJson
		validateResponse(t, submitResp, &submitted)
		if !submitted.Success {
			t.Fatalf("submit (desc=%v): success=false; error: %v", desc, submitted.Error)
		}
		snapshotID := submitted.Status.SnapshotID
		if snapshotID == "" {
			t.Fatalf("submit (desc=%v): empty snapshotId", desc)
		}

		// Poll the real status surface — no fixed sleep; async means async.
		deadline := time.Now().Add(10 * time.Second)
		for settled := false; !settled; {
			statusResp, err := svc.EntitySearch(ctx, makeCE(SnapshotGetStatusRequest, map[string]any{
				"id": tag, "snapshotId": snapshotID,
			}))
			if err != nil {
				t.Fatalf("status (desc=%v): %v", desc, err)
			}
			var st events.EntitySnapshotSearchResponseJson
			validateResponse(t, statusResp, &st)
			if !st.Success {
				t.Fatalf("status (desc=%v): success=false; error: %v", desc, st.Error)
			}
			switch string(st.Status.Status) {
			case "SUCCESSFUL":
				settled = true
			case "FAILED", "CANCELLED":
				t.Fatalf("status (desc=%v): job settled %s, want SUCCESSFUL", desc, st.Status.Status)
			default:
				if time.Now().After(deadline) {
					t.Fatalf("status (desc=%v): timed out waiting for SUCCESSFUL (last=%s)", desc, st.Status.Status)
				}
				time.Sleep(5 * time.Millisecond)
			}
		}

		stream := &mockEntityStream{ctx: ctx}
		if err := svc.EntitySearchCollection(makeCE(SnapshotGetRequest, map[string]any{
			"id": tag, "snapshotId": snapshotID, "pageNumber": 0, "pageSize": 100,
		}), stream); err != nil {
			t.Fatalf("results (desc=%v): unexpected stream error: %v", desc, err)
		}
		surnames := make([]string, 0, len(stream.sent))
		for i, sent := range stream.sent {
			var typed events.EntityResponseJson
			validateResponse(t, sent, &typed)
			if !typed.Success {
				t.Fatalf("results (desc=%v)[%d]: success=false; error: %v", desc, i, typed.Error)
			}
			dataMap, ok := typed.Payload.Data.(map[string]interface{})
			if !ok {
				t.Fatalf("results (desc=%v)[%d]: Payload.Data is not a map: %T", desc, i, typed.Payload.Data)
			}
			surname, ok := dataMap["surname"].(string)
			if !ok {
				t.Fatalf("results (desc=%v)[%d]: surname is not a string: %v", desc, i, dataMap["surname"])
			}
			surnames = append(surnames, surname)
		}
		return surnames
	}

	assertOrder := func(t *testing.T, desc bool, want []string) {
		t.Helper()
		got := snapshotSurnames(t, desc)
		if len(got) != len(want) {
			t.Fatalf("desc=%v: got %d results %v, want %d %v", desc, len(got), got, len(want), want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("desc=%v: result order %v, want %v", desc, got, want)
			}
		}
	}

	assertOrder(t, false, []string{"aaa", "bbb", "ccc"})
	assertOrder(t, true, []string{"ccc", "bbb", "aaa"})
}

// TestEntitySearch_SnapshotSearch_OrderBy_ValidField verifies that an async
// snapshot search with a valid orderBy is accepted and returns a snapshot ID.
func TestEntitySearch_SnapshotSearch_OrderBy_ValidField(t *testing.T) {
	svc, ctx := newTestEnv(t)
	importAndLockModel(t, svc, ctx, "person", "1", map[string]any{"surname": "Smith"})

	ce := makeCE(EntitySnapshotSearchRequest, map[string]any{
		"id":    "snap1",
		"model": map[string]any{"name": "person", "version": 1},
		"condition": map[string]any{
			"type": "group", "operator": "AND", "conditions": []any{},
		},
		"orderBy": []any{
			map[string]any{"path": "surname", "desc": true},
		},
	})
	resp, err := svc.EntitySearch(ctx, ce)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var typed events.EntitySnapshotSearchResponseJson
	validateResponse(t, resp, &typed)
	if !typed.Success {
		t.Fatalf("expected success=true; error: %v", typed.Error)
	}
	if typed.Status.SnapshotID == "" {
		t.Error("expected non-empty snapshotId")
	}
}

// TestEntitySearch_DirectSearch_OrderBy_ExceedsCap verifies that a direct
// search with more than 16 sort keys (the default cap) is rejected with
// CLIENT_ERROR / INVALID_FIELD_PATH via the gRPC envelope. The model is
// seeded with 17 scalar fields so all sort keys are otherwise valid — the
// only reason for rejection must be the cap.
func TestEntitySearch_DirectSearch_OrderBy_ExceedsCap(t *testing.T) {
	svc, ctx := newTestEnv(t)

	// Build a model with 17 scalar string fields (field0 … field16) so that
	// every sort key in the request is schema-valid. The cap (16) is the
	// only reason the request should be rejected.
	sampleData := make(map[string]any, 17)
	for i := 0; i < 17; i++ {
		sampleData[fmt.Sprintf("field%d", i)] = "value"
	}
	importAndLockModel(t, svc, ctx, "widget", "1", sampleData)

	// 17 sort keys — one beyond the default cap of 16.
	orderBy := make([]any, 17)
	for i := range orderBy {
		orderBy[i] = map[string]any{"path": fmt.Sprintf("field%d", i)}
	}

	ce := makeCE(EntitySearchRequest, map[string]any{
		"id":    "s-cap-1",
		"model": map[string]any{"name": "widget", "version": 1},
		"condition": map[string]any{
			"type": "group", "operator": "AND", "conditions": []any{},
		},
		"orderBy": orderBy,
	})
	stream := &mockEntityStream{ctx: ctx}
	if err := svc.EntitySearchCollection(ce, stream); err != nil {
		t.Fatalf("unexpected stream error: %v", err)
	}
	if len(stream.sent) == 0 {
		t.Fatal("expected at least one response")
	}
	var typed events.EntityResponseJson
	validateResponse(t, stream.sent[0], &typed)
	if typed.Success {
		t.Fatal("expected success=false for exceeding sort key cap")
	}
	if typed.Error == nil {
		t.Fatal("expected error block in response")
	}
	if typed.Error.Code != "CLIENT_ERROR" {
		t.Errorf("expected code=CLIENT_ERROR, got %q", typed.Error.Code)
	}
	if !strings.Contains(typed.Error.Message, "INVALID_FIELD_PATH") {
		t.Errorf("expected INVALID_FIELD_PATH in message, got %q", typed.Error.Message)
	}
}

// TestEntitySearch_SnapshotSearch_OrderBy_ExceedsCap verifies that an async
// snapshot search with more than 16 sort keys (the default cap) is rejected
// synchronously at submit, surfaces CLIENT_ERROR / INVALID_FIELD_PATH, and
// issues no snapshot ID. The model is seeded with 17 scalar fields so all
// sort keys are otherwise valid — the only reason for rejection must be the cap.
func TestEntitySearch_SnapshotSearch_OrderBy_ExceedsCap(t *testing.T) {
	svc, ctx := newTestEnv(t)

	// Build a model with 17 scalar string fields (field0 … field16) so that
	// every sort key in the request is schema-valid. The cap (16) is the
	// only reason the request should be rejected.
	sampleData := make(map[string]any, 17)
	for i := 0; i < 17; i++ {
		sampleData[fmt.Sprintf("field%d", i)] = "value"
	}
	importAndLockModel(t, svc, ctx, "gadget", "1", sampleData)

	// 17 sort keys — one beyond the default cap of 16.
	orderBy := make([]any, 17)
	for i := range orderBy {
		orderBy[i] = map[string]any{"path": fmt.Sprintf("field%d", i)}
	}

	ce := makeCE(EntitySnapshotSearchRequest, map[string]any{
		"id":    "snap-cap-1",
		"model": map[string]any{"name": "gadget", "version": 1},
		"condition": map[string]any{
			"type": "group", "operator": "AND", "conditions": []any{},
		},
		"orderBy": orderBy,
	})
	resp, err := svc.EntitySearch(ctx, ce)
	if err != nil {
		t.Fatalf("unexpected transport error (bad sort must envelope-error, not gRPC-error): %v", err)
	}
	var typed events.EntitySnapshotSearchResponseJson
	validateResponse(t, resp, &typed)
	if typed.Success {
		t.Fatal("expected success=false for exceeding sort key cap")
	}
	if typed.Error == nil {
		t.Fatal("expected error block in response")
	}
	if typed.Error.Code != "CLIENT_ERROR" {
		t.Errorf("expected code=CLIENT_ERROR, got %q", typed.Error.Code)
	}
	if !strings.Contains(typed.Error.Message, "INVALID_FIELD_PATH") {
		t.Errorf("expected INVALID_FIELD_PATH in message, got %q", typed.Error.Message)
	}
	// No snapshot ID must be issued when submit fails.
	if typed.Status.SnapshotID != nilUUID {
		t.Errorf("expected nilUUID for failed submit, got %q", typed.Status.SnapshotID)
	}
}

// TestEntitySearch_DirectSearch_UnknownModel_ModelNotFound verifies that
// EntitySearchRequest for an unregistered model returns a CLIENT_ERROR
// envelope response with MODEL_NOT_FOUND in the message, not an empty
// stream.
func TestEntitySearch_DirectSearch_UnknownModel_ModelNotFound(t *testing.T) {
	svc, ctx := newTestEnv(t)

	ce := makeCE(EntitySearchRequest, map[string]any{
		"id":    "search-unknown",
		"model": map[string]any{"name": "does-not-exist", "version": 1},
		"condition": map[string]any{
			"type": "group", "operator": "AND", "conditions": []any{},
		},
	})
	stream := &mockEntityStream{ctx: ctx}
	if err := svc.EntitySearchCollection(ce, stream); err != nil {
		t.Fatalf("unexpected stream-level error (errors should be envelope responses): %v", err)
	}
	if len(stream.sent) == 0 {
		t.Fatal("expected an error response on the stream, got empty stream")
	}
	var typed events.EntityResponseJson
	validateResponse(t, stream.sent[0], &typed)
	if typed.Success {
		t.Fatal("expected success=false for unknown model")
	}
	if typed.Error == nil {
		t.Fatal("expected error block in response")
	}
	if typed.Error.Code != "CLIENT_ERROR" {
		t.Errorf("expected code=CLIENT_ERROR, got %q", typed.Error.Code)
	}
	if !strings.Contains(typed.Error.Message, "MODEL_NOT_FOUND") {
		t.Errorf("expected MODEL_NOT_FOUND in message, got %q", typed.Error.Message)
	}
}

// TestEntitySearch_SnapshotSearch_UnknownModel_ModelNotFound verifies that
// EntitySnapshotSearchRequest for an unregistered model returns a CLIENT_ERROR
// envelope response with MODEL_NOT_FOUND in the message at submit time,
// and issues no snapshot ID.
func TestEntitySearch_SnapshotSearch_UnknownModel_ModelNotFound(t *testing.T) {
	svc, ctx := newTestEnv(t)

	ce := makeCE(EntitySnapshotSearchRequest, map[string]any{
		"id":    "snap-unknown",
		"model": map[string]any{"name": "does-not-exist", "version": 1},
		"condition": map[string]any{
			"type": "group", "operator": "AND", "conditions": []any{},
		},
	})
	resp, err := svc.EntitySearch(ctx, ce)
	if err != nil {
		t.Fatalf("unexpected transport error (errors should be envelope responses): %v", err)
	}
	var typed events.EntitySnapshotSearchResponseJson
	validateResponse(t, resp, &typed)
	if typed.Success {
		t.Fatal("expected success=false for unknown model")
	}
	if typed.Error == nil {
		t.Fatal("expected error block in response")
	}
	if typed.Error.Code != "CLIENT_ERROR" {
		t.Errorf("expected code=CLIENT_ERROR, got %q", typed.Error.Code)
	}
	if !strings.Contains(typed.Error.Message, "MODEL_NOT_FOUND") {
		t.Errorf("expected MODEL_NOT_FOUND in message, got %q", typed.Error.Message)
	}
	// No snapshot ID must be issued when submit fails.
	if typed.Status.SnapshotID != nilUUID {
		t.Errorf("expected nilUUID for failed submit, got %q", typed.Status.SnapshotID)
	}
}

// TestEntitySearch_DirectSearch_LimitExceedsMax verifies that a direct search
// with limit > 10000 (MaxPageSize) is rejected by the service layer and
// surfaces as CLIENT_ERROR in the gRPC envelope. This closes the HTTP/gRPC
// parity gap: the HTTP handler already rejects oversized limits; the service
// cap ensures gRPC inherits the same constraint.
func TestEntitySearch_DirectSearch_LimitExceedsMax(t *testing.T) {
	svc, ctx := newTestEnv(t)
	importAndLockModel(t, svc, ctx, "caplimit", "1", map[string]any{"val": "x"})

	overLimit := 10001
	ce := makeCE(EntitySearchRequest, map[string]any{
		"id":    "s-caplimit-1",
		"model": map[string]any{"name": "caplimit", "version": 1},
		"condition": map[string]any{
			"type": "group", "operator": "AND", "conditions": []any{},
		},
		"limit": overLimit,
	})
	stream := &mockEntityStream{ctx: ctx}
	if err := svc.EntitySearchCollection(ce, stream); err != nil {
		t.Fatalf("unexpected stream-level error (errors should be envelope responses): %v", err)
	}
	if len(stream.sent) == 0 {
		t.Fatal("expected an error response on the stream, got empty stream")
	}
	var typed events.EntityResponseJson
	validateResponse(t, stream.sent[0], &typed)
	if typed.Success {
		t.Fatal("expected success=false for limit exceeding max")
	}
	if typed.Error == nil {
		t.Fatal("expected error block in response")
	}
	if typed.Error.Code != "CLIENT_ERROR" {
		t.Errorf("expected code=CLIENT_ERROR, got %q", typed.Error.Code)
	}
	if !strings.Contains(typed.Error.Message, "BAD_REQUEST") {
		t.Errorf("expected BAD_REQUEST in message, got %q", typed.Error.Message)
	}
}

// TestEntitySearch_SnapshotSearch_OrderBy_InvalidField verifies that an async
// snapshot search with an unknown sort path is rejected synchronously at submit,
// surfaces CLIENT_ERROR / INVALID_FIELD_PATH, and issues no snapshot ID.
func TestEntitySearch_SnapshotSearch_OrderBy_InvalidField(t *testing.T) {
	svc, ctx := newTestEnv(t)
	importAndLockModel(t, svc, ctx, "person", "1", map[string]any{"surname": "Smith"})

	ce := makeCE(EntitySnapshotSearchRequest, map[string]any{
		"id":    "snap2",
		"model": map[string]any{"name": "person", "version": 1},
		"condition": map[string]any{
			"type": "group", "operator": "AND", "conditions": []any{},
		},
		"orderBy": []any{
			map[string]any{"path": "nope"},
		},
	})
	resp, err := svc.EntitySearch(ctx, ce)
	if err != nil {
		t.Fatalf("unexpected transport error (bad sort must envelope-error, not gRPC-error): %v", err)
	}
	var typed events.EntitySnapshotSearchResponseJson
	validateResponse(t, resp, &typed)
	if typed.Success {
		t.Fatal("expected success=false for unknown sort field")
	}
	if typed.Error == nil {
		t.Fatal("expected error block in response")
	}
	if typed.Error.Code != "CLIENT_ERROR" {
		t.Errorf("expected code=CLIENT_ERROR, got %q", typed.Error.Code)
	}
	if !strings.Contains(typed.Error.Message, "INVALID_FIELD_PATH") {
		t.Errorf("expected INVALID_FIELD_PATH in message, got %q", typed.Error.Message)
	}
	// No snapshot ID must be issued when submit fails.
	if typed.Status.SnapshotID != nilUUID {
		t.Errorf("expected nilUUID for failed submit, got %q", typed.Status.SnapshotID)
	}
}

// --- Direct-search omitted-limit default ---

// grpcTenantCtx builds a context with a UserContext, mirroring newTestEnv's
// shape, for tests that construct a CloudEventsServiceImpl directly over
// capture stubs rather than via newTestEnv.
func grpcTenantCtx() context.Context {
	uc := &spi.UserContext{
		UserID:   "test-user",
		UserName: "Test User",
		Tenant:   spi.Tenant{ID: "test-tenant", Name: "Test Tenant"},
		Roles:    []string{"ADMIN"},
	}
	return spi.WithUserContext(context.Background(), uc)
}

// saveMinimalModelGRPC registers a model descriptor so EnsureModelRegistered
// passes AND the conditions these tests send have declared paths to resolve
// against. A descriptor with no schema is not a lighter version of a real
// model — it is a model declaring no fields, which a search now rejects rather
// than answering unvalidated.
func saveMinimalModelGRPC(t *testing.T, ctx context.Context, factory *memory.StoreFactory, ref spi.ModelRef, fields ...string) {
	t.Helper()
	ms, err := factory.ModelStore(ctx)
	if err != nil {
		t.Fatalf("ModelStore: %v", err)
	}
	if len(fields) == 0 {
		fields = []string{"name"}
	}
	node := schema.NewObjectNode()
	for _, f := range fields {
		node.SetChild(f, schema.NewLeafNode(schema.String))
	}
	raw, err := schema.Marshal(node)
	if err != nil {
		t.Fatalf("schema.Marshal: %v", err)
	}
	if err := ms.Save(ctx, &spi.ModelDescriptor{Ref: ref, State: spi.ModelLocked, Schema: raw}); err != nil {
		t.Fatalf("Save model: %v", err)
	}
}

// searcherEntityStoreG wraps an EntityStore and overrides Search,
// capturing the spi.SearchOptions passed to Search. Mirrors
// internal/domain/search's searcherEntityStore test helper.
type searcherEntityStoreG struct {
	spi.EntityStore
	searchFn     func(ctx context.Context, filter spi.Filter, opts spi.SearchOptions) ([]*spi.Entity, error)
	capturedOpts spi.SearchOptions
}

func (s *searcherEntityStoreG) Search(ctx context.Context, filter spi.Filter, opts spi.SearchOptions) ([]*spi.Entity, error) {
	s.capturedOpts = opts
	return s.searchFn(ctx, filter, opts)
}

// searcherFactoryG wraps a StoreFactory and returns a Searcher-implementing
// EntityStore.
type searcherFactoryG struct {
	spi.StoreFactory
	entityStore *searcherEntityStoreG
}

func (f *searcherFactoryG) EntityStore(ctx context.Context) (spi.EntityStore, error) {
	return f.entityStore, nil
}

func TestDirectSearch_OmittedLimitDefaultsTo1000(t *testing.T) {
	base := memory.NewStoreFactory()
	defer base.Close()
	ctx := grpcTenantCtx()
	ref := spi.ModelRef{EntityName: "capdef", ModelVersion: "1"}
	saveMinimalModelGRPC(t, ctx, base, ref)

	realStore, _ := base.EntityStore(ctx)
	ses := &searcherEntityStoreG{EntityStore: realStore,
		searchFn: func(_ context.Context, _ spi.Filter, _ spi.SearchOptions) ([]*spi.Entity, error) { return nil, nil }}
	factory := &searcherFactoryG{StoreFactory: base, entityStore: ses}
	searchStore, _ := base.AsyncSearchStore(context.Background())
	svc := &CloudEventsServiceImpl{searchService: search.NewSearchService(cachedFactory(factory), common.NewDefaultUUIDGenerator(), searchStore, newTestConsistency(t, factory), platformclock.Real())}

	ce := makeCE(EntitySearchRequest, map[string]any{
		"id":        "s-capdef-1",
		"model":     map[string]any{"name": "capdef", "version": 1},
		"condition": map[string]any{"type": "simple", "jsonPath": "$.name", "operatorType": "EQUALS", "value": "Alice"},
		// no "limit"
	})
	stream := &mockEntityStream{ctx: ctx}
	if err := svc.EntitySearchCollection(ce, stream); err != nil {
		t.Fatalf("stream error: %v", err)
	}
	if ses.capturedOpts.Limit != 1000 {
		t.Errorf("gRPC omitted limit → spiLimit %d, want 1000", ses.capturedOpts.Limit)
	}
}

func TestDirectSearch_ResultLimitSentinel_ClientError(t *testing.T) {
	base := memory.NewStoreFactory()
	ctx := grpcTenantCtx()
	ref := spi.ModelRef{EntityName: "caperr", ModelVersion: "1"}
	saveMinimalModelGRPC(t, ctx, base, ref)
	realStore, _ := base.EntityStore(ctx)
	ses := &searcherEntityStoreG{EntityStore: realStore,
		searchFn: func(_ context.Context, _ spi.Filter, _ spi.SearchOptions) ([]*spi.Entity, error) {
			return nil, spi.ErrSearchResultLimitExceeded
		}}
	searchStore, _ := base.AsyncSearchStore(context.Background())
	svc := &CloudEventsServiceImpl{searchService: search.NewSearchService(cachedFactory(&searcherFactoryG{StoreFactory: base, entityStore: ses}), common.NewDefaultUUIDGenerator(), searchStore, newTestConsistency(t, &searcherFactoryG{StoreFactory: base, entityStore: ses}), platformclock.Real())}

	ce := makeCE(EntitySearchRequest, map[string]any{
		"id":        "s-caperr-1",
		"model":     map[string]any{"name": "caperr", "version": 1},
		"condition": map[string]any{"type": "simple", "jsonPath": "$.name", "operatorType": "EQUALS", "value": "Alice"},
		"limit":     10,
	})
	stream := &mockEntityStream{ctx: ctx}
	if err := svc.EntitySearchCollection(ce, stream); err != nil {
		t.Fatalf("stream error: %v", err)
	}
	var typed events.EntityResponseJson
	validateResponse(t, stream.sent[0], &typed)
	if typed.Success {
		t.Fatal("want success=false")
	}
	if typed.Error.Code != "CLIENT_ERROR" || !strings.Contains(typed.Error.Message, common.ErrCodeSearchResultLimit) {
		t.Errorf("got code=%q msg=%q, want CLIENT_ERROR / contains %s", typed.Error.Code, typed.Error.Message, common.ErrCodeSearchResultLimit)
	}
}

// --- Direct-search non-positive limit ---

// directSearchOpt mutates the raw EntitySearchRequest field map built by
// directSearch before it is sent, letting individual tests override the
// default request (e.g. to set a specific limit).
type directSearchOpt func(fields map[string]any)

// withLimit sets the request's "limit" field to n.
func withLimit(n int) directSearchOpt {
	return func(fields map[string]any) { fields["limit"] = n }
}

// directSearch issues an EntitySearchRequest against a fresh in-memory
// model/store (a Searcher stub that, if reached, returns a single matching
// entity — so a request that's accepted produces a real envelope on the
// stream, not a silently-empty one) and returns the decoded
// EntityResponseJson from the stream. Mirrors the setup shared by
// TestDirectSearch_OmittedLimitDefaultsTo1000 and
// TestDirectSearch_ResultLimitSentinel_ClientError above.
func directSearch(t *testing.T, opts ...directSearchOpt) *events.EntityResponseJson {
	t.Helper()
	base := memory.NewStoreFactory()
	defer base.Close()
	ctx := grpcTenantCtx()
	ref := spi.ModelRef{EntityName: "capnonpos", ModelVersion: "1"}
	saveMinimalModelGRPC(t, ctx, base, ref)
	realStore, _ := base.EntityStore(ctx)
	ses := &searcherEntityStoreG{EntityStore: realStore,
		searchFn: func(_ context.Context, _ spi.Filter, _ spi.SearchOptions) ([]*spi.Entity, error) {
			now := time.Now()
			return []*spi.Entity{{
				Meta: spi.EntityMeta{
					ID:               "alice-1",
					ModelRef:         ref,
					State:            "NEW",
					CreationDate:     now,
					LastModifiedDate: now,
				},
				Data: []byte(`{"name":"Alice"}`),
			}}, nil
		}}
	factory := &searcherFactoryG{StoreFactory: base, entityStore: ses}
	searchStore, _ := base.AsyncSearchStore(context.Background())
	svc := &CloudEventsServiceImpl{searchService: search.NewSearchService(cachedFactory(factory), common.NewDefaultUUIDGenerator(), searchStore, newTestConsistency(t, factory), platformclock.Real())}

	fields := map[string]any{
		"id":        "s-capnonpos-1",
		"model":     map[string]any{"name": "capnonpos", "version": 1},
		"condition": map[string]any{"type": "simple", "jsonPath": "$.name", "operatorType": "EQUALS", "value": "Alice"},
	}
	for _, o := range opts {
		o(fields)
	}

	ce := makeCE(EntitySearchRequest, fields)
	stream := &mockEntityStream{ctx: ctx}
	if err := svc.EntitySearchCollection(ce, stream); err != nil {
		t.Fatalf("stream error: %v", err)
	}
	if len(stream.sent) == 0 {
		t.Fatal("expected a response on the stream, got none")
	}
	var typed events.EntityResponseJson
	validateResponse(t, stream.sent[0], &typed)
	return &typed
}

// gRPC validated neither bound on limit, so limit:-1 reached the SPI as
// Limit 0 — an unbounded search. HTTP has always rejected negatives; gRPC
// must too, or the compute-node transport is a cap bypass.
func TestDirectSearch_NonPositiveLimit_ClientError(t *testing.T) {
	for _, limit := range []int{0, -1} {
		resp := directSearch(t, withLimit(limit))
		if resp.Success {
			t.Fatalf("limit=%d: got Success=true, want a client error", limit)
		}
		if resp.Error.Code != "CLIENT_ERROR" {
			t.Fatalf("limit=%d: got Error.Code %q, want CLIENT_ERROR", limit, resp.Error.Code)
		}
	}
}

// limit=1 is the smallest legal value and must succeed, not be rejected —
// pins the accepted side of the boundary TestDirectSearch_NonPositiveLimit_ClientError
// exercises from the other side. Without this, a future limit<1 -> limit<=1
// typo would silently reject every single-result gRPC search while every
// existing test (including Task 10's e2e at-limit case, which uses limit=2)
// stayed green.
func TestDirectSearch_LimitOneAccepted(t *testing.T) {
	resp := directSearch(t, withLimit(1))
	if !resp.Success {
		t.Fatalf("limit=1: got Success=false (Error=%+v), want a successful search", resp.Error)
	}
}

// --- Async envelope tests (task E7): queue-full and cancel through the real
// wired pool + executor, not just the classifier unit test
// (search_queue_full_test.go pinned buildErrorFields before SubmitAsync's
// execution was routed through the pool; this exercises the real path). ---

// occupySoleWorker submits a blocking dummy job directly to pool and waits
// for it to start running, so the pool's one worker is busy and its queue
// (given capacity 0) is immediately full for the next real Submit. Returns a
// release func the caller must call (directly or via defer) to let the
// worker go and the pool Drain cleanly.
//
// The very first Submit against a freshly constructed pool races the
// spawned worker goroutine reaching its channel receive — Submit's
// non-blocking contract means a logically-free worker not yet "parked" can
// spuriously see ErrQueueFull for a few microseconds, mirroring
// internal/domain/search/pool_test.go's mustSubmitEventually. Retry past
// that narrow startup window rather than failing on it.
func occupySoleWorker(t *testing.T, pool *search.WorkerPool) (release func()) {
	t.Helper()
	started := make(chan struct{})
	releaseCh := make(chan struct{})
	job := func() {
		close(started)
		<-releaseCh
	}
	deadline := time.Now().Add(time.Second)
	for {
		err := pool.Submit(job)
		if err == nil {
			break
		}
		if !errors.Is(err, search.ErrQueueFull) || time.Now().After(deadline) {
			t.Fatalf("occupy sole worker: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	<-started
	return func() { close(releaseCh) }
}

// TestEntitySearch_SnapshotSearch_QueueFull_Envelope pins the real gRPC
// door's queue-full behavior end-to-end: with the async pool's sole worker
// occupied and its queue at capacity (0), a snapshot submit gets a
// CLIENT_ERROR envelope carrying SEARCH_QUEUE_FULL — not the unclassified
// SERVER_ERROR buildErrorFields' raw-error branch would otherwise produce.
func TestEntitySearch_SnapshotSearch_QueueFull_Envelope(t *testing.T) {
	svc, ctx := newTestEnv(t)
	importAndLockModel(t, svc, ctx, "person", "1", map[string]any{"surname": "Smith"})

	pool := search.NewWorkerPool(1, 0)
	svc.searchService.WithAsyncPool(pool)
	release := occupySoleWorker(t, pool)
	defer func() {
		release()
		drainCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		pool.Drain(drainCtx)
	}()

	ce := makeCE(EntitySnapshotSearchRequest, map[string]any{
		"id":    "snap-queuefull-1",
		"model": map[string]any{"name": "person", "version": 1},
		"condition": map[string]any{
			"type": "group", "operator": "AND", "conditions": []any{},
		},
	})
	resp, err := svc.EntitySearch(ctx, ce)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var typed events.EntitySnapshotSearchResponseJson
	validateResponse(t, resp, &typed)
	if typed.Success {
		t.Fatal("expected success=false when the async queue is full")
	}
	if typed.Error == nil {
		t.Fatal("expected error block in response")
	}
	if typed.Error.Code != "CLIENT_ERROR" {
		t.Errorf("code = %q, want CLIENT_ERROR", typed.Error.Code)
	}
	if !strings.Contains(typed.Error.Message, common.ErrCodeSearchQueueFull) {
		t.Errorf("message = %q, want it to contain %s", typed.Error.Message, common.ErrCodeSearchQueueFull)
	}
}

// TestEntitySearch_SnapshotCancel_Envelope pins the cancel envelope's happy
// path against a genuinely RUNNING (still-queued, not yet executed) job: the
// sole worker is occupied so the submitted job cannot execute and settle
// before cancel arrives, closing the race a fast in-memory backend would
// otherwise create. Success:true and Status.Status:CANCELLED.
func TestEntitySearch_SnapshotCancel_Envelope(t *testing.T) {
	svc, ctx := newTestEnv(t)
	importAndLockModel(t, svc, ctx, "person", "1", map[string]any{"surname": "Smith"})

	pool := search.NewWorkerPool(1, 1)
	svc.searchService.WithAsyncPool(pool)
	release := occupySoleWorker(t, pool)
	defer func() {
		release()
		drainCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		pool.Drain(drainCtx)
	}()

	submitCE := makeCE(EntitySnapshotSearchRequest, map[string]any{
		"id":    "snap-cancel-1",
		"model": map[string]any{"name": "person", "version": 1},
		"condition": map[string]any{
			"type": "group", "operator": "AND", "conditions": []any{},
		},
	})
	submitResp, err := svc.EntitySearch(ctx, submitCE)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	var submitTyped events.EntitySnapshotSearchResponseJson
	validateResponse(t, submitResp, &submitTyped)
	if !submitTyped.Success {
		t.Fatalf("submit expected success=true, got error=%+v", submitTyped.Error)
	}
	snapshotID := submitTyped.Status.SnapshotID
	if snapshotID == "" {
		t.Fatal("expected non-empty snapshotId")
	}

	cancelCE := makeCE(SnapshotCancelRequest, map[string]any{
		"id":         "cancel-req-1",
		"snapshotId": snapshotID,
	})
	cancelResp, err := svc.EntitySearch(ctx, cancelCE)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	var cancelTyped events.EntitySnapshotSearchResponseJson
	validateResponse(t, cancelResp, &cancelTyped)
	if !cancelTyped.Success {
		t.Fatalf("expected success=true on cancel, got error=%+v", cancelTyped.Error)
	}
	if cancelTyped.Status.Status != events.SearchSnapshotStatusJsonStatusCANCELLED {
		t.Errorf("status = %v, want CANCELLED", cancelTyped.Status.Status)
	}
}

// brokenSchemaModelStoreG answers Get with a descriptor whose schema blob does
// not parse: model existence still resolves, every schema-derived view fails.
type brokenSchemaModelStoreG struct{ ref spi.ModelRef }

func (s *brokenSchemaModelStoreG) Get(context.Context, spi.ModelRef) (*spi.ModelDescriptor, error) {
	return &spi.ModelDescriptor{Ref: s.ref, State: spi.ModelLocked, Schema: []byte(`{"x": not json`)}, nil
}
func (s *brokenSchemaModelStoreG) Save(context.Context, *spi.ModelDescriptor) error { return nil }
func (s *brokenSchemaModelStoreG) GetAll(context.Context) ([]spi.ModelRef, error)   { return nil, nil }
func (s *brokenSchemaModelStoreG) Delete(context.Context, spi.ModelRef) error       { return nil }
func (s *brokenSchemaModelStoreG) Lock(context.Context, spi.ModelRef) error         { return nil }
func (s *brokenSchemaModelStoreG) Unlock(context.Context, spi.ModelRef) error       { return nil }
func (s *brokenSchemaModelStoreG) IsLocked(context.Context, spi.ModelRef) (bool, error) {
	return true, nil
}
func (s *brokenSchemaModelStoreG) SetChangeLevel(context.Context, spi.ModelRef, spi.ChangeLevel) error {
	return nil
}
func (s *brokenSchemaModelStoreG) ExtendSchema(context.Context, spi.ModelRef, spi.SchemaDelta) error {
	return nil
}

var _ spi.ModelStore = (*brokenSchemaModelStoreG)(nil)

// brokenModelFactoryG serves the broken model store while delegating everything
// else to the embedded factory.
type brokenModelFactoryG struct {
	spi.StoreFactory
	ms spi.ModelStore
}

func (f *brokenModelFactoryG) ModelStore(context.Context) (spi.ModelStore, error) { return f.ms, nil }

// TestDirectSearch_SchemaLoadFails_ServerErrorEnvelope covers the gRPC half of
// the fail-closed rule. HTTP and gRPC are separate entry points
// (.claude/rules/test-coverage.md), and the failure mode this guards against is
// gRPC-specific: an empty stream reads to a client as "no matches", which is
// exactly the wrong-but-available answer the fix exists to prevent.
func TestDirectSearch_SchemaLoadFails_ServerErrorEnvelope(t *testing.T) {
	base := memory.NewStoreFactory()
	defer base.Close()
	ctx := grpcTenantCtx()
	ref := spi.ModelRef{EntityName: "brokenschema", ModelVersion: "1"}

	factory := &brokenModelFactoryG{StoreFactory: base, ms: &brokenSchemaModelStoreG{ref: ref}}
	searchStore, _ := base.AsyncSearchStore(context.Background())
	svc := &CloudEventsServiceImpl{searchService: search.NewSearchService(cachedFactory(factory), common.NewDefaultUUIDGenerator(), searchStore, newTestConsistency(t, factory), platformclock.Real())}

	ce := makeCE(EntitySearchRequest, map[string]any{
		"id":        "s-brokenschema-1",
		"model":     map[string]any{"name": "brokenschema", "version": 1},
		"condition": map[string]any{"type": "simple", "jsonPath": "$.name", "operatorType": "EQUALS", "value": "Alice"},
	})
	stream := &mockEntityStream{ctx: ctx}
	if err := svc.EntitySearchCollection(ce, stream); err != nil {
		t.Fatalf("stream error: %v", err)
	}
	if len(stream.sent) == 0 {
		t.Fatal("no envelope sent; a schema-load failure must be reported, never an empty stream")
	}
	var typed events.EntityResponseJson
	validateResponse(t, stream.sent[len(stream.sent)-1], &typed)
	if typed.Success {
		t.Fatalf("got Success=true for an unloadable schema; want a refusal")
	}
	if typed.Error == nil || typed.Error.Code != "SERVER_ERROR" {
		t.Fatalf("Error = %+v, want Code=SERVER_ERROR", typed.Error)
	}
}

// Cancelling a snapshot that has already finished is refused, as the HTTP
// door refuses it (400 SEARCH_JOB_ALREADY_TERMINAL): success false, the same
// error, and the status the snapshot ended with.
func TestEntitySearch_SnapshotCancel_AlreadyTerminal(t *testing.T) {
	svc, ctx := newTestEnv(t)
	importAndLockModel(t, svc, ctx, "person", "1", map[string]any{"surname": "Smith"})

	submitCE := makeCE(EntitySnapshotSearchRequest, map[string]any{
		"id":    "snap-done-1",
		"model": map[string]any{"name": "person", "version": 1},
		"condition": map[string]any{
			"type": "group", "operator": "AND", "conditions": []any{},
		},
	})
	submitResp, err := svc.EntitySearch(ctx, submitCE)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	var submitTyped events.EntitySnapshotSearchResponseJson
	validateResponse(t, submitResp, &submitTyped)
	snapshotID := submitTyped.Status.SnapshotID
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, err := svc.searchService.GetAsyncStatus(ctx, snapshotID)
		if err != nil {
			t.Fatalf("GetAsyncStatus: %v", err)
		}
		if st.Status == "SUCCESSFUL" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("snapshot status = %s, want SUCCESSFUL", st.Status)
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancelResp, err := svc.EntitySearch(ctx, makeCE(SnapshotCancelRequest, map[string]any{
		"id":         "cancel-done-1",
		"snapshotId": snapshotID,
	}))
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	var typed events.EntitySnapshotSearchResponseJson
	validateResponse(t, cancelResp, &typed)
	if typed.Success {
		t.Fatal("success = true for a cancel of a finished snapshot, want false")
	}
	if typed.Error == nil || typed.Error.Code != "CLIENT_ERROR" || !strings.HasPrefix(typed.Error.Message, "SEARCH_JOB_ALREADY_TERMINAL: ") {
		t.Fatalf("error = %+v, want CLIENT_ERROR with a SEARCH_JOB_ALREADY_TERMINAL message", typed.Error)
	}
	if typed.Status.Status != events.SearchSnapshotStatusJsonStatusSUCCESSFUL || typed.Status.SnapshotID != snapshotID {
		t.Errorf("status = %+v, want the snapshot's own SUCCESSFUL status", typed.Status)
	}
	if typed.Status.ExpirationDate == nil {
		t.Error("status.expirationDate absent from the refused cancel's own status")
	}
}

// The gRPC snapshot status carries expirationDate, the job's finish time plus
// the snapshot TTL (the service's default here), as the HTTP status does.
func TestEntitySearch_SnapshotGetStatus_ExpirationDate(t *testing.T) {
	svc, ctx := newTestEnv(t)
	importAndLockModel(t, svc, ctx, "person", "1", map[string]any{"surname": "Smith"})

	submitResp, err := svc.EntitySearch(ctx, makeCE(EntitySnapshotSearchRequest, map[string]any{
		"id":    "snap-exp-1",
		"model": map[string]any{"name": "person", "version": 1},
		"condition": map[string]any{
			"type": "group", "operator": "AND", "conditions": []any{},
		},
	}))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	var submitTyped events.EntitySnapshotSearchResponseJson
	validateResponse(t, submitResp, &submitTyped)
	snapshotID := submitTyped.Status.SnapshotID
	deadline := time.Now().Add(5 * time.Second) // realtime: test poll deadline
	var finish time.Time
	for {
		st, err := svc.searchService.GetAsyncStatus(ctx, snapshotID)
		if err != nil {
			t.Fatalf("GetAsyncStatus: %v", err)
		}
		if st.Status == "SUCCESSFUL" {
			finish = *st.FinishTime
			break
		}
		if time.Now().After(deadline) { // realtime: test poll deadline
			t.Fatalf("snapshot status = %s, want SUCCESSFUL", st.Status)
		}
		time.Sleep(10 * time.Millisecond)
	}

	statusResp, err := svc.EntitySearch(ctx, makeCE(SnapshotGetStatusRequest, map[string]any{
		"id":         "status-exp-1",
		"snapshotId": snapshotID,
	}))
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	var typed events.EntitySnapshotSearchResponseJson
	validateResponse(t, statusResp, &typed)
	if !typed.Success {
		t.Fatalf("status answer failed: %+v", typed.Error)
	}
	if typed.Status.ExpirationDate == nil {
		t.Fatal("status.expirationDate absent")
	}
	if want := finish.Add(time.Hour); !typed.Status.ExpirationDate.Equal(want) {
		t.Fatalf("status.expirationDate = %s; want finish + 1h = %s", typed.Status.ExpirationDate, want)
	}
}

// A condition reaches gRPC as JSON inside a CloudEvent. Its numbers reach the
// kernel as the client wrote them, as json.Number: an integer beyond 2^53 and
// the spelling 42.0 are not rounded or respelled through a float64 on the way.

// exactNumber is beyond 2^53 and beyond int64. Its float64 neighbour,
// 1.2345678901234568e22, is also the float64 of nextNumber, so a float round
// trip would match both stored entities, or neither.
const (
	exactNumber = "12345678901234567890123"
	nextNumber  = "12345678901234567890124"
)

// seedExactNumbers imports and locks a model whose n is a big integer, and
// stores one entity per value of n.
func seedExactNumbers(t *testing.T, svc *CloudEventsServiceImpl, ctx context.Context, model string) {
	t.Helper()
	importAndLockModel(t, svc, ctx, model, "1", map[string]any{"name": "x", "n": json.Number(exactNumber)})
	for i, n := range []string{exactNumber, nextNumber} {
		resp, err := svc.EntityManage(ctx, makeCE(EntityCreateRequest, map[string]any{
			"id": fmt.Sprintf("c-exact-%d", i), "dataFormat": "JSON",
			"payload": map[string]any{
				"model": map[string]any{"name": model, "version": 1},
				"data":  map[string]any{"name": "x", "n": json.Number(n)},
			},
		}))
		if err != nil {
			t.Fatalf("create n=%s: %v", n, err)
		}
		var typed events.EntityTransactionResponseJson
		validateResponse(t, resp, &typed)
		if !typed.Success {
			t.Fatalf("create n=%s: %v", n, typed.Error)
		}
	}
}

// exactNumberCondition is n EQUALS exactNumber, with the operand a JSON number.
func exactNumberCondition() map[string]any {
	return map[string]any{"type": "simple", "jsonPath": "$.n", "operatorType": "EQUALS", "value": json.Number(exactNumber)}
}

// storedNs returns the n of every entity the responses carry, as written.
func storedNs(t *testing.T, sent []*cepb.CloudEvent) []string {
	t.Helper()
	var ns []string
	for i, ce := range sent {
		var typed events.EntityResponseJson
		validateResponse(t, ce, &typed)
		if !typed.Success {
			t.Fatalf("result %d: success=false; error: %v", i, typed.Error)
		}
		data, ok := typed.Payload.Data.(map[string]any)
		if !ok {
			t.Fatalf("result %d: Payload.Data is %T, want an object", i, typed.Payload.Data)
		}
		ns = append(ns, fmt.Sprint(data["n"]))
	}
	return ns
}

func TestEntitySearch_DirectSearch_ExactNumberOperand(t *testing.T) {
	svc, ctx := newTestEnv(t)
	seedExactNumbers(t, svc, ctx, "exact-direct")

	stream := &mockEntityStream{ctx: ctx}
	if err := svc.EntitySearchCollection(makeCE(EntitySearchRequest, map[string]any{
		"id":        "s-exact",
		"model":     map[string]any{"name": "exact-direct", "version": 1},
		"condition": exactNumberCondition(),
	}), stream); err != nil {
		t.Fatalf("unexpected transport error: %v", err)
	}
	if got := storedNs(t, stream.sent); len(got) != 1 || got[0] != exactNumber {
		t.Fatalf("matched n = %v, want exactly [%s]", got, exactNumber)
	}
}

func TestEntitySearch_SnapshotSearch_ExactNumberOperand(t *testing.T) {
	svc, ctx := newTestEnv(t)
	seedExactNumbers(t, svc, ctx, "exact-snapshot")

	resp, err := svc.EntitySearch(ctx, makeCE(EntitySnapshotSearchRequest, map[string]any{
		"id":        "snap-exact",
		"model":     map[string]any{"name": "exact-snapshot", "version": 1},
		"condition": exactNumberCondition(),
	}))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	var submitted events.EntitySnapshotSearchResponseJson
	validateResponse(t, resp, &submitted)
	if !submitted.Success {
		t.Fatalf("submit: success=false; error: %v", submitted.Error)
	}
	snapshotID := submitted.Status.SnapshotID

	deadline := time.Now().Add(10 * time.Second)
	for {
		statusResp, err := svc.EntitySearch(ctx, makeCE(SnapshotGetStatusRequest, map[string]any{
			"id": "snap-exact", "snapshotId": snapshotID,
		}))
		if err != nil {
			t.Fatalf("status: %v", err)
		}
		var st events.EntitySnapshotSearchResponseJson
		validateResponse(t, statusResp, &st)
		if !st.Success {
			t.Fatalf("status: success=false; error: %v", st.Error)
		}
		if s := string(st.Status.Status); s == "SUCCESSFUL" {
			break
		} else if s != "RUNNING" {
			t.Fatalf("snapshot settled %s, want SUCCESSFUL", s)
		}
		if time.Now().After(deadline) {
			t.Fatal("snapshot did not settle")
		}
		time.Sleep(5 * time.Millisecond)
	}

	stream := &mockEntityStream{ctx: ctx}
	if err := svc.EntitySearchCollection(makeCE(SnapshotGetRequest, map[string]any{
		"id": "snap-exact", "snapshotId": snapshotID, "pageNumber": 0, "pageSize": 100,
	}), stream); err != nil {
		t.Fatalf("results: unexpected transport error: %v", err)
	}
	if got := storedNs(t, stream.sent); len(got) != 1 || got[0] != exactNumber {
		t.Fatalf("matched n = %v, want exactly [%s]", got, exactNumber)
	}
}

// A number operand on a text field is refused on both search doors, and the
// refusal echoes the operand as the client wrote it.
func TestEntitySearch_NumberOperandOnTextField_ConditionTypeMismatch(t *testing.T) {
	for _, literal := range []string{exactNumber, "42.0"} {
		cond := map[string]any{"type": "simple", "jsonPath": "$.name", "operatorType": "EQUALS", "value": json.Number(literal)}
		assertRefusal := func(t *testing.T, code, message string) {
			t.Helper()
			if code != "CLIENT_ERROR" {
				t.Errorf("envelope code %s, want CLIENT_ERROR", code)
			}
			if !strings.HasPrefix(message, common.ErrCodeConditionTypeMismatch+":") {
				t.Errorf("message %q, want the %s refusal", message, common.ErrCodeConditionTypeMismatch)
			}
			if !strings.Contains(message, "operand "+literal+" ") {
				t.Errorf("message %q does not echo the operand %s as written", message, literal)
			}
		}

		t.Run("direct/"+literal, func(t *testing.T) {
			svc, ctx := newTestEnv(t)
			seedExactNumbers(t, svc, ctx, "refuse-direct")
			stream := &mockEntityStream{ctx: ctx}
			if err := svc.EntitySearchCollection(makeCE(EntitySearchRequest, map[string]any{
				"id":        "s-refuse",
				"model":     map[string]any{"name": "refuse-direct", "version": 1},
				"condition": cond,
			}), stream); err != nil {
				t.Fatalf("unexpected transport error: %v", err)
			}
			if len(stream.sent) != 1 {
				t.Fatalf("%d responses, want exactly 1 error envelope", len(stream.sent))
			}
			var typed events.EntityResponseJson
			validateResponse(t, stream.sent[0], &typed)
			if typed.Success || typed.Error == nil {
				t.Fatalf("success=%v error=%v, want the refusal", typed.Success, typed.Error)
			}
			assertRefusal(t, typed.Error.Code, typed.Error.Message)
		})

		t.Run("snapshot/"+literal, func(t *testing.T) {
			svc, ctx := newTestEnv(t)
			seedExactNumbers(t, svc, ctx, "refuse-snapshot")
			resp, err := svc.EntitySearch(ctx, makeCE(EntitySnapshotSearchRequest, map[string]any{
				"id":        "snap-refuse",
				"model":     map[string]any{"name": "refuse-snapshot", "version": 1},
				"condition": cond,
			}))
			if err != nil {
				t.Fatalf("unexpected transport error: %v", err)
			}
			var typed events.EntitySnapshotSearchResponseJson
			validateResponse(t, resp, &typed)
			if typed.Success || typed.Error == nil {
				t.Fatalf("success=%v error=%v, want the refusal", typed.Success, typed.Error)
			}
			assertRefusal(t, typed.Error.Code, typed.Error.Message)
			if typed.Status.SnapshotID != nilUUID {
				t.Errorf("a snapshot job was created: %s", typed.Status.SnapshotID)
			}
		})
	}
}
