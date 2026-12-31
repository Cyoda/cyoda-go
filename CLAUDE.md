# Cyoda-Go

Lightweight, multi-node Go implementation of the Cyoda platform.
cyoda-go defines the API and integration contract; Cyoda Cloud aligns to it.

## Design Philosophy

**Correctness and consistency over availability.** When the two conflict,
cyoda-go fails closed: an operation that cannot be completed correctly is
rejected and rolled back — never committed partially, and never with a
substituted or fallback value standing in for the correct one. Do not weigh
availability as a reason to weaken an invariant, and do not propose
graceful-degradation fallbacks that return a wrong-but-available result. An
unavailable dependency a correct result requires (e.g. the compute node a
required Function/processor/criterion callout needs) fails the operation; it
does not downgrade it. See `.claude/rules/correctness-over-availability.md`.

## Development Gates

These are STOP-and-verify checkpoints. Do not proceed past a gate without completing it.

### Gate 1: TDD is mandatory
Do not write implementation code without a failing test driving it.
Use `superpowers:test-driven-development` skill for all feature and bugfix work.
See `.claude/rules/tdd.md` for what this project adds to it.

### Gate 2: E2E test coverage
When adding or changing user-facing behavior (API responses, workflow semantics, error codes),
add or update E2E tests in `internal/e2e/` to cover the change through the full HTTP stack.
E2E tests are self-contained: `TestMain` starts a PostgreSQL container via testcontainers-go
and an in-process `httptest.Server` with JWT auth — no external instance needed.
CI's `test` job runs the whole package on every PR push (see Gate 5). Locally, run the
tests you add or change: `go test -run 'TestFoo' ./internal/e2e/` (requires Docker). The whole
package takes ~10 min; leave it to CI. Do not add `-v`.
For API/gRPC features the bar is **full coverage** — happy path AND every documented
status/error code on a running backend, plus a cross-backend parity scenario for
backend-agnostic behavior. See `.claude/rules/test-coverage.md` (the spec's error table is
the checklist). `superpowers:brainstorming` and `superpowers:writing-plans` auto-inject these
gates via a `PreToolUse` hook (`.claude/hooks/inject-skill-gates.sh`).

### Gate 3: Security by default
Never log credentials, tokens, secrets, or signing keys at any level.
Every data path must be verified for tenant isolation — no cross-tenant leakage.
Validate input at system boundaries. Sanitize output — no stack traces or internals in responses.

### Gate 4: Documentation hygiene
When changing env vars, update the relevant `cmd/cyoda/help/content/config/*.md` help topic, `README.md`, and `DefaultConfig()` together.
When changing public interfaces or developer workflow, check `README.md` and `CONTRIBUTING.md`.
When bumping the `cyoda-go-spi` pin in `go.mod`, when tagging a `cyoda-go` binary release, when changing the chart `version:` / `appVersion:`, or when out-of-tree-plugin pin guidance changes, update `COMPATIBILITY.md` in the same change.
When changing the `WorkflowConfigurationDto` import surface — DTO shape, validation strictness, accepted-input set, exporter stamping behaviour — follow `docs/workflow-schema-versioning.md`: bump rules, tightening-release decision rubric (MINOR retirement vs dual-shape acceptance), and the required commit-time checks. The doc is the canonical place to record the rationale for each bump.

### Gate 5: Verify before claiming done
Use `superpowers:verification-before-completion` skill before claiming work is complete.

**Run tests pragmatically.** Run what can tell you something about the change in
hand, never a full suite as a matter of principle. A full run that nothing calls
for inflates the implementation time for very little gain. This is the one test
policy; every other place that names a test command follows it.

- **While working:** the one test you are driving, then the tests of the packages
  you touched, plus `go vet ./...`. `make test` (unit + cross-backend parity) when
  the change reaches across packages or storage backends, not after every step.
  A change of documents only needs no test run.
- **The full run belongs to the PR.** CI's `test` (root module, E2E included),
  `plugins`, `race` and `smoke` jobs run it on every push to a PR and to a
  release branch. Do not run `make test-full` or `make race` locally before or
  beside it. CI passes most of the time, and a CI failure is simply fixed and
  pushed again.
- **After a CI failure:** the narrowest run that shows it, fix, push.
- **A full local run needs a reason you can name**, such as a failure that shows
  only in the full run. "To be sure" and "before the push" are not reasons.
- **Collect small fixes into one push,** because each push costs a full CI run.
- **Subagents follow the same policy.** A task brief names the tests to run.
- **Done means CI green on the exact PR head.** Read the printed check list, not
  the exit code of `gh pr checks`. Do not claim work is done while any check —
  unit, integration, E2E, race — is failing. Say which tests ran; a raw
  `go test ./...` reports `ok` for suites that never ran.

The race target excludes `internal/e2e` (timeout-driven carve-out; rationale in
`.claude/rules/race-testing.md`), and CI runs the identical target.

### Gate 6: Continuous improvement — resolve, don't defer
We strive for continual improvement of code quality and progressively reduce
technical debt. When you spot an issue — dead code, an outdated comment, a
weakened invariant, a missed test, a stale TODO — **resolve it now via
red/green TDD within reason**, do not delegate it to "later". The default is
to fix; deferring requires a reason (out of scope, architectural decision
needs human input, would balloon the change beyond reviewability).

"Within reason" means:
- Bounded in scope: the fix is comprehensible alongside the work that surfaced it.
- Reversible: small commits, each with its own failing test.
- Doesn't bypass other gates: still TDD, still reviewed, still verified.

If the fix is structural, requires a design decision, or would significantly
expand the change, **stop and surface the choice to the human** rather than
silently leaving it broken. Recording a `TODO(...)` is the last resort, not
the first response.

