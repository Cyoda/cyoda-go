package parity

import "testing"

// allTests holds 313 scenarios in this package: the entries of its literal
// below, and those that files of this package add with Register from init()
// (callback_txjoin_conflict.go,
// schema_extension_contract.go).
// TestParityScenarioCount (registry_count_test.go) checks the number: change
// it there and here in the change that adds or removes a scenario. The
// scenarios cover model and workflow import and export, entity CRUD and
// paging, bi-temporal reads, audit and history, tenant isolation, messaging,
// search (operators, paths, temporal filters, sort, negation, grouped
// statistics), workflows with processors and criteria, compute-node callbacks
// and callout failover, callouts to the operator's endpoints, schema
// extensions and type admission, entity PATCH, composite unique keys,
// attribution and on-behalf-of writes, scheduled tasks, signing keys, M2M
// clients, trusted keys and the token exchange.
//
// The packages e2e/parity/externalapi, e2e/parity/scheduledtransition and
// e2e/parity/scheduledfunction add further scenarios with Register; they are
// not in that number.

// NamedTest is a single parity scenario plus the name under which it
// shows up in subtest output.
type NamedTest struct {
	Name string
	Fn   func(t *testing.T, fixture BackendFixture)
}

// allTests is the canonical list of parity scenarios. Per-backend
// wrappers iterate this list and run every entry against their fixture.
//
// Adding a scenario: add one new entry here AND create the corresponding
// Run* function in a topical file (e.g. entity.go, workflow_proc.go).
// Every backend wrapper picks the new entry up automatically — there is
// no per-backend wiring to forget.
var allTests = []NamedTest{
	// Smoke test
	{"SmokeTest", RunSmokeTest},

	// Model lifecycle
	{"ModelImportAndExport", RunModelImportAndExport},
	{"ModelLockAndUnlock", RunModelLockAndUnlock},
	{"ModelListModels", RunModelListModels},
	{"ModelDelete", RunModelDelete},
	{"ModelPathEncoding", RunModelPathEncoding},
	{"UnlockWithEntities", RunUnlockWithEntities},
	{"WorkflowImportExport", RunWorkflowImportExport},
	{"WorkflowImportManualRequired", RunWorkflowImportManualRequired},
	// What import accepts and refuses in a callout's configuration, and that
	// the accepted fields survive each backend's storage.
	{"WorkflowImportCalloutRetryPolicyValidated", RunWorkflowImportCalloutRetryPolicyValidated},
	{"WorkflowImportResponseTimeoutBounded", RunWorkflowImportResponseTimeoutBounded},
	{"WorkflowCalloutFieldsRoundTrip", RunWorkflowCalloutFieldsRoundTrip},
	{"WorkflowAttachEntityFalseSurvivesReimport", RunWorkflowAttachEntityFalseSurvivesReimport},
	{"WorkflowAnnotationsRoundTrip", RunWorkflowAnnotationsRoundTrip},
	{"WorkflowProcCriterionAnnotationsRoundTrip", RunWorkflowProcCriterionAnnotationsRoundTrip},
	{"WorkflowProcAttachEntityDefaultRoundTrip", RunWorkflowProcAttachEntityDefaultRoundTrip},

	// Entity CRUD
	{"EntityCreateAndGet", RunEntityCreateAndGet},
	{"EntityNulPayloadRejected", RunEntityNulPayloadRejected},
	{"EntityUnstorableTextRejected", RunEntityUnstorableTextRejected},
	{"EntityEmptyDocumentRoundTrips", RunEntityEmptyDocumentRoundTrips},
	{"EntityNumberOutOfRangeRejected", RunEntityNumberOutOfRangeRejected},
	{"EntityDuplicateKeysRejected", RunEntityDuplicateKeysRejected},
	{"EntityDelete", RunEntityDelete},
	{"EntityDeleteAllPointInTime", RunEntityDeleteAllPointInTime},
	{"EntityDeleteAllVerbose", RunEntityDeleteAllVerbose},
	{"EntityListByModel", RunEntityListByModel},
	{"EntityMetaShape", RunEntityMetaShape},
	{"GetAllEntitiesAsAt", RunGetAllEntitiesAsAt},
	// GetPage paging contract: determinism, page0++page1 ==
	// double-wide page, and set-equality with the full model — deliberately
	// NOT a specific cross-engine id sequence, since GetPage's canonical
	// order is per-engine (documented on spi.EntityStore.GetPage).
	{"ListEntitiesPagingConsistency", RunListEntitiesPagingConsistency},
	{"EntityConditionalDeleteInTx", RunEntityConditionalDeleteInTx},
	{"EntityUpdateCollectionHappyPath", RunEntityUpdateCollectionHappyPath},
	{"EntityUpdateCollectionRollback", RunEntityUpdateCollectionRollback},

	// Bi-temporal reads
	{"TemporalPointInTimeRetrieval", RunTemporalPointInTimeRetrieval},
	{"TemporalGetAsAtPopulatesFullMeta", RunTemporalGetAsAtPopulatesFullMeta},
	{"PITBoundaryExactT", RunPITBoundaryExactT},
	{"PITDeletedSinceInstant", RunPITDeletedSinceInstant},
	{"PITCreatedAfterInstant", RunPITCreatedAfterInstant},

	// Audit
	{"AuditEntityHistory", RunAuditEntityHistory},
	{"AuditWorkflowEvents", RunAuditWorkflowEvents},
	{"AuditPostTxIdMatchesWorkflowFinished", RunAuditPostTxIdMatchesWorkflowFinished},
	{"AuditCommitInstantSharedWithVersionHistory", RunAuditCommitInstantSharedWithVersionHistory},
	{"AuditIdentityJoinedSaves", RunAuditIdentityJoinedSaves},
	{"AuditOBOIdentity", RunAuditOBOIdentity},
	{"AuditCursorWalkOverTie", RunAuditCursorWalkOverTie},
	{"AuditFinishedEventIDMatchesSearch", RunAuditFinishedEventIDMatchesSearch},
	{"AuditFinishedEventIsLatestOfTransaction", RunAuditFinishedEventIsLatestOfTransaction},
	{"AuditCreateEventData", RunAuditCreateEventData},
	{"AuditFinishAllCriteriaRejected", RunAuditFinishAllCriteriaRejected},
	{"AuditDataEventTypeMatchesOuter", RunAuditDataEventTypeMatchesOuter},
	// A COMMIT_BEFORE_DISPATCH processor that fails after its segment boundary
	// committed still has its result in the trail.
	{"AuditCBDFailedProcessorRecorded", RunAuditCBDFailedProcessorRecorded},

	// History reads: getEntityChangesMetadata's
	// newest-first/Version-DESC-tiebreak/tombstone-HasEntity contract and
	// getOneEntity's by-transaction lookup, both backed by
	// spi.EntityStore.GetVersionMetadata / GetVersionByTransaction.
	{"HistoryReadsChangesMetadataAndTransactionLookup", RunHistoryReadsChangesMetadataAndTransactionLookup},
	// One version per entity per transaction, seen through /changes, and the
	// by-transaction read: X's final entity once X commits, 404 before,
	// inside X too.
	{"HistoryOneVersionPerTransaction", RunHistoryOneVersionPerTransaction},
	// Each version records the transition its request named, on /changes
	// and on the EntityChange audit events; none on a DELETE.
	{"HistoryTransitionPerVersion", RunHistoryTransitionPerVersion},
	// A criterion on transitionForLatestSave sees the start version's name:
	// create, named update, loopback update, scheduled firing.
	{"CriterionSeesStartVersionTransition", RunCriterionSeesStartVersionTransition},

	// Tenant isolation
	{"TenantIsolationEntities", RunTenantIsolationEntities},
	{"TenantIsolationModels", RunTenantIsolationModels},
	// v0.6.3 — temporal-query tenant isolation (existence-oracle pinning;
	// companions to the tenant-isolation helpers). Structurally guaranteed today;
	// pinned here so a future refactor cannot silently regress.
	{"TenantIsolationTransactionIDInvisible", RunTenantIsolationTransactionIDInvisible},
	{"TenantIsolationTransitionsTransactionIDRejected", RunTenantIsolationTransitionsTransactionIDRejected},
	{"TenantIsolationPointInTimeInvisible", RunTenantIsolationPointInTimeInvisible},
	{"TenantIsolationChangesAtPITInvisible", RunTenantIsolationChangesAtPITInvisible},
	{"TenantIsolationWorkflowFinishedInvisible", RunTenantIsolationWorkflowFinishedInvisible},

	// Messaging
	{"MessageCreateAndGet", RunMessageCreateAndGet},
	{"MessageDelete", RunMessageDelete},
	{"MessageLargePayload", RunMessageLargePayload},
	// A batch delete naming an absent id alongside a present one still
	// succeeds and deletes the present one (storage-SPI absent-key Delete
	// contract).
	{"MessageDeleteBatchWithAbsentID", RunMessageDeleteBatchWithAbsentID},

	// Edge message — flat metaData round-trip
	{"MessageRoundTrip", RunMessageRoundTrip},

	// Schema symmetry
	{"DeepSchemaSymmetry", RunDeepSchemaSymmetry},

	// Empty tenant + search consistency
	{"EmptyTenantOperations", RunEmptyTenantOperations},
	{"SearchIndexImmediateConsistency", RunSearchIndexImmediateConsistency},

	// Workflow, processors and criteria
	{"WorkflowProcessorChainOnCreation", RunWorkflowProcessorChainOnCreation},
	{"WorkflowCriteriaMatch", RunWorkflowCriteriaMatch},
	{"WorkflowCriteriaNoMatch", RunWorkflowCriteriaNoMatch},
	{"WorkflowMultiStateCascade", RunWorkflowMultiStateCascade},
	{"WorkflowManualTransition", RunWorkflowManualTransition},

	// Search
	{"SearchSimpleCondition", RunSearchSimpleCondition},
	{"SearchFunctionCondition400", RunSearchFunctionCondition400},
	{"SearchFunctionConditionNestedInGroup400", RunSearchFunctionConditionNestedInGroup400},
	{"SearchBoolCondition", RunSearchBoolCondition},
	{"SearchLifecycleCondition", RunSearchLifecycleCondition},
	{"SearchGroupCondition", RunSearchGroupCondition},
	{"SearchNoMatches", RunSearchNoMatches},
	{"SearchAfterUpdate", RunSearchAfterUpdate},
	{"SearchPointInTime", RunSearchPointInTime},
	{"SearchDirectBoundedOrFail", RunSearchDirectBoundedOrFail},

	// Temporal search filters — chronological date-typed meta
	// compare + meta-vocabulary reconciliation, cross-backend.
	{"SearchTemporalCreationDate", RunSearchTemporalCreationDate},
	{"SearchTemporalLastUpdateTime", RunSearchTemporalLastUpdateTime},
	{"SearchUnknownMetaField400", RunSearchUnknownMetaField400},

	// Field-path spelling and resolution. A jsonPath is JSON Path
	// nomenclature — the "$." leader is required on every path surface a
	// request carries — while an array-subscripted path stays served by the
	// in-memory fallback; and the storage layer's own _meta block is not
	// addressable as entity data. All were backend-visible, so all belong
	// here rather than in a single-backend test.
	{"SearchPathRequiresJSONPathLeader", RunSearchPathRequiresJSONPathLeader},
	{"SearchArraySubscriptPathStillServed", RunSearchArraySubscriptPathStillServed},
	{"SearchPathTypeMismatch400", RunSearchPathTypeMismatch400},
	// An operator that does not apply to the field's type — a string or pattern
	// operator on a non-text field, an ordering operator on a boolean — is
	// refused, not answered with an empty (or, negated, a full) result set.
	{"SearchTextOperatorOnNonTextField400", RunSearchTextOperatorOnNonTextField400},
	{"SearchOrderingOperatorOnUnorderedField400", RunSearchOrderingOperatorOnUnorderedField400},
	// The same grammar governs a workflow/transition criterion, enforced at
	// workflow import; and a path addressing one array element by position
	// resolves to that element on every surface. Both are per-backend claims:
	// a criterion is stored per backend and re-read on every write, and which
	// plan a subscripted query takes differs per backend.
	{"WorkflowCriterionPathRequiresJSONPathLeader", RunWorkflowCriterionPathRequiresJSONPathLeader},
	{"PositionalSubscriptPathResolves", RunPositionalSubscriptPathResolves},
	// ...and a path whose LAST hop is a wildcard addresses the array's
	// ELEMENTS, not its length, on both surfaces.
	{"SearchTrailingWildcardPathResolves", RunSearchTrailingWildcardPathResolves},
	{"GroupedStatsPathRequiresJSONPathLeader", RunGroupedStatsPathRequiresJSONPathLeader},
	{"SearchMetaBlockNotMatchableAsDataPath", RunSearchMetaBlockNotMatchableAsDataPath},
	{"EntityDataFieldNamedMetaRoundTrips", RunEntityDataFieldNamedMetaRoundTrips},
	{"SearchDataPathUnderMeta", RunSearchDataPathUnderMeta},
	{"SearchLifecycleBesideDataMetaFields", RunSearchLifecycleBesideDataMetaFields},
	{"GetEntityAtAfterDelete", RunGetEntityAtAfterDelete},
	{"SearchStringMetaVocabulary", RunSearchStringMetaVocabulary},
	{"SearchBetweenArity400", RunSearchBetweenArity400},
	// Group-identity contract: an explicit empty AND matches everything, an
	// explicit empty OR matches nothing — standalone and nested. A SQL planner
	// that pushed a childless OR as an empty WHERE fragment would flip "match
	// nothing" into "match everything".
	{"SearchEmptyGroupIdentities", RunSearchEmptyGroupIdentities},
	// Type-directed contract: a scalar comparison on a PURE-container path (a
	// known structural interior with substructure but no scalar observation)
	// is rejected with HTTP 400 INVALID_FIELD_PATH uniformly across backends —
	// it fails closed, never answering a silent empty result.
	{"SearchScalarOnContainerPath400", RunSearchScalarOnContainerPath400},

	// Path grammar — addressing rules (docs/cloud-parity/path-grammar.md
	// §§3-5, 8). ArrayClausePositional: an "array" clause's positional leaf
	// resolves to an index, never to a DOTTED numeric segment, which is a
	// field name — a backend that resolved it to the dotted form would miss
	// the element where the others match it. Only a scenario
	// asserting an exact count across all three backends catches that
	// asymmetry. PathAddressingByDeclaredShape and PathVacuity are the
	// union rule and the presence/nullness table, which apply to the array
	// clause's desugared form the same as to every other path.
	{"ArrayClausePositional", RunArrayClausePositional},
	// ArrayClauseOperator: the clause's operatorType applies at every tested
	// position, pushed down, in memory (inside NOT) and through async search.
	{"ArrayClauseOperator", RunArrayClauseOperator},
	{"SearchLargeCondition", RunSearchLargeCondition},
	{"PathAddressingByDeclaredShape", RunPathAddressingByDeclaredShape},
	{"PathVacuity", RunPathVacuity},

	// Workflow selection. Selection applies on every
	// engine door, so the post-creation doors are pinned alongside creation.
	{"WorkflowCriteriaSelectingWorkflow", RunWorkflowCriteriaSelectingWorkflow},
	{"WorkflowSelectionAfterCreation", RunWorkflowSelectionAfterCreation},

	// Distributed-safety contracts
	{"ConcurrentConflictingUpdate", RunConcurrentConflictingUpdate},
	{"ConcurrentTransitionsDifferentEntities", RunConcurrentTransitionsDifferentEntities},

	// Compute-node callback transaction-join — backend-agnostic join
	// invariants driven through the callback-capable compute-test-client.
	// Concurrency/torn-write cases are intentionally NOT here (isolated e2e).
	{"CallbackTxJoin_SyncWriteAtomic", RunCallbackSyncWriteAtomic},
	{"CallbackTxJoin_SyncReadYourWrites", RunCallbackSyncReadYourWrites},
	{"CallbackTxJoin_GRPCSearchReadYourWrites", RunCallbackGRPCSearchReadYourWrites},
	{"CallbackTxJoin_CriteriaReadYourWrites", RunCallbackCriteriaReadYourWrites},
	{"CallbackTxJoin_IfMatchUpdate", RunCallbackIfMatchUpdate},
	{"CallbackTxJoin_EmptyTokenStandalone", RunCallbackEmptyTokenStandalone},
	{"CallbackTxJoin_CBDPostJoinsTxPost", RunCallback_CBDPostJoinsTxPost},
	{"CallbackTxJoin_AsyncNewTxDiscardOnFailure", RunCallback_AsyncNewTxDiscardOnFailure},
	{"CallbackTxJoin_PITCommittedOnly", RunPITCommittedOnlyInJoinedTx},
	// A callout under the token reads its anchor as the workflow has it.
	{"CallbackReadCurrent_UpdateSync", RunCallbackReadCurrent_UpdateSync},
	{"CallbackReadCurrent_CreateSync", RunCallbackReadCurrent_CreateSync},
	{"CallbackReadCurrent_FunctionCriterion", RunCallbackReadCurrent_FunctionCriterion},
	{"CallbackPayloadTxID_IdenticalUpdate", RunCallbackPayloadTxID_IdenticalUpdate},
	{"ConsistencyTime_Endpoint", RunConsistencyTimeEndpoint},
	{"ConsistencyTime_FenceRefusesLater", RunConsistencyTimeFenceRefuses},
	{"ConsistencyTime_ReadAtCServed", RunConsistencyTimeReadAtC},
	{"ConsistencyTime_AsyncDefaultIncludesConfirmedSaves", RunConsistencyTimeAsyncDefault},
	{"ConsistencyTime_StatsHonourPointInTime", RunConsistencyTimeStatsAsAt},
	{"CallbackTxJoin_CommitBeforeDispatchRefused", RunCallbackJoinedCommitBeforeDispatchRefused},

	// Callback scopes — a joined request is all-or-nothing, the same on every
	// backend. Sequential shapes only; races are isolated e2e.
	{"CallbackScope_FailedJoinedWriteHandledByProcessor", RunCallbackScope_FailedJoinedWriteHandledByProcessor},
	{"CallbackScope_RetryableFailureRetriedInTx", RunCallbackScope_RetryableFailureRetriedInTx},
	{"CallbackScope_FailedReadKeepsTx", RunCallbackScope_FailedReadKeepsTx},
	{"CallbackScope_AsyncNewTxFailedCallbackWriteHandled", RunCallbackScope_AsyncNewTxFailedCallbackWriteHandled},
	{"CallbackScope_MessageOutsideTx", RunCallbackScope_MessageOutsideTx},

	// Compute-client capability self-tests: a fixture that can start further
	// compute clients proves it here; one that cannot skips.
	{"ComputeClientJoinServeLeave", RunComputeClientJoinServeLeave},
	{"ComputeClientBehaviours", RunComputeClientBehaviours},

	// Callout failover: what ends a callout and what the client is told. Each
	// case starts its own compute clients under a fresh tenant; a fixture that
	// cannot start them skips.
	{"CalloutNoAnswerNotIdempotentStops", RunCalloutNoAnswerNotIdempotentStops},
	{"CalloutCriterionFailsOver", RunCalloutCriterionFailsOver},
	{"CalloutFunctionFailsOver", RunCalloutFunctionFailsOver},
	{"CalloutMemberFailedStops", RunCalloutMemberFailedStops},
	{"CalloutRetryPolicyNoneOneTry", RunCalloutRetryPolicyNoneOneTry},
	{"CalloutEveryTryUsed", RunCalloutEveryTryUsed},

	// Callouts to an address of the operator's list, where a sidecar gives them
	// to a web service. Each scenario has a fresh stack of its own
	// (FreshStackFixture); skipped on a fixture without it.
	{"EndpointCalloutKinds", RunEndpointCalloutKinds},
	{"EndpointCallbacks", RunEndpointCallbacks},
	{"EndpointRetryRule", RunEndpointRetryRule},

	// Function conditions in criteria groups and the function pre-check: the
	// stop rule, workflow selection and the manual refusal message. Each case
	// starts its own compute client under a fresh tenant; a fixture that
	// cannot start one skips.
	{"CriterionFunction_GroupStopRule", RunCriterionFunction_GroupStopRule},
	{"CriterionFunction_SelectionPreCheck", RunCriterionFunction_SelectionPreCheck},
	{"CriterionFunction_SelectionGroup", RunCriterionFunction_SelectionGroup},
	{"CriterionFunction_ManualRefusedReason", RunCriterionFunction_ManualRefusedReason},
	{"CriterionFunction_AuditKeepsPreCheckNumbers", RunCriterionFunction_AuditKeepsPreCheckNumbers},

	// A.1 — numeric classifier parity (HTTP round-trip)
	{"NumericClassification18DigitDecimal", RunNumericClassification18DigitDecimal},
	{"NumericClassification20DigitDecimal", RunNumericClassification20DigitDecimal},
	{"NumericClassificationLargeInteger", RunNumericClassificationLargeInteger},
	{"NumericClassificationIntegerSchemaAcceptsInteger", RunNumericClassificationIntegerSchemaAcceptsInteger},
	{"NumericClassificationIntegerSchemaRejectsDecimal", RunNumericClassificationIntegerSchemaRejectsDecimal},
	{"NumericClassificationDoubleSchemaAcceptsWholeNumber", RunNumericClassificationDoubleSchemaAcceptsWholeNumber},

	// Schema extensions — sequential fold across requests
	{"SchemaExtensionsSequentialFoldAcrossRequests", RunSchemaExtensionsSequentialFoldAcrossRequests},
	{"SchemaExtensionCrossBackendByteIdentity", RunSchemaExtensionCrossBackendByteIdentity},
	{"SchemaExtensionAtomicRejection", RunSchemaExtensionAtomicRejection},
	{"SchemaExtensionConcurrentConvergence", RunSchemaExtensionConcurrentConvergence},
	{"SchemaExtensionLocalCacheInvalidationOnCommit", RunSchemaExtensionLocalCacheInvalidationOnCommit},
	{"SchemaExtensionByteIdentityProperty", RunSchemaExtensionByteIdentityProperty},
	{"SchemaNumericFoldCarveout", RunSchemaNumericFoldCarveout},
	{"SchemaExtensionSurvivesUnlockAndReimport", RunSchemaExtensionSurvivesUnlockAndReimport},
	{"SchemaExtensionDoesNotOutliveModel", RunSchemaExtensionDoesNotOutliveModel},

	// Type admission (design §4-9): one traversal judging each value against
	// the stored model, rather than converting the document to a throwaway
	// model and comparing labels. See type_admission.go.
	{"TypeAdmissionHeldValueUnchanged", RunTypeAdmissionHeldValueUnchanged},
	{"TypeAdmissionHeldThenFound", RunTypeAdmissionHeldThenFound},
	{"TypeAdmissionDoubleCeiling", RunTypeAdmissionDoubleCeiling},
	{"TypeAdmissionMixedKindArray", RunTypeAdmissionMixedKindArray},
	{"TypeAdmissionSearchEqualsTrailingZeros", RunTypeAdmissionSearchEqualsTrailingZeros},
	{"TypeAdmissionRegistrationYieldsStringLocalDate", RunTypeAdmissionRegistrationYieldsStringLocalDate},
	{"TypeAdmissionStrictNeverMorePermissiveThanArrayLength", RunTypeAdmissionStrictNeverMorePermissiveThanArrayLength},
	{"TypeAdmissionLongerArrayHeldAtEveryLevel", RunTypeAdmissionLongerArrayHeldAtEveryLevel},

	{"ModelFieldNameRejected", RunModelFieldNameRejected},
	{"ModelKindEnforcementRejected", RunModelKindEnforcementRejected},
	{"ModelKindBranchExtension", RunModelKindBranchExtension},
	{"ModelSampleDataCollectionImport", RunModelSampleDataCollectionImport},

	// Entity PATCH (RFC 7386 merge-patch) — cross-backend contract matrix.
	// Normal operation.
	{"EntityPatchMergePreservesFields", RunEntityPatchMergePreservesFields},
	{"EntityPatchNullDeletesKey", RunEntityPatchNullDeletesKey},
	{"EntityPatchNestedMerge", RunEntityPatchNestedMerge},
	{"EntityPatchArrayWholesaleReplace", RunEntityPatchArrayWholesaleReplace},
	{"EntityPatchEmptyNoOp", RunEntityPatchEmptyNoOp},
	{"EntityPatchNumberFidelity", RunEntityPatchNumberFidelity},
	{"EntityPatchStarUnconditional", RunEntityPatchStarUnconditional},
	{"EntityPatchWithTransition", RunEntityPatchWithTransition},
	// Error scenarios.
	{"EntityPatchNotFound", RunEntityPatchNotFound},
	{"EntityPatchStaleTokenIs412", RunEntityPatchStaleTokenIs412},
	{"EntityPatchXMLFormatIs415", RunEntityPatchXMLFormatIs415},
	{"EntityPatchWrongContentTypeIs415", RunEntityPatchWrongContentTypeIs415},
	{"EntityPatchMissingIfMatchIs428", RunEntityPatchMissingIfMatchIs428},
	{"EntityPatchJSONPatchNotImplemented", RunEntityPatchJSONPatchNotImplemented},
	{"EntityPatchTypeMismatchIs400", RunEntityPatchTypeMismatchIs400},
	{"EntityPatchStrictRejectsUnknownField", RunEntityPatchStrictRejectsUnknownField},
	// Cross-tenant isolation.
	{"EntityPatchCrossTenantIsNotFound", RunEntityPatchCrossTenantIsNotFound},

	// Composite unique keys — cross-backend parity matrix (spec §8.3).
	// Capability gate in each scenario: SetUniqueKeysRaw on the unlocked model;
	// if status==422+COMPOSITE_KEY_UNSUPPORTED → t.Skip (commercial backend
	// safe skip). All three in-repo backends run all assertions.
	{"UniqueKeys_CreateDuplicate", RunUniqueKeys_CreateDuplicate},
	{"UniqueKeys_SoftDeleteFreesValue", RunUniqueKeys_SoftDeleteFreesValue},
	{"UniqueKeys_PartialKey", RunUniqueKeys_PartialKey},
	{"UniqueKeys_AllNullExempt", RunUniqueKeys_AllNullExempt},
	{"UniqueKeys_DeleteAllFreesValues", RunUniqueKeys_DeleteAllFreesValues},
	{"UniqueKeys_MultipleKeys", RunUniqueKeys_MultipleKeys},
	{"UniqueKeys_UpdateClearsAllKeyFields", RunUniqueKeys_UpdateClearsAllKeyFields},
	// Centerpiece: a processor rewrites the key field → enforcement is on the
	// POST-MERGE value, not the input (two distinct inputs collide → 409).
	{"UniqueKeys_ProcessorRewritesKeyField", RunUniqueKeys_ProcessorRewritesKeyField},
	// Keys checked at commit on the transaction's final entities
	// (unique_keys_commit_time.go).
	{"UniqueSwapInOneTx", RunUniqueSwapInOneTx},
	{"UniqueChainOfMoves", RunUniqueChainOfMoves},
	{"UniqueFreeAfterClaim", RunUniqueFreeAfterClaim},
	{"UniqueSameValueTwiceInTx", RunUniqueSameValueTwiceInTx},
	{"UniqueIntermediateDuplicateFixed", RunUniqueIntermediateDuplicateFixed},
	// Searches covering a unique key return what the conditions match,
	// whether or not the backend finds them through the key's claims
	// (unique_key_search.go).
	{"UniqueKeySearch_ByValue", RunUniqueKeySearch_ByValue},
	{"UniqueKeySearch_DateSpelling", RunUniqueKeySearch_DateSpelling},
	{"UniqueKeySearch_Composite", RunUniqueKeySearch_Composite},
	// Date and time values of a unique key (unique_key_values.go).
	{"UniqueKey_DateSpellingsCollide", RunUniqueKey_DateSpellingsCollide},
	{"UniqueKey_DateTypeAddedRefused", RunUniqueKey_DateTypeAddedRefused},

	// Search sort — cross-backend sort ordering contract.
	// Each scenario seeds entities, issues a sorted sync search, and asserts
	// the exact entity-id sequence.  Divergence here is a real bug in the
	// backend comparator or default-order path, not a test weakness.
	{"SearchSortDataText", RunSearchSortDataText},
	{"SearchSortDataDate", RunSearchSortDataDate},
	{"SearchSortDataNumeric", RunSearchSortDataNumeric},
	{"SearchSortDataNumericBeyondFloat", RunSearchSortDataNumericBeyondFloat},
	{"SearchSortDataBool", RunSearchSortDataBool},
	{"SearchSortMetaCreationDate", RunSearchSortMetaCreationDate},
	{"SearchSortMetaState", RunSearchSortMetaState},
	{"SearchSortMultiKeyTiebreaker", RunSearchSortMultiKeyTiebreaker},
	{"SearchSortNullsLast", RunSearchSortNullsLast},
	{"SearchSortPointInTime", RunSearchSortPointInTime},
	{"SearchSortDataFieldNamedMeta", RunSearchSortDataFieldNamedMeta},
	{"SearchNoSortDefaultOrder", RunSearchNoSortDefaultOrder},

	// Grouped statistics — cross-backend parity matrix (spec §7).
	// Each scenario asserts an OBSERVABLE response: every backend
	// (memory / sqlite / postgres / out-of-tree plugins) must produce the
	// same buckets for the same fixture corpus modulo float tolerance.
	{"GroupedStats_CountByState", RunParityGroupedStats_CountByState},
	{"GroupedStats_CountByDataField", RunParityGroupedStats_CountByDataField},
	{"GroupedStats_MultiDimGroupBy", RunParityGroupedStats_MultiDimGroupBy},
	{"GroupedStats_WithCondition", RunParityGroupedStats_WithCondition},
	{"GroupedStats_BoolCondition", RunParityGroupedStats_BoolCondition},
	{"GroupedStats_PointInTime", RunParityGroupedStats_PointInTime},
	{"GroupedStats_AggregationsTier1", RunParityGroupedStats_AggregationsTier1},
	{"GroupedStats_StdevLowVarianceHighMean", RunParityGroupedStats_StdevLowVarianceHighMean},
	{"GroupedStats_NonNumericSkipped", RunParityGroupedStats_NonNumericSkipped},
	{"GroupedStats_NonScalarCoercesToNull", RunParityGroupedStats_NonScalarCoercesToNull},
	{"GroupedStats_TypedKeys", RunParityGroupedStats_TypedKeys},
	{"GroupedStats_CardinalityExceeded", RunParityGroupedStats_CardinalityExceeded},

	// Unknown-model contract — unified 404 MODEL_NOT_FOUND (stats/audit/search slice).
	// One representative op (GET stats query) suffices: every backend must reject
	// an unknown model before doing any query work. (The GET stats endpoint runs
	// the model-existence check first; grouped-stats validates groupBy beforehand.)
	{"UnknownModel404", RunUnknownModel404},

	// Criterion rejection reason — inline (non-FUNCTION) criterion default
	// audit reason is backend-agnostic (durable via the AUTOMATED cascade path).
	{"CriterionReasonInlineDefault", RunCriterionReasonInlineDefault},

	// A compute member's reason holding U+0000 makes its answer unreadable: the
	// create fails with 400 and commits nothing, on every backend.
	{"AuditNULAnswerRefused", RunAuditNULAnswerRefused},
	// A transition name holding U+0000 is refused with 400 before the run
	// records anything, and the entity is unchanged, on every backend.
	{"TransitionNameNULRefused", RunTransitionNameNULRefused},

	// Follow-on-action attribution — the {attributed principal, executor} pair
	// recorded on change history must be IDENTICAL on every backend. Guards the
	// 3-way delete-tombstone divergence staying fixed, plus the executor
	// round-trip, scheduled-fire (system executor), and joined-cascade
	// (origin-propagated, distinct executor) contracts.
	{"AttributionTombstoneUniformity", RunAttributionTombstoneUniformity},
	{"AttributionExecutorRoundTrip", RunAttributionExecutorRoundTrip},
	{"AttributionScheduledArmedByFire", RunAttributionScheduledArmedByFire},
	{"AttributionCascadeJoinedWrite", RunAttributionCascadeJoinedWrite},
	// On-behalf-of: an OBO write records its user executed by the OBO client;
	// a compute write-back in that user's transaction records the user
	// executed by the compute client.
	{"AttributionOBOWrite", RunAttributionOBOWrite},
	{"AttributionOBOWriteBack", RunAttributionOBOWriteBack},
	// Edge messages: the same OBO attribution contract as entity writes,
	// rendered on the message header (userId/attributedKind/executedBy)
	// instead of change history.
	{"MessageAttribution", RunMessageAttribution},

	// Backend-agnostic type-directed search scenarios
	// (search_type_directed.go). Data-field temporal resolution is
	// registered separately below.
	//
	// SearchPolymorphicIntStringExpansion: on a field declared [INTEGER,
	// STRING] an operand matching stored values of both JSON kinds (30 and
	// "30") returns both on every backend. A SQL planner tests each stored
	// value only against the condition of its own JSON kind and ORs the
	// conditions, so neither kind is dropped from the candidate set.
	{"SearchPolymorphicIntStringExpansion", RunSearchPolymorphicIntStringExpansion},
	{"SearchNumericBucketRounding", RunSearchNumericBucketRounding},
	{"SearchLikeAnchoredEscapedGlob", RunSearchLikeAnchoredEscapedGlob},
	{"SearchMalformedPatternRejected", RunSearchMalformedPatternRejected},
	{"SearchStringOpsCaseSensitivityAndNonTextual", RunSearchStringOpsCaseSensitivityAndNonTextual},
	{"SearchNegativeOpOnAbsentField", RunSearchNegativeOpOnAbsentField},
	{"SearchIsNullAbsentVsPresentNull", RunSearchIsNullAbsentVsPresentNull},

	// An unsatisfiable comparison answers by operator polarity rather than a
	// blanket false (cyoda-go-spi eval_leaf.go), including the polymorphic
	// [INTEGER, String] carve-out. See negation.go.
	{"SearchUnsatisfiableComparisonPolarity", RunSearchUnsatisfiableComparisonPolarity},

	// Cross-backend NOT scenarios. See negation.go.
	{"SearchNotOverSimpleCondition", RunSearchNotOverSimpleCondition},
	{"SearchNotOverAndGroup", RunSearchNotOverAndGroup},
	{"SearchNotOverOrGroup", RunSearchNotOverOrGroup},
	{"SearchNotUniversalQuantifierOverWildcard", RunSearchNotUniversalQuantifierOverWildcard},
	{"SearchNotVsNegativeTwinDiffer", RunSearchNotVsNegativeTwinDiffer},
	{"SearchNotOverAbsentField", RunSearchNotOverAbsentField},
	{"SearchNotIsNullDiffersFromNotNullOnWildcard", RunSearchNotIsNullDiffersFromNotNullOnWildcard},
	{"DeleteConditionalNotOverCondition", RunDeleteConditionalNotOverCondition},
	{"SearchBadPathInsideNot", RunSearchBadPathInsideNot},

	// Data-field date search. Model discovery gives a field whose samples are
	// dates the date type they are written in; the field compares
	// chronologically with operands of that type and refuses every other.
	// See search_type_directed.go.
	{"SearchDataFieldDates", RunSearchDataFieldDates},

	// Searches whose operand or stored value sits at the edge of what a SQL
	// backend represents, and grouped statistics over values of mixed kinds:
	// every backend returns the rows the kernel selects (search_boundary.go).
	{"SearchNumberBeyondFloat64", RunSearchNumberBeyondFloat64},
	{"SearchNumberBelowFloat64", RunSearchNumberBelowFloat64},
	{"SearchOperandBeyondStorableNumber", RunSearchOperandBeyondStorableNumber},
	{"SearchLargeAndLongNumbers", RunSearchLargeAndLongNumbers},
	{"SearchQuotedNumberRefused", RunSearchQuotedNumberRefused},
	{"SearchQuotedNumberOnMixedField", RunSearchQuotedNumberOnMixedField},
	{"SearchUnquotedOperandOnTextField", RunSearchUnquotedOperandOnTextField},
	{"SearchCoarseDateOnMeta", RunSearchCoarseDateOnMeta},
	{"SearchEmptyTransactionId", RunSearchEmptyTransactionId},
	{"SearchEndsWithEmpty", RunSearchEndsWithEmpty},
	{"SearchLimitOnNumericCondition", RunSearchLimitOnNumericCondition},
	{"GroupedStats_NumericCondition", RunParityGroupedStats_NumericCondition},
	{"SearchDateOperandOnMixedField", RunSearchDateOperandOnMixedField},
	{"SearchMixedTextAndDates", RunSearchMixedTextAndDates},
	{"SearchSubMillisecondDates", RunSearchSubMillisecondDates},
	{"GroupedStats_MixedValues", RunParityGroupedStats_MixedValues},
	{"GroupedStats_AggregatesAtFloat64Limits", RunParityGroupedStats_AggregatesAtFloat64Limits},

	// Date conditions on entity data, which the SQL backends evaluate in the
	// database: the same rows on every backend (search_date_pushdown.go, which
	// also holds SearchSortDataNumericBeyondFloat).
	{"SearchDateRangeOnData", RunSearchDateRangeOnData},

	// Async-search result ordering: per-backend
	// deterministic order respecting the requested sort key, with entity-ID
	// tie-break — set+pairwise-key assertions, no cross-engine sequence
	// compare (see async_ordering.go's doc comment).
	{"AsyncOrderingRespected", RunAsyncOrderingRespected},

	// The async status serves failureReason only for a FAILED job; a
	// SUCCESSFUL one carries none (see async_failure_reason.go for why the
	// FAILED half is covered outside parity).
	{"AsyncStatusNoFailureReasonUnlessFailed", RunAsyncStatusNoFailureReasonUnlessFailed},

	// GET /scheduled-tasks: paging, filters and tenant isolation of the
	// scheduled-task query.
	{"ScheduledTasksQueryPaging", RunScheduledTasksQueryPaging},
	{"ScheduledTasksQueryFilters", RunScheduledTasksQueryFilters},
	{"ScheduledTasksQueryTenantIsolation", RunScheduledTasksQueryTenantIsolation},

	// Signing key-pair lifecycle: issue, current, JWKS, invalidate,
	// reactivate, delete — the lifecycle round-trips through each
	// plugin's shared KV store rather than a per-node in-memory one.
	// Signing key pairs are server-global, not tenant-scoped, and there is
	// no audience to isolate a scenario's own key from the others: other
	// scenarios must not leave an issued key pair active inside its window
	// on the shared server, or rotate/invalidate the server's keys; use
	// their own cluster/stack for that.
	{"SigningKeyPairLifecycle", RunSigningKeyPairLifecycle},
	{"KeyPairNoAudience", RunKeyPairNoAudience},
	{"PlatformOperatorGate", RunPlatformOperatorGate},

	// The platform clock, each scenario on a fresh stack of its own with
	// clock control on (FreshStackFixture); skipped on a fixture without it.
	{"PlatformClockPastStart", RunPlatformClockPastStart},
	{"PlatformClockAdvanceOneDay", RunPlatformClockAdvanceOneDay},
	{"PlatformClockBeforeRecordedTime409", RunPlatformClockBeforeRecordedTime409},
	{"PlatformClockPastStartAsyncSearch", RunPlatformClockPastStartAsyncSearch},
	{"PlatformClockAsyncSearchExpiry", RunPlatformClockAsyncSearchExpiry},
	{"PlatformClockChangeListsNodes", RunPlatformClockChangeListsNodes},
	// The cluster status read, platform operator only.
	{"PlatformClusterStatus", RunPlatformClusterStatus},

	// M2M clients in each backend's own spi.KeyValueStore: create, token,
	// list, reset and delete, with another tenant's id answering 404 on
	// delete and reset and never listed; and the per-tenant cap — refused
	// at the cap with 400 M2M_CLIENT_CAP_REACHED, a delete freeing a slot.
	{"M2MClientLifecycle", RunM2MClientLifecycle},
	{"M2MClientCap", RunM2MClientCap},
	{"M2MClientOnBehalfOf", RunM2MClientOnBehalfOf},
	{"M2MClientSameIDTwoTenants", RunM2MClientSameIDTwoTenants},
	{"M2MClientChosenIDExists", RunM2MClientChosenIDExists},

	// Trusted keys in each backend's own spi.KeyValueStore, one namespace
	// per tenant: one kid registered in two tenants is two independent keys —
	// each tenant lists only its own, and invalidating or deleting one leaves
	// the other unchanged.
	{"TrustedKeyPerTenantKid", RunTrustedKeyPerTenantKid},

	// The token exchange on every backend: an on-behalf-of client exchanges
	// a user assertion for a token of that user carrying the client as
	// act.sub and the client's roles only; a plain client is refused.
	{"OBOExchange", RunOBOExchange},

	// An on-behalf-of token never administers: every client and trusted-key
	// route of its tenant answers 403 FORBIDDEN.
	{"OBOTokenCannotAdminister", RunOBOTokenCannotAdminister},
}

