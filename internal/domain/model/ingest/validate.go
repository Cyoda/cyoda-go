// Package ingest holds the checks every entity payload passes before it is
// stored, wherever the payload came from.
//
// It lives below both internal/domain/entity and internal/domain/workflow so
// that a processor's returned data goes through exactly the same storability
// and schema checks as a client write. entity imports workflow, so the engine
// can never call back into the entity handler; and the scheduled-transition
// ingress has no handler at all. A shared leaf package is therefore the only
// wiring that reaches every ingress.
package ingest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go/internal/cluster/modelcache"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
)

// ErrInternalSchema tags schema-processing errors inside ValidateOrExtend
// that represent internal failures (codec decode/encode, Diff computation,
// plugin-layer ExtendSchema write, a failed fresh read of the model) rather
// than client-contract violations. The handler classifier uses errors.Is to
// route these to 5xx with a logged ticket; a failed fresh read carries its own
// *common.AppError class beside it (404, 503 or 500), which a classifier that
// passes an AppError through answers. Using a sentinel rather than
// string-matching the wrap messages makes classification robust to future
// wording changes — the prior string-match classifier would have silently
// shifted a renamed "failed to extend schema" to 4xx.
var ErrInternalSchema = errors.New("internal schema processing failure")

// IncompatibleTypeError is the typed validation failure surfaced when at
// least one ValidationError carries ErrKindIncompatibleType (the
// dictionary-aligned "wrong DataType" signal — Cloud's
// FoundIncompatibleTypeWithEntityModelException).
//
// Rendered by classifyValidateOrExtendErr into a 400 INCOMPATIBLE_TYPE
// AppError with Props {fieldPath, expectedType, actualType} so SDKs can
// branch on the precondition without scraping the Message string.
type IncompatibleTypeError struct {
	Path          string
	ExpectedTypes []schema.DataType
	ActualType    schema.DataType
	Message       string
	EntityName    string // populated by enrichWithModelRef post-validation
	EntityVersion string // populated by enrichWithModelRef post-validation
}

func (e *IncompatibleTypeError) Error() string { return e.Message }

// enrichWithModelRef threads model identification (entity name, version)
// onto an *IncompatibleTypeError so the classifier can render those Props
// alongside the validator-supplied (path, expected/actualType). For all
// other error types the input is returned unchanged.
func enrichWithModelRef(err error, ref spi.ModelRef) error {
	var incompatErr *IncompatibleTypeError
	if errors.As(err, &incompatErr) {
		incompatErr.EntityName = ref.EntityName
		incompatErr.EntityVersion = ref.ModelVersion
	}
	return err
}

// RequireObjectRoot refuses entity data that is not a JSON object. An entity's
// data is a JSON object at every change level: a change level lets a write grow
// the document, never replace it. The wording is the one the unextended model's
// object root gives.
func RequireObjectRoot(parsedData any) error {
	if _, ok := parsedData.(map[string]any); !ok {
		return fmt.Errorf("validation failed: expected object, got %s", schema.JSONKindName(parsedData))
	}
	return nil
}

// ValidateOrExtend validates parsedData against the model and, when the model's
// change level permits, extends its schema. It returns the descriptor the
// write was decided on when the write needs no extension, and a copy of it
// whose Schema is the extended schema after a successful extension.
//
// desc may come from this node's cache, which can be older than the stored
// model (another node extended it). So a refusal that depends on the schema is
// decided again on one fresh read of the model, and only a refusal on the
// fresh schema stands; when the read is taken, the descriptor returned is the
// fresh one, so a caller checking several writes does not repeat the stale
// check. A refusal that does not depend on the schema (a root that is no
// object, a field name the path grammar cannot address) reads nothing.
func ValidateOrExtend(ctx context.Context, modelStore spi.ModelStore, desc *spi.ModelDescriptor, parsedData any) (*spi.ModelDescriptor, error) {
	// Without this, a null root at TYPE made the model's root nullable and
	// stored an entity with no data, and any root at STRUCTURAL replaced the
	// document with a value.
	if err := RequireObjectRoot(parsedData); err != nil {
		return nil, err
	}
	out, refused, err := validateOrExtend(ctx, modelStore, desc, parsedData)
	if !refused {
		return out, err
	}
	fresh, rErr := readFresh(ctx, modelStore, desc.Ref)
	if rErr != nil {
		return nil, rErr
	}
	out, _, err = validateOrExtend(ctx, modelStore, fresh, parsedData)
	return out, err
}

