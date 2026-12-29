#!/usr/bin/env bash

set -Eeuo pipefail

# Host, database, image, and Nginx paths are supplied by the environment. Keep
# those values outside the public repository.

COMMAND=${1:-status}
shift || true

BG_STATE_DIR=${BG_STATE_DIR:-/var/lib/newapi-bluegreen}
BG_STATE_FILE="$BG_STATE_DIR/state"
BG_LOCK_FILE="$BG_STATE_DIR/lock"
BG_OPERATION_DIR="$BG_STATE_DIR/operations"
BG_COMPOSE_PROJECT=${BG_COMPOSE_PROJECT:-newapi-bluegreen}
BG_COMPOSE_FILE=${BG_COMPOSE_FILE:-compose.bluegreen.yml}
BG_SERVICE=${BG_SERVICE:-newapi-app}
BG_CONTAINER_PREFIX=${BG_CONTAINER_PREFIX:-newapi-bluegreen}
BG_BLUE_PORT=${BG_BLUE_PORT:-3001}
BG_GREEN_PORT=${BG_GREEN_PORT:-3002}
BG_HEALTH_PATH=${BG_HEALTH_PATH:-/api/status}
BG_HEALTH_TIMEOUT=${BG_HEALTH_TIMEOUT:-120}
BG_DRAIN_TIMEOUT=${BG_DRAIN_TIMEOUT:-900}
BG_DRAIN_STABLE_SECONDS=${BG_DRAIN_STABLE_SECONDS:-3}
BG_STOP_TIMEOUT=${BG_STOP_TIMEOUT:-60}
BG_SHUTDOWN_TIMEOUT_SECONDS=${BG_SHUTDOWN_TIMEOUT_SECONDS:-900}
BG_NGINX_TEST_COMMAND=${BG_NGINX_TEST_COMMAND:-nginx -t}
BG_NGINX_RELOAD_COMMAND=${BG_NGINX_RELOAD_COMMAND:-nginx -s reload}

die() {
  printf 'ERROR: %s\n' "$*" >&2
  exit 1
}

log() {
  printf '[%s] %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*"
}

require_command() {
  command -v "$1" >/dev/null 2>&1 || die "required command is missing: $1"
}

require_config() {
  [[ -n ${BG_NGINX_INCLUDE:-} ]] || die 'BG_NGINX_INCLUDE is required'
  [[ -f $BG_COMPOSE_FILE ]] || die "compose file does not exist: $BG_COMPOSE_FILE"
  [[ -n ${BG_INITIAL_CONTAINER:-} || -f $BG_STATE_FILE ]] || die 'initialize state with BG_INITIAL_CONTAINER and BG_INITIAL_PORT first'
  require_command docker
  require_command curl
  require_command ss
  require_command flock
  require_command setsid
}

state_get() {
  local key=$1
  [[ -f $BG_STATE_FILE ]] || return 0
  awk -F= -v key="$key" '$1 == key {sub(/^[^=]*=/, ""); print; exit}' "$BG_STATE_FILE"
}

load_state() {
  ACTIVE_COLOR=$(state_get active_color)
  ACTIVE_PORT=$(state_get active_port)
  BLUE_CONTAINER=$(state_get blue_container)
  GREEN_CONTAINER=$(state_get green_container)
  BLUE_PORT=$(state_get blue_port)
  GREEN_PORT=$(state_get green_port)
  BLUE_IMAGE=$(state_get blue_image)
  GREEN_IMAGE=$(state_get green_image)
  CANDIDATE_COLOR=$(state_get candidate_color)
  DRAINING_COLOR=$(state_get draining_color)
  ROLLBACK_COLOR=$(state_get rollback_color)
  PENDING_COLOR=$(state_get pending_color)
  PENDING_PORT=$(state_get pending_port)
}

