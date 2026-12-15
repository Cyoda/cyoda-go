package search

import (
	"context"
	"errors"
	"fmt"

	spi "github.com/cyoda/cyoda-go-spi"
	"github.com/cyoda/cyoda-go-spi/predicate"
	"github.com/cyoda/cyoda-go/internal/domain/model/schema"
)

// ConditionFieldPaths returns every data-field JSONPath cond names. Lifecycle
// and nil sub-conditions are skipped: they do not address user-defined schema
// paths.
//
// Returned paths are normalised so they line up with the FieldsMap keys
// produced by *schema.ModelNode.FieldsMap (paths begin with "$." and use
// "[*]" to mark array-wildcard hops). Duplicates are folded out.
//
// Nothing downstream re-checks what this misses. The kernel has no field-path
// check: a path absent from the model reads as an absent value, which the
// caller cannot tell from a legitimate empty result. Path syntax is
// grammar-checked at the model-independent condition boundary
// (ValidateCondition) before this walk runs, so a surviving path is
// well-formed and the walk drops nothing.
func ConditionFieldPaths(cond predicate.Condition) []string {
	return dataPaths([]predicate.Condition{cond}, nil)
}

func walkConditionPaths(cond predicate.Condition, seen map[string]struct{}, out *[]string) {
	switch c := cond.(type) {
	case nil:
		return
	case *predicate.SimpleCondition:
		addPath(c.JsonPath, seen, out)
	case *predicate.ArrayCondition:
		addPath(c.JsonPath, seen, out)
	case *predicate.GroupCondition:
		for _, child := range c.Conditions {
			walkConditionPaths(child, seen, out)
		}
	case *predicate.LifecycleCondition:
		// A lifecycle condition matches a metadata field, not a schema path.
		return
	}
}

func addPath(raw string, seen map[string]struct{}, out *[]string) {
	p := normalisePath(raw)
	if p == "" {
		return
	}
	if _, ok := seen[p]; ok {
		return
	}
	seen[p] = struct{}{}
	*out = append(*out, p)
}

// normalisePath rewrites a user-supplied JSONPath into the canonical
// form used as a key by schema.ModelNode.FieldsMap. The canonical form
// always starts with "$." and represents array hops as "[*]". Inputs
// that already lead with "$." pass through untouched. Inputs that omit
// the dollar prefix get one prepended. Empty paths return "" so the
// caller can drop them.
func normalisePath(raw string) string { return spi.NormalisePath(raw) }

// findUnknownPaths returns the subset of paths absent from the supplied
// FieldsMap, in the caller's own spelling. See [isPathKnown] for what counts
// as present.
func findUnknownPaths(paths []string, fields map[string]schema.FieldDescriptor) []string {
	var unknown []string
	for _, p := range paths {
		if isPathKnown(p, fields) {
			continue
		}
		unknown = append(unknown, p)
	}
	return unknown
}

// isPathKnown reports whether p (or a prefix of p that itself addresses
// a structural field) appears in fields. Wildcard suffixes are tolerated
// so "$.tags[*]" matches a leaf described as "$.tags[*]" exactly, and
// nested wildcards such as "$.tags[*].name" also resolve.
//
// A POSITIONAL subscript ("$.arr[0]") resolves too. It is valid JSON Path, the
// boundary grammar accepts it, and the in-memory evaluator serves it — but the
// schema records an array's element once under the wildcard key and has no
// per-index entry to find, so a raw comparison rejected the condition 400 for a
// field the model declares. Only the LOOKUP is canonicalised; the caller's
// original spelling is what gets reported, so a diagnostic names the path the
// request actually sent.
func isPathKnown(p string, fields map[string]schema.FieldDescriptor) bool {
	if pathOrContainerKnown(p, fields) {
		return true
	}
	if canon := schema.CanonicalFieldPath(p); canon != p {
		return pathOrContainerKnown(canon, fields)
	}
	return false
}

// pathOrContainerKnown reports whether p is a recorded leaf, or an interior
// node — object OR array — with at least one recorded leaf beneath it.
//
// Both descent forms count, via the shared [isKnownContainerPath] predicate.
// Testing only the dotted one missed the ARRAY container: FieldsMap records an
// array's element under the "[*]" key and never the container itself, so for
// `tags: ["red","blue"]` the only entry is "$.tags[*]" and a condition on
// "$.tags" — the natural spelling for an ArrayCondition — was reported unknown
// and answered 400 INVALID_FIELD_PATH for a field the model declares.
func pathOrContainerKnown(p string, fields map[string]schema.FieldDescriptor) bool {
	if _, ok := fields[p]; ok {
		return true
	}
	// Prefix-match: a condition path may address an interior node that itself
	// is not a leaf in FieldsMap (which only records leaves). We accept it when
	// at least one recorded leaf descends from it — evidence that the
	// structural field exists in the schema.
	return isKnownContainerPath(p, fields)
}

