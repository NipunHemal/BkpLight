#!/usr/bin/env bash
set -Eeuo pipefail
umask 077

root=$1
upload=$2
fixture=bkplight-m02-20261116-a
label=m02-20261116-a
scratch=$(mktemp -d)
run_root=
container=
writer_pid=
mongo_touched=
mongo_image=
mongo_field="m02EdgeAcceptance$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')"
cleanup_mongo_field() {
  [[ "$mongo_touched" == yes && -n "$mongo_image" ]] || return 0
  timeout 15 docker run --rm --pull never --network "$fixture" \
    --label "bkplight.fixture=$label" \
    -e "BKPLIGHT_EDGE_FIELD=$mongo_field" \
    --mount "type=bind,src=$HOME/.bkplight-fixtures/$label/mongo-root,dst=/fixture-owner,readonly" \
    "$mongo_image" mongosh --host mongo --quiet --eval '
      const password = require("fs").readFileSync("/fixture-owner", "utf8").trim();
      const admin = db.getSiblingDB("admin");
      const auth = admin.auth("fixture_admin", password);
      if (auth !== 1 && auth?.ok !== 1) quit(1);
      const field = process.env.BKPLIGHT_EDGE_FIELD;
      db.getSiblingDB("fixture_alpha").events.updateOne({_id: 1}, {$unset: {[field]: ""}});
    ' >/dev/null 2>&1 || true
}
cleanup() {
  local result=$?
  trap - EXIT
  if [[ "$container" =~ ^[0-9a-f]{64}$ ]]; then
    timeout 10 docker stop "$container" >/dev/null 2>&1 || true
  fi
  if [[ -n "$writer_pid" ]]; then
    wait "$writer_pid" 2>/dev/null || true
  fi
  cleanup_mongo_field
  rm -rf -- "$scratch"
  if [[ -n "$run_root" && "$run_root" == "$root"/edge-run.* ]]; then
    rm -rf -- "$run_root"
  fi
  exit "$result"
}
trap cleanup EXIT
exec 2>"$scratch/diagnostics"
trap 'printf "edge acceptance failed at line %s\n" "$LINENO"' ERR

[[ "$root" =~ ^/[A-Za-z0-9_./-]+$ && "$root" != *..* ]]
upload_name=${upload##*/}
[[ "$upload" == "$root/$upload_name" && "$upload_name" =~ ^acceptance-upload\.[A-Za-z0-9]{8}$ ]]
test -x "$upload/bkplight"
for name in pg.yaml mongo.yaml mongodump mongo-tools.yaml signing; do test -f "$root/$name"; done
test -f "$HOME/.bkplight-fixtures/$label/mongo-root"
test "$(docker network inspect --format '{{.Internal}} {{index .Labels "bkplight.fixture"}}' "$fixture")" = "true $label"
for engine in pg mongo; do
  test "$(docker inspect --format '{{index .Config.Labels "bkplight.fixture"}} {{len .NetworkSettings.Networks}} {{if index .NetworkSettings.Networks "'"$fixture"'"}}member{{end}}' "$fixture-$engine")" = "$label 1 member"
  test -z "$(docker port "$fixture-$engine")"
done
pg_image=$(docker inspect --format '{{.Image}}' "$fixture-pg")
mongo_image=$(docker inspect --format '{{.Image}}' "$fixture-mongo")
run_root=$(mktemp -d "$root/edge-run.XXXXXXXX")
bin="/fixture-private/$upload_name/bkplight"

await_ready() {
  local ready=
  for ((i=0; i<80; i++)); do
    if docker exec "$container" "$bin" health --socket "$socket" \
      >"$scratch/health" 2>"$scratch/cli-error"; then
      ready=yes
      break
    fi
    sleep 0.25
  done
  test "$ready" = yes
  grep -q '"ready":true' "$scratch/health"
}
submit_and_await() {
  local job=$1 request=$2 want=$3 state=
  docker exec "$container" "$bin" backup run "$job" "$request" \
    --socket "$socket" >"$scratch/start" 2>"$scratch/cli-error"
  local run_id
  run_id=$(python3 -c 'import json,sys; print(json.load(sys.stdin)["data"]["id"])' <"$scratch/start")
  [[ "$run_id" =~ ^[0-9a-f]{32}$ ]]
  for ((i=0; i<200; i++)); do
    docker exec "$container" "$bin" history show "$run_id" --socket "$socket" \
      >"$scratch/run" 2>"$scratch/cli-error"
    state=$(python3 -c 'import json,sys; print(json.load(sys.stdin)["data"]["state"])' <"$scratch/run")
    case "$state" in staged|failed|interrupted|cancelled) break;; esac
    sleep 0.5
  done
  test "$state" = "$want"
  docker exec "$container" "$bin" history artifacts "$run_id" --socket "$socket" \
    >"$scratch/artifacts" 2>"$scratch/cli-error"
  python3 - "$scratch/artifacts" "$want" <<'PY'
import json,sys
items = json.load(open(sys.argv[1]))['data']
assert len(items) == 2 and {i['database_scope'] for i in items} == {'fixture_alpha', 'fixture_beta'}
assert all(i['state'] == ('staged' if sys.argv[2] == 'staged' else 'failed') for i in items)
PY
}