write_state() {
  local temporary
  mkdir -p "$BG_STATE_DIR"
  temporary=$(mktemp "$BG_STATE_DIR/state.XXXXXX")
  cat >"$temporary" <<STATE
active_color=$ACTIVE_COLOR
active_port=$ACTIVE_PORT
blue_container=$BLUE_CONTAINER
green_container=$GREEN_CONTAINER
blue_port=$BLUE_PORT
green_port=$GREEN_PORT
blue_image=$BLUE_IMAGE
green_image=$GREEN_IMAGE
candidate_color=$CANDIDATE_COLOR
draining_color=$DRAINING_COLOR
rollback_color=$ROLLBACK_COLOR
pending_color=$PENDING_COLOR
pending_port=$PENDING_PORT
STATE
  chmod 600 "$temporary"
  mv -f "$temporary" "$BG_STATE_FILE"
}

container_for() {
  if [[ $1 == blue ]]; then printf '%s' "$BLUE_CONTAINER"; else printf '%s' "$GREEN_CONTAINER"; fi
}

port_for() {
  if [[ $1 == blue ]]; then printf '%s' "$BLUE_PORT"; else printf '%s' "$GREEN_PORT"; fi
}

image_for() {
  if [[ $1 == blue ]]; then printf '%s' "$BLUE_IMAGE"; else printf '%s' "$GREEN_IMAGE"; fi
}

set_color_value() {
  local color=$1 field=$2 value=$3
  case "$color:$field" in
    blue:container) BLUE_CONTAINER=$value ;;
    green:container) GREEN_CONTAINER=$value ;;
    blue:port) BLUE_PORT=$value ;;
    green:port) GREEN_PORT=$value ;;
    blue:image) BLUE_IMAGE=$value ;;
    green:image) GREEN_IMAGE=$value ;;
    *) die "invalid state field: $color:$field" ;;
  esac
}

initialise_state() {
  mkdir -p "$BG_STATE_DIR"
  if [[ -f $BG_STATE_FILE ]]; then
    log "state already exists: $BG_STATE_FILE"
    return
  fi
  [[ ${BG_INITIAL_COLOR:-} == blue || ${BG_INITIAL_COLOR:-} == green ]] || die 'BG_INITIAL_COLOR must be blue or green'
  [[ -n ${BG_INITIAL_CONTAINER:-} ]] || die 'BG_INITIAL_CONTAINER is required'
  [[ -n ${BG_INITIAL_PORT:-} ]] || die 'BG_INITIAL_PORT is required'
  ACTIVE_COLOR=$BG_INITIAL_COLOR
  ACTIVE_PORT=$BG_INITIAL_PORT
  BLUE_CONTAINER=
  GREEN_CONTAINER=
  BLUE_PORT=$BG_BLUE_PORT
  GREEN_PORT=$BG_GREEN_PORT
  BLUE_IMAGE=
  GREEN_IMAGE=
  set_color_value "$ACTIVE_COLOR" container "$BG_INITIAL_CONTAINER"
  set_color_value "$ACTIVE_COLOR" port "$BG_INITIAL_PORT"
  local initial_image=${BG_INITIAL_IMAGE:-}
  if [[ -z $initial_image ]]; then
    initial_image=$(docker inspect --format '{{.Config.Image}}' "$BG_INITIAL_CONTAINER") || die 'cannot read initial container image'
  fi
  set_color_value "$ACTIVE_COLOR" image "$initial_image"
  CANDIDATE_COLOR=
  DRAINING_COLOR=
  ROLLBACK_COLOR=
  PENDING_COLOR=
  PENDING_PORT=
  write_state
  log "initialized state with active color $ACTIVE_COLOR"
}

compose_prefix() {
  COMPOSE_ARGS=(-p "$BG_COMPOSE_PROJECT" -f "$BG_COMPOSE_FILE")
  if [[ -n ${BG_ENV_FILE:-} ]]; then COMPOSE_ARGS+=(--env-file "$BG_ENV_FILE"); fi
}

run_schema_check() {
  local image=$1
  export NEW_API_IMAGE=$image
  compose_prefix
  log "running read-only schema compatibility check for $image"
  docker compose "${COMPOSE_ARGS[@]}" run --rm --no-deps \
    -e NEW_API_SCHEMA_CHECK=true -e NODE_TYPE=slave \
    -e SHUTDOWN_TIMEOUT_SECONDS="$BG_SHUTDOWN_TIMEOUT_SECONDS" "$BG_SERVICE"
}

