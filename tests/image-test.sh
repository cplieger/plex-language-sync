#!/usr/bin/env bash
# A container that would lose what it learns at its next update stops at once and says why:
# nobody has mounted /data, or it is a volume without a name.
# Usage: tests/image-test.sh [IMAGE] (default: plex-language-sync:smoke)
# A start with /data mounted is tests/image-smoke.conf's part.
set -euo pipefail

IMAGE="${1:-plex-language-sync:smoke}"
ID="smoke-plex-language-sync-$$"

cleanup() {
  docker rm -f -v "$ID" >/dev/null 2>&1 || true
  docker volume rm "$ID" >/dev/null 2>&1 || true
}
trap cleanup EXIT

fail() {
  printf 'FAIL: %s\n' "$*" >&2
  docker logs "$ID" 2>&1 | tail -20 >&2 || true
  exit 1
}

# run DOCKER_ARG... -- nothing answers at this PLEX_URL, so the app starts and waits.
run() {
  docker run -d --name "$ID" --network none -e PLEX_URL=http://127.0.0.1:1 -e PLEX_TOKEN=made-up "$@" "$IMAGE" >/dev/null
}

# stops WHAT WHY DOCKER_ARG... -- the container ends by itself within 20s, and its log
# says WHY and what to do.
stops() {
  local what=$1 why=$2 rc
  shift 2
  run "$@"
  rc=$(timeout 20 docker wait "$ID") || fail "it runs on with $what"
  [ "$rc" = 1 ] || fail "it ends with $rc with $what, want 1"
  grep -qE 'store.open.refused.*'"$why"'.*fix="mount a folder .* at /data' <<<"$(docker logs "$ID" 2>&1)" \
    || fail "the log does not say what to do with $what"
  docker rm -f -v "$ID" >/dev/null
  printf 'refused: %s\n' "$what"
}

stops 'no mount' '/data/sqlite-live is a part of the container'
stops 'the folder of version 2 as the user of the example' '/data/sqlite-live is a part of the container' \
  --user 1000:1000 --tmpfs /config:uid=1000,gid=1000
stops 'a volume without a name' '/data/sqlite-live is in a volume without a name' -v /data

# starts WHAT DOCKER_ARG... -- the app makes its store and waits for Plex.
starts() {
  local what=$1 log
  shift
  run "$@"
  for _ in $(seq 1 20); do
    log=$(docker logs "$ID" 2>&1)
    grep -q 'initial plex connection failed' <<<"$log" && break
    sleep 0.5
  done
  grep -q 'msg=store.created' <<<"$log" || fail "no store with $what"
  [ "$(docker inspect -f '{{.State.Running}}' "$ID")" = true ] || fail "it ends with $what"
  docker rm -f -v "$ID" >/dev/null
  docker volume rm "$ID" >/dev/null 2>&1 || true
  printf 'started: %s\n' "$what"
}

# Neither needs an owner or a mode, whoever the container runs as.
for user in 65532 1000; do
  starts "a named volume as $user" --user "$user:$user" -v "$ID:/data"
  starts "a tmpfs as $user" --user "$user:$user" --tmpfs /data
done

# answers WHAT DOCKER_ARG... -- the command "changes" reaches the app through its socket.
answers() {
  local what=$1 out
  shift
  run --tmpfs /data "$@"
  for _ in $(seq 1 20); do
    out=$(docker exec "$ID" /plex-language-sync changes 2>&1) && break
    sleep 0.5
  done
  [ "$out" = 'The app has changed nothing in the last 7 days.' ] || fail "changes answers with $what: $out"
  docker rm -f -v "$ID" >/dev/null
  printf 'answered: %s\n' "$what"
}

answers "the image's own user"
answers 'the user and the tmpfs of the example' --user 1000:1000 --read-only \
  --tmpfs /run/plex-language-sync:size=1m,mode=0700,uid=1000,gid=1000

printf 'plex-language-sync image test: ok\n'
