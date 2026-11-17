# M02 T06 Manual Local Backup Orchestration Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development task by task. Use one fresh implementer and independent review per task. The controller commits only reviewed task-owned changes. Steps use checkbox (`- [ ]`) for tracking.

**Goal:** Let a local operator request a selected-database backup and inspect a truthful terminal `staged` result backed by durable encrypted artifacts.

**Architecture:** Reuse the M01 singleton daemon, state store, process supervisor and Unix socket. One bounded background worker owns a manual run and each selected database in turn. Persist intent before dumping, stream into age-encrypted staging, finalize the file and encrypted manifest, then commit the artifact record. Never upload in M02. [ADR-002](../../04-decisions/ADR-002-local-staging-run-outcome.md) defines terminal local-only `staged`.

**Tech Stack:** Go/Linux, SQLite v3 migration, YAML v1, native `pg_dump` and `mongodump`, age staging, native Ubuntu WSL. Use the [qualified fixture matrix](../../06-testing/m02-compatibility-matrix.md) for integration.

**Spec:** [M02 parent plan](2026-11-03-m02-encrypted-local-backups.md), [ADR-001](../../04-decisions/ADR-001-single-server-backup-architecture.md), [ADR-002](../../04-decisions/ADR-002-local-staging-run-outcome.md), [API design](../../02-architecture/api-design.md), [security design](../../02-architecture/security-design.md).

**Document status:** Approved contract under H1-2026-11-16; execution belongs to existing M02 H2. This plan refines T06 internal work and does not authorize push, merge, cloud operations or deployment.

## Global constraints

- Work on `feature/m02-completion` in the existing isolated worktree. Sync source to the native WSL snapshot before every Go test command; use `GOTOOLCHAIN=local TMPDIR=/tmp` there.
- No secrets, connection URIs or dump bytes in logs, errors, events, configuration snapshots, CLI output or Git. Read credentials only from existing private file references.
- `staged` means local ciphertext and catalog are durable, not that any remote copy exists. Keep `succeeded` and `degraded` semantics unchanged.
- Selected databases get separate artifacts. A failed sibling remains visible and must not delete a successfully staged sibling.
- M02 accepts only explicitly `local_only` jobs for manual execution. No scheduler, provider, notification sender or restore capability is enabled.
- Server request handling must stay within its five second timeout; native tools execute only in a supervised background worker.
- Run ownership, cancellation, process reaping, shutdown and capacity must remain bounded. Do not edit historical migrations `001` or `002`.
- The T06 implementers must not use the disposable VPS or cloud credentials. The controller owns T07 staging acceptance.

## Review focus

1. A duplicate request ID after job revision changes must return the original run or a safe conflict, never start a second dump.
2. Crash or cancellation between file finalization and catalog commit must leave no reported staged success and must preserve recovery evidence.
3. One database fails after another succeeds: the run fails, successful artifact remains listable, and no remote success is claimed.
4. Full staging, writer short write, child process hang or shutdown must stop, reap and release source/heavy-work slots without leaking plaintext.
5. A malicious socket request or config path must never select unconfigured databases, arbitrary executables or a source-equivalent restore target.

## Task register

| Task | State | Depends on | Commit scope |
|---|---|---|---|
| T06a State contract and per-run artifacts | done `6b16e7d` | ADR-002 | state migration, store code/tests |
| T06b Local-only source configuration | done `3221517` | T06a | config code/tests and YAML example |
| T06a2 Durable active cancellation | done `f69b41c` | T06a | state Cancel from preflight/dumping with idempotent command replay |
| T06a3 Truthful artifact outcomes | done `07d7bb2` | T06a-T06a2 | guard staged commit against cancelled run; finish failed/interrupted attempts |
| T06a4 Accepted request replay lookup | done `08ca645` | T06a2 | resolve original run before current job eligibility; preserve request-ID namespace |
| T06c Encrypted backup worker | in_review; blocking findings | T06a-T06b-T06a2-T06a3-T06a4 | backup service and tests; producer changes only if version preflight requires them |
| T06d Daemon lifecycle and recovery | backlog | T06c | app code/tests |
| T06e Unix API, client and CLI | backlog | T06d | control/CLI code/tests, API docs |

### Task T06a: State contract and per-run artifacts

**Files:** Create `internal/state/migrations/003_local_staging.sql`; modify `internal/state/runs.go`, `internal/state/artifacts.go`, `internal/state/runs_test.go`, `internal/state/artifacts_test.go`, `internal/state/migrate_test.go`. Do not modify earlier migration bytes.

**Interfaces:** `dumping -> staged` is allowed; `staged` is terminal and has no error code. Add `ListArtifactsByRun(ctx, runID)` with a bounded result and deterministic order. Keep `BeginArtifact` before the producer starts. Choose a verified intent-first metadata handshake: either bounded tool-version preflight before intent, or writing-only provisional metadata replaced atomically by actual producer metadata in `StageArtifact`; the staged record and manifest must agree. Record the ruling in the SDD ledger before implementation.

