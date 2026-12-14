#!/bin/sh

set -e

cd "$(dirname "$0")"
. ../util.sh
current_test=$(basename $(pwd))

export LOCAL_DIR=$(mktemp -d)
project=$(basename $(pwd))
state_vol="${project}_state"
app_data_vol="${project}_app_data"
image=enigmacurry/backup-volume:${TEST_VERSION:-canary}

read_state () {
  docker run --rm -v "${state_vol}:/state:ro" --entrypoint cat "$image" \
    /state/stopped-environment.json 2>/dev/null || true
}

read_state_live () {
  docker compose exec -T backup cat /var/lib/backup-volume/stopped-environment.json 2>/dev/null || true
}

wait_for_app () {
  expected=$1
  tries=0
  while [ "$(docker inspect "$app_id" --format '{{.State.Running}}')" != "$expected" ]; do
    tries=$((tries+1))
    if [ $tries -gt 60 ]; then
      fail "App did not reach running=${expected} in time"
    fi
    sleep 0.5
  done
}

docker compose up -d --quiet-pull app
sleep 3
app_id=$(docker compose ps -q app)

# Part 1: a state record left behind by an "interrupted" run is reconciled at
# container start, without any backup run being scheduled.

docker stop "$app_id" > /dev/null
entry_file=$(mktemp)
printf '[{"kind":"container","id":"%s","name":"app","stoppedAt":"2026-01-01T00:00:00Z"}]' "$app_id" > "$entry_file"
docker run --rm \
  -v "${entry_file}:/entry.json:ro" \
  -v "${state_vol}:/state" \
  --entrypoint cp "$image" /entry.json /state/stopped-environment.json
rm -f "$entry_file"

docker compose up -d backup
wait_for_app true
pass "App left stopped by an interrupted backup was restarted at container start."

state=$(read_state)
if [ -n "$state" ] && [ "$state" != "[]" ]; then
  fail "Expected state record to be cleared after reconciliation, got: $state"
fi
pass "State record was cleared after reconciliation."

# A regular run still stops and restarts the labeled container.
docker compose exec -T backup backup
wait_for_app true
if ! ls "$LOCAL_DIR"/backup-*.tar > /dev/null 2>&1; then
  fail "Could not find expected archive after regular backup run"
fi
pass "Regular backup run stopped, archived and restarted the app."

# Part 2: kill the backup container mid-archive and verify the record survives
# on disk and is reconciled when the backup container starts again.

docker run --rm -v "${app_data_vol}:/data" --entrypoint dd "$image" \
  if=/dev/zero of=/data/big bs=1M count=2048

docker compose exec -T backup backup &
backup_pid=$!

wait_for_app false
state=$(read_state_live)
case "$state" in
  *"$app_id"*) pass "Stopped app was recorded on disk before the crash." ;;
  *) fail "Expected a state entry for the stopped app, got: $state" ;;
esac

docker compose kill -s SIGKILL backup
wait $backup_pid || true

if [ "$(docker inspect "$app_id" --format '{{.State.Running}}')" != "false" ]; then
  fail "Expected app to still be down after the backup was killed"
fi
pass "App is still down after the backup container was killed."

state=$(read_state)
case "$state" in
  *"$app_id"*) pass "State record survived the crash." ;;
  *) fail "Expected the state entry to survive the crash, got: $state" ;;
esac

docker compose up -d backup
wait_for_app true
pass "App was restarted after the backup container started again."

state=$(read_state)
if [ -n "$state" ] && [ "$state" != "[]" ]; then
  fail "Expected state record to be cleared after crash recovery, got: $state"
fi
pass "State record was cleared after crash recovery."

docker compose down -v