// readFresh reads the model from storage, past this node's cache. A failed
// read is classified as an entity write classifies a failed model read: a
// model that is not found is 404 MODEL_NOT_FOUND, and anything else goes to
// common.Internal, which answers a storage outage as a retryable 503 and keeps
// the cause, so the door answers the client's own timeout as 408. The error
// carries ErrInternalSchema, so processor output keeps that class too.
func readFresh(ctx context.Context, modelStore spi.ModelStore, ref spi.ModelRef) (*spi.ModelDescriptor, error) {
	fresh, err := modelcache.GetFresh(ctx, modelStore, ref)
	if err != nil {
		var appErr *common.AppError
		if errors.Is(err, spi.ErrNotFound) {
			appErr = common.Operational(http.StatusNotFound, common.ErrCodeModelNotFound, "model not found")
		} else {
			appErr = common.Internal("failed to load model", err)
		}
		return nil, fmt.Errorf("%w: %w", ErrInternalSchema, appErr)
	}
	return fresh, nil
}

// validateOrExtend is one attempt of ValidateOrExtend on desc. refused reports
// that err is a refusal that depends on the schema.
func validateOrExtend(ctx context.Context, modelStore spi.ModelStore, desc *spi.ModelDescriptor, parsedData any) (out *spi.ModelDescriptor, refused bool, err error) {
	modelNode, err := schema.Unmarshal(desc.Schema)
	if err != nil {
		return nil, false, fmt.Errorf("%w: failed to unmarshal model schema: %w", ErrInternalSchema, err)
	}

	if desc.ChangeLevel == "" {
		errs := schema.Validate(modelNode, parsedData)
		if len(errs) > 0 {
			return nil, true, enrichWithModelRef(ValidationErrorsToError(errs), desc.Ref)
		}
		return desc, false, nil
	}

	extended, err := schema.Extend(modelNode, parsedData, desc.ChangeLevel)
	if err != nil {
		if errors.Is(err, schema.ErrInvalidFieldName) {
			// A field name the wire jsonPath grammar cannot address is a
			// client contract violation with a concrete remedy — rename the
			// key — so it gets the same 400 VALIDATION_FAILED the explicit
			// model import answers.
			return nil, false, common.Operational(http.StatusBadRequest, common.ErrCodeValidationFailed, err.Error())
		}
		var levelErr *schema.ChangeLevelError
		if errors.As(err, &levelErr) {
			// Only a genuine changeLevelError refusal wears this label — its
			// remedy (raise the configured changeLevel) is specific to it.
			return nil, true, fmt.Errorf("change level violation: %w", err)
		}
		var unsupportedErr *schema.UnsupportedValueError
		if errors.As(err, &unsupportedErr) {
			// A value schema.Admit's traversal cannot classify at all is a
			// caller-side contract violation (a raw float64 leaking through
			// without json.UseNumber decoding, or a Go type node never
			// produces), not a tenant-contract one — its own text names a Go
			// decoding instruction or a %T-formatted Go type, neither of
			// which belongs in a 4xx body. Every production ingress keeps
			// numbers as json.Number (json.UseNumber or
			// strictjson.PreserveNumbers), so this is unreachable today; marking it
			// here is what keeps it unreachable in the response too, should
			// that ever change (security review L1).
			return nil, false, fmt.Errorf("%w: schema admission failed: %w", ErrInternalSchema, err)
		}
		// Anything else (validation depth exceeded, an internal admit
		// error) is a different failure with a different remedy; wrapping
		// it as a "change level violation" would be dishonest about what
		// went wrong (final review M4).
		return nil, false, fmt.Errorf("schema admission failed: %w", err)
	}

	// Guards: the unique keys were valid when declared, so the extension must
	// not silently invalidate them. A write may add a kind to a path — a
	// unique-key leaf gaining an object or array branch — or a date or time
	// type to a key field, which would change how the key compares the
	// field's strings (CheckKeyDateTypes). The entity service's write doors
	// refuse a non-scalar value at a keyed field before they get here; data a
	// workflow processor returns is not key-checked before its extension, so
	// for it these guards are what keep a keyed field scalar. The answer is a
	// 422 naming the key, not a write that leaves the model unable to enforce
	// it.
	if len(desc.UniqueKeys) > 0 {
		for _, check := range []func(*schema.ModelNode, []spi.UniqueKey) error{
			schema.ValidateUniqueKeys, schema.CheckKeyDateTypes,
		} {
			if vErr := check(extended, desc.UniqueKeys); vErr != nil {
				var de *schema.UniqueKeyDefError
				if errors.As(vErr, &de) {
					return nil, true, common.Operational(http.StatusUnprocessableEntity, common.ErrCodeInvalidUniqueKeyDefinition,
						"schema change would invalidate a composite unique key: "+de.Reason)
				}
				return nil, false, fmt.Errorf("%w: re-validate unique keys: %w", ErrInternalSchema, vErr)
			}
		}
	}

	// Compute the additive delta. Diff returns (nil, nil) when the
	// extension is a semantic no-op, which is the common case on
	// every entity write.
	delta, err := schema.Diff(modelNode, extended)
	if err != nil {
		return nil, false, fmt.Errorf("%w: failed to compute schema delta: %w", ErrInternalSchema, err)
	}
	if delta == nil {
		return desc, false, nil
	}
	// The caller's next read of this model's schema in the same request must
	// see the extension, so a copy carrying the extended schema is handed
	// back; the input descriptor is left untouched. The schema is encoded
	// before the extension commits, so no failure after the commit can
	// answer an error for a write whose extension is already in the model.
	extendedRaw, err := schema.Marshal(extended)
	if err != nil {
		return nil, false, fmt.Errorf("%w: failed to marshal extended schema: %w", ErrInternalSchema, err)
	}
	// The extension commits on its own, never in the entity transaction on
	// ctx: once ExtendSchema returns nil it is in the model, whatever then
	// happens to this write.
	if err := modelStore.ExtendSchema(ctx, desc.Ref, delta); err != nil {
		return nil, false, fmt.Errorf("%w: failed to extend schema: %w", ErrInternalSchema, err)
	}
	extendedDesc := *desc
	extendedDesc.Schema = extendedRaw
	return &extendedDesc, false, nil
}

