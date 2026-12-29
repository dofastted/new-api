#!/usr/bin/env bash

set -Eeuo pipefail

ROOT=$(mktemp -d)
trap 'rm -rf "$ROOT"' EXIT
BIN="$ROOT/bin"
mkdir -p "$BIN" "$ROOT/docker" "$ROOT/state" "$ROOT/nginx"

cat >"$BIN/docker" <<'DOCKER'
#!/usr/bin/env bash
set -Eeuo pipefail
root=${FAKE_DOCKER_ROOT:?}
mkdir -p "$root"
command=${1:-}
shift || true

if [[ $command == image && ${1:-} == inspect ]]; then
  image=${@: -1}
  [[ $image != bad ]]
  printf 'id-%s\n' "$image"
  exit 0
fi

if [[ $command == inspect ]]; then
  format=
  target=
  while [[ $# -gt 0 ]]; do
    case $1 in
      --format) format=$2; shift 2 ;;
      *) target=$1; shift ;;
    esac
  done
  [[ -f "$root/$target" ]]
  source "$root/$target"
  case "$format" in
    *Config.Image*) printf '%s\n' "$configured_image" ;;
    *State.Running*) printf '%s\n' "$running" ;;
    *State.Status*) [[ $running == true ]] && echo running || echo exited ;;
    *'.Image'*) printf '%s\n' "$image_id" ;;
    *) exit 1 ;;
  esac
  exit 0
fi

