package common

const (
	ErrCodeModelNotFound        = "MODEL_NOT_FOUND"
	ErrCodeModelNotLocked       = "MODEL_NOT_LOCKED"
	ErrCodeModelAlreadyLocked   = "MODEL_ALREADY_LOCKED"
	ErrCodeModelAlreadyUnlocked = "MODEL_ALREADY_UNLOCKED"
	ErrCodeModelHasEntities     = "MODEL_HAS_ENTITIES"
	ErrCodeEntityModified       = "ENTITY_MODIFIED"
	// ErrCodeEntityModelMismatch is returned when a Save/CompareAndSave,
	// or the commit of one, targets an existing entity under a model different from the one it
	// was created under. An entity's model reference is fixed at creation
	// (spi.ErrEntityModelMismatch). See classifySaveErr in
	// internal/domain/entity/service.go for the current reachability claim
	// — kept there, next to the request paths it depends on, rather than
	// here.
	ErrCodeEntityModelMismatch              = "ENTITY_MODEL_MISMATCH"
	ErrCodeEntityNotFound                   = "ENTITY_NOT_FOUND"
	ErrCodeValidationFailed                 = "VALIDATION_FAILED"
	ErrCodeTransitionNotFound               = "TRANSITION_NOT_FOUND"
	ErrCodeWorkflowNotFound                 = "WORKFLOW_NOT_FOUND"
	ErrCodeWorkflowFailed                   = "WORKFLOW_FAILED"
	ErrCodeWorkflowSchemaVersionUnsupported = "WORKFLOW_SCHEMA_VERSION_UNSUPPORTED"
	ErrCodeConflict                         = "CONFLICT"
	// ErrCodeStorageUnavailable is returned when the storage layer cannot supply
	// a connection within its acquire deadline, or when an operation finds its
	// transaction aborted by the idle-in-transaction ceiling. Transient
	// contention — the same request may well succeed on a second attempt.
	ErrCodeStorageUnavailable = "STORAGE_UNAVAILABLE"
	ErrCodeEpochMismatch      = "EPOCH_MISMATCH"
	ErrCodeBadRequest         = "BAD_REQUEST"
	// ErrCodeIncompatibleType is returned when an entity payload's leaf
	// value type is not assignable to the schema's declared DataType for
	// that field (e.g. submitting "abc" or 13.111 against an INTEGER
	// field). Equivalent to Cloud's
	// FoundIncompatibleTypeWithEntityModelException. Distinct from
	// ErrCodeConditionTypeMismatch which is the search-side equivalent
	// for a condition whose operand has no type the field declares and the
	// operator applies to.
	ErrCodeIncompatibleType     = "INCOMPATIBLE_TYPE"
	ErrCodeInvalidChangeLevel   = "INVALID_CHANGE_LEVEL"
	ErrCodeInvalidFieldPath     = "INVALID_FIELD_PATH"
	ErrCodeUnauthorized         = "UNAUTHORIZED"
	ErrCodeForbidden            = "FORBIDDEN"
	ErrCodeFeatureDisabled      = "FEATURE_DISABLED"
	ErrCodeKeypairNotFound      = "KEYPAIR_NOT_FOUND"
	ErrCodeTrustedKeyCapReached = "TRUSTED_KEY_CAP_REACHED"
	ErrCodeTrustedKeyNotFound   = "TRUSTED_KEY_NOT_FOUND"
	ErrCodeM2MClientNotFound    = "M2M_CLIENT_NOT_FOUND"
	ErrCodeM2MClientCapReached  = "M2M_CLIENT_CAP_REACHED"
	ErrCodeM2MClientExists      = "M2M_CLIENT_EXISTS"
	ErrCodeUnsupportedAlgorithm = "UNSUPPORTED_ALGORITHM"
	ErrCodeUnsupportedKeyType   = "UNSUPPORTED_KEY_TYPE"
	ErrCodeServerError          = "SERVER_ERROR"
	ErrCodeNotImplemented       = "NOT_IMPLEMENTED"
	ErrCodePreconditionRequired = "PRECONDITION_REQUIRED"
	ErrCodeUnsupportedMediaType = "UNSUPPORTED_MEDIA_TYPE"
)

