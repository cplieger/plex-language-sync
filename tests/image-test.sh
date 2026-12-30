#!/usr/bin/env bash
# A container that would lose what it learns at its next update stops at once and says why:
# nobody has mounted /config, or it is a volume without a name.
# Usage: tests/image-test.sh [IMAGE] (default: plex-language-sync:smoke)
# A start with /config mounted is tests/image-smoke.conf's part.
set -euo pipefail

IMAGE="${1:-plex-language-sync:smoke}"
ID="smoke-plex-language-sync-$$"

trap 'docker rm -f -v "$ID" >/dev/null 2>&1 || true' EXIT

fail() {
  printf 'FAIL: %s\n' "$*" >&2
  docker logs "$ID" 2>&1 | tail -20 >&2 || true
  exit 1
}

# stops WHAT WHY DOCKER_ARG... -- the container ends by itself within 20s, and its log
# says WHY and what to do.
stops() {
  local what=$1 why=$2 rc
  shift 2
  docker run -d --name "$ID" --network none -e PLEX_URL=http://127.0.0.1:1 -e PLEX_TOKEN=made-up "$@" "$IMAGE" >/dev/null
  rc=$(timeout 20 docker wait "$ID") || fail "it runs on with $what"
  [ "$rc" = 1 ] || fail "it ends with $rc with $what, want 1"
  grep -qE 'store.open.refused.*'"$why"'.*fix="the data folder is not mounted' <<<"$(docker logs "$ID" 2>&1)" \
    || fail "the log does not say what to do with $what"
  docker rm -f -v "$ID" >/dev/null
  printf 'refused: %s\n' "$what"
}

stops 'no mount' '/config/sqlite-live is a part of the container'
stops 'a volume without a name' '/config/sqlite-live is in a volume without a name' -v /config

printf 'plex-language-sync image test: ok\n'
