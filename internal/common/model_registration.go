package common

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	spi "github.com/cyoda/cyoda-go-spi"
)

// ModelNotFound is the 404 MODEL_NOT_FOUND refusal for ref: the message names
// the model, and the properties carry its entityName and, when it is a number,
// its entityVersion.
func ModelNotFound(ref spi.ModelRef) *AppError {
	appErr := Operational(http.StatusNotFound, ErrCodeModelNotFound,
		fmt.Sprintf("cannot find model entityName=%s, version=%s", ref.EntityName, ref.ModelVersion))
	appErr.Props = map[string]any{"entityName": ref.EntityName}
	if v, err := strconv.ParseInt(ref.ModelVersion, 10, 32); err == nil {
		appErr.Props["entityVersion"] = v
	}
	return appErr
}

// ModelReadError classifies err, a failed read of the model ref: a model that
// is not found is ModelNotFound, and anything else goes to Internal, which
// answers a storage outage as a retryable 503 and keeps the cause, so a door
// that asks ClassifyRequestTimeout first answers the client's own timeout as
// 408.
func ModelReadError(ref spi.ModelRef, err error) *AppError {
	if errors.Is(err, spi.ErrNotFound) {
		return ModelNotFound(ref)
	}
	return Internal("failed to load model", err)
}

// EnsureModelRegistered returns nil when ref names a model registered for the
// caller's tenant, and ModelReadError's answer when the read fails.
//
// It is one Get on the store it is handed; there is no refresh. The caching
// model store holds only a registered (LOCKED) model and never a not-found, so a
// miss always reads storage and a model registered on a peer is found by the
// next Get.
func EnsureModelRegistered(ctx context.Context, ms spi.ModelStore, ref spi.ModelRef) *AppError {
	if _, err := ms.Get(ctx, ref); err != nil {
		return ModelReadError(ref, err)
	}
	return nil
}
