#!/usr/bin/env bash
set -Eeuo pipefail
umask 077

# The private directory is prepared outside Git. It holds pg.yaml,
# mongo.yaml, identity, an executable static age CLI and referenced secrets.
# Each YAML uses /acceptance/{pg,mongo}-{state,staging,logs,run} paths and
# /fixture-private for credentials/signing key. The two local-only jobs are named pg_acceptance and
# mongo_acceptance and select fixture_alpha and fixture_beta.
root=$1
upload=$2
fixture=bkplight-m02-20261116-a
label=m02-20261116-a
# Decrypted archive bytes must not land on the server's persistent filesystem.
mountpoint -q /dev/shm
scratch=$(mktemp -d /dev/shm/bkplight-acceptance.XXXXXXXX)
run_root=
diagnostics=$scratch/diagnostics
pg_container=
mongo_container=
cleanup() {
  local result=$?
  trap - EXIT
  for container in "$pg_container" "$mongo_container"; do
    if [[ "$container" =~ ^[0-9a-f]{64}$ ]]; then
      timeout 10 docker stop "$container" >/dev/null 2>&1 || true
    fi
  done
  rm -rf -- "$scratch"
  if [[ -n "$run_root" && "$run_root" == "$root"/acceptance-run.* ]]; then
    rm -rf -- "$run_root"
  fi
  exit "$result"
}
trap cleanup EXIT
exec 2>"$diagnostics"
report_failure() {
  printf 'integrated acceptance failed at script line %s\n' "$1"
  # CLI errors are public safeerr codes/fields. Do not print Docker or native
  # tool stderr; accept only the public error grammar.
  if test -s "$scratch/cli-error"; then
    grep -E '^(invalid_config|denied|conflict|busy|unavailable|not_found|not_implemented|internal)(: [A-Za-z0-9_.\[\]]+)?$' "$scratch/cli-error" | head -n 1 || true
  fi
  if test -s "$scratch/archive-list"; then
    for class in 'authentication' 'not authorized' 'server selection' 'connection refused' 'unknown option' 'error parsing' 'Failed:' 'cannot'; do
      if grep -Fqi "$class" "$scratch/archive-list"; then
        printf 'archive inspector category: %s\n' "$class"
      fi
    done
  fi
}
trap 'report_failure "$LINENO"' ERR

