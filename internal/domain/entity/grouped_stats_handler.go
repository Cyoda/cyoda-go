package entity

import (
	"errors"
	"io"
	"net/http"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/strictjson"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/domain/consistency"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
	"github.com/cyoda/cyoda-go/internal/domain/search"
)

// maxGroupedStatsBodySize bounds the request body for the grouped-stats
// endpoint at 10 MiB. Matches maxEntityBodySize and the cap applied by
// every other JSON-body POST handler in this package — keeps a uniform
// 413 ceiling on the public surface.
const maxGroupedStatsBodySize = 10 * 1024 * 1024

// StoreResolver returns the EntityStore, the resolved
// ModelRef, and the model's declared field-type map for the given entity
// name and model version. `fields` is used by the service to stamp declared
// types onto the pushdown filter, so grouped-stats comparison is
// type-directed exactly like the search path; it
// may be nil when the model has no schema bound. The ok return is false when
// the model is not found for the calling tenant — the handler maps that to
// 404 MODEL_NOT_FOUND.
//
// modelStore is returned alongside so the handler can hold the condition,
// groupBy and aggregate paths to the model the way /search/direct and
// conditional delete do — including their bounded single schema refresh, which
// is what stops a stale cached schema from falsely rejecting a field a peer
// node has already extended the model with (.claude/rules/multi-node-primary.md).
//
// The handler holds a StoreResolver rather than (factory, modelStore)
// directly so it can be unit-tested in isolation: tests inject a
// closure that returns the desired fake store + model. Production
// wiring at app construction supplies a closure that uses the existing
// StoreFactory + ModelStore plumbing (see app/app.go).
type StoreResolver func(r *http.Request, entityName, modelVersion string) (store spi.EntityStore, model spi.ModelRef, fields map[string]schema.FieldDescriptor, modelStore spi.ModelStore, ok bool, err error)

// GroupedStatsHandler is the HTTP handler for
// POST /api/entity/stats/{entityName}/{modelVersion}/query.
//
// It is wired outside the OpenAPI-generated mux, in app/app.go, so that its
// resolver can hold the store factory.
type GroupedStatsHandler struct {
	resolve    StoreResolver
	svc        *GroupedStatsService
	maxBuckets int
}

// NewGroupedStatsHandler builds a handler. resolve may be nil for
// early-rejection tests that never exercise the dispatch path
// (body-size, JSON parse, validation) — in production the app always
// supplies a non-nil resolver.
func NewGroupedStatsHandler(resolve StoreResolver, maxBuckets int, cons *consistency.Service) *GroupedStatsHandler {
	if cons == nil {
		panic("entity.NewGroupedStatsHandler: nil consistency service")
	}
	return &GroupedStatsHandler{
		resolve:    resolve,
		svc:        NewGroupedStatsService(maxBuckets, cons),
		maxBuckets: maxBuckets,
	}
}