const (
	ErrCodeTransactionNodeUnavailable = "TRANSACTION_NODE_UNAVAILABLE"
	ErrCodeTransactionExpired         = "TRANSACTION_EXPIRED"
	ErrCodeTransactionNotFound        = "TRANSACTION_NOT_FOUND"
	// ErrCodeTransactionTimeout is returned when the client-supplied
	// transactionTimeoutMillis expires before the first commit. Nothing is
	// committed. On multi-commit operations (chunked collections,
	// commit-before-dispatch workflows) the timeout only governs the first
	// commit — failures after that surface through the per-chunk contract.
	ErrCodeTransactionTimeout = "TRANSACTION_TIMEOUT"
	// ErrCodeTransactionBusy is returned to a callback of a transaction while
	// another callback of the same transaction is paused in a callout of its
	// own. Retryable: send it again once that callback has been answered.
	ErrCodeTransactionBusy = "TRANSACTION_BUSY"
)

const (
	ErrCodeNoComputeMemberForTag     = "NO_COMPUTE_MEMBER_FOR_TAG"
	ErrCodeDispatchForwardFailed     = "DISPATCH_FORWARD_FAILED"
	ErrCodeDispatchTimeout           = "DISPATCH_TIMEOUT"
	ErrCodeComputeMemberDisconnected = "COMPUTE_MEMBER_DISCONNECTED"
	// ErrCodeCalloutFailed is returned when a callout recorded more than one
	// failed try and nothing more could be done: every try was used, or the
	// patience or the callout's deadline ran out with tries still left. The
	// message lists the tries. Exactly one attempt is reported as that
	// attempt's own code instead — see internal/callout.attemptsFailure.
	ErrCodeCalloutFailed = "CALLOUT_FAILED"
	// ErrCodeCalloutSuperseded is returned to a compute node's callback when
	// the callout it belongs to was given to another compute node or has ended
	// while the transaction is still open. Not retryable: the compute node must
	// stop working on that request.
	ErrCodeCalloutSuperseded = "CALLOUT_SUPERSEDED"
	// ErrCodeCallbackForwardFailed is returned by the sidecar, never by a node,
	// for a callback that it could not pass on to cyoda. Retryable only when the
	// callback was not sent: past that, cyoda may have carried it out.
	ErrCodeCallbackForwardFailed = "CALLBACK_FORWARD_FAILED"
	// ErrCodeJoinedResponseTooLarge is returned to a compute node's callback
	// whose answer is larger than CYODA_CALLOUT_JOINED_RESPONSE_MAX_BYTES. The
	// answer is held in memory while the transaction's gate is held, so the
	// owner's next move waits behind it. Not retryable: the same callback
	// answers the same bytes again — the caller pages the read instead.
	ErrCodeJoinedResponseTooLarge = "JOINED_RESPONSE_TOO_LARGE"
	// ErrCodeTooManyJoinedRequests is returned to a compute node's callback
	// when CYODA_CALLOUT_JOINED_MAX_WAITERS callbacks are already queued for
	// its transaction. Callbacks of one transaction are served one at a time,
	// so the queue is bounded rather than each waiting callback holding its
	// request for the life of the callout. Retryable: the queue drains as the
	// callbacks ahead of it finish.
	ErrCodeTooManyJoinedRequests = "TOO_MANY_JOINED_REQUESTS"
	// ErrCodeCommitInJoinedTransaction is returned to a compute node's
	// callback whose workflow reaches a COMMIT_BEFORE_DISPATCH processor. That
	// processor commits the transaction it runs in, and a callback's
	// transaction is the one it joined: only the operation that began it
	// commits it. Refused before that transaction is flushed or committed and
	// before the processor is dispatched. Not retryable: the same
	// callback reaches the same processor again.
	ErrCodeCommitInJoinedTransaction = "COMMIT_IN_JOINED_TRANSACTION"
	// ErrCodeModelAdminInJoinedTransaction is returned to a request that
	// carries a transaction token and would change a model or its workflows:
	// import, lock, unlock, change level, unique keys, delete, workflow
	// import. Model and workflow administration never runs inside a
	// transaction, so the request is refused before the token is verified,
	// before any transaction lock is taken and before anything is read or
	// written. Not retryable: make the request without the token.
	ErrCodeModelAdminInJoinedTransaction = "MODEL_ADMIN_IN_JOINED_TRANSACTION"
)

