package common

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
)

type fakeModelStore struct {
	spi.ModelStore // embed for unused methods; nil is fine (never called)
	getErr         error
}

func (f fakeModelStore) Get(context.Context, spi.ModelRef) (*spi.ModelDescriptor, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	return &spi.ModelDescriptor{}, nil
}

// refreshingStore has a RefreshAndGet that finds the model; EnsureModelRegistered
// must not call it.
type refreshingStore struct {
	fakeModelStore
}

func (r refreshingStore) RefreshAndGet(context.Context, spi.ModelRef) (*spi.ModelDescriptor, error) {
	return &spi.ModelDescriptor{}, nil
}

func TestEnsureModelRegistered(t *testing.T) {
	ref := spi.ModelRef{EntityName: "Order", ModelVersion: "1"}

	if err := EnsureModelRegistered(context.Background(), fakeModelStore{}, ref); err != nil {
		t.Fatalf("registered model: want nil, got %v", err)
	}

	// Not found, no refresh capability → 404.
	err := EnsureModelRegistered(context.Background(), fakeModelStore{getErr: spi.ErrNotFound}, ref)
	if err == nil || err.Status != http.StatusNotFound || err.Code != ErrCodeModelNotFound {
		t.Fatalf("unknown model: want 404 MODEL_NOT_FOUND, got %v", err)
	}

	// Not found: the answer is the Get's, even when the store could refresh.
	if err := EnsureModelRegistered(context.Background(), refreshingStore{fakeModelStore: fakeModelStore{getErr: spi.ErrNotFound}}, ref); err == nil || err.Status != http.StatusNotFound {
		t.Fatalf("refreshable store, unknown model: want 404 from Get alone, got %v", err)
	}

	// A store failure on Get is Internal/500, NOT 404.
	err = EnsureModelRegistered(context.Background(), fakeModelStore{getErr: errors.New("boom")}, ref)
	if err == nil || err.Status != http.StatusInternalServerError {
		t.Fatalf("store error: want 500 Internal, got %v", err)
	}
}

func TestModelReadError(t *testing.T) {
	ref := spi.ModelRef{EntityName: "Order", ModelVersion: "3"}

	notFound := ModelReadError(ref, fmt.Errorf("read: %w", spi.ErrNotFound))
	if notFound.Status != http.StatusNotFound || notFound.Code != ErrCodeModelNotFound {
		t.Fatalf("not found: want 404 MODEL_NOT_FOUND, got %d %s", notFound.Status, notFound.Code)
	}
	if want := "cannot find model entityName=Order, version=3"; !strings.Contains(notFound.Message, want) {
		t.Errorf("not found: message %q does not name the model as %q", notFound.Message, want)
	}
	if notFound.Props["entityName"] != "Order" || notFound.Props["entityVersion"] != int64(3) {
		t.Errorf("not found: props = %v; want entityName Order, entityVersion 3", notFound.Props)
	}

	outage := ModelReadError(ref, fmt.Errorf("read: %w", spi.ErrStorageUnavailable))
	if outage.Status != http.StatusServiceUnavailable || outage.Code != ErrCodeStorageUnavailable || !outage.Retryable {
		t.Fatalf("storage unavailable: want retryable 503 STORAGE_UNAVAILABLE, got %d %s retryable=%v",
			outage.Status, outage.Code, outage.Retryable)
	}

	cause := errors.New("connection reset")
	other := ModelReadError(ref, cause)
	if other.Status != http.StatusInternalServerError || other.Code != ErrCodeServerError {
		t.Fatalf("other failure: want 500 SERVER_ERROR, got %d %s", other.Status, other.Code)
	}
	if !errors.Is(other, cause) {
		t.Errorf("other failure: the cause is not kept for the ticket log")
	}
}

// A version that is no number cannot name a registered model; the 404 still
// names it in the message, and the version property is left out rather than
// sent as text where clients read a number.
func TestModelNotFound_NonNumericVersion(t *testing.T) {
	got := ModelNotFound(spi.ModelRef{EntityName: "Order", ModelVersion: "x"})
	if !strings.Contains(got.Message, "entityName=Order, version=x") {
		t.Errorf("message %q does not name the model", got.Message)
	}
	if _, ok := got.Props["entityVersion"]; ok {
		t.Errorf("props = %v; want no entityVersion for a version that is no number", got.Props)
	}
}
