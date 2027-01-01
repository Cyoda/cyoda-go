package search

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/predicate"
	"github.com/cyoda/cyoda-go/internal/common"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
)

// FieldsLoader yields the model's path -> descriptor map. It is called only
// when the condition or extraPaths name a data path, and at most once.
type FieldsLoader func() (map[string]schema.FieldDescriptor, error)

// ValidateConditionForModel is the one validation sequence every request that
// takes a condition runs — search (sync and async), conditional delete and
// grouped stats — so one malformed condition gets one code everywhere. The
// order is fixed: structure, then patterns, then the model's paths, then the
// model's types. The checks that need no model come first, so a structural
// or pattern fault is INVALID_CONDITION whatever the model declares; a path
// the model lacks is INVALID_FIELD_PATH; an operand that has none of the
// field's types is CONDITION_TYPE_MISMATCH. The caller has already resolved
// the model: an unknown model is a 404 before any of this runs.
//
// The last two steps are [ValidateConditionsOnModel]; load and extraPaths are
// described there. A nil cond skips the condition checks and validates
// extraPaths alone. A refusal is a 400 *common.AppError. Any other error — a
// failed load, or a failed refresh wrapping [ErrPathRefreshInfra] — is not
// the client's fault and is returned as it is.
func ValidateConditionForModel(ctx context.Context, modelStore spi.ModelStore, ref spi.ModelRef, cond predicate.Condition, extraPaths []string, load FieldsLoader) (map[string]schema.FieldDescriptor, error) {
	read, err := validateConditionSequence(ctx, modelStore, ref, cond, extraPaths, nil, load)
	return read.fields, err
}

// FieldsCheck is a check of a request against the model's fields beyond its
// condition, such as which paths grouped statistics can group by. It returns
// nil, or a refusal as a 400 *common.AppError.
type FieldsCheck func(fields map[string]schema.FieldDescriptor) error

// ValidateRequestForModel is [ValidateConditionForModel] with check run on the
// same fields after the condition's checks. A refusal of check is decided as
// one of the condition's: on the model as stored, within the same one refresh.
//
// It also returns the refresh the request has left: nil when the sequence has
// refreshed the model already, so that a request refreshes at most once. A
// later step that finds the returned fields older than a stored value (a
// group key that is [spi.ErrStaleSchema]) calls it once. It reads the model
// from storage and returns its fields, nil when the model is gone; a failed
// read wraps [ErrPathRefreshInfra].
func ValidateRequestForModel(ctx context.Context, modelStore spi.ModelStore, ref spi.ModelRef, cond predicate.Condition, extraPaths []string, check FieldsCheck, load FieldsLoader) (map[string]schema.FieldDescriptor, FieldsLoader, error) {
	read, err := validateConditionSequence(ctx, modelStore, ref, cond, extraPaths, check, load)
	if err != nil {
		return nil, nil, err
	}
	if read.refreshed {
		return read.fields, nil, nil
	}
	return read.fields, func() (map[string]schema.FieldDescriptor, error) {
		return refreshFields(ctx, modelStore, ref)
	}, nil
}

// schemaRead is the model's fields as a check of a request read them, and
// whether that check already refreshed the model. A later check of the same
// request decides on these fields and does not refresh again: one refresh per
// request.
type schemaRead struct {
	fields    map[string]schema.FieldDescriptor
	refreshed bool
	// keys are the model's unique keys as its descriptor stores them; a
	// direct search hands them to the store.
	keys []spi.UniqueKey
}

// validateConditionSequence is [ValidateRequestForModel], reporting whether it
// refreshed the model. check may be nil.
func validateConditionSequence(ctx context.Context, modelStore spi.ModelStore, ref spi.ModelRef, cond predicate.Condition, extraPaths []string, check FieldsCheck, load FieldsLoader) (schemaRead, error) {
	var conds []predicate.Condition
	if cond != nil {
		conds = []predicate.Condition{cond}
		if cErr := ValidateCondition(cond); cErr != nil {
			code := conditionErrCode(cErr)
			if code == "" {
				code = common.ErrCodeBadRequest // too deeply nested
			}
			return schemaRead{}, common.Operational(http.StatusBadRequest, code, cErr.Error())
		}
		if rErr := ValidatePatterns(cond); rErr != nil {
			return schemaRead{}, common.Operational(http.StatusBadRequest, common.ErrCodeInvalidCondition, rErr.Error())
		}
	}
	read, err := validateConditionsOnModel(ctx, modelStore, ref, conds, extraPaths, check, load)
	if err != nil {
		if code := conditionErrCode(err); code != "" {
			return schemaRead{}, common.Operational(http.StatusBadRequest, code, err.Error())
		}
		return schemaRead{}, err
	}
	return read, nil
}