const (
	ErrCodeSearchJobNotFound        = "SEARCH_JOB_NOT_FOUND"
	ErrCodeSearchJobAlreadyTerminal = "SEARCH_JOB_ALREADY_TERMINAL"
	ErrCodeSearchResultLimit        = "SEARCH_RESULT_LIMIT"
	// ErrCodeConditionTypeMismatch is returned when a condition's operand has
	// no type among the field's declared DataTypes that the operator applies
	// to. An operand's type is that of its JSON kind: a number has the
	// numeric types, a boolean BOOLEAN, and a string the date or time type it
	// is written in, else STRING; a text operator's operand needs STRING
	// (e.g. EQUALS "7" or CONTAINS "a" against a DOUBLE field, EQUALS 5 on
	// state). Equivalent to Cloud's InvalidTypesInClientConditionException
	// for the operand case.
	ErrCodeConditionTypeMismatch = "CONDITION_TYPE_MISMATCH"
	// ErrCodeInvalidCondition is returned when a request body condition
	// (QueryConditionDto) cannot be parsed, fails a structural or operand
	// shape check, or carries a number too large to read. Non-retryable:
	// the client must fix the malformed condition.
	ErrCodeInvalidCondition = "INVALID_CONDITION"
	// ErrCodeSearchTimeout is returned when the client-supplied
	// timeoutMillis expires before the search result set was collected. No
	// partial results are returned.
	ErrCodeSearchTimeout = "SEARCH_TIMEOUT"
	// ErrCodeSearchQueueFull is returned when an async-search submission is
	// refused for capacity — either the node's own bounds are exhausted
	// (CYODA_SEARCH_ASYNC_WORKERS workers and CYODA_SEARCH_ASYNC_QUEUE queue
	// slots both full) or the submitting tenant already holds its share of
	// this node (CYODA_SEARCH_ASYNC_MAX_PER_TENANT). One code for both: the
	// caller's action is identical, and which bound bit is operator
	// information. Retryable: capacity frees as in-flight jobs complete.
	ErrCodeSearchQueueFull = "SEARCH_QUEUE_FULL"
	// ErrCodePointInTimeAfterConsistencyTime is returned when a read's
	// pointInTime is later than the consistency time: an answer at that
	// instant could still change. 400, not retryable as sent; the
	// problem's properties.consistencyTime carries the current consistency
	// time, at or before which the read is served.
	ErrCodePointInTimeAfterConsistencyTime = "POINT_IN_TIME_AFTER_CONSISTENCY_TIME"
	// ErrCodeConsistencyTimeUnavailable is returned when the store could not
	// certify a consistency time within its wait budget, typically because a
	// save of the tenant is held in its commit phase. 503, retryable.
	ErrCodeConsistencyTimeUnavailable = "CONSISTENCY_TIME_UNAVAILABLE"
	// ErrCodeClockControlDisabled is returned by POST /platform/clock on a
	// node not started with clock control enabled. 403, not retryable.
	ErrCodeClockControlDisabled = "CLOCK_CONTROL_DISABLED"
	// ErrCodeClockBeforeRecordedTime is returned by POST /platform/clock when
	// the requested time is earlier than the latest time the store has
	// recorded. 409, not retryable as sent; the clock is unchanged.
	ErrCodeClockBeforeRecordedTime = "CLOCK_BEFORE_RECORDED_TIME"
	// ErrCodeClockNotConfirmed is returned by POST /platform/clock when a node
	// of the cluster did not confirm the change or a move's step. 503, not
	// retryable; nothing is rolled back.
	ErrCodeClockNotConfirmed = "CLOCK_NOT_CONFIRMED"
	// ErrCodeServerBusy is returned when the node has no capacity left for
	// the bounded work a request needs within the wait — today, a
	// client-secret hash on POST /clients or PUT /clients/{clientId}/secret
	// with every CYODA_IAM_TOKEN_MAX_CONCURRENT_SECRET_CHECKS slot taken.
	// Nothing was written. 503 with Retry-After. Retryable.
	ErrCodeServerBusy = "SERVER_BUSY"
)

