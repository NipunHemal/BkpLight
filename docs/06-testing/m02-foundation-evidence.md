# M02 encrypted local backup evidence

**Document status:** Verified for the tested M02 fixture matrix; acceptance harness commit `d86a097`, 2026-11-18.

## Purpose

Record reproducible evidence for the approved M02 local-only backup milestone. `staged` means encrypted artifacts were committed on the local host; it does not mean cloud delivery or restore verification.

## Disposable fixture

The test used the labeled private Docker network `bkplight-m02-20261116-a`, PostgreSQL 16.16 and standalone MongoDB 7.0.41, with `fixture_alpha` and `fixture_beta` selected for each engine. The network is Docker-internal and the database containers publish no host ports. The [compatibility matrix](m02-compatibility-matrix.md) records native tool versions and initial permissions. Fixture keys and credentials remained outside the repository, and access used password-free SSH with strict host-key checking.

## Integrated local archive acceptance

Opt-in `TestBackupAcceptance` in [the integration test](../../tests/integration/backup_acceptance_linux_test.go) uploads the current native Linux build to a unique private path, starts an ephemeral client container per engine on the fixture network, requests a local-only backup through the CLI, and polls until the run is `staged`. It requires two staged artifacts with the expected database scopes for each engine. On the disposable server, a private age identity decrypts the archives into `/dev/shm` tmpfs. `pg_restore --list` checks PostgreSQL custom archives; `gzip -t` and `mongorestore --archive --gzip --dryRun` inspect MongoDB archives and namespaces. The Mongo dry run connects only to the private fixture and does not import data. No plaintext or decryption identity is copied back to the workspace.

The fresh two-engine invocation after the tmpfs correction exited 0 in 153.569 seconds. It reported `pg fixture_alpha`, `pg fixture_beta`, `mongo fixture_alpha` and `mongo fixture_beta` staged and native archive inspected. The earlier diagnostic runs identified fixture-only mismatches: a PostgreSQL `pg_wrapper` symlink was rejected by BkpLight's trusted-tool check; MongoDB's tool ownership and dry-run credential UID needed the operator-controlled test mounts. These were corrected in private fixture setup. A subsequent check found only the two labeled database containers running and no test-owned runtime directory. `/dev/shm` was mounted as tmpfs and no active swap was listed.

## Native candidate checks

After all three acceptance harnesses settled, native Ubuntu WSL `go test ./... -count=1 -timeout 120s`, `go test -race ./... -count=1 -timeout 180s`, `go vet ./...`, `go mod verify`, and `go build -o /tmp/bkplight-m02-final ./cmd/bkplight` all exited 0. `bash -n` passed for all three opt-in shell harnesses and `gofmt -l` returned no Go test files. The full/race suites skip remote tests unless both private fixture variables are set; each remote test was also run explicitly with those variables and its result is recorded here.

## Fault and live-write acceptance

Opt-in `TestBackupFaultAcceptance` in [the fault integration test](../../tests/integration/backup_fault_acceptance_linux_test.go) passed its final rerun in 261.904 seconds with exit 0. Its isolated PostgreSQL cases observed: unreadable copied credential files caused a failed run; a 512-byte configured staging cap caused failure without a staged artifact; an invalid encryption recipient caused failure; producer failure for `fixture_alpha` left `fixture_beta` staged with nonempty ciphertext and the run failed; a preexisting orphan `.partial` was removed at restart; a second concurrent manual request returned `busy` while the first staged; disconnecting only the ephemeral backup client from the private Docker network caused failure without a staged artifact; and a fixture administrator transaction overlapped the actual `pg_dump` invocation, then rolled back after the run staged both artifacts. The test requires exactly one artifact per selected database. It did not stop or reconfigure the database containers. An earlier retry failed during SSH binary transfer (exit 255), before the remote script started; strict-host-key connectivity and free space checked healthy and the next full rerun passed.

The restart case proves cleanup of an orphan partial, not recovery of an interrupted active run. Native app recovery tests cover active-run interruption separately. The staging cap is an application limit, not literal filesystem exhaustion. The writer in this harness is a PostgreSQL transaction; MongoDB concurrent writes are exercised separately below.

Opt-in `TestBackupEdgeAcceptance` in [the edge integration test](../../tests/integration/backup_edge_acceptance_linux_test.go) completed in 161.519 seconds with exit 0. A MongoDB fixture administrator repeatedly updated a run-unique temporary field on an existing synthetic document; the script observed the actual `mongodump` invocation before the writer finished, then checked that both selected artifacts were staged, nonempty and labeled `mongo_live_not_guaranteed`. The temporary field was removed and its absence checked. A separate PostgreSQL client used a 4 KiB Docker tmpfs mounted only over its staging directory. The test filled that tmpfs, observed `No space left on device` from `dd` and zero available bytes, then observed a failed BkpLight run with no staged artifacts. This proves safe refusal on a full test-owned filesystem; it does not prove a BkpLight write syscall received `ENOSPC`.

## Limits and remaining work

Write-time BkpLight `ENOSPC` remains unproven. The tmpfs case proves a full-filesystem refusal. The restart case exercises orphan-partial cleanup; active-run interruption is covered by native app tests, not a disposable-container crash exercise. The MongoDB dry run inspects archive structure and namespaces, not a restored database. Whole-branch read-only review found no confirmed worker/catalog/staging/control code blocker; independent harness re-reviews closed the identified safety and false-pass findings. Reviewers did not execute remote tests.

This is archive inspection only. Isolated restore verification is assigned to M04. Production database inventory, cloud delivery, merge and deployment remain outside this evidence.

## Related documentation

- [M02 implementation plan](../03-planning/implementation-plans/2026-11-03-m02-encrypted-local-backups.md)
- [Current status](../05-progress/current-status.md)
- [Session handoff](../08-agent-memory/session-handoff.md)
- [ADR-002 local staging outcome](../04-decisions/ADR-002-local-staging-run-outcome.md)