[[ "$root" =~ ^/[A-Za-z0-9_./-]+$ && "$root" != *..* ]]
upload_name=${upload##*/}
[[ "$upload" == "$root/$upload_name" && "$upload_name" =~ ^acceptance-upload\.[A-Za-z0-9]{8}$ ]]
bin="/fixture-private/$upload_name/bkplight"
for name in pg.yaml mongo.yaml identity age; do
  test -f "$root/$name"
done
test -x "$upload/bkplight"
test -x "$root/age"
run_root=$(mktemp -d "$root/acceptance-run.XXXXXXXX")
test "$(docker network inspect --format '{{.Internal}} {{index .Labels "bkplight.fixture"}}' "$fixture")" = "true $label"
for engine in pg mongo; do
  test "$(docker inspect --format '{{index .Config.Labels "bkplight.fixture"}} {{len .NetworkSettings.Networks}} {{if index .NetworkSettings.Networks "'"$fixture"'"}}member{{end}}' "$fixture-$engine")" = "$label 1 member"
  test -z "$(docker port "$fixture-$engine")"
done

pg_image=$(docker inspect --format '{{.Image}}' "$fixture-pg")
mongo_image=$(docker inspect --format '{{.Image}}' "$fixture-mongo")
run_engine() {
  local engine=$1 image=$2 job=$3 container run_id state
  local container_name="bkplight-m02-acceptance-$engine-$$"
  for kind in state staging logs run; do
    mkdir -p "$run_root/$engine-$kind"
    chmod 700 "$run_root/$engine-$kind"
  done
  # The service runs in an ephemeral client container attached only to the
  # qualified private network. Docker is given a fixed mount and no ports.
  local extra_mount=()
  if [[ "$engine" == mongo ]]; then
    # The fixture image owns mongodump as UID 1000. BkpLight's daemon runs as
    # the test operator UID, so mount an owner-controlled copy at that path.
    test -x "$root/mongodump"
    extra_mount=(--mount "type=bind,src=$root/mongodump,dst=/usr/bin/mongodump,readonly")
  fi
  container=$(docker run -d --rm --pull never --name "$container_name" \
    --network "$fixture" --label "bkplight.fixture=$label" \
    --user "$(id -u):$(id -g)" \
    "${extra_mount[@]}" \
    --mount "type=bind,src=$root,dst=/fixture-private,readonly" \
    --mount "type=bind,src=$run_root,dst=/acceptance" \
    "$image" "$bin" serve --config "/fixture-private/$engine.yaml")
  if [[ "$engine" == pg ]]; then pg_container=$container; else mongo_container=$container; fi
  local ready=
  for ((i=0; i<80; i++)); do
    if docker exec "$container" "$bin" health \
      --socket "/acceptance/$engine-run/control.sock" >"$scratch/health" 2>"$scratch/cli-error"; then
      ready=yes
      break
    fi
    sleep 0.25
  done
  test "$ready" = yes
  grep -q '"ready":true' "$scratch/health"
  echo "$engine daemon ready"

  local request_id="m02acceptance${engine}$$"
  docker exec "$container" "$bin" backup run "$job" "$request_id" \
    --socket "/acceptance/$engine-run/control.sock" >"$scratch/start" 2>"$scratch/cli-error"
  run_id=$(python3 -c 'import json,sys; print(json.load(sys.stdin)["data"]["id"])' <"$scratch/start")
  [[ "$run_id" =~ ^[0-9a-f]{32}$ ]]
  state=
  for ((i=0; i<200; i++)); do
    docker exec "$container" "$bin" history show "$run_id" \
      --socket "/acceptance/$engine-run/control.sock" >"$scratch/run" 2>"$scratch/cli-error"
    state=$(python3 -c 'import json,sys; print(json.load(sys.stdin)["data"]["state"])' <"$scratch/run")
    case "$state" in staged|failed|interrupted|cancelled) break;; esac
    sleep 0.5
  done
  test "$state" = staged
  docker exec "$container" "$bin" history artifacts "$run_id" \
    --socket "/acceptance/$engine-run/control.sock" >"$scratch/artifacts" 2>"$scratch/cli-error"
  python3 - "$engine" "$scratch/artifacts" >"$scratch/ids" <<'PY'
import json,sys
engine, path = sys.argv[1:]
items = json.load(open(path))["data"]
assert len(items) == 2, "expected one artifact per selected database"
assert {item["database_scope"] for item in items} == {"fixture_alpha", "fixture_beta"}
assert all(item["state"] == "staged" and item["ciphertext_size"] > 0 for item in items)
assert all(item["engine"] == ("postgres" if engine == "pg" else "mongo") for item in items)
for item in items:
    print(item["database_scope"], item["id"])
PY
  while read -r database artifact_id; do
    [[ "$artifact_id" =~ ^[0-9a-f]{32}$ ]]
    local ciphertext="$run_root/$engine-staging/$artifact_id.age"
    test -s "$ciphertext"
    # Decrypt on the disposable host; no identity or plaintext leaves it.
    docker run --rm --pull never --network none --user "$(id -u):$(id -g)" \
      --mount "type=bind,src=$root,dst=/fixture-private,readonly" \
      --mount "type=bind,src=$run_root,dst=/acceptance,readonly" \
      "$image" /fixture-private/age -d -i /fixture-private/identity \
      "/acceptance/$engine-staging/$artifact_id.age" >"$scratch/plain"
    test -s "$scratch/plain"
    if [[ "$engine" == pg ]]; then
      docker run --rm -i --pull never --network none "$image" pg_restore --list \
        <"$scratch/plain" >"$scratch/archive-list"
      grep -Eq "^; +dbname: $database$" "$scratch/archive-list"
      grep -q ' TABLE DATA ' "$scratch/archive-list"
    else
      gzip -t "$scratch/plain"
      local collection=events
      if [[ "$database" == fixture_beta ]]; then collection=measurements; fi
      # mongorestore's dry run needs a server handshake. It reports archive
      # namespaces without importing data, using the fixture's private network.
      docker run --rm -i --pull never --network "$fixture" --user "$(id -u):$(id -g)" \
        --mount "type=bind,src=$root,dst=/fixture-private,readonly" "$image" \
        mongorestore --archive --gzip --dryRun --verbose \
        --config=/fixture-private/mongo-tools.yaml --host=mongo \
        --username=fixture_backup --authenticationDatabase=admin \
        --nsInclude="$database.*" <"$scratch/plain" \
        >"$scratch/archive-list" 2>&1
      grep -Fq "$database.$collection" "$scratch/archive-list"
    fi
    : >"$scratch/plain"
    echo "$engine $database staged and native archive inspected"
  done <"$scratch/ids"
  docker stop "$container" > /dev/null
  if [[ "$engine" == pg ]]; then pg_container=; else mongo_container=; fi
}

run_engine pg "$pg_image" pg_acceptance
run_engine mongo "$mongo_image" mongo_acceptance
echo 'integrated acceptance passed'
