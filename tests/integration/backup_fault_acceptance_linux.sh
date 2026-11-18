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
image=
cleanup() {
  local result=$?
  trap - EXIT
  if [[ "$container" =~ ^[0-9a-f]{64}$ ]]; then
    timeout 10 docker stop "$container" >/dev/null 2>&1 || true
  fi
  if [[ -n "$writer_pid" ]]; then
    wait "$writer_pid" 2>/dev/null || true
  fi
  rm -rf -- "$scratch"
  if [[ -n "$run_root" && "$run_root" == "$root"/fault-run.* ]]; then
    rm -rf -- "$run_root"
  fi
  exit "$result"
}
trap cleanup EXIT
exec 2>"$scratch/diagnostics"
trap 'printf "fault acceptance failed at line %s\n" "$LINENO"' ERR

[[ "$root" =~ ^/[A-Za-z0-9_./-]+$ && "$root" != *..* ]]
upload_name=${upload##*/}
[[ "$upload" == "$root/$upload_name" && "$upload_name" =~ ^acceptance-upload\.[A-Za-z0-9]{8}$ ]]
test -x "$upload/bkplight"
test -f "$root/pg.yaml"
test -f "$root/pgpass"
test "$(docker network inspect --format '{{.Internal}} {{index .Labels "bkplight.fixture"}}' "$fixture")" = "true $label"
for engine in pg mongo; do
  test "$(docker inspect --format '{{index .Config.Labels "bkplight.fixture"}} {{len .NetworkSettings.Networks}} {{if index .NetworkSettings.Networks "'"$fixture"'"}}member{{end}}' "$fixture-$engine")" = "$label 1 member"
  test -z "$(docker port "$fixture-$engine")"
done
image=$(docker inspect --format '{{.Image}}' "$fixture-pg")
run_root=$(mktemp -d "$root/fault-run.XXXXXXXX")
bin="/fixture-private/$upload_name/bkplight"

prepare_case() {
  local name=$1 kind
  case_root="$run_root/$name"
  mkdir -m 700 "$case_root"
  for kind in pg-state pg-staging pg-logs pg-run secret; do
    mkdir -m 700 "$case_root/$kind"
  done
  cp -- "$root/pg.yaml" "$case_root/config.yaml"
  cp -- "$root/pgpass" "$case_root/secret/pgpass"
  cp -- "$root/signing" "$case_root/secret/signing"
  chmod 600 "$case_root/config.yaml" "$case_root/secret/pgpass" "$case_root/secret/signing"
  # Each case owns credentials and a separate state/staging/log/socket tree.
  sed -i \
    -e 's@secret_roots: \[/fixture-private\]@secret_roots: [/acceptance/secret]@' \
    -e 's@/fixture-private/pgpass@/acceptance/secret/pgpass@' \
    -e 's@/fixture-private/signing@/acceptance/secret/signing@' \
    "$case_root/config.yaml"
}

start_daemon() {
  local name=$1 extra=()
  if test -f "$case_root/wrapper"; then
    extra=(--mount "type=bind,src=$case_root/wrapper,dst=/usr/local/bin/pg_dump,readonly")
  fi
  container=$(docker run -d --rm --pull never \
    --name "bkplight-m02-fault-$name-$$" \
    --network "$fixture" --label "bkplight.fixture=$label" \
    --user "$(id -u):$(id -g)" \
    "${extra[@]}" \
    --mount "type=bind,src=$root,dst=/fixture-private,readonly" \
    --mount "type=bind,src=$case_root,dst=/acceptance" \
    "$image" "$bin" serve --config /acceptance/config.yaml)
  local ready=
  for ((i=0; i<80; i++)); do
    if docker exec "$container" "$bin" health --socket /acceptance/pg-run/control.sock \
      >"$scratch/health" 2>"$scratch/cli-error"; then
      ready=yes
      break
    fi
    sleep 0.25
  done
  test "$ready" = yes
  grep -q '"ready":true' "$scratch/health"
}

stop_daemon() {
  docker stop "$container" >/dev/null
  container=
}

submit() {
  local request_id=$1
  docker exec "$container" "$bin" backup run pg_acceptance "$request_id" \
    --socket /acceptance/pg-run/control.sock >"$scratch/start" 2>"$scratch/cli-error"
  run_id=$(python3 -c 'import json,sys; print(json.load(sys.stdin)["data"]["id"])' <"$scratch/start")
  [[ "$run_id" =~ ^[0-9a-f]{32}$ ]]
}

await_state() {
  local want=$1 state=
  for ((i=0; i<200; i++)); do
    docker exec "$container" "$bin" history show "$run_id" \
      --socket /acceptance/pg-run/control.sock >"$scratch/run" 2>"$scratch/cli-error"
    state=$(python3 -c 'import json,sys; print(json.load(sys.stdin)["data"]["state"])' <"$scratch/run")
    case "$state" in staged|failed|interrupted|cancelled) break;; esac
    sleep 0.5
  done
  test "$state" = "$want"
  docker exec "$container" "$bin" history artifacts "$run_id" \
    --socket /acceptance/pg-run/control.sock >"$scratch/artifacts" 2>"$scratch/cli-error"
}