### Gate 7: Cloud-parity — cyoda-go leads the contract
cyoda-go **defines** the API and integration contract; Cyoda Cloud follows it.
Any change to the integration contract (API shape, wire/error semantics, entity
or workflow behaviour Cloud mirrors) must be reconciled with cyoda-cloud and the
change logged in `docs/cloud-parity/` — one file per feature/behaviour.

## External Storage Plugins

The Cassandra storage plugin lives in a separate repository:
- Repo: https://github.com/cyoda/cyoda-go-cassandra
- Local checkout: `../cyoda-go-cassandra`

When doing cross-plugin work (changing the SPI, adding parity tests, modifying
shared contracts), verify the change does not break the Cassandra plugin. The
parity test registry (`e2e/parity/registry.go`) is picked up by all backends
including Cassandra — new parity tests will surface there on their next
dependency update.

A storage backend (memory/sqlite/postgres) diverging from the others on the same
contract is a bug to fix, not an "accepted divergence"; cross-backend parity tests
guard that consistency, they don't define behaviour.

## Go Conventions

- Go 1.27.5+. Use `log/slog` exclusively — never `log.Printf` or `fmt.Printf`.
- Manual dependency injection via constructors. No DI frameworks.
- Wrap errors with context: `fmt.Errorf("failed to X: %w", err)`.
- Use `uuid.UUID` type, not `string`, for UUIDs.
- Config via env vars with `CYODA_` prefix and sensible defaults.
- 4xx errors: full domain detail with error code. 5xx: generic message + ticket UUID.
- Deferred work: `// TODO(plan-reference): description`. Run `make todos` to list all.

## Workflow

### New feature
brainstorming → writing-plans → subagent-driven-development → verification-before-completion → requesting-code-review → cyoda-go-security-audit → PR/merge

### Bugfix
test-driven-development → verification-before-completion → requesting-code-review → cyoda-go-security-audit → PR/merge

### Receiving review feedback
receiving-code-review

The workflow skills are in the `superpowers:` namespace, except
`cyoda-go-security-audit`, which is this project's own skill
(`.claude/skills/cyoda-go-security-audit/`) — not the built-in `/security-review`.

The security audit is a gate, not a nicety, and the `security` CI job is a
scanner rather than a substitute for it. The skill checks Gate 3's rules on
every trust boundary the change touches.

Do not skip steps. Brainstorming prevents building the wrong thing.
TDD prevents shipping untested code. Verification prevents false "done" claims.
Review and security audit prevent defects reaching main.

**The review gates need a *fresh-context* reviewer, and this is a standing
request from the user to dispatch one.** `requesting-code-review` and the
brainstorming design review (`.claude/gates/gate-brainstorming.md`) both depend
on a reviewer that has not seen the working context; running them inline defeats
their purpose. Treat reaching either gate as the user having asked for a subagent
on that task — no need to ask again. If anything still prevents dispatching one,
**say so and stop — never drop the gate silently and mention it afterwards.**

## Common Commands

Plugin submodules (`plugins/memory`, `plugins/sqlite`, `plugins/postgres`)
each have their own `go.mod`; Go's `./...` recursion does **not** cross
module boundaries, so root-module commands miss them. `make test-full` is the
only target that covers the whole repo.

**Which run, and when, is Gate 5. For more than a few packages use the make
targets; do not hand-roll `go test ./...`.**
A raw `go test` cannot tell you that a suite did not run: a `TestMain` that
calls `os.Exit(0)` — how the parity suites and `internal/e2e` opt out of
`-short` — prints `ok  pkg  2.80s` with zero tests executed, which is
indistinguishable from a pass. The make targets pipe through
`scripts/testreport`, which fails the run when a required suite executed
nothing and prints failures verbatim instead of burying them in `-v` output.

- **Across packages: `make test`** — unit + cross-backend parity, ~115s cold and
  ~85s warm against the test cache; the warm floor is the parity suites
  re-executing, which they always do. Excludes
  `internal/e2e` and the plugin submodules, and says so when it runs.
- **Everything: `make test-full`** — root + all three plugin submodules,
  ~15 min. CI runs the same on every push, so it is not a local gate (Gate 5).
- Race detector (CI-parity scope): `make race` — `go test -race` on every
  package except `internal/e2e`; the same target CI runs. Local use is for
  debugging a race or reproducing a CI race failure, on the package concerned
  where that shows it. For race coverage on an E2E test, name the test:
  `go test -race -run 'TestFoo' ./internal/e2e/`.
- One package while iterating: `go test ./internal/domain/search/...` is fine
  and usually enough.

**Do not add `-count=1`.** The targets deliberately leave Go's test cache
enabled, so a re-run only re-executes packages whose inputs changed: measured
114s cold and 84s warm for `make test`, the warm figure being the parity suites
re-executing on every run. Forcing `-count=1` throws the rest away and
is the single easiest way to make verification slow again. Use it only when
you are specifically hunting a flake. The parity suites are the one exception,
and the make targets already run them uncached in their own invocation: their
fixtures build the server binary in a subprocess the test cache cannot see, so
a cached parity pass can be replayed over a server built from the old code.
- Coverage (root module): `go test -coverprofile=coverage.out ./...` — run
  inside each `plugins/*` for per-plugin coverage.

**Docker is a hard requirement for both tiers and there is no Docker-free
fallback.** `make preflight` checks that the daemon responds, that the probe
image is present, and that the VM disk can take a write — a full Docker disk
otherwise surfaces only as `container exited with code 1`. If pre-flight
fails, fix Docker and say so; do not report a suite as passed that did not run.

- Build: `go build -o bin/cyoda ./cmd/cyoda`
- Tidy: `go mod tidy`
- Vet (root module): `go vet ./...` — the `per-module-hygiene` CI job vets each plugin separately
