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

# A named volume belongs to the image's own user, so it needs no chown.
run -v "$ID:/data"
for _ in $(seq 1 20); do
  log=$(docker logs "$ID" 2>&1)
  grep -q 'initial plex connection failed' <<<"$log" && break
  sleep 0.5
done
grep -q 'msg=store.created' <<<"$log" || fail 'no store in a named volume'
[ "$(docker inspect -f '{{.State.Running}}' "$ID")" = true ] || fail 'it ends with a named volume'
printf 'started: a named volume\n'

printf 'plex-language-sync image test: ok\n'