// Register appends additional NamedTests to the canonical list at init time.
// Use this from sub-packages that cannot be imported by registry.go without
// creating an import cycle (e.g. e2e/parity/externalapi imports parity for
// BackendFixture). Call Register from an init() function in those packages,
// and add a blank import in each backend test file to trigger the side effect.
//
// Per-backend test wrappers (memory, sqlite, postgres, and any out-of-tree
// plugin like cyoda-go-cassandra) MUST blank-import every parity-extension
// package — otherwise the extension's init() never runs and the wrapper
// silently misses the entire scenario set. Current extension packages are
// `e2e/parity/externalapi`, `e2e/parity/scheduledtransition`, and
// `e2e/parity/scheduledfunction`. New parity-extension packages added in
// future tranches must be added to all backend wrappers in lockstep.
func Register(tests ...NamedTest) {
	allTests = append(allTests, tests...)
}

// AllTests returns the canonical list of parity scenarios in registration
// order. The returned slice is a defensive copy — callers may iterate or
// filter it freely without affecting subsequent calls.
//
// Note: all init() functions in imported packages run before TestMain, so
// tests registered via Register are visible by the time TestParity runs.
func AllTests() []NamedTest {
	out := make([]NamedTest, len(allTests))
	copy(out, allTests)
	return out
}