case $command in
  start)
    target=$1
    source "$root/$target"
    printf 'configured_image=%q\nrunning=true\nimage_id=%q\n' "$configured_image" "$image_id" >"$root/$target"
    ;;
  rm)
    rm -f "$root/$1"
    ;;
  update)
    ;;
  kill)
    while [[ $# -gt 0 && $1 == --* ]]; do shift; done
    target=$1
    source "$root/$target"
    printf 'configured_image=%q\nrunning=false\nimage_id=%q\n' "$configured_image" "$image_id" >"$root/$target"
    ;;
  compose)
    if [[ $* == *'run --rm --no-deps'* ]]; then
      [[ ${NEW_API_IMAGE:-} != bad ]]
      exit 0
    fi
    target=
    image=${NEW_API_IMAGE:?}
    while [[ $# -gt 0 ]]; do
      if [[ $1 == --name ]]; then target=$2; shift 2; else shift; fi
    done
    [[ -n $target ]]
    printf 'configured_image=%q\nrunning=true\nimage_id=%q\n' "$image" "id-$image" >"$root/$target"
    echo fake-container
    ;;
  *)
    exit 1
    ;;
esac
DOCKER

cat >"$BIN/curl" <<'CURL'
#!/usr/bin/env bash
set -Eeuo pipefail
url=${@: -1}
port=$(sed -nE 's/.*:([0-9]+)\/.*$/\1/p' <<<"$url")
if [[ -n ${FAKE_HEALTH_FAIL_PORT:-} && ${FAKE_HEALTH_FAIL_PORT} == "$port" ]]; then
  exit 22
fi
color=unknown
[[ $port == 3001 ]] && color=blue
[[ $port == 3002 ]] && color=green
if [[ $url == "$BG_TRAFFIC_URL" ]]; then
  route=$(sed -nE 's/.*:([0-9]+);/\1/p' "$BG_NGINX_INCLUDE")
  [[ $route == 3001 ]] && color=blue || color=green
fi
printf 'HTTP/1.1 200 OK\r\nX-New-API-Node: newapi-%s\r\nX-New-API-Leader: true\r\n\r\n' "$color"
CURL

cat >"$BIN/ss" <<'SS'
#!/usr/bin/env bash
port=$(sed -nE 's/.*:([0-9]+).*/\1/p' <<<"$*")
if [[ ${FAKE_TIME_WAIT_PORT:-} == "$port" ]]; then
  echo 'TIME-WAIT fake fake'
fi
if [[ ${FAKE_HOLD_PORT:-} == "$port" ]]; then
  if [[ -z ${FAKE_HOLD_UNTIL:-} || $(date +%s) -lt ${FAKE_HOLD_UNTIL} ]]; then
    echo 'ESTAB fake fake'
  fi
fi
SS

cat >"$BIN/flock" <<'FLOCK'
#!/usr/bin/env bash
exit 0
FLOCK

cat >"$BIN/setsid" <<'SETSID'
#!/usr/bin/env bash
exec "$@"
SETSID

cat >"$BIN/nginx" <<'NGINX'
#!/usr/bin/env bash
exit 0
NGINX
chmod +x "$BIN"/*

cat >"$ROOT/compose.yml" <<'COMPOSE'
services:
  newapi-app:
    image: ${NEW_API_IMAGE}
COMPOSE

old_image=old-v1
printf 'configured_image=%q\nrunning=true\nimage_id=%q\n' "$old_image" "id-$old_image" >"$ROOT/docker/old"

export PATH="$BIN:$PATH"
export FAKE_DOCKER_ROOT="$ROOT/docker"
export BG_STATE_DIR="$ROOT/state"
export BG_COMPOSE_FILE="$ROOT/compose.yml"
export BG_NGINX_INCLUDE="$ROOT/nginx/upstream.conf"
export BG_INITIAL_COLOR=blue
export BG_INITIAL_CONTAINER=old
export BG_INITIAL_PORT=3001
export BG_INITIAL_LEGACY_ACTIVE=no
export BG_CONTAINER_PREFIX=test-bg
export BG_TRAFFIC_URL=http://traffic.test/status
export BG_FOREGROUND=1
export BG_HEALTH_TIMEOUT=2
export BG_DRAIN_STABLE_SECONDS=1
export BG_STOP_TIMEOUT=2
export BG_DRAIN_TIMEOUT=2
export BG_NGINX_TEST_COMMAND=true
export BG_NGINX_RELOAD_COMMAND=true
export BG_LEADER_ELECTION=0

SCRIPT="$(cd "$(dirname "$0")" && pwd)/newapi-bluegreen.sh"
run() {
  "$SCRIPT" "$@"
}

run init
run deploy v2
export FAKE_TIME_WAIT_PORT=3001
run switch green
unset FAKE_TIME_WAIT_PORT

cat >"$BG_STATE_DIR/drain-green.status" <<'STATUS'
ready=true
active=1
draining=false
STATUS
sed 's/^green_drain_status=.*/green_drain_status=supported/' "$BG_STATE_DIR/state" >"$BG_STATE_DIR/state.next"
mv "$BG_STATE_DIR/state.next" "$BG_STATE_DIR/state"
if run switch blue >/dev/null 2>&1; then
  echo 'default drain accepted an active application request' >&2
  exit 1
fi
printf 'ready=true\nactive=0\ndraining=true\n' >"$BG_STATE_DIR/drain-green.status"
run continue-drain

export BG_DRAIN_TIMEOUT=8
run deploy long-stream
cat >"$BG_STATE_DIR/drain-blue.status" <<'STATUS'
ready=true
active=1
draining=true
STATUS
sed 's/^blue_drain_status=.*/blue_drain_status=supported/' "$BG_STATE_DIR/state" >"$BG_STATE_DIR/state.next"
mv "$BG_STATE_DIR/state.next" "$BG_STATE_DIR/state"
(
  sleep 5
  printf 'ready=true\nactive=0\ndraining=true\n' >"$BG_STATE_DIR/drain-blue.status"
) &
drain_release_pid=$!
run switch green
wait "$drain_release_pid"
export BG_DRAIN_TIMEOUT=2

run deploy v3
run switch blue
run deploy v4
run switch green
run deploy v5
run switch blue
run deploy v6
run switch green

if run deploy bad >/dev/null 2>&1; then
  echo 'schema incompatibility was accepted' >&2
  exit 1
fi
export FAKE_HEALTH_FAIL_PORT=3001
if run deploy failed-health >/dev/null 2>&1; then
  echo 'failed candidate health was accepted' >&2
  exit 1
fi
unset FAKE_HEALTH_FAIL_PORT
run abandon-candidate

run deploy recovery
export BG_TEST_KILL_SCRIPT_SIGNAL=TERM BG_TEST_KILL_PHASE=after_include
if run switch blue >/dev/null 2>&1; then
  echo 'killed switch unexpectedly completed' >&2
  exit 1
fi
unset BG_TEST_KILL_SCRIPT_SIGNAL BG_TEST_KILL_PHASE
run continue-drain

run deploy before-include
export BG_TEST_KILL_SCRIPT_SIGNAL=TERM BG_TEST_KILL_PHASE=before_include
if run switch green >/dev/null 2>&1; then
  echo 'before-include kill unexpectedly completed' >&2
  exit 1
fi
unset BG_TEST_KILL_SCRIPT_SIGNAL BG_TEST_KILL_PHASE
run continue-drain

run deploy before-reload
export BG_TEST_KILL_SCRIPT_SIGNAL=TERM BG_TEST_KILL_PHASE=before_reload
if run switch blue >/dev/null 2>&1; then
  echo 'before-reload kill unexpectedly completed' >&2
  exit 1
fi
unset BG_TEST_KILL_SCRIPT_SIGNAL BG_TEST_KILL_PHASE
run continue-drain

run deploy after-reload
export BG_TEST_KILL_SCRIPT_SIGNAL=TERM BG_TEST_KILL_PHASE=after_reload
if run switch green >/dev/null 2>&1; then
  echo 'after-reload kill unexpectedly completed' >&2
  exit 1
fi
unset BG_TEST_KILL_SCRIPT_SIGNAL BG_TEST_KILL_PHASE
run continue-drain

run deploy timeout
cat >"$BG_STATE_DIR/drain-green.status" <<'STATUS'
ready=true
active=1
draining=true
STATUS
sed 's/^green_drain_status=.*/green_drain_status=supported/' "$BG_STATE_DIR/state" >"$BG_STATE_DIR/state.next"
mv "$BG_STATE_DIR/state.next" "$BG_STATE_DIR/state"
if run switch blue >/dev/null 2>&1; then
  echo 'drain timeout unexpectedly completed' >&2
  exit 1
fi
printf 'ready=true\nactive=0\ndraining=true\n' >"$BG_STATE_DIR/drain-green.status"
run continue-drain

run deploy rollback
cat >"$BG_STATE_DIR/drain-blue.status" <<'STATUS'
ready=true
active=1
draining=true
STATUS
sed 's/^blue_drain_status=.*/blue_drain_status=supported/' "$BG_STATE_DIR/state" >"$BG_STATE_DIR/state.next"
mv "$BG_STATE_DIR/state.next" "$BG_STATE_DIR/state"
run switch green >/tmp/newapi-bluegreen-switch.log 2>&1 &
switch_pid=$!
sleep 1
run rollback
wait "$switch_pid" || true

grep -q '^active_color=blue$' "$BG_STATE_DIR/state"
grep -q '^candidate_color=$' "$BG_STATE_DIR/state"
grep -q '^blue_image=timeout$' "$BG_STATE_DIR/state"
grep -q '^green_image=rollback$' "$BG_STATE_DIR/state"
[[ $(sed -nE 's/.*:([0-9]+);/\1/p' "$BG_NGINX_INCLUDE") == 3001 ]]
printf 'newapi-bluegreen script regression tests passed\n'