// Grouped statistics — POST /api/entity/stats/{entityName}/{modelVersion}/query.
// Every code here is raised by that endpoint only, and none is retryable: each
// one names something the request itself has to change (or, for the last two,
// something only an operator can change).
const (
	// ErrCodeMalformedRequest is returned when the grouped-stats request body
	// cannot be read, is not valid JSON, or carries a top-level field the
	// request shape does not define — decoding is strict, so a typo'd
	// `agregations` is rejected rather than silently ignored. A `pointInTime`
	// that is not RFC 3339 also lands here, because it fails while the body is
	// being decoded. 400, non-retryable. Distinct from ErrCodeBadRequest,
	// which this endpoint uses for a body over the 10 MiB ceiling (413).
	ErrCodeMalformedRequest = "MALFORMED_REQUEST"
	// ErrCodeMissingGroupBy is returned when `groupBy` is absent or an empty
	// array. At least one dimension is required — there is no "group by
	// nothing" reading of the request. 400, non-retryable.
	ErrCodeMissingGroupBy = "MISSING_GROUP_BY"
	// ErrCodeDuplicateGroupBy is returned when two `groupBy` entries name the
	// same dimension (the reserved `state` token twice, or the same path
	// twice). 400, non-retryable.
	ErrCodeDuplicateGroupBy = "DUPLICATE_GROUP_BY"
	// ErrCodeInvalidGroupByPath is returned when a `groupBy` entry is neither
	// the reserved `state` token nor a scalar JSONPath within the wire grammar
	// (search.ValidateScalarJSONPath): the `$.` leader is required and array
	// subscripts/projections are rejected, because the entry must denote a
	// single scalar — or when the model declares the path only as an object
	// or an array, or only as null, so it holds no value to group by.
	// 400, non-retryable.
	ErrCodeInvalidGroupByPath = "INVALID_GROUP_BY_PATH"
	// ErrCodeInvalidAggregationOp is returned when an aggregation `op` is not
	// one of sum, avg, min, max, stdev. 400, non-retryable.
	ErrCodeInvalidAggregationOp = "INVALID_AGGREGATION_OP"
	// ErrCodeInvalidAggregationField is returned when an aggregation `field`
	// is outside the same scalar JSONPath grammar ErrCodeInvalidGroupByPath
	// enforces, or when the field declares no numeric type and so holds no
	// number to aggregate. The `state` token is groupBy-only, so it is
	// rejected here as a path missing its leader. 400, non-retryable.
	ErrCodeInvalidAggregationField = "INVALID_AGGREGATION_FIELD"
	// ErrCodeDuplicateAggregationAlias is returned when two aggregations over
	// different (op, field) pairs resolve to the same response key — whether
	// both aliases were explicit, or a synthesized `<op>_<field>` collided
	// with an explicit one. Repeats of the SAME (op, field) pair are deduped
	// silently and do not raise this. 400, non-retryable.
	ErrCodeDuplicateAggregationAlias = "DUPLICATE_AGGREGATION_ALIAS"
	// ErrCodeInvalidLimit is returned when `limit` is present and is either
	// non-positive or greater than CYODA_STATS_GROUP_MAX. The request is
	// rejected up front rather than clamped. 400, non-retryable.
	ErrCodeInvalidLimit = "INVALID_LIMIT"
	// ErrCodeGroupCardinalityExceeded is returned when the query produces more
	// distinct group keys than CYODA_STATS_GROUP_MAX allows, on either the
	// pushdown or the streaming path. No partial result is returned. 422,
	// non-retryable as sent: narrow the condition, drop a groupBy dimension,
	// or raise the ceiling.
	ErrCodeGroupCardinalityExceeded = "GROUP_CARDINALITY_EXCEEDED"
)

