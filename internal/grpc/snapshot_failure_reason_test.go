package grpc

import (
	"context"
	"strings"
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
	events "github.com/cyoda/cyoda-go/api/grpc/events"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/domain/search"
	"github.com/cyoda/cyoda-go/internal/platformclock"
	"github.com/cyoda/cyoda-go/plugins/memory"
)

// TestRPC_SnapshotGetStatus_FailureReason pins the gRPC half of the async
// status's failure reason: a SnapshotGetStatusRequest for a FAILED job answers
// a success envelope whose status carries the reason the job recorded, and one
// for a SUCCESSFUL job carries none.
func TestRPC_SnapshotGetStatus_FailureReason(t *testing.T) {
	factory := memory.NewStoreFactory()
	defer factory.Close()
	store, _ := factory.AsyncSearchStore(context.Background())
	svc := &CloudEventsServiceImpl{searchService: search.NewSearchService(cachedFactory(factory), common.NewDefaultUUIDGenerator(), store, newTestConsistency(t, factory), platformclock.Real())}
	ctx := grpcTenantCtx()

	const reason = "SEARCH_RESULT_LIMIT: matched result count exceeds the configured limit"
	const failedID = "aaaaaaaa-0000-0000-0000-000000000001"
	const okID = "aaaaaaaa-0000-0000-0000-000000000002"
	for id, terminal := range map[string]struct{ status, msg string }{
		failedID: {"FAILED", reason},
		okID:     {"SUCCESSFUL", ""},
	} {
		if err := store.CreateJob(ctx, &spi.SearchJob{
			ID: id, TenantID: "test-tenant", Status: "RUNNING",
			ModelRef:   spi.ModelRef{EntityName: "person", ModelVersion: "1"},
			CreateTime: time.Now(),
		}); err != nil {
			t.Fatalf("CreateJob: %v", err)
		}
		if err := store.UpdateJobStatus(ctx, id, 1, terminal.status, 0, terminal.msg, time.Now(), 1); err != nil {
			t.Fatalf("UpdateJobStatus: %v", err)
		}
	}

	status := func(t *testing.T, id string) events.SearchSnapshotStatusJson {
		t.Helper()
		resp, err := svc.EntitySearch(ctx, makeCE(SnapshotGetStatusRequest, map[string]any{
			"id": "status-" + id, "snapshotId": id,
		}))
		if err != nil {
			t.Fatalf("status: %v", err)
		}
		var typed events.EntitySnapshotSearchResponseJson
		validateResponse(t, resp, &typed)
		if !typed.Success {
			t.Fatalf("status: success=false; error: %+v", typed.Error)
		}
		return typed.Status
	}

	failed := status(t, failedID)
	if failed.Status != events.SearchSnapshotStatusJsonStatusFAILED {
		t.Fatalf("status = %s, want FAILED", failed.Status)
	}
	if failed.FailureReason == nil || *failed.FailureReason != reason {
		t.Errorf("failureReason = %v, want %q", failed.FailureReason, reason)
	}

	ok := status(t, okID)
	if ok.Status != events.SearchSnapshotStatusJsonStatusSUCCESSFUL {
		t.Fatalf("status = %s, want SUCCESSFUL", ok.Status)
	}
	if ok.FailureReason != nil {
		t.Errorf("SUCCESSFUL status carries failureReason %q; want it absent", *ok.FailureReason)
	}
}

// A cancel of a FAILED snapshot is refused (SEARCH_JOB_ALREADY_TERMINAL) with
// the snapshot's full status, so the refusal still says why it failed.
func TestRPC_SnapshotCancel_FailedSnapshotKeepsFailureReason(t *testing.T) {
	factory := memory.NewStoreFactory()
	defer factory.Close()
	store, _ := factory.AsyncSearchStore(context.Background())
	svc := &CloudEventsServiceImpl{searchService: search.NewSearchService(cachedFactory(factory), common.NewDefaultUUIDGenerator(), store, newTestConsistency(t, factory), platformclock.Real())}
	ctx := grpcTenantCtx()

	const reason = "SEARCH_RESULT_LIMIT: matched result count exceeds the configured limit"
	const id = "aaaaaaaa-0000-0000-0000-000000000003"
	if err := store.CreateJob(ctx, &spi.SearchJob{
		ID: id, TenantID: "test-tenant", Status: "RUNNING",
		ModelRef:   spi.ModelRef{EntityName: "person", ModelVersion: "1"},
		CreateTime: time.Now(),
	}); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	if err := store.UpdateJobStatus(ctx, id, 1, "FAILED", 0, reason, time.Now(), 1); err != nil {
		t.Fatalf("UpdateJobStatus: %v", err)
	}

	resp, err := svc.EntitySearch(ctx, makeCE(SnapshotCancelRequest, map[string]any{
		"id": "cancel-" + id, "snapshotId": id,
	}))
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	var typed events.EntitySnapshotSearchResponseJson
	validateResponse(t, resp, &typed)
	if typed.Success || typed.Error == nil || !strings.HasPrefix(typed.Error.Message, "SEARCH_JOB_ALREADY_TERMINAL: ") {
		t.Fatalf("cancel = success %v, error %+v; want refused with SEARCH_JOB_ALREADY_TERMINAL", typed.Success, typed.Error)
	}
	if typed.Status.Status != events.SearchSnapshotStatusJsonStatusFAILED || typed.Status.SnapshotID != id {
		t.Fatalf("status = %+v, want the snapshot's FAILED status", typed.Status)
	}
	if typed.Status.FailureReason == nil || *typed.Status.FailureReason != reason {
		t.Errorf("failureReason = %v, want %q", typed.Status.FailureReason, reason)
	}
}