// ValidateConditionsOnModel holds conds to the model: every data path must be
// declared, and every operand must have a type of its field
// ([ValidateConditionValueTypes]). extraPaths are data paths a request names
// outside its condition (grouped stats' groupBy and aggregate fields).
//
// load supplies the fields this node has read. They can predate a widening
// another node has made — a new field, or one more type on a field — so a
// refusal is never decided on them: the model is refreshed once and the
// refreshed fields decide. One refresh covers every path and type of the
// call, so a misconfigured client cannot amplify into a refresh storm. A
// refusal no schema can lift is made at once, without a refresh: an operand
// that has not the type of a built-in field, whose type is fixed, and a
// malformed operand, such as a number beyond the decimal range, which no
// schema reads.
//
// It returns the fields the conditions were accepted on, which are the ones
// the caller translates with: typing a leaf against an older read would
// evaluate it by other types. Conditions that name no data path need no
// model: neither load nor modelStore is used, and the map is nil.
//
// A refusal wraps [ErrInvalidFieldPath], [spi.ErrOperandTypeMismatch] or
// [ErrInvalidCondition]. An error of load is returned as it is, and a failed
// refresh wraps [ErrPathRefreshInfra].
func ValidateConditionsOnModel(ctx context.Context, modelStore spi.ModelStore, ref spi.ModelRef, conds []predicate.Condition, extraPaths []string, load FieldsLoader) (map[string]schema.FieldDescriptor, error) {
	read, err := validateConditionsOnModel(ctx, modelStore, ref, conds, extraPaths, nil, load)
	return read.fields, err
}

// validateConditionsOnModel is [ValidateConditionsOnModel], with check run on
// the fields after the paths and the types, reporting whether it refreshed the
// model. check may be nil.
func validateConditionsOnModel(ctx context.Context, modelStore spi.ModelStore, ref spi.ModelRef, conds []predicate.Condition, extraPaths []string, check FieldsCheck, load FieldsLoader) (schemaRead, error) {
	paths := dataPaths(conds, extraPaths)
	if len(paths) == 0 {
		return schemaRead{}, validateTypes(nil, conds)
	}
	fields, err := load()
	if err != nil {
		return schemaRead{}, err
	}
	refusal := validateOnFields(fields, paths, conds, check)
	if refusal == nil {
		return schemaRead{fields: fields}, nil
	}
	var unknown *unknownPathsError
	if !errors.As(refusal, &unknown) {
		if errors.Is(refusal, ErrInvalidCondition) {
			return schemaRead{}, refusal
		}
		if fixed := validateTypes(nil, conds); fixed != nil {
			return schemaRead{}, fixed
		}
	}
	fresh, err := refreshFields(ctx, modelStore, ref)
	if err != nil {
		return schemaRead{}, err
	}
	if fresh == nil {
		return schemaRead{}, refusal
	}
	if refusal := validateOnFields(fresh, paths, conds, check); refusal != nil {
		return schemaRead{}, refusal
	}
	return schemaRead{fields: fresh, refreshed: true}, nil
}

// validateOnFields checks paths, then the operands of conds, then check, if
// there is one, against fields. A nil map is a model that declares no fields,
// in which every path is unknown.
func validateOnFields(fields map[string]schema.FieldDescriptor, paths []string, conds []predicate.Condition, check FieldsCheck) error {
	if unknown := findUnknownPaths(paths, fields); len(unknown) > 0 {
		return &unknownPathsError{paths: unknown}
	}
	if err := validateTypes(fields, conds); err != nil {
		return err
	}
	if check != nil {
		return check(fields)
	}
	return nil
}

func validateTypes(fields map[string]schema.FieldDescriptor, conds []predicate.Condition) error {
	for _, c := range conds {
		if err := ValidateConditionValueTypes(fields, c); err != nil {
			return err
		}
	}
	return nil
}

// dataPaths returns the distinct data paths conds and extraPaths name, in the
// order they are named.
func dataPaths(conds []predicate.Condition, extraPaths []string) []string {
	seen := map[string]struct{}{}
	var paths []string
	for _, c := range conds {
		walkConditionPaths(c, seen, &paths)
	}
	for _, p := range extraPaths {
		addPath(p, seen, &paths)
	}
	return paths
}

// unknownPathsError refuses the paths the model does not declare, as the
// client spelled them, so one response names everything to correct.
type unknownPathsError struct{ paths []string }

func (e *unknownPathsError) Error() string {
	return fmt.Sprintf("condition references unknown field path(s): %s", strings.Join(e.paths, ", "))
}

func (e *unknownPathsError) Unwrap() error { return errInvalidFieldPath }

// validateConditionForModel is the search service's run of the sequence. The
// model is resolved first (404 MODEL_NOT_FOUND before any condition verdict).
// The sort keys of the request are resolved on the schemaRead it returns.
func (s *SearchService) validateConditionForModel(ctx context.Context, modelRef spi.ModelRef, cond predicate.Condition) (schemaRead, error) {
	return validateConditionOn(ctx, s.factory, modelRef, cond)
}

// validateConditionOn is the sequence run on the model factory reads for the
// tenant of ctx: the search service's and the async search runner's.
func validateConditionOn(ctx context.Context, factory spi.StoreFactory, modelRef spi.ModelRef, cond predicate.Condition) (schemaRead, error) {
	modelStore, err := factory.ModelStore(ctx)
	if err != nil {
		return schemaRead{}, common.Internal("failed to access model store", err)
	}
	desc, getErr := modelStore.Get(ctx, modelRef)
	if getErr != nil {
		return schemaRead{}, common.ModelReadError(modelRef, getErr)
	}
	read, err := validateConditionSequence(ctx, modelStore, modelRef, cond, nil, nil, func() (map[string]schema.FieldDescriptor, error) {
		fields, err := loadFieldsMap(ctx, modelStore, modelRef)
		if err != nil {
			// Fail closed: the schema decides whether the condition's paths
			// exist and which types its operands have.
			return nil, common.Internal("failed to load model schema for condition validation", err)
		}
		return fields, nil
	})
	if err != nil {
		return schemaRead{}, err
	}
	read.keys = desc.UniqueKeys
	return read, nil
}
