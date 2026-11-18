# M02 disposable database compatibility matrix

**Document status:** Tested native-tool qualification on the disposable fixture, 2026-11-16; BkpLight application backup acceptance was subsequently verified on 2026-11-18 in the [integrated evidence](m02-foundation-evidence.md). Restore verification remains pending.

## Scope

Qualified fixture run `m02-20261116-a` uses Docker Engine 29.9.3 on Linux amd64 and two synthetic databases per engine. The internal-only network is `bkplight-m02-20261116-a`. The `-pg` and `-mongo` services attach exclusively to it and publish no ports. Their `-pgdata` and `-mongodata` named volumes and the network and server containers carry `bkplight.fixture=m02-20261116-a`. Observed headroom on the disposable host was approximately 187 GiB available on the Docker filesystem and 10.9 GiB available RAM. No production versions, quotas or throughput limits were measured.

| Purpose | Fixture version | Official image digest |
|---|---|---|
| PostgreSQL server and supported client | PostgreSQL and `pg_dump` 16.16 | `postgres@sha256:dd2bf3ce2dc83a81674cf7f217fcfd8a5009a4b325dda5b843bfee82a06cff6f` |
| PostgreSQL older-client negative case | `pg_dump` 15.20 against PostgreSQL 16.16 | `postgres@sha256:2663a9f0fde52de94f5dad3603a1942359f49472f1017c1a6d64f66bfedacb40` |
| MongoDB server and supported client | Standalone MongoDB 7.0.41 and Database Tools 100.18.0 | `mongo@sha256:52ba5332636758f2375228827d5cf7460e25c02063ba19c243e5d262cf4e7924` |

The application’s encrypted staging dependency is `filippo.io/age v1.3.2` from `go.mod`. This native-tool check runs separately from the application encryption and orchestration fixtures.

## Cases

| Engine and selected database | Synthetic scope | Size metric |
|---|---|---|
| PostgreSQL `fixture_alpha` | `public.events`, 10,000 rows, payload index | 9,550,871 database bytes during the passing run |
| PostgreSQL `fixture_beta` | `public.measurements`, 5,000 rows, value index | 8,379,415 database bytes |
| MongoDB `fixture_alpha` | `events`, 1,000 documents, payload index | 36,893 `dataSize` bytes |
| MongoDB `fixture_beta` | `measurements`, 500 documents, value index | 12,500 `dataSize` bytes |

PostgreSQL `pg_dump -Fc` runs once per selected database with the private backup account. The harness inspects the archive database name and table/index entries with `pg_restore --list`, then reads the data stream to count rows and exclude an open transaction's marker. The fixture administrator writes repeatedly to the synthetic alpha row in a separate transaction and rolls it back. The backup account is denied a nonexecuting `EXPLAIN DELETE` on the source table. Client 15.20 against server 16.16 fails with the sanitized class `server version mismatch`. These cases establish a per-database snapshot. PostgreSQL documents support for concurrent readers and writers and refusal to dump a server newer than the client's major version. [PostgreSQL pg_dump documentation](https://www.postgresql.org/docs/current/app-pgdump.html)

MongoDB `mongodump --archive --gzip --db` runs once per selected database with the private backup account. An unauthenticated export fails. The bounded writer makes committed updates to a temporary field on an existing synthetic alpha document and removes the field when done. Successful dumps report the expected namespace and document count, and their gzip streams pass integrity checks. The standalone live dump must carry `mongo_live_not_guaranteed`. MongoDB documents that consistent oplog-backed dumping requires a replica-set member and conflicts with database-scoped `--db`. The pair under test is covered by Database Tools 100.18.0's documented support for MongoDB 9.0 and prior supported releases. An incompatible MongoDB client/server pair was not exercised. [MongoDB Database Tools release notes](https://www.mongodb.com/docs/database-tools/release-notes/database-tools-changelog/) · [mongodump documentation](https://www.mongodb.com/docs/database-tools/mongodump/)

## Repetition

Use the [native Linux development instructions](../03-planning/development-environment.md#m02-disposable-database-fixture). The test consumes the existing label-scoped, synthetic seed and reads the fixture credentials via private server-side files. The ordinary offline integration run skips this test. The focused fixture run qualifies these image, tool and topology combinations only. [BkpLight application archive acceptance](m02-foundation-evidence.md) is separate; isolated restore and production acceptance remain unverified.

## Observed verification

After syncing the managed checkout to the private native Ubuntu WSL snapshot, `BKPLIGHT_FIXTURE_SSH_CONFIG=/home/hemal/.bkplight-m02-fixture-ssh/config GOTOOLCHAIN=local TMPDIR=/tmp go test ./tests/integration -run TestBackupFixture -count=1 -timeout 160s -v` passed on 2026-11-16 (`TestBackupFixture` 76.13 s; package 76.647 s). After review-driven cleanup and error-handling fixes, the same test passed again (`TestBackupFixture` 93.32 s; package 93.799 s). Both final markers were `fixture checks passed`. On that final tree the standard full suite with the opt-in variable unset, `go vet ./...` and `go build ./cmd/bkplight` passed. Earlier fixture attempts failed on container UID ownership, missing MongoDB client connection arguments, and an 85-second remote timeout; these were fixed or bounded by the recorded 160-second test timeout. The database containers and volumes remain for T04-T07. No BkpLight-produced backup or isolated restore has passed yet.