# Use a wrapped trusted tool to mark the actual MongoDB dump invocation. The
# image's binary is owner-controlled in the private fixture and mounted over
# /usr/bin/mongodump; the wrapper itself occupies /usr/local/bin/mongodump.
mongo_root="$run_root/mongo"
mkdir -m 700 "$mongo_root"
for kind in state staging logs run; do mkdir -m 700 "$mongo_root/mongo-$kind"; done
cp -- "$root/mongo.yaml" "$mongo_root/config.yaml"
sed -i 's@tool_path: /usr/bin/mongodump@tool_path: /usr/local/bin/mongodump@' "$mongo_root/config.yaml"
cat >"$mongo_root/wrapper" <<'SH'
#!/bin/sh
case "$*" in *--version*) exec /usr/bin/mongodump "$@" ;; esac
: >/acceptance/dump-started
exec /usr/bin/mongodump "$@"
SH
chmod 700 "$mongo_root/wrapper"
socket=/acceptance/mongo-run/control.sock
container=$(docker run -d --rm --pull never --name "bkplight-m02-edge-mongo-$$" \
  --network "$fixture" --label "bkplight.fixture=$label" \
  --user "$(id -u):$(id -g)" \
  --mount "type=bind,src=$root/mongodump,dst=/usr/bin/mongodump,readonly" \
  --mount "type=bind,src=$mongo_root/wrapper,dst=/usr/local/bin/mongodump,readonly" \
  --mount "type=bind,src=$root,dst=/fixture-private,readonly" \
  --mount "type=bind,src=$mongo_root,dst=/acceptance" \
  "$mongo_image" "$bin" serve --config /acceptance/config.yaml)
await_ready

# Prove this random field is absent before this run takes cleanup ownership.
docker run --rm --pull never --network "$fixture" \
  --label "bkplight.fixture=$label" \
  -e "BKPLIGHT_EDGE_FIELD=$mongo_field" \
  --mount "type=bind,src=$HOME/.bkplight-fixtures/$label/mongo-root,dst=/fixture-owner,readonly" \
  "$mongo_image" mongosh --host mongo --quiet --eval '
    const password = require("fs").readFileSync("/fixture-owner", "utf8").trim();
    const admin = db.getSiblingDB("admin");
    const auth = admin.auth("fixture_admin", password);
    if (auth !== 1 && auth?.ok !== 1) quit(1);
    const row = db.getSiblingDB("fixture_alpha").events.findOne({_id: 1});
    if (!row || row[process.env.BKPLIGHT_EDGE_FIELD] !== undefined) quit(1);
  ' >"$scratch/precheck" 2>"$scratch/precheck-error"
mongo_touched=yes
docker run --rm --pull never --network "$fixture" \
  --label "bkplight.fixture=$label" \
  -e "BKPLIGHT_EDGE_FIELD=$mongo_field" \
  --mount "type=bind,src=$HOME/.bkplight-fixtures/$label/mongo-root,dst=/fixture-owner,readonly" \
  "$mongo_image" mongosh --host mongo --quiet --eval '
    const password = require("fs").readFileSync("/fixture-owner", "utf8").trim();
    const admin = db.getSiblingDB("admin");
    const auth = admin.auth("fixture_admin", password);
    if (auth !== 1 && auth?.ok !== 1) quit(1);
    const events = db.getSiblingDB("fixture_alpha").events;
    const row = {_id: 1};
    const field = process.env.BKPLIGHT_EDGE_FIELD;
    if (!events.findOne(row) || events.findOne(row)[field] !== undefined) quit(1);
    try {
      for (let i = 0; i < 80; i++) {
        if (events.updateOne(row, {$set: {[field]: i}}).modifiedCount !== 1) quit(1);
        if (i === 0) print("writer-ready");
        sleep(250);
      }
    } finally {
      events.updateOne(row, {$unset: {[field]: ""}});
    }
    print("writer-finished");
  ' >"$scratch/writer" 2>"$scratch/writer-error" &
writer_pid=$!
for ((i=0; i<100; i++)); do
  grep -Fxq writer-ready "$scratch/writer" 2>/dev/null && break
  kill -0 "$writer_pid" 2>/dev/null || break
  sleep 0.1
done
grep -Fxq writer-ready "$scratch/writer"
kill -0 "$writer_pid"

# Submit once, then prove that the actual dump begins before the bounded
# writer exits. The two databases are selected by the approved private YAML.
docker exec "$container" "$bin" backup run mongo_acceptance "m02edgemongo$$" \
  --socket "$socket" >"$scratch/start" 2>"$scratch/cli-error"