start_container() {
  local color=$1 image=$2 container port
  container=$(container_for "$color")
  port=$(port_for "$color")
  [[ -n $container ]] || die "no container name configured for $color"
  [[ -n $port ]] || die "no port configured for $color"
  if docker inspect "$container" >/dev/null 2>&1; then
    if [[ $(docker inspect --format '{{.State.Running}}' "$container") == true ]]; then
      log "$color container already running: $container"
      return
    fi
    docker start "$container" >/dev/null
  else
    [[ -n $image ]] || die "no image configured for $color"
    export NEW_API_IMAGE=$image
    compose_prefix
    docker compose "${COMPOSE_ARGS[@]}" run -d --no-deps \
      --name "$container" -p "127.0.0.1:${port}:3000" \
      -e NODE_TYPE=slave -e NODE_NAME="newapi-${color}" -e PORT=3000 \
      -e SHUTDOWN_TIMEOUT_SECONDS="$BG_SHUTDOWN_TIMEOUT_SECONDS" "$BG_SERVICE" >/dev/null
  fi
  # Blue-green containers are stopped by this script after drain. They must not
  # restart behind the operator's back during that state transition.
  docker update --restart=no "$container" >/dev/null
}

stop_container_gracefully() {
  local container=$1 deadline
  [[ -n $container ]] || return 0
  docker inspect "$container" >/dev/null 2>&1 || return 0
  [[ $(docker inspect --format '{{.State.Running}}' "$container") == true ]] || return 0
  docker update --restart=no "$container" >/dev/null
  docker kill --signal TERM "$container" >/dev/null
  deadline=$((SECONDS + BG_STOP_TIMEOUT))
  while [[ $(docker inspect --format '{{.State.Running}}' "$container") == true ]]; do
    (( SECONDS >= deadline )) && return 1
    sleep 1
  done
}

health_check() {
  local port=$1 deadline url
  deadline=$((SECONDS + BG_HEALTH_TIMEOUT))
  url="http://127.0.0.1:${port}${BG_HEALTH_PATH}"
  while (( SECONDS < deadline )); do
    if curl --silent --show-error --fail --max-time 5 "$url" >/dev/null; then return 0; fi
    sleep 2
  done
  return 1
}

run_smoke() {
  local color=$1 port
  port=$(port_for "$color")
  if [[ -n ${BG_SMOKE_COMMAND:-} ]]; then
    log "running smoke command against $color"
    BG_PORT=$port BG_COLOR=$color bash -c "$BG_SMOKE_COMMAND"
  fi
}

current_nginx_port() {
  [[ -f $BG_NGINX_INCLUDE ]] || return 0
  sed -nE 's/^server 127\.0\.0\.1:([0-9]+);$/\1/p' "$BG_NGINX_INCLUDE" | head -n1
}

update_nginx() {
  local port=$1 temporary backup
  mkdir -p "$(dirname "$BG_NGINX_INCLUDE")"
  temporary=$(mktemp "${BG_NGINX_INCLUDE}.tmp.XXXXXX")
  backup=$(mktemp "${BG_NGINX_INCLUDE}.bak.XXXXXX")
  if [[ -f $BG_NGINX_INCLUDE ]]; then cp -p "$BG_NGINX_INCLUDE" "$backup"; else : >"$backup"; fi
  printf 'server 127.0.0.1:%s;\n' "$port" >"$temporary"
  chmod 644 "$temporary"
  mv -f "$temporary" "$BG_NGINX_INCLUDE"
  if ! bash -c "$BG_NGINX_TEST_COMMAND"; then
    mv -f "$backup" "$BG_NGINX_INCLUDE"
    return 1
  fi
  if ! bash -c "$BG_NGINX_RELOAD_COMMAND"; then
    mv -f "$backup" "$BG_NGINX_INCLUDE"
    bash -c "$BG_NGINX_TEST_COMMAND" >/dev/null 2>&1 || true
    return 1
  fi
  rm -f "$backup"
}