// ServeHTTP implements http.Handler. Error responses use the
// common.WriteError problem+json shape so SDKs that already key on
// `properties.errorCode` continue to work uniformly across the entity
// surface.
func (h *GroupedStatsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// 413 — body too large. We read into memory so the JSON decoder
	// gets a contiguous buffer; 10 MiB is consistent with every other
	// entity-domain POST cap.
	r.Body = http.MaxBytesReader(w, r.Body, maxGroupedStatsBodySize)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			common.WriteError(w, r, common.Operational(
				http.StatusRequestEntityTooLarge,
				common.ErrCodeBadRequest,
				"request body exceeds 10 MiB",
			))
			return
		}
		common.WriteError(w, r, common.Operational(
			http.StatusBadRequest,
			common.ErrCodeMalformedRequest,
			"failed to read request body",
		))
		return
	}

	// 400 — malformed JSON. strictjson refuses a typo'd `agregations`
	// rather than silently running with zero aggregations, and a
	// case-variant or duplicate member name.
	var req GroupedStatsRequest
	if err := strictjson.Decode(raw, &req); err != nil {
		common.WriteError(w, r, common.Operational(
			http.StatusBadRequest,
			common.ErrCodeMalformedRequest,
			"invalid request body: "+err.Error(),
		))
		return
	}

	// 400 — validation (spec §3 error codes propagated 1:1 from the
	// validation layer).
	validated, err := ValidateGroupedStatsRequest(req, h.maxBuckets)
	if err != nil {
		var ve *GroupedStatsValidationError
		if errors.As(err, &ve) {
			common.WriteError(w, r, common.Operational(
				http.StatusBadRequest, ve.Code, ve.Message,
			))
			return
		}
		// Defensive: ValidateGroupedStatsRequest only ever returns
		// *GroupedStatsValidationError on the 4xx path. Anything else
		// is a programming error — report as 400 MALFORMED_REQUEST so
		// the client can still inspect the message.
		common.WriteError(w, r, common.Operational(
			http.StatusBadRequest, common.ErrCodeMalformedRequest, err.Error(),
		))
		return
	}

	// Resolve model + store. Without a resolver this is an
	// early-rejection test path — the validation has succeeded but we
	// have no backend; surface 500 so a misconfigured production code
	// path (resolver=nil) is loud rather than silent.
	if h.resolve == nil {
		common.WriteError(w, r, common.Internal("store resolver not configured", nil))
		return
	}
	entityName := r.PathValue("entityName")
	modelVersion := r.PathValue("modelVersion")
	store, model, fields, modelStore, ok, err := h.resolve(r, entityName, modelVersion)
	if err != nil {
		common.WriteError(w, r, common.Internal("failed to resolve store", err))
		return
	}
	if !ok {
		common.WriteError(w, r, common.Operational(
			http.StatusNotFound, common.ErrCodeModelNotFound,
			"model not found",
		))
		return
	}

	// Hold the request to the model, the way /search/direct and conditional
	// DELETE do: a condition, a groupBy or an aggregate naming a field the
	// model does not declare is refused as 400 INVALID_FIELD_PATH. Without the
	// check an undeclared condition leaf would be refused as a type mismatch
	// instead of a path fault, an undeclared groupBy would bucket every entity
	// under "absent", and an undeclared SUM would report 0 as though it were
	// the total. The groupBy paths and aggregation fields are then held to
	// their declared types (ValidateGroupedStatsPaths).
	//
	// The condition runs the one sequence every surface shares
	// (structure, patterns, paths, types); the groupBy and aggregate paths and
	// their types ride in the same checks, so a refusal is decided on the
	// model as stored and one request reads it at most once. The read left
	// unspent, if any, goes to the service: it is what a group key the fields
	// cannot type is decided on.
	checkPaths := func(fields map[string]schema.FieldDescriptor) error {
		err := ValidateGroupedStatsPaths(validated, fields)
		var ve *GroupedStatsValidationError
		if errors.As(err, &ve) {
			return common.Operational(http.StatusBadRequest, ve.Code, ve.Message)
		}
		return err
	}
	validatedOn, refresh, vErr := search.ValidateRequestForModel(r.Context(), modelStore, model,
		validated.Condition, requestNonConditionPaths(validated), checkPaths,
		func() (map[string]schema.FieldDescriptor, error) { return fields, nil })
	if vErr != nil {
		writeValidationError(w, r, vErr)
		return
	}
	if validatedOn != nil {
		fields = validatedOn
	}

	// Dispatch to the service layer. QueryGroupedStats already classifies
	// the known domain/SPI sentinels into *common.AppError (transport-
	// symmetric translation site) — forward it as-is; anything else is an
	// unclassified storage/driver failure.
	buckets, err := h.svc.QueryGroupedStats(r.Context(), store, model, fields, validated, refresh)
	if err != nil {
		var appErr *common.AppError
		if errors.As(err, &appErr) {
			common.WriteError(w, r, appErr)
			return
		}
		common.WriteError(w, r, common.Internal("grouped-stats dispatch failed", err))
		return
	}

	common.WriteJSON(w, http.StatusOK, buckets)
}

// requestNonConditionPaths collects the data paths a grouped-stats request
// names outside its condition — the groupBy entries and the aggregate
// fields — as one set. It goes as extraPaths into
// [search.ValidateRequestForModel], which checks it together with the
// condition's own paths in one pass.
//
// The groupBy "state" entry addresses entity metadata, not a schema field, and
// is excluded; validateGroupedStatsRequest has already marked it IsState. Both
// remaining kinds are stored in wire form ("$.x"), which is the fields-map key
// convention, so they need no rewriting.
func requestNonConditionPaths(req *ValidatedGroupedStatsRequest) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(p string) {
		if p == "" {
			return
		}
		if _, dup := seen[p]; dup {
			return
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}

	for _, g := range req.GroupBy {
		if !g.IsState {
			add(g.Path)
		}
	}
	for _, a := range req.Aggregations {
		add(a.Field)
	}
	return out
}

// writeValidationError writes a validation failure as the AppError it is, or
// as an internal error when it is an infrastructure failure.
func writeValidationError(w http.ResponseWriter, r *http.Request, err error) {
	var appErr *common.AppError
	if !errors.As(err, &appErr) {
		appErr = common.Internal("field-path validation failed", err)
	}
	common.WriteError(w, r, appErr)
}