// Composite unique-key errors
const (
	// ErrCodeUniqueViolation is returned when a save would duplicate a
	// declared composite unique key. Non-retryable: the client must change
	// the entity's key fields before retrying.
	ErrCodeUniqueViolation = "UNIQUE_VIOLATION"
	// ErrCodeInvalidUniqueKey is returned when the engine cannot compute a
	// complete unique claim because a required key field is null or
	// otherwise unusable. Non-retryable: the client must supply valid
	// values for all declared key fields.
	ErrCodeInvalidUniqueKey = "INVALID_UNIQUE_KEY"
	// ErrCodeCompositeKeyUnsupported is returned when a request references
	// a composite unique-key operation that the active storage backend does
	// not support.
	ErrCodeCompositeKeyUnsupported = "COMPOSITE_KEY_UNSUPPORTED"
	// ErrCodeInvalidUniqueKeyDefinition is returned when a model's
	// UniqueKey definition is structurally invalid (e.g. empty field list,
	// unknown field path, or duplicate key name).
	ErrCodeInvalidUniqueKeyDefinition = "INVALID_UNIQUE_KEY_DEFINITION"
)

// Batched conditional delete
const (
	// ErrCodeDeleteNotConverged is returned when a batched delete
	// (transactionSize set, no pointInTime) used up its selection-cycle
	// budget without the matching set ever running dry — entities matching
	// the condition are being created at least as fast as they are removed.
	// Batches committed before the failure stay durable; the response fails
	// closed rather than reporting a partial pass as the complete requested
	// set. Retryable: the condition clears as soon as the concurrent writers
	// stop. Distinct from ErrCodeConflict, which is entity-level optimistic
	// concurrency (a version guard lost its race) and has a different remedy.
	ErrCodeDeleteNotConverged = "DELETE_NOT_CONVERGED"
)

// Help subsystem
const (
	ErrCodeHelpTopicNotFound = "HELP_TOPIC_NOT_FOUND"
)

// Scheduled transition Function callouts
const (
	// ErrCodeScheduleFunctionInvalidResult is returned when a scheduled
	// transition's arm-time Function callout completes but its result
	// cannot be interpreted as a Schedule (wrong resultKind, or a
	// malformed/ambiguous fireAt/fireAfterMs/expireAt/expireAfterMs
	// payload). Non-retryable: the compute node's implementation must be
	// fixed. Internal (500 + ticket) because the caller supplied a valid
	// transition; the failure is in the compute node's response.
	ErrCodeScheduleFunctionInvalidResult = "SCHEDULE_FUNCTION_INVALID_RESULT"
)

// Token-validation failures (audience mismatch, claims invalid, iat
// pre-transition, KID unknown, JWKS unavailable during key resolution) carry
// no precise per-cause code. The bearer-auth middleware uniformly returns a
// problem-detail body with code UNAUTHORIZED and no per-cause distinction; a
// precise code would enumerate audience / kid / claim-shape recognition to an
// unauthenticated caller.
//
// The per-cause diagnostic path is the server-side log stream.

