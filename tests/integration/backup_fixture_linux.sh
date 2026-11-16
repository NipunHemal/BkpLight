#!/usr/bin/env bash
set -Eeuo pipefail
# Stdout carries explicitly selected fixture evidence. Tool diagnostics can
# include connection details and stay in the private temporary directory.
umask 077
scratch=$(mktemp -d)
writer=
mongo_writer_started=
cleanup() {
  local result=$?
  trap - EXIT
  for cidfile in "$scratch/pg.cid" "$scratch/mongo.cid"; do
    if [[ -s "$cidfile" ]]; then
      local cid
      cid=$(<"$cidfile")
      if [[ "$cid" =~ ^[0-9a-f]{64}$ ]]; then
        timeout 8 docker rm -f "$cid" >/dev/null 2>&1 || true
      fi
    fi
  done
  if [[ -n "$writer" ]]; then
    wait "$writer" 2>/dev/null || true
  fi
  if [[ "$mongo_writer_started" == yes ]]; then
    timeout 12 docker run --rm --cidfile "$scratch/cleanup.cid" --pull never \
      --network "$fixture" --label "bkplight.fixture=$label" \
      --mount "type=bind,src=$secrets/mongo-root,dst=/fixture-owner,readonly" \
      "$mongo_image" mongosh --host mongo --quiet --eval '
        const password = require("fs").readFileSync("/fixture-owner", "utf8").trim();
        const admin = db.getSiblingDB("admin");
        const auth = admin.auth("fixture_admin", password);
        if (auth !== 1 && auth?.ok !== 1) quit(1);
        db.getSiblingDB("fixture_alpha").events.updateOne({_id: 1}, {$unset: {m02Qualification: ""}});
      ' >/dev/null 2>&1 || true
    if [[ -s "$scratch/cleanup.cid" ]]; then
      local cleanup_cid
      cleanup_cid=$(<"$scratch/cleanup.cid")
      if [[ "$cleanup_cid" =~ ^[0-9a-f]{64}$ ]]; then
        timeout 8 docker rm -f "$cleanup_cid" >/dev/null 2>&1 || true
      fi
    fi
  fi
  rm -f -- "$scratch"/{dump,diagnostics,inventory,writer,pg.cid,mongo.cid,cleanup.cid}
  rmdir -- "$scratch"
  exit "$result"
}
trap cleanup EXIT
exec 2>"$scratch/diagnostics"
trap 'printf "fixture check failed at script line %s\n" "$LINENO"' ERR

echo 'qualifying network isolation'
fixture=bkplight-m02-20261116-a
label=m02-20261116-a
pg=$fixture-pg
mongo=$fixture-mongo
secrets=$HOME/.bkplight-fixtures/$label
test "$(docker network inspect --format '{{.Internal}} {{index .Labels "bkplight.fixture"}}' "$fixture")" = "true $label"
exec 9>"$secrets/qualification.lock"
flock -n 9
for engine in "$pg" "$mongo"; do
  test "$(docker inspect --format '{{index .Config.Labels "bkplight.fixture"}} {{len .NetworkSettings.Networks}} {{if index .NetworkSettings.Networks "'"$fixture"'"}}member{{end}}' "$engine")" = "$label 1 member"
  test -z "$(docker port "$engine")"
done
echo 'internal network and unpublished ports verified'
docker version --format 'Docker Engine {{.Server.Version}} {{.Server.Os}}/{{.Server.Arch}}'
df -Pk /var/lib/docker | awk 'NR==2 {print "Docker available KiB: " $4}'
awk '/^MemAvailable:/ {print "RAM available KiB: " $2}' /proc/meminfo
for volume in "$fixture-pgdata" "$fixture-mongodata"; do
  test "$(docker volume inspect --format '{{index .Labels "bkplight.fixture"}}' "$volume")" = "$label"
done

pg_image=$(docker inspect --format '{{.Image}}' "$pg")
mongo_image=$(docker inspect --format '{{.Image}}' "$mongo")
pg_old=postgres@sha256:2663a9f0fde52de94f5dad3603a1942359f49472f1017c1a6d64f66bfedacb40
for image in "$pg_image" "$mongo_image" "$pg_old"; do
  docker image inspect --format '{{index .RepoDigests 0}} {{.Architecture}}' "$image"
done
pg_old=$(docker image inspect --format '{{.Id}}' "$pg_old")

pg_client() {
  local image=$1
  shift
  docker run --rm --pull never --network "$fixture" --label "bkplight.fixture=$label" \
    --mount "type=bind,src=$secrets/pgpass,dst=/fixture-pgpass,readonly" \
    -e PGPASSFILE=/fixture-pgpass "$image" "$@"
}