- [ ] Write RED tests for a fresh v2-to-v3 migration with existing runs/artifacts/events and `PRAGMA foreign_key_check`; `dumping -> staged`, illegal terminal transitions and restart; per-run list isolation and bounds; writing intent before producer completion; metadata/receipt mismatch refusal.
- [ ] Sync and run `go test ./internal/state -count=1 -timeout 120s`; observe the intended RED cases.
- [ ] Implement migration/state/store changes without weakening foreign keys or existing `succeeded` semantics.
- [ ] Sync; run focused and race state tests, full `go test ./...`, vet and build; independent spec and quality review, fix/retest, stage exact paths, inspect staged diff/secrets and commit `feat(state): record local staged backup runs`.

### Task T06b: Explicit local-only source configuration

**Files:** Modify `internal/config/types.go`, `internal/config/validate.go`, `internal/config/revision.go` only if needed, `internal/config/config_test.go`, `internal/config/testdata/valid.yaml` and relevant config documentation.

**Interfaces:** Add nonsecret `sources.<id>.username`, MongoDB `auth_database`, and a canonical absolute trusted `tool_path` for the selected engine. Service `state_dir` is the process work directory. Add `jobs.<id>.delivery_mode: local_only`; allow zero destinations only in that mode. A remote-mode enabled job still requires a required destination; M02 rejects manual execution of it. PostgreSQL globals and TLS are visibly unsupported at execution, never ignored. Do not put credential contents in the config revision.

Preserve decode/validation of existing remote-mode configurations that lack the new source fields. Require username, tool path and MongoDB auth database for sources referenced by enabled `local_only` jobs; unrelated or future remote-mode source fields may remain absent until their execution milestone. `SecretRefs` must still include credentials for enabled local-only jobs and must not include absent destinations.

- [ ] Write RED tests for valid local-only no-destination config; absent/malformed username/auth database/tool path; remote-mode validation retention; unknown mode; revision/secret-ref behavior.
- [ ] Sync and run `go test ./internal/config -count=1 -timeout 120s` to observe RED.
- [ ] Implement minimal strict YAML validation and backward-compatible decode for existing configs.
- [ ] Sync; run focused/race/full tests, vet/build; independent review and fix loop; stage only task files, scan staged bytes and commit `feat(config): define local-only backup sources`.

### Task T06a2: Durable cancellation of an active run

**Files:** Modify `internal/state/runs.go` and `internal/state/runs_test.go` only.

**Interface:** `Store.Cancel(ctx,runID,requestID)` must atomically transition `queued`, `preflight` or `dumping` to `cancelled` and record an idempotent `run_commands` row. A replay returns the same terminal result. A competing terminal transition returns a safe conflict. The service signals the child only after durable cancellation, then waits for process reaping before replying. Do not add remote `delivering` cancellation behavior in M02.

- [ ] Write RED tests for active-state cancel, replay, competing terminal transition and event sequence.
- [ ] Sync and run native `go test ./internal/state -run TestCancel -count=1 -timeout 120s`; observe RED.
- [ ] Implement minimal state change; sync, run state/race/full tests, vet/build; independent review/fix loop; scoped commit `fix(state): persist active backup cancellation`.

### Task T06a3: Truthful artifact outcomes and cancellation guard

**Files:** Modify `internal/state/artifacts.go`, `internal/state/artifacts_test.go` only; add a new migration only if a durable safe error code is required. Preserve historical migrations.

**Interface:** Add `FinishArtifact(ctx,id,outcome)` for `failed` or `interrupted`, valid only from `writing`. This records an ordinary failed/cancelled attempt without claiming a completed ciphertext. A preflight failure may be represented by an intent with explicit tool version `unknown`, immediately finished as `failed`; `StageArtifact` must reject that sentinel. `StageArtifact` must atomically require the parent run still be `dumping`, so a concurrent durable Cancel cannot stage a new artifact. A staged sibling that completed before a later failure remains staged. Do not store native stderr or secrets in the catalog.

- [ ] Write RED tests for failed and interrupted attempts, invalid outcome/replay, unknown-version refusal, cancel-before-stage and concurrent cancel-versus-stage single winner.
- [ ] Sync and run native `go test ./internal/state -run 'TestArtifact' -count=1 -timeout 120s`; observe RED.
- [ ] Implement the smallest atomic store changes; sync, run state/race/full tests, vet/build; independent review/fix loop; scoped commit `fix(state): record failed backup artifacts`.

### Task T06a4: Accepted request replay lookup

**Files:** Modify `internal/state/runs.go` and `internal/state/runs_test.go` only.

**Interface:** Resolve an already accepted start request before checking whether its job remains enabled in the current config. A cancel command ID in the same namespace remains a conflict. The caller compares the original payload hash before returning a replay; a changed job ID with the same request ID is not accepted as the original request.

