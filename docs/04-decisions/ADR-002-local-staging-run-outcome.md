# ADR-002: Local staging run outcome

**Document status:** Accepted under scoped H1 approval on 2026-11-16; T06 implementation pending.

## Purpose

Define a truthful terminal outcome for M02 manual runs, which create encrypted local artifacts but do not upload them.

## Context

The approved [system overview](../02-architecture/system-overview.md) defines `succeeded` after required remote copies commit and `degraded` after optional destination failures. M01's `runs` API and SQLite schema encode those states. M02's approved plan stops after local encrypted staging. Reusing `succeeded` would imply remote protection; leaving a run active indefinitely would make manual completion and recovery misleading. M03 will add delivery.

## Options considered

1. **Terminal `staged` run with later delivery records (recommended):** mark M02 complete only when every selected database artifact is durably staged; M03 uploads those immutable artifacts through separate delivery attempts linked to the backup run. A failed database makes the run `failed` while preserving successful sibling artifacts. The backup run never changes its terminal result after M03 delivery.
2. **Nonterminal `staged` until M03 upload:** keeps one run for the entire future flow, but M02 runs cannot finish truthfully and restart/health semantics remain ambiguous for months.
3. **Existing `succeeded` plus a `local_only` qualifier:** minimizes state changes, but existing consumers and operators can mistake local staging for a protected remote copy.

## Accepted decision

Choose option 1. Add `staged` as a terminal `runs` state through a new migration and update the API/client state validation together. M02 manual backup reaches `staged` after all selected artifacts have a committed catalog record and finalized encrypted file. A run with any failed selected database reaches `failed` and retains successful artifacts for inspection. `staged` explicitly means **local only**; it makes no remote durability or restore claim. M03 delivery attempts and remote copy states will reference the immutable artifact and originating run without changing the terminal M02 backup result. Only remote copy records can later establish remote protection.

Allow an explicit local-only job mode with no remote destination during M02; a job configured for future remote destinations may also stage locally, but M02 must report that delivery is unavailable. Preserve strict config validation and never treat a configured destination as delivered. The exact YAML field and migration are implementation details to specify in the T06 task plan.

## Consequences

- API consumers gain a new terminal enum value and must distinguish local staging from remote delivery.
- A separate delivery history will be required in M03; the accepted end-to-end flow in ADR-001 needs this scoped amendment.
- A local staged artifact remains on the same host and does not provide off-host disaster recovery.
- Existing M01 states and their meanings remain unchanged. Historical migrations remain immutable.

## Approval and validation

- **Approval:** H1-2026-11-16; the human project owner answered the explicit ADR-002 question, "Approve ADR-002: staged plus separate delivery records (Recommended)." Scope is this local-only run outcome and the future separate delivery linkage; it does not authorize M03 provider work, a push, merge or production deployment.
- **T06 validation:** migration/transition tests, API/client round-trip, restart recovery, local-only config, mixed database outcomes and truthful health/history.
- **T07 validation:** real PostgreSQL and MongoDB BkpLight-produced encrypted artifacts, isolated decrypt/restore, and explicit local-only status.

## Related documentation

- [Decision register](README.md)
- [System overview](../02-architecture/system-overview.md)
- [API design](../02-architecture/api-design.md)
- [M02 implementation plan](../03-planning/implementation-plans/2026-11-03-m02-encrypted-local-backups.md)
