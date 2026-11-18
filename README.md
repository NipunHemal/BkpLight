# BkpLight

**Status:** M02 local-only backup tasks T01-T07 are verified on `feature/m02-completion`. Integration and production release have not occurred.

## Purpose

Build a single-server database backup service in stages, following the approved architecture and scoped implementation plan.

## Current state

The Linux Go daemon provides strict offline YAML validation, bounded secret-file resolution, private SQLite ownership and configuration/run history, safe rotating logs, native-process supervision and a restricted Unix-socket control API. Config changes apply on controlled restart. State has one daemon owner; CLI commands use local IPC. M02 adds manual local-only PostgreSQL and standalone MongoDB backups, encrypted staging and per-database artifact history. A local `staged` run does not mean remote delivery or restore verification.

Health reports scheduler `not_implemented` and reports backup-engine readiness when a local-only job is configured. Uploads, restores, retention execution, scheduled work and webhook delivery remain unimplemented. No Docker deployment or CI configuration is shipped in this milestone.

After building on the [qualified Linux development environment](docs/03-planning/development-environment.md):

```sh
bin/bkplight config validate --config examples/bkplight.yaml
bin/bkplight serve --config /absolute/private-fixture.yaml
bin/bkplight health --socket /absolute/private-runtime/control.sock
```

Use fixture-specific private directories and active secret files before starting the daemon; the example uses deployment-style paths and is safe for offline validation. Serve handles SIGINT/SIGTERM and releases its owned socket, logs, state and singleton lock. Control has no TCP listener.

## Start here

Read the agent instructions, documentation index and current status. Use accepted architecture v0.1/P01-P09 as the design baseline; the milestone roadmap is not an executable implementation plan.

## Next phase

M02 T01-T07 are verified on the feature branch. Disposable private-network acceptance produced and inspected two encrypted local archives per engine and exercised bounded fault/resource/live-write cases. Cloud delivery and isolated restore verification are later milestones; no new push, merge or deployment is authorized by this work. See [M02 integrated evidence](docs/06-testing/m02-foundation-evidence.md), [current status](docs/05-progress/current-status.md) and the [M02 task register](docs/03-planning/implementation-plans/2026-11-03-m02-encrypted-local-backups.md#file-map-and-task-register).

## Related documentation

- [Milestone roadmap](docs/03-planning/roadmap.md)

- [Working PRD](docs/01-requirements/PRD.md)
- [Architecture proposal and approval choices](docs/02-architecture/system-overview.md)
- [Agent instructions](AGENTS.md)
- [Documentation index](docs/README.md)
- [Current status](docs/05-progress/current-status.md)