connection_count() {
  local port=$1
  ss -Htan "sport = :$port" 2>/dev/null | awk '$1 != "LISTEN" {count++} END {print count + 0}'
}

wait_for_drain() {
  local port=$1 deadline count stable=0
  deadline=$((SECONDS + BG_DRAIN_TIMEOUT))
  while (( SECONDS < deadline )); do
    count=$(connection_count "$port")
    log "draining port $port, active upstream connections=$count"
    if [[ $count == 0 ]]; then
      ((stable += 1))
      (( stable >= BG_DRAIN_STABLE_SECONDS )) && return 0
    else
      stable=0
    fi
    sleep 1
  done
  return 1
}

recover_pending_switch() {
  [[ -n $PENDING_COLOR ]] || return 0
  local current old_color
  current=$(current_nginx_port || true)
  if [[ $current == "$PENDING_PORT" ]]; then
    log "recovering completed Nginx switch to pending color $PENDING_COLOR"
    old_color=$ACTIVE_COLOR
    ACTIVE_COLOR=$PENDING_COLOR
    ACTIVE_PORT=$PENDING_PORT
    DRAINING_COLOR=$old_color
    ROLLBACK_COLOR=$old_color
    CANDIDATE_COLOR=
  else
    log "discarding unapplied pending switch for $PENDING_COLOR"
  fi
  PENDING_COLOR=
  PENDING_PORT=
  write_state
}

switch_traffic() {
  local new_color=$1 old_color old_container old_port new_port
  [[ $new_color == blue || $new_color == green ]] || die 'switch color must be blue or green'
  [[ $new_color != "$ACTIVE_COLOR" ]] || die "$new_color is already active"
  new_port=$(port_for "$new_color")
  old_color=$ACTIVE_COLOR
  old_container=$(container_for "$old_color")
  old_port=$(port_for "$old_color")
  health_check "$new_port" || die "health check failed for $new_color"
  run_smoke "$new_color"

  PENDING_COLOR=$new_color
  PENDING_PORT=$new_port
  write_state
  log "switching Nginx to $new_color on port $new_port"
  if ! update_nginx "$new_port"; then
    PENDING_COLOR=
    PENDING_PORT=
    write_state
    die 'Nginx test or reload failed, traffic was left on the previous color'
  fi

  ACTIVE_COLOR=$new_color
  ACTIVE_PORT=$new_port
  CANDIDATE_COLOR=
  DRAINING_COLOR=$old_color
  ROLLBACK_COLOR=$old_color
  PENDING_COLOR=
  PENDING_PORT=
  write_state

  if ! wait_for_drain "$old_port"; then
    log "drain timeout for $old_color. It remains running for rollback"
    exit 2
  fi
  if ! stop_container_gracefully "$old_container"; then
    log "old container did not exit within ${BG_STOP_TIMEOUT}s. It remains running for rollback"
    exit 3
  fi
  DRAINING_COLOR=
  write_state
  log "switch completed, active color is $ACTIVE_COLOR"
}

deploy() {
  local image=${1:-} new_color
  [[ -n $image ]] || die 'usage: deploy IMAGE'
  recover_pending_switch
  if [[ $ACTIVE_COLOR == blue ]]; then new_color=green; else new_color=blue; fi
  [[ -z $CANDIDATE_COLOR ]] || die "candidate $CANDIDATE_COLOR already exists"
  run_schema_check "$image"
  set_color_value "$new_color" container "${BG_CONTAINER_PREFIX}-${new_color}"
  set_color_value "$new_color" image "$image"
  CANDIDATE_COLOR=$new_color
  write_state
  start_container "$new_color" "$image"
  if ! health_check "$(port_for "$new_color")"; then
    log "candidate $new_color failed health check. It remains available for inspection"
    exit 4
  fi
  run_smoke "$new_color"
  log "candidate $new_color is ready. Run switch $new_color after review"
}