mongo_client() {
  docker run --rm --pull never --network "$fixture" --label "bkplight.fixture=$label" \
    --mount "type=bind,src=$secrets/mongo-tools.yaml,dst=/fixture-tools.yaml,readonly" \
    "$mongo_image" "$@"
}

ready_writer() {
  local pid=$1
  for ((attempt=0; attempt<100; attempt++)); do
    kill -0 "$pid" 2>/dev/null || return 1
    if grep -Fxq writer-ready "$scratch/writer"; then
      return
    fi
    sleep 0.1
  done
  return 1
}

echo 'qualifying PostgreSQL inventory and permissions'
pg_client "$pg_image" pg_dump --version
pg_client "$pg_old" pg_dump --version
pg_client "$pg_image" psql -XwAt -h pg -U fixture_backup -d fixture_alpha -c 'SHOW server_version'
for scope in fixture_alpha:events:10000 fixture_beta:measurements:5000; do
  IFS=: read -r database table count <<<"$scope"
  result=$(pg_client "$pg_image" psql -XwAt -h pg -U fixture_backup -d "$database" \
    -c "SELECT count(*), pg_database_size(current_database()) FROM public.$table")
  [[ "$result" =~ ^$count\|[0-9]+$ ]]
  echo "PostgreSQL $database.$table rows|database-bytes $result"
done
if pg_client "$pg_image" psql -XwAt -h pg -U fixture_backup -d fixture_alpha \
  -c 'EXPLAIN DELETE FROM public.events' > /dev/null 2>"$scratch/inventory"; then
  exit 1
fi
grep -Fq 'permission denied for table events' "$scratch/inventory"
echo 'PostgreSQL read account denied DELETE planning'
if pg_client "$pg_old" pg_dump -w -h pg -U fixture_backup -Fc fixture_alpha \
  > /dev/null 2>"$scratch/inventory"; then
  exit 1
fi
grep -Fq 'server version mismatch' "$scratch/inventory"
echo 'PostgreSQL older client refused newer server'

echo 'qualifying PostgreSQL archives during a bounded writer transaction'
docker run --rm -i --cidfile "$scratch/pg.cid" --pull never --network "$fixture" --label "bkplight.fixture=$label" \
  --mount "type=bind,src=$secrets/pg-root,dst=/fixture-owner,readonly" \
  "$pg_image" sh -ec 'export PGPASSWORD="$(cat /fixture-owner)"; exec psql -XwAt -v ON_ERROR_STOP=1 -h pg -U fixture_admin -d fixture_alpha' \
  >"$scratch/writer" <<'SQL' &
BEGIN;
UPDATE public.events SET payload = payload || '-qualification' WHERE id = 1;
\echo writer-ready
DO $writer$
BEGIN
  FOR i IN 1..40 LOOP
    UPDATE public.events SET payload = payload || '-' WHERE id = 1;
    PERFORM pg_sleep(0.25);
  END LOOP;
END
$writer$;
ROLLBACK;
SQL
writer=$!
ready_writer "$writer"
for scope in fixture_alpha:events:10000 fixture_beta:measurements:5000; do
  IFS=: read -r database table count <<<"$scope"
  pg_client "$pg_image" pg_dump -w -h pg -U fixture_backup -Fc "$database" >"$scratch/dump"
  test -s "$scratch/dump"
  docker run --rm -i --pull never --network none "$pg_image" pg_restore --list \
    <"$scratch/dump" >"$scratch/inventory"
  grep -Eq "^; +dbname: $database$" "$scratch/inventory"
  test "$(awk '/ TABLE DATA / {print $7}' "$scratch/inventory")" = "$table"
  grep -Eq " INDEX public ${table}_" "$scratch/inventory"
  docker run --rm -i --pull never --network none "$pg_image" pg_restore --data-only --file=- \
    <"$scratch/dump" >"$scratch/inventory"
  test "$(awk '/^COPY / {copy=1; next} /^\\\.$/ {copy=0} copy {rows++} END {print rows}' "$scratch/inventory")" = "$count"
  if grep -Fq -- '-qualification' "$scratch/inventory"; then
    exit 1
  fi
  echo "PostgreSQL verified $database.$table archive has $count rows and an index"
done
wait "$writer"
writer=