run_id=$(python3 -c 'import json,sys; print(json.load(sys.stdin)["data"]["id"])' <"$scratch/start")
[[ "$run_id" =~ ^[0-9a-f]{32}$ ]]
for ((i=0; i<100; i++)); do test -f "$mongo_root/dump-started" && break; sleep 0.05; done
test -f "$mongo_root/dump-started"
kill -0 "$writer_pid" 2>/dev/null
if grep -Fxq writer-finished "$scratch/writer"; then exit 1; fi
for ((i=0; i<200; i++)); do
  docker exec "$container" "$bin" history show "$run_id" --socket "$socket" \
    >"$scratch/run" 2>"$scratch/cli-error"
  state=$(python3 -c 'import json,sys; print(json.load(sys.stdin)["data"]["state"])' <"$scratch/run")
  case "$state" in staged|failed|interrupted|cancelled) break;; esac
  sleep 0.5
done
test "$state" = staged
docker exec "$container" "$bin" history artifacts "$run_id" --socket "$socket" \
  >"$scratch/artifacts" 2>"$scratch/cli-error"
python3 - "$scratch/artifacts" <<'PY'
import json,sys
items = json.load(open(sys.argv[1]))['data']
assert len(items) == 2 and {i['database_scope'] for i in items} == {'fixture_alpha', 'fixture_beta'}
assert all(i['state'] == 'staged' and i['engine'] == 'mongo' and i['consistency'] == 'mongo_live_not_guaranteed' and i['ciphertext_size'] > 0 for i in items)
PY
wait "$writer_pid"
writer_pid=
cleanup_mongo_field
docker run --rm --pull never --network "$fixture" \
  --label "bkplight.fixture=$label" \
  -e "BKPLIGHT_EDGE_FIELD=$mongo_field" \
  --mount "type=bind,src=$HOME/.bkplight-fixtures/$label/mongo-root,dst=/fixture-owner,readonly" \
  "$mongo_image" mongosh --host mongo --quiet --eval '
    const password = require("fs").readFileSync("/fixture-owner", "utf8").trim();
    const admin = db.getSiblingDB("admin");
    const auth = admin.auth("fixture_admin", password);
    if (auth !== 1 && auth?.ok !== 1) quit(1);
    const row = db.getSiblingDB("fixture_alpha").events.findOne({_id: 1});
    if (!row || row[process.env.BKPLIGHT_EDGE_FIELD] !== undefined) quit(1);
  ' >"$scratch/cleanup-check" 2>"$scratch/cleanup-error"
mongo_touched=
docker stop "$container" >/dev/null
container=
echo 'MongoDB local backup staged while writer remained active at dump start'

# Fill only a tiny Docker tmpfs mounted over the test client's staging path.
# The real host filesystem and database volumes are not filled. BkpLight's
# configured budget remains large, so this is physical free-space refusal.
pg_root="$run_root/pg"
mkdir -m 700 "$pg_root"
for kind in state staging logs run; do mkdir -m 700 "$pg_root/pg-$kind"; done
cp -- "$root/pg.yaml" "$pg_root/config.yaml"
sed -i 's/min_free_bytes: 1048576/min_free_bytes: 1/' "$pg_root/config.yaml"
socket=/acceptance/pg-run/control.sock
container=$(docker run -d --rm --pull never --name "bkplight-m02-edge-disk-$$" \
  --network "$fixture" --label "bkplight.fixture=$label" \
  --user "$(id -u):$(id -g)" \
  --mount "type=bind,src=$root,dst=/fixture-private,readonly" \
  --mount "type=bind,src=$pg_root,dst=/acceptance" \
  --tmpfs "/acceptance/pg-staging:rw,size=4096,mode=0700,uid=$(id -u),gid=$(id -g)" \
  "$pg_image" "$bin" serve --config /acceptance/config.yaml)
await_ready
test "$(docker exec "$container" stat -f -c %T /acceptance/pg-staging)" = tmpfs
if docker exec "$container" dd if=/dev/zero of=/acceptance/pg-staging/test-fill bs=4096 count=2 \
    >"$scratch/fill-output" 2>"$scratch/fill-error"; then
  exit 1
fi
grep -Fq 'No space left on device' "$scratch/fill-error"
test "$(docker exec "$container" df -B1 --output=avail /acceptance/pg-staging | tail -n 1 | tr -d ' ')" = 0
submit_and_await pg_acceptance "m02edgedisk$$" failed
test -z "$(docker exec "$container" sh -c 'find /acceptance/pg-staging -maxdepth 1 -type f -name "*.age" -print')"
docker stop "$container" >/dev/null
container=
echo 'full test-owned tmpfs refused backup without staged artifacts; write-time ENOSPC unproven'

echo 'edge acceptance passed'