// knownErrorCodes is every error code this build defines. It exists because an
// error code is part of the contract a client reads: a code arriving from
// outside this process — a peer node classifying a failure it handled — must be
// recognised before it is passed on, or one process's vocabulary becomes
// another's. Kept exactly in step with the constants above by
// TestKnownErrorCode_IsExactlyWhatThisFileDefines.
var knownErrorCodes = map[string]struct{}{
	ErrCodeBadRequest:                       {},
	ErrCodeCallbackForwardFailed:            {},
	ErrCodeCalloutFailed:                    {},
	ErrCodeCalloutSuperseded:                {},
	ErrCodeCommitInJoinedTransaction:        {},
	ErrCodeModelAdminInJoinedTransaction:    {},
	ErrCodeCompositeKeyUnsupported:          {},
	ErrCodeComputeMemberDisconnected:        {},
	ErrCodeConditionTypeMismatch:            {},
	ErrCodeClockBeforeRecordedTime:          {},
	ErrCodeClockControlDisabled:             {},
	ErrCodeClockNotConfirmed:                {},
	ErrCodeConflict:                         {},
	ErrCodeConsistencyTimeUnavailable:       {},
	ErrCodeDeleteNotConverged:               {},
	ErrCodeDispatchForwardFailed:            {},
	ErrCodeDispatchTimeout:                  {},
	ErrCodeDuplicateAggregationAlias:        {},
	ErrCodeDuplicateGroupBy:                 {},
	ErrCodeEntityModelMismatch:              {},
	ErrCodeEntityModified:                   {},
	ErrCodeEntityNotFound:                   {},
	ErrCodeEpochMismatch:                    {},
	ErrCodeFeatureDisabled:                  {},
	ErrCodeForbidden:                        {},
	ErrCodeGroupCardinalityExceeded:         {},
	ErrCodeHelpTopicNotFound:                {},
	ErrCodeIncompatibleType:                 {},
	ErrCodeInvalidAggregationField:          {},
	ErrCodeInvalidAggregationOp:             {},
	ErrCodeInvalidChangeLevel:               {},
	ErrCodeInvalidCondition:                 {},
	ErrCodeInvalidFieldPath:                 {},
	ErrCodeInvalidGroupByPath:               {},
	ErrCodeInvalidLimit:                     {},
	ErrCodeInvalidUniqueKey:                 {},
	ErrCodeInvalidUniqueKeyDefinition:       {},
	ErrCodeJoinedResponseTooLarge:           {},
	ErrCodeKeypairNotFound:                  {},
	ErrCodeM2MClientCapReached:              {},
	ErrCodeM2MClientExists:                  {},
	ErrCodeM2MClientNotFound:                {},
	ErrCodeMalformedRequest:                 {},
	ErrCodeMissingGroupBy:                   {},
	ErrCodeModelAlreadyLocked:               {},
	ErrCodeModelAlreadyUnlocked:             {},
	ErrCodeModelHasEntities:                 {},
	ErrCodeModelNotFound:                    {},
	ErrCodeModelNotLocked:                   {},
	ErrCodeNoComputeMemberForTag:            {},
	ErrCodeNotImplemented:                   {},
	ErrCodePointInTimeAfterConsistencyTime:  {},
	ErrCodePreconditionRequired:             {},
	ErrCodeScheduleFunctionInvalidResult:    {},
	ErrCodeSearchJobAlreadyTerminal:         {},
	ErrCodeSearchJobNotFound:                {},
	ErrCodeSearchQueueFull:                  {},
	ErrCodeSearchResultLimit:                {},
	ErrCodeSearchTimeout:                    {},
	ErrCodeServerBusy:                       {},
	ErrCodeServerError:                      {},
	ErrCodeStorageUnavailable:               {},
	ErrCodeTooManyJoinedRequests:            {},
	ErrCodeTransactionExpired:               {},
	ErrCodeTransactionNodeUnavailable:       {},
	ErrCodeTransactionNotFound:              {},
	ErrCodeTransactionBusy:                  {},
	ErrCodeTransactionTimeout:               {},
	ErrCodeTransitionNotFound:               {},
	ErrCodeTrustedKeyCapReached:             {},
	ErrCodeTrustedKeyNotFound:               {},
	ErrCodeUnauthorized:                     {},
	ErrCodeUniqueViolation:                  {},
	ErrCodeUnsupportedAlgorithm:             {},
	ErrCodeUnsupportedKeyType:               {},
	ErrCodeUnsupportedMediaType:             {},
	ErrCodeValidationFailed:                 {},
	ErrCodeWorkflowFailed:                   {},
	ErrCodeWorkflowNotFound:                 {},
	ErrCodeWorkflowSchemaVersionUnsupported: {},
}

// KnownErrorCode reports whether code is an error code this build defines.
func KnownErrorCode(code string) bool {
	_, ok := knownErrorCodes[code]
	return ok
}