assert_artifacts() {
  local staged=$1 failed=$2
  python3 - "$scratch/artifacts" "$staged" "$failed" <<'PY'
import json,sys
items = json.load(open(sys.argv[1]))['data']
assert len(items) == int(sys.argv[2]) + int(sys.argv[3]), 'artifact count'
assert sum(a['state'] == 'staged' for a in items) == int(sys.argv[2]), 'staged count'
assert sum(a['state'] == 'failed' for a in items) == int(sys.argv[3]), 'failed count'
assert {a['database_scope'] for a in items} == {'fixture_alpha', 'fixture_beta'}, 'selected scopes'
assert len({a['database_scope'] for a in items}) == len(items), 'duplicate scope'
PY
}

prepare_case wrong_permission
start_daemon wrong_permission
chmod 000 "$case_root/secret/pgpass"
submit "faultpermission$$"
await_state failed
assert_artifacts 0 2
stop_daemon
echo 'wrong credential permission failed safely'

prepare_case staging_cap
sed -i 's/staging_max_bytes: 1073741824/staging_max_bytes: 512/' "$case_root/config.yaml"
start_daemon staging_cap
submit "faultcap$$"
await_state failed
assert_artifacts 0 2
stop_daemon
echo 'staging cap exhausted without a staged artifact'

prepare_case encryption
sed -i 's/recipients: \[.*\]/recipients: [invalid-recipient]/' "$case_root/config.yaml"
start_daemon encryption
submit "faultencryption$$"
await_state failed
assert_artifacts 0 2
stop_daemon
echo 'invalid encryption recipient failed safely'

prepare_case sibling
sed -i 's@/usr/lib/postgresql/16/bin/pg_dump@/usr/local/bin/pg_dump@' "$case_root/config.yaml"
cat >"$case_root/wrapper" <<'SH'
#!/bin/sh
case "$*" in
  *--version*) exec /usr/lib/postgresql/16/bin/pg_dump "$@" ;;
  *fixture_alpha*) exit 13 ;;
esac
exec /usr/lib/postgresql/16/bin/pg_dump "$@"
SH
chmod 700 "$case_root/wrapper"
start_daemon sibling
submit "faultsibling$$"
await_state failed
assert_artifacts 1 1
python3 - "$scratch/artifacts" <<'PY'
import json,sys
by_scope = {a['database_scope']: a for a in json.load(open(sys.argv[1]))['data']}
assert by_scope['fixture_alpha']['state'] == 'failed'
assert by_scope['fixture_beta']['state'] == 'staged'
assert by_scope['fixture_beta']['ciphertext_size'] > 0
PY
stop_daemon
echo 'one producer failed while sibling artifact staged'

prepare_case restart_partial
start_daemon restart_partial
stop_daemon
printf 'incomplete-fixture' >"$case_root/pg-staging/cccccccccccccccccccccccccccccccc.partial"
start_daemon restart_partial
test ! -e "$case_root/pg-staging/cccccccccccccccccccccccccccccccc.partial"
stop_daemon
echo 'restart removed test-owned partial archive'