**Evidence:** Native WSL RED/GREEN focused tests and the state race/full suite, vet and build passed. Independent state review found no blocker. Scoped local commit `08ca645`.

### Task T06c: Bounded encrypted backup worker

**Files:** Create `internal/backup/service.go`, `internal/backup/service_test.go`; modify `internal/backup/postgres.go`, `internal/backup/mongo.go` and their tests only if the chosen T06a metadata handshake needs an exported bounded version preflight.

**Interfaces:** `Start(ctx, jobID, requestID)` returns the durable queued run promptly and is idempotent. A supervised worker holds a source lock and heavy-work slot, moves through queued/preflight/dumping, creates an artifact intent per selected database, streams one native producer to `archive.Session`, finalizes the archive and `archive.WriteManifest`, then calls `StageArtifact`. On all-success move to `staged`; on partial failure move to `failed` with a safe code and retained successful artifacts. `Cancel` stops the active process through context cancellation, waits for reaping and records a terminal outcome. Reject disabled/unknown/non-local jobs, globals and unsupported TLS before a dump. No process shell or remote upload.

- [ ] Write RED tests with fake runner/stager/store for idempotency, per-database manifests, one-failed sibling, source and global contention, cancellation/reaping, capacity/write failure, crash gap and safe errors. Use concrete immutable run/artifact IDs and controlled clocks.
- [ ] Sync and run `go test ./internal/backup -count=1 -timeout 120s` to observe RED.
- [ ] Implement the smallest worker; avoid holding a SQLite transaction during external processes. Keep active-worker lifecycle bounded and expose a wait/close path to the daemon.
- [ ] Sync; run focused/race/full tests, vet/build; independent review/fix loop; stage only task files, scan staged bytes and commit `feat(backup): orchestrate encrypted local runs`.

### Task T06d: Daemon lifecycle, reconciliation and readiness

**Files:** Modify `internal/app/serve_linux.go`, `internal/app/health_linux.go`, `internal/app/serve_linux_test.go`; create a focused app test file if needed.

**Interfaces:** After singleton state ownership and run recovery, open the exclusive stager and run `ReconcilePartials`, `ReconcileArtifacts` and `QuarantineUncataloged` before `BackupEngine=ready`. Retain stager and worker ownership until API drain and active process reaping; close them before the store. A failed reconciliation keeps backup readiness false. Scheduler remains `not_implemented`.

- [ ] Write RED startup/shutdown tests for interrupted partials, tampered/missing ciphertext, orphan quarantine, held ownership, failed reconciliation, active cancellation/reaping and truthful health.
- [ ] Sync and run `go test ./internal/app -count=1 -timeout 120s`; observe RED.
- [ ] Implement app composition and lifecycle; update the backend only when the worker is ready.
- [ ] Sync; run focused/race/full tests, vet/build; independent review/fix loop; scoped commit `feat(app): start local backup worker safely`.

### Task T06e: Manual Unix API, client, CLI and history

**Files:** Modify `internal/control/types.go`, `internal/control/server_linux.go`, `internal/control/client_linux.go`, their tests, `internal/cli/run.go`, `internal/cli/run_test.go`, and `docs/02-architecture/api-design.md` for the accepted public contract.

**Interfaces:** `POST /v1/runs` accepts strict `{job_id,request_id}` and returns the queued run within the handler deadline; replay returns the original run. `GET /v1/runs/{id}` and list accept terminal `staged`. `GET /v1/runs/{id}/artifacts` returns bounded safe per-database statuses/metadata without paths or secret references. `bkplight backup run <job-id> <request-id>` invokes the local socket endpoint. Cancel reaches the worker, not only SQLite. Health reports local backup readiness and scheduler unimplemented.

- [ ] Write RED server/client/CLI tests for strict JSON and limits, unknown/disabled job, replay, staged history, artifact isolation, cancellation, malicious response, deadline and no secret/path leakage.
- [ ] Sync and run `go test ./internal/control ./internal/cli -count=1 -timeout 120s`; observe RED.
- [ ] Implement route, client validation and CLI grammar together; preserve existing GET/list/cancel compatibility.
- [ ] Sync; run focused/race/full tests, vet/build and a real local socket fixture; independent review/fix loop; scoped commit `feat(control): expose manual local backup runs`.

## Completion gate

T06 is complete only after every task has RED/GREEN evidence, independent review, native WSL focused/full/race verification, exact scoped commits and updated progress/handoff. T07 then performs actual BkpLight-produced archive inspection on the disposable Docker network. No provider upload or production deployment is within this plan.

## Related documentation

- [Parent M02 plan](2026-11-03-m02-encrypted-local-backups.md)
- [ADR-002](../../04-decisions/ADR-002-local-staging-run-outcome.md)
- [Quality gates](../../06-testing/quality-gates.md)
