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
  [[ -n $format ]] || exit 0
  case "$format" in
    *Config.Image*) printf '%s\n' "$configured_image" ;;
    *State.Running*) printf '%s\n' "$running" ;;
    *State.Status*) [[ $running == true ]] && echo running || echo exited ;;
    *Config.Env*) printf 'NODE_NAME=%s\n' "$node_name" ;;
    *Config.Hostname*) printf '%s\n' "$node_name" ;;
    *'.Image'*) printf '%s\n' "$image_id" ;;
    *) exit 1 ;;
  esac
  exit 0
fi

case $command in
  start)
    target=$1
    source "$root/$target"
    printf 'configured_image=%q\nrunning=true\nimage_id=%q\nnode_name=%q\n' "$configured_image" "$image_id" "$node_name" >"$root/$target"
    ;;
  rm)
    printf 'rm %s\n' "$1" >>"${FAKE_DOCKER_LOG:-/dev/null}"
    rm -f "$root/$1"
    ;;
  update)
    ;;
  kill)
    if [[ ${1:-} == --signal ]]; then shift 2; fi
    while [[ $# -gt 0 && $1 == --* ]]; do shift; done
    target=$1
    source "$root/$target"
    printf 'configured_image=%q\nrunning=false\nimage_id=%q\nnode_name=%q\n' "$configured_image" "$image_id" "$node_name" >"$root/$target"
    ;;
  compose)
    if [[ $* == *'run --rm --no-deps'* ]]; then
      [[ ${NEW_API_IMAGE:-} != bad ]]
      exit 0
    fi
    target=
    image=${NEW_API_IMAGE:?}
    node_name=
    while [[ $# -gt 0 ]]; do
      if [[ $1 == --name ]]; then
        target=$2
        shift 2
      elif [[ $1 == -e && $2 == NODE_NAME=* ]]; then
        node_name=${2#NODE_NAME=}
        shift 2
      else
        shift
      fi
    done
    [[ -n $target ]]
    printf 'compose %s %s\n' "$target" "$image" >>"${FAKE_DOCKER_LOG:-/dev/null}"
    printf 'configured_image=%q\nrunning=true\nimage_id=%q\nnode_name=%q\n' "$image" "id-$image" "$node_name" >"$root/$target"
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
leader=true
if [[ ${FAKE_LEADER_RELEASE_COLOR:-} == "$color" && -n ${BG_LEADER_GATE_FILE:-} && ! -e $BG_LEADER_GATE_FILE ]]; then
  leader=false
fi
if [[ $url == "$BG_TRAFFIC_URL" ]]; then
  route=$(sed -nE 's/.*:([0-9]+);/\1/p' "$BG_NGINX_INCLUDE")
  [[ $route == 3001 ]] && color=blue || color=green
fi
if [[ ${FAKE_LEGACY_NO_NODE_HEADER:-0} == 1 && $color == blue ]]; then
  printf 'HTTP/1.1 200 OK\r\n\r\n'
else
  printf 'HTTP/1.1 200 OK\r\nX-New-API-Node: newapi-%s\r\nX-New-API-Leader: %s\r\n\r\n' "$color" "$leader"
fi
CURL

cat >"$BIN/ss" <<'SS'
#!/usr/bin/env bash
port=$(sed -nE 's/.*:([0-9]+).*/\1/p' <<<"$*")
if [[ ${FAKE_SS_FAILURE_PORT:-} == "$port" ]]; then
  exit 1
fi
if [[ ${FAKE_TIME_WAIT_PORT:-} == "$port" && $* != *'state established'* ]]; then
  echo 'TIME-WAIT 0 0 127.0.0.1:'"$port"' 127.0.0.1:44483'
fi
if [[ ${FAKE_HOLD_PORT:-} == "$port" ]]; then
  if [[ -z ${FAKE_HOLD_UNTIL:-} || $(date +%s) -lt ${FAKE_HOLD_UNTIL} ]]; then
    echo '0 0 127.0.0.1:'"$port"' 127.0.0.1:44483'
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
printf 'configured_image=%q\nrunning=true\nimage_id=%q\nnode_name=host-old\n' "$old_image" "id-$old_image" >"$ROOT/docker/old"

export PATH="$BIN:$PATH"
export FAKE_DOCKER_ROOT="$ROOT/docker"
export BG_STATE_DIR="$ROOT/state"
export BG_DRAIN_STATUS_DIR="$ROOT/state/drain-status"
export BG_COMPOSE_FILE="$ROOT/compose.yml"
export BG_NGINX_INCLUDE="$ROOT/nginx/upstream.conf"
export BG_INITIAL_COLOR=blue
export BG_INITIAL_CONTAINER=old
export BG_INITIAL_PORT=3001
export BG_INITIAL_NODE_NAME=host-old
export BG_INITIAL_LEGACY_ACTIVE=yes
export BG_CONTAINER_PREFIX=test-bg
export BG_TRAFFIC_URL=http://traffic.test/status
export BG_FOREGROUND=1
export BG_HEALTH_TIMEOUT=2
export BG_DRAIN_STABLE_SECONDS=1
export BG_STOP_TIMEOUT=2
export BG_DRAIN_TIMEOUT=2
export BG_LEADER_WAIT_TIMEOUT=2
export BG_LEADER_GATE_FILE="$ROOT/state/leader-active"
export BG_NGINX_TEST_COMMAND=true
export BG_NGINX_RELOAD_COMMAND=true
export BG_LEADER_ELECTION=0
export FAKE_DOCKER_LOG="$ROOT/docker.log"

SCRIPT="$(cd "$(dirname "$0")" && pwd)/newapi-bluegreen.sh"
run() {
  "$SCRIPT" "$@"
}

run init
export BG_BLUE_NODE_NAME=newapi-blue BG_GREEN_NODE_NAME=host-old
if run deploy duplicate-node >/dev/null 2>&1; then
  echo 'duplicate NODE_NAME was accepted' >&2
  exit 1
fi
unset BG_BLUE_NODE_NAME BG_GREEN_NODE_NAME

# A real legacy container uses its host name and remains outside the
# blue-green compose slots. During the first cutover it is still running.
run deploy legacy-drain
export FAKE_HOLD_PORT=3001
if run switch green >/dev/null 2>&1; then
  echo 'legacy drain unexpectedly completed' >&2
  exit 1
fi
unset FAKE_HOLD_PORT
export FAKE_LEGACY_NO_NODE_HEADER=1
if ! run rollback blue >/dev/null 2>&1; then
  echo 'running legacy rollback failed' >&2
  exit 1
fi
unset FAKE_LEGACY_NO_NODE_HEADER
grep -q '^active_color=blue$' "$BG_STATE_DIR/state"
grep -q '^legacy_active=yes$' "$BG_STATE_DIR/state"
grep -q '^blue_container=old$' "$BG_STATE_DIR/state"
grep -q '^node_name=host-old$' "$ROOT/docker/old"
if grep -q '^rm old$\|^compose old ' "$FAKE_DOCKER_LOG"; then
  echo 'running legacy rollback deleted or recreated the old container' >&2
  exit 1
fi

# After the legacy container has stopped, rollback must start that same
# container instead of deleting it and recreating a slave in the blue slot.
run deploy legacy-stopped
run switch green
export FAKE_LEGACY_NO_NODE_HEADER=1
export BG_LEADER_ELECTION=1 FAKE_LEADER_RELEASE_COLOR=green BG_DRAIN_STATUS_MAX_AGE=10
printf 'ready=true\nactive=1\ndraining=true\nupdated_unix_seconds=%s\n' "$(date +%s)" >"$BG_DRAIN_STATUS_DIR/drain-green.status"
sed 's/^green_drain_status=.*/green_drain_status=supported/' "$BG_STATE_DIR/state" >"$BG_STATE_DIR/state.next"
mv "$BG_STATE_DIR/state.next" "$BG_STATE_DIR/state"
(
  while ! grep -q ':3001;' "$BG_NGINX_INCLUDE"; do sleep 0.1; done
  printf 'ready=true\nactive=0\ndraining=true\nupdated_unix_seconds=%s\n' "$(date +%s)" >"$BG_DRAIN_STATUS_DIR/drain-green.status"
) &
handover_release_pid=$!
if ! run rollback blue >/dev/null 2>&1; then
  kill "$handover_release_pid" 2>/dev/null || true
  wait "$handover_release_pid" || true
  echo 'stopped legacy rollback failed while traffic was active' >&2
  exit 1
fi
wait "$handover_release_pid"
unset FAKE_LEGACY_NO_NODE_HEADER
grep -q '^active_color=blue$' "$BG_STATE_DIR/state"
grep -q '^legacy_active=yes$' "$BG_STATE_DIR/state"
grep -q '^blue_container=old$' "$BG_STATE_DIR/state"
grep -q '^node_name=host-old$' "$ROOT/docker/old"
if grep -q '^rm old$\|^compose old ' "$FAKE_DOCKER_LOG"; then
  echo 'stopped legacy rollback deleted or recreated the old container' >&2
  exit 1
fi

run deploy v2
export FAKE_TIME_WAIT_PORT=3001
run switch green
unset FAKE_TIME_WAIT_PORT

export FAKE_HOLD_PORT=3002
if run switch blue >/dev/null 2>&1; then
  echo 'legacy established connection was treated as zero' >&2
  exit 1
fi
unset FAKE_HOLD_PORT
export FAKE_SS_FAILURE_PORT=3002
if run continue-drain >/dev/null 2>&1; then
  echo 'ss failure was treated as drained' >&2
  exit 1
fi
unset FAKE_SS_FAILURE_PORT
run continue-drain

run deploy active-status
cat >"$BG_DRAIN_STATUS_DIR/drain-blue.status" <<'STATUS'
ready=true
active=1
draining=false
updated_unix_seconds=0
STATUS
sed 's/^blue_drain_status=.*/blue_drain_status=supported/' "$BG_STATE_DIR/state" >"$BG_STATE_DIR/state.next"
mv "$BG_STATE_DIR/state.next" "$BG_STATE_DIR/state"
if run switch green >/dev/null 2>&1; then
  echo 'default drain accepted an active application request' >&2
  exit 1
fi
printf 'ready=true\nactive=0\ndraining=true\nupdated_unix_seconds=%s\n' "$(date +%s)" >"$BG_DRAIN_STATUS_DIR/drain-blue.status"
run continue-drain

export BG_DRAIN_TIMEOUT=8
run deploy long-stream
cat >"$BG_DRAIN_STATUS_DIR/drain-green.status" <<'STATUS'
ready=true
active=1
draining=true
updated_unix_seconds=0
STATUS
sed 's/^green_drain_status=.*/green_drain_status=supported/' "$BG_STATE_DIR/state" >"$BG_STATE_DIR/state.next"
mv "$BG_STATE_DIR/state.next" "$BG_STATE_DIR/state"
(
  sleep 5
  printf 'ready=true\nactive=0\ndraining=true\nupdated_unix_seconds=%s\n' "$(date +%s)" >"$BG_DRAIN_STATUS_DIR/drain-green.status"
) &
drain_release_pid=$!
run switch blue
wait "$drain_release_pid"
export BG_DRAIN_TIMEOUT=2

run deploy stale-status
cat >"$BG_DRAIN_STATUS_DIR/drain-blue.status" <<'STATUS'
ready=true
active=0
draining=true
updated_unix_seconds=0
STATUS
sed 's/^blue_drain_status=.*/blue_drain_status=supported/' "$BG_STATE_DIR/state" >"$BG_STATE_DIR/state.next"
mv "$BG_STATE_DIR/state.next" "$BG_STATE_DIR/state"
if run switch green >/dev/null 2>&1; then
  echo 'stale zero active status was accepted' >&2
  exit 1
fi
printf 'ready=true\nactive=0\ndraining=true\nupdated_unix_seconds=%s\n' "$(date +%s)" >"$BG_DRAIN_STATUS_DIR/drain-blue.status"
run continue-drain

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

run deploy during-drain
export BG_TEST_KILL_SCRIPT_SIGNAL=TERM BG_TEST_KILL_PHASE=drain
if run switch blue >/dev/null 2>&1; then
  echo 'during-drain kill unexpectedly completed' >&2
  exit 1
fi
unset BG_TEST_KILL_SCRIPT_SIGNAL BG_TEST_KILL_PHASE
run continue-drain
run rollback green

run deploy timeout
cat >"$BG_DRAIN_STATUS_DIR/drain-green.status" <<'STATUS'
ready=true
active=1
draining=true
updated_unix_seconds=0
STATUS
sed 's/^green_drain_status=.*/green_drain_status=supported/' "$BG_STATE_DIR/state" >"$BG_STATE_DIR/state.next"
mv "$BG_STATE_DIR/state.next" "$BG_STATE_DIR/state"
if run switch blue >/dev/null 2>&1; then
  echo 'drain timeout unexpectedly completed' >&2
  exit 1
fi
printf 'ready=true\nactive=0\ndraining=true\nupdated_unix_seconds=%s\n' "$(date +%s)" >"$BG_DRAIN_STATUS_DIR/drain-green.status"
run continue-drain

run deploy rollback
cat >"$BG_DRAIN_STATUS_DIR/drain-blue.status" <<'STATUS'
ready=true
active=1
draining=true
updated_unix_seconds=0
STATUS
sed 's/^blue_drain_status=.*/blue_drain_status=supported/' "$BG_STATE_DIR/state" >"$BG_STATE_DIR/state.next"
mv "$BG_STATE_DIR/state.next" "$BG_STATE_DIR/state"
run switch green >/tmp/newapi-bluegreen-switch.log 2>&1 &
switch_pid=$!
sleep 1
export FAKE_LEGACY_NO_NODE_HEADER=1
run rollback
wait "$switch_pid" || true
unset FAKE_LEGACY_NO_NODE_HEADER

grep -q '^active_color=blue$' "$BG_STATE_DIR/state"
grep -q '^candidate_color=$' "$BG_STATE_DIR/state"
grep -q '^blue_image=old-v1$' "$BG_STATE_DIR/state"
grep -q '^blue_container=old$' "$BG_STATE_DIR/state"
grep -q '^blue_node_name=host-old$' "$BG_STATE_DIR/state"
grep -q '^green_image=rollback$' "$BG_STATE_DIR/state"
[[ $(sed -nE 's/.*:([0-9]+);/\1/p' "$BG_NGINX_INCLUDE") == 3001 ]]

# A slow upload can still be held by an old Nginx worker after the application
# reports zero active requests.  The supported status path must wait for that
# worker before it sends TERM.
active_color=$(sed -nE 's/^active_color=(blue|green)$/\1/p' "$BG_STATE_DIR/state")
if [[ $active_color == blue ]]; then
  slow_upload_target=green
else
  slow_upload_target=blue
fi
run deploy slow-upload-worker
export BG_DRAIN_STATUS_MAX_AGE=10
printf 'ready=true\nactive=0\ndraining=true\nupdated_unix_seconds=%s\n' "$(date +%s)" >"$BG_DRAIN_STATUS_DIR/drain-$active_color.status"
sed "s/^${active_color}_drain_status=.*/${active_color}_drain_status=supported/" "$BG_STATE_DIR/state" >"$BG_STATE_DIR/state.next"
mv "$BG_STATE_DIR/state.next" "$BG_STATE_DIR/state"
export BG_NGINX_OLD_WORKER_CHECK_COMMAND='false'
if run switch "$slow_upload_target" >/dev/null 2>&1; then
  echo 'supported drain ignored a live old Nginx worker' >&2
  exit 1
fi
unset BG_NGINX_OLD_WORKER_CHECK_COMMAND
run continue-drain
printf 'newapi-bluegreen script regression tests passed\n'
