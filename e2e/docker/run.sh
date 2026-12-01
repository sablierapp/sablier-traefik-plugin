#!/usr/bin/env bash
# Integration test: starts Traefik with the plugin of this repository, Sablier
# and two stopped whoami containers, then checks that:
#   - Traefik loads the plugin on Yaegi v2,
#   - the dynamic strategy serves the waiting page, then the container,
#   - the blocking strategy waits for the container, then serves it.
#
# Set TRAEFIK_IMAGE to test another Traefik image (default: traefik:v3.8.0).
set -euo pipefail

cd "$(dirname "$0")"

URL=http://localhost:8080
TIMEOUT=60

compose() {
  docker compose "$@"
}

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

cleanup() {
  status=$?
  if [ "$status" -ne 0 ]; then
    compose ps -a || true
    compose logs traefik sablier || true
  fi
  compose down --volumes --remove-orphans || true
  exit "$status"
}
trap cleanup EXIT

# get PATH prints the status code and stores the body in $body.
get() {
  local file
  file=$(mktemp)
  local code
  code=$(curl -sS -o "$file" -w '%{http_code}' --max-time "$TIMEOUT" \
    -H 'Accept: text/html' -H 'Sec-Fetch-Mode: navigate' "$URL$1" || true)
  body=$(cat "$file")
  rm -f "$file"
  echo "$code"
}

# wait_for PATH TEXT waits until the body of PATH contains TEXT.
wait_for() {
  local deadline=$((SECONDS + TIMEOUT))
  while [ "$SECONDS" -lt "$deadline" ]; do
    get "$1" >/dev/null
    if grep -qF "$2" <<<"$body"; then
      return 0
    fi
    sleep 1
  done
  echo "last body of $1:" >&2
  echo "$body" >&2
  fail "$1 did not return \"$2\" within ${TIMEOUT}s"
}

echo "== Starting the stack"
compose up -d --quiet-pull
# Sablier starts the whoami containers on demand.
compose stop dynamic blocking

echo "== Traefik loads the plugin on Yaegi v2"
deadline=$((SECONDS + TIMEOUT))
until compose logs traefik | grep -qF "Loading plugin with Yaegi v2"; do
  [ "$SECONDS" -lt "$deadline" ] || fail "Traefik did not load the plugin with Yaegi v2"
  sleep 1
done
if compose logs traefik | grep -qF "Plugins are disabled"; then
  fail "Traefik disabled the plugins"
fi

echo "== Dynamic strategy serves the waiting page"
wait_for /dynamic "Dynamic E2E"

echo "== Dynamic strategy serves the container once it is started"
wait_for /dynamic "Hostname:"

echo "== Blocking strategy waits for the container"
code=$(get /blocking)
case "$code" in
  # Traefik may not route to the started container yet, then the plugin redirects.
  200 | 302) ;;
  *) echo "$body" >&2; fail "/blocking returned $code, want 200 or 302" ;;
esac
[ "$(compose ps --status running --quiet blocking)" != "" ] || fail "the blocking container is not running"
wait_for /blocking "Hostname:"

echo "PASS"