// ValidateStrict validates parsedData against the model schema WITHOUT
// extending it. PATCH uses this: a sparse delta must never widen the tenant's
// model (a stray/typo'd key is rejected, not absorbed). Mirrors the
// ChangeLevel=="" branch of ValidateOrExtend, and like it decides a refusal
// again on one fresh read of the model.
func ValidateStrict(ctx context.Context, modelStore spi.ModelStore, desc *spi.ModelDescriptor, parsedData any) error {
	refused, err := validateStrict(desc, parsedData)
	if !refused {
		return err
	}
	fresh, rErr := readFresh(ctx, modelStore, desc.Ref)
	if rErr != nil {
		return rErr
	}
	_, err = validateStrict(fresh, parsedData)
	return err
}

// validateStrict is one attempt of ValidateStrict on desc. refused reports
// that err is a refusal that depends on the schema.
func validateStrict(desc *spi.ModelDescriptor, parsedData any) (refused bool, err error) {
	modelNode, err := schema.Unmarshal(desc.Schema)
	if err != nil {
		return false, fmt.Errorf("%w: failed to unmarshal model schema: %w", ErrInternalSchema, err)
	}
	errs := schema.Validate(modelNode, parsedData)
	if len(errs) > 0 {
		return true, enrichWithModelRef(ValidationErrorsToError(errs), desc.Ref)
	}
	return false, nil
}

// maxRenderedValidationErrors bounds how many ValidationError entries
// ValidationErrorsToError renders verbatim into the joined message. Validate
// emits one entry per offending path with no cap of its own — a 10 MiB body
// of undeclared one-character fields can carry hundreds of thousands of them
// — so joining every entry into one string made the 400 response body
// proportional to the attacker's request size rather than bounded. Entries
// past the cap are summarized as "... and N more" instead of dropped
// silently, so the response still says how big the mismatch was. This bounds
// only the RENDERED STRING: FirstIncompatibleType (see its doc comment) reads the full errs
// slice directly and is unaffected by where the string truncates.
const maxRenderedValidationErrors = 32

// ValidationErrorsToError converts a []ValidationError to a single error,
// preserving the concatenation style used by ValidateOrExtend.
//
// When at least one entry classifies as ErrKindIncompatibleType (the
// dictionary-aligned "wrong DataType" signal), the function returns a
// typed *IncompatibleTypeError carrying the first such entry's structured
// fields so classifyValidateOrExtendErr can render INCOMPATIBLE_TYPE Props
// without scraping the Message string. Other validation errors fall back
// to the generic "validation failed: ..." wrap, classified as
// VALIDATION_FAILED downstream.
func ValidationErrorsToError(errs []schema.ValidationError) error {
	rendered := errs
	truncated := false
	if len(rendered) > maxRenderedValidationErrors {
		rendered = rendered[:maxRenderedValidationErrors]
		truncated = true
	}
	msgs := make([]string, len(rendered))
	for i, e := range rendered {
		msgs[i] = e.Error()
	}
	joined := fmt.Sprintf("validation failed: %s", strings.Join(msgs, "; "))
	if truncated {
		joined = fmt.Sprintf("%s; ... and %d more", joined, len(errs)-maxRenderedValidationErrors)
	}
	if first := schema.FirstIncompatibleType(errs); first != nil {
		return &IncompatibleTypeError{
			Path:          first.Path,
			ExpectedTypes: first.ExpectedTypes,
			ActualType:    first.ActualType,
			Message:       joined,
		}
	}
	return fmt.Errorf("%s", joined)
}