prepare_case concurrent
sed -i 's@/usr/lib/postgresql/16/bin/pg_dump@/usr/local/bin/pg_dump@' "$case_root/config.yaml"
cat >"$case_root/wrapper" <<'SH'
#!/bin/sh
case "$*" in *--version*) exec /usr/lib/postgresql/16/bin/pg_dump "$@" ;; esac
: >/acceptance/wrapper-started
i=0
while [ ! -e /acceptance/release ]; do
  i=$((i + 1))
  [ "$i" -lt 200 ] || exit 14
  /bin/sleep 0.05
done
exec /usr/lib/postgresql/16/bin/pg_dump "$@"
SH
chmod 700 "$case_root/wrapper"
start_daemon concurrent
submit "faultconcurrentfirst$$"
first_run=$run_id
for ((i=0; i<100; i++)); do
  test -f "$case_root/wrapper-started" && break
  sleep 0.05
done
test -f "$case_root/wrapper-started"
if docker exec "$container" "$bin" backup run pg_acceptance "faultconcurrentsecond$$" \
    --socket /acceptance/pg-run/control.sock >"$scratch/second" 2>"$scratch/cli-error"; then
  exit 1
fi
grep -Fxq busy "$scratch/cli-error"
: >"$case_root/release"
run_id=$first_run
await_state staged
assert_artifacts 2 0
stop_daemon
echo 'concurrent request refused while first run completed'

prepare_case network_loss
sed -i 's@/usr/lib/postgresql/16/bin/pg_dump@/usr/local/bin/pg_dump@' "$case_root/config.yaml"
cp -- "$run_root/concurrent/wrapper" "$case_root/wrapper"
chmod 700 "$case_root/wrapper"
start_daemon network_loss
submit "faultnetwork$$"
for ((i=0; i<100; i++)); do
  test -f "$case_root/wrapper-started" && break
  sleep 0.05
done
test -f "$case_root/wrapper-started"
# Disconnect only the ephemeral backup client; database services stay attached.
docker network disconnect "$fixture" "$container"
: >"$case_root/release"
await_state failed
assert_artifacts 0 2
stop_daemon
echo 'client network loss failed without a staged artifact'

prepare_case ongoing_writes
sed -i 's@/usr/lib/postgresql/16/bin/pg_dump@/usr/local/bin/pg_dump@' "$case_root/config.yaml"
cat >"$case_root/wrapper" <<'SH'
#!/bin/sh
case "$*" in *--version*) exec /usr/lib/postgresql/16/bin/pg_dump "$@" ;; esac
: >/acceptance/dump-started
exec /usr/lib/postgresql/16/bin/pg_dump "$@"
SH
chmod 700 "$case_root/wrapper"
start_daemon ongoing_writes
test -f "$HOME/.bkplight-fixtures/$label/pg-root"
docker run --rm -i --pull never --network "$fixture" \
  --mount "type=bind,src=$HOME/.bkplight-fixtures/$label/pg-root,dst=/fixture-owner,readonly" \
  "$image" sh -ec 'export PGPASSWORD="$(cat /fixture-owner)"; exec psql -XwAt -v ON_ERROR_STOP=1 -h pg -U fixture_admin -d fixture_alpha' \
  >"$scratch/writer" 2>"$scratch/writer-error" <<'SQL' &
BEGIN;
UPDATE public.events SET payload = payload || '-t07-writer' WHERE id = 1;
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
\echo writer-finished
SQL
writer_pid=$!
for ((i=0; i<100; i++)); do
  grep -Fxq writer-ready "$scratch/writer" 2>/dev/null && break
  kill -0 "$writer_pid" 2>/dev/null || break
  sleep 0.1
done
grep -Fxq writer-ready "$scratch/writer"
kill -0 "$writer_pid"
submit "faultlivewrites$$"
for ((i=0; i<100; i++)); do
  test -f "$case_root/dump-started" && break
  sleep 0.05
done
test -f "$case_root/dump-started"
kill -0 "$writer_pid" 2>/dev/null
if grep -Fxq writer-finished "$scratch/writer"; then
  exit 1
fi
await_state staged
assert_artifacts 2 0
wait "$writer_pid"
writer_pid=
stop_daemon
echo 'online PostgreSQL writer transaction rolled back after staged backup'

echo 'fault acceptance passed'
