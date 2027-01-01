# Changelog

All notable changes to Cyoda-Go are documented here. The project follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) conventions and [Semantic Versioning](https://semver.org/) — pre-1.0, where the minor component signals a breaking change and new features ship in patches (see [README — Versioning](./README.md#versioning)).

## [Unreleased]

### Fixed

- **`cyoda sidecar` stops using a refused token before it passes the refusal
  on.** An application that tried again at once after a `401` could have its
  request sent with the refused token a second time.

## [0.10.0] — 2027-01-01

### Breaking

- **A cascade sees one value in `transitionForLatestSave`, on every door.**
  The workflow selection and the transition criteria of a request (including
  the lifecycle criteria of automated transitions) read
  `transitionForLatestSave`, alias `previousTransition`. Before, what they saw
  depended on the door: on a named update (HTTP, gRPC update, gRPC patch, gRPC transition,
  gRPC collection item) the request's own transition name; on a create, a
  loopback update, every collection create item (HTTP and gRPC) and every HTTP
  collection update item, an empty string; on a scheduled firing, the name the
  previous request saved. Now, for the whole run, on every door, they see the
  name of the version the request started from, as its transaction sees it
  (its own earlier writes included); on a create, none: the field is absent,
  so `IS_NULL` matches it and no operator with an operand does. A
  `COMMIT_BEFORE_DISPATCH` boundary does not change it. So a request no
  longer chooses, through the transition it names, which workflow definition
  or which guards apply to itself. A read of the entity during the run
  that does not join its transaction sees the committed version's name; a
  callback that joins the transaction can get either the start version's name
  or the request's own name, so do not rely on either. Migration: a lifecycle
  criterion `transitionForLatestSave == "X"` on an automated transition fired
  only in the cascade of a request that names X; it now fires in the cascade
  of any request that follows a version saved by X. There is no field for the
  current request's name; route on the state instead. To act on a create,
  test `transitionForLatestSave IS_NULL`; `NOT(EQUALS "X")` also matches the
  absent value.

- **SPI.** `EntityVersionMeta.Transition`: `EntityStore.GetVersionMetadata`
  returns the transition each version was saved with, and none on a DELETED
  tombstone. New conformance cases: `Entity/GetVersionMetadata/TransitionPerVersion`,
  `Entity/GetVersionMetadata/TombstoneTransitionEmpty` and
  `Entity/OneVersionPerTx/TransitionIsLastWrite`. A storage plugin that does
  not meet them fails its conformance run.

- **SPI.** A meta-field path in a `Filter` is one of the six names
  `MetaFieldNames()` returns: `id`, `state`, `creationDate`, `lastUpdateTime`,
  `transitionForLatestSave`, `transactionId`. The filter kernel and the SQLite
  and PostgreSQL plugins no longer accept storage-key aliases such as
  `entity_id`, `version` or `created_at`; `Prepare` refuses one with
  `ErrUnevaluableLeaf`. Migration: build meta filters from the six names. The
  API never sent the aliases.

- **SPI.** An entity's `Data` is the client's data only, and an as-at read
  after the entity's delete is not-found. New conformance cases:
  `Entity/DataFieldNamedMetaRoundTrips` (a top-level `_meta` field in the data
  is stored and returned unchanged) and `Entity/GetAsAt/AfterDelete`
  (`GetAsAt` at an instant after the delete returns `ErrNotFound`). A storage
  plugin that does not meet them fails its conformance run.

- **SPI.** `Search` returns every entity the filter kernel matches, also at
  the limits of the types. The new conformance group `Searcher/Boundary`
  compares `Search` with the kernel on such operands and stored values. A
  storage plugin whose pushed predicate loses an entity fails its
  conformance run. Migration: split the filter with the new `PlanPushdown`
  and render its `LeafView`s.

- **SPI.** Typed values. `ExpandLeaf` takes the operand with its JSON kind
  and refuses an operand with no type on the field with
  `ErrOperandTypeMismatch`; dates and times compare at full precision
  (`TemporalValue.At`, `time.Time` bounds, no `Millis`); `id` and
  `transactionId` are UUIDs and an empty built-in value is absent;
  `OrderSpec.Type` names the date type a data field sorts by; `GroupKeyValue`
  reads `GroupExpr.Declared` and returns typed keys, or `ErrStaleSchema`. New
  conformance cases under `Searcher/Boundary`, `Searcher/Ordered`,
  `Iterable/Ordered`, `Searcher/MetaDatePrecision`,
  `Searcher/PrepareRefusesMismatchedOperands` and
  `GroupedAggregator/TypedKeys`; a storage plugin that does not meet them fails
  its conformance run. Migration: the cyoda-go-spi changelog lists each change
  and its migration.

- **SPI.** A store that runs its own async search jobs
  (`SelfExecutingSearchStore`) takes each job's filter, prepared filter and
  order from the engine's `AsyncSearchRunner` (`PrepareJob`), given through
  `WithAsyncSearchRunner`, and records every failure's reason from
  `FailureReason`. Its marker `SelfExecuting()` becomes
  `UsesAsyncSearchRunner()`; a store that has not adopted the runner is run by
  the engine instead. New sentinels `ErrSearchCeilingExceeded` (a store's time
  limit on an async scan, which the PostgreSQL plugin now wraps in place of a
  `SearchCeilingExceeded()` method), `ErrRecoveredPanic`, and
  `ErrStorageUnavailable`, which replaces the duck-typed
  `StorageUnavailable() bool` marker: cyoda-go answers a backend's error with
  `503 STORAGE_UNAVAILABLE` only when it matches the sentinel through
  `errors.Is`; new conformance suite `spitest.SelfExecutingSearchConformance`
  and case
  `AsyncSearch/CreateAndGet/ConditionVerbatim` (a stored condition is returned
  byte for byte). Migration: the cyoda-go-spi changelog.

- **SPI.** `NumericFloat` is removed. Migration: read a stored JSON number
  with `JSONNumberFloat64`, the reading the grouped-statistics tally uses,
  or convert the value with a type switch.

- **Grouped statistics aggregate JSON numbers only, with every operator.**
  `sum`, `avg`, `min`, `max` and `stdev` read a field's JSON numbers and skip
  every other value, text that reads as a number, such as `"7"`, included, on
  every backend, inside and outside a transaction. Outside a transaction,
  PostgreSQL and SQLite aggregated such text as its number, on PostgreSQL as
  `cyoda help crud` documented, and the help described `min` and `max` as
  comparing text. Migration: store a value to aggregate as a JSON number
  (`7`, not `"7"`).

- **SPI.** A sort orders a data field of every class by one rule
  (`LessByOrder`): the class's own values first (numbers by
  `NumberSortValue`, the nearest float64), then values of another kind
  grouped by JSON kind, then absent and null. The new `spitest` check
  `SortSoundness` compares a store's sort with it for every class in both
  directions; a storage plugin calls it from a test of its own, outside the
  standard conformance run. `LeafView.ParsesStoredText` is true only for a
  UUID condition on a data field, so a planner is asked to render date and time
  conditions on entity data, which it pushes over a date key. Migration: the cyoda-go-spi changelog
  lists each change.

- **A condition operand must have a type its field declares; nothing is
  converted between types.** This holds on every surface that takes a
  condition: direct and async search over HTTP and gRPC, conditional delete,
  the grouped-statistics condition and workflow criteria. An operand keeps its
  JSON type: a number has the field's numeric types, a boolean `BOOLEAN`, and
  a string the date or time type it is written in, else `STRING`. An operand
  with no type on its field that the operator applies to is refused with
  `400 CONDITION_TYPE_MISMATCH` (in a criterion, `400 WORKFLOW_FAILED`). Before,
  every operand was turned into text and parsed again: `EQUALS "7"` matched a
  stored `7`, the number `2024` was read as a year, `EQUALS 7` and
  `EQUALS true` were compared as text on a text field, the operand of a
  string operator was matched as its text (`CONTAINS 7`, `CONTAINS true`),
  and a string operator matched a stored date as text. A positive operator
  compares the operand only with stored values of its type, and a negative
  operator is its complement over present values: `NOT_CONTAINS "2024"` on a
  field of date-times and text returns every date-time. An async search job
  checks its condition again when it runs, reading the model once more if its
  node's copy refuses it, and fails with the refusal a direct search answers.
  Migration: send each operand as the JSON type of the field (`7`, not `"7"`;
  `true`, not `"true"`).

- **Built-in fields are typed.** `state` and `transitionForLatestSave` are
  text, `id` and `transactionId` are UUIDs, and `creationDate` and
  `lastUpdateTime` are date-times with an offset. `state EQUALS 5`,
  `id STARTS_WITH "ab"`, an ordering on `id` and
  `creationDate LESS_THAN "2024"` are refused, in a search and at workflow
  import (`400 VALIDATION_FAILED`). A UUID compares by value, so the same id
  in upper case is equal. An empty built-in value is absent: while a create
  runs, a criterion sees no `transitionForLatestSave`, so `IS_NULL` matches it
  and `NOT_EQUAL "X"` no longer does.

- **Dates and times are strict and compare at full precision.** A date or
  time operand is written in the format of a type the field declares. A year,
  a date or a date-time without an offset is no longer moved to an instant on
  `creationDate`, `lastUpdateTime` or a `ZONED_DATE_TIME` field, and a
  date-time with an offset is refused on a `LOCAL_DATE_TIME` field. Dates and
  times compare to the nanosecond, in conditions and in search `orderBy`, and
  are no longer cut to milliseconds; digits finer than a nanosecond are
  dropped. A data field that declares one date or time type sorts
  chronologically, a `ZONED_DATE_TIME` by its instant; it sorted by its text.

- **Grouped-statistics keys are typed.** A key keeps its JSON type: the number
  `5` and the string `"5"` are two buckets, `5`, `5.0` and `5e0` are one, and
  a number key has one exact spelling; `true` and `false` are booleans; two
  offsets of one instant are one bucket, keyed in UTC. Buckets of equal count
  are ordered by key by meaning: numbers by value (`9` before `10`), dates and
  times chronologically. Before, a key was the JSON text of the value, numbers
  were ordered as text, and `5` and `"5"` shared the bucket `"5"`. A key other
  than `null`, sent as the operand of `EQUALS`, selects exactly its bucket
  (on a node whose copy of the model is current).

- **Grouped statistics check their paths against the model.** A `groupBy`
  path the model declares only as an object or an array, or only as null, is
  refused with `400 INVALID_GROUP_BY_PATH`; every entity was keyed `null`. An
  aggregation `field` that declares no numeric type is refused with
  `400 INVALID_AGGREGATION_FIELD`; its aggregate was `null`. The OpenAPI
  description now gives the default alias the server answers (`sum_amount`,
  not `sum($.amount)`).

- **A unique key compares values, not text.** Two spellings of one date or time
  (`"2024-01-01T00:00:00Z"` and `"2024-01-01T01:00:00+01:00"`) on a key field
  are now a duplicate (`409 UNIQUE_VIOLATION`).

- **A write that would add a date or time type to a unique-key field is
  refused with `422 INVALID_UNIQUE_KEY_DEFINITION`.** A key records its
  fields' date and time types when it is defined; a model that holds entities
  cannot gain one, since unlocking a model needs it to be empty. Once the field
  declares `STRING`, such a value is accepted as text. Unlocking a model and
  changing its unique keys are done only on an idle system, and operators
  ensure it.

- **A workflow export keeps a processor's `attachEntity: false`.** The export
  left it out, and an import reads an absent `attachEntity` as `true`, so
  importing an export again made the processor receive the entity payload it
  was configured not to get. The export now always carries a processor's value.
  An export made by an earlier version is still missing the `false`: export
  the workflow again, or add `"attachEntity": false` to the file, before
  importing it. Where such an export was already imported, the processor is
  now set to `true`: import the workflow with `"attachEntity": false`.

- **PostgreSQL 18 is the supported baseline (17 is the oldest that works).**
  The function `cyoda_try_float8` catches an exception and is
  `PARALLEL SAFE`, which PostgreSQL allows only from version 17, and
  cyoda-go is built and tested on 18. The test, CI, example and dev images are
  `postgres:18-alpine`, whose data directory is under `/var/lib/postgresql`,
  so the compose files mount their volume there.

- **PostgreSQL and SQLite: a database with a unique key from before v0.10.0 is
  refused.** v0.9.x saved unique keys without the date types of their fields,
  which every write now needs, and compared dates in them as text. Migration:
  create a new database and follow MOVING TO A NEW DATABASE in `cyoda help cli
  migrate`: export the workflows with the earlier version first, and import them
  before loading any entity. The refusal comes before the first change, so the
  earlier version still runs on the old database.

- **PostgreSQL: the upgrade needs every node stopped, and refuses some history
  from before v0.9.0.** Migrations `000028` and `000029` prepare the database
  for the new reads at a `pointInTime`; a node of an earlier version must not
  run during or after them. With Helm, scale the StatefulSet to zero before
  `helm upgrade` (`cyoda help helm`). `000028` refuses a database that holds
  an entity whose versions are not numbered without gaps and dated in
  increasing order, as v0.8.x could write them. It changes nothing, but leaves
  the version marked dirty at 28, and the database must be created anew. Back
  up the database before the upgrade: the earlier version cannot start on an
  upgraded or a refused one, only on the restored backup.

- **PostgreSQL: `sslmode=verify-ca` without a root certificate also checks the
  host name.** A database whose certificate names another host is refused.
  Migration: set `sslrootcert` to the server's root certificate, or connect by
  the name in the certificate.

- **OpenTelemetry: the scheme of the collector URL alone decides about TLS.**
  `OTEL_EXPORTER_OTLP_INSECURE`, `OTEL_EXPORTER_OTLP_TRACES_INSECURE` and
  `OTEL_EXPORTER_OTLP_METRICS_INSECURE` no longer change it for an `http` or
  `https` URL. An `http` URL with one of them set to anything but `true` used
  TLS. The node now refuses to start with these settings, and with an `http` URL
  and a CA or client certificate for the exporter, because telemetry and its
  headers, an API key among them, would go in plain text. It also refuses a
  collector URL that is not `http` or `https` with a host, such as
  `collector:4318`. An `https` URL with one of them set to `true` was sent plain
  text and now gets TLS. Migration: before the upgrade, write `https` for a
  collector with TLS and `http` for one without.

- **A token with a time claim that is not a time is refused.** An `nbf` that is
  not a number was ignored. It is now refused, and so is an `exp`, `iat` or `nbf`
  below 0 or after the year 9999: an assertion gets `400 invalid_request`, a
  bearer token `401`. Migration: write these claims as numbers, in seconds since
  the Unix epoch.

- **A name in a request path is decoded exactly once.** A path that a client
  encoded in the usual way was decoded twice. So a name with a percent sign, such
  as the model `100%` sent as `100%25`, was refused or taken for another name,
  and `a%252Fb` named `a/b`; it now names `a%2Fb`. Migration: encode each name
  once. A client that encoded twice to get around this must stop.

- **PostgreSQL: the extension `btree_gist` is needed by default.** The
  migration installs it when its role has `CREATE` on the database. Otherwise
  have an administrator run `CREATE EXTENSION btree_gist`, or set
  `CYODA_POSTGRES_ENTITY_PERIODS=false` before the upgrade. The setting is
  fixed by the upgrade.

### Added

- **Cyoda can call compute nodes at an address.** An operator lists compute
  nodes in the file `CYODA_CALLOUT_ENDPOINTS_FILE` names. For each try of a
  callout cyoda opens one gRPC stream to such an address, and the compute node's
  callbacks come back on it, joined to the transaction. The compute node keeps no
  stream open, so it can run on a platform that starts instances on request.
  `CYODA_CALLOUT_READY_TIMEOUT_MS` (default `20000`) is the time a callout waits
  for one to be ready. Workflow definitions do not change. A callout to such an
  address may take longer in all, 176.75 s instead of 155 s at the defaults. See
  `cyoda help callout-endpoints`.

- **`cyoda sidecar` gives callouts to an application as plain HTTP requests.** It
  runs beside the application, checks that cyoda is the caller, posts each callout,
  and takes the application's requests to cyoda, which join the callout's
  transaction when they carry its token. A callback it cannot pass on is answered
  `502 CALLBACK_FORWARD_FAILED`, a new error code. See `cyoda help cli sidecar`.

- **`CYODA_HTTP_SERVE_GRPC` (default `false`) serves gRPC on the HTTP port as
  well,** over HTTP/2 without TLS, for a platform that exposes one port. The gRPC
  port stays open. With it the headers of a request on the HTTP port may be 64 KiB
  in all instead of 1 MiB, and the HTTP server drains for up to 12 seconds at
  shutdown instead of 10. The routes that cluster nodes use among themselves take
  HTTP/1.1 only, so a proxy between nodes must not turn their requests into
  HTTP/2. See `cyoda help config`.

- **Helm: `extraVolumes` and `extraVolumeMounts`** add volumes to the cyoda pods,
  for example for the list of callout endpoints. Both are empty by default.
  See `cyoda help helm`.

- **`CYODA_POSTGRES_ENTITY_PERIODS` (default `true`) installs PostgreSQL with
  or without the period table.** The table makes counts and statistics by state
  at an old `pointInTime` cost about the same as at a recent one; each commit
  writes one more row per entity version it replaces. The mode is fixed when the
  schema is created or upgraded, and a node whose setting differs from the
  database does not start. The Helm value is `postgres.entityPeriods`. See
  `cyoda help config database` and
  [ADR 0006](docs/adr/0006-postgres-point-in-time-reads.md).

- **A search covering a whole unique key is served by the key.** Outside a transaction, a current-state search whose condition is `EQUALS` on every field of a unique key — alone, or among the conditions of a top-level `AND` — finds its entities through the key's claims; the matches are the same as without the key.

- **The change history records the transition each version's request named.**
  `GET /entity/{entityId}/changes` (`EntityChangeMeta.transition`), gRPC
  `EntityChangesMetadataGetRequest` (`changeMeta.transition`) and the
  `EntityChange` events of `GET /audit/entity/{entityId}` carry `transition`
  when it is non-empty. Its values are those of
  `meta.transitionForLatestSave` on an entity read: the named transition's
  name; `loopback` for a save that named none (a create, an update without a
  transition, a collection item without one); the scheduled transition's name
  for a scheduled firing. A `DELETE` entry has none: the field is absent. A
  transition a workflow itself names `loopback` cannot be told apart from a
  save that named none. Only the transition the request named is recorded, not
  the automatic transitions its cascade made after it (the state-machine audit
  records those). With it, the help's segregation-of-duties recipe reads the
  newest history entry instead of a copy of the submitter in the entity's data.

- **Index guidance per field type.** `cyoda help crud` (Index guidance) lists,
  for PostgreSQL and SQLite, the expression to index for a text, numeric,
  boolean or date and time field, which uses each serves (`EQUALS`, ranges,
  `STARTS_WITH`, and on SQLite a sort), the shipped prefix every index takes
  and the predicate (none on PostgreSQL, `WHERE deleted = 0` on SQLite). On
  PostgreSQL no index speeds up a search's sort on a data field; narrow the
  condition instead. On SQLite a database file with an index
  over cyoda-go's functions (`cyoda_number_order`, `cyoda_date_key`) is
  written only through cyoda-go, and `cyoda index` creates such an index.

- **`cyoda index` runs one SQLite index statement with cyoda-go's functions.**
  `cyoda index [--timeout <duration>] <statement>` runs one `CREATE [UNIQUE]
  INDEX`, `DROP INDEX`, `REINDEX`, `ANALYZE`, `VACUUM` (not `VACUUM INTO`) or
  `PRAGMA integrity_check` statement on the configured SQLite database file, on a
  connection with cyoda-go's SQL functions, while cyoda-go is stopped. Other
  programs lack those functions, so they cannot create or `REINDEX` such an
  index, or run `ANALYZE`, `VACUUM` or `PRAGMA integrity_check` on the whole
  file once it has one. It refuses any other statement and a second
  statement (exit `2`), and neither creates nor migrates a database file. On
  postgres and memory it exits `1`. See `cyoda help cli index`.

### Changed

- **Helm: `terminationGracePeriodSeconds` defaults to `400`, up from `390`.** The
  longest shutdown at the defaults is 375 s, 396.75 s with a list of callout
  endpoints, and 2 s more with `CYODA_HTTP_SERVE_GRPC=true`. The new default
  covers all of these. See `cyoda help run` (SHUTDOWN TIMING).

- **The WARN for a rejected token names nothing of the token.** Its `detail` gives
  the reason and the issuer or audience that was expected, and no longer the
  token's own key id, issuer, audience or algorithm.

- **PostgreSQL: reads of a model at a `pointInTime` cost less.** A list,
  search, count, statistics read, conditional delete and async search at an
  instant looked up the history of every entity the model had ever held. They
  now take the entities unchanged since the instant from the current state,
  where the state index and an operator's data-field indexes serve a condition,
  and look up only those changed since. A page of a list stops at the page's
  end. Results are unchanged. An async search still reads and stores every
  match. Every update of an entity writes to one more index
  (`idx_entities_model_modified`).

- **Memory backend: reads of a model cost less.** A list, search, count,
  statistics read and delete by condition walked every entity of the tenant,
  and at a `pointInTime` or inside a transaction every version of each. They now
  read only the model's entities at that instant, a list only up to its page.
  Results are unchanged. Measured with 2,000 entities of 100 versions each: a
  count at an instant went from 0.9 ms to 0.8 µs and a page of a list from
  1.1 ms to 4 µs. A save takes about 1 µs more, and each version keeps some
  400 to 700 bytes more memory. In a transaction that has itself written many
  entities, a page or a count can cost more than before: with 10,000 written, a
  page went from about 3 ms to 5 ms.

- **SQLite: reads of a model at a `pointInTime` or inside a transaction cost
  less.** A list, search, count, statistics read, delete by condition and async
  search read every version the model had ever had. They now take the entities
  unchanged since the instant from the current state, where the state index and
  an operator's data-field indexes serve a condition, and look up only those
  changed since. A page of a list stops at the page's end. Results are
  unchanged. Measured: a count by state of a model with 10,000 entities of 40
  versions each went from 133 ms to 3.5 ms at a recent instant and from 114 ms
  to 30 ms at an old one. Migration `000018` changes the indexes at the first
  start. It refuses a database whose entities hold history from before v0.9.0
  that such a read would misread: the data is unchanged, the migration version
  is left marked dirty at 18, and the database must be created anew. The earlier
  version cannot start on it either: to keep running that version, use a copy of
  the file from before the upgrade.

- **OpenTelemetry: metrics and attributes that changed.** With
  `CYODA_OTEL_ENABLED=true` the metrics `http.server.request.body.size` and
  `http.server.response.body.size` are no longer recorded by default, and the HTTP server
  metrics carry no `server.address` and `server.port`, which a caller could
  choose. On gRPC spans and metrics the attribute `rpc.response.status_code` is
  now `rpc.status_code` (at `/metrics` the label `rpc_response_status_code` is
  now `rpc_status_code`), and the gRPC duration histogram has more and finer
  buckets, up to 100 s instead of 10 s. Change alerts and dashboards that name a
  renamed or removed metric or label. `OTEL_SEMCONV_STABILITY_OPT_IN` with
  `rpc/old` or `rpc/dup` has no effect any more.
- **OpenTelemetry: how telemetry is exported.** `OTEL_EXPORTER_OTLP_TIMEOUT`
  (default 10 s) now limits one whole export with its retries, not each attempt:
  a collector that asks for retries for longer loses the batch. Traces are now
  also sent again after a refused or reset connection.
  `OTEL_EXPORTER_OTLP_COMPRESSION` is read in any letter case, and a value other
  than `gzip` and `none` is ignored with a warning. Double slashes in the path of
  the collector URL are kept as written. See also Breaking.
- **PostgreSQL and SQLite store entity metadata in columns.** PostgreSQL
  migration `000019` and SQLite migration `000015` move each entity's state,
  transition, change type, attribution and transaction id into columns, out
  of the stored document (PostgreSQL) or the `meta` BLOB (SQLite), and
  convert existing rows in place. The entity
  tables are unavailable while they convert. A row the migration cannot
  convert makes it fail: on PostgreSQL a document that is not a JSON object
  or has no `_meta` block; on SQLite a `meta` that is NULL or not valid JSON,
  or a corrupt row that leaves a metadata column without a value (see
  `docs/plugins/SQLITE.md`). The data and schema are then unchanged, but the
  migration version is left marked dirty at 19 (SQLite: 15), and the next
  start refuses with `database migration state is dirty at version 19`
  (`15`). The operator repairs the row, sets the recorded version back to 18
  (SQLite: 14) with the dirty flag cleared, and starts the node again;
  `cyoda help cli migrate` gives the procedure. The PostgreSQL state index is
  now on the `state` column. PostgreSQL's down migration refuses a database that holds a
  top-level `_meta` data field. A deleted PostgreSQL version keeps no
  document.
- **A search, iterate or grouped-stats statement evaluates each entity's
  document once per row.** It no longer decompresses (PostgreSQL) or
  re-reads (SQLite) the document for each condition, sort key, group key or
  aggregate that names it. Sorts carry keys, not documents. A row the
  statement also returns has its document read once more for the output, on
  PostgreSQL always and on SQLite when no index serves the order. Counts and other
  statements that need only metadata read no document. On PostgreSQL, over
  the current state, a condition that an index on `entities` serves reads
  the stored document instead, so that the index can match it. Each node
  reads which indexes exist when it starts and again every 60 seconds; an
  index created or dropped is used, or no longer used, by a direct search,
  grouped statistics and the selection of a delete by condition from the
  node's next successful read.
- **SQLite stores its large-BLOB tables as rowid tables.** `entity_versions`
  (in `000015`) and `models`, `kv_store`, `messages`, `sm_audit_events` and
  `search_jobs` (in migration `000016`) were `WITHOUT ROWID`; their BLOB
  columns are now last, so a read that needs no BLOB does not read it.
- **A date or time condition on entity data is evaluated in the database.**
  PostgreSQL and SQLite compare a stored date or time by its date key
  (`cyoda_date_key`), the instant to the nanosecond, so the condition takes
  part in the database's plan: a search with one can push its limit, a grouped
  aggregate can count in the store, and an operator index on the key serves the
  condition, and on SQLite a sort by the field. The matches are unchanged.
  PostgreSQL migration `000023` adds `cyoda_date_key`, `cyoda_number_order`,
  `cyoda_string_key` and `cyoda_bool_key`.

### Fixed

- **An answer of the wrong kind from a compute node is refused.** A compute node
  that answered a processor callout with a criterion's or a function's response was
  taken to have succeeded with no data, and the operation went on. The callout now
  fails with `400 WORKFLOW_FAILED`, not retryable.
- **A model whose name holds a slash is protected inside a transaction too.** A
  request with a transaction token that changes a model is refused with
  `400 MODEL_ADMIN_IN_JOINED_TRANSACTION`. With an encoded slash in the name
  (`/model/a%2Fb/1/unlock`) it was carried out instead, outside the transaction.
- **A long request path is cut in the log.** The log line of a refused request held
  its whole path, up to about 1 MiB, also before authentication.
- **PostgreSQL: a database that is down answers `503 STORAGE_UNAVAILABLE`,
  retryable, not an opaque `500`.** This covers a server that is starting up,
  shutting down or in crash recovery, one with no connection slot left, one
  the network cannot reach, and a session the server ends for a shutdown.
  An entity write whose commit a shutdown interrupts stays a `500` with a
  ticket, because the write may have been applied. A full disk or lack of
  memory stays a `500` with a ticket too, and the server log now names the
  cause. A request, token request, compute node connection, async search,
  scheduled run or chunk of a batched message delete that a storage outage
  fails is logged at ERROR with its cause, whatever the client is answered. So
  is the scheduler cancelling its runs because its heartbeats failed.

- **PostgreSQL: a write whose commit lost its connection is no longer
  reported as retryable** when it creates a message, an async search job, a
  signing key or an M2M client. It may have been applied, and a retry could
  create a second one. The same holds for a model save or lock, a trusted-key
  change, a message delete and a search cancel. The answer is now a `500` with
  a ticket.

- **PostgreSQL: a connection lost while resolving `transactionId` on
  `GET /entity/{entityId}/transitions` answers `503 STORAGE_UNAVAILABLE`.**
  It answered `400 no such transaction` for a transaction that did commit. In
  the same way, a compute node's callback whose separate read connection is
  lost no longer ends the transaction it joined.

- **Memory and SQLite: a commit never changes an entity's model.** When a write
  outside a transaction created an entity under one model after an open
  transaction had saved it under another, the commit was accepted and the
  entity had versions of both models. The commit is now refused with
  `ErrEntityModelMismatch`. PostgreSQL never accepted both writes.

- **SQLite: a condition with more than about 1,000 entries is answered.** A
  request may have 10,000. SQLite refused the statement and the request failed
  with `500`. No index serves an `OR` of more than 800 conditions. A search with
  some 14 or more nested `OR`s of two conditions also failed, and could leave
  the database without a usable connection until a restart; it is answered
  too.

- **SQLite: writes and reads no longer slow down with the tenant's history.**
  Three kinds of statement read every row the tenant had ever written: the
  audit stamp of every commit; every read of an entity inside a transaction
  or as at an instant, which each update and transition makes; and every read
  of a model inside a transaction or at an instant. Each now reads the rows of
  its transaction, entity or model. Measured: an update in a tenant with
  30,000 entities went from 4.0 ms to 1.5 ms, and a page at an instant of a
  100-entity model, in a tenant with 100,000 versions, from 86 ms to 0.5 ms.
  A write costs about 0.1 ms more (at 200,000 versions), for a wider index.
  Migration `000017` rebuilds that index at the first start. No `ANALYZE` is needed.

- **PostgreSQL: a point read or write of a tenant that `ANALYZE` has not
  sampled no longer reads the whole tenant.** PostgreSQL estimated such a
  tenant (a new one, or one grown since the last `ANALYZE`) at one row, and
  could plan a get by id, a write, the commit stamp, a unique-key claim, a
  search by unique key, an audit read, a model lookup or a scheduled-task
  statement through an index that reads every row of the tenant; the commit
  stamp could read every entity of the tenant and, for each, every version
  of the tenant. Migrations `000024` and `000025` re-key the point indexes
  of `entity_versions` and `sm_audit_events` to lead with `entity_id` or
  `transaction_id`; each blocks readers and writers of its table while it
  runs. `000024`, `000026` and `000027` drop `idx_ev_model`,
  `idx_search_jobs_tenant` and `idx_entities_model`, which no statement
  needs. The statements on `entities`, `unique_claims`, `scheduled_tasks`
  and `models` that address rows by a key below the tenant write the tenant
  in a form the planner estimates from the number of tenants. See
  `docs/plugins/POSTGRES.md`, Tenant predicates and indexes. One
  statement is not covered: PostgreSQL's own foreign-key check on the
  insert of a version can still read every entity of the tenant on a
  connection's first custom plans of that check, through
  `idx_entities_model_entity_id` or a data-field index an operator has added
  to `entities`. Run `ANALYZE` after a new tenant has loaded much data
  (`cyoda help config database`).
- **A numeric sort orders numbers by their nearest float64 on every
  backend.** PostgreSQL sorted a number beyond the float64 range (`1e400`,
  `-1e400`, 2^1024 − 2^970) and one nearer to 0 than the smallest float64
  (`1e-400`, 2^-1075) with the absent values, last. SQLite read some long
  literals otherwise than as their nearest float64: 2^1024 − 2^970, the least
  number beyond the range, as the largest float64;
  `1.00000000000000011102230246251565404236316680908203126` as `1`; a number
  just above 2^-1075 as `0` rather than the smallest subnormal; and
  `0.<100000 zeros>25e100001`, which is 2.5, as `0`, as the memory backend
  also did. Every backend now sorts a number by its nearest float64, beyond
  the range as an infinity of its sign and below it as `0`.
- **A value of another kind in a sort is ordered the same on every backend.**
  A sort on a node whose copy of the model is not current can meet a value of
  another kind than the field's (a string on a number field). It sorts after
  the field's own values, grouped by kind. PostgreSQL failed a boolean sort
  over a stored string, and each backend ordered such values its own way.
- **A node with an out-of-date schema no longer refuses a write the current
  schema accepts.** A refusal that depends on the schema is decided again on a
  fresh read of the model, and only a refusal on the fresh schema stands.
- **A `cyoda` command that panics exits `1`.** A panic on the goroutine that
  runs a command is logged at ERROR with the command's name, the panic value
  and the stack, and the command exits `1`, as for any internal error. It
  ended the process with Go's status `2`, the status of a usage error. A panic
  on a goroutine the command starts that the goroutine does not recover still
  ends the process with status `2`.

- **PostgreSQL keeps a top-level `_meta` field in entity data.** The engine's
  metadata block used to replace it. A data path under `_meta` now reads the
  entity's own data.
- **A SQLite read as at an instant after the entity was deleted reports
  not-found.** It returned a server error.
- **A scheduled firing records its own transition name.** The version a
  scheduled firing made kept the transition name of the request before it, so
  an entity read showed that stale name in `meta.transitionForLatestSave`; so
  did a version the firing's `COMMIT_BEFORE_DISPATCH` boundary flushed. Every
  version the firing saves now records the scheduled transition's name.
- **The `COMMIT_BEFORE_DISPATCH` boundary version records the request's
  name.** On a create, a loopback update, every item of a collection create
  (HTTP and gRPC) and every item of an HTTP collection update (also an item
  that names a transition), the version the boundary flushed had an empty
  name, while the final version had the request's name (`loopback` or the
  item's transition). Both now carry the request's name.
- **A PostgreSQL delete tombstone records no transition.** It kept the
  previous version's transition name, while the memory and sqlite backends
  recorded none. No backend records a transition on a tombstone now.
- **`cyoda help` describes `transitionForLatestSave` as it behaves.** `crud`
  said a create stores the literal `"workflow"` (it stores `loopback`), and
  its example showed `"UPDATE"`, which reads as a change type rather than a
  transition name; `search` listed the field among the meta dates (it is a
  string).
- **A search on PostgreSQL or SQLite returns every matching entity.** Some
  conditions returned too few or none, in direct and async search, conditional
  delete and grouped statistics: a number beyond the double range, as operand
  (`amount < 1e400`) or, on PostgreSQL, as stored value; on SQLite a large
  whole number under a fractional operand, `9007199254740993.0` stored on an
  integer field, numbers of 20 or more digits, and `ENDS_WITH ""`; on
  PostgreSQL a date operand on a field that is both date and text. Each now
  returns what the memory backend returns. (The quoted numbers and booleans,
  coarse dates and mismatched string operators these backends also answered
  wrongly are now refused; see the entry on condition operands above.)
- **SQLite grouped statistics key buckets and select the values they
  aggregate as the other backends do.**
  Outside a transaction, a boolean was keyed `"1"` or `"0"` and aggregated as
  `1` or `0`, text that does not read as a number was aggregated as `0`, and a
  stored `1e400` was keyed `"+Inf"` and made an aggregate infinite.
- **A grouped-statistics aggregate whose result is finite is answered.** A
  standard deviation or average of very large or very small values (of
  `1e300` and `2e300`; of `1e308` and `1e308`) came out infinite, `NaN` or
  `0`, and PostgreSQL failed the average of `1e200` and `2e200`. An aggregate
  that is not a finite number was answered `200` with an empty body; a result
  beyond the double range now fails with `500` and a ticket.
- **A grouped-statistics aggregate reads a stored number correctly rounded.**
  A number with a long coefficient and an exponent of 100,000 or more was
  misread (`0.<10,000 zeros>1e100000` as `0.1`), and SQLite aggregated a
  number just above the largest double, which the other backends leave out.
- **A grouped-statistics aggregate that is zero is answered as `0`.** A `min`
  or `max` of zero was answered as `-0` or `0` depending on the order the
  backend read the numbers in, for example over a stored `-0` and `0`.
- **On PostgreSQL a position over a value that is no array is absent.**
  For an entity whose `a` is a number, `$.a[0] IS_NULL` did not return it and
  `$.a[0] NOT_NULL` did, as if `a[0]` were the number itself.
- **An async search's `failureReason` follows the engine's rule on every
  storage backend.** A backend that runs async searches itself recorded a
  text of its own, which the status read replaced with `search failed
  unexpectedly`. Such a backend now prepares each job and words each failure
  through cyoda-go, so its jobs are refused, ordered and failed as on any
  other backend, and the status read serves the recorded reason; a job with
  several failed shards reports the reason of the lowest shard. The ceiling
  text no longer names a backend or help topic: `search exceeded the async
  search ceiling — narrow the query, or have the operator raise or disable the
  ceiling`.
- **A PostgreSQL async search whose operand is beyond PostgreSQL's numeric
  range is answered.** Submitting `amount < 1e2000000000` as an async search
  failed with `500`; the job record could not hold the condition. It now
  returns what a direct search returns.
- **A PostgreSQL search whose text operand holds U+0000 is answered.** It
  failed with `500`. For example, `LESS_THAN "b\u0000"` on a text field
  holding `"ab"` now returns that entity.

### Security

- Bumped the Go toolchain `go 1.27.4` → `go 1.27.5` (root, all three plugin
  modules and `go.work`) to clear GO-2026-7037, -7038, -7039, -7049, -7051 and
  -7052 in `mime/multipart`, `encoding/json` and `net/http`, fixed in go1.27.5.
- Bumped `golang.org/x/net` `v0.62.0` → `v0.65.0` (with `golang.org/x/crypto`
  `v0.59.0` → `v0.62.0`) to clear GO-2026-7051 and GO-2026-7052.
- Bumped the OpenTelemetry modules `v1.47.0` → `v1.48.0`, which fixes the
  published advisories for the OTLP HTTP trace and metric exporters.
- Bumped `jackc/pgx` `v5.13.0` → `v5.14.1`, which fixes GHSA-w722-7wvf-5whx,
  GHSA-xj8m-whmx-jxhc, GHSA-6h54-xp68-7vc5 and GHSA-m6r9-8553-h4xj. With
  `sslmode=verify-ca` and no root certificate, a server certificate of any
  publicly trusted host was accepted; the host name is now checked too (see
  Breaking).

## [0.9.1] — 2026-11-25

### Fixed

- **A failed callback write no longer dooms the transaction.** A callback that
  fails keeps nothing and the transaction goes on: the compute member gets the
  answer and its processor decides whether the operation fails. Before, a
  write that failed with an answer that was not retryable made the operation
  fail with `409 TRANSACTION_ROLLBACK_ONLY` whatever the member answered; that
  code is gone.
- **The OpenAPI document declares a joined request's answers.** A request
  carrying an `X-Tx-Token` is answered `409 CONFLICT`, not retryable, when the
  transaction it joined lost a write race. On a backend that coordinates
  transactions itself, it is also answered `409 CONFLICT`, retryable, for a
  scope conflict. Every operation that serves such a request declares the answers it can give:
  through the new `JoinedTransactionConflict` response, or in its existing
  `409` description. The token operation declares the join layer's answers:
  `404`, `410` and `413`, and problem bodies for its `403` and `503`.

## [0.9.0] — 2026-11-22

### Breaking

- **The Go module paths are `github.com/cyoda/...`.** `github.com/cyoda-platform/cyoda-go`
  (and its `plugins/memory`, `plugins/postgres`, `plugins/sqlite`) and
  `github.com/cyoda-platform/cyoda-go-spi` named the GitHub organization's
  earlier name, which no account owns any more: GitHub only redirects it, and
  whoever registered it would serve new versions of those paths. They are now
  `github.com/cyoda/cyoda-go`, `github.com/cyoda/cyoda-go/plugins/...` and
  `github.com/cyoda/cyoda-go-spi`. No release before v0.9.0 exists under the
  new paths, so a storage plugin or any other importer changes its imports, its
  `require` lines and its versions in one change; `go install
  github.com/cyoda/cyoda-go/cmd/cyoda@latest` installs the binary. Versions
  published under the old paths are unchanged. `GOPRIVATE` needs only
  `github.com/cyoda/cyoda-go-cassandra`, the one private module. Remove a
  lower-case `github.com/cyoda-platform/*` entry if you have one: it fetches
  the old paths directly, without the proxy and the checksum check. The
  capitalised `github.com/Cyoda-platform/*` that earlier versions of
  `CONTRIBUTING.md` gave matches no module path (Go compares module paths
  case-sensitively) and can be removed too. The
  OpenTelemetry instrumentation scope names of cyoda's own instrumentation
  change with the paths (`github.com/cyoda/cyoda-go`,
  `github.com/cyoda/cyoda-go/workflow`,
  `github.com/cyoda/cyoda-go/plugins/postgres`): a dashboard or alert that
  filters OTLP-pushed traces or metrics (`CYODA_OTEL_ENABLED=true`) by scope
  needs the new names. The `:9091/metrics` scrape carries no scope label.

- **Helm chart: Gateway API routing needs a Gateway.** With
  `gateway.enabled=true`, the default, the chart's schema refuses an empty,
  null or missing `gateway.parentRefs`, and an entry with no `name` or an
  empty one, so the install fails. Before, it rendered an
  `HTTPRoute` and a `GRPCRoute` attached to no Gateway and the install
  succeeded unrouted. Set `gateway.parentRefs`, or `gateway.enabled=false`.

- **A callback read returns the entity as the workflow has it, and a callout
  never writes the entity it runs for.** Before every callout that carries
  the transaction token, other than a `COMMIT_BEFORE_DISPATCH` processor's, the engine reads the entity in the
  transaction and writes it into the transaction (not committed) when that
  read finds nothing (a create) or the stored data or state differ from the engine's copy,
  so a callback read (get, search, count, page) returns the current data,
  including the changes earlier processors returned; on a create it is
  found, and during a processor it is in its source state. On PostgreSQL a
  transaction that has written the entity holds its row lock until the
  transaction ends (or until a rollback to a savepoint undoes the write), so during a callout another writer of the entity, and
  another transaction that read it, wait until then. A processor, a function
  criterion and a schedule function never write or delete the entity they run
  for, with or without the token; a processor changes it only through the data
  it returns, and the engine no longer adopts such a write. Writing other
  entities through the token is unchanged.
- **A callout payload's `meta.transactionId` is the callout's
  `transactionId`.** While a workflow runs, the entity carries the id of the
  transaction it runs in, so a callout that carries a `transactionId` carries
  the same id in its payload, and a `lifecycle` criterion on `transactionId`
  sees it. Before, a scheduled fire's entity carried the id of its last
  committed version until a write, and a `COMMIT_BEFORE_DISPATCH` processor
  with `startNewTxOnDispatch: true` carried the id of the transaction that
  committed before its callout. A callout without a `transactionId` carries
  the `transactionId` of the stored version it describes.
- **One version per entity per transaction, on every backend.** A later write
  of an entity the transaction already wrote replaces its pending version.
  `GET /entity/{id}?transactionId=X` returns X's final entity and reads
  committed versions only (`404 ENTITY_NOT_FOUND` inside X, where PostgreSQL
  returned X's first uncommitted write); `/entity/{id}/changes` and the
  `EntityChange` audit events carry one entry per transaction. Delete then
  recreate in one transaction is one version on PostgreSQL too. A savepoint
  rollback restores the pending version, and a rollback of a create frees the id's model. An
  entity's model stays fixed within a transaction after a same-transaction
  delete. An auto-commit write ignores a transaction id and change type the
  caller supplies, and a pending read in a transaction carries store-assigned
  metadata.
- **Unique keys are checked at commit, on the final entities.** The store
  reads the unique-key definitions from its own stored model;
  `spi.WithUniqueKeys` and `spi.UniqueKeysFromContext` are removed. Two entities that swap key values,
  a chain of moves, and a value freed by re-keying and claimed in one
  transaction now commit on every backend (memory answered `409` on a swap
  or a re-key; sqlite `409` or a commit, by map order; PostgreSQL `409`
  unless the writes freed first). A key a joined callback's write breaks, or a
  partial key its processors' returned data leaves, is now found at the
  owner's commit on PostgreSQL (`409 UNIQUE_VIOLATION`, `422
  INVALID_UNIQUE_KEY`), not on the callback request, as on memory and sqlite.
  Two commits on PostgreSQL that claim each other's values and deadlock
  (`40P01`) answer a retryable `409 CONFLICT`. A scheduled fire follows the
  final entity's keys (memory dropped them, the others kept stale claims) and
  a fire that breaks a key fails at commit.
- **`DELETE /model/...` no longer answers `MODEL_HAS_ENTITIES`.** A model
  with entities is `LOCKED`, and delete answers `MODEL_ALREADY_LOCKED`. The
  model rules are the API's checks. Change a model's state
  or its unique-key definitions only while no transaction that will write
  entities of that model is open.
- **A scheduled fire seals after its schedule functions.** Their callbacks are
  admitted; before, every one was refused `410`. A fire refused at commit on
  a unique key records the doors' text (for example `UNIQUE_VIOLATION:
  ...`) in the task's `lastError`, logged at warn level. A fire whose
  criterion the model refuses records `WORKFLOW_FAILED: ...` with the refusal.
- **SPI.** `WithUniqueKeys` and `UniqueKeysFromContext` are removed.
  New conformance cases: `OneVersionPerTx/*`, `Unique/*`, `Save/ModelReference*`, `Save/NonTx*`,
  `Save/PendingReadCarriesStoreMetadata` and `Save/InTxIgnoresCallerChangeType`;
  `Save/UpdateDoesNotRestampCreationDate` is tightened. A storage plugin that
  does not meet them fails its conformance run.

- **A schema extension commits on its own, never conflicts, and stays when
  the write fails.** A write that extends a model under its `changeLevel`
  (entity create and update, collection create and update, data a workflow
  processor returns; HTTP and gRPC) now commits the extension in a short
  transaction of its own before its entity changes commit, on every backend.
  Two writes that extend the same model both succeed: on PostgreSQL the
  second of two transactions that extended one model in an update,
  collection update or transition was answered `409 CONFLICT` (a transition
  `500`), and the extending transaction held a lock on the model for its
  whole length, callouts included. The extension is visible when the write
  returns, on the node that served it, and may be visible to others earlier;
  other nodes have it when the model cache invalidation broadcast arrives
  (`CYODA_MODEL_CACHE_LEASE` bounds a lost broadcast). It stays if the write
  fails or rolls back — before, PostgreSQL discarded it on its in-transaction
  paths while the other backends kept it. An extension the schema already
  holds writes nothing. A write whose data fills a composite unique key only
  in part, or puts a non-scalar value in a key's field, is refused with
  `422 INVALID_UNIQUE_KEY` before it extends the model. A collection create
  checks every item's key before any item's schema; a collection update
  checks each item's key before that item's schema, so an extension an
  earlier item made stays if a later item is refused, as for any failed
  write. Before, create, collection create and update checked the
  key after extending, and a create that gave a keyed field an object or
  array was answered `422 INVALID_UNIQUE_KEY_DEFINITION`. PATCH checks the
  key before its strict validation, so a PATCH with both a partial key and an
  undeclared field answers `422 INVALID_UNIQUE_KEY`, not `400
  VALIDATION_FAILED`. Every door's `422 INVALID_UNIQUE_KEY` now carries the
  message the store uses, "one or more unique key fields are null or
  invalid" (prefixed with the item's index in a collection). A
  storage failure while extending for processor-returned data answers the
  retryable `503 STORAGE_UNAVAILABLE`, not `500`. A `changeLevel` change on
  a locked model takes effect on each node as its model cache picks it up.
  The SPI's `ModelStore.ExtendSchema` and `ModelStore.Get` contracts change
  to match (`ExtendSchema` never joins the caller's transaction, and the
  caller extends only a `LOCKED` model; `Get` ignores the caller's
  transaction), and
  an out-of-tree storage plugin must follow them. A storage factory must
  also offer `SetApplyFunc` taking a list of deltas
  (`func(base []byte, deltas []SchemaDelta) ([]byte, error)`; the SPI
  conformance suite installs it the same way); cyoda-go refuses to start on
  a factory without it. See `cyoda help models`
  (SCHEMA EXTENSION), `docs/CONSISTENCY.md` §3a and
  `docs/cloud-parity/schema-extensions.md`.

- **`CYODA_SCHEMA_EXTEND_MAX_RETRIES` is removed.** The SQLite backend
  retries a busy write lock during a schema extension until the request
  ends, with no budget, and never answers the contention as an error. The
  variable is no longer read; remove it from deployments.

- **`CYODA_SCHEMA_SAVEPOINT_INTERVAL` counts one model's extensions.** On
  PostgreSQL the interval measured a sequence shared by all models, so on a
  busy system nearly every extension also wrote a savepoint; it now counts
  the deltas of the model since its latest savepoint, as SQLite already did.
  Locking a model no longer writes a savepoint.

- **The negative field-path cache is removed.** A search, conditional
  delete or criterion path check on a path the node's cached schema does
  not hold reads the model once more and then answers
  `400 INVALID_FIELD_PATH` if the path is still unknown; no refusal is
  remembered between requests. Before, a refusal was cached without a
  lease, and could refuse the initiator's own new field on the node that
  served its write.

- **Each callback is all-or-nothing, and a failed callback write fails the
  operation.** A compute member's callback — a request carrying a transaction
  token — now runs in a scope of its own: either all its writes become part of
  the transaction, or none do, and a `2xx` is sent only for a callback whose
  writes were kept. A callback that fails keeps nothing but a schema
  extension it made. Before, a failed
  callback's writes stayed in the transaction, and the operation could commit
  them. A callback answered with a retryable error leaves the transaction
  usable, so it can be sent again in it. A callback write answered with an
  error that is not retryable makes the transaction rollback-only: the callout
  it was made under is stopped, and the operation fails with `409
  TRANSACTION_ROLLBACK_ONLY` whatever the compute member answers (a lost write
  race still answers the retryable `409 CONFLICT`). Under an `ASYNC_NEW_TX`
  processor the mark stops at the processor: it fails, with everything its
  callbacks wrote to entities, and the operation goes on. A callback read that answers a
  `4xx` keeps what it read and marks nothing. An `ASYNC_NEW_TX` processor's
  rollback no longer undoes the acknowledged write of a callback that was not
  under it. A callback whose write reaches a `COMMIT_BEFORE_DISPATCH` processor
  (`409 COMMIT_IN_JOINED_TRANSACTION`) is such a failed write, so its owner now
  fails where before it could commit what the refused workflow had done; so is
  a joined conditional delete that fails, and a joined write whose answer
  passes `CYODA_CALLOUT_JOINED_RESPONSE_MAX_BYTES`. Every commit and rollback
  of the operation's transaction refuses later callbacks; on the in-tree
  backends it first waits for the callbacks still in progress, and on a
  backend with location-independent transactions a callback still in
  progress is refused completion instead. See `cyoda help cluster` and
  `docs/cloud-parity/callback-scopes.md`.

- **New error code `TRANSACTION_ROLLBACK_ONLY` (`409`, not retryable).** The
  operation that owns a transaction gets it when a callback's write failed;
  the message names the code that callback was answered with. A callback under
  the failed part of the transaction gets it too, before it runs, reads
  included. Over gRPC it is the message prefix of the `CLIENT_ERROR` envelope.
  See `cyoda help errors TRANSACTION_ROLLBACK_ONLY`.

- **New error code `TRANSACTION_BUSY` (`503`, retryable).** On the in-tree
  backends a callback whose write runs a workflow with a callout of its own
  pauses while that callout is out, and only that callout's callbacks are
  admitted then. Any other callback of the transaction is refused at once with
  this code, having run nothing; one already queued is refused when the pause
  begins. Before, it waited for the whole of the inner callout. Send the
  callbacks of one transaction in series. See `cyoda help errors
  TRANSACTION_BUSY`.

- **Three callback answers change.** A callback still in progress when its
  callout moved on — the work went to another compute member, or the callout
  ended — is discarded and answered `410 CALLOUT_SUPERSEDED`; before, it was
  waited for, kept and answered normally. A callback whose PostgreSQL session
  ended under it (the connection was lost, or the idle-in-transaction ceiling
  reclaimed the transaction) is answered `404 TRANSACTION_NOT_FOUND`, not
  retryable, where it was the retryable `503 STORAGE_UNAVAILABLE`; the
  operation that owns the transaction keeps the retryable `503`. A callback
  that fails in a transaction which has lost a write race is answered `409
  CONFLICT` with `retryable` false, since a retry in that transaction cannot
  succeed; the owning operation keeps the retryable `409`. A joined
  server-streaming gRPC call that fails sends its error alone, never the frames
  before it.

- **`503 TRANSACTION_NODE_UNAVAILABLE` is retryable when the request was not
  sent to the node that owns the transaction:** that node is not live, the
  peer address guard refused its address, or the connection to it could not be
  opened (on gRPC: the call failed before any of its headers went out). Nothing
  ran, so sending the request again is safe. Once the request may have been
  sent — the connection failed later, or no answer came within
  `CYODA_PROXY_TIMEOUT` — the answer stays not retryable: the outcome of a
  write is unknown. Before, every `TRANSACTION_NODE_UNAVAILABLE` was not
  retryable. See `cyoda help errors TRANSACTION_NODE_UNAVAILABLE`.

- **PostgreSQL: a message saved under a transaction token is no longer part
  of that transaction,** as on memory and SQLite. It survives the rollback of
  the operation the callback joined. Before, on PostgreSQL only, it was rolled
  back with it.

- **An async search's `expirationDate` is when it stops being readable, and
  it stops then.** The status answered `createTime + 24h`, while the job was
  deleted `CYODA_SEARCH_SNAPSHOT_TTL` (default `1h`) after it finished, so a
  client that trusted the date got `404 SEARCH_JOB_NOT_FOUND` for up to 23
  hours of its advertised life. `expirationDate` is now `finishTime` +
  `CYODA_SEARCH_SNAPSHOT_TTL`, and a lower bound (`createTime` + the TTL)
  while the job is `RUNNING`. From that instant on the job's status, results
  and cancel answer `404 SEARCH_JOB_NOT_FOUND` on every backend, whether or
  not the reap (every `CYODA_SEARCH_REAP_INTERVAL`) has deleted it yet;
  before, a job stayed readable until the next reap. The reap and the date
  read one TTL. The gRPC snapshot status now carries `expirationDate` too
  (it was never set). `CYODA_SEARCH_SNAPSHOT_TTL` and
  `CYODA_SEARCH_REAP_INTERVAL` must be > 0: a zero or negative value is a
  startup error (a zero TTL made every finished job reapable at once; a zero
  interval crashed the server once it started). cyoda-go never answers the
  `NOT_FOUND` status; the docs no longer say it does on some backends.

- **A conditional delete without `transactionSize` is atomic on every
  backend.** When deleting one matched entity failed (other than a write
  conflict, or the entity being already gone), PostgreSQL aborted the
  transaction and the request was retried and answered a retryable `409
  CONFLICT`, while memory and SQLite deleted the other entities and answered
  `200` with the failure in `idToError`. Every backend now fails the request
  with that failure's own error and deletes nothing. A `pointInTime`
  selection's already-gone entity is still reported in `idToError`. With
  `transactionSize` each batch is atomic the same way (PostgreSQL answered
  every later id of the batch a spurious failure, or retried the batch as a
  conflict): a failed batch deletes nothing, its error is reported for each
  of its other entities (an entity gone or changed keeps its own entry), and
  the other batches still run. A `pointInTime`
  batched delete whose read of a matched entity's current version fails
  (other than the entity being gone) fails the request before any batch
  runs; it answered a per-id failure. In a request that joins another
  request's transaction, the delete commits and rolls back nothing itself:
  the owner's transaction commits or rolls back as a whole. A joined delete
  that fails keeps nothing, and when its error is not retryable it makes the
  owner's transaction rollback-only (`409 TRANSACTION_ROLLBACK_ONLY`). On memory, a
  transaction that deletes an entity another transaction deleted after its
  snapshot now loses a write race, as
  on SQLite and PostgreSQL, rather than answering it as already gone; on
  SQLite, a failed read inside a transaction is no longer reported as the
  entity being gone. On memory and SQLite, an entity a transaction already
  deleted is gone to it, as on PostgreSQL: deleting it again is "not found"
  (a joined `pointInTime` delete reports it in `idToError`, where it was
  counted as removed), and a delete-all in that transaction leaves its first
  delete, and the user it names, as it was.

- **gRPC: a `SnapshotCancelRequest` for a snapshot that has already ended is
  refused,** as `PUT /search/async/{jobId}/cancel` refuses it: `success`
  false, `error.code` `CLIENT_ERROR` with a `SEARCH_JOB_ALREADY_TERMINAL:`
  message, and `status` the snapshot's own full status (`failureReason` for
  a `FAILED` snapshot). Before, it answered `success` true. On both doors, a
  job that finishes while the cancel is landing is answered the same way;
  before, HTTP answered it as cancelled (`CANCELLED`) while the job's status
  said `SUCCESSFUL` or `FAILED`, and gRPC answered `success` true.

- **A change to the entity during a `COMMIT_BEFORE_DISPATCH` callout answers
  `412 ENTITY_MODIFIED` on every write route.** Another transaction changing
  the entity between the processor's segment commit and the application of
  its result now answers create and create collection (HTTP and gRPC) and
  the HTTP update collection as it answers a single update: `412
  ENTITY_MODIFIED`, not retryable, `properties.entityId` naming the entity,
  and a fixed message. Before, those answered `400 WORKFLOW_FAILED` with the
  engine's text, which named internal transaction ids. A collection request
  still fails whole.

- **`CYODA_PROXY_TIMEOUT` must be greater than zero;** startup fails
  otherwise. It also bounds a platform clock confirmation round and each
  status ask of `GET /platform/cluster`.

- **`memory.NewAsyncSearchStore` is removed** from the memory plugin module;
  the async search store comes from the store factory.

- **Storage plugins: three new obligations for the platform clock.**
  `ScheduledTaskStore.SchedulerActivity` returns the earliest waiting task's
  `NextAttemptTime` and whether any task is running, across all tenants.
  `TransactionManager.LatestRecordedTime` returns the store's floor without
  raising it (zero on a fresh store). `CreateJob` stamps `HeartbeatTime` from
  the store's physical clock, and stale-job reclaim no longer falls back to
  `CreateTime`. Out-of-tree plugins must implement the first two and follow
  the third; see `COMPATIBILITY.md`.

- **Storage plugins: a transaction's own delete is its latest state.**
  `Delete` answers `ErrNotFound` for an entity the transaction already
  deleted, and `DeleteAll` leaves an entity whose latest state in the
  transaction is deleted, with its delete and the attribution recorded with
  it, as it is; the `spitest` cases
  `Transaction/DeleteThenDelete`, `Transaction/DeleteThenDeleteAll` and
  `Transaction/DeleteSaveDelete` check it. Out-of-tree plugins must pass
  them; see `COMPATIBILITY.md`.

- **Storage plugins: `StoreFactory.Ping(ctx) error`.** It reports whether the
  store answers, returns within `ctx` (an error once `ctx` is done) and
  returns an error after `Close`. `GET /platform/cluster` reads it as each
  node's `database` check. The memory plugin fails it only on a done `ctx` or
  after `Close`, sqlite pings its read handle and postgres its main pool.
  Out-of-tree plugins must implement it; see `COMPATIBILITY.md`.

- **`/readyz` fails from the start of shutdown.** On SIGTERM a node answers
  `503` on `/readyz` at once, while it drains, so a load balancer stops
  sending it new requests; before, readiness held until the admin listener
  closed. It still fails after a recovered panic. `GET /health` is unchanged:
  it reflects the recovered panic only and stays `200` while the node
  drains. `/livez` is unconditional, as before.

- **Only M2M clients reach cyoda-go; an application acts for its users
  through an on-behalf-of client.** cyoda-go has no per-user permissions: an
  on-behalf-of client exchanges a user assertion its application signed for
  a token with the client's roles, and every change, audit event, callout
  and message records the user and the client. Application teams start with
  `cyoda help auth integration` — the step-by-step integration guide, with a
  section on moving from OIDC and forwarded identity-provider tokens — and
  `docs/access-to-the-cyoda-api.html`; the entries below give each change.

- **`POST /message` no longer reads `X-User-ID`; a message records the
  attributed user and the executor of the request, returned as `userId`,
  `attributedKind` and `executedBy`.** For a direct client request the
  executor equals the attributed user; for an on-behalf-of request `userId`
  is the user and `executedBy` is the on-behalf-of client.

- **Callouts: `authid`/`authtype` name the attributed principal (the user an
  on-behalf-of request is for, a transaction's origin for a write-back, the
  arming user for a scheduled fire); new `authexecid`/`authexectype` name the
  executor; `authclaims` are the executor's roles. `authctx.Require` gates on
  the executor being a service.** The node that dispatches a callout computes
  both principals once; a callout handed over to another node carries them
  and is sent with them as received. A callout is not sent when either
  principal has no id or an unset or unrecognized kind. A compute node that
  read `authid` as the request's caller reads `authexecid`; `authctx` adds
  `ExecutorType` and `ExecutorID`, and `Require` no longer admits a user
  executor.

- **A callback authenticated with an on-behalf-of token may join only a
  transaction begun for the same user (`403 FORBIDDEN` otherwise).** The
  transaction token binds no caller, and an on-behalf-of write records its own
  user; a compute node presenting one user's transaction token with another
  user's on-behalf-of token is refused (`403 FORBIDDEN`, "an on-behalf-of
  request may join only its own user's transaction"; over gRPC, the RPC's
  error envelope with that message). A compute client's own token joins as
  before, and its writes record the transaction's user, executed by the
  compute client. An on-behalf-of write records the user (`attributedKind`
  `user`) with the on-behalf-of client as `executedBy`.

- **Every API operation requires `ROLE_M2M`, except `GET /account`,
  `GET /platform/clock` and the operations guarded by their admin or operator
  rule: client, trusted-key and key-pair operations, `POST /platform/clock`,
  `GET /platform/cluster` and `/admin`.** The exempt account operation is
  `GET /account` alone; `GET /account/subscriptions` requires the role. A
  caller without it gets `403 FORBIDDEN` ("this operation requires
  ROLE_M2M") before the operation runs, and before a transaction token it
  presents is read; every gRPC method and stream answers `PermissionDenied`,
  except the health `Check`, which needs no token.
  Every M2M client holds `ROLE_M2M`. A `cyoda token` carries only the roles
  it is signed with: the default `ROLE_ADMIN` reaches the admin operations,
  `--roles ROLE_ADMIN,ROLE_M2M` also reaches data. The OpenAPI document lists
  `403` on every operation the rule covers.

- **A compute node must connect with its own client-credentials token (kind
  service, `ROLE_M2M`); an on-behalf-of token cannot open a stream or
  administer. A token whose client is deleted or reset cannot open a stream,
  and a stream closes within a minute after its client is deleted or its
  secret reset.** `startStreaming` with any other token — an on-behalf-of
  token, a `cyoda token`, a token without `ROLE_M2M` — is
  `codes.PermissionDenied`. A stream reads its client once before the member
  joins and then every 60 s, and is refused or closed with
  `codes.Unauthenticated` when the client is gone or its secret generation
  changed, and with `codes.Unavailable` when the client store cannot be read
  or the read does not answer within 60 s; the opening token's expiry does
  not end a stream. The
  tenant admin routes (`/clients*`, `/oauth/keys/trusted*`) and the platform
  operator routes answer an on-behalf-of token with `403 FORBIDDEN`
  ("on-behalf-of tokens cannot administer"), whatever its roles.

- **`POST /tenants/{tenant}/oauth/token`: the token exchange is for on-behalf-of clients only
  and client credentials for the others (`400 unauthorized_client`); exchange
  failures answer `invalid_request` (was `invalid_grant`); the assertion must
  carry `aud` = the cyoda issuer and `exp − iat` ≤ 300 s; the issued token
  carries the client's roles, never the assertion's; `expires_in` is the
  token's remaining life; client tokens carry `cgen`.** Also: the exchange
  refuses the RFC 8693 parameters `actor_token`, `actor_token_type`,
  `resource`, `audience`, `scope` and `requested_token_type`, even empty
  (`400 invalid_request`); the token's `exp` is the earlier of the
  assertion's `exp` and now + `CYODA_JWT_EXPIRY_SECONDS`; the only accepted
  `subject_token_type` is `urn:ietf:params:oauth:token-type:jwt`; a client
  store that is unavailable answers `503 temporarily_unavailable` with
  `Retry-After` (was `500`); a `401` carries `WWW-Authenticate: Basic realm="cyoda"`; a
  method other than `POST` is the endpoint's OAuth-shaped
  `405 method_not_allowed` with `Allow: POST` (a `GET` used to fall through to the
  authenticated API and answer `401`); `grant_type`, `subject_token` and
  `subject_token_type` are read from the form body only, never the query
  string; a request whose `Content-Type` is not
  `application/x-www-form-urlencoded` (a `charset` parameter is accepted)
  is `400 invalid_request` before the client authenticates, and its body is
  never read; a form body over 1 MiB or one that does not parse is
  `400 invalid_request`. Error descriptions are fixed and never repeat the
  user id, tenant or key id. `ErrorResponseDto.error` drops `invalid_grant`
  (no longer sent) and `invalid_scope` (never sent) and adds
  `temporarily_unavailable`.

- **The OIDC provider endpoints (`/oauth/oidc/providers*`), their error codes
  and the `CYODA_OIDC_*` settings are removed.** Users reach cyoda-go only
  through an application's M2M client; see `auth.tokens`.

- **The user id `system` (any letter case) is reserved and refused everywhere
  a user id is accepted.** It is the platform principal that executes
  scheduled firings. The check is part of the one user-id rule (see the
  user-identifier entry below).

- **`CYODA_IAM_MODE` must be `mock` or `jwt`.** Any other value used to start
  the server with mock authentication, so every request ran as the mock
  admin, and without the mock-mode warning. The server now refuses to start.
  This is enforced in `app.New` itself, so every binary built on it — not
  only the `cyoda` binary's own startup checks — is covered. `CYODA_REQUIRE_JWT`
  and the CORS allowlist settings are now enforced there too.

- **The bootstrap M2M client is removed; `cyoda token` signs the first admin
  token.** `CYODA_BOOTSTRAP_CLIENT_ID`, `CYODA_BOOTSTRAP_CLIENT_SECRET`,
  `CYODA_BOOTSTRAP_CLIENT_SECRET_FILE`, `CYODA_BOOTSTRAP_TENANT_ID`,
  `CYODA_BOOTSTRAP_USER_ID` and `CYODA_BOOTSTRAP_ROLES` are gone, and so are
  the Helm chart's `bootstrap.*` values, its bootstrap Secret and the
  matching ConfigMap keys. A leftover variable is ignored like any unknown
  one; a token request that relied on the client it created fails with
  `401`. Whoever holds `CYODA_JWT_SIGNING_KEY` can already sign any admin
  token, so the client was a second root credential, weaker than the first.
  Use `cyoda token --tenant <tenant>` instead: it signs a short-lived admin
  token offline with the signing key. In Kubernetes run
  `kubectl exec <pod> -- /cyoda token --tenant <tenant>`, in Docker Compose
  `docker compose exec <service> /cyoda token --tenant <tenant>`; the
  container already holds the key. Create the M2M clients that applications
  and compute nodes use with that token (`POST /clients`). With the variables
  gone, a tenant id enters cyoda-go from outside it only through the
  `caas_org_id` claim, the token URL's `{tenant}` segment and
  `cyoda token --tenant`. See `cyoda help cli token`.

- **`CYODA_JWT_EXPIRY_SECONDS` must be an integer from 1 to 3600, and now
  defaults to 300 (was 3600).** The server used to replace a non-numeric
  value with 3600 and accept 0, a negative value, or anything up to 31622400
  (366 days), issuing tokens that had already expired or lived for up to a
  year; it now refuses to start, and `cyoda token` exits 1, for any value
  outside 1–3600; unset or empty means 300. A revoked M2M client's issued
  tokens therefore now end within at most an hour, down from up to a year.
  The Helm chart's `jwt.expirySeconds` has the same default and upper bound.

- **An empty `CYODA_JWT_ISSUER` is refused.** The server used to start with
  it and issue tokens with an empty `iss`; it now refuses to start, and
  `cyoda token` exits 1. Unset still means the default `cyoda`. The Helm
  chart's schema refuses an empty `jwt.issuer`.

- **A rotation no longer ends the signing key from `CYODA_JWT_SIGNING_KEY`,
  and an invalidated key pair verifies until the end of its grace period.**
  `invalidateCurrent` on `POST /oauth/keys/keypair` ends issued key pairs
  only, the first rotation included; it used to invalidate the bootstrap key
  too. The bootstrap key stays active and signs again whenever no issued key
  pair is active and inside its window, so `cyoda token`
  keeps working through routine key management. Only an invalidate or
  `DELETE` that names its key id ends it, and the node that takes the call
  logs a WARN that tokens from `cyoda token` are refused once any grace
  period ends. A rotation therefore does not end a leaked token that the
  bootstrap key signed: revoke the key pair named by the `kid` in the
  token's header. An invalidated key pair, issued or the bootstrap key,
  never signs again unless reactivated, but tokens it signed keep verifying
  until the end of its grace period (`gracePeriodSec`, or
  `invalidateGracePeriodSec` on a rotation; never past its `validTo`).
  Before, it stopped verifying at once and the grace period only kept its
  public key in JWKS. The default grace period is still 0, which ends
  verification at once; invalidating again with 0, or `DELETE`, cuts a
  running grace period short. See `cyoda help config auth`
  ("JWT signing keypair rotation") and
  `docs/cloud-parity/signing-key-window.md`.

- **A key pair's invalidation grace period is at most 3600 s, the longest
  token lifetime (was 366 days).** `gracePeriodSec` on
  `POST /oauth/keys/keypair/{keyId}/invalidate` and
  `invalidateGracePeriodSec` on `POST /oauth/keys/keypair` over 3600 are
  `400 BAD_REQUEST`; the OpenAPI maximum of both is 3600. No token outlives
  3600 s, so a longer grace only kept a revoked key verifying.

- **Signing key pairs have no audience: `audience` is removed from key-pair
  issue and from `GET /oauth/keys/keypair/current`, and
  `CYODA_JWT_BOOTSTRAP_AUDIENCE` is removed.** The newest active key pair
  signs every token.

- **Trusted keys: key ids are unique per tenant (the cross-tenant `409
  KEY_OWNED_BY_DIFFERENT_TENANT` is gone); `audience` and the invalidation
  grace period are removed — invalidating a key ends it at once and the
  invalidate request has no body; every token exchange reads the key from the
  store; `GET /oauth/keys/trusted` can answer `500`/`503`.** See `cyoda help
  auth trusted-keys`.

- **Trusted-key registration refuses a JWK with a private member or a small
  modulus, and stores only the public members.** A JWK that carries `d`,
  `p`, `q`, `dp`, `dq`, `qi` or `oth` is `400 BAD_REQUEST`, and the detail
  names the member; an RSA modulus under 2048 bits is `400 BAD_REQUEST`; a
  non-string `alg` or `use` is `400 BAD_REQUEST`. Before, the request's JWK
  was stored as sent and returned by register and list, private members
  included. Now register and list return, and the store holds, only `kty`,
  `kid` (the `keyId`), `n` and `e`, plus `alg` and `use` when sent.

- **Tokens are mapped strictly: a token with both `scopes` and `user_roles`,
  or with `act` but no `scopes`, is refused. `CYODA_IAM_MOCK_KIND` defaults
  to `service`, and any value but `user`, `service` or `system` refuses to
  start.** A token with `act` is a user acting through the client
  named in `act.sub`, which must be an object holding a client id; a token
  with `scopes` and no `act` is a client; a token with `user_roles` is the
  operator's `cyoda token`. A `cgen` claim must be a non-negative integer.
  The token exchange now issues OBO tokens with the M2M client's roles in
  `scopes`; the subject token's roles are ignored.

- **Signing key pairs are shared and persisted by the cluster.** See
  `cyoda help config auth` ("JWT signing keypair rotation") and
  `docs/cloud-parity/signing-key-pairs.md`.
  - JWT signing key pairs (`/oauth/keys/keypair*`) and the bootstrap key's
    invalidate/reactivate/delete state now live in the SYSTEM-tenant KV store.
    Every node keeps a copy, updated by a change message on every write and
    re-read from the store periodically as a backstop.
  - They survive a restart on a persistent backend (not on the memory
    backend).
  - Token verification now depends on that store. A node that
    cannot read it for 10 reconcile intervals fails closed and refuses every
    key: `401` on verification, `503` with `Retry-After` on JWKS. It does not
    serve a stale answer.
  - Before, `current`, `invalidate`, `reactivate` and `delete` mapped every
    failure of the store call to `404`. `POST /oauth/keys/keypair` already
    answered `500` for a store or key-generation failure.
  - All five endpoints now answer `500` with a ticket for an ordinary store or
    vault failure.
  - `issue`, `invalidate`, `reactivate` and `delete` read or write the store
    directly. They answer `503 STORAGE_UNAVAILABLE` when the store reports
    itself unavailable.
  - `current` and JWKS never touch the store on this path. They answer
    `503 STORAGE_UNAVAILABLE` only when their node copy is stale (JWKS: with
    `Retry-After`).
  - `404` is reserved for a key pair that is not found, retired, a foreign
    bootstrap record or a deleted bootstrap key.
  - `invalidate` and `reactivate` also answer `404` for an undecodable record.
    `delete` always succeeds on one (`200`): it replaces the record with a
    deleted bootstrap-state record. A record at a key that cannot be a key id
    is ignored and logged; it does not block signing.
  - `delete`, `invalidate` and `reactivate` answer `400 BAD_REQUEST` for a
    `keyId` that is not 32 lowercase hex characters (was `404`). Every issued
    and bootstrap key id has that form.
  - A broken (unopenable) key pair still answers `200` on `invalidate`,
    `reactivate` and `delete`. It fails only on `current`, with `500` not
    `404`, if it wins signer selection.
  - `POST /tenants/{tenant}/oauth/token`'s existing `500 server_error` has new causes: a broken
    selected key pair, any undecodable record, or a stale store. An
    undecodable record blocks all signing, not only its own key's.
  - A restart no longer restores a revoked bootstrap key. Invalidating,
    reactivating or deleting it through the API is now durable.
  - Deleting the bootstrap key is permanent for that key. Replacing
    `CYODA_JWT_SIGNING_KEY` afterwards starts a fresh bootstrap key with no
    stored state; it does not undelete the old one.
  - Replacing `CYODA_JWT_SIGNING_KEY` retires every key pair the old key
    owned: they stop signing, verifying and appearing in JWKS. A private key
    is sealed at rest under a key derived from the bootstrap key, so the new
    key cannot open them. Restoring the old key brings them back.

- **M2M clients are stored and shared by the cluster.** A client created with
  `POST /clients` existed only in the memory of the node that created it: it
  could get a token from that node only, and a restart lost it. Clients now
  live in the SYSTEM-tenant KV store, and every call reads the store. A
  create, reset or delete takes effect on every node when it returns, and
  clients survive a restart on a persistent backend (not on the memory
  backend). See `cyoda help auth clients`.
  - `POST /tenants/{tenant}/oauth/token` answers `500 server_error` with a
    ticket when the client store fails, or holds a record for the client id
    that does not decode. It used to answer `401 invalid_client`. A client id
    that does not match `^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$` is
    `401 invalid_client` without a store read.
  - `DELETE /clients/{clientId}` and `PUT /clients/{clientId}/secret` answer
    `500` with a ticket when the store fails, or `503 STORAGE_UNAVAILABLE`
    when it reports itself unavailable. They used to answer
    `404 M2M_CLIENT_NOT_FOUND`. `GET /clients` can answer `500` or `503` the
    same way.
  - A record that does not decode is left out of `GET /clients` and logged at
    ERROR, and still counts toward the cap; `DELETE` removes it, and a reset
    of it answers `500`.
  - Creates and secret resets are conditional writes (as is the clean-up
    after a failed one), so concurrent changes resolve without a lost
    update; a delete is not, and always wins. Of two creates of one client
    id exactly one succeeds and the other answers `409 M2M_CLIENT_EXISTS`.
    A secret reset that loses a race with another change answers
    `409 CONFLICT`, which is retryable. The cap is checked on each node
    before the write, so concurrent creates on several nodes can exceed it by
    one client per node.

- **Model and workflow administration never runs inside a transaction.** A
  request carrying a transaction token — the `X-Tx-Token` header a compute
  member echoes on a callback — was joined to that transaction on every
  route, so a processor could import a workflow, or import, lock, unlock,
  delete, change the level of or set the unique keys of a model, inside the
  running transition's transaction; over gRPC, `entityModelManage` ignored
  the `tx-token` metadata and ran the change in a transaction of its own.
  Each of those requests is now refused when it carries a token, with the
  new `400 MODEL_ADMIN_IN_JOINED_TRANSACTION` (not retryable): on HTTP by
  the node that receives the request, before the token is verified — so in
  a cluster before the request would be routed to the transaction's owner,
  and in the join layer before any transaction lock is taken — and nothing
  is read or written; on gRPC in the request's own response envelope. The read-only model and workflow operations are
  unaffected, and every entity operation still joins. A workflow import
  therefore always owns its transaction: the joined-import case — its
  removal of unscheduled tasks running unretried in the owner's transaction
  — is gone from the import's `409 CONFLICT`. A compute member that needs to
  administer a model makes the request without the token. See
  `cyoda help errors MODEL_ADMIN_IN_JOINED_TRANSACTION` and
  `docs/cloud-parity/model-administration-not-joined.md`.

- **Workflow import refuses a `schedule.delayMs` sent beside a
  `schedule.function`, whatever its value.** `TransitionScheduleDto`
  publishes `delayMs` as `minimum: 1` and mutually exclusive with
  `function`, but import accepted `"delayMs": 0` and `"delayMs": null`
  beside a function and ignored them: the decoded delay is a plain integer,
  so a sent `0` or `null` looked the same as an omitted field. Import now
  reads the raw request and answers `400 VALIDATION_FAILED`, naming the
  workflow, state and transition. The v0.8.3 and v0.8.4 exporters wrote
  `"delayMs": 0` beside every `function`, so their exports no longer import
  unchanged: remove the `delayMs` field and import again. Recorded as a
  tightening of schema 1.5 in `docs/workflow-schema-versioning.md`; no
  workflow schema version change. See `cyoda help workflows`.

- **Reactivating a trusted key is held to the per-tenant cap**
  (`400 TRUSTED_KEY_CAP_REACHED`, which reactivation could not return
  before). The cap counts every active key whose `validTo` has not passed;
  an invalidated key frees its slot at once, and a registration with
  `invalidatePrevious` is never refused by it. A reactivation that succeeded
  before can now be refused: delete or invalidate an old key first.

- **A tenant identifier has a grammar:
  `^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`.** 1 to 100 bytes, the first an ASCII
  letter or digit, the rest letters, digits, `.`, `_` and `-`; case is
  preserved and significant. It is enforced at each place a tenant id
  enters cyoda-go from outside it: the `caas_org_id` JWT claim, which covers
  every authenticated HTTP request and every authenticated gRPC method,
  since gRPC delegates to the same authenticator; the `{tenant}` segment of
  the token URL; and `cyoda token --tenant`, before it signs. A token whose claim falls
  outside the grammar is an **ordinary `401`** with the uniform RFC 9457
  problem detail, indistinguishable from any other bad token; over gRPC it
  is `codes.Unauthenticated`. Every tenant either tier ships or uses today is
  admitted: `SYSTEM`, `CYODA`, `mock-tenant`,
  `riskblocs`, `tenant-abc-123`, canonical UUIDs, 32-character hex ids and
  bare numerics. One further operator-facing tenant value, the non-JWT IAM
  mode's `MockTenantID`, is covered by a test rather than by the check: it
  has no environment binding, so it is a compiled-in default rather than an
  ingress, and a unit test pins it — with every other shipped tenant
  constant — against the grammar. No new error code. The contract, the
  evidence behind the
  charset and the 100-byte cap, and the Cloud-side action item (**CP-3968**
  — Cloud constrains `caas_org_id` nowhere today, so a Cloud-issued token
  outside the grammar becomes a silent `401` rather than a diagnosable
  rejection) are recorded in `docs/cloud-parity/tenant-id-grammar.md`.

- **A user identifier must be valid UTF-8, 1 to 255 characters, with no
  control character (U+0000–U+001F, U+007F–U+009F), no noncharacter and no
  U+FFFD.** Characters, not bytes; any other character is admitted and
  nothing is normalised. The excluded characters are those the CloudEvents
  spec forbids in a string attribute — the user id is sent to compute nodes
  as `authid` — plus U+FFFD, which a JSON decoder puts in place of every
  invalid byte, so two different claims can no longer name one user; and
  the user id `system` is reserved. The rule applies at every place a
  principal's user id enters cyoda-go from outside it, through one check,
  `common.ValidateUserID`. A token's `caas_user_id` claim (or `sub` when
  `caas_user_id` is absent) outside the rule is an **ordinary `401`** with the uniform
  problem detail, and `codes.Unauthenticated` over gRPC; the server log gives
  the reason, never the value. A `caas_user_id` that is present but empty,
  not a string, or outside the rule is rejected; it no longer falls back to
  `sub`. A user assertion whose `sub` is outside the rule is refused by the
  token exchange with **`400 invalid_request`** — before, it was exchanged for
  a token that every later request rejected. `cyoda token --user` checks the rule too before
  it signs. No new error code. The
  contract and the Cloud comparison are in
  `docs/cloud-parity/user-id-rule.md`. (#594, from a contribution in #597.)

- **A criterion and a scheduled transition's `function` are tried on another
  compute member when an answer is lost — with no opt-in.** Both are repeat-safe
  by rule: they must have no effects. One that does have effects can now run
  twice for a single callout, possibly at the same time on two members. A
  processor is repeated only when its `config` declares the new
  `idempotent: true`. Move a criterion or a schedule function that has effects
  into a processor, and declare `idempotent` on a processor only when a repeat
  is safe everywhere it reaches — in cyoda-go and in every system it touches.
  See `docs/cloud-parity/callout-failover.md`.

- **A criteria answer that omits `matches` is refused instead of read as
  `false`.** A compute member that reports no failure and gives no verdict
  gave no answer to the criterion, and a criterion decides a transition: the
  callout now ends as an answer that could not be read (`400 WORKFLOW_FAILED`,
  not retryable) where it used to block the transition as if the member had said
  `false`. A member of another node's was already refused this way; both sides
  now agree. A compute member that relied on omitting the field must send it, and
  the published schema tree (`cyoda help cloudevents json`) states the
  requirement, so a generated SDK carries it.
  The member's `reason` is kept to its first 2048 characters, marked with `…`
  when cut — its own wider allowance, unlike every other piece of a member's
  free text, since the reason is the criterion's business explanation for
  refusing a transition rather than a diagnostic. See `cyoda help grpc` and
  `docs/cloud-parity/callout-failover.md`.

- **A callout with no compute member waits before it fails, on a single node
  too.** `CYODA_DISPATCH_WAIT_TIMEOUT` (default `5s`) was a cluster-only poll;
  it is the one way a callout waits for a compute member to exist — once per
  callout, in total, woken by a member attaching rather than polled, whatever
  the `retryPolicy` and whatever the execution mode. A single node with no
  matching member attached answered `503 NO_COMPUTE_MEMBER_FOR_TAG` at once and
  answers it after five seconds. The wait costs no try. Set the value to `0` for
  the old behaviour. See `docs/cloud-parity/callout-failover.md`.

- **A client may see the new `503 CALLOUT_FAILED` (retryable).** It is what a
  callout answers once more than one of its tries failed, and it lists them. A
  callout that made exactly one try still answers that try's own code —
  `DISPATCH_TIMEOUT`, `COMPUTE_MEMBER_DISCONNECTED` or
  `DISPATCH_FORWARD_FAILED`, for example. A client that switches on the code
  should treat it as it treats those. See `cyoda help errors CALLOUT_FAILED`.

- **A client's own timeout ending a callout answers `408 TRANSACTION_TIMEOUT`,
  not a retryable `503 DISPATCH_FORWARD_FAILED`.** A request cancelled by its
  client during a cross-node callout ends with the request's own cancellation
  rather than with the callout's. A client that retried on the `503` should read
  the `408` instead. See `docs/cloud-parity/callout-failover.md`.

- **A request carrying a transaction token is accepted only while the callout it
  was issued for is still that compute member's.** Until now it was accepted
  until the transaction closed. The refusals are decided in this order, and the
  first that applies is the answer: `401` for a token that does not verify, or
  that names no callout because an earlier version minted it;
  `410 TRANSACTION_EXPIRED` past the token's own life — so an expired token on a
  transaction that has also ended reads `410`, not `404`; `403` for a token
  presented by another tenant; `404 TRANSACTION_NOT_FOUND` once the transaction
  has ended, as before; and `410 CALLOUT_SUPERSEDED` (not retryable) once
  cyoda-go has given the work to another compute member or the callout has
  ended. A compute member that is refused must stop working on that callout:
  nothing further it sends under that token is accepted, and an answer it does
  send for the callout is discarded. A refused joined gRPC server-streaming
  request now carries the request id in its error envelope where it used to
  carry none: the request message is received before the token is judged, so
  the `403`, the `404` and the `410 CALLOUT_SUPERSEDED` name it. The two
  decided before the message is read at all — the `401` and the
  `410 TRANSACTION_EXPIRED` — carry no id. See
  `docs/cloud-parity/callout-failover.md`.

- **`CYODA_TX_TOKEN_TTL` is removed.** The transaction token given to a compute
  member no longer has a fixed life: it is minted per try and lives for that
  try's answer limit plus `CYODA_CALLOUT_PASS_ALLOWANCE` (default `30s`). The
  variable is ignored if set; remove it from deployment configuration.

- **On the in-tree backends, every request that joins a transaction holds that
  transaction's lock — a read as much as a write.** Two callbacks of one transaction used to run at
  once; on the in-tree backends they are served one at a time, so a compute member that parallelises its
  callbacks for speed gains nothing by it. The pass is verified before the
  request is read, the request is read whole before the lock is taken and its
  response is sent after the lock is released, and a joined request that holds
  the lock is not cancelled by its client going away: a deadline a compute
  member sets on its own callback no longer abandons work already under way. A
  callback still waiting for the lock, which has touched nothing, is dropped
  when its member goes away. An over-size joined body is refused with `413`, the
  same as an unjoined one; a pass that fails verification is refused before the
  body is read; and a joined answer over
  `CYODA_CALLOUT_JOINED_RESPONSE_MAX_BYTES` (default 10 MiB), held in memory
  while the lock is, fails the request with `413 JOINED_RESPONSE_TOO_LARGE`
  rather than being sent in part. The lock is
  still given up for the length of any callout the callback itself makes.
  See `docs/cloud-parity/callout-failover.md`.

- **Every node of a cluster must run this version, and every node needs its own
  `CYODA_NODE_ID`.** The message by which one node hands a callout to another
  changed: requests are bound to their direction and to the id of the node they
  are sealed for, the answer is sealed for the one request it answers and for
  that same node, and the payload states the outcome explicitly. The node id is
  not sent — the sender names the node whose address it looked up, the receiver
  names itself — so a hand-over opens only on the node it was meant for, and two
  nodes sharing one id would open each other's. The entity's payload travels
  base64-encoded, byte for byte in both directions, so that what a compute member
  is handed and what the platform persists are the bytes the store holds. A
  mixed-version cluster cannot hand a callout over: a node of this version
  treats an answer it cannot authenticate as lost, and an older node cannot read
  what this one sends. Stop the cluster to upgrade it; there is no rolling
  upgrade across this change. A node of an earlier version also fires scheduled
  tasks without claiming them, so in a mixed cluster a task can run twice. See
  `docs/cloud-parity/callout-failover.md` and
  `docs/cloud-parity/scheduled-transitions.md`.

- **A node whose identity does not fit the cluster's membership metadata refuses
  to start.** The metadata carries `CYODA_NODE_ID`, `CYODA_NODE_ADDR` and
  `CYODA_GRPC_NODE_ADDR`, and the membership library caps it at 512 bytes; a
  node that could not publish them used to start and be invisible to its peers
  (see Fixed). Shorten whichever of the three is long — the startup error names
  the three and the byte counts.

- **Workflow import refuses three things it used to accept**, under every schema
  version: a `retryPolicy` other than `NONE`, `FIXED` or empty on a
  `function`-type criterion and on a scheduled transition's `function` (both
  were accepted and ignored; a processor's was already refused), and a
  `responseTimeoutMs` — on a processor, a criterion function or a schedule
  function — that is negative or above `CYODA_CALLOUT_RESPONSE_TIMEOUT_MAX_MS`
  (default `60000`). Each answers `400 VALIDATION_FAILED` naming the workflow,
  state, transition and callout. The bound is a server setting: a workflow
  exported from one deployment can be refused by another with a lower bound.
  See `docs/workflow-schema-versioning.md`.

- **An audit-events cursor from before this change no longer decodes and
  answers `400 BAD_REQUEST`.** `nextCursor` is now the sort key (see the
  Changed entry below) of the last event on the page, not an offset into a
  list rebuilt per request. Until now an unparsable cursor was silently
  read as offset 0, restarting the walk from the first page. There are no
  production instances, so no cursor issued before this change needs to
  keep working. See `cyoda help audit`.

- **Every scheduled run has one owner, and the scheduler never runs a processor
  twice unless it is declared `idempotent`.** Every node claims due scheduled
  transitions from storage and runs them itself. A claimed task has one owner at
  a time, every write of the run is checked against that claim, and another node
  takes a task over only after the owner's heartbeats have stopped for
  `CYODA_SCHEDULER_STALE_AFTER` (default `2m`). Before, one node scanned and
  handed tasks round robin to its peers, and a task still running after 30
  seconds was started a second time, so its processors could run twice. Now,
  before a processor that is not declared `idempotent` is sent to a compute
  member, the owner marks the task; if that processor may have reached a member
  and the run does not commit, the task ends `FAILED` and is not run again. A
  run that failed with nothing unsafe handed off is retried, with a delay that
  doubles from `CYODA_SCHEDULER_RETRY_DELAY` (`30s`) up to
  `CYODA_SCHEDULER_RETRY_DELAY_MAX` (`15m`), until the transition's `timeoutMs`
  passes, or without end when it has none. **A scheduled processor that is safe
  to repeat must now declare `idempotent: true` to be retried.** See
  `cyoda help workflows` and `docs/cloud-parity/scheduled-transitions.md`.

- **A scheduled task can end `FAILED`, and a failed task never moves its
  entity.** The reasons are `UNSAFE_WORK_NOT_COMPLETED`,
  `STOPPED_AFTER_PARTIAL_COMMIT`, `EXPIRED_AFTER_FAILED_ATTEMPTS`,
  `OWNER_LOST_REPEATEDLY` (after `CYODA_SCHEDULER_MAX_LOST_OWNERS`, default `3`)
  and `RUN_PANICKED`. A `FAILED` task is kept, listed by the new
  `GET /scheduled-tasks` (see Added), counted in `cyoda.scheduler.runs`, logged
  at ERROR with a ticket, and recorded on the entity as the new audit event
  `SCHEDULED_TRANSITION_FAIL`. An entity write in the source state arms it
  afresh; leaving the state, a workflow import that stops scheduling it, or
  deleting the entity removes it. Lateness changes with it: a task picked up
  after its deadline on its first attempt is still expired
  (`SCHEDULED_TRANSITION_EXPIRE`), but one that had already failed or lost an
  owner now ends `FAILED` (`EXPIRED_AFTER_FAILED_ATTEMPTS`) instead of being
  dropped, and the grace band above `timeoutMs` is gone. A client that reads the
  audit event type must accept the new value. See
  `docs/cloud-parity/scheduled-transitions.md`.

- **One scheduled transition of an entity runs at a time.** While one of an
  entity's scheduled transitions is running, its others are not claimed; they
  run after it ends. See `cyoda help workflows` and `docs/plugins/POSTGRES.md`.

- **Entity writes, deletes and workflow imports remove scheduled tasks, and can
  answer a retryable `409 CONFLICT` when they race the scheduler.** A write that
  re-binds an entity to a workflow that does not schedule a pending transition
  now removes the task at the write, recorded as `SCHEDULED_TRANSITION_CANCEL`;
  before, the task stayed until it came due. Deleting entities removes their
  tasks in the same transaction, and a workflow import removes the model's tasks
  that no workflow schedules any more. When the scheduler has written one of
  those task rows after the client's write began, the write fails with a
  retryable `409 CONFLICT` — the answer a write racing the fire itself already
  got. Deletes and imports retry on the server three times first; a batched
  conditional delete reports the conflict per entity instead of `409`. Two
  operations can now answer `409` and declare it:
  `DELETE /entity/{entityId}` and
  `POST /model/{entityName}/{modelVersion}/workflow/import`; repeating the same
  import completes it. The conditional and delete-all
  `DELETE /entity/{entityName}/{modelVersion}` can now answer `CONFLICT` under
  its existing `409`, which before was only `DELETE_NOT_CONVERGED`. See
  `cyoda help errors CONFLICT` and
  `docs/cloud-parity/scheduled-transitions.md`.

- **A write race lost inside a transaction answers a retryable `409 CONFLICT`,
  whatever the transaction did after it, on every backend.** On PostgreSQL a
  statement that loses a write race (serialization failure or deadlock) aborts
  the transaction, and every later statement in it is refused. Those later
  refusals were read as faults of their own: a ticketed `500`; a
  `400 WORKFLOW_FAILED` when a processor's joined callback had lost the race and
  the processor then failed on it; or `412 ENTITY_MODIFIED` when the statement
  that met the aborted transaction was the engine's `If-Match` compare. Each is
  now the retryable `409 CONFLICT` — after a failed processor the engine probes
  the transaction to tell the two apart — and so it is inside an `ASYNC_NEW_TX`
  processor. `412` is kept for a request whose own `If-Match` precondition does
  not hold. Memory and SQLite, which find a lost race only at commit, answered
  `400 WORKFLOW_FAILED` when a `SYNC`, `ASYNC_SAME_TX` or
  `COMMIT_BEFORE_DISPATCH` (`startNewTxOnDispatch`) processor failed after its
  joined callback's write had lost a race; they now answer the same `409`. The
  engine asks the new required SPI method `TransactionManager.LostRace` after a
  failed dispatch, and keeps the processor's failure attached to the error.
  Needs the matching cyoda-go-spi release: new `ScheduledTaskStore` contract,
  `TransactionManager.LostRace`, fenced `AsyncSearchStore.ClearResults`,
  `ErrTaskBusy`/`ErrStaleClaim`/`ErrMarkedByAnotherClaim` (`ErrStaleClaim`
  existed; the scheduled-task store and `ClearResults` now return it too).
  Rolling back an `ASYNC_NEW_TX` processor's savepoint no longer
  forgets a race that a write inside it had already lost, to an entity or to a
  scheduled task's row: the transaction fails with the same `409`, even when
  the processor then failed and its savepoint was rolled back, where before it
  committed — on PostgreSQL, memory and SQLite alike. A write that another
  transaction commits after the rollback does not conflict. A client that took
  those `500`, `400` and `412` answers as final should retry on the `409`. See
  `cyoda help errors CONFLICT` and `cyoda help workflows`.

- **`If-Match` states the version an update starts from, and is checked once,
  when the update's transition starts.** This holds on `PUT` and `PATCH` of
  one entity, for each item of a collection `PUT` and for the gRPC
  `EntityPatchRequest`. The server compares the value with the entity as the
  update's transaction reads it, before any criterion or processor runs. A
  write to the entity later in the same transaction no longer fails it: an
  update whose processor wrote the entity through a callback that joined the
  transaction answered `412 ENTITY_MODIFIED` on every backend, although
  nobody else had written the entity; it now succeeds and keeps that write. A
  change that another transaction commits after the update's read is a lost
  race and answers the retryable `409 CONFLICT` on every backend, where it
  could answer `412` before; a collection with such an item now fails whole
  with `409` instead of listing the item in `failed[]`. A stale `If-Match`
  on a collection item now keeps `STATE_MACHINE_START` and
  `TRANSITION_ABORTED` in the audit log and none of the transition's other
  audit events; on the single-update doors the transaction rolls back and
  keeps no event, as before. See `cyoda help errors ENTITY_MODIFIED`
  and `docs/cloud-parity/entity-if-match.md`.

- **Scheduler settings are replaced.** No longer read:
  `CYODA_SCHEDULER_DISTRIBUTION`, `CYODA_SCHEDULER_COORDINATOR`,
  `CYODA_SCHEDULER_REDISPATCH_BACKOFF`, `CYODA_SCHEDULER_BATCH_SIZE`,
  `CYODA_SCHEDULER_EXPIRY_GRACE` and `CYODA_DISPATCH_FORWARD_TIMEOUT` (the
  node-to-node call that delegated a scheduled transition is gone). New:
  `CYODA_SCHEDULER_MAX_RUNS` (`8`), `CYODA_SCHEDULER_MAX_RUNS_PER_TENANT` (`4`),
  `CYODA_SCHEDULER_HEARTBEAT_INTERVAL` (`15s`), `CYODA_SCHEDULER_STALE_AFTER`
  (`2m`, at least `50s + 3 ×` the heartbeat interval, the same on every node),
  `CYODA_SCHEDULER_MAX_LOST_OWNERS` (`3`), `CYODA_SCHEDULER_RETRY_DELAY`
  (`30s`), `CYODA_SCHEDULER_RETRY_DELAY_MAX` (`15m`),
  `CYODA_SCHEDULER_SHUTDOWN_DRAIN` (`20s`) and, on PostgreSQL,
  `CYODA_POSTGRES_SCHEDULER_CONNS` (`10`, at least `2`) — a second pool, so a
  node uses up to eleven more connections. `CYODA_SCHEDULER_SCAN_INTERVAL` must
  now be `> 0`. An invalid value fails startup. See
  `cyoda help config scheduler`.

- **A node can take more than six minutes to shut down, and the Helm chart
  gives it 390 seconds.** On a signal the scheduler drains its runs before the
  servers drain, and a run with a processor in flight that is not declared
  `idempotent` is allowed to finish rather than be cut and end `FAILED`. The
  worst case from signal to exit is
  `max(CYODA_SCHEDULER_SHUTDOWN_DRAIN + 10s, callout deadline) + 100s`, where
  the callout deadline is `(1 + CYODA_RETRY_FIXED_NUM_RETRIES) ×
  CYODA_CALLOUT_RESPONSE_TIMEOUT_MAX_MS + CYODA_DISPATCH_WAIT_TIMEOUT +
  CYODA_CALLOUT_HANDOVER_ALLOWANCE` — 375 s at the defaults, and 130 s when no
  such processor is in flight. The chart (`0.9.0`) sets
  `terminationGracePeriodSeconds: 390`, where Kubernetes' default is 30. Raise
  it when you raise those settings. See `cyoda help run` and
  `cyoda help helm`.

- **Platform-wide admin endpoints need a platform operator.** The signing
  key-pair endpoints (`/oauth/keys/keypair*`), `/admin/log-level` and
  `/admin/trace-sampler` accept only `ROLE_ADMIN` in the tenant `PLATFORM`;
  an admin of any other tenant gets `403 FORBIDDEN`. Get an operator token
  with `cyoda token --tenant PLATFORM`, or create an admin M2M client in
  `PLATFORM`. Before this, any tenant's admin could revoke the signing key
  for the whole cluster. See `cyoda help cli token`.

- **`POST /admin/log-level` silently substituted `info` for an unrecognised
  level.** It now answers `400 BAD_REQUEST` naming the accepted values
  (`debug`, `info`, `warn` (alias `warning`), `error`), and the level is left
  unchanged. Both
  `/admin` POST bodies (`log-level`, `trace-sampler`) are now also limited to
  1 MiB.

- **The token endpoint is `POST /api/tenants/{tenant}/oauth/token`;
  `/api/oauth/token` is gone.** An M2M client id is unique within its tenant,
  so an application puts its client's tenant in the URL. A request to the old
  path answers as any unknown path does. A tenant segment that is not an API
  tenant is `400 invalid_request`. Operators put their per-source rate limit
  on the new path (`cyoda help auth tokens`).

- **Client ids are unique within a tenant and can be chosen:
  `POST /clients?clientId=` creates the client with that id, and a taken id
  answers `409 M2M_CLIENT_EXISTS`.** The client-id grammar is the tenant
  grammar (`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`, case significant), and
  `system` in any letter case is reserved. A new client's secret generation
  starts at a random number instead of 1, so a token of a deleted client
  cannot open a compute stream of a client later created under the same id.
  Clients are read and written by (tenant, id); the global client-id index is
  gone.

- **A secret reset that loses a race with another change to the same client
  answers `409 CONFLICT` (retryable).** Before, two concurrent resets both
  answered `200` and one secret was lost.

- **`SYSTEM`, in any letter case, is refused as a token tenant: as the
  `caas_org_id` of an inbound token, by `cyoda token --tenant`, and as the
  `{tenant}` of a tenant route.**

- **A `401 invalid_client` that the store decided takes at least 500 ms.**
  With chosen ids and the tenant in the URL, the answer time must not show
  whether a tenant holds a client.

- **`cmd/compute-test-client` reads its tenant from the new
  `CYODA_COMPUTE_TENANT_ID`, required with the client credentials.**

- **SPI: `KeyValueStore` gains `PutIfAbsent`, `CompareAndPut` and
  `DeleteIfEqual`, and no key-value operation joins a transaction.**
  Out-of-tree storage plugins must implement the three methods and apply
  every key-value call when it returns, whatever transaction the context
  carries.

- **A read at a `pointInTime` later than the consistency time is refused
  (`400 POINT_IN_TIME_AFTER_CONSISTENCY_TIME`, with the current consistency
  time in `properties.consistencyTime` and in the message).** The consistency
  time is the latest instant at which a read is final: it includes every save
  confirmed before it on any node, and no later save can land at or before
  it. Every read that takes `pointInTime` is fenced, on HTTP and gRPC:
  - get by id
  - get all
  - direct search
  - async search submit
  - conditional delete
  - the four stats reads
  - grouped stats
  - change history
  - transitions, where a `transactionId` is fenced at that transaction's commit

  There is no waiting. A client that sent "now" from its own clock takes the
  instant from `GET /entity/consistency-time` instead; a read at a time
  returned there is never refused, on any node. Reads without `pointInTime`
  stay current-state reads. The fenced reads and the new endpoint can also
  answer `503 CONSISTENCY_TIME_UNAVAILABLE` (retryable) when the store cannot
  certify the consistency time in its wait budget. See
  `cyoda help errors POINT_IN_TIME_AFTER_CONSISTENCY_TIME` and
  `cyoda help crud`.

- **The stats reads and gRPC get-all honour `pointInTime`.** Before, these
  reads accepted `pointInTime` and ignored it:
  - `GET /entity/stats` and `/entity/stats/{entityName}/{modelVersion}`
  - `GET /entity/stats/states` and `/entity/stats/states/{entityName}/{modelVersion}`
  - gRPC `EntityStatsGetRequest`, `EntityStatsByStateGetRequest` and `EntityGetAllRequest`

  They now count or list at that instant: committed data only, inside a
  transaction too.

- **SPI: the consistency time.** `TransactionManager.ConsistencyTime` is
  required, `EntityStore.Count` and `CountByState` take `asAt`, and
  `GetVersionMetadata` reads committed data only inside a transaction (see
  `COMPATIBILITY.md`). Out-of-tree storage plugins must implement all three
  and pass the new `spitest` cases.

- **The HTTP and gRPC listeners bind `127.0.0.1` by default, set by the new
  `CYODA_HTTP_BIND_ADDRESS` and `CYODA_GRPC_BIND_ADDRESS`.** Before, both
  bound every interface and nothing could change that, so a node in mock
  IAM, where every caller has `ROLE_ADMIN`, was reachable from the whole
  network. The default is loopback in every IAM mode, as for
  `CYODA_ADMIN_BIND_ADDRESS`. A deployment that clients, compute nodes or
  cluster peers reach from other hosts, and every container, sets both to
  `0.0.0.0` (or `::`); the Helm chart and the bundled compose files now do.
  In mock IAM, a listener bound to an address that is not loopback logs a
  WARN at startup; it is not refused, because a container in mock mode must
  bind `0.0.0.0` for its port mapping to reach it. The startup banner shows
  each listener's host and port.

- **A condition whose operator does not apply to the field's type is refused
  with `400 CONDITION_TYPE_MISMATCH`.** A string or pattern operator
  (`CONTAINS`, `LIKE`, `MATCHES_PATTERN`, `IEQUALS`, the `NOT_*` and `INOT_*`
  forms, …) needs a text field (`STRING` or `CHARACTER`); an ordering operator
  needs a number, text or a date/time; a range operator a number, `STRING` or
  a date/time, with both bounds in the same one. A comparison or range
  operand must fit a type the operator applies to. Before, on a number or a
  boolean such a condition was evaluated: a positive operator answered an
  empty result, and a negated one matched every entity holding a value
  there — on conditional
  delete, `NOT_CONTAINS` on a numeric field deleted them all. **A string
  operator on a date, time or UUID field used to match its stored text**
  (`STARTS_WITH "2024"` on a date); it is now refused, because those values
  compare by their own type — query a date with `GREATER_OR_EQUAL "2024"` and
  `LESS_THAN "2025"`. A boolean or UUID has no order. A range whose two bounds
  fit no single type, and a range on a `CHARACTER` field, used to fail as
  `400 INVALID_CONDITION` when evaluated; they are now refused up front as
  `CONDITION_TYPE_MISMATCH`. The rule holds on direct and async search,
  conditional delete, grouped stats and over gRPC. A workflow criterion is
  checked when it is evaluated, so a criterion that used to read as "not
  satisfied" now aborts the save with `400 WORKFLOW_FAILED`. A string or
  pattern operator on `creationDate` or `lastUpdateTime` moves from
  `400 INVALID_CONDITION` to `400 CONDITION_TYPE_MISMATCH`.

- **An `array` condition carries a required `operatorType`, applied at every
  tested position.** `{"type":"array","jsonPath":"$.scores[*]","operatorType":"GREATER_THAN","values":[50,null,70]}`
  means `scores[0] > 50` and `scores[2] > 70`. A clause without an operator,
  or that tests no position (`values` missing, empty or all `null`), is `400
  INVALID_CONDITION`. Before, a clause without an operator compared with
  `EQUALS`, and a clause that tested no position matched every entity — a
  conditional delete with all-`null` `values` deleted the whole model. A
  path with a wildcard before its trailing `[*]` is `400 INVALID_FIELD_PATH`.
  Workflow import answers `400 VALIDATION_FAILED` for each. `ArrayConditionDto`
  in the OpenAPI spec is `{type, jsonPath, operatorType, values}`, and the
  operator enums of the condition DTOs list only the 26 operators the server
  accepts.
  Migration: add `"operatorType":"EQUALS"` to existing array clauses.

- **Workflow import refuses a criterion that is not a valid condition
  (`400 VALIDATION_FAILED`).** This covers an unknown or missing `type`, a
  member of the wrong JSON type, and a body that is not a condition. Before,
  such a criterion was imported and then failed each time it was evaluated.

- **An array operand is `400 INVALID_CONDITION` under every operator other
  than `BETWEEN` and `BETWEEN_INCLUSIVE`,** on a `simple` or `lifecycle`
  clause's `value` and on an `array` clause's entry, on every search surface,
  conditional delete, grouped stats and gRPC search; workflow import answers
  `400 VALIDATION_FAILED`. No other operator takes a set of values. Before,
  it was accepted and the backends answered differently: on a text field
  `NOT_EQUAL ["a","b"]` matched every entity on some backends, so a
  conditional delete removed nearly the whole model.

- **A `BETWEEN` or `BETWEEN_INCLUSIVE` whose value is not a two-element
  array is `400 INVALID_CONDITION` on every search surface and every clause
  type.** Before, direct and async search and conditional delete answered
  `400 BAD_REQUEST` for a `simple` or `lifecycle` clause, while grouped stats
  already answered `INVALID_CONDITION`. The status stays `400`; only the
  code changes.

- **A search condition that does not parse is `400 INVALID_CONDITION` on
  direct and async search**, as it already was on conditional delete and
  grouped stats. This covers an unknown or missing `type`, a field of the
  wrong JSON type, and a body that is not a condition. Before, search
  answered `400 BAD_REQUEST`. Over gRPC nothing changes: a condition that
  does not parse is still the transport status `InvalidArgument`.

- **A `BETWEEN` or `BETWEEN_INCLUSIVE` pair must hold two non-null scalar
  bounds. A `null`, object or array bound is `400 INVALID_CONDITION`;
  workflow import answers `400 VALIDATION_FAILED` for it.** Before, a `null`
  bound was accepted and the backends answered differently. An object or
  array bound made PostgreSQL answer `500`, and inside `NOT` the in-memory
  evaluator compared against the bound's printed form, so a conditional
  delete removed the entities that comparison chose.

- **A missing or `null` operand is `400 INVALID_CONDITION` under every
  operator other than `IS_NULL` and `NOT_NULL`,** on a `simple` or
  `lifecycle` clause, on every search surface, conditional delete, grouped
  stats and gRPC search; workflow import answers `400 VALIDATION_FAILED`, for
  a criterion and a pre-check alike. Only `IS_NULL` and `NOT_NULL` may omit
  the operand. Before, the request answered `200` and the field was compared
  with an empty string: `EQUALS` matched `""`, and `CONTAINS` or
  `STARTS_WITH` matched every string, so a conditional delete removed every
  entity with a string at the path.

- **SPI: one operand rule, `ValidateOperand`, refused by the SPI itself.**
  `cyoda-go-spi` now refuses a missing operand, an object, an array outside
  a range and a range that is not two scalar bounds in `ConditionToFilter`
  and `Prepare`, for every backend, with errors that wrap
  `ErrInvalidOperand` ([spi#69](https://github.com/Cyoda/cyoda-go-spi/pull/69)).
  A `Filter` whose range pair is only in `Value`, or a binary leaf with a
  nil `Value`, no longer prepares. A plugin author who builds a `Filter` in
  Go must also keep each operand, and each range bound, in the scalar set
  (string, bool, `json.Number`, the integer and float types): `Prepare` and
  `ConditionToFilter` refuse any other Go value, such as a `time.Time`, a
  `uuid.UUID` or a pointer, with `ErrOperandNotScalar` (a bound with
  `ErrBetweenNonScalarBound`). cyoda-go's own checks now call this
  rule, so it is defined once; the input cyoda-go accepts is unchanged. See
  `COMPATIBILITY.md`.

- **A condition tests at most 10,000 entries; a larger one is
  `400 INVALID_CONDITION`, and workflow import answers
  `400 VALIDATION_FAILED`.** Each entry in an `array` clause's `values`
  counts one, `null` entries included, a `function` clause counts one plus
  the entries of its pre-check, and every other clause counts one. The count
  is taken before the condition is expanded, on search (sync and
  async, HTTP and gRPC), conditional delete, grouped statistics and workflow
  import. The limit bounds the expansion: an `array` clause expands into one
  clause per entry, and each check expands it again. It does not bound the
  total cost of a request, just as a group of simple pattern clauses does
  not.

- **Search, conditional delete and grouped statistics check a condition in
  one order — structure, then patterns, then the model's paths, then types
  — so one malformed condition gets the same code on each.** A bad pattern
  on an undeclared path is now `400 INVALID_CONDITION` on search; it was
  `400 INVALID_FIELD_PATH`. On grouped statistics an object operand is now
  `400 INVALID_CONDITION`; it was `400 CONDITION_TYPE_MISMATCH`. A
  structural fault on an undeclared path, such as a missing `operatorType`,
  is now `400 INVALID_CONDITION` there too; it was `400 INVALID_FIELD_PATH`.

- **Sync and async search answer `404 MODEL_NOT_FOUND` for an unknown model,
  before checking a condition that parses.** A malformed condition on an
  unknown model was `400`. A body that does not parse is still
  `400 INVALID_CONDITION`, because it is refused before the model is looked up.

- **A function condition's pre-check (`function.criterion`) is evaluated
  before the function is called. When it does not match, the function is not
  called and the function condition is false.** Before, the pre-check was
  ignored and the function was always called. A pre-check holds only local
  conditions (`simple`, `lifecycle`, `array`, and `group` of those): workflow
  import refuses, with `400 VALIDATION_FAILED`, a pre-check that holds a
  function condition at any depth, and a pre-check that breaks a check the
  rest of the criterion is held to (path grammar, operator and operand shape,
  patterns); the entry limit (10,000) and the depth limit (50) count through
  every pre-check. The message names the position of the condition as a JSON
  Pointer into the criterion, such as `/conditions/1/function/criterion`.

- **Workflow import refuses a function condition without a `function` object
  or without a `function.name` (`400 VALIDATION_FAILED`), at any depth of a
  criterion.** Before, it imported and then failed every dispatch.

- **The state-machine audit `data` gains `functions` when a criterion holds a
  function condition.** `WORKFLOW_SKIP` and `TRANSITION_NOT_MATCH_CRITERION`
  add it to the `data` they carry, and so do `WORKFLOW_FOUND` and
  `TRANSITION_MAKE` (see the typed-data entry below). Each entry is one
  function condition the evaluation reached, in order: `path`, `name`,
  `called`, and when present `preCheck`, `preCheckMatched`, `matches` and
  `reason`. `data.reason` then lists every entry —
  `<name> at <path>: pre-check did not match, not called` or
  `<name> at <path>: answered <true|false>[: <reason>]`, joined with `; ` —
  except for a criterion that is one function condition that was called,
  which keeps the member's reason. A manual transition refused by such a
  criterion answers `transition "<name>" criterion not matched: <that reason>`,
  and the bare `transition "<name>" criterion not matched` when the reason is
  the default `criterion did not match`. See
  `cyoda help workflows` and `docs/cloud-parity/function-conditions-in-criteria.md`.

- **gRPC search with a function condition whose pre-check is malformed
  answers with an `InvalidArgument` transport status instead of the
  `INVALID_CONDITION` error envelope.** The pre-check is now parsed with the
  condition, so the condition fails to parse before the function condition is
  refused. HTTP is unchanged: `400 INVALID_CONDITION`.

- **Every state-machine audit event carries typed `data`, never `null`, with
  the event's `eventType` inside it.** `data` is a `StateMachineEventDto`, the
  base whose mapping names one schema per event type; its `eventType` repeats
  the outer `eventType` and selects the schema. A field is present only when
  the engine knows its value. New fields: `STATE_MACHINE_START` `state`
  (absent on create); `STATE_MACHINE_FINISH` `state` and `stopReason`
  (`{type, description, rejectedTransitions}`: `COMPLETED_NO_AUTO_TRANSITIONS`,
  `COMPLETED_ALL_CRITERIA_REJECTED` with the refusals of the last pass, or
  `FORCE_SUCCESS`); `CANCEL` `reason`, which moves out of `details`;
  `WORKFLOW_FOUND` `workflowName`; `TRANSITION_MAKE` `workflowName`,
  `transition` and `newState`; `TRANSITION_NOT_FOUND` `workflowName` and
  `transition`; `PAUSE_FOR_PROCESSING` `workflowName`, `transition` and
  `processNames`; `SCHEDULED_TRANSITION_FIRE` `transition`, `sourceState` and
  `workflowName`; `SCHEDULED_TRANSITION_EXPIRE` `transition` and
  `sourceState`; `SCHEDULED_TRANSITION_CANCEL` `transition`, `sourceState`,
  and `workflowName` when the task is cancelled as it comes due.
  `GET /audit/entity/{entityId}/workflow/{transactionId}/finished` returns the
  same typed `data`, and answers `404 ENTITY_NOT_FOUND` for a scheduled fire's
  transaction, which records no `STATE_MACHINE_FINISH`. See
  `cyoda help audit`.

- **`TRANSITION_ABORTED` names the transition in `data.transition`, not
  `transitionName`; on a loopback the field is absent.** Before, a loopback
  recorded the literal `"loopback"`.

- **`STATE_PROCESS_RESULT` carries `processorName`, `executionMode`, `success`
  and, when the compute member itself sent failure text, `failReason`; one
  record per failed processor.** `stateProcessId`, `stateProcessClassName`,
  `stateProcessType` and the schema `StateProcessIdDto` are removed, and so is
  the `mode` field the server sent. A processor configured with no execution
  mode is recorded as `SYNC`, the mode it runs in. A failed pipeline no longer
  records a second `STATE_PROCESS_RESULT` `{success: false}` with the error
  text in `details`; the failed processor's own record says
  `Processor "<name>" failed`. `failReason` is the member's text only: the
  platform's sentence for a member that sent none, and every other failure,
  record no `failReason`. A `success: false` answer with no text gives the
  client `processor returned failure` whichever node the member is connected
  to.

- **Text holding U+0000 never reaches a state-machine audit event.**
  PostgreSQL refuses U+0000 in `jsonb`, so such an event used to abort the
  operation there, while memory and SQLite stored it. Every text an event
  carries is now refused where it enters, with nothing recorded:
  - a compute member's answer whose reason or failure text holds it is
    unreadable (`400 WORKFLOW_FAILED`, not retryable, where its failure fails
    the operation), on a local try and through a hand-over;
  - a workflow import whose body holds text no backend can store (U+0000, an
    unpaired surrogate, invalid UTF-8) is refused with `400 BAD_REQUEST`, as an
    entity payload is, and so is a collection update whose body holds such text
    outside an item's payload (an `ifMatch`, a `transition`), before any item
    runs;
  - a transition name or an If-Match value holding U+0000 is refused with `400
    BAD_REQUEST` before the run records anything, on every door, a joined
    write included.

- **Every polymorphic type in the OpenAPI document is a base with a
  discriminator mapping, and every condition is a `QueryConditionDto`.**
  `AbstractConditionDto` and `CriterionGroupConditionDto` are removed: every
  condition position — the search, async-search, grouped-stats and
  conditional-delete bodies, a workflow or transition `criterion`, a group's
  `conditions`, a function's pre-check — is a `$ref` to `QueryConditionDto`,
  whose mapping is `array`, `function`, `group`, `lifecycle`, `simple`; one
  `GroupConditionDto` remains. `AuditEventDto` gains the mapping
  `EntityChange`, `StateMachine`, `System`, and the audit page's `items` are
  uses of it. `TransitionDefinitionDto.processors` items are a `$ref` to
  `ProcessorDefinitionDto`. A client generated from the document gets
  different class and type names. Where a `function` condition is valid is
  stated by each position's description and enforced by the server, as
  before.

- **Scalar values and polymorphic bodies are schemas with no `type`, and two
  enums are named.** `SimpleConditionDto.value`, `LifecycleConditionDto.value`
  and each entry of `ArrayConditionDto.values` accept a string, number,
  boolean, `null` or a `[low, high]` pair of scalars, stated with `not`,
  `minItems`, `maxItems` and `items` rather than a `oneOf`;
  `GroupKeyEntry.value` accepts any value that is not an object or an array;
  the entity-create and model-import bodies accept an object or an array of
  objects. The accepted values are unchanged. `AuditEventDto.severity` is the
  named enum `AuditEventSeverity` and `GroupConditionDto.operator` is
  `GroupOperator`, so the generated constant names change.

- **The outer `eventType` of a state-machine audit event is a plain string,
  not an `enum`; its known values are the keys of `data`'s mapping. A client
  reads an audit kind or an event type it does not know, if it ignores unknown
  fields and unknown discriminator values.** An audit event of an unknown kind
  reads as an empty entry in `items`, and an event of an unknown type reads
  with its `eventType` and empty `data`. `data` is not in `required` so that a
  client can do this; the server sends it on every event. For a Jackson client
  this takes `FAIL_ON_UNKNOWN_PROPERTIES` and `FAIL_ON_INVALID_SUBTYPE`, both
  disabled. From this release the contract grows by addition only: a field, a
  member of a base and an event type can be added; nothing published is
  renamed or removed; adding a value to a response `enum` is declared as a
  breaking change. See `cyoda help openapi` and
  `docs/adr/0005-openapi-client-generation.md`.

- **`TechnicalUserCredentialsDto.grant_type` gains the value
  `urn:ietf:params:oauth:grant-type:token-exchange`**, which `POST /clients`
  and `PUT /clients/{clientId}/secret` answer for an on-behalf-of client. A
  value added to a response `enum` is a breaking change: a client generated
  from the v0.8.4 document cannot read it. Regenerate the client.

- **Workflow import refuses a processor `type` other than `externalized`
  (`400 VALIDATION_FAILED`), `internalized` included, and stores an omitted or
  empty `type` as `externalized`.** Before, any value was imported and stored
  as given; `internalized` was refused at dispatch with `400 WORKFLOW_FAILED`
  and every other value ran as `externalized`. An export now always carries
  `externalized`. See `docs/workflow-schema-versioning.md`.

- **Workflow import refuses a transition that omits `manual` or sends it as
  `null` (`400 VALIDATION_FAILED`).** The OpenAPI document always listed
  `manual` as required, but import read the omission as `false` and stored an
  automatic transition. `manual` has no default: send `"manual": false` where
  the omission meant an automatic transition. See
  `docs/workflow-schema-versioning.md`.

- **Typed JSON from a client must spell its member names exactly, once.**
  Every HTTP request body, the `data` of every gRPC request event, a compute
  member's answer, every condition and every paging cursor is decoded with
  `encoding/json/v2` under one rule (the SPI's `strictjson`): a name that
  differs from a declared member only in case, an undeclared member and a
  duplicate member are each refused, as is anything after the value. Before,
  `encoding/json` matched names ignoring case and Unicode folding, let a
  duplicate replace or merge into the first value, and on most bodies ignored
  an undeclared member, so one body could mean two things: a workflow import
  holding `"transitions"` and `"Transitions"` stored a transition sent without
  `manual` as automatic, a processor payload's `"Data"` was applied as the
  entity's data, and a compute answer that misspelt `success` was read as a
  success.

  HTTP answers `400` with the endpoint's code, gRPC `InvalidArgument`, and a
  compute answer that breaks the rule is unreadable and fails the callout. The
  message names the location as a JSON Pointer (`invalid JSON at
  "/workflows/0": unknown member name "Name"`) and no longer the server's Go
  types. A gRPC entity write runs the unstorable check on the whole event
  before the decode, as the HTTP collection endpoints do, so text no store can
  hold — a member written twice included — is answered by the event's error
  response (`CLIENT_ERROR`, `BAD_REQUEST: …`), not `InvalidArgument`.

  Some refusals are named in words: a condition leaf that writes its operator
  twice (two of `operatorType`, `operator`, `operation`) is refused naming the
  two members and the leaf's place, and a condition whose `type` is written in
  another case is refused as having no `type`. A criterion function member
  placed beside `config` instead of in it is refused; before, it was ignored
  and left the callout untagged. A JWK keeps members of its own, but its
  `kty`, `n` and `e` are read by their exact names: a trusted key sent with
  `"N"` and `"E"` is refused (`missing n or e`), where before it registered.
  Invalid UTF-8 and a lone surrogate escape in a string are refused
  (`encoding/json` replaced them with U+FFFD). A date-time member of a body or
  event (`pointInTime` in a gRPC event and in grouped stats, a key's
  `validFrom` and `validTo`) is read as RFC 3339, which separates fractional
  seconds with `.` only, has two-digit hours and bounds the offset:
  `03:04:05,5Z`, `T3:04:05Z` and `+24:00`, which `encoding/json` accepted, are
  refused. The date-time query parameters (`pointInTime`, `fromUtcTime`,
  `toUtcTime`) are read by the same rule, on the operations that declare them:
  they refuse the comma too, a one-digit hour (`T3:04:05Z`) and the offset
  `+24:00`, as they refuse a bare date (`2024-01-02`), which the generated
  routes accepted; each is `400 BAD_REQUEST`. An empty value
  (`?pointInTime=`), which the generated routes bound as the year 0001, is
  refused too. The spec's descriptions of these parameters say RFC 3339, where
  they said ISO 8601.

  On gRPC, an event whose `data` is `null` is refused as missing its
  required members, and in a request event a required member whose schema
  states a type is refused when it is `null` (`field name: must not be
  null`); before, a `null` event read as a zero event, and a `null` string,
  number or array member as its zero value. The entity `data`, the `patch`
  and the model-import `payload` hold any JSON value: a `null` entity `data`,
  merge `patch` or import `payload` is left to the operation, which refuses
  it with `VALIDATION_FAILED`, as on HTTP. The `EntityModelGetAllRequest`
  data is now decoded: an event without `id`, or whose data is not its JSON
  object, is `InvalidArgument`, where before the data was ignored.
  `joinedLegalEntityId` on
  `CalculationMemberJoinEvent` (documented, not in the schema) and `pageSize`
  on `EntityDeleteAllRequest` (no effect; Cloud's client may send it) are
  declared in the event schemas.

  `audience` on a key-pair or trusted-key request, `invalidateGracePeriodSec`
  on a trusted-key registration and any member in a trusted-key invalidate
  body (which has none; `gracePeriodSec` was ignored before) are refused like
  any undeclared member: key pairs and trusted keys have no audience, and
  trusted keys no grace period, so accepting them would drop what the client
  asked for.

  Entity and message payload contents are not typed JSON — no member there is
  unknown, and `"a"` and `"A"` are two fields — but a payload has one reading:
  a member written twice in one object is refused in a message payload and in
  model-import sample data (on both doors, which also refuse anything after
  the sample value), as it already was in an entity payload, and makes a
  compute member's processor answer unreadable. The model validate endpoint
  reads its data as entity create does, so it no longer calls valid what
  create refuses, and create collection refuses unstorable text anywhere in
  the body, as update collection does. See
  `docs/cloud-parity/strict-member-names.md` and
  `docs/workflow-schema-versioning.md`.

- **Every HTTP operation refuses a query parameter it does not declare.**
  A query parameter is read by its exact name, as a body member is; before,
  any other name was ignored, so a misspelt parameter silently changed the
  request. `DELETE /entity/{entityName}/{modelVersion}?PointInTime=…` with no
  body deleted every current entity of the model, where `pointInTime` deletes
  the entities as they were at that instant; the gRPC delete-all already
  refuses the misspelling. The retired `waitForConsistencyAfter` is refused
  the same way on the seven entity writes, where since v0.8.4 it was accepted
  and ignored; the write is not made. Now such a request is `400 BAD_REQUEST:
  unknown query parameter "PointInTime"`, with `properties.parameter` naming
  it. A query string that does not parse is refused whole (`400 BAD_REQUEST:
  malformed query string`), as is a parameter other than an array given more
  than once (`query parameter "…" is given more than once`): `url.Values`
  drops a pair it cannot parse, and the binding read the first of repeated
  values, so both changed a request without a word. This holds on every
  operation cyoda-go serves, checked before the parameters are bound, so a
  refusal reads the same on every route; grouped stats, the one hand-written
  route, is checked too, and every served operation's OpenAPI responses
  declare the 400. The two transitions operations (`GET
  /entity/{entityId}/transitions`, `GET
  /platform-api/entity/fetch/transitions`) are now served by the generated
  routes: a malformed `pointInTime` is `invalid value for parameter
  'pointInTime'` (it was `invalid pointInTime format`), an empty one is
  refused (it read as absent), and an `entityId` or `transactionId` that is
  not a UUID is `400 invalid value for parameter '…'` (an `entityId` was
  looked up and answered 404). The token endpoint declares none and refuses
  any query parameter with `400 invalid_request`, `unsupported parameter`, so
  a credential never travels in a URL. See
  `docs/cloud-parity/strict-member-names.md`.

- **A conditional delete whose body is only non-JSON white space no longer
  deletes every entity of the model.**
  A body of a vertical tab, a form feed or a no-break space read as "no
  condition" and deleted the whole model; it is now an invalid condition (`400
  INVALID_CONDITION`) and nothing is deleted. Only an empty body, or one of
  JSON white space (space, tab, CR, LF), means no condition.

- **A processor's `startNewTxOnDispatch` is read beside `executionMode`, on
  the processor, where the OpenAPI document and `cyoda help workflows`
  place it** — not inside `config`. Before, import refused the documented
  placement as an unknown field and accepted the member only inside
  `config`; export wrote it there. Now the documented placement is accepted
  and exported, and inside `config` it is refused as an unknown member
  (`400 BAD_REQUEST`). Move the member out of `config`. See
  `docs/workflow-schema-versioning.md`.

- **Go 1.27.4 is required to build** (`go 1.26.9` → `go 1.27.4` in the root,
  the three plugin modules and `go.work`), for `encoding/json/v2`, for the
  `crypto/x509` fix of GO-2026-6809 (distrust of compromised intermediate
  certificates) and for the `net/http` fix of GO-2026-6859. An out-of-tree
  plugin raises its own `go` directive with its cyoda-go bump.

- **Setting a model's unique keys without `uniqueKeys` is refused; it no
  longer removes every key.** The keys sent replace the model's keys. A
  request without `uniqueKeys`, or with `"uniqueKeys": null`, was accepted
  as "no keys" and removed them all, on both doors. Now `PUT
  /model/{entityName}/{modelVersion}/unique-keys` answers `400 BAD_REQUEST`
  and gRPC `InvalidArgument`, and nothing changes. Send `"uniqueKeys": []` to
  remove the keys.

- **An entity's data is a JSON object at every change level.** With a
  change level set, a write whose data did not fit the model proposed a
  schema change instead of being refused: at `TYPE` a `null` entity made the
  model's root nullable and was stored with no data, and at `STRUCTURAL` a
  `null`, scalar or array replaced the document. Create, update and the
  collection writes now refuse it with `VALIDATION_FAILED: validation
  failed: expected object, got …` — `400` on HTTP, `CLIENT_ERROR` in the
  gRPC response envelope — as a model without a change level does (and as
  patch already did), and neither the model nor the entity changes. A
  collection update on HTTP on a model with unique keys answered a scalar
  or array root with a 500; it answers the same `VALIDATION_FAILED`. A
  processor that returns a scalar or an array as the entity's data fails
  the transition, as processor output that does not fit the model does;
  `null` data from a processor still means no change. Below `STRUCTURAL` the
  refusal no longer names a change level as the remedy.

- **`EntityModelSetUniqueKeysRequest` and `EntityModelSetUniqueKeysResponse`
  have schemas in the published CloudEvent tree, and the request is read
  through the type generated from its schema.** The event's `id`, `model`
  and `uniqueKeys` are required, and so are `id` and `fields` on each key;
  none may be `null`. A `"success": null` and an `error` without `code` or
  `message` are refused as on every other event. The
  response is typed as `EntityModelSetUniqueKeysResponse`; its members are
  those it had (`modelId`, `state`). `common/CloudEventType.json` now lists
  every event type the server accepts or sends: these two, and
  `EntityPatchRequest`, `EntityFunctionCalculationRequest` and
  `EntityFunctionCalculationResponse`, which had schemas but were missing
  from the enum. See `docs/cloud-parity/cloudevent-type-coverage.md`.

- **An empty `If-Match` on PATCH is `428 PRECONDITION_REQUIRED`, as an absent
  one is.** An empty value names no version, but HTTP passed it on and the
  patch was applied as last-writer-wins. Only `If-Match: *` accepts
  last-writer-wins. The gRPC `EntityPatchRequest` already refused an empty
  `ifMatch`. See `cyoda help errors.PRECONDITION_REQUIRED`.

### Added

- **Every release is installed the way users install it, after it is
  published.** The `Verify release` workflow runs after the release and the
  chart release, and weekly. For every release: `install.sh` with
  signatures required, the `.deb` and `.rpm` in clean containers, the signed
  image by digest, the help asset's version. For the newest stable release
  also: GitHub's Latest mark, `/releases/latest/download/` `SHA256SUMS` and
  `install.sh`, the unpinned `install.sh`, the image tag `latest` and
  Homebrew. For a chart release: the Helm repository serves the chart with
  its appVersion, and the chart downloads and renders. Every run also checks
  that GitHub's Latest mark is on the newest stable release.
  `scripts/verify-release.sh` runs the same checks by hand, except Homebrew
  and the Latest-mark check for a tag other than the newest.
  `SHA256SUMS` now lists `install.sh`, so the signature covers the
  installer too.
- **`cyoda help install` and `cyoda help design`.** `install` gives every
  way to install and upgrade the binary (Homebrew, the install script and its
  settings, `.deb`/`.rpm`, the container image, `go install`). `design` gives
  practices for entity models and workflows, each pointing to the reference
  topic that states the rule.

- **`CYODA_POSTGRES_MODEL_CONNS` (default `8`, at least `2`).** The
  PostgreSQL model store — model reads, schema extensions and model
  administration — runs on a pool of its own, apart from the main pool, so
  entity transactions cannot starve it. Extensions hold at most half its
  connections, so model reads always have the rest; a smaller or malformed
  value fails startup. Each node opens up to this many more PostgreSQL
  connections. The pool reports through `cyoda.storage.pool.connections`
  under `pool="model"`. See `cyoda help config database`.

- **Location-independent transactions through an optional storage-plugin
  capability.** A storage plugin can supply the coordination of its
  transactions itself, through the SPI's optional
  `TransactionCoordinationCapable` on its store factory. cyoda-go asks for it
  once at start-up and logs the choice at INFO (`transaction coordination
  selected`, `locationIndependent`); an error from the backend fails start-up.
  On such a backend the pass a compute member receives names no owning node,
  also for a callout handed over to another node, and every node serves a
  callback where it lands, with no proxy hop. The callbacks of one transaction
  may then run at the same time: of two that wrote the same entity from the
  same version, one keeps nothing but a schema extension it made and is
  answered a retryable `409 CONFLICT`. The
  scope rules and the answers are otherwise the same. None of the in-tree
  backends (memory, SQLite, PostgreSQL) offers the capability. See `cyoda help
  cluster` (TRANSACTION ROUTING).

- **An async search that failed says why.** The async search status carries
  an optional `failureReason`, present only when the status is `FAILED`:
  `failureReason` on HTTP `GET /search/async/{jobId}/status`, and
  `status.failureReason` on the gRPC `SnapshotGetStatusRequest` answer. A
  failure the request caused carries the client error a direct search would
  answer, error code first; a server-side failure carries
  `SERVER_ERROR: internal error [ticket: <uuid>]`, its detail logged under the
  ticket; a known cause carries a fixed text (for example `search
  abandoned: executor lost repeatedly`). Before, a
  caller saw `FAILED` and no reason. See `cyoda help search`.

- **HTTP responses carry warnings in `Cyoda-Warning` headers.** A warning a
  request raises — the default-workflow fallback, a compute member's warning,
  prefixed with the callout's kind and name — was returned only in the gRPC
  `warnings` array; an HTTP response now carries each one in a
  `Cyoda-Warning` response header field line, in the order raised, on
  success and error responses alike. A value is percent-encoded UTF-8 (a
  control character is sent as a space), so a compute member's text cannot
  end the header line. At most 16 warnings, 512 bytes per value and 2048
  bytes in all; a cut value ends with an encoded `…`, and one more value,
  `further warnings were omitted`, marks a cut set. A warning raised after
  the response has started is not sent. A request forwarded to its
  transaction's owner carries the owner's headers, and CORS exposes the
  header (`Access-Control-Expose-Headers: Cyoda-Warning`). See
  `cyoda help errors`.

- **A controllable platform clock, a test feature (off by default).** With
  `CYODA_CLOCK_CONTROL_ENABLED=true`, a platform operator can set the clock
  to a past or future time, change its rate, or move it forward through
  `POST /platform/clock`; `GET /platform/clock` (and the gRPC
  `PlatformClockGetRequest`) read it. Revision, audit, consistency and
  scheduled times follow the clock, and a move fires each scheduled
  transition at its due time. Callout requests carry, in the CloudEvent
  `time` attribute, the platform time at which the owning node took the
  callout up, the same on every try and every node. Authentication,
  timeouts and leases stay on real time. The clock is instance-wide. A
  change answers only once every node of a cluster holds the new setting;
  the answer lists the nodes, and a node that does not confirm fails the
  change with `503 CLOCK_NOT_CONFIRMED`. See `cyoda help clock`.

- **`GET /platform/cluster` lists the cluster's nodes and says whether the
  cluster is operational.** For a platform operator only. Every member of
  the cluster, the serving node included, is asked for its status over the
  sealed peer channel, each ask bounded by `CYODA_PROXY_TIMEOUT`. Each node
  is listed with its reachability (`UP`, `DOWN`) and lifecycle state and,
  when it answered, its database check, version and clock setting. The
  answer is `200` when every node is `UP` and `NORMAL` with its database
  check passing and all share one version and one clock setting, and `503`
  otherwise, with the same body. `waitForNodes` (1 to 1000) waits, up to
  `timeoutMs` (1 to 600000, default 30000), for that many `UP`/`NORMAL`
  nodes. A bad parameter is `400 BAD_REQUEST` naming it in
  `properties.parameter`. Without clustering the one node is `local`. See
  `cyoda help cluster` and `docs/cloud-parity/cluster-status.md`.

- **Node lifecycle states in the gossip metadata.** Every node publishes its
  state: `STARTING` until it has finished building, `NORMAL`, `DRAINING`
  from the start of shutdown (gossiped before the node leaves), and
  `UNHEALTHY` after a recovered panic; the precedence is `UNHEALTHY` >
  `DRAINING` > `STARTING` > `NORMAL`, and no transition is undone. The
  state takes room in the 512-byte metadata: `CYODA_NODE_ID`,
  `CYODA_NODE_ADDR` and `CYODA_GRPC_NODE_ADDR` together have 406 bytes.

- **`grpc.health.v1.Health/Check` without a token.** The gRPC listener serves
  the standard health service for probes such as `grpc_health_probe` and
  Kubernetes `grpc` probes: `Check` for the empty service name answers
  `SERVING` while `/readyz` answers `200` and `NOT_SERVING` otherwise; any
  other name is `NOT_FOUND`. `Watch` and `List` require a token and
  `ROLE_M2M` and answer `UNIMPLEMENTED`. See `cyoda help grpc`.

- **`cyoda.cluster.member.count`**, an observable gauge of the live cluster
  members, this node included, per lifecycle state, labelled
  `cyoda.cluster.member.state` (`starting`, `normal`, `draining`,
  `unhealthy`; `0` for a state no member holds). Exposed in cluster mode
  regardless of `CYODA_OTEL_ENABLED`. See `cyoda help telemetry`.

- **`ProblemDetail` declares `ticket`.** The problem document of an unexpected server
  error (500) already carried it (a UUID, also written to the server log with
  the failure); the schema now types it for generated clients. No other
  response carries one, the 503s included.

- **`GET /entity/consistency-time` and gRPC `EntityConsistencyTimeGetRequest`
  return a fresh consistency time** for the caller's tenant, as
  `{"consistencyTime": "…"}`: RFC 3339 at the store's full precision, never
  rounded. It requires `ROLE_M2M`. A transaction token does not change the
  answer. `cyoda help crud` shows how to read a list in consistent pages:
  take the consistency time once and pass it as `pointInTime` on every page.

- **gRPC change history carries the attributed kind and the executor.**
  `EntityChangesMetadataGetRequest` answers each change's `changeMeta` with
  `attributedKind` and `executedBy` `{id, kind}`, as
  `GET /entity/{entityId}/changes` does; both are absent on a change recorded
  without attribution. The CloudEvents schema `common/EntityChangeMeta.json`
  gains the two optional properties.

- **`cyoda help auth integration`: the application integration guide.** Step
  by step for a backend acting for its users, background jobs, compute nodes
  and the tenant admin: the exact requests, claims and settings, the
  attributes a compute node receives and a segregation-of-duties recipe, every
  `/tenants/{tenant}/oauth/token` error description with its retry rule, secret and key
  rotation, an incident playbook, mock mode, a local end-to-end on-behalf-of
  recipe, and the move from OIDC. `docs/access-to-the-cyoda-api.html` carries
  the same guide with its scenario diagrams.

- **`cyoda token` signs a short-lived admin token offline.**
  `cyoda token --tenant <tenant> [--user <userId>] [--roles <r1,r2>] [--ttl <duration>]`
  signs a person token (`user_roles`, default `ROLE_ADMIN`; user `operator`;
  lifetime `15m`, or `CYODA_JWT_EXPIRY_SECONDS` when that is shorter; an
  explicit `--ttl` is at most `CYODA_JWT_EXPIRY_SECONDS`) with
  `CYODA_JWT_SIGNING_KEY` and prints it, and nothing else, on stdout. It opens
  no store and makes no network call. The token carries `aud` when
  `CYODA_JWT_AUDIENCE` is set, serves HTTP and unary gRPC calls, and verifies
  while the signing key verifies on the cluster. Exit codes: `0` success (and
  `-h`/`--help`), `1` key or configuration error, `2` flag error. See
  `cyoda help cli token`.

- **A per-tenant cap on M2M clients.** `CYODA_IAM_M2M_CLIENT_MAX_PER_TENANT`
  (default `100`; `0` means no cap; a negative value refuses to start).
  `POST /clients` in a tenant that already holds that many clients answers
  `400 M2M_CLIENT_CAP_REACHED` and creates nothing; deleting a client frees a
  slot. Creates on several nodes at the same moment can each pass the check,
  so a tenant can exceed the cap by at most one client per node. See
  `cyoda help errors M2M_CLIENT_CAP_REACHED` and
  `docs/cloud-parity/m2m-clients.md`.

- **Callout failover: a processor, criterion or function request that is not
  delivered, or not answered, is given to another compute member.** The dividing
  line is the hand-off — the moment the work is on a member's connection. Work
  that never got there is always tried elsewhere. Work that did, and then got no
  answer or lost its connection, is tried elsewhere only when a repeat is safe:
  every criterion, every scheduled transition's function, and a processor whose
  `config` declares the new **`idempotent: true`** (default `false`) — the
  author's statement that running it more than once, possibly at the same time
  on two members, equals running it once, in cyoda-go and in every system it
  touches. A member that answers `success: false` ends the callout, whatever its
  `retryable` says, and so does an answer that cannot be read. `retryPolicy`
  selects the number of tries (`NONE`: one; `FIXED` or unset: one plus
  `CYODA_RETRY_FIXED_NUM_RETRIES`, default `3`) and is honoured on a scheduled
  transition's `function` too. In a cluster the node holding the transaction
  tries its own compute members and then offers the callout to one peer node
  after another; a node that receives it runs with the owner's tries left and
  the owner's answer limit, tries its own members, and never passes it on — the
  bound on `responseTimeoutMs` is the owner's to apply. The number of tries is
  the normal number, while the time is the hard limit: `tries × answer limit +
  CYODA_DISPATCH_WAIT_TIMEOUT + CYODA_CALLOUT_HANDOVER_ALLOWANCE`, 155 s at the
  defaults. Every try carries the same `requestId`, so a compute member that
  de-duplicates on it recognises a repeat. When more than one try failed the
  client gets the new **`503 CALLOUT_FAILED`**, listing them. What a processor
  does outside cyoda-go is not undone by a rollback and is repeated by a repeat;
  that stays the application's to design for. See `cyoda help workflows`,
  `cyoda help cluster` and `docs/cloud-parity/callout-failover.md`.

- **Callout settings.** `CYODA_RETRY_FIXED_NUM_RETRIES` (default `3`),
  `CYODA_CALLOUT_RESPONSE_TIMEOUT_MS` (default `30000`, until now a constant),
  `CYODA_CALLOUT_RESPONSE_TIMEOUT_MAX_MS` (default `60000`),
  `CYODA_DISPATCH_CONNECT_TIMEOUT` (default `2s`),
  `CYODA_CALLOUT_HANDOVER_ALLOWANCE` (default `30s`) and
  `CYODA_CALLOUT_PASS_ALLOWANCE` (default `30s`). Out-of-range values are
  startup errors. `CYODA_DISPATCH_WAIT_TIMEOUT` is validated for the first time
  (a negative value now fails startup). See
  `cyoda help config grpc` and `cyoda help config cluster`.

- **Workflow schema 1.5.** `idempotent` (boolean, default false) on a
  processor's `config`, and `retryPolicy` (`NONE` / `FIXED`) on
  `schedule.function`. 1.1 through 1.4 stay accepted. Needs the matching
  `cyoda-go-spi` release (`ProcessorConfig.Idempotent`,
  `ScheduleFunction.RetryPolicy`); no storage backend changes.

- **Six instruments for callouts and for the cluster's tag lists.**
  `cyoda.callout.tries` (by `type` and `outcome`), `cyoda.callout.wait.duration`
  (by `type`), `cyoda.callout.handovers` and `cyoda.callout.superseded` (each by
  `outcome`), `cyoda.cluster.tags.send_failures` and
  `cyoda.cluster.tags.lists_outstanding`; and the span attributes
  `callout.tries`, `callout.handover` and `callout.waited_ms`. None of them
  carries a tenant, a callout, a member or a node. See `cyoda help telemetry`.

- **`GET /scheduled-tasks` lists the tenant's scheduled tasks.** Filters:
  `status` (repeatable: `WAITING`, `RUNNING`, `FAILED`), `modelName` with an
  optional `modelVersion`, and `entityId`; ordered by scheduled time, paged by
  an opaque `cursor` with `limit` 1–1000 (default 20). Each item gives the
  task's status, times, attempts, lost owners, last error and, for a `FAILED`
  task, its reason. Any authenticated user of the tenant may call it; there is
  no gRPC counterpart. The last error is client-safe text: a run that lost a
  write race reads `CONFLICT: a concurrent write changed the entity or its
  task`, and one that found its task row held by another transaction reads
  `CONFLICT: the task is being written by another transaction` — a retried
  conflict, not an internal error with a ticket. A task is not armed with a
  fire time, or an expiry, outside the years `0000`–`9999`, which an RFC 3339
  timestamp cannot carry: a `Schedule` Function result that overflows or
  falls outside that range fails with the existing
  `500 SCHEDULE_FUNCTION_INVALID_RESULT`, and a static `delayMs` or
  `timeoutMs` that does the same fails the write. See
  `cyoda help scheduled-tasks`.

- **Six scheduler instruments.** `cyoda.scheduler.runs` and
  `cyoda.scheduler.run.duration` (by `outcome`),
  `cyoda.scheduler.runs.in_progress`, `cyoda.scheduler.claims` (by `reason`:
  `due`, `owner_lost`), `cyoda.scheduler.heartbeat.failures` and
  `cyoda.scheduler.bookkeeping.retries`; and a `scheduler.run` span. None
  carries a tenant. See `cyoda help telemetry`.

- **`ENTITY_MODEL_MISMATCH` (`400`).** An entity's model reference — its
  model name and version — is fixed at creation and never changes for the
  life of the entity ID, including across delete and recreate. A save that
  names a different model is rejected with this code instead of silently
  rewriting which model the entity's history belongs to. All three in-tree
  backends enforce it (they all overwrote before), and the SPI conformance
  suite obliges every backend to. Rewriting the reference stranded the
  entity's earlier-model history: a point-in-time read issued under the
  original model lost the entity entirely, with no error. No current
  request can construct such a write — creating an entity mints a fresh ID
  and updating one carries the stored model forward — so the code should
  never appear in a real response; see `cyoda help errors
  ENTITY_MODEL_MISMATCH`, and `docs/cloud-parity/entity-model-is-immutable.md`
  for the Cloud-facing contract.

- **Durable transaction submit times (PostgreSQL).** The commit instant is
  recorded in a new `submit_times` table inside the committing transaction,
  alongside the existing in-process map. `GetSubmitTime` — and therefore
  `GET /entity/{id}/transitions?transactionId=`, its only server-side
  caller — now answers on **any node** and after a restart, not only on the
  node that committed. (`GET /entity/{id}?transactionId=` resolves through
  `GetVersionByTransaction` instead and was never node-local.) The
  1-hour retention is unchanged; pruning runs after commit rather than
  inside it.

- **Two nodes sharing one `CYODA_NODE_ID` are no longer silent.** The id
  seals a hand-over and its answer for the node they are sent to, so two
  nodes holding one id open each other's hand-overs. Until now a duplicate
  joined happily: the membership layer dropped the conflicting record on
  both sides, the node served traffic while being invisible to every peer,
  and the library's own conflict line reached `slog` at DEBUG. A node that
  sees one id claimed from two addresses now logs it at **ERROR** with the
  id and both addresses, once per address. A node that has not finished
  starting also refuses to start on it, which is how two nodes starting at
  the same instant are caught — the join exchange carries no record of the
  other yet, but the gossip that follows does, and a node can tell that the
  contested record is its own. A node that is **already serving** only logs:
  it refuses the exchange that would establish the duplicate, keeping the
  second record out of its own view, and carries on. Two clusters that each
  started healthily under overlapping ids and only later meet therefore give
  ERROR lines and two nodes serving under one id; watch for the line, fix
  the id and restart. See `cyoda help cluster` and
  `cyoda help config.cluster`.

- **`CYODA_CALLOUT_JOINED_RESPONSE_MAX_BYTES` (default `10485760`, 10 MiB)
  sets the ceiling on the answer to a compute member's callback.** That answer
  is built in memory and sent only once the transaction has been let go of, so
  everything waiting on the transaction — the end of the callout included —
  waits behind those bytes; the ceiling is what bounds that wait. It was a
  compiled-in 10 MiB, which a joined get-all or search at the documented
  maximum page size passes over ordinary entities. An operator whose compute
  members legitimately read that much in one callback now raises it, at the
  cost of memory held on the owning node. Zero or negative refuses to start.
  It governs neither ordinary, unjoined requests nor the callback's own request
  body, which keeps its fixed 10 MiB cap.

- **`CYODA_CALLOUT_JOINED_MAX_WAITERS` (default `128`) bounds how many of a
  compute member's callbacks may queue for one transaction**, and a new
  retryable `503` `TOO_MANY_JOINED_REQUESTS` is what the member is told past
  it. On the in-tree backends the callbacks of one transaction are served one
  at a time, so firing many at once buys a member no speed — but each one
  waiting held its whole request in memory for as long as the callout lasted,
  with nothing bounding how many there could be. The refusal comes before the
  request body is read where the door allows that, and touches neither the
  transaction nor the callbacks already queued. On it, back off and send the
  callback again; a processor that lets it escape fails its callout, and the
  operation is rolled back. Zero or negative refuses to start — an unbounded
  queue is what the cap exists to prevent. A paused callback's resume is never
  refused.

- **The published API document declares the transaction routing token and the
  statuses a joined request is answered with.** `X-Tx-Token` is a new optional
  header parameter (`components.parameters.TxToken`) on the thirty entity,
  search, message, audit and platform-api operations a compute member's
  callback may reach. Fifty-five operations, those thirty among them, declare
  `401`, `403`, `404`, `409`, `410`, `413` and `503`, the statuses the join
  layer answers a joined request with; four new shared response components
  carry them where an operation has no answer of its own for the status:
  `TransactionNotFound`, `TransactionGone`, `TransactionRollbackOnly` and
  `JoinedPayloadTooLarge`. `410` appeared nowhere in the document before, so a
  client generated from it had no way to send a callback and no way to read
  the refusal, and an operation declaring no `default` response could not
  describe one at all. The `410` response names both codes that share the
  status, `TRANSACTION_EXPIRED` and `CALLOUT_SUPERSEDED`;
  `properties.errorCode` tells them apart. The seven model and workflow
  administration operations carry neither the parameter nor `410` or `413`:
  they refuse a request carrying the header with `400
  MODEL_ADMIN_IN_JOINED_TRANSACTION` before the token is read — changing a
  model or a workflow from inside a callout is not supported. Nothing existing
  changed: the parameter is optional and the responses are additions.

- **Audit events carry `version` (entity change) or `eventId` (state
  machine).** `EntityChangeAuditEventDto.version` is the entity's version
  number for that change, strictly increasing over the entity's whole
  history including across delete and recreate — `(entityId, version)`
  identifies the event. `StateMachineAuditEventDto.eventId` is a time-based
  UUID the server assigns when it records the event, the same on every
  read, returned by the search endpoint and by
  `.../workflow/{transactionId}/finished` alike. Until now two entity
  change events of one transaction were identical on the wire and could not
  be told apart. See `cyoda help audit`.

- **Function conditions in criteria groups.** A workflow or transition
  criterion can hold function conditions at any depth: as members of `AND`,
  `OR` and `NOT` groups, nested to any depth, as well as the whole criterion.
  Group members are evaluated in declaration order, and a group stops as soon
  as its value is known — `AND` at the first false member, `OR` at the first
  true one — so a function condition that evaluation does not reach makes no
  callout. The whole criterion, every pre-check included, is checked against
  the model before the first callout, and a failed callout fails the
  operation. Before, a function condition inside a group imported and then
  failed every evaluation. The OpenAPI document adds
  `CriterionGroupConditionDto` for the group of a criterion. See
  `cyoda help workflows` (*Function conditions*).

### Changed

- **`CYODA_DEBUG` is removed from `cyoda help config`.** The help listed it
  as reserved; the server never read it.

- **Seven error codes the server never answers are removed** from the
  code set and from `cyoda help errors`: `TX_REQUIRED`, `TX_CONFLICT`,
  `TX_COORDINATOR_NOT_CONFIGURED`, `TX_NO_STATE`,
  `CLUSTER_NODE_NOT_REGISTERED`, `IDEMPOTENCY_CONFLICT` and
  `SEARCH_SHARD_TIMEOUT`. No response carried any of them.

- OpenAPI: `TokenResponseDto` no longer declares `refresh_token` or `scope`,
  which `POST /tenants/{tenant}/oauth/token` never sends; `expires_in` has the maximum 3600
  and `issued_token_type` the one value it takes,
  `urn:ietf:params:oauth:token-type:jwt`. The trusted-key operations state
  the `keyId` rule (`^[A-Za-z0-9._-]{1,128}$`), the setting that enables them
  (`CYODA_IAM_TRUSTED_KEY_REGISTRATION_ENABLED`) and the default `validTo`
  (`validFrom` plus `CYODA_IAM_TRUSTED_KEY_MAX_VALIDITY_DAYS` days).
  `TechnicalUserCredentialsDto` no longer declares `client_id_issued_at`,
  which is never sent; `client_secret` is declared as the 64 lower-case hex
  characters the server generates, and the `roles` examples are arrays.
  `POST /tenants/{tenant}/oauth/token` marks `grant_type` required (a request without it was
  always `400 unsupported_grant_type`) and says `subject_token` and
  `subject_token_type` are required for the exchange; `POST /clients`
  describes `withAdminRole` and `onBehalfOf` as they behave; the trusted-key
  register `400` list, `jwk`, `issuers`, `active` and `validTo` descriptions
  match the server (modulus 2048–4096 bits, `kid` = `keyId`, member cap,
  `active` unaffected by expiry).

- A scheduled transition records as `armedBy` the attributed principal of the
  write that armed it.

- Audit events: `actor` gains `kind`, and entity-change and state-machine
  events carry `executedBy`; state-machine events now carry `actor`.

- The compute test client (`cmd/compute-test-client`) authenticates with
  `CYODA_COMPUTE_CLIENT_ID` / `CYODA_COMPUTE_CLIENT_SECRET` (the
  `client_credentials` grant, refreshing its token before it expires)
  instead of `CYODA_COMPUTE_TOKEN`.

- `POST /tenants/{tenant}/oauth/token` bounds concurrent secret checks per node
  (`CYODA_IAM_TOKEN_MAX_CONCURRENT_SECRET_CHECKS`, default the number of CPUs
  the process may use (GOMAXPROCS); `503` when busy) and limits each client
  per node (`CYODA_IAM_TOKEN_REQUESTS_PER_MINUTE`, default 600;
  `429 slow_down`). The same bound covers the secret hashing of
  `POST /clients` and `PUT /clients/{clientId}/secret`, which answer
  `503 SERVER_BUSY` with `Retry-After: 1` when busy (new error code).
  Refusals are counted in `cyoda.auth.secret_checks.refused`.

- **The `NOT_FOUND` error code is removed.** No endpoint returned it; each
  resource has its own not-found code (for example `KEYPAIR_NOT_FOUND`,
  `TRUSTED_KEY_NOT_FOUND`, `MODEL_NOT_FOUND`). The `errors.NOT_FOUND` help
  topic is removed with it. The async search-job status value `NOT_FOUND` is
  a different thing and is unchanged.

- **PostgreSQL migration `000015` and SQLite `000010`: `search_jobs.point_in_time`
  is `NOT NULL`.** Every search job has a point in time and the stores have
  always written one; the column was declared nullable on a mistaken note that
  it was optional. The database now refuses a row without it. SQLite rebuilds
  the table for the change, inside the migration's transaction; the SQLite
  store also stops mapping a zero `PointInTime` to `NULL` and persists the
  instant as PostgreSQL always has.

- **memory and sqlite plugins: `WithClock` sets the physical clock** (liveness
  and timeouts), and the new `WithBusinessClock` sets the business clock
  (stamps and retention), which defaults to the physical one, so a caller that
  sets only `WithClock` sees no change.

- **The search reapers start after the cluster join,** so the snapshot-TTL
  and stale-job sweeps never run before the node has its peers' settings.

- **SQLite `Begin` reads the clock for a snapshot time after it takes the
  commit gate,** not before waiting for it, so the recorded snapshot time is
  the reading at that moment and can be later by the gate wait.

- **PostgreSQL migration `000017`, SQLite `000012` and `000013`: storage
  follows the platform clock.**
  - PostgreSQL `000017`:
    - re-creates `cyoda_stamp` and `cyoda_consistency_time` with an optional
      time argument; with none they read the database clock as before.
      Re-creating them gives `PUBLIC` its default `EXECUTE` again, so a
      deployment that revoked it re-applies its revoke after migrating;
    - drops the column defaults on `entities.creation_date`,
      `entities.last_modified`, `entity_versions.transaction_time`,
      `entity_versions.creation_date` and `search_jobs.created_at` (every
      insert writes them);
    - backfills `search_jobs.heartbeat_time` from `created_at` and makes it
      `NOT NULL`;
    - drops the unused `model_schema_extensions.created_at`.
  - SQLite `000012` drops `model_schema_extensions.created_at`, and `000013`
    backfills `search_jobs.heartbeat_time` from `create_time`.

- **A client that goes away mid-request is logged at DEBUG, with no ticket** —
  on HTTP (`common.WriteError`) and in gRPC (`buildErrorFields`), the two
  funnels every error response and envelope goes through. Nothing was wrong
  with the server and there is nobody to quote a ticket to; a compute member
  failing over used to produce one `ERROR` line and one minted ticket per
  queued callback, exactly when an operator wants a clean log. The status
  written is unchanged — a request whose own feature deadline expired is
  unaffected and still classified to `408`.

- **The published schema's `retryable` description now states cyoda-go's own
  behaviour.** `docs/cyoda/schema/common/BaseEvent.json`'s `error.retryable`
  said cyoda "should retry the calculation request" on it — cyoda-go never
  does; it passes the verdict on to the client and does not give the work to
  another compute member because of it (Cloud does retry on it, which is a
  recorded departure). See `docs/cloud-parity/callout-failover.md`.

- **A node whose `CYODA_NODE_ID` is already held refuses to start.** A node
  that sees its own id on a live node at another address — in an exchange
  with a seed, in one a peer started with it, or in the membership gossip
  that follows — keeps trying for the whole of `CYODA_STARTUP_TIMEOUT` and
  exits if the id is still held when that budget runs out. The message names
  `CYODA_NODE_ID`, the address the id was found at and, where there is one,
  the seed it was learned from. The node already holding the id keeps
  serving. A restart under the id of a node that left or died is unaffected,
  and so is a node with no seeds. A node that **crashed** and comes back at
  another address is refused at first, because its peers still hold the
  record of its previous life and nothing tells that record apart from a
  second node's — that record is what the budget is for: the peers reap it
  within seconds, and the attempt made after that admits the node. The check
  is a startup check only; what happens when a serving node's id is
  contested is in the entry above.

- **A callout picks among a tenant's matching compute members round robin.**
  The member picked longest ago goes next; one that has just joined goes first.
  Until now the choice was whatever a Go map iteration returned first.

- **A compute member's failure reaches the client whole.**
  `400 WORKFLOW_FAILED` reads `processor <name> failed: <the member's message>`,
  for a criterion `failed to evaluate transition criterion: <the member's
  message>`, and for a scheduled transition's function `schedule function <name>
  failed: <the member's message>`; the inner `processor dispatch failed:`
  segment is gone. It carries `retryable: true` exactly when the member's own
  `error.retryable` said so, on HTTP and in the gRPC envelope — the verdict was
  read and dropped. The member's warnings arrive too. All of it holds from
  whichever node the member was attached to: across nodes the message, the
  verdict and the warnings were replaced by `peer dispatch failed` on the way.
  Each piece of a member's own free text is cut to 512 characters where it
  becomes client text, ending with `…` so that a shortened message is
  recognisable, and one try's response carries at most 32 of its warnings. See
  `docs/cloud-parity/callout-failover.md`.

- **A stored answer limit above the server's bound is not clamped.** Import
  bounds `responseTimeoutMs` by `CYODA_CALLOUT_RESPONSE_TIMEOUT_MAX_MS`, but a
  workflow stored before a deployment lowered that bound keeps its value; its
  callout fails with `400 WORKFLOW_FAILED`, the message naming
  `CYODA_CALLOUT_RESPONSE_TIMEOUT_MAX_MS`, rather than running under a limit
  nobody asked for. No try is made.

- `cyoda.dispatch.duration` measures a whole callout, all its tries, waits and
  hand-overs included; its buckets stopped at 10 s — below a single answer
  limit — and run to 300 s.

- **A write is dated at the instant its transaction commits, not at the
  instant it started.** This changes the timestamps PostgreSQL-backed
  deployments report. `CURRENT_TIMESTAMP` is fixed at transaction start, so
  a transaction that opened at T0 and committed at T0+30s previously dated
  its writes T0; they are now dated T0+30s. The change covers `valid_time`,
  `transaction_time`, the reported `creationDate` / `lastUpdateTime`, the
  recorded submit time, and audit-event timestamps, and every row a
  transaction writes shares one instant. sqlite already dated every one of
  those values at commit, and memory all but one (see the `creationDate`
  fix below), so this brings PostgreSQL into line with a contract the other
  in-tree backends substantially already met rather than introducing a new
  one — but a client that compared a stored `creationDate` against its own
  clock will see the value move later.
  `wall_clock_time` is unchanged: it stays the physical moment of
  insertion. `docs/CONSISTENCY.md` §1a states the rule and its one
  residual window.

- **PostgreSQL migrations `000011`, `000012` and `000013`, and SQLite
  `000008`.** On PostgreSQL: the model index on `entities` is rebuilt
  without its partial predicate (a point-in-time read must see entities
  deleted since the instant); `entity_versions` and `entities` gain the
  temporal and transaction-id columns, backfilled from the documents;
  `entity_versions` gains a foreign key to `entities`, so a version row
  can no longer outlive the entity row a point-in-time read finds it
  through; `submit_times` is created; and both backends index audit events
  by `(tenant_id, transaction_id)`. **Operators: schedule a maintenance
  window** — the index builds block writers, and the column backfill
  scales with history. See `docs/plugins/POSTGRES.md`.

- **A callback's answer over the ceiling is refused with `413`
  `JOINED_RESPONSE_TOO_LARGE`, not a ticketed `500`.** The refusal names the
  ceiling in bytes and tells the member to page the read, which is the one
  thing it can act on; a ticket told it nothing about a page size it chose
  itself. Not retryable — the same request builds the same answer again. Both
  doors answer the same code, the gRPC one through its error envelope. The
  answer is still never truncated: the request fails.

- **Audit events of one instant now come back in a fixed order.** The merged
  entity-change / state-machine list sorts by `utcTime` newest first, then
  `EntityChange` before `StateMachine`, then `version` descending for entity
  change events or `eventId` descending for state machine events. Until now
  events of one instant were sorted by `utcTime` alone with an unstable
  sort, so their relative order could change between identical requests and
  an offset-based cursor walk over them could repeat or skip rows. See
  `cyoda help audit`.

- **`POST /clients?onBehalfOf=true` creates an on-behalf-of client; client
  DTOs carry `onBehalfOf`.**

### Fixed

- **`install.sh` verifies signatures again.** With `cosign` on `PATH` the
  script refused every install, and with `CYODA_COSIGN_VERIFY=required` no
  install could succeed: it treated GitHub's redirect for the `.sig` file as
  an error, passed `cosign` a flag it does not have, and expected the owner
  `cyoda` where the certificate says `Cyoda`. It now follows the redirect,
  pins the exact tag being installed, and matches the certificate. Without
  `CYODA_VERSION` it finds the Latest release through
  `github.com/.../releases/latest` instead of the GitHub API, which allows
  only 60 unauthenticated calls an hour per address. A
  release-smoke job installs a signed release with signatures required. An
  unknown `CYODA_COSIGN_VERIFY` value now stops the script instead of
  falling back to auto mode. v0.7.0 and v0.7.1, signed under the GitHub
  organization's earlier name, do not verify. The README and
  `cyoda help install` verify a `.deb`/`.rpm` package and the container
  image against the signature of the exact release.
- **A chart release no longer becomes GitHub's "Latest" release.** The
  chart workflow marked its release (`cyoda-X.Y.Z`, which holds only the
  chart archive) as latest, so after a chart release `install.sh` resolved
  the chart's tag and every `/releases/latest/download/` URL — `install.sh`,
  the `.deb` and `.rpm` packages, `SHA256SUMS` — answered 404. The binary
  release keeps the mark.
- **The available-transitions list holds only transitions a client can
  name.** `GET /entity/{entityId}/transitions` and
  `GET /platform-api/entity/fetch/transitions` listed every transition of the
  current state, disabled and scheduled ones included, though naming either
  on a save is refused with `TRANSITION_NOT_FOUND`. They now list the
  transitions that are not disabled and have no schedule, whatever their
  `manual`, as Cyoda Cloud does.
- **Help and deploy guidance that did not match the server.** The Helm chart
  is published (`cyoda/cyoda` from `https://cyoda.github.io/cyoda-go`); the
  install examples in `cyoda help helm` and `cyoda help run` render, and a
  chart upgrade uses `--reset-then-reuse-values`, which takes a newer chart's
  defaults for values you did not set (`--reuse-values` dropped them). The
  Ingress-to-Gateway migration guide reads the live Ingress objects
  (`helm template` has no `--reuse-values`). A `PUT` with an empty body is
  refused with `400`; use `PATCH` with `{}` to fire a transition without
  changing data. A save can name any transition that is not disabled and has
  no schedule, whatever its `manual`. A workflow export posted back unchanged
  is refused; re-import its `workflows`. A replayed `COMMIT_BEFORE_DISPATCH`
  processor carries a new `requestId`. `$.items.0` in a `groupBy` names a
  field called `0`. The `migrate.postgres.*` chart values are documented.
  The compose file's production hint and `deploy/docker/README.md` mount the
  signing key as a file, and the production-shaped `docker run` reads the
  key and the Postgres DSN from files. The install script's settings go on
  `sh`, after the pipe (`curl … | CYODA_VERSION=v0.9.0 sh`): written before
  `curl`, as the README showed, they never reached the script. Shell
  examples paste into interactive zsh as written: no comment line runs a
  command, opens a quote or redirects, and no comment follows a command.

- **gRPC: a snapshot the caller does not have, or results of one that has
  not finished, is the caller's error,** as it is on HTTP. A
  `SnapshotGetStatusRequest`, `SnapshotGetRequest` or `SnapshotCancelRequest`
  for an unknown snapshot answers `CLIENT_ERROR` with a
  `SEARCH_JOB_NOT_FOUND:` message (HTTP `404`), and a `SnapshotGetRequest`
  for a snapshot that has not finished `SUCCESSFUL` answers `CLIENT_ERROR`
  with `BAD_REQUEST:` (HTTP `400`). Before, both answered a ticketed
  `SERVER_ERROR`. A failed request is also logged once, on both doors, at
  its class's level: a client error one INFO line, a server-side failure one
  ERROR line with its ticket. Where the site that refused knows the event is
  more or less notable (an unreachable transaction owner at ERROR, a tenant at
  its async cap, a node that is not live, an owner address the peer address
  guard forbids or a search condition a backend and the request boundary
  disagree on at WARN), that one line is at its level instead, and no second
  line is written. On gRPC the line names the request (`rpc`, `type`,
  `ceId`). Before, gRPC logged a client error at ERROR, or not at all when it
  carried no cause, and a server-side failure twice; a write the workflow
  engine refused (a 412, a 409, a superseded chain) logged an ERROR before the
  funnel's line, and the refusals above logged two lines on both doors. An
  error answered inside a 200 body — a failed later chunk of a chunked HTTP
  collection, a per-id delete failure — is logged the same way. Before, such
  a chunk was logged only when the workflow engine refused it, a per-id
  delete failure only when it was a storage outage or a server-side failure,
  and a server-side failure in a chunk answered its internal message; it now
  answers the generic text with its ticket.

- **A schema extension is kept on every backend when its model is unlocked,
  re-imported or deleted.** On PostgreSQL, unlocking a model discarded the
  fields its entities had added while it was locked: the model's schema went
  back to the imported one. On SQLite, unlocking kept them, but a later
  import could be ignored (after a second lock and unlock, the export showed
  the schema from before the import), and a model imported under the name and
  version of a deleted model got the deleted model's added fields. Now, on
  every backend, unlocking keeps the schema the model had while locked, an
  import gives exactly the merged schema, and a deleted model leaves nothing
  behind. The in-memory backend already worked this way.

- **A gRPC request answers a store's conflict or unique-key refusal as HTTP
  does.** A lost write race, a unique-key violation or a unique-key field
  that is null, reported on a raw error, answered gRPC with a ticketed
  `SERVER_ERROR` while HTTP answered `409 CONFLICT` (retryable),
  `409 UNIQUE_VIOLATION` or `422 INVALID_UNIQUE_KEY`. gRPC now gives the same
  code.

- **A gRPC call forwarded to its transaction's owner answers `503
  TRANSACTION_NODE_UNAVAILABLE` when the owner cannot be reached, as HTTP
  does.** A dial or transport failure answered a ticketed `SERVER_ERROR`, and
  an owner that never answered held the call until the caller gave up.
  `CYODA_PROXY_TIMEOUT` now bounds the wait on gRPC as on HTTP: a unary call's
  response, or a streamed call's first message. The owner's own refusals
  reach the caller unchanged; any other failure of the hop answers a
  ticketed `SERVER_ERROR`. A forwarded answer larger than 4 MiB, which the
  owner may send up to `CYODA_CALLOUT_JOINED_RESPONSE_MAX_BYTES`, no longer
  fails on the hop.

- **A storage backend that loses a transaction's shard answers `409
  EPOCH_MISMATCH`, retryable.** The commercial cassandra plugin reports it
  when the shard a transaction ran on changes owner, after rolling the
  transaction back. It reached the caller as a ticketed `500`, or inside a
  workflow as `400 WORKFLOW_FAILED` with the store's text. The stock backends
  never report it.

- **A gRPC `EntityTransitionRequest` no longer writes an older copy of the
  entity's data over a concurrent write.** It read the data outside the
  transition's transaction, then wrote that copy back. A write committed
  between the two was lost, and the transition reported success. The
  transition now starts from the stored data, read inside its own transaction
  and not re-encoded; its processors may still change it. A write committed
  after that read fails the transition: with a retryable `CONFLICT`, or with
  `ENTITY_MODIFIED` when it lands after a `COMMIT_BEFORE_DISPATCH` segment has
  committed. The `404 ENTITY_NOT_FOUND` of a transition, PUT or PATCH of an
  unknown entity names the entity in its message and in `properties.entityId`
  (PUT and PATCH named neither before). See `cyoda help grpc`.

- **A search fails when stored entity data does not decode, as a get does.**
  HTTP direct search and async results returned such an entity with
  `data: null`, and gRPC direct search and snapshot results left it out with
  a WARN. Both were wrong answers. Every search writer now decodes every
  result before it sends the first one, and fails the request with a 5xx (gRPC:
  one `SERVER_ERROR` envelope) without sending part of the result.

- **A PATCH over stored data that does not decode is a 5xx, as a get is, not
  `400 BAD_REQUEST`.** The merge base was read with the request-body decoder,
  so a server-side fault read as the caller's error, and stored data that a
  get reads (content after the first value) refused every patch. The merge
  base is now read as a get reads stored data.

- **A model import no longer saves over a stored model when reading it fails.**
  The import reads the model first, to refuse re-importing a locked one with
  `409 MODEL_ALREADY_LOCKED`. Any read error counted as "no model", so a store
  failure skipped that refusal and saved a fresh descriptor over a locked
  model, without its unique keys. Only not-found means no model now; any other
  read error fails the import with a 5xx and saves nothing.

- **A workflow import that breaks one rule in several states is refused naming
  the same state every time.** The checks walked the states in Go's random map
  order, so the `400 VALIDATION_FAILED` named any one of them. They now walk
  the states in sorted order and name the first. The refusal of
  `startNewTxOnDispatch` outside `COMMIT_BEFORE_DISPATCH` now names the state
  too, as every other refusal of a processor or transition already did.

- **A `COMMIT_BEFORE_DISPATCH` processor that fails after its segment boundary
  committed has its `STATE_PROCESS_RESULT` in the audit trail.** The record
  was written in the transaction the boundary had already committed, every
  backend refused it, and the trail showed `PAUSE_FOR_PROCESSING` with nothing
  after it, as for a cascade that stopped. The engine now writes the record in
  a transaction of its own, with `success: false`, the member's own
  `failReason`, the cascade's transaction id and the request's principal. The
  operation still fails as before. A boundary that itself fails still leaves
  no record: it is rolled back with the segment, or, when the segment's commit
  was interrupted and its outcome is in doubt, not kept. See `cyoda help audit`.

- **SQLite and PostgreSQL: a number in a state-machine audit event's `data`
  reads back with every digit it was recorded with.** These backends read it
  back as a 64-bit float, so a number such as `12345678901234567890` lost
  digits; the memory backend kept it exactly.

- **OpenAPI: a condition's `value` is described as the server accepts it,
  and each condition union selects its member by `type`.** `value` on
  `SimpleConditionDto` and `LifecycleConditionDto` was typed as an object and
  required. The server accepts a string, a number or a boolean, or a
  `[low, high]` pair of those for `BETWEEN` and `BETWEEN_INCLUSIVE`, and
  accepts `null` or no `value` only for `IS_NULL` and `NOT_NULL`; the schema
  now says so. Every condition `oneOf` (criteria, the pre-check, search)
  carries a discriminator mapping `type` to its member, so a validator checks
  only that member. The wire is unchanged.

- **Helm chart: `CYODA_NODE_ADDR` names the HTTP port.** It named the gRPC
  port `9090`, so on more than one replica a request proxied to the node
  that owns its transaction, and a callout handed over to another node,
  reached that node's gRPC server instead of its HTTP API.

- **An async search submitted without `pointInTime` no longer misses
  confirmed saves.** Before, it ran at the receiving node's clock, which can
  run ahead of saves still committing or behind another node's. It now runs
  at a fresh consistency time, recorded on the job, so a submit can now
  answer `503 CONSISTENCY_TIME_UNAVAILABLE`.

- **PostgreSQL: the change history read inside a transaction lists committed
  versions only**, as the other backends already did. Before, it also listed
  the transaction's own uncommitted versions.

- **`POST /tenants/{tenant}/oauth/token` in mock IAM mode answers `501 NOT_IMPLEMENTED`.**
  Mock mode issues no token; the endpoint answered `500` with a ticket and
  logged a routing error. It now answers `501` with the detail "token
  issuance requires JWT IAM mode", like the client and trusted-key
  endpoints, and logs nothing. JWT mode is unchanged.

- **Responses that carry a credential are never cached.** Every
  `POST /tenants/{tenant}/oauth/token` response (both grants, success and error) and the
  plaintext secret from `POST /clients` and `PUT /clients/{clientId}/secret`
  now come with `Cache-Control: no-store` and `Pragma: no-cache`, as
  RFC 6749 §5.1 requires of a token response.

- **An out-of-range grace period on key-pair issue names the field the
  request carries.** `POST /oauth/keys/keypair` answered `400` with
  "gracePeriodSec must be …" for an out-of-range
  `invalidateGracePeriodSec`; the detail now names
  `invalidateGracePeriodSec`. The key-pair invalidate endpoint, whose field
  is `gracePeriodSec`, is unchanged.

- **Tokens from `/tenants/{tenant}/oauth/token` carry `aud` when `CYODA_JWT_AUDIENCE` is
  set.** Both grants, `client_credentials` and token exchange, issued tokens
  without an `aud` claim, while the validator requires it whenever
  `CYODA_JWT_AUDIENCE` is set, so a server configured with an audience
  refused its own tokens with `401`. Issued tokens now carry the configured
  audience; with `CYODA_JWT_AUDIENCE` empty they carry no `aud`, as before.

- **Deleting a key that is absent is not an error on any storage backend.**
  The storage SPI now requires `Delete` of an absent key — on the KV, message
  and workflow stores — and `DeleteBatch` to return no error, and its
  conformance suite tests it. The cassandra backend returned not-found
  instead, so a `DELETE /message` batch that named an absent id answered
  `500` on cassandra and `200` on the other backends. The cassandra plugin
  conforms from the release that pins this SPI; see `COMPATIBILITY.md`.

- **A runtime-issued signing key pair only worked on the node that issued
  it.** In a cluster, a token signed with one was rejected by every other
  node, and the key pair itself did not survive a restart. Key pairs are now
  stored in the SYSTEM-tenant KV store and shared by every node of the
  cluster (see Breaking).

- **A trusted-key admin write could act on a stale copy, miss a rotation's
  sibling, or leave a failed rotation half done.** An invalidate or
  reactivate read the node's cache rather than the store, so a node that had
  not yet received an earlier delete could write the deleted record back; a
  rotation (`invalidatePrevious`) listed siblings from that cache too, so it
  could miss one registered on another node; and a sibling write that failed
  partway left the rest as they were. Trusted keys now have no node copy:
  every call reads and writes the store, a rotation lists the tenant's keys
  from it, ends the previous keys first and writes the new key last, so a
  failure partway never leaves a key the admin asked to end still verifying,
  and a retry completes it. Signing key-pair admin writes take a store
  mutex, read the current records from KV rather than the node copy, and
  apply the result to the copy only after the KV write succeeds, so
  verification never waits on KV; a multi-record write that fails partway
  tries to restore every record it already wrote — a restore that itself
  fails is logged at ERROR naming the records left changed, and a crash
  between writes can still leave the new record active alongside old
  siblings, for the admin to repeat.

- **A key's timestamp could make its stored record unreadable.** An offset
  timestamp such as `9999-12-31T23:59:59-05:00` is in year 10000 in UTC, and
  a stored record cannot hold that year in a form it can read back. Issuing
  or reactivating a key pair, and registering or reactivating a trusted key,
  stored it anyway: an unreadable trusted-key record stopped every node from
  starting after a restart, and an unreadable key-pair record blocked all
  signing. A `validFrom` or `validTo` (the default included) whose
  UTC year is outside 1–9999 is now refused with `400 BAD_REQUEST`, and
  neither store writes one. A trusted-key record that cannot be read no
  longer stops a node starting: it is skipped with an ERROR, which refuses
  only that key, and `DELETE` removes it.

- **A scheduled transition could run twice at the same time.** A task still
  running after `CYODA_SCHEDULER_REDISPATCH_BACKOFF` (30 s) was dispatched again,
  to the same or another node, while the first run went on. Only one run could
  commit, but both ran their processors, and a slow callout alone takes 30 s. A
  task now has one owner, and another node takes it over only once the owner
  has stopped heartbeating (see Breaking).

- **A node that had recovered a panic kept its share of scheduled work.** The
  round-robin distribution did not read node health, so a node taken out of the
  Service by `/readyz` still received its share of every scan. A node latched by
  a panic anywhere — in an HTTP or gRPC request, in async search or in the
  scheduler itself — now claims nothing. Its runs in progress go on unless the
  panic was inside the scheduler, and it keeps heartbeating so they are not
  taken over while they may still commit. See `cyoda help run` and
  `docs/cloud-parity/scheduled-transitions.md`.

- **A write a processor made through its own callback is kept when the
  processor answers with no payload.** The documented way for a processor to
  change its entity itself — write it through a joined callback and return no
  mutations — did not work: the engine went on with the entity as it had
  dispatched it and saved that over the callback's write. An answer with no
  `payload` now leaves the entity as the callback left it, and so does
  `{"data": null}`, which is no data rather than a null payload. This holds
  under `SYNC`, `ASYNC_SAME_TX` and `COMMIT_BEFORE_DISPATCH` with
  `startNewTxOnDispatch: true`, and for a callout handed to another node, whose
  answer now states that there was no payload. An answer that carries data
  still replaces the entity's data, the callback's write included. An update
  that carries `If-Match` keeps the callback's write too (see Breaking). See
  `cyoda help grpc` and `cyoda help workflows`.

- **An async search job could be run twice, or lose its results, when the
  PostgreSQL main pool was busy.** A job's heartbeat and the claim of a stale
  job waited for a connection of the pool that entity transactions use, so a
  busy pool made a healthy job look stale and another node took it over while
  it still ran; the sweep that claims stale jobs could itself wait on that pool
  behind the snapshot-expiry reap. Heartbeats and stale-job claims now run on
  the scheduler pool (`CYODA_POSTGRES_SCHEDULER_CONNS`) and never wait on the
  main pool; the writes the sweep owes jobs it will not run go to a separate
  pass, and snapshot expiry has a goroutine of its own. Clearing a job's
  results is fenced by the claim it was made under, like its heartbeat and its
  release, on every backend and whether or not the pool is busy: a late clear
  from a node that has lost the job deletes nothing. See
  `cyoda help config database` and `docs/plugins/POSTGRES.md`.

- **A collection write that joined an open transaction is no longer split
  into `transactionWindow` chunks.** A compute node's callback made with the
  transaction token commits nothing — the transaction's owner does — yet a
  joined collection larger than the window (default 100) was split, and a
  failure in a later chunk answered `200` with chunk results claiming the
  earlier chunks were committed. The owner could then commit those items
  while the compute node read the answer as partial success. A joined
  collection now runs as one unit, so a failure in any item fails the
  request, and an explicit `transactionWindow` on a joined request is
  rejected with `400 BAD_REQUEST`, as `transactionSize` and
  `transactionTimeoutMillis` already are — also on a single-object create,
  where it used to be ignored, and on the gRPC collection events
  (`CLIENT_ERROR` `BAD_REQUEST`), which used to accept and ignore it. See
  `docs/cloud-parity/transaction-control-params.md`.

- **A compute node's callback never commits the transaction it joined.** A
  callback runs in the transaction of the operation that called the compute
  node out. When the callback's write — a create, an update or a transition,
  one entity or a collection, over HTTP or gRPC — ran a workflow that reached
  a `COMMIT_BEFORE_DISPATCH` processor, that processor committed the calling
  operation's transaction part-way through the operation, dispatched itself,
  and only then was the callback refused with a `500`. The calling operation
  carried on in a transaction that no longer existed. The write is now refused
  at that processor, before the transaction is flushed or committed and before
  the processor is dispatched, with the new `409 COMMIT_IN_JOINED_TRANSACTION`
  (not retryable), which names the workflow and the processor. The calling
  operation's transaction stays open for it to commit or roll back; what the
  refused workflow had already done in it — its audit events, and the effects
  of earlier steps — is the calling operation's to keep or discard, as with
  any failed callback. Both values of `startNewTxOnDispatch` are refused. A
  compute node that needs such a write makes it as an independent request,
  without the transaction token.
  See `docs/cloud-parity/commit-in-joined-transaction.md`.

- **A signing key pair signs and verifies only inside its validity window.**
  A key pair still marked active kept verifying bearer tokens after its
  `validTo`, and a key pair issued with a future `validFrom` was used to sign
  at once. Tokens are now signed only with a key pair inside its window, and a
  token whose key pair is outside it is an ordinary `401`. JWKS still
  publishes a key pair ahead of its window. Issuing a key pair is now
  `400 BAD_REQUEST` for a future `validFrom` together with
  `invalidateCurrent` (once the bootstrap key is revoked, it can leave no key
  to sign until the new window opens) and for a `validTo` that is not in the future
  (the key pair could never sign). Reactivating a key pair with a future
  `validFrom` is `400` too: it would put the key pair outside its own window
  at once. Invalidating the last key pair that can sign stays allowed, since
  revocation must always work. When two key pairs share the latest
  `validFrom`, the one with the greater key id signs, instead of an arbitrary
  one. See `docs/cloud-parity/signing-key-window.md`.

  The bootstrap signing key no longer has a window: it used to expire
  `CYODA_IAM_KEYPAIR_DEFAULT_VALIDITY_DAYS` after each node's start, which
  differed per node and reset on every restart; it now lasts as long as
  `CYODA_JWT_SIGNING_KEY` supplies it, and the startup warning about its
  expiry is gone.

- **Token exchange accepts only a trusted key registered in the exchanging
  client's own tenant.** The grant found the key that verifies a subject
  token by `kid` across every tenant, and bound the result to a tenant only
  through the subject token's own `caas_org_id` claim, which the key holder
  writes. A holder of a key registered in one tenant, with the credentials of
  any M2M client of another, could get a token for that other tenant with any
  user id and roles. The key is now looked up in the client's tenant only; a
  key from another tenant is `400 invalid_request` ("unknown or inactive
  trusted key"), like an unknown one. The lookup reads that tenant's key from
  the store instead of scanning every tenant's keys. See
  `docs/cloud-parity/trusted-key-tenant.md`.

- **A grace period no longer lengthens a signing key pair's window.**
  Invalidating a key pair, directly or by rotation, sets its `validTo` to now
  plus the grace period or its existing `validTo`, whichever is earlier.
  Before, invalidating an expired or already revoked key pair with a grace
  period made it valid again.

- **`cyoda help auth trusted-keys` described a feature cyoda-go does not
  have.** It said a JWT signed with a trusted key could be sent as a bearer
  token on API calls. A trusted key verifies only the subject token of the
  token-exchange grant; the topic, `auth.tokens`, `auth` and the README now
  say so. The topic's registration and reactivation examples also match the
  API now (`jwk` on registration; `validTo` on reactivation).

- **An answer that arrives and cannot be read ends its callout at once, instead
  of being waited out.** A member's answer whose fields do not have the types
  the schema declares — `"success": "yes"`, a non-boolean `matches` — failed to
  decode, and nothing then told the callout the answer had come: it waited out
  its answer limit, spent a try, and reported a retryable `503` about a member
  that had in fact answered. It now ends as what it is, an answer that could not
  be read (`400 WORKFLOW_FAILED`, not retryable), on the same path an explicit
  `"success": null` takes. An answer that is not JSON at all names no
  `requestId`, so nothing identifies the callout it belongs to and the answer
  limit remains the only bound on it.

- **Every answer the server cannot read now says why.** The `400` carried a
  bare "the compute member's response could not be read" for a missing
  `matches` and for a payload that is not an object, while an explicit
  `"success": null` named its key. All of them now end with the reason — the
  key that was missing, the part that did not decode — in this node's own
  fixed words, never a member's. The error code is unchanged.

- **A compute member's answer that omits `success` is read as success, as the
  published schema says it is.** `success` is declared optional with the default
  `true` (`docs/cyoda/schema/common/BaseEvent.json`), and cyoda-go read an absent
  key as `false`: a processor, criterion or function response that left the key
  out ended the operation with `400 WORKFLOW_FAILED` and the message `… returned
  failure`, although the member had reported nothing of the kind. The same
  payload meant the opposite on Cyoda Cloud, which applied the default. All three
  responses now apply it. **A compute member reporting a failure must send
  `success: false` explicitly** — an empty or partial response is not a failure
  report, and neither is an `error` object on its own: a response carrying an
  `error` and no `success: false` succeeds, and its message reaches nobody.
  What this widens, plainly: a processor answering
  `{"id": "…", "requestId": "…", "entityId": "…"}` — the three identifying
  fields the published schema requires, and nothing else — now succeeds, leaves
  the entity as it was and lets the transition continue, where before it ended
  the operation. A member whose framework emits
  a bare or truncated response on a crash therefore no longer fails the
  operation by accident — it must report the failure itself. The default fills
  in the flag, never a verdict, so what actually decides something is unchanged:
  a criteria answer that omits `matches` is still refused as an answer that
  could not be read, and a processor payload that cannot be read still fails the
  callout. The criteria response schema now requires `matches` on any response
  but an explicit `success: false` one, where it used to require it only of an
  explicit `success: true` one. The default belongs to an absent key alone: an
  explicit `"success": null` is not a boolean, so it is neither the default nor
  a flag, and an answer carrying it is refused as one that could not be read —
  for all three callouts alike, so a criterion answering
  `{"success": null, "matches": true}` decides no transition. **Nothing at all
  is read out of an answer the server could not read**, and that is now one
  rule for every such answer rather than two: a member's `warnings` are
  surfaced only from an answer that could be read, so an answer refused for a
  null `success`, for a `payload` that is not an object, or for a criterion
  with no `matches` no longer has its warnings passed on to the client either.
  A member that reports a failure has been read perfectly well and its warnings
  still reach the client beside its message. Cyoda Cloud fails on those same bytes rather than reading success
  out of them. See `cyoda help grpc` and
  `docs/cloud-parity/callout-failover.md`.

- **A callout is never given to a compute member that has already gone.** A
  compute member whose stream drops is failed and detached the instant the
  drop is noticed; its registration is removed a moment later, when its stream
  handler returns. In between it was still eligible, so a callout could be
  routed to a member every request against which already failed — answering
  `503 COMPUTE_MEMBER_DISCONNECTED` although another compute member for the
  same tags was connected and ready. A member that has been detached is no
  longer a candidate, so the callout goes to a live one, and none of a
  callout's tries is spent on a member already known to be gone — nor is such
  a try reported to the client as an attempt. Its tags are no longer advertised
  to the other nodes either, so a node stops inviting work it cannot serve.
  Where the leaving member was the only one matching the callout's
  `calculationNodesTags`, the callout now waits for a compute member to appear —
  for `CYODA_DISPATCH_WAIT_TIMEOUT`, as it does whenever there is none — and
  answers `503 NO_COMPUTE_MEMBER_FOR_TAG` if none does, instead of spending a
  try on the member that had gone and answering
  `503 COMPUTE_MEMBER_DISCONNECTED` at once. The one remaining instant — the
  member leaving between being chosen and the request being registered against
  it — still ends that try, as `cyoda help errors
  COMPUTE_MEMBER_DISCONNECTED` describes, and the callout moves on to the next
  member.

- **A compute member that had been given up on could still write into the
  transaction — last.** Its callbacks were accepted until the transaction
  closed, so the write of a slow member could land after its replacement had
  answered and after later processors of the same transition had run; under
  `ASYNC_NEW_TX` the write of a processor that *failed* could land after its
  savepoint was undone, and be committed. A replaced member is now fenced, and
  the engine waits for a callback in progress before it carries the callout on.
  See `docs/cloud-parity/callout-failover.md`.

- **Two callbacks at once on one transaction crashed the node, or failed the
  operation.** Only entity writes were serialised. On the memory and SQLite
  backends two parallel reads by one compute member were enough to stop the
  process for every tenant (`concurrent map writes`); on PostgreSQL the second
  user of the operation's connection failed with `conn busy`. Every joined
  request now takes the transaction's lock in the join layer, with no change to
  any storage plugin.

- **A compute member that disconnected in the middle of a callback destroyed the
  operation's PostgreSQL connection.** The cancelled statement made the driver
  close the connection the owning operation was running on, and the operation
  failed with it. A joined request is no longer cancelled by its client.

- **A savepoint failure in `ASYNC_NEW_TX` passed as a processor failure.** A
  savepoint that could not be undone was a warning — the failed processor's
  writes were committed; one that could not be created or released was counted
  as the processor's own, non-fatal failure, silently skipping it. Each now
  fails the operation with a ticketed `5xx`, and the PostgreSQL plugin's
  savepoint errors are classified like its other statements instead of reaching
  a `400` body raw. A write race lost inside the savepoint is the retryable
  `409 CONFLICT` of the Breaking entry, not a savepoint failure.

- **A callout whose transaction token could not be minted was sent without
  one**, so the compute member's callbacks would have run outside the
  transaction. It now fails before anything is sent.

- **A callout handed to another node and broken off mid-way was tried on the
  next node regardless**, which for a processor could run it twice. A lost
  answer counts as a try and is followed by another only when a repeat is safe.

- **A node whose dispatch replay cache is full no longer fails callouts handed
  to it**; it answers that it took no work, and the next node is asked.

- **A callout may not run as one tenant over another's entity.** A hand-over
  carries two tenants — its own, which becomes the user context, and the
  entity metadata's, which is handed to the local dispatcher — and nothing
  compared them. A mismatch is now answered, under seal, as a `terminal`
  refusal with no try made, and so is an absent entity tenant: every callout
  kind — processor, criteria and function alike — is built from a live
  stored entity whose tenant is always set, so an empty one can only come
  from a hand-crafted peer body. The owner reports a ticketed `500`.

- **A node's answer to another node's call could be replaced by anyone on the
  network path.** The answer to a handed-over callout was not authenticated, nor
  was the answer to the call that delegated a scheduled transition, so speaking
  for the answering node took no cluster key: a forged success silenced the
  `peer forward failed` warning while the transition never fired on that peer —
  the task itself was not lost, a later scan redispatched it, but nothing said
  so. A hand-over's answer is sealed for the one request it answers (see
  Breaking), and the scheduled-transition call no longer exists; an answer
  that cannot be opened is a lost answer. Calls between nodes follow no
  redirect.

- **A node's own internal error text no longer reaches a client in a callout
  failure.** A request the node could not build, and a member's answer it could
  not read, put the underlying error's text into a `400` body, where it could
  quote bytes of the tenant's own entity payload. The client reads
  `internal error` with a ticket, and the cause is logged by shape, never by
  text.

- **A node hosting compute members of more than a handful of tenants vanished
  from the cluster.** Tenants and tags rode in the membership layer's node
  metadata, which the library caps at 512 bytes — the eighth tenant with a
  36-character id, or the fourth with a 100-character one. Past it the node
  published empty metadata: every peer dropped it, no callout was handed to it
  for any of its tenants, a callback routed through a peer could not find the
  transaction's owner, the scheduler gave it no work, and it dropped out of its
  own view; nothing reported it beyond one warning line. The metadata now
  carries identity and a list version only; the lists travel over the membership
  layer's reliable channel, and a node that is behind fetches them. A node whose
  identity cannot fit the metadata refuses to start (see Breaking), and the
  channel has two instruments of its own (see Added).

- **A transaction routed to a node whose membership metadata cannot be read
  answers `503 TRANSACTION_NODE_UNAVAILABLE`**, as for any other node that is
  not available. It answered `500`.

- **A workflow export of a function-driven scheduled transition carried
  `"delayMs": 0`, which the API's own schema rejects.** The exporter
  marshalled the schedule's wire type directly, and its delay field had no
  `omitempty`, so a schedule fired by a Function callout — which has no
  static delay at all — still emitted a meaningless zero delay alongside
  `function`, violating the published schema's `minimum: 1` and its
  documented mutual exclusion between `delayMs` and `function`. The key is
  now omitted when there is no static delay. Import now refuses the old
  export's `"delayMs": 0` beside a function; see **Breaking** above.

- **A point-in-time read costs what the model costs, not what the history
  costs (PostgreSQL).** The point-in-time base query resolved the latest
  revision per entity with `DISTINCT ON (entity_id)` over
  `entity_versions`, so the planner walked every revision of every entity
  up to the instant and applied the caller's condition afterwards — a
  point-in-time search, an async snapshot scan and grouped statistics at an
  instant all scaled with the length of the history. The query now
  enumerates the model's entities and probes each one's revision through a
  lateral join into the bi-temporal index. On 10,000 entities of 250
  revisions, a search whose condition matches one entity went from 4.9 s to
  178 ms; an unbounded scan from 2.0 s to 150 ms. Results are unchanged.

- **Two reads at the same point in time can no longer disagree
  (PostgreSQL).** Because a write was dated when its transaction started, a
  read at an instant between a transaction's start and its commit missed
  its writes while the same read after the commit found them — the past
  changed after it had been served. Dating at commit closes that window
  down to the commit itself.

- **An audit event reports its transaction's commit instant on every
  backend.** memory and sqlite reported the clock of whichever process
  recorded the event, so an entity's audit trail could drift from — or
  invert against — its own version history. A cross-backend parity
  scenario now pins the two together. Events the engine labels with a
  cascade entry's transaction rather than the recording one keep the
  recording process's clock; they were never stamped before either.

- **A caller-supplied `creationDate` is ignored on every backend (memory).**
  An entity's creation date belongs to the store, but the memory backend
  kept a non-zero value supplied on the entity and only substituted its own
  clock for a zero one. The engine always supplies one — it builds the
  entity from its own clock before the transaction is even opened — so a
  created entity reported a `creationDate` dated at the *start* of the
  write, the gap being the whole transaction lifetime including processor
  callouts. That is the same defect this release removes from PostgreSQL,
  left standing on the one backend nothing checked. sqlite and postgres
  already ignored the caller. A new SPI conformance case,
  `Save/CallerCreationDateIgnored`, pins it on every backend and covers the
  transactional and non-transactional write paths separately.

- **A non-transactional `Save` and `Delete` are each one transaction
  (PostgreSQL).** Both ran as separate auto-committed statements: `Save`
  inserted the `entities` row with a `'null'::jsonb` placeholder before
  updating it, so a concurrent reader could observe `doc = 'null'` and a
  process death could leave `entities` updated without its version row;
  `Delete` could leave a tombstone version recorded for a delete the
  `entities` table never applied. Each now runs in a transaction of its
  own. A concurrent non-transactional `Save` and `Delete` on the same
  entity can now deadlock on opposite lock orders; PostgreSQL breaks the
  cycle and the loser gets the same retryable `409 CONFLICT` any other lock
  conflict produces — a new failure mode, not a new outcome.

- **`transitions?transactionId=` resolves a `CompareAndSave` write.** The
  endpoint derives a point in time from the transaction's submit time;
  because `CompareAndSave` dated its version after that submit time, the
  lookup could miss its own write.

- **Two tenants whose ids differ only in case no longer share a blob
  directory (memory).** The in-memory backend built a message blob's path
  from the raw tenant id and message id, so on a case-insensitive
  filesystem — APFS and Windows, both release targets — `tenant-a` and
  `tenant-A` were one directory: the second `Save` overwrote the first, and
  a `Get` by one tenant could return the other's bytes. The in-memory
  backend is what an unconfigured binary runs. Both segments are now
  hex-encoded under an `os.Root`, so a traversing, colliding, case-folding,
  empty or reserved name is **unrepresentable** rather than rejected, and
  the hand-rolled path check it replaces is gone. Encoding doubles each
  segment: a tenant is capped at 100 bytes where it enters the engine, and
  a message id — server-generated, 36 bytes — is usable to 127 before the
  filename limit, beyond which an over-long id is an ordinary write error.

- **`Save` and `Get` pair a blob with its own metadata (memory).** `Save`
  renamed the blob into place and inserted its metadata as two separate
  steps, so two concurrent saves of one id could leave one writer's blob
  paired with the other's header; `Get` had the same split on the read
  side, copying the header under the read lock and opening the blob after
  releasing it. Both are now single critical sections. The payload copy
  stays outside the lock. Unreachable over HTTP, where message ids are
  server-generated, but the SPI admits any id.

- **A `500` from `POST /tenants/{tenant}/oauth/token` carries a ticket.** The endpoint's
  four `server_error` paths emitted the bare RFC 6749 §5.2 pair and logged
  nothing correlatable, so an operator had no way to tie a caller's report
  to a log record. The ticket now rides in `error_description` as
  `server_error [ticket: <uuid>]` — the RFC fixes the body shape and has no
  dedicated field — and the same ticket is logged with the underlying
  cause, which stays out of the response. No OpenAPI change:
  `error_description` is already a declared string.
  ([#588](https://github.com/cyoda/cyoda-go/issues/588))

- **A shutdown signal that arrives during startup is a clean exit.** The
  goroutine that serves gRPC and the one that stops it on `SIGTERM` /
  `SIGINT` start side by side, so a signal landing before the gRPC server
  had begun serving stopped it first; grpc-go then reports
  `the server has been stopped` from `Serve`, and cyoda-go took that for a
  serve failure — logging `server group exited with error` and exiting with
  status `1` after a shutdown that had in fact drained normally. An
  orchestrator that reads the exit status (a Kubernetes rollout replacing a
  pod that was still starting, a systemd unit) saw a crash where there was
  none. That outcome is now the clean shutdown it always was, exit status
  `0`, the same as a stop that lands once the server is serving. A gRPC
  server that genuinely cannot serve still fails the process, and still
  brings the HTTP and admin listeners down with it rather than leaving them
  up with no gRPC server behind them.

- **A port that cannot be bound fails startup before anything is served.**
  Only the gRPC port was bound up front; the HTTP and admin ports were bound
  by their servers as they started, so a conflict on either surfaced after
  the gRPC server was already accepting, as a `server group exited with
  error` from a process that had briefly been up. All three sockets are now
  bound before any server starts. A conflict is a `listen failed` log naming
  the listener (`http listener: listen tcp :8080: bind: address already in
  use`) and exit status `1`, with nothing having served a request — and the
  node is torn down on the way out, so a clustered node deregisters from its
  peers instead of leaving them to find out by failure detection. The gRPC
  bind failure, which already failed fast, skipped that teardown; it no
  longer does. Bind addresses are unchanged: the application and gRPC
  surfaces on every interface, the admin surface on
  `CYODA_ADMIN_BIND_ADDRESS`. That value is now a bare host: an IPv6
  literal is written `::1`, which used to be rejected as a malformed
  address, and the bracketed `[::1]`, which used to be the only spelling
  that worked, no longer is one. Two log lines read
  differently: the HTTP and admin `server starting` lines carry the address
  actually bound (`[::]:8080`, not `:8080`), and the line after a drain is
  `shutdown requested, servers stopped`.

- **Telemetry is flushed when a port cannot be bound or a server fails.**
  Both ended the process with `os.Exit`, which skips deferred calls, so the
  OTel flush registered at startup never ran and the spans and metrics
  describing the failure were the ones most likely to be lost. The serving
  path now returns its exit status to `main` instead. Two exits still flush
  nothing: a startup failure inside `app.New` (configuration, bootstrap, the
  storage backend), which exits directly, and the hard exit forced by a
  second signal (status `2`), which is meant to. The flush is also bounded
  now, on every exit including a clean one: it gets 10 seconds, the same
  budget as a server drain, where it used to run on the exporter's own
  timeouts — about 30 seconds against a collector that accepts and never
  answers, longer than the default Kubernetes termination grace period
  leaves once the drains are done. A flush cut short is reported by the
  existing `OTel meter provider shutdown error` / `OTel trace provider
  shutdown error` warnings.

- The help index claimed gRPC responses carry `errorCode` and `retryable` in
  trailer metadata, and showed an envelope `code` that is never sent. Neither
  was true; `errors` now shows the envelope as it is.

- **The published event schemas now assert the composition they always appeared
  to.** Every document in `docs/cyoda/schema/` declares JSON Schema Draft
  2020-12, and the 47 that build on `BaseEvent` composed with `extends` — a
  draft-03 keyword, dropped in draft-04 and replaced by `allOf`. Under 2020-12
  an unrecognised keyword is ignored, so those documents were valid and
  asserted nothing about the base: a criteria response validated as its own
  three fields, with nothing checking `success`'s declared boolean type,
  nothing applying `BaseEvent`'s `required` list and nothing checking the
  `error` object's shape. `{"success": "yes", "matches": true}` validated.
  They now compose with `allOf`, and those three things are decided. **No wire
  type and no runtime behaviour changed**: nothing in cyoda-go validates a
  payload against this tree — it decodes in Go, from types generated from it —
  and `api/grpc/events/types.go` regenerates byte-identically, because the
  generator already inlined the base's fields and required list (it now keys
  that off `allOf`). This is the published contract catching up with what the
  code already did. Anyone validating a compute member's answer against the
  tree gets the checks the composition always implied: a calculation response
  owes its own `id`, and sends `error` as an object or not at all. Payloads the
  server accepted before are still accepted — but `cyoda help grpc` showed
  response examples without an `id` and with an explicit `"error": null`, which
  would not have validated, and those are corrected here. Cyoda Cloud's copy of
  the tree still uses the old keyword, so the two are not byte-identical until
  it follows; see `docs/cloud-parity/event-schema-composition.md`.

  The same change removes `"type": "any"` from the ten properties that carried
  it. That is the `jsonschema2pojo` spelling of "any value", not a JSON Schema
  type name, and a conformant validator does not read it permissively — it
  refuses to compile the document, and with it every clause the document does
  state. Sixteen of the sixty-six schemas were unusable that way, including
  `common/DataPayload.json` and the six that reach it, so the composition above
  bought those sixteen nothing until this was resolved. 2020-12 spells "any
  value" by omitting `type`, which is what the tree now does; the sibling
  `existingJavaType` stays, being the generator extension Cloud's copy needs.
  `api/grpc/events/types.go` regenerates byte-identically here too. Cloud's
  copy still carries the construct.

- **The reference compute member sent a function answer the published tree
  refuses.** `cmd/compute-test-client`'s function response omitted `entityId`,
  which all three calculation responses require and which its processor and
  criteria responses both send. A customer copying it as the worked example got
  an answer that would not validate. It now names the entity it answers about,
  on the successful and the failure path alike.

- **A failed state machine audit read answers `503`/`500` instead of a trail
  with those events silently missing.** The audit search endpoint swallowed a
  `StateMachineAuditStore` factory or read failure and answered `200` with the
  state machine events left out — the same failure already answered `503` on
  the workflow-finished endpoint. It now answers `503 STORAGE_UNAVAILABLE` on
  a storage outage or a generic `500` with a ticket id otherwise, matching the
  finished endpoint. A request filtered to `EntityChange` only is unaffected.

- **The memory backend no longer reuses a version number after a delete and a
  recreate.** It numbered a new version from the last non-tombstone row, so
  create → delete → save gave the recreate the deleted row's own version
  number instead of the next one. It now counts from the last row of any
  kind, matching postgres, sqlite and the commercial backend.

- **sqlite's default id generator returned random (version 4) UUIDs for
  transaction and savepoint ids, against the SPI's time-ordered contract.**
  It now returns time-based (version 1) ids, and the same generator now
  mints state machine event ids too.

- **`GET .../workflow/{transactionId}/finished` could return either of a
  transaction's two `STATE_MACHINE_FINISH` events on postgres/sqlite.** A
  second `FINISH` event arises when a joined callback updates an entity
  whose workflow already ran earlier in the same transaction; the endpoint
  returned whichever one the store happened to list first. It now returns
  the one that sorts first in the audit order (normally the last one
  recorded).

- **Workflow import now refuses a `schedule.timeoutMs` below `0` or a
  `schedule.delayMs` below `1`, matching the minimums `TransitionScheduleDto`
  already published.** Neither was enforced: a negative `timeoutMs` was
  accepted outright, and a negative `delayMs` alongside a `function` was
  accepted and silently ignored — the delayMs/function XOR check reads any
  non-positive `delayMs` as "absent", so it saw only the function and
  passed. Both are now rejected at import (`400 VALIDATION_FAILED`), naming
  the workflow, state, transition and field. See `cyoda help workflows`.

- **`cyoda help` accepts a topic's dotted id as a single argument** (e.g.
  `cyoda help auth.tokens`), matching the form every `see_also` list and the
  HTTP help endpoint already use. Previously only the space-separated form
  (`cyoda help auth tokens`) resolved.

### Security

- Bumped `github.com/klauspost/compress` `v1.19.1` → `v1.20.2` (root; the
  postgres plugin from `v1.18.7`) to clear GO-2026-6865, a panic on
  two-block frames that govulncheck reaches from the HTTP stack.

- **Conditional delete (`DELETE /entity/{entityName}/{modelVersion}`) reads
  at most 10 MiB of condition body**, as every other entity write endpoint
  does; a larger body is `400 BAD_REQUEST` and deletes nothing. Before, the
  body was read whole with no limit, so one request could exhaust a node's
  memory.

- Bumped the Go toolchain `go 1.26.7` → `go 1.26.9` (root, all three plugin
  modules and `go.work`) and `golang.org/x/net` `v0.58.0` → `v0.60.0` to clear
  twelve reachable govulncheck advisories published with go1.26.9, in
  `net/http` (HTTP/2 included, five of them also in `x/net`), `crypto/tls`,
  `mime/multipart`, `os` and `html/template`: GO-2026-6599, -6600, -6603,
  -6604, -6605, -6607, -6608, -6610, -6611, -6612, -6613 and -6617.
  The `x/net` bump moves the other `golang.org/x` modules with it; the plugin
  modules carry the same versions as the root.

- Bumped the Go toolchain `go 1.27.3` → `go 1.27.4` (root, all three plugin
  modules and `go.work`) to clear GO-2026-6859, an HTTP/1 server crash in
  `net/http` from a `MaxBytesReader` header race, fixed in go1.27.4.

## [0.8.4] — 2026-09-09

### Breaking

- **`waitForConsistencyAfter` is retired from the seven entity write
  operations.** A successful write response already means the write is
  visible to every subsequent read on every node, so the flag could toggle
  nothing. A request that still carries it — with any value, including a
  malformed one that used to answer `400` — is accepted and the parameter is
  ignored. The contract and what every backend must do to meet it are
  recorded in `docs/cloud-parity/write-visibility-contract.md`.

- **`pageSize` is removed from the gRPC `EntityDeleteAllRequest` event.**
  Selection is streamed, so there was nothing for it to control; it was
  decoded and ignored. The generated Go type in `api/grpc/events` loses the
  field. A client still sending it is tolerated.

- **An array's length is not part of the model.** A model's array branch
  declares its element and nothing else: a homogeneous list of any length is
  held by the array that declared it, at every `changeLevel` and under strict
  validation alike, and the model is byte-identical afterwards. The
  discovery-time "widest array seen" statistic that lived on the in-memory
  tree is gone with everything that read it — the width comparison in the
  write path, the `array width change ... requires ARRAY_LENGTH level`
  refusal it could only produce for a model that had never been stored, and
  the `(T x N)` decoration `SIMPLE_VIEW` rendered from an in-memory tree
  but never from a persisted one, so an export now describes the model
  rather than the route the model took into memory. `ARRAY_LENGTH` keeps its
  place as the floor of the ladder — the level that permits no schema change
  at all — and is documented as that. The array model is now stated as a
  Cloud-facing contract: see `docs/cloud-parity/array-shape-and-change-levels.md`.
  `cyoda-go-spi` drops `FieldDescriptor.MaxWidth`, `ArrayBranch.MaxWidth`
  and `ModelNode.ObserveArrayWidth`.

- **The `POLYMORPHIC_SLOT` error code is retired.** It meant "raising
  `changeLevel` will not help you". Giving a path a kind it does not declare is
  a `STRUCTURAL` change now, so raising the level is exactly what resolves it,
  and the extension path has no rejection left that the code described. Below
  `STRUCTURAL` such a write answers `400 VALIDATION_FAILED` like any other
  change-level violation, with the level named in the message. The help topic
  `errors.POLYMORPHIC_SLOT` goes with it.

- **A model's schema node holds the set of kinds it was observed as.** The
  persisted form gains `"kinds"`; a node with at most one branch still writes
  `"kind"`, so every monomorphic node — nullable or not — serialises
  byte-identically to before and no model needs migrating. Both spellings are
  accepted on read, and a node stored under the old single-label form restores
  every branch its payload carries rather than the one the label happened to
  name. `cyoda-go-spi` carries the node, the codec and the field walk now, and
  its `ModelNode` API changed accordingly: an out-of-tree plugin that decodes a
  schema itself needs the new pin.

- **A search whose model schema cannot be loaded now fails instead of
  answering.** Field-path validation consults the model's schema to decide
  whether a condition's paths exist. When that load failed — the model store
  unreachable, or the stored schema unparseable — validation was skipped and
  the query ran anyway, returning `200` with a result set.

  The result set was not merely unvalidated, it was **wrong**. With no fields
  map the translator stamps an empty declared-type set on every leaf, and that
  does not degrade leaves uniformly: the eight comparison and ordering
  operators (`EQUALS`, `NOT_EQUAL`, the four inequalities, `BETWEEN`,
  `BETWEEN_INCLUSIVE`) collapse to a non-match while the other eighteen — the
  presence tests, the string and pattern operators, and the case-insensitive
  family — keep matching. Rows that should have matched were dropped, silently,
  and the short page was indistinguishable from a complete one.

  A schema-load failure is now `500` with a ticket id on `/search/direct` and
  `/search/async`, over HTTP and gRPC alike. An async job whose schema becomes
  unreadable between submit and execution — a load separate from the one submit
  performed — ends `FAILED` rather than recording the same short page as
  `SUCCESSFUL`.

  Conditional `DELETE /entity/{name}/{version}` and grouped stats already
  failed closed on this and are unchanged.

  A **lifecycle-only** condition is unaffected and still succeeds: a meta leaf
  takes its type from the static meta vocabulary, not from the model schema, so
  the schema is not a dependency of that request.

- **A condition naming a data path on a model that declares no fields is now
  rejected**, on `/search/direct`, `/search/async`, conditional
  `DELETE /entity/{name}/{version}` and grouped stats. Such a model was previously treated as
  "nothing to validate against", so any path at all was accepted and the query
  answered — and on the delete path that decided which rows were removed. It is
  instead a model in which the named path does not exist, and the request is
  `400 INVALID_FIELD_PATH`, the same answer any other unknown path already
  received.

  This state is **not reachable through the public API**: model import always
  stores a marshalled schema, and a schema declaring no fields still yields a
  non-empty fields map, which already rejected unknown paths. The change closes
  it against an out-of-band or legacy row rather than against a request anyone
  can send today, which is why no E2E test accompanies it.

- **Grouped stats now validates its paths against the model.** It previously
  performed no schema-membership check of any kind — not on the condition, the
  `groupBy` paths, or the aggregate fields — while `/search/direct` and
  conditional delete both rejected an undeclared path with
  `400 INVALID_FIELD_PATH`.

  What made this worse than a missing check is that the answer looked real. A
  condition leaf on an undeclared field annihilates to a non-match and returns
  no buckets; an undeclared `groupBy` path buckets every entity together under
  `"value": null`; and an undeclared `SUM` reports `"total": null` alongside a
  correct `count`. All three returned `200`.

  Its condition type check was schema-blind for the same reason — the service
  passed a nil model, so only the model-independent arm ran. An operand parsing
  into none of a declared field's types is now `400 CONDITION_TYPE_MISMATCH`,
  matching `/search/direct`.

  All three surfaces get the same bounded single schema refresh search and
  delete already had, so a field a peer node has just added to the model is not
  falsely rejected on a node whose cached descriptor predates the schema-change
  event.

  A path's shape is held to the model on the endpoints that validate:
  `$.items[*].sku` asserts `items` is an array and `$.items.sku` asserts it is
  an object, and the spelling that contradicts the model is rejected rather
  than reinterpreted.

- **An invalid `LIKE` or `MATCHES_PATTERN` operand is now rejected at the
  request boundary instead of being accepted.** The boundary used to compile
  the operand on its own, while every evaluator compiles the *anchored* form,
  `\A(?:operand)\z` — two derivations of one rule, in two repositories. They
  disagreed, and the request went through anyway:

  - **`MATCHES_PATTERN` was accepted and then failed.** An unterminated `\Q`
    quotes whatever follows it, so `\Q` compiles standalone but swallows the
    anchor wrapper's own `)\z`. The caller got a `200` and a job id, and the
    job went `FAILED` — an error surface they had been told at the boundary
    they would not hit.
  - **`LIKE` was not validated at all.** A trailing unpaired escape (`abc\`)
    reached the evaluator, where an operand that cannot be expanded becomes a
    leaf that never matches: a `200` and an empty page. It was also a
    cross-backend divergence — the in-tree evaluators returned empty where the
    commercial async evaluator failed every shard of the job.

  Both surfaces now call the kernel's own derivation, so the boundary accepts
  exactly what the evaluator accepts. Those two classes are the whole of the
  change: **a request carrying one of them returned `200` before and returns
  `400` now**. Nothing that was rejected before is accepted now, and a
  well-formed pattern is unaffected. An async submit rejects synchronously — no
  job is created.

  Affected surfaces and codes: `400 INVALID_CONDITION` on `/search/direct`,
  `/search/async`, conditional `DELETE /entity/{name}/{version}` and the
  grouped-stats `condition`; `400 VALIDATION_FAILED` on workflow import, where a
  workflow or transition `criterion` carrying such an operand is now rejected
  rather than misbehaving on every later evaluation of the transition. HTTP and
  gRPC alike.

  Workflows already stored are not re-validated: a criterion imported before
  this release keeps evaluating as a leaf that never matches until it is
  re-imported. That matches how the other import-time structural rules behave.

- **`LIKE` is now matched as a glob, not translated into a regular expression.
  Two caller-visible behaviours change.** `LIKE` used to be rewritten into a
  regex and handed to the regex engine; it is now matched directly by a glob
  matcher in the shared kernel. The change is that the regex engine no longer
  sees the operand at all, so nothing can leak through to it:

  1. **`%` and `_` now match a newline.** They were rewritten to `.*?` and `.`,
     which do not match `\n` without the dot-all flag. A stored value containing
     a newline silently failed to match a pattern that should have matched it;
     it now matches.
  2. **A backslash escape is now literal, where the regex engine used to
     interpret it.** The rewriter passed `\` through untouched, so a regex
     escape survived into the compiled pattern: **`LIKE "\d"` matched any
     digit** — `"7"` matched it — and `\w`, `\s`, `\b`, `\n`, `\t` behaved as
     their regex selves too. `\` now escapes the character after it to its
     literal form, whatever that character is, so `\d` matches the single
     character `d`. Any operand carrying a backslash before an ordinary
     character changes meaning. Escaping `%`, `_` and `\` is unaffected: `\%`
     was a literal `%` before and still is.

  A pattern ending in an **unpaired `\`** is now a named error condition rather
  than an accident. It used to produce a regex that failed to compile, and a
  leaf whose pattern will not compile never matches, so the search succeeded
  with an empty result. It is now invalid, and the request is rejected at the
  boundary — see the entry above. Below the boundary the evaluator still treats
  it as a leaf that never matches, but no caller reaches that. Spell a literal
  trailing backslash `\\`.

  Literal text is compared bytewise, so an operand carrying invalid UTF-8 now
  matches the byte-identical stored value instead of being transcoded to U+FFFD;
  and `_` advances by one UTF-8 rune rather than one byte.

  Affected surfaces: every one that takes a condition — `/search/direct`,
  `/search/async`, conditional `DELETE /entity/{name}/{version}`, the
  grouped-stats `condition`, and a workflow or transition `criterion`. HTTP and
  gRPC alike. An invalid pattern is now rejected at the API boundary — see the
  entry above.

- **A path whose last hop is an array wildcard now addresses the array's
  ELEMENTS. It used to resolve to the array's length.**
  `$.tags[*]` means "some element of `tags`". It was resolved to the *count* of
  `tags`, so a comparison on it compared the operand against a number:
  `{"jsonPath":"$.tags[*]","operatorType":"EQUALS","value":"red"}` compared
  `"red"` against `2` and never matched.

  **This changes results for any caller using such a path.** A search that
  returned an empty page now returns the matching entities. A workflow criterion
  that silently never fired now fires — so entities that sat in the state before
  a guarded transition will start advancing through it on their next save. In the
  other direction, a comparison that happened to hold against the *length*
  (`$.tags[*] GREATER_THAN 1` on a three-element array; `NOT_NULL` on an **empty**
  array, whose length `0` is a present number) no longer matches. Presence tests
  are existential and therefore vacuously false on an empty array: neither
  `NOT_NULL` nor `IS_NULL` matches `{"tags": []}` on `$.tags[*]`.

  Affected surfaces: every one that takes a condition — `/search/direct`,
  `/search/async`, conditional `DELETE /entity/{name}/{version}`, the
  grouped-stats `condition`, and a workflow or transition `criterion`. HTTP and
  gRPC alike.

  Multiple array hops were broken by the same arithmetic and are fixed with it,
  including paths with **no** trailing wildcard: `$.matrix[*][*]`,
  `$.a[*].b[*]` and `$.orders[*].lines[*].sku` all compared against a nested
  array rather than the values they address, and never matched.

  Newly rejected: a trailing wildcard on an array of **pure objects**
  (`$.items[*]` where every element is `{"sku": …}`) with a scalar operand is
  **400 `INVALID_FIELD_PATH`** — the element has substructure and no scalar form,
  so the comparison could only ever be false. Navigate to the leaf sub-path
  (`$.items[*].sku`). An array of scalars, and an array whose elements were also
  observed as bare scalars, stay valid; so do `IS_NULL` / `NOT_NULL` on any of
  them, which carry no scalar operand.

  ```diff
  - {"type":"simple","jsonPath":"$.items[*]",     "operatorType":"EQUALS","value":"A1"}
  + {"type":"simple","jsonPath":"$.items[*].sku", "operatorType":"EQUALS","value":"A1"}
  ```

  Remedy for a caller who was relying on the length: there is no path spelling for
  it. Address the elements, or filter on a field that carries the count.
  See `docs/cloud-parity/path-grammar.md`.

- **A field path must now be written as JSON Path — the `$.` leader is required,
  and the whole path is validated.**
  A bare `amount` is not a path and is rejected; it is no longer read as `$.amount`.
  So are bracket-quoted property access (`$['x']`, `$.['x']`, `$.a["b"]`), an empty
  or trailing segment (`$..a`, `$.a.`), and any character outside
  `1*( ALPHA / DIGIT / "_" / "-" )`. The grammar is now:

  ```
  jsonPath  = "$." segment ( "." segment )*
  segment   = name subscript*
  name      = 1*( ALPHA / DIGIT / "_" / "-" )   ; ASCII only
  subscript = "[" ( "*" / 1*DIGIT ) "]"          ; the digit run must fit an int32
  ```

  The digit-run bound is `int32`, not Go's `int` (`int64` on every supported
  platform): `int32` is the intersection every in-tree backend can address —
  PostgreSQL renders a positional index as a `jsonb` operand, and an index
  above `int32` fails to parse there (`jsonb ->> bigint` does not exist) rather
  than answering a result, which without a backend-specific error classifier
  surfaced as an unclassified `500` instead of a `400`. `$.tags[2147483647]`
  (`int32` max) stays accepted; `$.tags[2147483648]` is rejected the same as
  any other malformed subscript.

  ```diff
  - {"type":"simple","jsonPath":"amount",      "operatorType":"GREATER_THAN","value":50}
  + {"type":"simple","jsonPath":"$.amount",    "operatorType":"GREATER_THAN","value":50}
  -   "groupBy": ["variantId"]
  +   "groupBy": ["$.variantId"]
  ```

  Affected surfaces and codes: a condition `jsonPath` → **400 `INVALID_FIELD_PATH`**
  on `/search/direct`, `/search/async`, conditional `DELETE /entity/{name}/{version}`
  and the grouped-stats `condition`; a grouped-stats `groupBy` entry → **400
  `INVALID_GROUP_BY_PATH`**; an aggregation `field` → **400
  `INVALID_AGGREGATION_FIELD`**. HTTP and gRPC both reject (gRPC as an envelope
  error, not an empty stream).

  Before, a bare condition path returned **200 with correct-looking results**: the
  pushdown translator refused it, but every call site treats a translate failure as
  "fall back to in-memory evaluation", and that evaluator resolves a bare path
  happily — so the query silently ran as a full scan. Bracket-quoted access was
  worse: nothing in the stack resolves it, so it answered an empty page for a field
  that exists. A bare `groupBy` entry was rewritten to `$.`-form, and the response
  echoed a group-key path the client never sent; anything else malformed
  (`$.first name`, `$..name`, `$.café`, `.leading`, `trailing.`, a bare `$`)
  reached the storage layer, and what happened there depended on how the query
  ran — the pushdown path failed **500**, while any request the backend declined
  to push down (a residual filter, a point-in-time query, sqlite declining
  `stdev`) fell through to the in-process tally, where the lookup missed and
  every entity landed in one `null` bucket: a plausible-looking, wrong **200**.

  **Malformed array subscripts are newly rejected, and this is the class most
  likely to bite.** The path used to be scanned only as far as the first `[`;
  everything after it went unread, so `$.a[-1]`, `$.a[0:2]`, `$.a[0,1]`,
  `$.a[?(@.x)]`, `$.a[]`, `$.[0]`, `$.a[ 0]`, an unclosed or unmatched bracket
  (`$.a[`, `$.a[0`, `$.a]`) and even trailing junk after a valid subscript
  (`$.a[0]b`, `$.a[0];DROP`, `$.a[*]..b`) all classified as "not pushdownable"
  and fell back to the in-memory evaluator — which resolves none of them. The
  answer was **200 with an empty page** for a field that exists, or on the two
  surfaces with no schema backstop behind them, worse: a grouped-stats
  `condition` (validated against a nil model) returned **200 with wrong
  buckets**, and a workflow criterion imported cleanly and then **silently never
  fired**. All are now rejected at the boundary, each with its own surface's
  code — `INVALID_FIELD_PATH` on a condition, `INVALID_GROUP_BY_PATH` /
  `INVALID_AGGREGATION_FIELD` on grouped stats, and `VALIDATION_FAILED` at
  workflow import (see the next entry).

  Still accepted: condition paths with a **well-formed** subscript — the wildcard
  `[*]` or a non-negative index (`$.tags[*].name`, `$.arr[0]`, `$.matrix[*][*]`,
  `$.orders[*].lines[*].sku`) — valid JSON Path. A positional index now pushes
  down like any other field; a wildcard leaf still evaluates in memory, because
  no backend has a wildcard accessor. Grouped-stats `groupBy`/`field` still
  reject every subscript, well-formed or not, because a group key must be a
  single scalar.
  The reserved `groupBy` token `state` is a token, not a path, and needs no leader;
  it is groupBy-only, so `state` as an aggregation `field` is now rejected.
  Workflow criteria obey the same grammar, enforced at workflow import — see the
  next entry.

  Fix for callers: prefix the path with `$.`, and replace bracket access with dotted
  access. Replace a malformed subscript with `[*]` or a non-negative index — there
  is no rewrite for a slice, union, filter expression or negative index, because no
  evaluator ever resolved them, so a query using one was already returning an empty
  page. On grouped-stats `groupBy`/`field`, address an array position as a numeric
  segment instead (`$.items.0`). See
  `docs/cloud-parity/path-grammar.md`, or `cyoda help crud`.

- **A workflow or transition `criterion` `jsonPath` must now be JSON Path too, and
  is rejected at workflow import.**
  A criterion uses the same model syntax as a search condition, but it evaluates
  through the in-process predicate evaluator and never through the pushdown
  translator — so nothing rejected a bare path, and a criterion on `amount`
  imported cleanly and fired transitions. One syntax, two spellings of what a
  path is.

  ```diff
    "criterion": {
  -   "type": "simple", "jsonPath": "amount",   "operatorType": "GREATER_THAN", "value": 50
  +   "type": "simple", "jsonPath": "$.amount", "operatorType": "GREATER_THAN", "value": 50
    }
  ```

  Before: `POST /api/model/{entityName}/{modelVersion}/workflow/import` accepted it
  with **200** and the transition fired. After: **400 `VALIDATION_FAILED`**, with the
  offending workflow / state / transition named in `detail` — the same code and shape
  every other import-time criterion rejection uses. Checked on `simple` and `array`
  clauses at any nesting depth; a `lifecycle` clause names a meta field rather than a
  path and a `function` clause carries none, so both stay exempt. Array subscripts
  (`$.tags[*].name`, `$.arr[0]`) stay valid — criteria are evaluated in memory, which
  resolves them.

  Validation runs on the incoming request only, so an already-stored workflow keeps
  evaluating; it fails on its next re-import, which is where the fix gets made.

  Fix for callers: prefix the path with `$.`. See
  `docs/cloud-parity/path-grammar.md`.

- **`CYODA_TX_TTL`, `CYODA_TX_REAP_INTERVAL` and `CYODA_TX_OUTCOME_TTL` are removed.**
  They configured a transaction reaper that never ran — nothing ever registered a
  transaction with it — so the TTL they advertised was never enforced. The reaper and
  its package are deleted; setting the variables now has no effect. A transaction's
  lifetime is bounded instead by a deferred rollback on every exit path, plus the
  PostgreSQL ceilings below.

- **PostgreSQL connections now carry `statement_timeout` and
  `idle_in_transaction_session_timeout`, both defaulting to `5m`.** A statement that
  runs longer, or a connection that sits idle inside an open transaction longer, is
  aborted by the server. Set `CYODA_POSTGRES_STATEMENT_TIMEOUT=0` or
  `CYODA_POSTGRES_IDLE_IN_TX_TIMEOUT=0` to disable either. A workflow processor whose
  `responseTimeoutMs` exceeds the idle ceiling has its transaction aborted; the default
  `responseTimeoutMs` of 30s sits well under it. The idle ceiling applies per gap, not
  per transaction, so a long cascade that writes between callouts is unaffected.

- **Acquiring a pooled connection now waits at most
  `CYODA_POSTGRES_ACQUIRE_TIMEOUT` (default `10s`)** and then fails with **503
  `STORAGE_UNAVAILABLE`**, retryable, instead of queueing behind a saturated pool.
  Two classes are covered. Opening a transaction: entity writes, and the schema
  extension an auto-evolving model performs — which previously reported the same
  saturated pool as a `500` with a ticket. And needing a *second* connection
  while the caller's transaction already holds one: a point-in-time read or an
  async-search submit issued inside a transaction, both of which deliberately
  run off the transaction. The timeout does not bound a plain non-transactional
  read, which waits on the pool without a deadline. (The async-search
  scan is classified the same way now, but its job record already reported a
  fixed message and is unchanged.)

- **The SQLite backend now opens a dedicated read connection pool, raising its
  memory ceiling.** Reads (paged lists, change history, by-transaction lookups,
  non-transactional iteration, async-search result pages) move off the single
  writer connection onto a second pool, so a long undrained scan can no longer
  starve concurrent writes or queue an interactive read behind itself.
  `CYODA_SQLITE_CACHE_SIZE` (default `64000` KiB) is a **per-connection** page
  cache, so the resident ceiling is now `(readers + 1) × CYODA_SQLITE_CACHE_SIZE`
  rather than one cache: on an 8-CPU host with the defaults, ≈ 562 MiB where it
  was ≈ 62.5 MiB.
  The new `CYODA_SQLITE_READER_POOL_SIZE` sizes the pool (default `GOMAXPROCS`
  clamped to `4`..`8`; minimum 1, and a value below it falls back to the
  default). `GOMAXPROCS` follows the CPU quota and is
  blind to the memory limit, so a container generous on cores and tight on
  memory must lower this — not `CYODA_SQLITE_CACHE_SIZE`, which shrinks the
  writer's cache along with the readers'. `cyoda help config database`.

- **With `CYODA_POSTGRES_AUTO_MIGRATE=true`, migrations now run before the
  schema-compatibility check.** A node booting alongside a peer's in-flight migration
  waits for it rather than exiting with a dirty-schema error. A schema genuinely left
  dirty by a failed migration still refuses to start, with the same actionable message,
  and a database newer than the binary is still refused.

- **A workflow criterion carrying an operator nobody can evaluate now fails the
  save.** Workflow import validates a `MATCHES_PATTERN` regex but not an
  operator name, so `AND[state == "SHIPPED", $.amount FROBNICATE 1]` stored
  cleanly. The evaluator used to walk the condition lazily and short-circuit
  past the bad operator for any entity outside `SHIPPED`, so the save
  returned 2xx and the transition silently never fired. The whole condition
  is now inspected up front, so the same import now fails with **400
  `WORKFLOW_FAILED`** and the transaction rolls back. A criterion nobody can
  evaluate must not be read as "condition not met" — fix the operator name
  before importing.

- **A search or criterion group condition must use exactly `AND`, `OR`, or
  `NOT`.** `GroupCondition.Operator` was never checked at validation, so
  anything else cleared it and the two execution paths disagreed on what to
  do with it: the pushdown translator mapped any non-`OR` value (matched
  case-insensitively) to `AND` and answered **200** with the wrong rows,
  while the in-memory fallback raised a structural error that surfaced as a
  **500** on client-supplied input. Both now reject anything outside that
  set at the shared validation boundary with **400**. This is
  case-sensitive — lowercase `"or"` is rejected too, matching the parser and
  the evaluator, neither of which ever accepted it. (`NOT` itself is added
  later in this same `[Unreleased]` milestone — see below — and is subject
  to the identical case-sensitive check.)

- **Model field names must be addressable by a search `jsonPath`.** A field name
  is now accepted only if it is a valid `jsonPath` segment: one or more ASCII
  letters, digits, `_` or `-`. Anything else — spaces, dots, quotes, brackets,
  `$`, `@`, `:`, the evaluator's own metacharacters (`*`, `?`, `#`, `|`, `!`,
  `\`), or any non-ASCII character — and the empty name are rejected
  with **400 `VALIDATION_FAILED`**, naming the offending key and the object that
  declares it. The rule is enforced on both paths that establish a model's field
  set: the sample-data model import, and the ChangeLevel-driven schema extension
  performed by an entity write (single, collection, transition, and
  processor-returned data), over HTTP and gRPC alike.

  Previously the model layer recorded any JSON key while the query layer could
  address only this charset, so a document could establish a field that nothing
  could ever search. Ingestion that previously succeeded will now fail.

  Strict validation (no `changeLevel`, and `PATCH`) never establishes a field,
  so an unspellable key there answers the ordinary unknown-field
  `ErrKindUnknownElement` — the same stale-schema signal any other undeclared
  field gets — not the grammar-violation `400`, which stays with the two doors
  above. And the two doors that DO establish a field set now name the same
  root location in their diagnostic (`at "$"`) regardless of which one
  rejected the key.

  No migration is provided: rename the key in the source data and re-establish
  the model. See `docs/cloud-parity/model-field-name-grammar.md`.

- **A storage backend rejecting a malformed field path now answers 400, not a
  500 with a support ticket.** Each plugin keeps its own path check as a
  backstop behind the API boundary; when one fired, the engine had no
  classification for it, so malformed input surfaced as an internal error with a
  ticket UUID — inviting an operator to investigate a server fault that was
  really just bad input. The `spi.ErrInvalidFilterPath` sentinel is now mapped to
  **400 `INVALID_FIELD_PATH`** (with a server-side WARN, since reaching the
  backstop means the boundary grammar and a plugin's check disagree). The
  mapping is applied on both store branches — the bounded `Search` call and the
  unbounded `Iterate` drain, the latter of which had no classification at all —
  so the same input no longer answers 400 or 500 depending on whether the
  request carried a positive `limit`.

- **On PostgreSQL, a `pointInTime` read issued inside a joined transaction is
  now committed-only.** It ran on the caller's own transaction connection, so a
  snapshot read answered with that transaction's *uncommitted* writes: an entity
  the transaction had just created was returned by a read taken "as at" an
  instant before it existed, and one it had updated came back at the uncommitted
  payload. It now ignores the ambient transaction and answers from committed
  state. **Memory and sqlite already behaved this way** — they buffer
  in-transaction writes off the store, so a point-in-time query never saw them —
  so this closes a backend divergence rather than changing a cross-backend
  contract. Only PostgreSQL deployments see a difference, and PostgreSQL is the
  production backend, so treat it as breaking.

  Five read families change — the single-entity read (`GET
  /api/entity/{entityId}?pointInTime=` and `.../transitions?pointInTime=`), the
  model-scoped list (`GET /api/entity/{entityName}/{modelVersion}?pointInTime=`),
  direct search and conditional `DELETE /api/entity/{entityName}/{modelVersion}`
  with `pointInTime`, the streamed scan behind grouped stats
  (`POST /api/entity/stats/{entityName}/{modelVersion}/query` with
  `pointInTime`), and the gRPC mirrors of all of them.

  This is reachable over the wire, not just through the SPI: the `X-Tx-Token`
  join middleware wraps the whole API mux (`internal/httpmw/txjoin_mw.go`), so
  a compute-node callback running inside a transition's transaction takes
  exactly this path and now gets `404 ENTITY_NOT_FOUND` where it previously got
  the entity.

  Fix for callers: omit `pointInTime`. A current-state read inside a transaction
  is read-your-own-writes correct, and is the read a caller wanting its own
  writes back should be using. See `docs/cloud-parity/tx-aware-search.md`.

- **A value whose kind the field does not declare is now rejected.** A field
  declared `STRING` accepted an array or an object on write and stored it,
  while correctly refusing a number or a boolean in the same field. Validation
  asked what `DataType` a value has before asking whether its JSON kind was
  admissible at all, and the classifier answers `STRING` for anything it does
  not recognise — so a container matched a `STRING` declaration. The reverse
  direction was always enforced (`expected array, got string`), so the hole was
  one-directional.

  A leaf declaration now checks kind first, and answers `400 VALIDATION_FAILED`
  with `expected scalar, got array` — the mirror of the check a container
  declaration already made. `null` is unchanged: it follows the declaration —
  always admissible on a scalar field, and on a container field where the model
  observed one — and is not a kind of its own.

  A genuinely polymorphic field — one observed in more than one kind while the
  model is `UNLOCKED` — declares each kind and admits all of them. Validation
  now selects the branch by the value's own kind rather than by the node's
  dominant one, which is what makes the array branch of an object-and-array
  union admissible; and the persisted schema carries every branch back, where it
  used to restore only the children of such a node and silently narrow the model
  on the first read back.

  This closes the only door through which an array reached a field whose
  declared type says it cannot hold one, and with it a class of stored value no
  predicate on that field could address consistently.

  Kind mismatches also name the offending kind in the wire vocabulary now, and
  name every kind the field does declare (`expected object or array, got
  string`), rather than leaking a Go type name (`got map[string]interface {}`).

  With a `changeLevel` set, every declared kind is writable and a new kind is
  added at `STRUCTURAL` — see the entries below, which land in this same
  release.

- **A payload that fails against the model now answers `400 VALIDATION_FAILED`,
  not `400 BAD_REQUEST`.** The error dictionary already drew the line here:
  `VALIDATION_FAILED` is "the payload parses but violates the registered model
  schema", and `BAD_REQUEST` is "the server cannot parse the request". The
  entity handler did not follow it — its catch-all answered `BAD_REQUEST` for
  every generic validation failure, so both codes' documented meanings were
  wrong and an SDK could not branch on them.

  The catch-all now answers `VALIDATION_FAILED`, on every entity ingress. It
  covers an undeclared field, a value whose kind the field does not declare, a
  change the `changeLevel` does not permit, and an unaddressable field name.
  `INCOMPATIBLE_TYPE` (a leaf's DataType) is unchanged, and so is every
  `BAD_REQUEST` raised before validation — an unparseable body, a parameter out
  of range, unstorable bytes. A payload that proposes a kind change now answers
  `VALIDATION_FAILED` too; see the `POLYMORPHIC_SLOT` entry under Breaking.
  The status stays `400` throughout, so only a client that branches on the code
  is affected. See `docs/cloud-parity/validation-failure-code.md`.

- **A JSON array posted to the sample-data import registers a different model,
  and some previously-accepted bodies are now refused.** See the entry under
  Fixed: an array body used to register a model describing an array at the root,
  and a scalar body used to register a model rooted at a scalar — both `200`,
  both unusable. The array body now derives the merge of its documents; a body
  that is neither a document nor a collection of documents is `400
  VALIDATION_FAILED`.

- **`SIMPLE_VIEW` and `JSON_SCHEMA` emit different keys for two shapes.** Also
  detailed under Fixed. An array of arrays moves from `.m[*]` to `.m[*][*]`; a
  field declaring more than one kind gains a second entry for its other branch;
  an array whose elements were never observed is named `.a[*]: NULL` instead of
  being omitted; and `JSON_SCHEMA` unions render as `anyOf` rather than `oneOf`
  (`oneOf` requires exactly one branch to match, so it rejected values the model
  admits whenever two branches rendered the same JSON Schema shape). Consumers
  that parse the exported model see the new keys.

- **One path grammar and one resolver now govern every surface that carries a
  `jsonPath`** — search conditions, workflow criteria, `groupBy`, aggregation
  fields and sort keys. See `docs/cloud-parity/path-grammar.md` and
  `docs/cloud-parity/operator-semantics.md`. Caller-visible consequences:

  - **An `array` clause's `jsonPath` must now carry a trailing `[*]`.** A bare
    path (`{"type":"array","jsonPath":"$.tags","values":["A"]}`) addresses the
    array itself, not its elements, and cannot carry a positional test. It is
    `400 INVALID_FIELD_PATH` on the search surface and `400 VALIDATION_FAILED`
    at workflow import — both doors now enforce the same rule; before this
    fix the criterion door accepted a clause the search door already refused.

  - **An `array` clause's `values` are now type- and shape-checked**, the same
    checks a `simple` clause already had. An object entry (`{"a":1}`) is now
    `400 INVALID_CONDITION` instead of reaching the evaluator and being
    compared as the literal text `map[a:1]`.

  - **An unknown `operatorType` now answers `400 INVALID_CONDITION` on every
    surface that carries a condition, not just some of them.** It previously
    answered `400 INVALID_CONDITION` on grouped stats but fell through to the
    coarser `400 BAD_REQUEST` on `/search/direct`, `/search/async` and
    conditional `DELETE /entity/{name}/{version}` — one error class, two codes
    depending only on which endpoint served the request. The status stays
    `400` throughout; only the code changes.

  - **A workflow or transition criterion carrying an unknown `operatorType`
    now fails import**, `400 VALIDATION_FAILED`, naming the offending
    operator, workflow and transition. It previously imported cleanly — the
    operator table was never consulted at this door — and the transition it
    guarded then silently never fired on every later evaluation, with no
    result page to look wrong.

  - **A string or pattern operator (`CONTAINS`, `MATCHES_PATTERN`, the
    case-insensitive family, …) on `creationDate` or `lastUpdateTime` is now
    `400 INVALID_CONDITION`.** It previously answered `200`, and which rows
    came back depended on which evaluator served the request: a pushdown
    route bridges the field to its RFC3339 text and matches lexically, while
    the in-memory evaluator and every workflow criterion refused the operator
    and never matched. The same condition and the same data answered two ways
    depending only on the query plan; rejecting it at the shared boundary
    makes both answers unreachable rather than picking one.

  - **A bare path no longer matches an array's elements, and a `[*]` path no
    longer matches a scalar value.** The in-memory evaluator (the memory
    backend, the SQL backends' residual re-check, and every workflow
    criterion) used to route on the *stored value's* shape: a bare path over
    an array matched existentially across its elements, and reaching a scalar
    behind a `[*]` hop fell through to comparing the scalar directly. What a
    path addresses is now decided by the path's syntax alone, matching the
    pushdown kernel — see section 3's union rule. A field that is
    consistently one shape across every entity is unaffected; a polymorphic
    field observed as both a scalar and an array may see fewer matches on a
    bare or wildcard path than before, and more on the path that was already
    the well-formed spelling for that entity's branch.

  - **A subscripted path (`tags[0]`, `tags[*]`) is rejected on `groupBy`, an
    aggregation field and a sort key**, `400`, on every backend. These three
    surfaces name one scalar value per entity; a subscript names an array
    position or a set, neither of which is a grouping dimension, an
    aggregation field or a sort key. `path-grammar.md` section 7 states the
    rule; the three surfaces share one scanner with the filter-path grammar
    minus the subscript production, so they cannot drift from it again.

- **`NOT` is a real group operator, and two answers it exposed are now
  correct instead of silently wrong.** `NOT` has been declared in
  `GroupConditionDto.operator`'s OpenAPI enum since the initial import, while
  the server answered `400` for it; it is now implemented end to end — search,
  grouped stats, conditional delete, and workflow/transition criteria. It
  takes exactly one child condition (`NOT(A AND B)` is written by nesting, not
  as a two-entry list under `NOT`); zero entries or two-or-more is rejected
  `400 INVALID_CONDITION` (`400 VALIDATION_FAILED` at workflow import). Over a
  wildcard-addressed list `NOT` is a universal quantifier, where the leaf it
  wraps is existential: `NOT($.tags[*] EQUALS "red")` matches when no element
  equals `"red"`, a different question from `$.tags[*] NOT_EQUAL "red"` (some
  element differs) — and `NOT` over an empty list, an explicit `null`, or an
  absent field matches, because the wrapped leaf is false. `NOT` is
  residual-only: no backend pushes it into its own query language, so a
  condition containing one is not bounded by a pushed SQL `LIMIT`. See
  [`docs/cloud-parity/negation.md`](./docs/cloud-parity/negation.md).

  - **Workflow schema version bumps 1.3 → 1.4** (`WorkflowConfigurationDto.version`).
    `NOT` on a criterion's `group` clause widens the accepted-input set, and
    the bump rules name "a new condition operator" as the canonical additive
    MINOR example. Dual-shape: 1.1, 1.2 and 1.3 stay accepted alongside 1.4
    (`SupportedSchemaRanges` widens to `{1, 1, 4}`; nothing is retired).
    `GET /help/workflows/schema-version/versions` now reports `"current":
    "1.4"` — an integrator whose CI pins `test "$current" = "1.3"` (or any
    fixed prior value) must update the pin. See
    `docs/workflow-schema-versioning.md` for the full rationale, including
    why a separate, unrelated criterion-`jsonPath`-grammar tightening in this
    same release is *not* part of this bump.

  - **An unsatisfiable comparison now follows operator polarity.** When an
    operand cannot be satisfied by a stored value's own declared type
    family, `EQUALS` and the other positive comparison operators still
    answer non-match, but `NOT_EQUAL` — the group's one negative operator —
    now answers **match** instead of always answering non-match. `$.n
    NOT_EQUAL 12.5` on a field declared `INTEGER` used to return no rows; it
    now returns every entity holding a number at `n`, because no integer
    equals `12.5` — the same answer PostgreSQL gives for `5::int <> 12.5`.
    Decided per stored-value type family, so a polymorphic field declared
    `[INTEGER, String]` gets the fix too, not only a field declared a single
    type. Null and absent values are unaffected: they still never match any
    binary operator, including negatives. See
    [`docs/cloud-parity/operator-semantics.md`](./docs/cloud-parity/operator-semantics.md).

    **This also widens conditional delete, not only search.** `DELETE
    /entity/{name}/{version}` evaluates its condition through the same
    kernel, so a stored or scheduled delete using a negative operator against
    a typed field — e.g. `$.n NOT_EQUAL 12.5` on an `INTEGER` field — now
    removes strictly more rows after upgrade than it did before: every entity
    holding a number at `n`, not zero. Audit any automation that issues a
    conditional delete with a negative operator before upgrading. The
    widening does not extend to entities missing the field or holding an
    explicit `null` there — those still fail closed for every binary
    operator, negatives included — so exposure is limited to entities that
    actually hold an unsatisfying value of a declared type.

  - **A workflow criterion naming a field the model does not declare now
    aborts and rolls back the save that evaluates it**, `400
    WORKFLOW_FAILED` — no entity write, no state transition, no partial
    effect. It previously evaluated to "not satisfied" and the save
    succeeded, so a misspelled field name in a criterion meant the
    transition silently never fired. Import is unchanged: a criterion's path
    grammar, operator names, and pattern operands are still checked once at
    import, not model membership, because a model may legitimately be
    declared after the workflow that references it — a field that no entity
    has ever written must be declared explicitly through
    `POST /model/import/...`. Applies to all 26 operators, not only the ones
    that need a declared type. See
    [`docs/cloud-parity/unevaluable-criterion-fails-save.md`](./docs/cloud-parity/unevaluable-criterion-fails-save.md).

  - **A malformed `LIKE` operand now fails a self-executing backend's
    `Search` rather than answering an empty page.** The conformance
    requirement inverted from "reject with `400` at the request boundary,
    tolerate silently underneath" to requiring both halves: the boundary
    still rejects `400 INVALID_CONDITION`/`400 VALIDATION_FAILED`, and a
    request that somehow reaches evaluation anyway (a criterion stored
    before the boundary check existed) now errors instead of matching
    nothing.

- **`EntityStore.CompareAndSave` rejects an empty `expectedTxID`, and no
  longer creates or resurrects an entity.** The expected transaction ID is
  compared literally against the entity's stored one, and the empty string was
  read as "expect no entity" — a missing or deleted entity reports it. But so
  does an entity written outside a transaction, because every backend persists
  the caller's supplied `_meta.transaction_id` verbatim on that path. Using
  `""` as "create only" therefore overwrote an entity that already existed:
  a fail-open on a guard whose whole job is to fail closed.

  An empty `expectedTxID` is now a caller error on all three in-tree backends,
  rejected before any read or write and in both the transactional and the
  non-transactional branch. It returns a plain error, deliberately **not**
  `spi.ErrConflict`, so a handler cannot mistake a malformed call for a lost
  race and retry something that can never succeed. The rejection takes
  precedence over the rolled-back and already-committed transaction checks.

  Because a missing or deleted entity's current ID is `""` and no non-empty
  expected ID matches it, `CompareAndSave` can no longer create an entity and
  can no longer resurrect a deleted one. After a delete staged in the caller's
  own transaction, no `CompareAndSave` succeeds — **`Save` is how you create,
  and `Save` is what unstages a delete.** The removed capability (atomic
  insert-if-absent with exactly one winner under concurrency) had no caller:
  every engine `CompareAndSave` site passes a transaction ID a prior read
  found.

  PostgreSQL's transaction-scoped advisory lock
  (`pg_advisory_xact_lock(hashtext(...))`) in the non-transactional path went
  with the create case it existed for. It ordered concurrent creators, which
  `SELECT ... FOR UPDATE` cannot, because an absent row has nothing to lock.
  With creates gone the check always locks a row that exists, and the row lock
  plus the path's own `READ COMMITTED` transaction serialise the update case on
  their own — unchanged behaviour, one fewer lock acquisition per
  non-transactional compare-and-save.

  Out-of-tree storage plugins must reject the empty expected ID too; the
  `spitest` conformance suite gains `CompareAndSave/EmptyExpectedIDRejected`
  and reshapes `CompareAndSave/ExpectedIDIsLiteral` to match.

- **Direct search has one path.** The in-memory whole-model fallback is
  deleted: a condition that cannot be translated is rejected with `400`
  (`INVALID_CONDITION`, or `INVALID_FIELD_PATH` for a path-shaped failure)
  instead of scanning the model in process. No client-reachable request
  changes status — the boundary grammar and the translator share one path
  parser and one operator set, so validated input always translates.

  Two shapes the fallback used to absorb are now answered rather than served.
  A nil condition is `400 INVALID_CONDITION`, not "match everything". A
  non-positive `limit` is a caller contract violation rather than a request
  for the complete matched set: both transports resolve a positive limit
  before the service is reached, and streaming every match of a predicate is
  `Iterate`'s job.

  `EntityStore` gains `Search` and `Iterate` as required methods and loses
  `GetAll`/`GetAllAsAt`; the optional `Searcher` and `Iterable` interfaces are
  gone with them. There is no whole-model read anywhere in the engine.

  Conditional `DELETE /entity/{entityName}/{modelVersion}` and grouped
  statistics each kept a fallback of the same shape — a zero-value filter
  passed to the store with the predicate re-applied per yielded entity in the
  engine — and both are deleted too. One malformed condition answered three
  ways before this: a `400` from search, a served result from each of the
  other two. All three refuse it now, and for the same reason: each runs the
  same `ValidateCondition` before the same `ConditionToFilter`, and clearing
  the first implies clearing the second. A backend's own residual is
  untouched — a filter it cannot push into SQL is still evaluated there,
  against the filter it was given.

- **Grouped statistics no longer answer `501 NOT_IMPLEMENTED_BY_BACKEND`; the
  code is retired.** Its only trigger was a backend implementing neither
  `Iterable` nor `GroupedAggregator`, which cannot exist now that `Iterate` is
  required. The endpoint always has an execution path: `GroupedAggregator`
  pushdown when the backend offers it and accepts the shape, otherwise a
  streamed tally. The constant, the help topic
  `errors.NOT_IMPLEMENTED_BY_BACKEND`, the OpenAPI `501` response and the
  documented code list all go with it.

- **A field holds a value when its declared type admits it — a direct,
  per-value test — not when a value's classified label happens to widen into
  what the field declares.** Ingestion used to compute a value's own type
  label (`INTEGER`, `LONG`, a temporal subtype, …) and ask whether that label
  was assignable to a declared type; the answer could disagree with what
  search can find, because search classifies the *stored* value the same way
  and the two classifications did not always land on the same side of the
  line. The write path now walks the document against the stored model one
  value at a time and asks each declared type's own admission test directly,
  and the search kernel's stored-value filter (`evalCompare`, `evalBetween`)
  now defers to that same test — so a value that would not be admitted on
  write is never matched by a comparison at read time either, and a value
  that is held is always findable. See `docs/numeric-classification.md` and
  `docs/cloud-parity/numeric-type-admission.md`.

  - **A `DOUBLE` field now accepts a whole number past 2³¹ without
    widening the model.** `2147483648` (ten digits, exactly representable)
    is held by `DOUBLE` as it stands; only a value needing more than 15
    significant digits — `9007199254740993`, for instance — a scale past
    292, or a magnitude past `DOUBLE`'s own ceiling
    (`9.99999999999999e292`), still forces a type change. The old rule
    judged a value by its classified label (`LONG`, whose 2⁶³ range exceeds
    `DOUBLE`'s 53-bit mantissa) and refused every `LONG`-labelled value on
    that basis alone, which refused `2147483648` along with values that
    genuinely cannot be held. The new rule judges the value's own precision
    and scale, which is the actual boundary the mantissa argument was
    about.

  - **A `STRING` field now accepts a date- or timestamp-shaped string
    without changing the model, and an entity write no longer learns a
    temporal subtype for a text-declared field.** Writing `"2026-03-01"` to
    a field declared `STRING` under strict validation (no `changeLevel`)
    used to fail outright with `400 INCOMPATIBLE_TYPE` — no configuration
    could make it succeed, because strict validation grants no schema
    change at all. With a `changeLevel` set it instead widened the field to
    also declare `LOCAL_DATE`. Both are gone: the value is now held by
    `STRING` as it stands, with no schema change, at every `changeLevel`
    including none. A field additionally declared as a temporal type still
    requires an exact classification match to hold a value under that type
    (a `ZONED_DATE_TIME` field does not hold a bare year, a `LOCAL_DATE_TIME`
    field does not hold a string carrying a UTC offset). Registration is
    unchanged and remains the only way a field acquires a temporal type:
    importing sample data that shows both a plain and a date-shaped string
    still yields a field declared both `STRING` and the temporal type.

  - **`EQUALS 5.0` now finds a stored `5`; `NOT_EQUAL 5.0` no longer wrongly
    matches it.** The comparison operand's trailing zeros were never
    stripped on the search side — `"5.0"` has two significant digits until
    stripped, and precision was measured on the unstripped value, which is
    exactly why `EQUALS 5.0` used to return zero rows. The operand is now
    stripped once, at the point it is parsed, so `EQUALS
    5.000000000000000000` against a `DOUBLE` leaf holding `5` now matches,
    and `NOT_EQUAL -0.0` against a leaf holding `0` no longer wrongly
    matches. This closes the same defect the stored-value filter fix above
    closes, on the operand side rather than the stored side.

  - **Numeric-leaf model folding is order-dependent under concurrent
    extension, and that is accepted.** Today's fold skips a value only when
    its classified *label* is already absorbed by the declared set, which is
    commutative — arrival order never mattered. The new rule skips a value
    only when the declared set already *admits* it, which is not
    commutative: whether a later write needs permission at all can now
    depend on what an earlier concurrent write, or a cross-node gossip
    window, already recorded. Two writers each starting from a leaf declared
    `[INTEGER]` — one applying `2147483648` then `12.5`, the other `12.5`
    then `2147483648` — can converge on different declared sets
    (`[UNBOUND_DECIMAL]` versus a leaf that stayed `[DOUBLE]`), where before
    both orders converged identically. Byte-identical convergence remains
    the contract for structural extension — new fields, new kinds, array
    width, the nullable marker — and is unaffected. For numeric- and
    temporal-leaf widening, the property that replaces byte-identical
    convergence is: **every reachable fold is monotone and admits every
    value that was written.** No write is ever lost and no fold ever
    narrows; what varies with history and concurrency is only how widely a
    *future*, not-yet-written value is admitted without a schema-change
    permission.

  - **An invalid-field-name diagnostic now spells an array hop the same way
    on both doors that establish a model's field set.** Sample-data import
    said `[*]`; entity-write schema extension already said `[]`. Both now
    say `[]`, since both run the same document walk. A conformance fix, not
    a new contract — see `docs/cloud-parity/model-field-name-grammar.md`,
    which already documented `[]` as the intended spelling.

### Added

- **`STORAGE_UNAVAILABLE` — 503, retryable.** Raised when the pool cannot supply a
  connection within the acquire timeout, when an operation finds its transaction
  already aborted by the idle-in-transaction ceiling, or when the database connection
  goes away underneath it. `503` is now declared on every storage-backed operation in
  `api/openapi.yaml` — 52 of them, because any storage-backed operation can meet an
  outage, not only the entity writes. Fifty share one response component; the two
  transitions reads keep their own, since those also answer `503` when a `function`
  selection criterion has no connected compute member.
  `cyoda help errors STORAGE_UNAVAILABLE`.

- **Five PostgreSQL ceilings:** `CYODA_POSTGRES_STATEMENT_TIMEOUT` (`5m`),
  `CYODA_POSTGRES_IDLE_IN_TX_TIMEOUT` (`5m`), `CYODA_POSTGRES_ACQUIRE_TIMEOUT` (`10s`),
  `CYODA_POSTGRES_MIGRATE_LOCK_TIMEOUT` (`5m`) and
  `CYODA_POSTGRES_SEARCH_STATEMENT_TIMEOUT` (`30m`). Each takes a Go duration; `0`
  disables that limit, and a malformed value fails startup rather than silently
  falling back to the default. `cyoda help config database`.

- **Panic recovery on the gRPC server (unary and stream) and on every HTTP route**,
  which previously covered only the `/` catch-all — so a gRPC panic killed the process
  and an HTTP panic on any specific route dropped the connection with no ProblemDetail
  and no ticket. A recovered panic at any of the four sites that run engine or store
  work — the two request doors, the async-search goroutine and the scheduler's dispatch
  goroutine — permanently marks the node unhealthy: `GET /health` reports `503 DOWN`
  and the admin `/readyz` reports `503`, so Kubernetes drops the pod from its Service
  and new client connections stop within ~10-15s. The node's state is unverified, so
  withdrawing it is deliberate. Know the bound, though: peer-forwarded work keeps
  arriving — peers address each other through the gossip registry rather than the
  Service, and scheduler distribution does not read node liveness — established
  connections stay open, and nothing restarts the node, since `/livez` is unchanged
  (a deterministic panic would otherwise become a restart loop). Read the ticket from
  the node's log and replace the pod.

- **`transactionTimeoutMillis` is now honored on entity writes and `newMessage`.**
  All seven entity write operations (`create`, `createCollection`, `updateSingle`,
  `updateSingleWithLoopback`, `updateCollection`, `patchSingle`,
  `patchSingleWithLoopback`) plus `newMessage` accepted this query parameter and
  silently ignored it. Set, it bounds the time the server may spend before the
  first commit; exceeding it rolls back and fails with **408
  `TRANSACTION_TIMEOUT`** — nothing is committed. On a chunked write
  (`transactionWindow`), the bound only covers time-to-first-commit: once a
  chunk has committed, further expiry surfaces through the existing per-chunk
  `200` contract instead of a 408. Rejected with **400** on a request that
  joins an open transaction, where honoring it is unsafe (the joiner does not
  own the transaction). Absent, behavior is unchanged. The gRPC mirror
  (`transactionTimeoutMs` on the equivalent CloudEvent requests) honors the
  same semantics, returning a `CLIENT_ERROR` envelope prefixed
  `TRANSACTION_TIMEOUT: …`. `cyoda help errors TRANSACTION_TIMEOUT`.
  ([#379](https://github.com/cyoda/cyoda-go/issues/379))

- **`transactionSize` is now honored on `deleteEntities` and `deleteMessages`.**
  Set, matching ids/messages are deleted in independent batches of that size
  instead of one transaction or one call. `deleteEntities` re-validates each
  id's version against the batch resolved before batching began, reporting a
  version conflict or a failed batch's ids per-id in `deleteResult.idToError`
  rather than retrying; batches already committed before a later failure stay
  committed. `deleteMessages` reports one `{entityIds, success}` element per
  batch, and a failed batch does not stop later batches. Rejected with **400**
  on a request that joins an open transaction (batching per-transaction commit
  is unsatisfiable for a joiner). Absent, behavior is unchanged. The gRPC
  `EntityDeleteAllRequest.transactionSize` mirror is honored the same way when
  explicitly sent, and its response's `errorsById` is now populated with
  per-id batch failures.
  ([#379](https://github.com/cyoda/cyoda-go/issues/379))

- **`searchEntities` regains `timeoutMillis` and `408 SEARCH_TIMEOUT`,**
  completing the intent recorded when the previous, unenforced version of this
  parameter was removed in v0.8.2. Set, the search is aborted once the
  deadline elapses and the request fails **408 `SEARCH_TIMEOUT`** with no
  partial results returned; rejected with **400** on a request that joins an
  open transaction. Enforced uniformly across memory, sqlite and postgres.
  `cyoda help errors SEARCH_TIMEOUT`.
  ([#379](https://github.com/cyoda/cyoda-go/issues/379))

- **`POST /api/search/async/{entityName}/{modelVersion}` now runs on a
  bounded worker pool instead of one goroutine per submission**, with a
  retryable **503 `SEARCH_QUEUE_FULL`** once both the running workers and
  the submit queue are exhausted. Five new env vars, all validated at
  startup rather than silently clamped:
  `CYODA_SEARCH_ASYNC_WORKERS` (default `8`), `CYODA_SEARCH_ASYNC_QUEUE`
  (default `256`), `CYODA_SEARCH_ASYNC_MAX_PER_TENANT` (default `8`, tracking
  the worker count; `0` disables),
  `CYODA_SEARCH_JOB_HEARTBEAT_INTERVAL` (default `15s`),
  and `CYODA_SEARCH_JOB_STALE_AFTER` (default `5m`, must be at least 4x the
  heartbeat interval). `cyoda help config` (Search internals) and
  `cyoda help errors SEARCH_QUEUE_FULL`.

  **`CYODA_SEARCH_ASYNC_MAX_PER_TENANT` is on by default and lowers the
  accepted-in-flight ceiling — plan for it.** It caps how many jobs *one*
  tenant may have in flight (queued **and** running are counted together) on a
  node, so a single-tenant deployment's ceiling drops from `workers + queue`
  (8 + 256 = 264) to **8**: a 50-submission burst that was previously accepted
  in full now gets 8 accepted and 42 answered `503 SEARCH_QUEUE_FULL`. That is
  the point — the cap is what stops one tenant filling the shared queue and
  locking every other tenant out — but a single-tenant deployment sees only the
  cost. Raise it, or set `0` to restore first-come-first-served across tenants.
  Clients must already handle `503` here; a submitter that did not retry now
  notices.

- **A batched delete that can never finish now fails instead of running
  forever**, with a new retryable **409 `DELETE_NOT_CONVERGED`**.
  `DELETE /api/entity/{entityName}/{modelVersion}` with `transactionSize` set
  and no `pointInTime` re-selects the matching entities before every batch and
  stops when a pass finds nothing left; if entities matching the condition are
  created at least as fast as they are removed, that pass never comes up empty
  and the request previously never returned. It is now capped at a fixed
  number of selection cycles — sized to be unreachable by any converging
  delete — and fails at the cap. This is a caller-visible change: a request in
  that state used to hang, and now gets a 409 it must handle. Batches
  committed before the cap stay deleted, and the response fails rather than
  reporting the partial pass as the complete requested set. The gRPC mirror
  (`EntityDeleteAllRequest` with `transactionSize`) returns the same code in a
  `CLIENT_ERROR` envelope. `cyoda help errors DELETE_NOT_CONVERGED`.

- **Streamed async search results.** Results are saved to storage
  incrementally as the scan runs, instead of being fully materialized in
  memory and saved once at the end. A running job stamps its own liveness
  on `CYODA_SEARCH_JOB_HEARTBEAT_INTERVAL`, starting the moment it is
  submitted (including while still queued, not only while scanning); the
  same poll picks up a cross-node cancel or an externally-recorded terminal
  status.

- **Paged entity-list reads.** `GET /entity/{entityName}/{modelVersion}`
  now pages at the store instead of loading the whole model and slicing in
  Go — no O(model) materialisation for a request that only asked for one
  page. Order is stable and deterministic within a given storage engine;
  the specific order is storage-engine-specific (entity-ID based) — see
  each backend's "Canonical entity-ID order" section in `docs/plugins/`.

- **Purposed history reads.** `GET /entity/{entityId}/changes` and the
  audit-event transaction lookup now use metadata-only, purpose-built
  reads instead of the general-purpose full-history-with-payloads read
  they previously shared — bounded by one entity's own version history,
  never a model-wide scan for what only needs one field's worth of audit
  metadata.

- **HTTP receive-side timeouts, configurable.** `CYODA_HTTP_READ_HEADER_TIMEOUT`
  (`10s`), `CYODA_HTTP_READ_TIMEOUT` (`5m`), `CYODA_HTTP_IDLE_TIMEOUT` (`2m`) on
  both the API and admin servers. A request whose headers or body are not
  received within those bounds is cut off; handler execution is not limited.
  `CYODA_HTTP_READ_HEADER_TIMEOUT` and `CYODA_HTTP_IDLE_TIMEOUT` fall back to
  `CYODA_HTTP_READ_TIMEOUT` when set to `0` (Go's own `net/http.Server`
  behaviour), so those two are off only when `CYODA_HTTP_READ_TIMEOUT` is also
  `0`. `CYODA_HTTP_WRITE_TIMEOUT` exists and ships disabled (`0`): the server
  imposes no time budget on work. A client that takes more than five minutes
  to deliver a request body is now cut off. `cyoda help config`.

- **Postgres pool saturation metrics.** `cyoda_storage_pool_connections{state}`,
  `cyoda_storage_pool_max_connections`, `cyoda_storage_pool_acquires_total`,
  `cyoda_storage_pool_empty_acquires_total`, `cyoda_storage_pool_canceled_acquires_total`,
  `cyoda_storage_pool_acquire_duration_seconds_total`,
  `cyoda_storage_pool_empty_acquire_wait_seconds_total`, all labelled
  `backend="postgres"`, always on at `/metrics`. `cyoda help telemetry`.

- **`CYODA_SEARCH_JOB_MAX_ATTEMPTS`** (default `3`) — caps the executions an
  orphaned async-search job may consume (the initial run plus one per
  executor lost without a graceful release) before the reaper fails it
  instead of reclaiming it again. `1` disables re-execution outright.
  `cyoda help config` (Search internals).

### Changed

- **Async search translates the condition before it persists the job.**
  `SubmitAsync` validated a condition's structure, paths, patterns and types
  but never translated it, so a condition no backend could execute was accepted
  as a job and failed in the background. It is now refused at submission with
  the same `400` the synchronous door gives. A nil condition is refused there
  too.

- **A scheduled transition refuses to fire an entity that carries no
  transaction ID.** `FireScheduledTransition` is the only engine caller that
  derives its compare-and-save precondition from stored data rather than a
  client `If-Match`, and an empty precondition is now rejected by the store.
  The refusal happens before the transition runs: a
  `COMMIT_BEFORE_DISPATCH` processor segments the fire, so failing at the
  terminal persist would have left the entity advanced by a fire that could
  not be guarded. The task is deleted and the deletion audited as
  `SCHEDULED_TRANSITION_CANCELLED`: nothing rewrites a stored transaction ID
  on its own, so leaving the row would re-dispatch and re-refuse it on every
  scan. Any write that would make the transition fireable re-arms it through
  the same reconcile every entity write runs, so nothing that can still fire
  is lost.

- **A write inside a transaction carries that transaction's ID on every
  backend.** memory and sqlite stamped `Meta.TransactionID` only at commit, so
  an in-transaction compare-and-save compared its expected ID against whatever
  the caller had staged; postgres stamped at write time but honoured a
  caller-supplied value if there was one. All three now stamp the transaction's
  own ID unconditionally at write time: a row cannot claim it was committed by
  a transaction that did not commit it, and the in-transaction precondition
  names the transaction's own view. Every in-tree caller already stamped its
  own transaction's ID, so no behaviour visible over the API changes.

- **The server no longer imposes a scan budget on search. sqlite's
  residual-scan budget and its `CYODA_SQLITE_SEARCH_SCAN_LIMIT` are removed,
  along with the `SCAN_BUDGET_EXHAUSTED` error code.** A non-indexable condition
  (a regex, a wildcard path) forces a residual scan; sqlite used to meter its
  examined rows and fail the search with `400 SCAN_BUDGET_EXHAUSTED` once the
  budget was passed. Such a search now runs to completion and returns its
  matches, closing the divergence with memory and postgres, which never had a
  budget.

  This is a relaxation — requests that used to fail now succeed, and no request
  that used to succeed changes — so no caller has to act. A caller that matched
  on `SCAN_BUDGET_EXHAUSTED` can drop that arm; the code is gone from the error
  table, the help topics and the OpenAPI document.

  Bounding search *time* is the caller's, and it has the levers: `timeoutMillis`
  on direct search (`408 SEARCH_TIMEOUT`), and job cancellation on async, which
  takes effect mid-flight. Omitting them means unbounded, by choice. Bounding
  search *memory* remains the server's, and every search path streams. Operators
  who set `CYODA_SQLITE_SEARCH_SCAN_LIMIT` should remove it: it is no longer
  read, and an unknown `CYODA_*` variable is otherwise inert.

- **A postgres async search job that exceeds the backend ceiling now says what
  to do about it.** The async status response carries no error-code field, so the
  job record's message is the caller's entire report, and it read only
  `search exceeded the search statement ceiling`. It now names both ways out:

  > `search exceeded the backend's async search ceiling — narrow the query, or
  > have the operator raise or disable the ceiling (see the config.database help
  > topic)`

  Backend-neutral as before — no driver detail, no SQL, no backend name — and
  the `config.database` help topic now states that `0` disables the ceiling.
  `CYODA_POSTGRES_SEARCH_STATEMENT_TIMEOUT` (default `30m`) itself is unchanged:
  it is deliberate operator configuration, not a per-request principle guard.

- **Commits are now shielded from a client disconnect or an expired
  `transactionTimeoutMillis`/`timeoutMillis` deadline arriving mid-commit.**
  Every commit call (the final commit, each commit-before-dispatch segment
  commit, and `newMessage`'s `Save`) now runs on a deadline-shielded context
  with its own budget, so a deadline expiring while a commit is in flight can
  no longer produce an in-doubt "client sees failure but the write is durable"
  outcome. This also closes a pre-existing backend divergence on a plain
  client disconnect during commit: postgres and sqlite previously aborted the
  in-flight flush, while memory ran it to completion; all three now complete
  it. Once a commit succeeds, the response is success regardless of when a
  deadline later fires.

- **A client disconnect now aborts in-flight per-item loop work on memory and
  sqlite, matching postgres's existing behavior.** New generic cancellation
  checks in the chunk loop, collection per-item loops, conditional-delete
  per-id/per-batch loops, `newMessage`'s pre-save check, and the workflow
  cascade loop fire on any context cancellation, not only the new feature
  deadlines. Previously only postgres (via pgx) stopped in-flight work on
  disconnect; memory and sqlite ran the operation to completion regardless.
  Work already past its last commit/flush point stays durable — this only
  stops further, not-yet-committed work from starting. The same alignment
  extends to the read path: memory's and sqlite's search scan loops and
  memory's `GetAll`/`GetAllAsAt` now abort on client disconnect too, though a
  read has no durability to protect either way.

- **A bare context-cancellation error escaping a workflow evaluation is now a
  sanitized 500 instead of 400 `WORKFLOW_FAILED`.** `classifyWorkflowError`'s
  catch-all previously mapped every unclassified error, including a raw
  `context.Canceled`/`context.DeadlineExceeded`, to a 400 carrying the error's
  own text as domain detail — misattributing a server-/infra-side
  cancellation to the caller and risking leaking internal detail into a 4xx
  body. It is now routed through `common.Internal`, matching how every other
  infra-only failure in this classifier is handled.

- **The search-condition translator now lives in `cyoda-go-spi`.** `ConditionToFilter`
  and the model-schema read core behind it move out of cyoda-go into the SPI, and
  cyoda-go deletes its own copy rather than keeping one. The reason is a storage
  backend that runs its own searches: it cannot reach the shared leaf-comparison
  kernel without the translator, so it ends up shipping a second evaluator that
  answers the same query differently. Two copies of this code already existed briefly
  and drifted within days, which is why this lands as a move. No behaviour changes for
  callers of the HTTP or gRPC API. Requires a coordinated release: the SPI tags first,
  then cyoda-go's pins follow.

- **A model's parsed schema is now cached alongside its descriptor.** Evaluating a
  workflow criterion against a data field re-read the stored schema and rebuilt the
  whole field map on every evaluation — per transition, and per step of a cascade.
  Measured, that was 80–99% of the evaluation, scaling with schema size: on a
  1000-field model, 1.84 ms and 12,400 allocations per evaluation, now 12 µs and 91.
  The parsed form is held on the descriptor cache entry, so it is dropped by the same
  invalidation and lease the bytes already follow.

- **The search leaf evaluator now prepares once per query instead of once per
  candidate row.** Operand parsing, declared-type bucketing and
  `regexp.Compile` were query-invariant work that ran again for every entity a
  query considered. The worst case was the in-memory fallback: a condition on
  an array-wildcard path (`$.items[*].name`) has no pushdown representation,
  so it scanned the whole model with a fresh compile per entity. A
  prepare/execute split — `Prepare` resolves the invariant work once,
  `Match` runs per row and does none of it — removes that cost. No search or
  criterion answer changes as a result; this is throughput only.

- **A workflow processor's returned data is now governed by the model, exactly as a
  client's write is.** Previously a processor could write anything at all: content no
  backend could store (returning **500**), or fields the model does not declare —
  producing an entity the API would return but then refuse to accept back on a `PUT`,
  and that the model export did not mention. Returned data now passes the same
  storability guard and the same schema validation or extension as a client write, so
  a processor may introduce a new field exactly where the model's `changeLevel` would
  let a client do so, and not otherwise. When it may not, the transition fails with
  **400 WORKFLOW_FAILED** and rolls back, leaving neither the entity nor any schema
  change behind — rather than blaming the caller, who sent nothing invalid.

  **Integrators:** a processor that writes a field outside its model now needs that
  model's `changeLevel` set, or the field declared in the model. This applies to
  every ingress that runs a cascade, including scheduled transitions and
  peer-forwarded dispatch.
  ([#25](https://github.com/cyoda/cyoda-go/issues/25))

- **The sqlite plugin now numbers a new entity's first version 1, matching
  memory and postgres.** It previously started at 0, which was
  indistinguishable from an unset version wherever a caller checks "is
  Version populated." Only entities created from now on are affected — an
  entity that already exists on a running sqlite instance keeps its stored
  version numbers exactly as they are and its next save simply continues
  that same sequence (no renumbering or migration happens).

- **Reading an async search job's results before it finishes now answers
  with what has been saved so far**, instead of only becoming readable once
  the job reaches a terminal status internally and then being served all at
  once. Client-visible behavior is unchanged — results still only surface
  through the API once the job is `SUCCESSFUL` — but the underlying
  `GetResultIDs` contract is now explicit about mid-run reads instead of
  leaving it undefined.

- **Conditional delete (`DELETE /entity/{entityName}/{modelVersion}` with a
  condition body, and the unconditional delete-all) now streams its
  selection phase** instead of loading every matching entity into memory
  first. The batched mode (`transactionSize` set) stays O(page) per batch
  when deleting live state, but a request pinned to a `pointInTime` is
  O(matched IDs) even in batched mode — deleting a live row cannot change
  what a historical snapshot matched, so the live-state re-scan trick that
  keeps the streamed mode's memory bounded would never converge there;
  a single streamed drain (still never materializing full entity rows) is
  used instead.

- **Listing entities from inside a joined transaction (a compute-node
  callback calling back into `GET /entity/{entityName}/{modelVersion}`) now
  records only the returned page into the transaction's conflict read-set,
  not the whole model.** The commit-time first-committer-wins check
  therefore no longer aborts a transaction over a concurrent write to an
  entity of the same model that never appeared on the page it listed. This
  is a deliberate narrowing from the previous whole-model behaviour, not an
  accidental relaxation: a processor that lists a page and then saves
  within the same transaction is still protected against a conflicting
  write to anything it actually read.

- **Upgrading a populated PostgreSQL deployment to this release briefly
  blocks writers to `entities`.** Migration `000008` adds the index that
  backs paged entity-list reads with a plain `CREATE INDEX` rather than
  `CREATE INDEX CONCURRENTLY` — `CONCURRENTLY` provably deadlocks this
  project's concurrent multi-node boot path (a genuine lock cycle between
  golang-migrate's advisory lock and `CONCURRENTLY`'s own multi-phase wait,
  `SQLSTATE 40P01`). A plain `CREATE INDEX` avoids that deadlock at the
  cost of a writer-blocking window for the duration of the build. Size the
  maintenance window to the `entities` table's row count before upgrading;
  see `docs/plugins/POSTGRES.md` ("Canonical entity-ID order" /
  "Operational notes and limits") for the full mechanism and the structural
  gap this leaves for any future same-shaped migration.

- **An orphaned async-search job is now claimed and re-executed, not
  failed.** A `RUNNING` job whose owning node crashed used to reach a
  terminal `FAILED` once the reaper claimed it. The reaper now clears the
  claimed job's partial results and re-runs it on a live node as-at its
  originally stored point in time, so it completes `SUCCESSFUL` instead —
  a client observes only a longer `RUNNING` span. It is `FAILED` only
  after `CYODA_SEARCH_JOB_MAX_ATTEMPTS` executor losses; the status is
  contractual, the message text is not. A node's graceful shutdown or
  restart releases its in-flight jobs immediately for reclaim rather than
  failing them or waiting for the stale-heartbeat timeout, so a planned
  handoff completes within one `CYODA_SEARCH_JOB_HEARTBEAT_INTERVAL`, and a
  released claim never counts against the attempt cap. The reclaim sweep
  now runs on `CYODA_SEARCH_JOB_HEARTBEAT_INTERVAL`'s ticker plus once at
  startup, not `CYODA_SEARCH_REAP_INTERVAL` — that variable now drives only
  the unrelated snapshot-TTL cleanup. No wire, endpoint, or error-code
  change. See `docs/cloud-parity/async-job-node-failure-resilience.md`.

### Fixed

- **A batch message delete no longer reports success for an id it cannot
  match.** `DELETE /api/message` declares its body as `format: uuid`, and every
  message is stored under the canonical hyphenated form, because each save keys
  the blob or the row by `uuid.UUID.String()`. The handler validated with
  `uuid.Parse`, which is laxer than the declared format: a braced id, a
  `urn:uuid:` prefix, an undashed 32-hex run and uppercase hex all parse. Each
  was then forwarded to the store verbatim, matched no key on any backend, and
  the caller received **200** with `success: true` for a delete that removed
  nothing. Such an id is now rejected with **400 `BAD_REQUEST`**. No request
  that previously succeeded is affected — a non-canonical id never deleted
  anything.

- **A whole-model delete honors `pointInTime` and `verbose` on both doors.**
  `DELETE /entity/{entityName}/{modelVersion}` with an empty body and the
  gRPC `EntityDeleteAllRequest` took a fast path that ignored the instant —
  deleting entities created after it — and returned an empty id list beside
  a non-zero count. The fast path is now taken only when nothing per entity
  is needed; otherwise the delete selects the committed state as at the
  instant and lists every attempted id, exactly as the conditional form
  always did. The gRPC response's `entityIds` is populated for the first
  time.

- **A frozen compute node is evicted within the keep-alive timeout and never
  wedges a dispatcher.** Each member's stream now has exactly one writer
  goroutine draining an outbox; dispatchers hand it events under their own
  deadline and are released by that deadline (`503 DISPATCH_TIMEOUT`, "member
  not draining") or by the member's eviction (`503 COMPUTE_MEMBER_DISCONNECTED`).
  A member is evicted after `CYODA_KEEPALIVE_TIMEOUT` of inbound silence **or**
  when one write has stalled that long, so a node that keeps pinging while its
  application is stuck is caught too. grpc-go transport keepalive is
  configured from the same two variables, with a permissive enforcement floor
  (5s) so external compute nodes are never GOAWAY'd for pinging.

- **`CYODA_KEEPALIVE_INTERVAL` and `CYODA_KEEPALIVE_TIMEOUT` were parsed and
  ignored.** They now reach the gRPC server; a non-positive value is a
  startup error. Processor, criteria and function responses count as
  liveness, as the help topic said.

- **Panics in the member stream's keep-alive loop, receive goroutine and
  writer are contained** with a ticket and evict the member; they do not
  latch the node unhealthy (no engine work runs there).

- **Compute-member routing tags could go stale under connect/disconnect
  flap:** tag publication is versioned and an older snapshot never
  overwrites a newer one.

- **A member disconnecting between being chosen and the request being
  tracked** now fails fast with `COMPUTE_MEMBER_DISCONNECTED` instead of
  waiting out the dispatch timeout.

- **Panic recovery is the outermost HTTP layer**, covering the CORS and
  cluster-routing middleware, and the admin server (`/livez`, `/readyz`,
  `/metrics`) is covered too (contained with a ticket; it does not latch the
  node — probes and scrapes do no engine work). `Recovery` re-raises
  `http.ErrAbortHandler`, so a client hanging up on a proxied response is no
  longer logged as a panic — and, now that the proxy sits inside recovery,
  does not latch the node.

- **The reference compute client** (`cmd/compute-test-client`) serialises its
  own stream writes; compute-node implementations must do the same.

- **A 4xx error body no longer scales with the size of a malicious request,
  and a decoding-contract violation on a write now answers 5xx instead of
  leaking internals into a 400.** Three response-body amplification paths are
  now bounded: an entity write with hundreds of thousands of undeclared
  fields renders the first 32 validation failures plus an "... and N more"
  summary instead of every one of them; a search condition's rejected operand
  (a data field, a `BETWEEN`-style array element, or a temporal meta field) is
  truncated before it is echoed back, mirroring the search kernel's own
  operand-truncation convention; and an unaddressable field name's diagnostic
  bounds both the offending name and its parent path before rendering. Separately,
  a value schema admission cannot classify at all — a caller-contract
  violation such as a raw `float64` reaching the walker without
  `json.UseNumber` decoding, unreachable through any production ingress today
  — now routes to a `5xx` with a logged ticket on both doors that can reach
  it (an entity write's schema extension, and sample-data model import)
  instead of echoing an internal decoding instruction or a Go type name into
  a `400` body.

- **A whole number written to a leaf declared `DOUBLE` is no longer refused as
  a type change.** The change-level gate compared type labels: the walker
  classifies a value's type from the value alone, so `1000`, `1000.0` and `1e3`
  all arrive labelled `INTEGER`, and `INTEGER ∉ {DOUBLE}` read as a change
  needing `TYPE` permission. A model configured at `ARRAY_LENGTH` therefore
  rejected every such write to any `DOUBLE`-declared leaf, and one at
  `ARRAY_ELEMENTS` rejected it everywhere but an array's own element (where the
  level in play is `ARRAY_ELEMENTS` itself, which happened to cover it). The
  gate now asks whether the leaf already admits the incoming type —
  assignability, the same widening lattice `Merge`'s `TypeSet.Add` and
  `Validate`'s scalar check already answer by — so a value the model can hold
  as it stands spends no permission. `TYPE` and `STRUCTURAL` models were
  unaffected: their level happened to cover the spurious change, and `Merge`
  collapsed the stray `INTEGER` straight back into `DOUBLE`.

  The relaxation is bounded by the lattice, not by "whole number": past 2³¹ a
  value classifies `LONG`, `LONG → DOUBLE` is not a widening (2⁶³ exceeds
  `DOUBLE`'s 53-bit mantissa), and that write remains a type change that
  widens the leaf to `UNBOUND_DECIMAL`. (A later `### Breaking` entry above
  supersedes this closing paragraph: the label-based lattice this entry
  describes is replaced by a per-value admission test, and a value past 2³¹
  — `2147483648` included — is held by `DOUBLE` as it stands. Only a value
  needing more than 15 significant digits (such as `9007199254740993`), a
  scale past 292, or a magnitude past `DOUBLE`'s own ceiling
  (`9.99999999999999e292`), remains a type change.)

- **memory and sqlite: direct writes stamp their submit time under the same
  monotonic floor commits use, so a write cannot stamp below a snapshot
  already open.** `Begin` also reserves the snapshot it takes as the new
  floor, so the next write stamps strictly above it rather than at it.

- **Compare-and-save compares the expected transaction ID literally on every
  backend: a non-empty expected ID against a missing entity conflicts instead
  of creating.** The comparison used to be skipped whenever the store held no
  row, so a caller naming a transaction ID that could not possibly be current
  had its entity created anyway. The current transaction ID is now the
  transaction's own uncommitted write's if it has one, else the committed
  row's, and `""` when there is no entity — never written, or deleted. A delete
  makes the tombstone's ID unmatchable, so a stale precondition can no longer
  resurrect a deleted entity. (This change originally also read an empty
  expected ID as "expect no entity"; a later entry above supersedes that, since
  an entity written outside a transaction carries the empty ID too. An empty
  expected ID is now rejected.)

- **memory, sqlite and postgres: concurrent non-transactional
  compare-and-saves of the same entity yield exactly one winner; the check and
  the write are one atomic step.** postgres takes `FOR UPDATE` on the row it is
  about to write inside the transaction it opens for the pair, so the callers
  that lose re-read under the lock and conflict rather than all succeeding;
  memory and sqlite hold their write gate across the check and the write. (This
  change originally also covered concurrent *creates*, via a transaction-scoped
  advisory lock on the entity, because `FOR UPDATE` locks no absent row. A
  later entry above removes that: compare-and-save can no longer create, so the
  advisory lock protected nothing and went with the create path.)

- **sqlite: a compare-and-save inside a transaction records its unique-key
  claims, as a save does.** An entity written that way committed with no claim
  row, leaving the value it should have held free for the next writer.

- **sqlite: `Begin` returns the caller's context error instead of waiting
  indefinitely for the commit gate.**

- **memory and sqlite: `Get`, `GetAsAt` and `Exists` on an already-committed
  transaction are refused.**

- **memory and sqlite: a write (`Save`, `CompareAndSave`, `Delete`, `DeleteAll`)
  issued on an already-committed transaction is refused with a
  transaction-closed error instead of being buffered and silently discarded.**

- **A write matching a kind the model declares is accepted with a `changeLevel`
  set.** The extension gate compared one kind per path, so a model with a
  multi-kind field refused half of its own declared data at every level — with a
  message telling the client to send the declared kind, which is what the client
  had sent. Such a model was unusable with a `changeLevel` set.

- **An entity write can establish a second kind for a field, at `STRUCTURAL`.**
  Previously only a sample-data import could, so a model could describe a shape
  no write was able to record.

- **Three schema widenings that reached the client as a `500` are now
  expressible.** Each was accepted by the extension and then could not be turned
  into a delta: a field first written as `[]` and later holding object elements
  (the commonest), a field observed only as `null` and later holding an object
  or an array, and an array whose element was never observed at all. The last
  also never widened: an array observed with no content did not notice it was
  gaining an element, so the model kept declaring nothing there. That last one
  is a tightening as well as a fix — such a write used to be accepted at any
  level precisely because nothing was recorded, and it now costs
  `ARRAY_ELEMENTS` like any other element-type change. The walker never
  produces an array with no element, so only a model stored that way is
  affected.

- **Writing `null` to a field declared as a scalar no longer requires `TYPE`
  level.** A scalar declaration already admits null, so the write proposes no
  schema change and the delta it produced was empty; it was refused below `TYPE`
  as a "type change" regardless.

- **A unique key can no longer end up over a field that admits more than one
  kind.** A claim is computed by tokenizing the value at the keyed path, and
  tokenizing refuses an object or an array — so such a key could be enforced for
  only half the values the field declares, and the model would declare a kind no
  write could ever supply. The check only noticed a keyed path leaving the
  model's field list, which a path gaining a second kind does not do. A second
  sample-data import could therefore union an object onto a keyed field and be
  accepted (`200`); it now answers `422 INVALID_UNIQUE_KEY_DEFINITION` and
  registers nothing. The same rule guards the unique-key declaration and the
  schema extension an entity write performs.

- **A search against a field observed as more than one kind no longer silently
  returns fewer rows on a backend that executes searches itself.** That
  executor's own schema decoder dispatched on a single kind label and dropped
  the other branches a union's payload carried, so a predicate on a dropped path
  found no declared type and matched nothing — no error, just a narrower answer.
  The node, its decoder and the field walk have one implementation now, shared
  by the engine and every executor.

- **A JSON array posted to the sample-data import is read as a collection of
  sample documents.** It previously returned `200` and registered a model
  describing an array at the *root*: `SIMPLE_VIEW` rendered it as `{}`, which
  reads as an empty model, and the model then refused the very documents it was
  derived from. The entity ingress already reads an array body as "a collection
  of items of the same type", so an array of documents now derives their merge
  — the same result successive imports onto an `UNLOCKED` model produce. A body
  that is neither a document nor a collection of them (a scalar root, a
  non-object element) is refused with `400 VALIDATION_FAILED`, naming the
  offending element, and leaves no model behind.

- **The model export describes every branch a field declares.** Both exporters
  described a node by its dominant kind, which dropped two things. An array of
  arrays rendered as `.m[*]: NULL` — the type of the intermediate array, which
  has none — instead of naming the elements at `.m[*][*]`, the same `jsonPath`
  a search uses to address them. And a field observed as both a scalar and a
  container showed only the container branch, so two models that enforce
  differently rendered identically and an operator inspecting the export was
  told something false. `SIMPLE_VIEW` now spells one `[*]` hop per array level
  and names every branch a field declares — including the elements' own branches
  and an array whose elements were never observed (`.a[*]: NULL`, previously
  omitted entirely). `JSON_SCHEMA` renders a kind union as an `anyOf` over its
  branches: it used `oneOf`, which requires exactly one branch to match and so
  rejected values the model admits whenever two branches rendered the same JSON
  Schema shape (`Integer` and `Long` both render `{"type":"integer"}`).

- **A stored model no longer loses the array branch of an object-and-array
  union.** `Merge` records a field observed as both an object and an array as a
  single node that keeps its element, but the schema codec restored only the
  children of such a node — so the array branch vanished on the first read back
  and the model refused a document it had just been derived from. Every branch
  the wire form carries is now restored, independently of the node's kind.

- **A search now finds the declared types of every branch of a polymorphic
  field.** The walk backing the fields map emitted the scalar branch of an
  object-or-scalar union but not of an array-or-scalar one, and never followed
  the array branch of an object-and-array union. Both unions admit values of
  both kinds on a write, so a predicate on the missing branch found no declared
  type: per the filter contract that does not degrade operators uniformly — the
  comparison and ordering operators collapse to a non-match while the string
  and presence operators keep evaluating — and the field looked as though it
  simply held no matching data.

- **A gRPC `orderBy` path is now held to the same grammar as an HTTP `sort`
  key, instead of being taken at face value.** The HTTP parser refuses a path
  that is not a dotted scalar; gRPC built its sort key from the client's path
  verbatim and relied on the path being present in the model schema. That is
  not the same check: a scalar leaf inside an array of objects is recorded
  under the wildcard key (`$.items[*].name`) and is *not* flagged as an array,
  so schema lookup and the array guard both admitted it.

  Where such a key ended up depended on which branch served the request. The
  pushdown branch was refused by each plugin's own path validator — a `400`,
  with a warning that the boundary and the plugin disagreed. The in-memory
  branch had no such backstop: the path went to the evaluator, which has no
  bracket syntax, so every entity missed, all compared equal, and the caller
  received `200` with results that were simply not sorted. A request the engine
  could not honour was answered rather than refused.

  Both gRPC search doors — direct and async submit — now answer `400
  INVALID_FIELD_PATH` for an array projection, a positional subscript, or any
  character outside the segment charset, refusing at submit rather than
  failing a job later. HTTP behaviour is unchanged.

- **An async search job now records a storage backend's rejection of the
  request as the client error it is.** The synchronous path classifies the
  cross-backend sentinels — a refused filter path, an exceeded result limit —
  into a `400`; the async executor assigned the store's error straight
  through, so the persisted job record read `search failed unexpectedly` for
  input that was simply malformed, while the same cause on the synchronous
  door read as a client error. The same classification now runs on both, for
  the iterate error and for a sticky scan error surfaced at `Close`. Note the
  record is not served to callers today — no status surface carries a failure
  message — so this is an operator-facing and forward-looking fix, not a
  change to any response.

- **The grouped-statistics endpoint's error codes are now documented.** All ten
  codes the endpoint raises — `MALFORMED_REQUEST`, `MISSING_GROUP_BY`,
  `DUPLICATE_GROUP_BY`, `INVALID_GROUP_BY_PATH`, `INVALID_AGGREGATION_OP`,
  `INVALID_AGGREGATION_FIELD`, `DUPLICATE_AGGREGATION_ALIAS`, `INVALID_LIMIT`,
  `GROUP_CARDINALITY_EXCEEDED` and `NOT_IMPLEMENTED_BY_BACKEND` — were inline
  string literals with no constant and no help topic, so `cyoda help errors
  <CODE>` answered 404 for every one of them and the error-code parity test
  could not see them. Each now has a constant and a topic.

  Two codes are removed from the `crud` topic's grouped-stats table:
  `INVALID_POINT_IN_TIME` and `INVALID_OPERATOR`. Neither is emitted anywhere
  in the server — an unparseable `pointInTime` is part of strict body decoding
  and answers `MALFORMED_REQUEST`, which the table now says. `api/openapi.yaml`
  was also wrong on one point — an out-of-range `limit` is `INVALID_LIMIT`, not
  `MALFORMED_REQUEST`.

- **A path addressing one array element by position (`$.arr[0]`) now resolves,
  instead of answering an empty page for a field that holds the value.** It is
  valid JSON Path and is accepted at the API boundary. The in-memory evaluator
  is the resolver of last resort — every leaf a backend does not push down
  still falls through to it — and it did not resolve this one. Three lookups
  missed, each independently enough to make the leaf false for every entity:
  the evaluator handed gjson a path it has no syntax for (`arr[0]`, where
  gjson wants `arr.0`); the declared-type lookup
  probed a schema key that cannot exist (`$.arr[0]` — the schema records an
  array's element once, under `$.arr[*]`), and a comparison with no declared
  type expands into nothing; and search's field-existence check rejected the
  path **400** as naming a field the model does not declare. The wildcard
  spelling of the same path worked throughout, so two spellings of one path
  disagreed. Affects a search `condition`, a conditional delete, a grouped-stats
  residual, and a workflow criterion alike.

  One consequence is a new rejection: a positional path now type-checks like
  its wildcard twin, so `{"jsonPath":"$.arr[0]","operatorType":"EQUALS","value":"abc"}`
  against an integer array is **400 `CONDITION_TYPE_MISMATCH`** rather than an
  empty page. Negative indices, slices, unions and filter expressions are
  unchanged — no evaluator in the stack resolves them.

- **The gRPC changes-metadata read no longer reports a `transactionId` for a
  deleted entity's tombstone.** `transactionId` is present only when
  `hasEntity` is true; the HTTP handler gates on it, the gRPC handler did
  not, so `EntityChangesMetadataGetRequest` surfaced the delete
  transaction's id over gRPC while `GET /entity/{id}/changes` omitted it for
  the same entity. The two doors now agree, matching the documented
  contract.

- **Cancelling an async search job no longer leaves it permanently un-reapable.**
  `CancelAsync` called the generic status-update path instead of the store's
  `Cancel`, which never stamped a finish time on the job — and the background
  reaper only ever removes terminal jobs that have one, so every cancelled job
  accumulated in storage for the life of the process. `CancelAsync` now
  dispatches through `Cancel`, and all three storage backends (memory, SQLite,
  PostgreSQL) stamp the finish time as part of the same transition that marks
  the job `CANCELLED`, so it is reaped on the same schedule as a completed or
  failed job.

- **`POST /api/oauth/oidc/providers/reload` no longer destroys the JWKS key cache
  it is documented to refresh.** The reload rebuilt the provider list but installed
  empty key sources and never re-warmed them, so every federated token failed with
  **401** `unknown kid` until a process restart — including tokens of providers that
  were healthy before the call. The reload now carries surviving key sources across
  the rebuild and force-warms every loaded provider (on the receiving node and, in a
  cluster, on every broadcast peer); invalidated providers are excluded — their
  endpoints are explicitly distrusted. A provider whose discovery fetch fails
  during the refresh keeps its previously cached keys, with freshness still
  governed by the standard JWKS cache TTL (fail closed).

- **A provider whose IdP was unreachable during the startup JWKS warm-up no longer
  stays keyless for the life of the process.** The warm-up was one-shot — if cyoda
  booted ahead of the IdP, every federated token failed with **401** until a restart
  that won the race. Failed warm-ups are now retried every 30 seconds until the IdP
  becomes reachable, and the recovery is logged.

- **Resolving a transaction's submit time is now tenant-gated.** `GetSubmitTime`
  was the only transaction-lifecycle method without the tenant check the rest of
  the surface enforces: a caller supplying another tenant's transaction ID —
  reachable via `GET /entity/{id}/transitions?transactionId=` — could learn the
  transaction's submit time (committed) or its in-flight state. All three storage
  backends now reject cross-tenant lookups before any state-dependent response,
  the endpoint answers the same **400** for a foreign transaction ID as for a
  nonexistent one, and the SQLite `submit_times` table gains a `tenant_id` column
  (migration 000005, drop-and-recreate — rows carry a 1-hour TTL) so the
  persistent-fallback lookup is gated too.

- **Sorting by a `$.`-prefixed field path over gRPC now works.** Sort-key resolution
  prepended `$.` by hand, which is not idempotent. The HTTP layer strips the prefix
  before resolving, so HTTP was unaffected; gRPC passes the client's path through
  verbatim, so `orderBy` on `$.city` was looked up as `$.$.city` and returned **400
  `INVALID_FIELD_PATH`** for a field that exists. The two transports now answer the same
  request identically.

- **A field path written without the `$.` prefix now resolves its declared type.**
  `city` and `$.city` are both accepted and both pass field-path validation, but only
  the prefixed form resolved against the model schema. The unprefixed form came back
  with no declared type, and a type-directed comparison with no declared type matches
  nothing — so `city EQUALS "Berlin"` returned **200 with an empty page** on a model
  whose `$.city` holds `Berlin`. In a workflow criterion the same defect made the leaf
  evaluate false for **every** entity, so the transition silently never fired.
  Declared-temporal fields reached this way were also compared as text rather than as
  timestamps, and the type-soundness check skipped such a leaf entirely, so an operand
  that should have been rejected `400 CONDITION_TYPE_MISMATCH` was accepted and
  answered with an empty page. A genuinely unknown path still resolves to no declared
  type, which is the intended degrade-to-no-match.

- **PostgreSQL's in-Go residual filter no longer sees the internal `_meta` block.**
  Postgres stores an entity as one document with the domain data and a storage-level
  `_meta` block side by side, and the Go-side evaluator was handed the un-stripped
  document, so a condition naming a data path under `_meta` matched there and on no
  other backend. It now receives the same domain data every other backend passes.
  Entity state, creation date and the other metadata remain searchable the supported
  way, which is unaffected. **This does not yet close the surface**: for `IS_NULL`
  and `NOT_NULL` the query is answered entirely in SQL with no Go re-check, and the
  SQL still resolves a data path against the merged document. That remainder is
  tracked separately.

- **SQLite treats a zero-value filter as "match all", like the other backends.** It was
  installed as a residual post-filter instead, which disabled `LIMIT` pushdown and native
  `GROUP BY`. No cyoda-go request reaches this — every route
  spells "match everything" as an empty `AND`, which already worked — so this is storage
  contract conformance rather than a user-visible fix, and it matters to anything driving
  the storage interface directly.

- **A model-store outage evaluating a workflow criterion no longer gets masked
  by a structural error on a sibling conjunct.** `evaluateCriterion` checked
  the match error first and the model-load error second, so a malformed
  operator on one conjunct of e.g. `OR[$.age > 5, $.x IS_CHANGED]` reported
  `400` for what was actually a server-side outage, and the load error was
  then discarded unlogged. The infrastructure failure is now checked first
  and wins — failing closed on an unavailable dependency a correct result
  requires, rather than reporting it as a client error.

- **An entity write now releases its transaction on every exit path, including a
  panic.** Previously a panic between begin and commit left the transaction neither
  committed nor rolled back, with its pooled connection never returned; repeated, that
  exhausts the pool and the node stops serving.

- **The workflow engine releases the segments it opens itself.** A `FUNCTION` criterion
  callout failing mid-cascade left the post-segment transaction open with no panic
  involved — an ordinary compute-node failure was enough. On memory and sqlite, which
  have no database-side ceiling underneath, that leak was permanent.

- **A criterion evaluated after a `COMMIT_BEFORE_DISPATCH` segment now receives that
  segment's transaction id** rather than the already-committed cascade-entry id, so a
  compute node's callback can join it instead of being told the transaction is gone.

- **A collection update whose engine conflicted past a committed segment now aborts the
  batch.** It was treating that conflict as a per-item If-Match failure, isolating the
  item and writing every later item into an already-committed transaction — losing them
  with a 200 response.

- **`statement_timeout` (SQLSTATE `57014`) and `idle_in_transaction_session_timeout`
  (SQLSTATE `25P03`) are classified** rather than surfacing as unexplained errors, and a
  `25P03` abort releases the per-transaction bookkeeping the killed session left behind.
  A statement cancelled by the ceiling is a `500` with a ticket, not a retryable `503` —
  re-running it would exceed the same ceiling again — and the log names the setting that
  fired.

- **A storage outage no longer answers `404 Not Found`.** Async-search status and
  results, trusted-key delete/invalidate/reactivate, the audit transaction lookup, and
  the entity read behind `DELETE /entity/{entityId}`, the single and collection
  updates and `GET /entity/{entityId}/transitions` all collapsed any store error into
  a not-found result, so a database outage reported "it does not exist" — a
  substituted answer that stops a client retrying. They now return
  **503 `STORAGE_UNAVAILABLE`**, retryable; an entity that genuinely is not there
  still returns `404` with the code and detail it always had.

- **The async-search results endpoint no longer interpolates a raw driver error into a
  `400` response body**, where it could carry connection detail. A job that is still
  running returns `400` naming its status; every other failure is classified.

- **An async-search result page is no longer silently short when the store fails.**
  An entity that could not be read while building the page was logged and skipped, so
  a storage blip returned `200` with fewer results than `total` claimed and nothing to
  distinguish it from a job that really matched that many. Only a result id whose
  entity has genuinely been hard-deleted since the scan recorded it is still skipped;
  any other read failure fails the page.

- **On a model with several imported workflows, every operation after creation ran the
  wrong workflow's definition.** A named transition, a loopback re-evaluation and a
  scheduled transition firing all resolved the workflow by "the first active definition
  that declares the entity's current state", ignoring the entity's selection criterion.
  Where definitions share state names — the normal shape for a per-kind machine — that
  is always the *first* declared workflow, for every entity: the wrong guards,
  processors and target states, silently and fail-open. Entities admitted past guards
  belonging to another kind, and a transition declared on one kind only was reported as
  absent (**400 TRANSITION_NOT_FOUND**) for every entity. Selection at creation was correct, which is why the binding looked
  right in the creation audit. All four doors now resolve through the documented
  criterion rules on every call, and the `WORKFLOW_SKIP` / `WORKFLOW_FOUND` audit
  events — previously emitted only on creation — record which definition ran on each
  of them.

  **Integrators:** because selection is re-evaluated per call, an entity whose payload
  changes can re-bind to a different definition. If its current state is not declared
  there, the engine no longer falls through to a definition that happens to declare it:
  the transition is rejected with **400 WORKFLOW_FAILED** and a loopback settles as a
  no-op. A scheduled task the newly selected workflow no longer declares is not
  cancelled by that write — it is discarded when it next comes due, recorded as
  `SCHEDULED_TRANSITION_CANCEL`. Prefer selection criteria that stay true for an
  entity's whole lifetime, and that read fields a caller cannot rewrite in the same
  request: the criterion is evaluated against the payload of the request being served,
  so where definitions differ in what they permit, the selection field is a security
  control.
  ([#465](https://github.com/cyoda/cyoda-go/issues/465))

- **`GET /entity/{entityId}/transitions` no longer answers from the wrong workflow when
  a selection criterion cannot be evaluated, and no longer writes to the audit trail.**
  A criterion that failed to evaluate — a `function` criterion with no compute member
  for its tags, for instance — was swallowed and the *default* workflow's transitions
  were returned instead: a wrong-but-available answer. It now fails the request. The
  same read was also recording `WORKFLOW_SKIP` / `WORKFLOW_FOUND` events against an
  empty transaction id, despite intending not to; it now records nothing. A criterion
  that merely does not *match* still resolves to the default workflow, which is
  selection working as documented.
  ([#465](https://github.com/cyoda/cyoda-go/issues/465))

- **A payload that repeats a name within one object is now rejected with 400.**
  A duplicated name was read as the *last* occurrence by schema validation, the `GET`
  response and unique-key computation, and as the *first* by the workflow criterion
  evaluator, search and grouped statistics — on the same bytes in the same request.
  An entity created with `{"amount":"not-a-number","amount":5}` was reported by the API
  as `amount=5` while a criterion `amount == 5` did not fire, leaving it in the wrong
  workflow state with nothing logged. All three backends were affected, since the
  criterion runs against the request bytes before any store normalisation. Names
  repeated in sibling objects, across array elements or at different depths are
  ordinary JSON and remain accepted. RFC 8259 permits rejecting duplicate names.
  ([#25](https://github.com/cyoda/cyoda-go/issues/25))

- **A number outside PostgreSQL's `numeric` range is now rejected with 400 instead of
  failing inside the store.** Beyond 131072 digits before the decimal point or 16383
  after, the write returned **500 SERVER_ERROR** on postgres while memory and sqlite
  accepted it. Only reachable on a field that inferred an unbounded numeric type. The
  check is on the *effective* weight and scale, so `1.5e-16383` is rejected despite
  having one fraction digit and an in-range exponent, while `0.0001e131075` is accepted
  because leading zeros are not significant. It is purely lexical — deciding that
  `1e1000000` is too large never builds a million-digit value.
  ([#25](https://github.com/cyoda/cyoda-go/issues/25))

- **A processor returning `{"data":null}` no longer panics and leaks a database
  connection.** The literal `null` is non-empty, so it passed the empty-payload check
  and then unmarshalled into a *nil map*, and assigning into a nil map panics. The
  panic was recovered only by the HTTP middleware several packages up, unwinding past
  the entity service's non-deferred rollback — so the transaction was neither committed
  nor rolled back and its pooled connection was never returned. Repeated, that exhausts
  the pool and the node stops serving. The plugin now returns a clean error, so the
  normal error path runs and the transaction is released.
  ([#25](https://github.com/cyoda/cyoda-go/issues/25))

- **An empty entity payload no longer makes the entity — and its whole model's
  listing — permanently unreadable on PostgreSQL.** `{}` was accepted with 200 and
  then failed every subsequent read with **500 SERVER_ERROR**: not only `GET` of that
  entity, but `GET /entity/{model}/{version}` for the entire model, because one
  unreadable row failed the whole listing. Updating a healthy, readable entity to `{}`
  bricked it the same way. The plugin merges its `_meta` block into the domain data,
  so `{}` was stored as `{"_meta":…}`; on read `_meta` was removed and nothing
  remained, leaving no data to decode. An empty payload now round-trips as `{}`, while
  a DELETED version — which legitimately carries no domain data — still reports none.
  The memory and sqlite stores were unaffected, so this was also a backend divergence.
  ([#25](https://github.com/cyoda/cyoda-go/issues/25))

- **Unpaired UTF-16 surrogates and invalid UTF-8 in an HTTP entity payload are now
  rejected with 400 on every backend.** Both are accepted by Go's JSON parser and
  rejected by PostgreSQL text/jsonb, so they reached the store and came back as
  **500 SERVER_ERROR** with a support ticket, while memory and sqlite accepted them —
  the same divergence as the NUL case below. The guard reads the raw request bytes
  rather than the decoded value, which is load-bearing: Go's decoder silently rewrites
  both forms to U+FFFD, so validating the decoded value cannot see them, and
  re-serialising it would store a replacement character the client never sent.
  Correctly paired surrogates, literal emoji and a client-sent U+FFFD remain valid
  payload content. The gRPC entity API now carries the client's payload bytes
  verbatim to the same guard: it previously decoded and re-marshalled the payload
  before validation, which rewrote both forms to U+FFFD — storing a character the
  client never sent — and collapsed duplicate keys instead of rejecting them. All
  five gRPC entity write events (create, update, patch, create-collection,
  update-collection) now enforce the full guard set, matching HTTP.
  ([#25](https://github.com/cyoda/cyoda-go/issues/25),
  [#468](https://github.com/cyoda/cyoda-go/issues/468))

- **An entity payload containing a NUL (U+0000) is now rejected with 400 on every
  backend.** `{"name":"a\u0000b"}` is valid JSON and passes schema validation, but
  PostgreSQL's text and jsonb types cannot represent U+0000 — so the write reached
  the store and failed there, returning **500 SERVER_ERROR** with a support ticket
  for what is a client input error. The memory and sqlite stores accepted the same
  payload, making the set of storable values depend on the backend. All entity write
  paths (create, batch-array create, collection create, update, collection update)
  now reject it at the boundary with 400 `BAD_REQUEST`, naming the offending field
  path. (NUL survives the gRPC ingress's decode, so it is caught there too.) Covered by a cross-backend parity scenario.
  ([#25](https://github.com/cyoda/cyoda-go/issues/25))

- **A request body with trailing content after a valid JSON value now returns
  400, not 500.** `POST /entity/{format}/{name}/{version}` accepted a body such as
  `{"x":1}}}`: the decoder stops at the end of the first JSON value and ignores
  whatever follows, so the request passed validation while the *original* — still
  malformed — bytes went on to be persisted, surfacing the client's input error as
  a storage failure with a support ticket. Entity payload decoding now requires the
  body to hold exactly one JSON value, matching `json.Unmarshal`.
  ([#25](https://github.com/cyoda/cyoda-go/issues/25))

- **Point-in-time tests no longer compare two clocks.** `TestParity/GetAllEntitiesAsAt`
  flaked on postgres: it built its `pointInTime` from the test process's clock and
  compared it against version times stamped by the *database* — on a testcontainer
  the Docker VM's clock, measured lagging the host by 10–13 ms under load, more than
  the 10 ms sleep it relied on. Every affected test now takes its boundary from the
  backend's own clock; sleeps remain only to separate consecutive versions. Covers the
  parity suite, `internal/e2e`, the postgres plugin's own as-at tests (which had 2 ms,
  10 ms and zero-margin variants), and the SPI conformance harness, whose `Harness.Now`
  now reads the database clock.
  ([#460](https://github.com/cyoda/cyoda-go/issues/460))

- **`GET /entity/{id}/transitions` no longer 404s an existing entity when the
  database clock runs ahead of the application.** With no `pointInTime` supplied, the
  handler defaulted to `time.Now()` and issued a *historical* read — comparing the
  application's clock against database-stamped version times. When the database ran
  ahead, a just-written version compared as not-yet-valid and the entity read as
  missing, so a request for the current state got **404 ENTITY_NOT_FOUND** for an
  entity that exists. A request with no point in time now reads the current version.
  Same fix in `GetAvailableTransitions`, behind `/platform-api/entity/fetch/transitions`.
  ([#460](https://github.com/cyoda/cyoda-go/issues/460))

- **Scheduled-transition e2e tests no longer race an HTTP round-trip against the
  timer.** `TestE2E_ScheduledTransition_FiresThroughHTTPStack` and `_LoopbackDefersTimer`
  asserted "has not fired yet" by reading the state back and expecting the old value,
  which under load loses to the delay and reports a defect that does not exist. Both now
  assert from the server's audit trail: the transition was *armed* with its delay applied,
  and the fire did not precede the armed time. `getSMAuditEvents` gained an explicit page
  size — the default 20-item page silently truncated the history one of them reasons about.
  ([#460](https://github.com/cyoda/cyoda-go/issues/460))

- **A late compute-node reply no longer leaves a dangling gRPC dispatch
  entry.** `internal/grpc/dispatch.go` removed a pending request from its
  tracking map only via `CompleteRequest`/`FailAllPending`, so the
  `ctx.Done()` timeout arm, the `time.After` timeout arm, and a `Send`
  failure all abandoned their request without cleaning up its map entry — a
  bounded per-request leak, hottest on a reachable write deadline. All three
  paths now run through one deferred cleanup.
  ([#379](https://github.com/cyoda/cyoda-go/issues/379))

- **SQLite's message batch-delete no longer fails outright on a large id
  list.** `MessageStore.DeleteBatch` built one `IN (?,…)` clause for the
  whole list and broke on SQLite's bound-variable limit (32766 in the
  `ncruces/go-sqlite3` driver's wasm build). It now chunks the `IN` list at a
  size well under that limit; message delete was already documented as
  non-transactional, so the chunking is not user-visible beyond no longer
  failing.
  ([#379](https://github.com/cyoda/cyoda-go/issues/379))

- **An async search job whose owning node crashed no longer stays `RUNNING`
  forever with stale partial results.** Nothing previously reclaimed an
  orphaned job — the reaper only ever removed *terminal* jobs past their
  TTL. A background reaper now claims any `RUNNING` job whose heartbeat has
  gone silent for `CYODA_SEARCH_JOB_STALE_AFTER` and marks it `FAILED` with
  a safe generic message. This milestone's disposition fails the job
  outright rather than re-executing it elsewhere in the cluster (a
  re-execution follow-up is tracked separately); the important behavior
  change is that a crashed node's async jobs now reach a terminal state at
  all.

- **An async search job's results are no longer subject to a torn write
  from two nodes believing they both own it.** Every job now carries a
  claim epoch: `Heartbeat`, streamed result saves, and the terminal status
  write are all fenced against it, so an executor that was reaped and later
  recovers has its next write rejected instead of silently corrupting a
  result set another node has since taken over.

- **`GET /entity/{entityId}/changes` no longer returns an unstable order
  for two versions sharing the same timestamp.** The sort was
  timestamp-only; entries with an identical timestamp could reorder between
  otherwise-identical requests. Newest-first is now tie-broken by version
  number descending, which is stable.

- **A tombstone's `hasEntity` in the changes/audit response is now
  consistent across storage backends.** It was derived from "is the
  returned entity payload non-nil," which some backends left non-nil on a
  DELETED row and others did not; `hasEntity` is now the canonical,
  change-type-derived `Deleted` flag, so a delete's history entry reports
  the same `hasEntity` value regardless of which backend served it.

- **A repeated unknown sort field now costs one authoritative schema read,
  not one per request.** `resolveSortKeys` refreshes a `DATA` sort key
  absent from the cached schema exactly once before refusing it (mirroring
  the condition-path bound issue #77 established), but it never consulted
  the field-path negative cache that bound already applies to, so a
  serially repeated bogus sort key paid a full `RefreshAndGet` — an
  authoritative model-store read plus a full schema re-parse, which also
  repopulates the shared model-descriptor cache — on every single request.
  It now routes through the same `PathValidationCache` a condition path
  uses, bounding it per `(tenant, model, path)`.

- **Translating a condition tree no longer re-desugars every subtree at
  every level.** `spi.ConditionToFilter` desugars the whole tree once, but
  `groupToFilter` recursed back through `ConditionToFilter` for each child,
  re-running the desugar pass on that child's already-desugared subtree —
  O(n·depth) instead of O(n), measured at ~36× for 500 leaves at depth 250.
  `internal/match.Prepare`'s `prepareGroup` had the identical defect. Both
  now recurse into a desugar-free dispatch instead.

- **Three permissive defaults on an unreachable parse error are now
  fail-closed.** `rejectSubscript` (group-by/aggregate-field/sort-path
  subscript rejection) and `pathHasWildcard` (pushdown-safety wildcard
  detection), in each of `plugins/memory`, `plugins/sqlite` and
  `plugins/postgres`, defaulted to the permissive outcome — accept, or
  "not a wildcard" (pushable) — when `spi.ParseFilterPath` failed on their
  input. Every call site validates the path first, so this was unreachable
  in practice, but the default direction violated
  `.claude/rules/correctness-over-availability.md`: a dependency (a
  successful parse) a correct "no subscript" / "not pushable" answer
  requires now fails the check instead of being treated as satisfying it.

- sqlite: `Begin` now waits for an in-flight commit's flush before flooring its
  snapshot time, so a transaction begun mid-commit cannot miss rows a commit
  it is ordered after has already claimed.
- sqlite: a direct (non-transactional) write holds the same commit gate, from
  the moment it stamps its submit time until its rows are committed. It
  previously stamped and committed outside the gate, so a `Begin` in between
  could floor a snapshot at or past that submit time while the row was still
  invisible to the connection the in-transaction reads use.
- sqlite and memory: `CompareAndSave` after a same-transaction `Delete` returns
  a conflict on every backend (memory and sqlite previously resurrected the
  entity at commit); `Save` after `Delete` clears the delete's attribution too.
- sqlite and memory: a compare-and-save after a same-transaction save compares
  against the transaction's own version on every backend. The buffered
  own-write is the transaction's current version of the entity, so the expected
  transaction ID is compared against it, not against the committed row it
  supersedes: an expected ID naming the buffered version matches and the save
  proceeds, and only a stale expected ID — the committed version's — conflicts.
  Memory and sqlite compared against the committed row instead, letting a stale
  expected ID through (silently discarding the buffered version) while
  rejecting a joined callback's update of an entity created earlier in the same
  transaction. Postgres already answered this way, its compare reading the
  transaction's own connection. One workflow path changes with it on memory and
  sqlite: a `COMMIT_BEFORE_DISPATCH` processor that writes the cascade-anchor
  entity itself inside the dispatch transaction — a pattern the processor
  contract already forbids — now fails the transition with a conflict instead
  of having its write silently overwritten by the engine's apply-result.
- sqlite: in-transaction `Iterate`, `GetPage`, `Count`, `CountByState` and
  `DeleteAll` no longer materialise the model's merged view — one overlay
  cursor serves them all, and counts read no payload bytes.
- memory: `Search` no longer copies every entity's payload before filtering;
  in-transaction `Iterate` records the read-set per yield instead of the whole
  model at open; in-transaction `Count`, `CountByState` and `DeleteAll` walk
  the same pointer snapshot rather than building a merged copy of the model;
  grouped stats records nothing in a transaction, matching sqlite and postgres.
  `GetAll` and `GetPage` also refuse a committed transaction's context, the
  guard sqlite already carried on every in-transaction entry point.
- **Conformance pins the whole `TrackingRead` read-set contract, on both
  filter-taking read entry points.** A tracking read records the rows it hands
  back and only those, records nothing when the flag is unset, and records
  nothing for a point-in-time read either way. The `spitest` case that gated
  the flag before seeded a single entity and iterated with a match-all filter,
  where "scanned" and "yielded" are the same set, so it passed identically
  whether a backend recorded per yield or per scanned row — blind to the
  distinction it existed to pin. The replacements seed two committed entities
  and select exactly one, under two predicate shapes so that a backend which
  translates the predicate into storage is not the only thing being tested,
  and they pin both directions: a concurrent write to the yielded row aborts
  the tracking transaction, a concurrent write to the excluded row does not.
  In-transaction `Search` carried the same flag with no conformance coverage
  at all, and now runs the same cases. Out-of-tree storage plugins that record
  per scanned row, ignore the flag, or record a point-in-time read fail
  conformance on their next dependency update.
- **postgres: text comparisons (`<`, `>`, `<=`, `>=`, `BETWEEN`,
  `BETWEEN_INCLUSIVE`) now compare with `COLLATE "C"`, matching the ordering
  the search kernel and `ORDER BY` already use.** On a database whose default
  collation is not byte order (an ICU or non-`C` locale collation), a text
  range query can now return a different — correct — set of rows than before:
  the comparison and the ordering agree on what "between" means.

## [0.8.3] — 2026-07-27

### Added

- **Scheduled state transitions now fire automatically.** A transition
  carrying `schedule: {delayMs, timeoutMs}` fires `delayMs` after the entity
  enters its source state, via a durable per-backend `ScheduledTask` store
  (memory/sqlite/postgres) armed and cancelled atomically with the entity
  write. A cluster coordinator (lowest-live-node-ID, pluggable) scans due
  tasks and distributes them (round-robin, pluggable) to a fire-and-forget
  peer RPC; the firing node re-reads the task and entity as a guard before
  acting, so a stale or superseded task is a silent no-op. The transition's
  criterion is evaluated **once** at fire time — `false` declines the
  transition (the entity stays put, not retried); a lateness grace band
  separates expiry (`timeoutMs` exceeded, dropped unfired) from firing so
  clock skew across nodes cannot produce a contradictory expire-and-fire.
  Any entity write that leaves the entity in the same state (including a
  routine data update or self-loop) resets the timer. Explicitly firing a
  scheduled transition by name still returns `400 TRANSITION_NOT_FOUND`
  (reworded: "is scheduled and fires automatically; it is not manually
  fireable"). New audit events: `SCHEDULED_TRANSITION_ARM`/`FIRE`/`EXPIRE`/`CANCEL`.
  New env vars: `CYODA_SCHEDULER_ENABLED`, `CYODA_SCHEDULER_SCAN_INTERVAL`,
  `CYODA_SCHEDULER_BATCH_SIZE`, `CYODA_SCHEDULER_DISTRIBUTION`,
  `CYODA_SCHEDULER_COORDINATOR`, `CYODA_SCHEDULER_REDISPATCH_BACKOFF`,
  `CYODA_SCHEDULER_EXPIRY_GRACE`.
  ([#251](https://github.com/cyoda/cyoda-go/issues/251))

  **Per-entity firing time via a `schedule.function` compute-node callout.**
  A scheduled transition's `schedule` may now carry `function` instead of a
  static `delayMs` — mutually exclusive with it — naming a compute node
  (routed by `calculationNodesTags`, same conventions as an externalized
  processor/criterion) that computes the firing time per entity at arm time.
  The callout returns a `resultKind: "Schedule"` result shaped
  `{fireAt|fireAfterMs, expireAt?|expireAfterMs?}` (absolute epoch-ms or
  relative), resolved into the same `scheduledTime`/`timeoutMs` a static
  `delayMs` schedule would populate. A resolved expiry at or before the
  resolved fire time is **born expired**: the transition is never armed, any
  prior scheduling for it is cancelled, and a `SCHEDULED_TRANSITION_EXPIRE`
  audit event is recorded directly — the entity write still succeeds. A
  malformed or wrong-kind result rejects the entity write with the new
  `500 SCHEDULE_FUNCTION_INVALID_RESULT`; the compute node being unreachable,
  disconnected, or timing out surfaces the retryable `503`s below instead —
  fail-closed either way, never a silent skip. Additive workflow schema
  change: the workflow schema moves to **1.3** and every existing 1.1/1.2
  payload remains valid (dual-shape). New error code:
  `SCHEDULE_FUNCTION_INVALID_RESULT` (500). Contract note: because a
  `function` schedule carries no `delayMs`, `TransitionScheduleDto.delayMs`
  is no longer a `required` property — consumers of the workflow-**export**
  response (`GET …/workflow/export`) must treat `delayMs` as optional on a
  1.3+ schedule (a pre-1.3 exported workflow always has it). This is an
  intentional, schema-version-gated contract change, allowlisted in the
  oasdiff breaking-change gate.
  ([#419](https://github.com/cyoda/cyoda-go/issues/419))

  **Uniform compute-infra `503`s across processor/criterion/function
  callouts.** `NO_COMPUTE_MEMBER_FOR_TAG`, `DISPATCH_TIMEOUT`,
  `DISPATCH_FORWARD_FAILED`, and `COMPUTE_MEMBER_DISCONNECTED` now surface
  as retryable `503` uniformly regardless of which of the three callout
  kinds triggered the dispatch — previously some of these paths
  (e.g. no matching compute member) fell through to a misleading
  `400 WORKFLOW_FAILED`. No new error codes.
  ([#251](https://github.com/cyoda/cyoda-go/issues/251))

- **Follow-on workflow actions are attributed to the originating principal.**
  A cascaded write (a processor reacting to a user's transition and writing
  other entities) and a scheduled fire were previously recorded as the compute
  service account and a fake `"scheduler"` user respectively, losing the human
  who caused them. Attribution and authorization are now separate: a follow-on
  is **executed** with system/service authority but **attributed** to the
  principal captured server-side when it was created — the transaction's origin
  for a cascade (propagated through every joined write, including a cross-node
  proxied join), the durable `ArmedBy` on the scheduled task for a timer fire.
  Origin is platform-set only; no request field or worker input can change it.
  Principals now carry an explicit kind (`user`/`service`/`system`) instead of
  being sniffed from `ROLE_M2M`. `GET /entity/{entityId}/changes` gains
  `attributedKind` and `executedBy: {id, kind}` per change; `user` is unchanged
  for existing consumers, and rows written before this change omit the two new
  fields entirely rather than emitting `null`. New env var
  `CYODA_IAM_MOCK_KIND` (default `user`) sets the principal kind in mock mode.
  New compute-node SDK helper `api/grpc/authctx` exposes `Type`/`ID`/`Roles`
  plus `Require(ce, role)`, a fail-closed role gate. See the `authtype` wire
  change under **Changed**.
  ([#430](https://github.com/cyoda/cyoda-go/issues/430))

- **Bounded-search failures now surface as `400`, not `500`** — a storage backend
  (`Searcher` or grouped-stats aggregator) that detects a matched result set
  exceeding its configured cap now returns `400 SEARCH_RESULT_LIMIT`; one whose
  non-indexable residual scan exceeds the backend's row budget now returns
  `400 SCAN_BUDGET_EXHAUSTED` — both previously surfaced as an opaque `500`
  ticket on every transport. sqlite raises `SCAN_BUDGET_EXHAUSTED` on direct
  search today; the commercial backend's index-driven searcher is expected to
  raise `SEARCH_RESULT_LIMIT`. New error code: `SCAN_BUDGET_EXHAUSTED` (400).
  ([#433](https://github.com/cyoda/cyoda-go/issues/433))

- **Tx-aware search pushdown + `trackingRead`** — an in-transaction search no
  longer falls back to a full `GetAll` scan plus in-memory filtering; the
  plugin-level `Searcher` now honours the active transaction directly,
  read-your-own-writes correct against the transaction's own uncommitted
  writes, with no full-model materialisation (memory/sqlite overlay the
  transaction buffer on the committed stream; postgres runs the query
  natively on its own `pgx.Tx`). A new optional `trackingRead` boolean
  (default `false`) on the synchronous search endpoints (HTTP
  `POST /api/search/direct/{entityName}/{modelVersion}` and the gRPC
  `Search` RPC) opts a search into recording its **returned** entities into
  the transaction's read-set, so a concurrent write to one of them aborts
  the transaction at commit — entity-level, same as `GetAll`, still no
  phantom-write-skew protection. Default behaviour (`trackingRead=false`)
  is a plain snapshot read that records nothing, a lighter-weight read-set
  footprint than before. See `docs/CONSISTENCY.md` §3c for the updated fence
  guidance. Async search does not expose the flag (it runs detached, outside
  any transaction). No new error codes.
  ([#420](https://github.com/cyoda/cyoda-go/issues/420))

- **Criterion stoppage reason** — a criteria compute node's `EntityCriteriaCalculationResponse`
  may now carry an optional `reason` string on `matches: false`, explaining why a passage was
  blocked. A manual explicit transition rejected by its criterion appends the reason to the
  `400 WORKFLOW_FAILED` detail (`transition "<name>" criterion not matched: <reason>`) — the
  guaranteed, backend-independent surface. For the automated-cascade and workflow-selection
  paths, the reason is additionally recorded durably on the state-machine audit trail:
  `TRANSITION_NOT_MATCH_CRITERION`'s `data` carries `{workflowName, transition, criterion, reason}`
  and `WORKFLOW_SKIP`'s carries `{workflowName, reason}`. A manual rejection's own audit event is
  not forced durable (it rolls back with the no-op transaction, same as before). Reason is capped
  at 2 KiB; an omitted reason defaults to `"criterion did not match"`. No new error codes.
  ([#413](https://github.com/cyoda/cyoda-go/issues/413))

- **Polymorphic temporal type detection** — the schema classifier now recognises
  `LOCAL_DATE`, `LOCAL_DATE_TIME`, `LOCAL_TIME`, `ZONED_DATE_TIME`, `YEAR`, and
  `YEAR_MONTH` instead of classifying every temporal string as `STRING`, and the
  simple-view exporter reports them. Beyond classification fidelity this is what
  lets a backend build range indexes on temporal fields. Ships as part of the
  shared type-directed kernel (see **Changed**).
  ([#137](https://github.com/cyoda/cyoda-go/issues/137))

- **Storage plugins can contribute `cyoda help` topics.** `help.RegisterOverlay(fs.FS)`
  lets a plugin hand its embedded `content/` tree to the help loader from `init()`,
  mirroring the existing SPI storage-factory registration pattern; the binary now
  builds its tree from the OSS content plus every registered overlay. Topics at
  fresh paths are added; collisions follow the loader's existing "later wins" plus
  `see_also` union semantics, and front-matter validation applies identically to
  overlay content. OSS-only behaviour is unchanged when no overlay is registered.
  ([#439](https://github.com/cyoda/cyoda-go/issues/439))

- **`cyoda help config all` and two new config subtopics.** `config all` prints
  every `CYODA_*` variable as a table (`--format=json` for the machine-consumable
  form; HTTP `GET /help/config/all` always returns JSON), assembled at request
  time from a root-side registry plus each registered plugin's SPI
  `DescribablePlugin.ConfigVars()` — so an out-of-tree backend's variables appear
  with no root import. New `config.cluster` and `config.scheduler` subtopics give
  the cluster/dispatch and scheduler variables first-class discoverability instead
  of prose in the parent topic. A completeness test asserts the registry covers
  every `CYODA_*` variable scanned from the root and in-tree plugin sources, and a
  default-drift test binds each registry default to `DefaultConfig()`.
  ([#395](https://github.com/cyoda/cyoda-go/issues/395))

- **gRPC entity PATCH documented, with an event-type parity guard** — the `grpc`
  help topic's entity-management event-type catalogue was missing
  `EntityPatchRequest` (and the model-management list was missing
  `EntityModelSetUniqueKeysRequest`) even though both are registered and tested,
  making them invisible to every downstream consumer of the help artefacts. Both
  are now documented, and a parity test pins the catalogue against the registered
  event-type constants so it cannot drift again. Documentation only — no runtime
  change. ([#401](https://github.com/cyoda/cyoda-go/issues/401))

### Changed

- **Direct search is bounded-or-fail on every backend (breaking).** A synchronous
  search whose matched set exceeds the effective `limit` now returns
  `400 SEARCH_RESULT_LIMIT` instead of silently truncating to the first `limit`
  results. The default when `limit` is omitted is unchanged at 1000, so a query
  matching more than 1000 entities that previously returned a truncated page now
  fails. Narrow the condition, raise `limit` (maximum 10000), or use async
  search, which snapshots and pages the full result set. Ordered top-N
  (`sort` + a small `limit`) is no longer available on the synchronous path —
  async search covers it. `limit=0`, which previously yielded an *unbounded*
  synchronous search, is now rejected with `400 BAD_REQUEST`; gRPC rejects
  `limit < 1` for the same reason. SPI-side this is a breaking change:
  `Searcher.Search` must fail rather than truncate, `MergePage` is renamed
  `MergeBounded` (drops its `offset` parameter), and `SearchOptions.Offset` is
  removed outright. See `docs/cloud-parity/direct-search-bounded-or-fail.md`.
  ([#437](https://github.com/cyoda/cyoda-go/issues/437))

- **Search/criteria predicate evaluation is now type-directed and same-type
  only**, aligning cyoda-go with Cyoda Cloud's evaluation model (see
  `cyoda help predicates`, `docs/cloud-parity/operator-semantics.md`).
  Observable changes:
  - Comparison is same-type: an operand is parsed against the field's
    declared type(s), so a numeric-looking string and a JSON number are
    treated identically; there is no cross-type coincidental match.
  - Numbers compare via precise arbitrary-precision types, replacing the
    prior `float64`-based coercion (correct beyond 2^53).
  - `LIKE` is now an anchored, escaped glob (`%`/`_`/`\`-escape, whole-string,
    case-sensitive) on every backend — SQL `LIKE` is no longer wildcard-neutered.
  - Data-field temporal comparison is lit up (six subtypes with resolution
    upscale/downscale), subsuming the earlier temporal-search work; meta-field
    temporal (`creationDate`/`lastUpdateTime`) now also accepts a coarser
    operand (e.g. a bare year) and upscales it, relaxing the prior
    offset-mandatory rule.
  - Validation is parse-based: a `400` is returned only when the operand
    parses into none of the field's declared types. This replaces the
    previous value-type-assignability check, so some requests that used to
    400 now succeed (and vice versa) — see `errors.CONDITION_TYPE_MISMATCH`.
  - Negative operators (`NOT_EQUAL`, `NOT_CONTAINS`, `INOT_*`, ...) on an
    absent or `null` field now evaluate to **non-match** (previously matched
    via `!positive`).
  - `BETWEEN_INCLUSIVE` is fixed: it previously fell through to a regex
    evaluation on `Searcher`-backed stores instead of an inclusive range check.
  - A field observed as both an object and a bare scalar is now searchable
    via its scalar type; a scalar operator against a pure-container (object)
    path now rejects `400 INVALID_FIELD_PATH` instead of silently returning
    an empty result.
  - `IS_CHANGED`/`IS_UNCHANGED` remain unimplemented — not search predicates.

  Structurally, the two Go leaf-comparison implementations (`internal/match` and
  `spi.MatchFilter`) now delegate to one shared kernel in the SPI, so the
  fallback and pushdown paths cannot drift; the SQL planners mirror it and stay
  guarded by the cross-backend parity suite.
  ([#431](https://github.com/cyoda/cyoda-go/issues/431))

- **Processor `config.attachEntity` now defaults to `true`.** A processor whose
  `config` omits `attachEntity` is imported with `attachEntity: true`, so the
  full entity payload is attached to its calculation request — matching
  `schedule.function` and the criterion `function` callout, which already
  default to `true`. Set `attachEntity: false` explicitly to opt out. Existing
  workflows that omit the field and re-import (e.g. export → import) will start
  attaching the entity payload; compute nodes that ignore the payload are
  unaffected.
  ([#421](https://github.com/cyoda/cyoda-go/issues/421))

- **CloudEvent `authtype` values are now `user`/`service`/`system` (breaking).**
  The Auth Context extension attribute previously emitted `user` or
  `service_account`, inferred by sniffing `ROLE_M2M`; it is now driven by the
  originating principal's explicit kind. `service_account` is retired. The
  attribute is always present and faithful — an unset or unrecognized kind fails
  the callout dispatch rather than emitting a normalized value. Compute nodes
  switching on the old string must be updated.
  ([#430](https://github.com/cyoda/cyoda-go/issues/430))

### Fixed

- **Conditional delete forwards a classified 4xx from its delete-selection
  search** instead of surfacing an opaque `500`.
  ([#437](https://github.com/cyoda/cyoda-go/issues/437))

- **Direct search now applies the documented default limit** — omitting `limit`
  on `POST /api/search/direct/{entityName}/{modelVersion}` (and the gRPC
  `EntitySearchCollection`) now caps results at the documented default of 1000
  on every storage backend; previously this default was applied only on the
  `GetAll`+match fallback branch, while the `Searcher` pushdown branch used by
  all three OSS backends (memory/sqlite/postgres) treated an omitted limit as
  unbounded, returning the entire matched set.
  ([#432](https://github.com/cyoda/cyoda-go/issues/432))

- **`creationDate`/`lastUpdateTime` meta filters now compare chronologically, not
  lexically** — search conditions and workflow criteria on these fields compare
  values as floored epoch-milliseconds (consistent across memory/sqlite/postgres),
  not as raw RFC3339 strings, so results no longer depend on incidental
  lexical-vs-temporal ordering agreement. Both fields now accept only comparison
  operators (`EQUALS`/`NOT_EQUAL`/`GREATER_THAN`/`LESS_THAN`/`GREATER_OR_EQUAL`/
  `LESS_OR_EQUAL`/`BETWEEN`/`IS_NULL`/`NOT_NULL`) with offset-bearing RFC3339
  operands; a string/pattern operator or a non-RFC3339 operand is rejected
  `400 CONDITION_TYPE_MISMATCH`, and an unknown meta filter field is rejected
  `400 INVALID_FIELD_PATH`. (The offset-mandatory rule was subsequently relaxed
  by the type-directed kernel — see **Changed**.)
  ([#423](https://github.com/cyoda/cyoda-go/issues/423))

- **Depth-2 nested joined cascade no longer deadlocks the transaction** — when a
  joined compute-node callback ran a transition whose own SYNC processor drove a
  *further* joined write on the same transaction `T` (a 2-deep same-transaction
  cascade), the third-level write blocked on the per-transaction gate the
  second-level callback still held while parked in its processor dispatch. The
  transaction hung for the full 30 s dispatch timeout and then failed
  `WORKFLOW_FAILED`, forcing callers to break the join (run the inner transition
  in its own transaction) and sacrifice cross-entity atomicity. The per-tx gate
  is now **released across every external dispatch** (every processor mode —
  SYNC / ASYNC_SAME_TX / ASYNC_NEW_TX — and FUNCTION criterion call-out) and
  re-acquired before the buffer is touched again —
  generalising the owner-side H3 invariant ("never hold the gate across the
  engine's dispatch") to every joined callback. The dispatch window touches no
  local buffer and is the one place a descendant callback can re-enter, so the
  release is safe for concurrent same-tx siblings. Covers both HTTP and gRPC entry
  points (both funnel through the same entity handler).
  ([#410](https://github.com/cyoda/cyoda-go/issues/410))

- **Compute-node callback transaction-join now covers the gRPC search RPCs** — a
  processor/criteria callback that presented a valid `tx-token` on `EntitySearch` /
  `EntitySearchCollection` had the token silently ignored: the joining
  `txRouteInterceptor` was wired only for the write RPCs (`EntityManage` /
  `EntityManageCollection`), so a callback's searches ran unjoined against
  last-committed state while its writes joined the originating transaction `T`.
  Read-your-own-writes was therefore asymmetric — a processor could not search for
  entities it created or transitioned earlier in the same still-open transaction
  (silent stale results, no error). The interceptor now routes the search RPCs
  through the same join / peer-forward path: a local-owner token joins `T` for the
  read; a peer-owner token forwards the search to the owner (B→A), mirroring the
  write path. Routing/join failures on a search return the search-shaped error
  envelope (`EntityResponse`, `Success=false`) rather than a raw gRPC status, and
  a token-less search is unchanged (no join). The HTTP entity API already joined
  reads (route-agnostic `X-Tx-Token` middleware) and was unaffected.
  ([#402](https://github.com/cyoda/cyoda-go/issues/402))

- **gRPC server no longer echoes member keep-alives** — the streaming receive loop
  replied with a keep-alive to every inbound member keep-alive while also sending
  its own on a 10 s ticker. Against a client that likewise echoes, this produced a
  delay-free feedback loop that pinned both the server and the compute node at
  ~100% CPU indefinitely, with no INFO-level log output. An inbound keep-alive is
  now liveness-only (`UpdateLastSeen`), removing the storm class regardless of
  client behaviour. ([#417](https://github.com/cyoda/cyoda-go/issues/417))

- **Malformed criterion regexes are rejected at workflow import** — a
  `MATCHES_PATTERN` criterion carrying a non-compiling pattern (e.g. `"["`)
  imported successfully and then errored on every evaluation of that transition.
  Import validation now compiles each pattern with the exact call the evaluator
  uses, so the failure surfaces at registration as `400 VALIDATION_FAILED`
  instead of at runtime. No schema-version bump: a non-compiling regex was never
  a working criterion, so no valid config is newly rejected. Eval-time behaviour
  is untouched. ([#425](https://github.com/cyoda/cyoda-go/issues/425))

- **Boolean search conditions on postgres no longer 500** — a `simple` search
  condition comparing a JSON path to a boolean (`{"operatorType":"EQUALS","value":true}`)
  returned `500 SERVER_ERROR` (`unable to encode true into text format for text (OID 25):
  cannot find encode plan`) on the postgres backend. The query planner bound a raw Go
  `bool` against the text-typed `doc->>'path'` extraction, which pgx cannot encode; the
  operand is now rendered as its text form (`"true"`/`"false"`), matching the lexicographic
  text comparison already used for strings and the memory/sqlite backends. Affected normal
  searches and grouped-stats queries alike (shared query planner); memory and sqlite were
  never affected. ([#399](https://github.com/cyoda/cyoda-go/issues/399))

### Security

- Bumped `google.golang.org/grpc` `v1.81.1` → `v1.82.1` (HIGH). The grouped
  Dependabot proposal stopped at `v1.82.0` and would have left the advisory open.

- Bumped `github.com/getkin/kin-openapi` `v0.142.0` → `v0.144.0` for
  GHSA-r277-6w6q-xmqw and GHSA-jpcw-4wr7-c3vq (CRITICAL, fail-open auth bypass).
  The advisories are in `openapi3filter`, which cyoda-go uses only in the E2E
  conformance validator; the shipped binary uses kin-openapi's `openapi3` for
  spec parsing (help topic tags, the Scalar docs page) and never for request
  authentication. Dependabot proposed `v0.142.0`, short of the fix.

- Bumped `github.com/oapi-codegen/oapi-codegen/v2` `v2.7.0` → `v2.7.1` (LOW) and
  regenerated `api/generated.go`.

- Cleared every open CodeQL finding. Two were genuine bugs: a path traversal via
  a caller-supplied message id reaching `os.Remove` in the memory plugin's
  message store, and a typed-nil-in-interface guard that could never fire,
  marshalling a dangling `$ref` to `"null"` in the help renderer. Also fixed
  silent `int32` truncation with a swallowed parse error and two overflow-prone
  size hints. `go/log-injection` (49 sites) is excluded in
  `.github/codeql-config.yml` with a test pinning the rationale: `slog`'s
  `TextHandler` quotes injected newlines, so the protection is a property of the
  handler rather than of each call site.
  ([#449](https://github.com/cyoda/cyoda-go/issues/449),
  [#450](https://github.com/cyoda/cyoda-go/issues/450))

## [0.8.2] — 2026-07-08

### Added

- **Entity partial-update (PATCH / RFC 7386 merge patch)** — `PATCH /api/entity/{format}/{entityId}`
  and `PATCH /api/entity/{format}/{entityId}/{transition}` apply a sparse JSON patch to the stored
  payload with RFC 7386 merge semantics (non-null key overwrites, explicit `null` deletes, omitted
  key untouched), closing the data-loss footgun where `PUT`'s wholesale-replace silently destroyed
  omitted fields. JSON-only (`XML` ⇒ `415`); `application/merge-patch+json` is implemented,
  `application/json-patch+json` (RFC 6902) returns `501`. `If-Match` is **required** (the merge is
  relative to the base the caller read): absent ⇒ `428 PRECONDITION_REQUIRED`, stale ⇒ `412`. The
  merged result is validated strictly against the model schema — PATCH never extends the model,
  even in an extend-permitting mode. Under a named transition the merge is applied first, then the
  transition's processors run on the merged state. New error codes: `PRECONDITION_REQUIRED` (428),
  `UNSUPPORTED_MEDIA_TYPE` (415).
  ([#341](https://github.com/cyoda/cyoda-go/issues/341))

- **Renderer annotations on processors & criteria** — the engine-ignored `annotations` bag now
  extends to the two workflow elements that lacked it: processors carry an embedded `annotations`
  object, and criteria carry a sibling `criterionAnnotations` object on the workflow and on each
  transition (the criterion tree round-trips verbatim and is never parsed to attach metadata). Two
  well-known optional keys — `displayName`, `description` — are documented uniformly across all
  five element types (workflow, state, transition, processor, criterion) for renderer and
  condition-builder use. Object-only, capped at 64 KB per field, stored and re-emitted compacted,
  never interpreted by the engine; processor annotations are stripped before dispatch and never
  reach compute members. Additive schema change: the workflow schema moves to **1.2** and every
  existing 1.1 payload remains valid (dual-shape). No new error codes.
  ([#384](https://github.com/cyoda/cyoda-go/issues/384))

- **Composite unique keys** — entity models can declare one or more composite unique keys via
  `PUT /model/{entityName}/{modelVersion}/unique-keys` (UNLOCKED models only). Each key is an
  ordered set of scalar field paths; uniqueness is scoped to `(tenant, model, version)` live
  entities. All-or-nothing null rule: all fields null or absent ⇒ exempt; partial ⇒
  `422 INVALID_UNIQUE_KEY`; all present ⇒ enforced on create and update. String comparison is
  byte-exact (case-sensitive, no normalization). Soft-delete frees the value-set.
  Supported by memory, sqlite, and postgres; the commercial backend returns
  `422 COMPOSITE_KEY_UNSUPPORTED` until its own support lands.
  New error codes: `UNIQUE_VIOLATION` (409), `INVALID_UNIQUE_KEY` (422),
  `COMPOSITE_KEY_UNSUPPORTED` (422), `INVALID_UNIQUE_KEY_DEFINITION` (422).

- **Search result sorting** — both search endpoints (`POST /api/search/direct/{entityName}/{modelVersion}`
  and the async variant `POST /api/search/async/{entityName}/{modelVersion}`) now accept one or more
  `sort` query parameters (HTTP) or a structured
  `orderBy` array (gRPC) to control result order. HTTP grammar: `[@]path[:asc|desc]` — bare
  dotted path for scalar data fields; `@`-prefixed name for meta fields (`state`, `creationDate`,
  `lastUpdateTime`, `transitionForLatestSave`, `transactionId`, `id`). Ordering is canonical
  across all backends: Text (byte order), Numeric (IEEE-754 double), Bool (`false < true`),
  Temporal (ms-floored chronological for meta date fields). Absent/null values sort last;
  `entity_id` is always the final tiebreaker. Unsortable, array, or unknown paths return
  `400 INVALID_FIELD_PATH`. Sort key count is capped at `CYODA_SEARCH_MAX_SORT_KEYS`
  (default `16`). New SPI field: `OrderSpec.Kind OrderKind` (enum: `OrderText`, `OrderNumeric`,
  `OrderBool`, `OrderTemporal`); ships with `cyoda-go-spi v0.8.2`.

- **Compute-node callback transaction-join** — processor and criteria-evaluation
  callbacks from a compute node now join the originating workflow transaction
  (`T`) rather than running in a standalone transaction. The engine mints a
  signed HMAC tx-token `{NodeID, TxRef}` before each dispatch and attaches it
  to the outbound CloudEvent as the `cyodatxtoken` extension attribute. Compute
  nodes echo the token on callbacks (`X-Tx-Token` HTTP header / `tx-token` gRPC
  metadata); the receiving node verifies the HMAC and routes the callback to the
  owner — local `Join` when owner is self, HTTP reverse proxy or gRPC EntityManage
  B→A forward otherwise. Callbacks see the cascade's uncommitted writes; callback
  acks are provisional until `T` commits. `ASYNC_NEW_TX` callbacks join `T` via a
  savepoint so writes are discarded on processor failure without aborting the
  cascade. An absent token causes the callback to run standalone (`Begin`), which
  is the normal behaviour for `COMMIT_BEFORE_DISPATCH` with
  `startNewTxOnDispatch=false`. New env vars: `CYODA_TX_TOKEN_TTL` (token
  validity, default `90s`), `CYODA_GRPC_NODE_ADDR` (gRPC address advertised in
  tokens for B→A forwarding), `CYODA_COMPUTE_HTTP_BASE` (base URL for
  compute-test-client HTTP callbacks).

- **Conditional `deleteEntities`** — `DELETE /api/entity/{entityName}/{modelVersion}` now honours
  an `AbstractConditionDto` request body, deleting only matching entities (empty body ⇒ all).
  `verbose=true` returns the deleted ids; `numberOfEntitites` (matched) and
  `numberOfEntititesRemoved` (removed) are reported separately. Closes a data-loss defect where
  the condition was ignored and the whole model was wiped. New error code `INVALID_CONDITION` (400).

- **`getAllEntities` point-in-time** — the model-scoped list read honours `pointInTime`, returning
  entities as-at the supplied time and stamping `meta.pointInTime`.

- **OpenAPI error-code conformance** — the E2E conformance validator now enforces documented
  error codes (`errorCode` string granularity) for the entity endpoints, in addition to response
  shapes.

- **Config-conditional `501` documented** — 21 IAM-gated operations (OIDC providers, JWT
  keypairs, trusted keys, M2M clients) now declare `501 NOT_IMPLEMENTED` in the spec when
  `CYODA_IAM_MODE ≠ jwt`. The 5 trusted-key ops additionally declare `404 FEATURE_DISABLED`
  when `CYODA_IAM_TRUSTED_KEY_REGISTRATION_ENABLED=false` (default off); the `501` is only
  reached when that feature is enabled and IAM ≠ jwt.

- **`getTechnicalUserToken` spec completions** — `client_credentials` grant type, `405
  method_not_allowed` on non-POST requests, and `server_error` / `method_not_allowed` error
  enum values are now declared in the spec.

### Changed

- **`DELETE /model/{entityName}/{modelVersion}` now enforces the documented
  UNLOCKED precondition** — deleting a `LOCKED` model returns `409
  MODEL_ALREADY_LOCKED` (previously the lock state was ignored). Unlock the model
  first. The `409 MODEL_HAS_ENTITIES` guard is unchanged.

- **Entity `meta` is typed-but-open** — `Envelope.meta` mirrors the canonical `EntityMetadata`
  (typed properties, never sealed); the obsolete `previousTransition` field is removed.

- **`listOidcProviders.activeOnly` retyped to boolean** — standard truthy values
  (`1`, `true`, `TRUE`, `t`) now correctly filter active-only results; unparseable
  values such as `?activeOnly=yes` return `400` instead of silently meaning false.

- **`changeType` spelling** — entity change records now use the canonical `CREATE/UPDATE/DELETE`
  across HTTP, gRPC, and the OpenAPI schema (HTTP previously emitted `CREATED/UPDATED/DELETED`).

- **gRPC entity `meta`** — now includes `modelKey` (and `pointInTime` when as-at), matching HTTP.

- Tightened the `create`/`createCollection` request-body schemas to their real shapes; documented
  unique-key `409`/`422` codes and reverse-chronological change ordering on the entity endpoints.

- PostgreSQL search now pushes supported predicates into SQL (JSONB `->>`
  extraction, numeric/range/string comparisons) instead of loading every entity
  of a model and filtering them in memory. Non-pushable operators (regex,
  case-insensitive) are post-filtered while rows stream, and `LIMIT`/`OFFSET`
  are pushed into SQL when no residual remains. This is a constant-factor win —
  no full-result wire transfer, no decode of every document, filtering and
  pagination done in the database — not a JSON-path-index speedup; adding
  indexes on queried paths remains a separate operational step. SQLite already
  did this; the memory backend keeps filtering in memory by design.
  ([#37](https://github.com/cyoda/cyoda-go/issues/37))

- **Unknown model → `404 MODEL_NOT_FOUND` (uniform)** — all model-scoped read
  operations (`getAllEntities`, `getEntityStatisticsForModel`,
  `getEntityStatisticsByStateForModel`, `searchEntities`, `submitAsyncSearchJob`,
  `queryGroupedEntityStatisticsForModel`) now return `404 MODEL_NOT_FOUND` when
  the requested model is not registered for the calling tenant. Previously these
  paths returned empty results silently; the ad-hoc `UNKNOWN_MODEL` code used by
  grouped-stats is retired.

- **`searchEntities` limit enforcement** — `limit > 10000` is now rejected with
  `400 BAD_REQUEST` across synchronous search (HTTP), gRPC direct search, and
  async search submission. Previously the spec documented this as a silent clamp.

- **`searchEntities` content type** — the synchronous search endpoint responds
  with `application/x-ndjson` only; the previously-listed `application/json`
  variant is removed from the contract.

- **`listOidcProviders` fictional `403` removed** — the `403` response was never
  emitted by the server (the endpoint is auth-only, not admin-only); the spec entry
  is removed.

- **Edge-message request metadata field renamed `meta-data` → `metaData`** — the
  `POST /api/message/new/{subject}` request envelope now carries its optional metadata map
  under `metaData` (camelCase), symmetric with the `getMessage` response and consistent with
  the rest of the API's JSON naming. The former kebab-case `meta-data` key is no longer honored;
  its contents are ignored. Breaking input change, shipped in a patch because edge messages have
  no known consumers. A new `cyoda help messages` topic documents the full edge-message API.
  ([#386](https://github.com/cyoda/cyoda-go/issues/386))

### Removed

- **`pointInTime` param on `getAsyncSearchResults`** — the point-in-time is
  fixed at job submission; the param was a no-op and is removed from the contract.

- **`timeoutMillis` param and `408` on `searchEntities`** — these were fictional
  contract surface not backed by an implementation; both are removed. Actual
  per-request timeout support is tracked separately.

- **Fictional time-based-UUID `400` on `getStateMachineFinishedEvent`** — any
  valid UUID is accepted; the fictional constraint is removed from the spec.

### Fixed

- **OIDC / admin op error envelope** — the 7 OIDC provider ops and
  `searchEntityAuditEvents` now declare `application/problem+json` `ProblemDetail`
  errors in the spec, matching the server. `getTechnicalUserToken` retains the
  RFC-6749 flat OAuth shape (`{error, error_description}`).

- **`registerOidcProvider` duplicate returns `409`** — duplicate provider
  registration now returns `409 OIDC_PROVIDER_DUPLICATE` (was `400`). The `400`
  path remains for validation failures (`OIDC_SSRF_BLOCKED`, `OIDC_INVALID_TENANT`,
  malformed body).

- **`ProblemDetailDto` schema consolidated** — the structural duplicate is removed;
  the 9 async-search error responses now reference the canonical `ProblemDetail`
  schema.

- **`getStateMachineFinishedEvent` error envelope** — error responses now use
  `application/problem+json` (`ProblemDetail`), matching the rest of the API.

- **`getAsyncSearchResults` documented default page size** — corrected from 10
  to 1000 in the spec; the implementation was already using 1000.

- Point-in-time ("as at T") reads now apply one canonical rule across all
  storage engines and read paths: inclusive of the requested instant (`<=`),
  compared at native precision, with no millisecond round-up. Previously the
  memory engine and the SQL `GetAsAt`/`GetAllAsAt` paths rounded the requested
  time up to the next millisecond (over-including later same-millisecond
  versions), and sqlite used a strict `<` bound — so different backends, and
  different read paths within one backend, could disagree at sub-millisecond
  boundaries. ([#349](https://github.com/cyoda/cyoda-go/issues/349))

### Security

- Bumped the Go toolchain `go 1.26.4` → `go 1.26.5` (root + all three plugin
  modules and `go.work`) to clear govulncheck advisory GO-2026-5856, a reachable
  `crypto/tls` vulnerability in the Go standard library fixed in go1.26.5.

- Bumped the indirect `github.com/yuin/goldmark` dependency `v1.7.13` → `v1.7.17`
  to clear govulncheck advisory GO-2026-5320 (XSS in goldmark HTML rendering,
  reached via `glamour` in the `cyoda help` renderer). The renderer only formats
  first-party help content embedded in the binary, so the advisory was not
  reachable with attacker-controlled input; the bump keeps the security scan clean.

## [0.8.1] — 2026-06-23

> No `v0.8.0` release. The `cyoda-go-spi v0.8.0` tag was poisoned by a premature
> tag on the Go module proxy and abandoned in favour of `v0.8.1` (see
> [COMPATIBILITY.md](./COMPATIBILITY.md)). To keep the binary aligned with the
> SPI it pins, `cyoda-go` skips `v0.8.0` too — `v0.8.1` is the first v0.8.x
> binary release. No functionality differs from what `v0.8.0` would have shipped.

### Added

- Optional `annotations` JSON-object field on workflows, states, and transitions — arbitrary client-owned metadata, stored and round-tripped (compacted) but never interpreted by the engine. Object-only, capped at 64 KB per field.
- New error code `WORKFLOW_SCHEMA_VERSION_UNSUPPORTED` (`400`).
- New help topic `workflows.schema-version` documenting the wire-format contract.
- New help action `cyoda help workflows schema-version versions` emitting the supported-version manifest as JSON.
- HTTP help-action mirror: `GET /help/<topic>/<action>` now reachable for every registered action (`grpc proto/json`, `openapi json/yaml/tags`, `cloudevents json`, `workflows.schema-version versions`) with declared `Content-Type`.
- OIDC provider per-tenant registry with 7 REST endpoints under `/oauth/oidc/providers` (register, list, get, update, invalidate, reactivate, delete, reload). Closes [#284](https://github.com/cyoda/cyoda-go/issues/284).
- Chained multi-issuer JWT validator: `JWKSValidator` (local issuer) first, `OIDCValidator` (registered OIDC providers) second — per ADR 0002 decision D3.
- Per-provider configurable fields: `issuers` (accepted `iss` values), `expectedAudiences`, `rolesClaim` (overrides the global default per-provider).
- Cluster broadcast for OIDC cache eviction: when a provider record is mutated or reloaded, a fire-and-forget message on `oidc-providers.invalidate` evicts the JWKS cache on every peer node — consistent with the model-cache invalidation pattern (single topic, no ACK required per ADR 0002 D7).
- 6 new env vars: `CYODA_OIDC_REQUIRE_HTTPS`, `CYODA_OIDC_CONNECT_TIMEOUT_MS`, `CYODA_OIDC_SOCKET_TIMEOUT_MS`, `CYODA_OIDC_CONNECTION_REQUEST_TIMEOUT_MS`, `CYODA_OIDC_ALLOW_PRIVATE_NETWORKS`, `CYODA_OIDC_ROLES_CLAIM`.
- 4 new error codes: `OIDC_PROVIDER_DUPLICATE`, `OIDC_PROVIDER_NOT_FOUND`, `OIDC_PROVIDER_INACTIVE`, `OIDC_SSRF_BLOCKED`. (5 additional error codes are wire-stubbed for future bearer-auth translation.)
- ADR 0002 — Federated Identity Provider Architecture (`docs/adr/0002-federated-identity-provider-architecture.md`).
- `/oauth/keys/keypair/*` and `/oauth/keys/trusted/*` — 10 admin endpoints now conform to the OpenAPI surface via chi-routed adapters in `internal/domain/account/`. ([#281](https://github.com/cyoda/cyoda-go/issues/281), sub-issue of [#194](https://github.com/cyoda/cyoda-go/issues/194))
- `/clients` OpenAPI surface — `GET /clients`, `POST /clients`, `DELETE /clients/{clientId}`, `PUT /clients/{clientId}/secret`. M2M client management is now reachable at the spec-conformant paths with the spec-conformant DTOs.
- 6 new error codes: `FEATURE_DISABLED`, `KEY_OWNED_BY_DIFFERENT_TENANT`, `KEYPAIR_NOT_FOUND`, `TRUSTED_KEY_CAP_REACHED`, `UNSUPPORTED_ALGORITHM`, `UNSUPPORTED_KEY_TYPE`.
- Error code `M2M_CLIENT_NOT_FOUND` (HTTP 404) emitted by the `/clients` admin operations on unknown or cross-tenant `clientId`.
- 5 new env vars: `CYODA_IAM_TRUSTED_KEY_REGISTRATION_ENABLED`, `CYODA_IAM_TRUSTED_KEY_MAX_PER_TENANT`, `CYODA_IAM_TRUSTED_KEY_MAX_VALIDITY_DAYS`, `CYODA_IAM_TRUSTED_KEY_MAX_JWK_PROPERTIES`, `CYODA_IAM_KEYPAIR_DEFAULT_VALIDITY_DAYS`. Plus `CYODA_JWT_BOOTSTRAP_AUDIENCE`.
- `CYODA_IAM_M2M_ADMIN_ROLE_ENABLED` env (default `false`) gates the `withAdminRole=true` query parameter on `POST /clients`. When off the request returns `404` with error code `FEATURE_DISABLED`.

### Changed

- **Cross-tenant OIDC routing is now deterministic and safe.** When two tenants register the same `wellKnownConfigUri` (same physical IdP), tokens are no longer routed non-deterministically via Go's randomized map iteration. Resolution now uses a two-layer disambiguation: (1) audience-based routing — if the JWT's `aud` claim uniquely matches one tenant's `ExpectedAudiences`, that provider is selected; (2) if no unique audience match exists (both providers have empty or overlapping `ExpectedAudiences`), the token is rejected with `401 UNAUTHORIZED` (`ErrAmbiguousProvider`). Operators sharing an IdP across tenants MUST set distinct `expectedAudiences` on each registration. A `WARN` log (`oidc.cross_tenant_audience_overlap`) is emitted at Register-time when audience overlap is detected. ([#284](https://github.com/cyoda/cyoda-go/issues/284))
- **OIDC pinned `issuers` are now enforced at discovery-fetch time.** When a provider's `issuers` list is non-empty, the discovery document's `issuer` field must match one of the pinned values; a mismatch refuses to install the provider source (logged at `WARN` with SHA-256 hashes of the issuer values, never raw strings) and the provider remains in the Phase-2-pending state until the admin reconciles. This is defence-in-depth: the runtime `issMatches` already enforces the pin at token-resolution time, but enforcing it at fetch time prevents the registry from caching an attacker-controlled `discoveryDoc.Issuer` value that could be silently trusted by future diagnostics or metrics code. ([#284](https://github.com/cyoda/cyoda-go/issues/284))
- OIDC provider registration now requires the calling tenant to be UUID-shaped.
  Bootstrap deployments using the literal `default-tenant` string for
  `CYODA_BOOTSTRAP_TENANT_ID` must migrate to a real tenant UUID before
  registering OIDC providers. Returns `400 BAD_REQUEST` with code
  `OIDC_INVALID_TENANT` otherwise.
- Seven `/oauth/oidc/providers/*` endpoints previously returned `501 NOT_IMPLEMENTED`; they now return real responses. Clients that special-cased the 501 status on these paths should update their error handling.
- Legacy `/oauth/keys/` prefix mux entry removed from `app/app.go`; chi router now owns all `/oauth/keys/*` paths.
- JWKS endpoint (`/.well-known/jwks.json`) now publishes grace-period-invalidated keys until their `validTo` passes.
- `KVTrustedKeyStore` KV-key encoding within the `trusted-keys` namespace changed from `<kid>` to `<tenantID>:<kid>`. Tenant isolation is now enforced at the storage layer.
- Trusted-key per-tenant cap counts only currently-valid keys (matches Cyoda Cloud).
- `withAdminRole` query parameter on `POST /clients` tightened from `string` to `boolean` in `api/openapi.yaml`. This is a deliberate divergence from the upstream Cyoda Cloud OpenAPI declaration.
- `auth.M2MClient.TenantID` promoted from `string` to `spi.TenantID`. `M2MClient` now carries `CreatedAt` and `UpdatedAt` timestamps.
- Workflow import (`POST /model/{entityName}/{modelVersion}/workflow/import`) now rejects structurally broken workflows with `400 VALIDATION_FAILED` instead of accepting them and degrading silently at runtime. New rules: empty workflow name, duplicate workflow names within a single request, empty `initialState`, `initialState` not declared in `states`, empty state-map key, transition `next` not declared in `states`, empty or duplicate transition names within a state, empty processor name, workflow / state / transition / processor name length > 256 chars, and unknown `executionMode` values. OpenAPI schema updated with matching `minLength: 1` + `maxLength: 256` on identifier fields and `propertyNames` on the `states` map. See ⚠️ Breaking changes below. ([#255](https://github.com/cyoda/cyoda-go/issues/255))
- Workflow import (`POST /model/{entityName}/{modelVersion}/workflow/import`) now honours an explicit `"active": false` on each incoming `WorkflowDefinition`. The handler previously force-overrode every incoming `active` to `true`; it now defaults to `true` only when the field is absent (or explicitly `null`) and passes explicit `true` / `false` through unchanged. This restores export → REPLACE re-import idempotency and lets operators stage inactive workflows. See ⚠️ Breaking changes below. ([#256](https://github.com/cyoda/cyoda-go/issues/256))
- Workflow engine: substitution of the embedded default workflow now emits a `slog.Warn` line in addition to the existing response-body warning. Log fields: `pkg=workflow`, `tenant`, `entityName`, `modelVersion`, `entityId`, `reason` ∈ {`no_workflows_imported`, `no_criterion_matched`}. The body warning text is corrected per cause — `"no workflows imported for model — using default workflow"` for the cold paths in `Execute` / `ManualTransition` / `Loopback`, `"no imported workflow matched entity — using default workflow"` for `selectWorkflow`. Operators driving large fleets can now detect models silently running on the embedded default. ([#256](https://github.com/cyoda/cyoda-go/issues/256))
- Workflow import (`POST /model/{entityName}/{modelVersion}/workflow/import`) now decodes the request body with `DisallowUnknownFields`. Unknown fields — at the top level *or* nested in the workflow / state / transition / processor sub-shapes — are rejected with `400 BAD_REQUEST` and the offending field name surfaced in the response detail (Go's decoder emits `json: unknown field "X"`). Typos like `"transitionn"` for `"transitions"` no longer silently import as a no-op. See ⚠️ Breaking changes below. The broader `DisallowUnknownFields` sweep across entity / cluster / auth boundaries remains in [#145](https://github.com/cyoda/cyoda-go/issues/145). ([#264](https://github.com/cyoda/cyoda-go/issues/264))

### Removed

- Private `/account/m2m*` HTTP surface and its `internal/auth/m2m.go` handler. M2M client management is exclusively at `/clients` going forward. `/account/m2m*` was never OpenAPI-declared.
- `501 NOT_IMPLEMENTED` response declarations on `listTechnicalUsers`, `createTechnicalUser`, `deleteTechnicalUser`, `resetTechnicalUserSecret`, `getTechnicalUserToken` in `api/openapi.yaml`.

### ⚠️ Breaking changes

- **Reactivate semantics changed.** `POST /oauth/keys/keypair/{keyId}/reactivate` and `POST /oauth/keys/trusted/{keyId}/reactivate` now require a `ReactivateKeyRequestDto` body with `validTo > now` (and `> validFrom` if supplied). Previously these endpoints had no request body. Cyoda Cloud's behaviour of clearing `validTo` to nil (zombie key) is intentionally not adopted; see [#281](https://github.com/cyoda/cyoda-go/issues/281) spec for rationale.
- **Trusted-key registration is disabled by default.** Set `CYODA_IAM_TRUSTED_KEY_REGISTRATION_ENABLED=true` to enable. Customers using `/oauth/keys/trusted/*` through the legacy mux must opt in.
- **Bootstrap signing key now has finite validity.** Defaults to 365 days (configurable via `CYODA_IAM_KEYPAIR_DEFAULT_VALIDITY_DAYS`). Long-running deployments must rotate before expiry; the startup banner emits a `WARN` if the active key expires within 30 days.
- **Algorithm scope.** cyoda-go v0.8.0 signs and verifies `RS256` only. The OpenAPI declares the full enum (`RS*`, `PS*`, `ES*`, `EdDSA`); non-`RS256` values are rejected with `400 UNSUPPORTED_ALGORITHM`. Trusted-key registration accepts only `kty=RSA` JWKs (`kty=EC`/`OKP` rejected with `400 UNSUPPORTED_KEY_TYPE`). v0.8.1 follow-up tracks multi-algorithm + non-RSA `kty` support.
- **Workflow-import structural validation tightened.** Imports that previously succeeded with structurally broken shapes (typo'd `executionMode`, empty/dangling `initialState`, transitions pointing at undeclared states, duplicate workflow names within a request, duplicate transition names within a state, empty workflow / state / transition / processor names, identifiers longer than 256 characters) now fail with `400 VALIDATION_FAILED`. These new H4/H6 structural rules apply to the **incoming request only** — existing stored workflows are not retroactively re-validated against them, so an in-place upgrade does not invalidate previously-imported configurations. The pre-existing cycle-detection and `startNewTxOnDispatch` flag-coherence checks continue to run against the merged result and so still catch regressions in stored workflows, preserving pre-v0.8.0 semantics for those specific invariants. ([#255](https://github.com/cyoda/cyoda-go/issues/255))
- **Workflow-import `active` field is no longer force-overridden.** Previously, every incoming workflow's `active` was unconditionally set to `true`, so a client sending `"active": false` was silently re-activated. The handler now passes explicit `true` / `false` through unchanged and only defaults to `true` when the field is absent. Clients that were relying on the force-override (knowingly or not) to coerce inactive workflows to active on import must update their payloads to send `"active": true` explicitly (or omit the field). ([#256](https://github.com/cyoda/cyoda-go/issues/256))
- **Workflow-import `workflows: []` is rejected in `REPLACE` / `ACTIVATE` modes.** Previously these modes accepted an empty workflows array, silently wiping or deactivating all stored workflows for the model and falling back to the embedded default at runtime — HTTP 200 hid the destruction. Both modes now return `400 VALIDATION_FAILED` with detail `"empty workflows array not allowed in REPLACE/ACTIVATE mode — use MERGE if you intended a no-op"`. The `workflows` key being absent entirely is equivalent to `[]` under JSON unmarshal semantics and is rejected the same way. `MERGE` with an empty array remains a legitimate no-op. ([#256](https://github.com/cyoda/cyoda-go/issues/256))
- **Workflow-import body is strict-decoded.** The `POST /model/{entityName}/{modelVersion}/workflow/import` handler now rejects any unknown JSON field anywhere in the import-request body — at the top level, on a workflow, on a state, on a transition, on a processor, or on a processor's `config` — with `400 BAD_REQUEST`. The handler also rejects trailing JSON content after the request object (a body like `{...valid request...}{junk}`), which `json.Decoder.Decode` would otherwise silently drop. Clients that previously relied on the silent-drop behaviour (e.g. sending forward-compat extras intended for a future cyoda-cloud version, or with typo'd field names) must clean their payloads before upgrading. The trade-off is intentional: typos like `"transitionn"` for `"transitions"` used to import as a no-op workflow with zero transitions, hiding the configuration error from operators. The response detail names the offending field verbatim so the fix is trivial. ([#264](https://github.com/cyoda/cyoda-go/issues/264))
- **Workflow-import `version` field is now strictly validated** as semver `MAJOR.MINOR`, and v0.8.0 bumps the supported set from `1.0` to `1.1`. Previously accepted values like `"1"` are rejected with `400 WORKFLOW_SCHEMA_VERSION_UNSUPPORTED`. `"1.0"` (the schema shipped on `release/v0.7.x`) is also rejected — v0.8.0's import surface adds enough strictness (structural validation #255, active semantics #256, asyncResult/crossover rejection #261, retryPolicy enum #262, strict-decoder #264, scheduled-transition shape) that staying on `1.0` would conflate two distinct contracts. v0.7.x clients must regenerate workflow payloads against `"1.1"`. Authoritative supported set: `GET /help/workflows/schema-version/versions` or `cyoda help workflows schema-version versions`. Bump rules and per-version notes: `docs/workflow-schema-versioning.md`.

### Fixed

- **Workflow audit-log `desc` preview is rune-aware.** The `truncateForLog` helper used by the workflow-import audit logger previously measured byte length and sliced byte offsets, splitting multi-byte UTF-8 characters (CJK, emoji, accented Latin) mid-codepoint and emitting invalid UTF-8 into the audit log. The helper now counts runes and cuts on rune boundaries, matching its documented contract. The cap is renamed `descLogPreviewRunes` to remove the bytes-vs-runes ambiguity. Surfaced by the [#264](https://github.com/cyoda/cyoda-go/issues/264) security review.
- **Workflow cycle-detection error reporting is deterministic.** `validateWorkflowLoops` previously iterated `wf.States` in Go map order, so a workflow with two or more disjoint unguarded automated cycles reported a different cycle path per run. The detector now sorts state names before iteration so the lexicographically-first cycle is reported. Surfaced by the [#264](https://github.com/cyoda/cyoda-go/issues/264) security review.

### Known limitations

- **Runtime-issued signing keypairs are lost on process restart.** The bootstrap key survives (its KID is deterministic per PEM). Persistent signing-key storage is tracked in a v0.8.x follow-up.
- **Pre-v0.8.0 KV trusted-key entries are orphaned.** Within the `trusted-keys` namespace, entries are now keyed `<tenantID>:<kid>` (was bare `<kid>`). v0.8.0 does not query the old shape; affected entries are left in place but not loaded. Operators must re-register affected keys. To audit, look for entries in the `trusted-keys` namespace whose key contains no `:` separator (the exact query depends on the KV backend; for the SQLite plugin: `SELECT key FROM kv_store WHERE namespace='trusted-keys' AND key NOT LIKE '%:%'`).
- **v0.8.0 → pre-v0.8.0 rollback hazard.** Trusted keys created under v0.8.0 are visible to pre-v0.8.0 binaries as mangled-kid entries (`<tenantID>:<kid>` treated as the kid). Purge out-of-band before rollback if visibility matters.
- **M2M clients created via `POST /clients` are held in-memory by the default `InMemoryM2MClientStore` and do not survive a server restart.** Customers running with the in-memory IAM mode must re-create their clients on every restart. A persistence follow-up tracking storage-SPI backing is on the roadmap; see the v0.8.0 milestone discussion.

### Dependencies

- Routine minor/patch dependency maintenance across the root and plugin modules: OpenTelemetry 1.43 → 1.44 (SDK, metric, trace, exporters, contrib), `jackc/pgx/v5` 5.9 → 5.10, `golang.org/x/crypto` 0.52 → 0.53, `getkin/kin-openapi` 0.139 → 0.140, `oapi-codegen/runtime` 1.4.1 → 1.4.2, `testcontainers-go` postgres 0.42 → 0.43, `ncruces/go-sqlite3` 0.34 → 0.35, and assorted `golang.org/x` updates.

---

## [0.7.0] — 2026-05-05

This release reconciles the OpenAPI spec with the actual server (#21,
breaking — see below), adds API-wide CORS, hardens the supply chain
with cosign keyless signatures on archives + checksums, closes a
suite of locking-discipline and tenant-isolation gaps across the
plugins, and ships a new chart docs surface for Gateway API operators.
18 issues closed in this milestone.

### ⚠️ Breaking changes (wire format)

The OpenAPI spec at `api/openapi.yaml` has been reconciled with the actual server wire format across all 81 declared operations. Clients generated from the pre-0.7.0 spec will be incorrect for the endpoints listed below — regenerate clients against `v0.7.0`'s `api/openapi.yaml` (or fetch via `cyoda help openapi yaml`).

**Server response shape changes:**

- **`GET /message/{messageId}` (`getMessage`)** — `content` field is now embedded JSON, not a JSON-encoded string. Wire was `"content": "{\"x\":1}"`; now `"content": {"x":1}`. Clients that did `JSON.parse(content)` must consume `content` directly.
- **Stub error code (account/IAM/OIDC/OAuth-keys ops)** — `errorCode` value in 501 responses changed from `"BAD_REQUEST"` to `"NOT_IMPLEMENTED"`. Pairs correctly with the HTTP status now.
- **`getStateMachineFinishedEvent`** — response now includes `microsTime` field (additive; non-breaking unless client strict-rejects unknown fields).

**Spec declaration changes (server unchanged but client codegen will differ):**

- All 4xx/5xx responses on entity ops, workflow export/import, and shared `components.responses.*` fragments now declare `Content-Type: application/problem+json` (RFC 9457). Server has always emitted this; spec was wrong.
- `getEntityChangesMetadata.changeType` enum corrected from `[CREATE, UPDATE, DELETE]` to `[CREATED, UPDATED, DELETED]`.
- `EntityTransactionResponse.entityIds` declared as `array<string>` (UUIDs), not `array<object>`.
- `getOneEntity` response declares the `Envelope` named schema `{type, data, meta}` instead of loose `type:object`.
- 7 malformed `type:array + sibling $ref` sites in the spec corrected to well-formed `type:array, items:{ $ref:... }` (`create`, `createCollection`, `updateCollection`, `getEntityChangesMetadata`, 3 statistics variants, `getAvailableEntityModels`).
- `messaging.deleteMessage` declares `MessageDeleteResponse` (`{entityIds: array<string>}`) instead of `EntityTransactionResponse` (no `transactionId` was ever emitted by the server).
- `messaging.deleteMessages` and `newMessage` declare `array<EntityTransactionResponse>` (was `type:string`, which never matched the server).
- 22 IAM/OAuth/OIDC/account stub endpoints declare `501 Not Implemented` per the design's deferred-implementation policy. Real implementation is tracked in #194. Clients generated from the pre-0.7.0 spec for these endpoints will be wrong.
- `basicAuth` security scheme declared (was referenced but never declared).

### Added

#### API + observability
- **`COMMIT_BEFORE_DISPATCH` processor execution mode** ([#27](https://github.com/cyoda/cyoda-go/issues/27)) — per-processor saga semantics for long-running cascades. Marking a processor with `executionMode: COMMIT_BEFORE_DISPATCH` (CBD) tells the engine to commit `TX_pre` before the processor runs and start `TX_post` for follow-on work, breaking the all-or-nothing dependency between the cascade-entry transaction and external dispatch. Engine surface gains `EngineResult.FinalCtx` / `FinalTxID` / `Segmented` so callers can commit the engine's final segment instead of the original (already-committed for CBD) entry transaction. New engine entry-points `ManualTransitionWithIfMatch` / `LoopbackWithIfMatch` plumb the caller's `If-Match` expected-txID via a single-shot context slot and apply `CompareAndSave` instead of `Save` at the FIRST CBD segment-flush, so a stale precondition aborts BEFORE any external dispatch fires (spec §4.1).
- **Per-item `ifMatch` on `PUT /api/entity/{format}` (bulk update)** ([#228](https://github.com/cyoda/cyoda-go/issues/228)) — same cross-request optimistic-concurrency precondition the single-item PUT endpoints support via `If-Match`, scoped per item on the bulk endpoint. Routing mirrors single `UpdateEntity`'s post-#27 flow: for CBD cascades the engine consumes the precondition at the first segment-flush; for non-segmenting cascades the handler applies `CompareAndSave` post-engine. Per-item `ENTITY_MODIFIED` conflicts are isolated to a new optional per-chunk `failed[]` array — the chunk still commits its remaining successful items rather than rolling everything back. Other per-item failures (missing entity, validation, non-conflict engine errors) continue to roll the chunk back, matching the pre-#228 [#92](https://github.com/cyoda/cyoda-go/issues/92) contract. When every item in a chunk fails its precondition, the chunk still commits as a zero-write transaction so the surfaced `transactionId` remains meaningful for audit correlation. Wire-format additions on `EntityTransactionResponse`: optional `failed[]` with `{entityId, error: {code, message, itemIndex}}`. `failed` uses JSON `omitempty` — fully-successful chunks keep the pre-#228 shape unchanged.
- **`TRANSITION_ABORTED` audit event** ([#228](https://github.com/cyoda/cyoda-go/issues/228) reviewer S1) — whenever a stale `ifMatch` precondition rejects an in-flight transition (engine CBD first-segment flush or handler-side post-engine `CompareAndSave`), the engine emits a paired `TRANSITION_ABORTED` event into the state-machine audit log alongside the entry-side `STATE_MACHINE_START` so consumers see a self-consistent entry+abort sequence. Payload carries `{reason: "ENTITY_MODIFIED", transitionName, expectedTxId, actualTxId}`. Applies to single `UpdateEntity` stale-`If-Match` and to the new `UpdateEntityCollection` per-item-isolated path. New constant added to `StateMachineAuditEventDto.eventType` enum.
- **API-wide CORS support** ([#196](https://github.com/cyoda/cyoda-go/issues/196)). New CORS middleware at `internal/api/middleware/cors.go` wraps the entire handler chain. Loopback-by-default mode (`http(s)://localhost`, `127.0.0.1`, `[::1]` on any port) — zero-config dev ergonomics, secure-by-default in production. Wildcard requires explicit `CYODA_CORS_ALLOWED_ORIGINS=*` (with startup WARN). Allowlist mode for production. Master switch `CYODA_CORS_ENABLED`. `/_internal/*` excluded from CORS; cluster proxy strips `Origin` and `Access-Control-Request-*` headers on outbound peer-to-peer requests (defence-in-depth).
- **OpenAPI runtime conformance validator** (`internal/e2e/openapivalidator/`) — every E2E response is matched against the spec via `kin-openapi`. Drift fails the build. Documented in [ADR 0001](./docs/adr/0001-openapi-server-spec-conformance.md).
- **2 previously-undocumented customer endpoints declared in the spec:**
  - `getEntityTransitions` (GET `/entity/{entityId}/transitions`)
  - `fetchEntityTransitions` (GET `/platform-api/entity/fetch/transitions`)
- **7 new named schemas** in `components/schemas/`: `Envelope`, `EdgeMessagePayload`, `MessageDeleteResponse`, `MessageDeleteBatchResponse`, `TransitionNameList`, `WorkflowImportSuccessDto`, `AuditEvent` (oneOf+discriminator union for state-machine + entity-change + system audit events).
- **4 shared response fragments** in `components/responses/`: `Unauthorized`, `Forbidden`, `InternalServerError`, `NotImplemented`.

#### Supply chain
- **Cosign keyless signatures** on release archives and `SHA256SUMS` ([#47](https://github.com/cyoda/cyoda-go/issues/47)). Sigstore + GitHub Actions OIDC; signing identity bound to `release.yml@refs/tags/v…` (push-trigger only). `scripts/install.sh` auto-verifies when `cosign` is on PATH; opt-out via `CYODA_COSIGN_VERIFY=false`; force-fail-without-cosign via `CYODA_COSIGN_VERIFY=required`.
- **`install.sh` published as a release asset at a stable URL** ([#49](https://github.com/cyoda/cyoda-go/issues/49)). The canonical install URL is now `https://github.com/cyoda/cyoda-go/releases/latest/download/install.sh` — pinned per release, not a moving target on `main`.

#### SPI + cluster
- **`modelcache.CachingModelStore.SubscribeLocal`** ([#174](https://github.com/cyoda/cyoda-go/issues/174)) — in-process invalidation hook that fires for every model invalidation regardless of cluster topology. The path-validation cache wires through this so single-node and multi-node deployments alike react to schema changes immediately.
- **`fixtureutil.LaunchCyodaClusterAndComputeWithBinaries`** ([#157](https://github.com/cyoda/cyoda-go/issues/157)) — caller-supplied-binary variant of the cluster launcher, mirroring the single-node `…WithBinaries` symmetry. Out-of-tree backend plugins (e.g. `cyoda-go-cassandra`) can now drive the shared parity scenario suite against their own `cmd/cyoda` binary.
- **`AsRetryable()` fluent helper on `*AppError`** ([#140](https://github.com/cyoda/cyoda-go/issues/140)) — separates the (status, code, retryable) axes that were previously bundled into specialised `Conflict` / `RetryableConflict` constructors. Permits retryable 4xx with a specific dictionary code (previously unreachable). The deprecated constructors are removed; all callers migrated.

#### Documentation
- **Chart docs**: `deploy/helm/cyoda/docs/migrating-from-ingress.md` ([#57](https://github.com/cyoda/cyoda-go/issues/57)) — six-step Ingress2Gateway 1.0 walkthrough; `deploy/helm/cyoda/docs/gateway-api-policies.md` ([#58](https://github.com/cyoda/cyoda-go/issues/58)) — concrete `BackendTrafficPolicy` (rate limiting) and `SecurityPolicy` (JWT, CORS) YAML for Envoy Gateway, plus Cilium and Contour reference patterns.
- **Concurrency model** at `docs/CONCURRENCY.md` ([#199](https://github.com/cyoda/cyoda-go/issues/199) PR-C3) — per-node lock and state inventory, the SPI tx-state locking contract, cluster-routing failure modes; complements `docs/CONSISTENCY.md` (isolation contract) and `docs/ARCHITECTURE.md` (cluster routing).

### Fixed

#### API correctness
- **Collection endpoints now match the documented `transactionWindow` chunking + engine-routing contract** ([#227](https://github.com/cyoda/cyoda-go/issues/227)) — four pieces:
  - `CreateEntityCollection` now routes every item through the workflow engine. Pre-fix the handler hard-coded `State="CREATED"` and called `entityStore.SaveAll` directly, so the workflow's `initialState` was ignored, automated cascade transitions never fired during create, and no `STATE_MACHINE_*` audit events were emitted for collection-created entities. Now mirrors single `CreateEntity`'s engine flow per item.
  - `CreateCollection` and `UpdateCollection` handlers honor `transactionWindow` and chunk per the documented contract (default 100, max 1000, validated to (0, 1000]). Pre-fix `CreateCollection` ignored the param entirely and `UpdateCollection` rejected oversize batches with 400. Both now split the batch into chunks of size `window`, commit each chunk in its own transaction in commit order, and emit one `EntityTransactionResponse` element per committed chunk. Each chunk remains all-or-nothing internally, and chunks committed before any later failure stay durable.
  - Single-create endpoint `POST /api/entity/{format}/{entityName}/{modelVersion}` array-body path now chunks too. The handler auto-detects a JSON-array body and previously delegated the whole batch to `CreateEntityCollection` in one transaction, silently ignoring the advertised `transactionWindow` query param. It now applies the same chunking + per-chunk-array response shape as `CreateCollection`. Single-object (non-array) body behaviour is unchanged. Shared chunking primitive `Handler.runChunkedCreate` extracted so the wire contract lives in one place.
  - Wire format on partial-success: HTTP 200 with the per-chunk array, where the failed chunk appears as an `error` element carrying `{code, message, chunkIndex}` instead of `{transactionId, entityIds}`. The first-chunk-fail case (no durable progress) keeps the existing 4xx `application/problem+json` envelope. The `EntityTransactionResponse` schema is relaxed accordingly: `entityIds` is no longer required, and the optional `error` sub-object is declared.
- **`transactionTimeoutMillis` and `waitForConsistencyAfter` documented as Cloud-parity gaps** ([#227](https://github.com/cyoda/cyoda-go/issues/227)) — these query params on all five entity-mutation endpoints (single create, single update, single update-loopback, collection create, collection update) are advertised by the spec but not honored by the cyoda-go open-source storage plugins. Param descriptions now carry the same vendor-neutral "storage-engine-plugin dependent" caveat established in [#223](https://github.com/cyoda/cyoda-go/issues/223) for `asyncResult`/`crossoverToAsyncMs`. No Go code change; the params are still parsed-and-ignored.
- `GetOneEntity` now propagates the `transactionId` query parameter ([#150](https://github.com/cyoda/cyoda-go/issues/150)) — previously silently dropped, returning the latest entity instead of the at-tx snapshot. Bogus `transactionId` returns `ENTITY_NOT_FOUND@404` matching the dictionary contract (parity scenario `12_05` unblocked).
- `GetEntityChangesMetadata` now propagates `pointInTime` ([#152](https://github.com/cyoda/cyoda-go/issues/152)) — previously dropped; full history truncated to `timeOfChange ≤ pointInTime` as the dictionary requires.
- `messaging.GetMessage` content field — JSON-in-string defect (the original [#21](https://github.com/cyoda/cyoda-go/issues/21) confirmed defect for messaging).
- `messaging.NewMessage` — dead-code branch in `json.Compact` fallback removed; replaced with explicit invariant-broken 500.
- `audit.GetStateMachineFinishedEvent` — missing `microsTime` field added.
- `search.cancelAsyncSearch` 400 path — uses `WriteError` (proper Content-Type) instead of raw `WriteJSON`.
- `account` stub handlers — error code corrected to `NOT_IMPLEMENTED`.

#### Concurrency + tenant isolation
- **`tx.OpMu` locking discipline rolled out across `plugins/memory`** ([#176](https://github.com/cyoda/cyoda-go/issues/176)) — `Get`, `GetAll`, `Delete`, `DeleteAll`, `Exists`, `Count` now follow the `tx.OpMu.RLock()` + `defer tx.OpMu.RUnlock()` pattern that PR #153 established for `Save`/`CompareAndSave`. Six new race-conditional regression tests (one per method) green under `-race`.
- **`tx.OpMu` coverage gap on Savepoint/RollbackToSavepoint/Join** closed across the memory and sqlite plugins ([#199](https://github.com/cyoda/cyoda-go/issues/199) PR-A, PR-C1) and SPI v0.6.1 formalises the contract godoc + `.claude/rules/tx-state-locking.md` (PR-B).
- **Tenant-isolation hardening across plugin transaction-manager surfaces** ([#199](https://github.com/cyoda/cyoda-go/issues/199) PR-A, PR-C1, PR-C2) — every TM lifecycle method (`Commit`, `Rollback`, `Join`, `Savepoint`, `RollbackToSavepoint`, `ReleaseSavepoint`) on memory, sqlite, and postgres now verifies `uc.Tenant.ID == txState.tenantID` before any state mutation. Postgres was uniquely missing these checks despite RLS — RLS is row-level by design and does not extend to transaction-lifecycle commands.
- **Path-validation cache: single-node invalidation lost on schema-change** ([#174](https://github.com/cyoda/cyoda-go/issues/174)) — pre-fix the cache subscribed to the cluster broadcaster directly, so single-node deployments (where the broadcaster is nil) never received invalidations. Now wired through `modelcache.SubscribeLocal` so local mutations and gossip events alike reach the cache.
- **Path-validation cache: cross-tenant noisy-neighbor eviction** ([#175](https://github.com/cyoda/cyoda-go/issues/175)) — pre-fix a single global otter cache (10000 entries) allowed a flooding tenant to S3-FIFO-evict another tenant's entries. Restructured into per-`(tenant, ref)` bucket map of bounded otter caches. Cross-tenant flooding is contained to the attacker's own bucket.
- **Path-validation cache: bucket-map size cap with LRU eviction** ([#218](https://github.com/cyoda/cyoda-go/issues/218)) — bucket map now caps at 10000 buckets total with LRU eviction. Bounds memory under adversarial workloads (a tenant with model-creation privilege at scale).

#### Internal hygiene
- Pre-existing tag-list test stale entry (`CQL Execution Statistics` removed).
- Root `go.mod` / `go.sum` tidied after dependabot PR #180 bumped sqlite plugin deps without propagating to root (was breaking `Release smoke` and `per-module-hygiene` jobs on `main`).

### Refactored

- **`AppError` 4xx constructors** ([#140](https://github.com/cyoda/cyoda-go/issues/140)) — `Conflict()` and `RetryableConflict()` removed; replaced by `Operational(status, code, msg).AsRetryable()` chain. Wire shape unchanged at every existing call site; the change is purely API ergonomics.

### Process / Documentation

- ADR 0001 added: chose runtime validation via `kin-openapi` over compile-time strict typing (oapi-codegen strict-server, ogen, goa all evaluated).
- Conformance audit table at `docs/superpowers/audits/2026-04-29-openapi-conformance-audit.md` — one row per operationId, dispositioned with commit SHA. Carried forward as the starting point for future external-spec reconciliation work.
- Per-plugin tx-locking audit docs landed at `docs/audits/2026-05-{memory,sqlite,postgres}-plugin-tx-locking.md`.
- Issue [#194](https://github.com/cyoda/cyoda-go/issues/194) filed for the 22 stub-implemented IAM/OAuth/OIDC/account endpoints (deferred per the A+C policy of the OpenAPI conformance ADR).
- Issue [#200](https://github.com/cyoda/cyoda-go/issues/200) filed for SPI sentinel error types (rolled-back / closed / commit-in-progress) — deferred to v0.8.0.

### Versioning policy

`v0.6.x` is no longer maintained. No back-port branch exists. Consumers needing 0.6.x stability should pin to `v0.6.3`. If a concrete need emerges, open an issue and we'll consider branching `release/v0.6.x` from the `v0.6.3` tag.

---

## [0.6.3] — 2026-04-28 and earlier

For releases prior to 0.7.0, see the [Releases page](https://github.com/cyoda/cyoda-go/releases) and the git history. This is the first release with a maintained CHANGELOG.