switch_command() {
  recover_pending_switch
  local color=${1:-$CANDIDATE_COLOR}
  [[ -n $color ]] || die 'no candidate color, use deploy IMAGE first'
  switch_traffic "$color"
}

rollback() {
  recover_pending_switch
  local target=${1:-${DRAINING_COLOR:-$ROLLBACK_COLOR}} container port image
  [[ $target == blue || $target == green ]] || die 'no rollback color available'
  [[ $target != "$ACTIVE_COLOR" ]] || die "$target is already active"
  container=$(container_for "$target")
  port=$(port_for "$target")
  image=$(image_for "$target")
  [[ -n $container && -n $port ]] || die "rollback state is incomplete for $target"
  start_container "$target" "$image"
  health_check "$port" || die "rollback health check failed for $target"
  run_smoke "$target"
  switch_traffic "$target"
}

status() {
  load_state
  printf 'state_file=%s\n' "$BG_STATE_FILE"
  printf 'nginx_include=%s\n' "$BG_NGINX_INCLUDE"
  printf 'nginx_port=%s\n' "$(current_nginx_port || true)"
  printf 'active_color=%s\n' "$ACTIVE_COLOR"
  printf 'active_port=%s\n' "$ACTIVE_PORT"
  printf 'candidate_color=%s\n' "$CANDIDATE_COLOR"
  printf 'draining_color=%s\n' "$DRAINING_COLOR"
  printf 'rollback_color=%s\n' "$ROLLBACK_COLOR"
  printf 'pending_color=%s\n' "$PENDING_COLOR"
  for color in blue green; do
    local container port image running
    container=$(container_for "$color")
    port=$(port_for "$color")
    image=$(image_for "$color")
    running=absent
    if [[ -n $container ]] && docker inspect "$container" >/dev/null 2>&1; then running=$(docker inspect --format '{{.State.Status}}' "$container"); fi
    printf '%s_container=%s\n' "$color" "$container"
    printf '%s_port=%s\n' "$color" "$port"
    printf '%s_image=%s\n' "$color" "$image"
    printf '%s_status=%s\n' "$color" "$running"
    if [[ $running == running && -n $port ]]; then printf '%s_connections=%s\n' "$color" "$(connection_count "$port")"; fi
  done
}

detach_mutation() {
  case "$COMMAND" in status|help) return 0 ;; esac
  [[ ${BG_FOREGROUND:-0} == 1 ]] && return 0
  mkdir -p "$BG_OPERATION_DIR"
  local log_file="$BG_OPERATION_DIR/$(date -u +%Y%m%dT%H%M%SZ)-${COMMAND}.log"
  setsid env BG_FOREGROUND=1 "$0" "$COMMAND" "$@" >"$log_file" 2>&1 < /dev/null &
  printf 'started %s in background, pid=%s, log=%s\n' "$COMMAND" "$!" "$log_file"
  exit 0
}

mkdir -p "$BG_STATE_DIR"
if [[ $COMMAND == init ]]; then
  require_command docker
  load_state
  initialise_state
  exit 0
fi
if [[ $COMMAND == status ]]; then
  require_config
  load_state
  status
  exit 0
fi
if [[ $COMMAND == help || $COMMAND == -h || $COMMAND == --help ]]; then
  cat <<'USAGE'
Usage:
  newapi-bluegreen.sh init
  newapi-bluegreen.sh status
  newapi-bluegreen.sh deploy IMAGE
  newapi-bluegreen.sh switch [blue|green]
  newapi-bluegreen.sh rollback [blue|green]

Mutating commands detach from the SSH session and write an operation log under
BG_STATE_DIR/operations. Set BG_FOREGROUND=1 for a foreground invocation.
USAGE
  exit 0
fi

require_config
detach_mutation "$@"
load_state
exec 9>"$BG_LOCK_FILE"
flock -n 9 || die 'another blue-green operation is already running'

case "$COMMAND" in
  deploy) deploy "$@" ;;
  switch) switch_command "$@" ;;
  rollback) rollback "$@" ;;
  *) die "unknown command: $COMMAND" ;;
esac
