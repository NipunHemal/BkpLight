# M02 Encrypted Local Backups Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development for the remaining tasks, per the user's 2026-11-16 mode change. Steps use checkbox (`- [ ]`) syntax for tracking. Task 1 requires safe fixture access; Tasks 2-3 are complete. Do not start source adapters before their compatibility matrix is tested.

**Goal:** Produce bounded, encrypted local PostgreSQL and standalone MongoDB archives for selected databases while applications continue writing.

**Architecture:** Reuse the M01 daemon, private SQLite owner, strict YAML and supervised native-tool runner. Each database produces a separate age-encrypted `.partial` artifact; successful producer exit, durable finalize and a committed catalog record are required before it becomes staged. Remote upload, restore, schedules, retention and notifications remain later milestones.

**Tech Stack:** Go on Linux, SQLite, native `pg_dump` and `mongodump`, age Go library v1.3.2, native WSL and disposable Docker fixture server. Tested fixture: PostgreSQL/`pg_dump` 16.16, standalone MongoDB 7.0.41/Database Tools 100.18.0 on Linux amd64; production versions remain TODO. See the [compatibility matrix](../../06-testing/m02-compatibility-matrix.md).

**Spec:** [Approved architecture](../../02-architecture/system-overview.md), [database design](../../02-architecture/database-design.md), [security design](../../02-architecture/security-design.md), [M02 milestone](../milestones.md#m02---online-encrypted-database-archives-p0), [PRD](../../01-requirements/PRD.md).

**Document status:** T01-T03 done; T04-T07 pending. Tasks 2-3 were locally integrated into `main` under the user's 2026-11-15 H3 instruction. On 2026-11-16 the user authorized an isolated M02 completion branch and changed the remaining plan's mode from `executing-plans` to `subagent-driven-development`. The disposable staging fixture is reachable by verified SSH-key access and T01 passed with synthetic data. The native T01 implementer hit a usage limit; the controller completed its partial work and Antigravity independently reviewed the task and fix. Shared credentials were not used and must be rotated. No credentials, host address or customer data belong in this plan. The brief authorizes local M02 task commits and staging fixture work, but no new push or merge.

**Current task status (2026-11-16):** T01-T05 done. T04 `4868c2c`; T05 `83f1898`. T06 public contract awaits scoped H1 disposition of [ADR-002](../../04-decisions/ADR-002-local-staging-run-outcome.md); T07 depends on T06. The earlier document-status paragraph is retained as historical execution context.

## Global constraints and entry gates

- Preserve the M01 public behavior and its truthful `not_implemented` response for unfinished endpoints. Enable only M02 functionality that has an end-to-end test.
- One artifact per selected database; optional PostgreSQL globals are a separate explicit scope. Never silently turn a partial dump into success.
- PostgreSQL consistency label is per database. Standalone MongoDB live dumps carry `mongo_live_not_guaranteed` through history and later verification; no oplog or point-in-time claim.
- Stream plaintext from the native producer to age encryption in memory. Persist encrypted bytes only, under a private staging directory and a configured aggregate cap plus free-space reserve.
- The existing `process.Runner` requires canonical allowlisted executable paths, a complete explicit environment and a cancellation-aware stdout writer. Keep credentials out of arguments, logs, events, manifests and errors.
- Keep source/database locks and global heavy-work ownership until the producer exits and is reaped. A failed database must not erase a sibling's completed artifact.
- Before source-adapter execution: record tested PostgreSQL/MongoDB server and tool versions, image digests, architecture, fixture network, resource budget and least-privilege accounts. The age library pin is v1.3.2, selected from the [official release](https://github.com/FiloSottile/age/releases/tag/v1.3.2) and verified with `go mod verify`. Production versions/sizes remain TODO and are not inferred from disposable fixtures.
- The existing linked worktree is reused on `feature/m02-completion` from integrated `main`; the native WSL baseline passed. H2 covers local M02 execution using `subagent-driven-development`, not push, merge or deployment.

## Review focus

1. A producer exits zero after emitting truncated or semantically incomplete data: archive checks and privilege/RLS evidence must reject false success.
2. A writer reaches the byte cap or filesystem free-space threshold mid-stream: cancellation and reaping must finish without retaining plaintext or marking staged.
3. A crash falls between file rename and catalog commit: restart reconciles by verified identity/hash and never creates an untracked success.
4. A secret or URI appears in native stderr or an exception: public error, event and log schemas expose only safe codes and IDs.
5. Two jobs address the same source/database or share the staging filesystem: serialization and accounting keep the aggregate cap valid.

## File map and task register

| Task | Status | Dependencies | Deliverable | Commit |
|---|---|---|---|---|
| T01 Fixture and compatibility gate | done | non-secret inventory; private access | tested engine/tool matrix and synthetic fixture harness | `bf67644`, `d6327ed` |
| T02 Encrypted staging and budget | done | independent local synthetic fixtures; T01 for server tests | bounded ciphertext writer, private partial/finalize lifecycle | `0d42a51` |
| T03 Artifact catalog and recovery | done | T02 | SQLite v2 migration, encrypted manifest, integrity check, restart primitives | `a1cbc5d` |
| T04 PostgreSQL selected-database producer | done | T01-T03 | custom-format dumps with version/permission/scope evidence | `4868c2c` |
| T05 Standalone MongoDB producer | done | T01-T03 | archive/gzip dumps with explicit live-consistency limit | `83f1898` |
| T06 M02 run orchestration and local control | ready | T04-T05, accepted ADR-002 | manual backup run, per-database outcomes and history; [T06 task plan](2026-11-16-m02-t06-manual-orchestration.md) | TODO |
| T07 Integrated acceptance and review | backlog | T06 | end-to-end, fault and resource evidence | TODO |

### Task 1: Fixture and compatibility gate

**Files:** Create `tests/integration/backup_fixture_linux_test.go` and `docs/06-testing/m02-compatibility-matrix.md`; update `docs/03-planning/development-environment.md` with repeatable non-secret fixture commands. No database installer or production Docker files are part of this task.

**Interfaces:** Fixture helper returns source endpoints, disposable credentials-file paths, exact server/tool versions, and cleanup handles. It must not return connection strings containing secrets to logs.

- [ ] Record PostgreSQL and MongoDB fixture image digests, their server and dump-tool versions, architecture, Docker networks, database sizes and sample data shape. Compare against official tool compatibility documentation.
- [ ] Write failing tests for private-only network reachability, online writes during dump, unsupported client/server combinations, and required permissions. Establish safe failure signatures before production adapter code.
- [x] Use key-based private access to the disposable server. The controller provisioned uniquely labeled database containers/volumes and private credentials before the harness. The harness verifies those exact resources, creates only self-removing client containers, and keeps the database services until T07. Ruling: repeatability assumes this documented pre-provisioned fixture, not one-command provisioning from a blank host; cost if wrong: a future tester must recreate the labeled fixture manually.
- [x] Run `go test ./tests/integration -run TestBackupFixture -count=1 -timeout 160s -v` from the native Linux snapshot after sync. The initial 120-second budget was raised after observing an 85-second remote timeout during the second MongoDB archive. The final real fixture run passed in 93.32 seconds; an unset opt-in variable is a skip, not a pass.
- [x] Review the exact staged diff and secret scan; commit `test(m02): qualify database fixture matrix` and reviewed cleanup fix.

**Exit:** A reviewed, reproducible matrix exists. Unknown production versions stay explicitly unknown; fixture compatibility does not imply production support.

### Task 2: Encrypted staging and aggregate budget

**Files:** Create `internal/archive/staging_linux.go`, `internal/archive/staging_linux_test.go`, `internal/archive/encrypt.go`, `internal/archive/encrypt_test.go`. Modify `go.mod`/`go.sum` only for the reviewed age library pin. Extend the existing config tests only if a new field is truly needed.

**Interfaces:** `OpenStager(Options) (*Stager, error)` acquires a private no-follow directory and counts retained bytes. `Stager.Begin(ctx context.Context, artifactID string, recipients []string, reserveBytes int64) (*Session, error)` reserves capacity and creates only ciphertext. `Session.Write([]byte)`, `Session.Finalize() (ArtifactFile, error)` and `Session.Abort() error` own one partial lifecycle. Finalize returns relative path, ciphertext size and SHA-256 only after file and directory sync plus no-replace rename. Context cancellation is checked on writes/finalize; the M01 process runner owns producer cancellation and reaping. This Task 2 ruling is recorded in the execution ledger.

- [ ] Write failing tests for ciphertext-only persistence, valid age decryption with a fixture identity, wrong-recipient failure, producer-write error propagation, cap/free-space exhaustion, concurrent writers, private permissions, symlink/ancestor substitution and rename/fsync interruption.
- [ ] Run: `go test ./internal/archive -count=1 -timeout 120s`; expect RED for missing behavior.
- [ ] Implement streaming age encryption and byte accounting with a single owner for all active and retained staging files. Treat disk free-space checks as an additional limit, not a substitute for actual byte accounting.
- [ ] Rerun focused tests and `go test -race ./internal/archive -count=1 -timeout 180s`; expect PASS.
- [ ] Review scoped diff and staged bytes for plaintext/secrets; commit `feat(archive): add bounded encrypted staging`.

**Exit:** No plaintext staging file exists, failure cannot finalize, and concurrent writers cannot exceed the configured aggregate budget.

### Task 3: Artifact catalog and restart reconciliation

**Files:** Create `internal/state/migrations/002_artifacts.sql`, `internal/state/artifacts.go`, `internal/state/artifacts_test.go`, `internal/archive/reconcile_linux.go`, `internal/archive/reconcile_linux_test.go`; modify `internal/state/types.go` and startup recovery only where required.

**Interfaces:** Catalog methods persist writing intent, one database scope, tool version, consistency label, capture interval, key ID, relative path, size and ciphertext hash. A transition to `staged` requires successful file finalization. Preserve M01 `runs` and `events` contracts.

- [ ] Write failing migration and state tests for one artifact per selected database, separate globals scope, stable IDs, invalid transitions, rollback on disk/database errors, unknown newer schema and restart with partial/orphan/renamed files.
- [ ] Run: `go test ./internal/state ./internal/archive -count=1 -timeout 120s`; expect RED.
- [ ] Add migration and reconciliation logic. A surviving completed file is reusable only after manifest, size and hash checks; otherwise mark interrupted/quarantine within the managed directory.
- [ ] Rerun focused and race tests; verify migration backup/recovery from v1 state. Review and commit `feat(state): catalog encrypted backup artifacts`.

**Exit:** Catalog success and on-disk state agree after crash recovery; neither a `.partial` nor a missing file is reported staged.

### T04/T05 producer interface ruling — 2026-11-16

The two producers own disjoint files in `internal/backup/`: T04 owns `postgres.go` and `postgres_test.go`; T05 owns `mongo.go` and `mongo_test.go`. Neither creates a shared `types.go` or changes config, staging, catalog, integration tests or docs. T06 owns configuration-to-request mapping, encrypted staging, artifact/catalog writes and daemon wiring. These adapter contracts are internal implementation choices under the existing H2 M02 scope; they do not change the public API.

- `ExportPostgres(ctx context.Context, runner PostgresRunner, request PostgresRequest) (PostgresResult, error)` with `PostgresRunner` exposing `Run(context.Context, process.Spec) (process.Result, error)`. `PostgresRequest` has canonical `ToolPath` and `WorkDir`, `Host`, `Port`, one `Database`, nonsecret `Username`, private `.pgpass` `CredentialsFile`, `TLSEnabled` and `Output io.Writer`. `PostgresResult` has `ToolVersion`, `Consistency = postgres_per_database`, `CapturedFrom`, `CapturedTo` and `PlaintextBytes`. T06 must never log that byte stream. The producer calls `pg_dump --version` through the runner, then `pg_dump --host=<host> --port=<port> --username=<user> --dbname=<database> --format=custom --no-password` with `PGPASSFILE=<private path>` in its explicit environment. It checks the `PGDMP` header in bounded memory before forwarding to `Output`, requires positive bytes and a successful reaped process exit, and returns only safe coded errors. PostgreSQL's default row-security-off behavior must be retained so insufficient RLS bypass fails the dump rather than silently exporting a subset.
- `ExportMongo(ctx context.Context, runner MongoRunner, request MongoRequest) (MongoResult, error)` with the same `Run` method shape. `MongoRequest` has canonical `ToolPath` and `WorkDir`, `Host`, `Port`, one `Database`, nonsecret `Username` and `AuthDatabase`, private Database Tools YAML `CredentialsFile`, explicit `Topology = standalone`, `TLSEnabled` and `Output io.Writer`. `MongoResult` has `ToolVersion`, `Consistency = mongo_live_not_guaranteed`, `CapturedFrom`, `CapturedTo` and `PlaintextBytes`. The producer calls `mongodump --version` through the runner, then `mongodump --config=<private path> --host=<host:port> --username=<name> --authenticationDatabase=<name> --db=<database> --archive --gzip` to stdout. It does not use `--oplog`, checks the gzip prefix in bounded memory before forwarding, requires positive bytes and successful reaped exit, and returns only safe coded errors.
- Both producers use `process.Runner` in production, never a shell. A small runner interface exists separately in each engine file to permit deterministic unit failures; tests must also include a real `process.Runner` helper path. `TLSEnabled=true` must be rejected before process start until a verified TLS invocation exists; never silently ignore it. T06 will add a nonsecret source username field and pass it to each request. PostgreSQL globals require a separate privileged export and are rejected visibly until that opt-in scope is implemented; do not silently skip them. Tool/version evidence must remain limited to the tested matrix; neither producer should claim a universally compatible version range from one fixture.
- T04 tests: exact one-database custom args and prefix, version parsing, invalid inputs, RLS/permission or version failure propagated as safe errors, stderr redaction, partial-output failure, cancellation and output failure. T05 tests: exact one-database archive/gzip args, no oplog, version parsing, standalone-only acceptance, invalid/auth failure as safe errors, stderr redaction, partial output, cancellation and output failure. Each agent runs native focused tests after sync, then full suite/vet/build once, reviews its diff and commits only its two owned files. T07 supplies actual BkpLight archives and isolated restores; the T01 native-tool fixture alone is not producer acceptance.

Ruling: keep T04/T05 files and types separate so they can be implemented concurrently in isolated checkouts, with the coordinator integrating one reviewed task at a time. Cost if wrong: T06 may need a small adapter refactor to share validation, but source file conflicts and premature public/config changes are avoided.

The native command and consistency constraints follow the [PostgreSQL `pg_dump` documentation](https://www.postgresql.org/docs/current/app-pgdump.html) and [MongoDB `mongodump` documentation](https://www.mongodb.com/docs/database-tools/mongodump/). The fixture matrix records which exact binaries were tested.

### Task 4: PostgreSQL producer

**Files:** Create `internal/backup/postgres.go`, `internal/backup/postgres_test.go`; extend `tests/integration/backup_fixture_linux_test.go` and `docs/06-testing/m02-compatibility-matrix.md`.

**Interfaces:** Producer consumes an immutable source/job/database selection and the approved `process.Runner`; it streams `pg_dump -Fc` output into Task 02's writer and returns version, selected scope, capture interval and a safe failure code. Globals export is a separate opt-in artifact with its own privilege check.

- [ ] Write failing tests for selected databases only, custom-format output, exact version preflight, live writes, inadequate privileges including RLS, globals disabled by default, lost connection, nonzero exit, cancellation and redacted stderr.
- [ ] Run: `go test ./internal/backup -run TestPostgres -count=1 -timeout 120s`; expect RED.
- [ ] Implement allowlisted native args and a complete minimal environment using private credential files. Never put a password or URI with credentials in args or messages.
- [ ] Rerun unit and fixture integration tests, then review and commit `feat(backup): export selected PostgreSQL databases`.

**Exit:** A valid per-database custom archive is staged only after the producer succeeds; unsupported/incomplete exports fail visibly.

### Task 5: Standalone MongoDB producer

**Files:** Create `internal/backup/mongo.go`, `internal/backup/mongo_test.go`; extend `tests/integration/backup_fixture_linux_test.go` and the compatibility matrix.

**Interfaces:** Producer streams `mongodump --archive --gzip` for one configured database into the encrypted writer. Result consistency is always `mongo_live_not_guaranteed` for the confirmed standalone topology.

- [ ] Write failing tests for selected databases only, online writes, archive/gzip output, absence of oplog mode, unsupported topology/tool versions, auth failure, cancellation, redacted diagnostics and persistent consistency label.
- [ ] Run: `go test ./internal/backup -run TestMongo -count=1 -timeout 120s`; expect RED.
- [ ] Implement native invocation via the M01 runner; keep credentials out of arguments and persistent output. Do not claim point-in-time consistency or full server recovery.
- [ ] Rerun unit and fixture integration tests, then review and commit `feat(backup): export selected standalone MongoDB databases`.

**Exit:** The local archive can be opened by the matching fixture tool; metadata still discloses live-backup limits.

### Task 6: Manual run orchestration and local control

**Files:** Create `internal/backup/service.go`, `internal/backup/service_test.go`; modify `internal/app/serve_linux.go`, `internal/app/health_linux.go`, `internal/control/server_linux.go`, `internal/control/types.go`, `internal/cli/run.go` and their tests only for the M02 manual backup path.

**Interfaces:** `POST /v1/runs` and `bkplight backup run` accept a configured job and idempotency request ID, then expose one run and separate per-database artifact outcomes. Existing GET/list/cancel contracts remain compatible. No scheduler or remote delivery is implied by a locally staged result.

- [ ] Write failing tests for disabled/unknown job, replayed request ID, two selected databases with one failure, source lock, global heavy-work limit, cancellation, shutdown/restart, aggregate cap and truthful health/history.
- [ ] Run: `go test ./internal/backup ./internal/app ./internal/control ./internal/cli -count=1 -timeout 120s`; expect RED.
- [ ] Wire only validated manual backup execution. Decide in the H2 revision whether M01's `dumping -> delivering` state needs a compatible new local-staged state or an explicit local-only terminal result; add an ADR if the public state contract changes materially. Do not label local staging as remotely delivered success.
- [ ] Rerun focused tests and race tests, review diff/API compatibility, commit `feat(app): run local encrypted backups`.

**Exit:** Manual requests yield truthful per-database local artifact history, and all unfinished operations fail or interrupt visibly.

### Task 7: Integrated acceptance, review and verification

**Files:** Update `docs/06-testing/m02-foundation-evidence.md`, `docs/05-progress/current-status.md`, `docs/08-agent-memory/session-handoff.md`, `README.md` and only necessary acceptance documentation.

- [ ] Use disposable fixtures for PostgreSQL and MongoDB with ongoing writes. Exercise success, wrong permissions, lost network, producer crash, encryption error, full disk, concurrent jobs, restart with partials, and sibling success after one database failure.
- [ ] Verify encrypted archives with a private fixture identity and native archive inspection. This is archive validation, not an isolated restore-verification claim; M04 owns restore verification.
- [ ] Run native Linux `go test ./... -count=1 -timeout 120s`, `go test -race ./... -count=1 -timeout 180s`, `go vet ./...`, `go mod verify`, `go build ./cmd/bkplight`, plus bounded fault tests. Increase timeouts only with recorded cause and observed limits.
- [ ] Perform independent architecture/security/code review, fix findings with scoped regression tests and re-review. Update task hashes, exact evidence, known limits and handoff. Commit `docs(m02): record encrypted local backup evidence`.

**Exit:** M02 milestone exit criteria have observed evidence for the tested matrix. This is neither production inventory nor authorization to merge or deploy.

## Current blockers and approval

1. **Private access resolved for disposable fixture:** strict-host-key, password-free SSH and the [tested matrix](../../06-testing/m02-compatibility-matrix.md) now support T04/T05. The chat-disclosed credentials were not used and should be rotated outside this project. Fixture data and containers remain only for T04-T07.
2. **Production compatibility remains unknown:** record actual production source versions/sizes separately. The disposable tool and image pins qualify only the tested combinations; age v1.3.2 remains pinned and module-verified.
3. **Contract decisions:** resolve the M02 local-staged run state and artifact manifest schema in a reviewed H2 revision; keep later M03 remote commit semantics separate.
4. **H2 scope:** the user's 2026-11-16 resume brief switched the remaining M02 tasks to `subagent-driven-development`. Material changes outside approved architecture still reopen the affected approval; a new H3 integration and H4 deployment remain separate.

## Related documentation

- [Development lifecycle](../development-lifecycle.md)
- [Git workflow](../git-workflow.md)
- [Milestone register](../milestones.md)
- [Open questions](../../01-requirements/open-questions.md)
- [Current status](../../05-progress/current-status.md)