echo 'qualifying MongoDB tool, topology and inventory'
mongo_client mongodump --version | sed -n '1p'
docker exec "$mongo" mongod --version | sed -n '1p'
: >"$scratch/diagnostics"
mongo_owner() {
  local script
  script=$(cat)
  docker run --rm --cidfile "$scratch/mongo.cid" --pull never --network "$fixture" --label "bkplight.fixture=$label" \
    --mount "type=bind,src=$secrets/mongo-root,dst=/fixture-owner,readonly" \
    "$mongo_image" mongosh --host mongo --quiet --eval "$script"
}
if ! mongo_owner >"$scratch/inventory" <<'JS'
const password = require("fs").readFileSync("/fixture-owner", "utf8").trim();
const admin = db.getSiblingDB("admin");
const auth = admin.auth("fixture_admin", password);
if (auth !== 1 && auth?.ok !== 1) quit(1);
const topology = admin.runCommand({hello: 1});
if (!topology.ok || topology.setName || topology.msg === "isdbgrid") quit(1);
print("MongoDB standalone");
for (const [database, collection, count] of [
  ["fixture_alpha", "events", 1000], ["fixture_beta", "measurements", 500]
]) {
  const source = db.getSiblingDB(database);
  const stats = source.stats();
  if (source[collection].countDocuments({}) !== count || source[collection].getIndexes().length < 2) quit(1);
  print("MongoDB " + database + "." + collection + " docs|data-bytes " + count + "|" + stats.dataSize);
}
JS
then
  if grep -Eqi 'Authentication failed' "$scratch/diagnostics"; then
    echo 'MongoDB inventory credentials rejected'
  elif grep -Eqi 'permission denied|ENOENT|EACCES' "$scratch/diagnostics"; then
    echo 'MongoDB inventory private file or source script could not be opened'
  elif grep -Eqi 'connection|timed out|ENOTFOUND' "$scratch/diagnostics"; then
    echo 'MongoDB inventory connection failed'
  elif grep -Eqi 'SyntaxError|TypeError|ReferenceError' "$scratch/diagnostics"; then
    echo 'MongoDB inventory script failed to evaluate'
  else
    echo 'MongoDB inventory validation failed'
  fi
  exit 1
fi
grep -Fx 'MongoDB standalone' "$scratch/inventory"
rm -f -- "$scratch/mongo.cid"
grep -E '^MongoDB fixture_alpha\.events docs\|data-bytes 1000\|[0-9]+$' "$scratch/inventory"
grep -E '^MongoDB fixture_beta\.measurements docs\|data-bytes 500\|[0-9]+$' "$scratch/inventory"
if mongo_client mongodump --host mongo --db fixture_alpha --archive --gzip \
  > /dev/null 2>"$scratch/inventory"; then
  exit 1
fi
grep -Eqi 'requires authentication|unauthorized|not authorized' "$scratch/inventory"
echo 'MongoDB unauthenticated dump refused'

echo 'qualifying MongoDB archives during bounded synthetic writes'
: >"$scratch/diagnostics"
mongo_writer_started=yes
mongo_owner >"$scratch/writer" <<'JS' &
const password = require("fs").readFileSync("/fixture-owner", "utf8").trim();
const auth = db.getSiblingDB("admin").auth("fixture_admin", password);
if (auth !== 1 && auth?.ok !== 1) quit(1);
const events = db.getSiblingDB("fixture_alpha").events;
const row = {_id: 1};
if (!events.findOne(row) || events.findOne(row).m02Qualification !== undefined) quit(1);
try {
  for (let i = 0; i < 40; i++) {
    if (events.updateOne(row, {$set: {m02Qualification: i}}).modifiedCount !== 1) throw Error("writer update failed");
    if (i === 0) print("writer-ready");
    sleep(250);
  }
} finally {
  events.updateOne(row, {$unset: {m02Qualification: ""}});
}
JS
writer=$!
if ! ready_writer "$writer"; then
  if grep -Eqi 'Authentication failed' "$scratch/diagnostics"; then
    echo 'MongoDB writer authentication failed'
  elif grep -Eqi 'permission denied|ENOENT|EACCES' "$scratch/diagnostics"; then
    echo 'MongoDB writer private file could not be opened'
  else
    echo 'MongoDB writer did not become ready'
  fi
  wait "$writer" || true
  exit 1
fi
echo 'MongoDB writer ready'
for scope in fixture_alpha:events:1000 fixture_beta:measurements:500; do
  IFS=: read -r database collection count <<<"$scope"
  if ! mongo_client mongodump --config /fixture-tools.yaml --host mongo \
    --username fixture_backup --authenticationDatabase admin --db "$database" --archive --gzip \
    >"$scratch/dump" 2>"$scratch/inventory"; then
    echo "MongoDB $database dump command failed"
    exit 1
  fi
  echo "MongoDB $database dump completed"
  gzip -t "$scratch/dump"
  if ! grep -Fq "$database.$collection" "$scratch/inventory" ||
     ! grep -Fq "$count documents" "$scratch/inventory"; then
    echo "MongoDB $database dump count not confirmed"
    exit 1
  fi
  echo "MongoDB verified $database.$collection export of $count documents"
done
wait "$writer"
writer=
echo 'fixture checks passed'
