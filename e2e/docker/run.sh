#!/usr/bin/env bash
# Integration test: starts Traefik with the plugin of this repository, Sablier
# and stopped containers, then checks that:
#   - Traefik loads the plugin on Yaegi v2,
#   - the dynamic strategy serves the waiting page, then the container,
#   - once the session is ready, requests skip Sablier, except a hard refresh,
#   - the events endpoint streams the session state until it is ready,
#   - the blocking strategy waits for the container, then serves it,
#   - Server-Sent Events reach the client as the backend flushes them, with
#     both strategies, over HTTP/1.1 and HTTP/2 (issue #71),
#   - an error answer from Sablier is forwarded, and logged in Traefik's logs.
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

# request PATH [CURL_ARGS...] sends a browser navigation to PATH and sets
# $code to the status code, $body to the body and $headers to the headers.
request() {
  local path=$1
  shift
  local file header_file
  file=$(mktemp)
  header_file=$(mktemp)
  code=$(curl -sS -o "$file" -D "$header_file" -w '%{http_code}' --max-time "$TIMEOUT" \
    -H 'Accept: text/html' -H 'Sec-Fetch-Mode: navigate' "$@" "$URL$path" || true)
  body=$(cat "$file")
  headers=$(tr -d '\r' <"$header_file")
  rm -f "$file" "$header_file"
}

# header NAME prints the value of the NAME header of the last request.
header() {
  grep -i "^$1:" <<<"$headers" | head -1 | cut -d: -f2- | sed 's/^ *//' || true
}

# wait_for PATH TEXT [CURL_ARGS...] waits until the body of PATH contains TEXT.
wait_for() {
  local path=$1 text=$2
  shift 2
  local deadline=$((SECONDS + TIMEOUT))
  while [ "$SECONDS" -lt "$deadline" ]; do
    request "$path" "$@"
    if grep -qF "$text" <<<"$body"; then
      return 0
    fi
    sleep 1
  done
  echo "last body of $path:" >&2
  echo "$body" >&2
  fail "$path did not return \"$text\" within ${TIMEOUT}s"
}

# check_stream HOST [CURL_ARGS...] reads /sse on HOST for a few seconds and
# fails unless the events arrived while the stream was still open. The backend
# sends one small event per second: a response held back until a buffer fills
# or the stream ends would bring none in that time.
check_stream() {
  local host=$1
  shift
  local seconds=5 want=3
  local events
  events=$(curl -sS -N --max-time "$seconds" -H "Host: $host" \
    -H 'Accept: text/event-stream' "$@" "$URL/sse" 2>/dev/null || true)
  local count
  count=$(grep -c '^data:' <<<"$events" || true)
  if [ "$count" -lt "$want" ]; then
    echo "received from $host in ${seconds}s:" >&2
    echo "$events" >&2
    fail "$host $*: $count events in ${seconds}s, want at least $want"
  fi
  echo "   $host $*: $count events in ${seconds}s"
}

echo "== Starting the stack"
compose up -d --quiet-pull
# Sablier starts the containers on demand.
compose stop dynamic blocking stream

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

echo "== Once the session is ready, requests skip Sablier, except a hard refresh"
# sessionDuration is 1m: the session stays known to be ready for 6s.
request /dynamic
[ "$(header X-Sablier-Session)" = cached ] || { echo "$headers" >&2; fail "a request right after a ready session did not skip Sablier"; }
request /dynamic -H 'Cache-Control: no-cache' -H 'Pragma: no-cache'
[ "$(header X-Sablier-Session)" = checked ] || { echo "$headers" >&2; fail "a hard refresh did not ask Sablier"; }
grep -qF "Hostname:" <<<"$body" || fail "a hard refresh did not reach the container"

echo "== Blocking strategy waits for the container"
request /blocking
case "$code" in
  # Traefik may not route to the started container yet, then the plugin redirects.
  200 | 302) ;;
  *) echo "$body" >&2; fail "/blocking returned $code, want 200 or 302" ;;
esac
[ "$(compose ps --status running --quiet blocking)" != "" ] || fail "the blocking container is not running"
wait_for /blocking "Hostname:"

echo "== The events endpoint streams the session state until it is ready"
# The stream container is stopped: the stream starts it, and ends once ready.
events=$(curl -sS -N --max-time "$TIMEOUT" -H 'Host: stream-dynamic.localhost'   -H 'Accept: text/event-stream' "$URL/.sablier/events" 2>&1 || true)
echo "$events" | grep '^data:' | sed 's/^/   /' || true
grep -qF 'event: ready' <<<"$events" || { echo "$events" >&2; fail "the events stream did not send ready"; }

echo "== Server-Sent Events are streamed as the backend flushes them"
wait_for / "Mimic says hello!" -H 'Host: stream-blocking.localhost'
for host in stream-blocking.localhost stream-dynamic.localhost; do
  check_stream "$host"
  check_stream "$host" --http2-prior-knowledge
done

echo "== An error answer from Sablier is forwarded and logged in Traefik's logs"
request /missing
[ "$code" = 404 ] || { echo "$body" >&2; fail "/missing returned $code, want Sablier's 404"; }
deadline=$((SECONDS + 10))
until compose logs traefik | grep -F "Sablier answered 404" | grep -qF 'sablier middleware "missing'; do
  [ "$SECONDS" -lt "$deadline" ] || fail "Traefik's logs do not have the plugin's error"
  sleep 1
done
compose logs traefik | grep -F "Sablier answered 404" | tail -1

echo "PASS"