// LoadFieldsMap is the exported entry point that resolves a model's declared
// field-type map (path → FieldDescriptor). Conditional delete, grouped
// statistics and workflow criteria use it to type their conditions as search
// does. Returns (nil, nil) when the model has no schema bound; genuine
// store errors propagate for the caller to surface (fail closed).
//
// The returned map may be owned by the model-descriptor cache and shared with
// every other reader holding the same lease. It is read-only — do not mutate it.
func LoadFieldsMap(
	ctx context.Context, store spi.ModelStore, ref spi.ModelRef,
) (map[string]schema.FieldDescriptor, error) {
	return loadFieldsMap(ctx, store, ref)
}

// loadFieldsMap fetches and parses the cached schema for ref, returning
// the path → FieldDescriptor view used by pre-execution validation.
//
// Returns (nil, nil) when the descriptor has no schema bound — a model
// declaring no fields, which is a real answer and not a failure. Every other
// error propagates and every caller FAILS the request on it: the schema is
// what decides whether a condition's paths exist and which types its operands
// have. Without it every data leaf declares no type and the kernel refuses
// it, so an outage would be reported as a fault of the client's condition.
func loadFieldsMap(
	ctx context.Context, store spi.ModelStore, ref spi.ModelRef,
) (map[string]schema.FieldDescriptor, error) {
	// The store hands back the parse it already holds: rebuilding it per call is
	// 80-99% of a criterion evaluation and scales with schema size, while
	// FieldsMap() off an already-parsed node is effectively free. Every store
	// that reaches here is the model cache's request-scoped store; one that is
	// not is a wiring defect, and the schema is not read some other way.
	p, ok := store.(schemaNodeProvider)
	if !ok {
		return nil, fmt.Errorf("model store %T cannot provide the parsed schema of %s/%s",
			store, ref.EntityName, ref.ModelVersion)
	}
	node, err := p.SchemaNode(ctx, ref)
	if err != nil {
		return nil, err
	}
	if node == nil {
		return nil, nil
	}
	return node.FieldsMap(), nil
}

// schemaNodeProvider is the capability a model store must offer to hand back
// the schema it has already parsed, instead of the bytes to parse again.
type schemaNodeProvider interface {
	SchemaNode(context.Context, spi.ModelRef) (*schema.ModelNode, error)
}

// schemaNodeRefresher is the capability a model store must offer for a refresh:
// it re-reads storage and hands back the parse of what it read. The request
// scoped store the model cache hands out implements it; every store that
// reaches a field-path check is one of those.
type schemaNodeRefresher interface {
	RefreshSchemaNode(context.Context, spi.ModelRef) (*schema.ModelNode, error)
}

// refreshFields is the one bounded refresh every check of a request against the
// model runs before it refuses. It re-reads the model from storage once and
// returns its fields.
//
// The refresh is the correctness half of a refusal, not an optimisation: the
// schema a node first read may predate an extension that has since landed, and
// refusing what the model admits would answer the same request differently
// depending on which node's cache was warm. No refusal is remembered between
// requests: the next request reads again.
//
// The map is nil, with no error, when the refusal stands on the schema the
// caller already read: the model is gone, or it carries no schema. A refresh
// that fails for any other reason is returned wrapping [ErrPathRefreshInfra].
// A store that cannot refresh at all is a wiring defect and fails the same
// way: the check cannot be made correctly, so it is not made.
func refreshFields(ctx context.Context, store spi.ModelStore, ref spi.ModelRef) (map[string]schema.FieldDescriptor, error) {
	refresher, ok := store.(schemaNodeRefresher)
	if !ok {
		return nil, fmt.Errorf("%w: model store %T cannot refresh the schema of %s/%s",
			ErrPathRefreshInfra, store, ref.EntityName, ref.ModelVersion)
	}
	node, err := refresher.RefreshSchemaNode(ctx, ref)
	switch {
	case errors.Is(err, spi.ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("%w: schema refresh failed for %s/%s: %w",
			ErrPathRefreshInfra, ref.EntityName, ref.ModelVersion, err)
	case node == nil:
		return nil, nil
	}
	return node.FieldsMap(), nil
}

// ErrPathRefreshInfra marks a failed refresh of the model ([refreshFields]):
// it errored for a reason other than [spi.ErrNotFound], which means the model
// was deleted between the two reads. A caller must classify this as a
// server-side failure (5xx), not as a refusal of the request: the refresh is
// what tells a request the model does not admit from a stale cache, and a
// failed one answers neither.
//
// It is a plain sentinel, not a *common.AppError: each caller has its own 5xx
// convention. The cause is wrapped beside it, so a context.DeadlineExceeded
// inside a failed refresh stays reachable for a caller that detects it (e.g.
// common.ClassifyRequestTimeout).
var ErrPathRefreshInfra = errors.New("model schema refresh failed")
