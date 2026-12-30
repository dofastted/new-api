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
BG_DRAIN_STATUS_DIR=${BG_DRAIN_STATUS_DIR:-$BG_STATE_DIR/drain-status}
BG_COMPOSE_PROJECT=${BG_COMPOSE_PROJECT:-newapi-bluegreen}
BG_COMPOSE_FILE=${BG_COMPOSE_FILE:-compose.bluegreen.yml}
BG_SERVICE=${BG_SERVICE:-newapi-app}
BG_CONTAINER_PREFIX=${BG_CONTAINER_PREFIX:-newapi-bluegreen}
BG_BLUE_PORT=${BG_BLUE_PORT:-3001}
BG_GREEN_PORT=${BG_GREEN_PORT:-3002}
BG_BIND_ADDRESS=${BG_BIND_ADDRESS:-127.0.0.1}
BG_HEALTH_PATH=${BG_HEALTH_PATH:-/api/status}
BG_HEALTH_TIMEOUT=${BG_HEALTH_TIMEOUT:-120}
BG_DRAIN_TIMEOUT=${BG_DRAIN_TIMEOUT:-900}
BG_DRAIN_STABLE_SECONDS=${BG_DRAIN_STABLE_SECONDS:-3}
BG_DRAIN_STATUS_MAX_AGE=${BG_DRAIN_STATUS_MAX_AGE:-2}
BG_STOP_TIMEOUT=${BG_STOP_TIMEOUT:-12}
BG_SHUTDOWN_TIMEOUT_SECONDS=${BG_SHUTDOWN_TIMEOUT_SECONDS:-9}
BG_SHUTDOWN_CANCEL_AFTER_SECONDS=${BG_SHUTDOWN_CANCEL_AFTER_SECONDS:-4}
BG_SHUTDOWN_FLUSH_RESERVE_SECONDS=${BG_SHUTDOWN_FLUSH_RESERVE_SECONDS:-2}
BG_LEGACY_FLUSH_WAIT=${BG_LEGACY_FLUSH_WAIT:-8}
BG_LEADER_GATE_FILE=${BG_LEADER_GATE_FILE:-$BG_STATE_DIR/leader-active}
BG_LEADER_WAIT_TIMEOUT=${BG_LEADER_WAIT_TIMEOUT:-30}
BG_BLUE_NODE_NAME=${BG_BLUE_NODE_NAME:-newapi-blue}
BG_GREEN_NODE_NAME=${BG_GREEN_NODE_NAME:-newapi-green}
BG_NGINX_UPSTREAM_HOST=${BG_NGINX_UPSTREAM_HOST:-127.0.0.1}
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
  BLUE_IMAGE_ID=$(state_get blue_image_id)
  GREEN_IMAGE_ID=$(state_get green_image_id)
  BLUE_NODE_NAME=$(state_get blue_node_name)
  GREEN_NODE_NAME=$(state_get green_node_name)
  BLUE_DRAIN_STATUS=$(state_get blue_drain_status)
  GREEN_DRAIN_STATUS=$(state_get green_drain_status)
  CANDIDATE_COLOR=$(state_get candidate_color)
  DRAINING_COLOR=$(state_get draining_color)
  ROLLBACK_COLOR=$(state_get rollback_color)
  PENDING_COLOR=$(state_get pending_color)
  PENDING_PORT=$(state_get pending_port)
  PENDING_PHASE=$(state_get pending_phase)
  LEGACY_ACTIVE=$(state_get legacy_active)
  LEGACY_COLOR=$(state_get legacy_color)
  LEGACY_CONTAINER=$(state_get legacy_container)
  LEGACY_RESTART_POLICY=$(state_get legacy_restart_policy)
  if [[ -z ${LEGACY_COLOR:-} && ${LEGACY_ACTIVE:-no} == yes ]]; then
    LEGACY_COLOR=$ACTIVE_COLOR
  fi
  if [[ -z ${LEGACY_CONTAINER:-} && ${LEGACY_ACTIVE:-no} == yes && -n ${LEGACY_COLOR:-} ]]; then
    LEGACY_CONTAINER=$(container_for "$LEGACY_COLOR")
  fi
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
blue_image_id=$BLUE_IMAGE_ID
green_image_id=$GREEN_IMAGE_ID
blue_node_name=$BLUE_NODE_NAME
green_node_name=$GREEN_NODE_NAME
blue_drain_status=$BLUE_DRAIN_STATUS
green_drain_status=$GREEN_DRAIN_STATUS
candidate_color=$CANDIDATE_COLOR
draining_color=$DRAINING_COLOR
rollback_color=$ROLLBACK_COLOR
pending_color=$PENDING_COLOR
pending_port=$PENDING_PORT
pending_phase=$PENDING_PHASE
legacy_active=$LEGACY_ACTIVE
legacy_color=$LEGACY_COLOR
legacy_container=$LEGACY_CONTAINER
legacy_restart_policy=$LEGACY_RESTART_POLICY
STATE
  chmod 600 "$temporary"
  mv -f "$temporary" "$BG_STATE_FILE"
}

container_for() {
  if [[ $1 == blue ]]; then printf '%s' "$BLUE_CONTAINER"; else printf '%s' "$GREEN_CONTAINER"; fi
}

bluegreen_container_name() {
  local color=$1 name
  name="${BG_CONTAINER_PREFIX}-${color}"
  if [[ ${LEGACY_CONTAINER:-} == "$name" ]]; then name="${name}-slot"; fi
  printf '%s\n' "$name"
}

legacy_container_for() {
  printf '%s\n' "${LEGACY_CONTAINER:-}"
}

is_legacy_color() {
  is_legacy_container_color "$1"
}

is_legacy_container_color() {
  local color=$1 container
  container=$(container_for "$color")
  [[ -n ${LEGACY_COLOR:-} && $color == "$LEGACY_COLOR" && -n ${LEGACY_CONTAINER:-} && $container == "$LEGACY_CONTAINER" ]]
}

is_legacy_slot_color() {
  [[ -n ${LEGACY_COLOR:-} && $1 == "$LEGACY_COLOR" ]]
}

is_legacy_default_rollback_target() {
  is_legacy_container_color "$1" && return 0
  is_legacy_slot_color "$1" && [[ -z $(image_for "$1") ]]
}

is_legacy_traffic_target() {
  if is_legacy_container_color "$1" && [[ ${LEGACY_ACTIVE:-no} == yes ]]; then
    return 0
  fi
  [[ ${PENDING_COLOR:-} == "$1" ]] && is_legacy_slot_color "$1" && is_legacy_handover_phase "${PENDING_PHASE:-}"
}

is_legacy_handover_phase() {
  case $1 in
    legacy_release|legacy_started|legacy_handover|legacy_include_written|legacy_reloaded) return 0 ;;
    *) return 1 ;;
  esac
}

is_legacy_abort_phase() {
  case $1 in
    legacy_abort|legacy_abort_include_written|legacy_abort_reloaded) return 0 ;;
    *) return 1 ;;
  esac
}

port_for() {
  if [[ $1 == blue ]]; then printf '%s' "$BLUE_PORT"; else printf '%s' "$GREEN_PORT"; fi
}

drain_status_file() {
  printf '%s/drain-%s.status\n' "$BG_DRAIN_STATUS_DIR" "$1"
}

image_for() {
  if [[ $1 == blue ]]; then printf '%s' "$BLUE_IMAGE"; else printf '%s' "$GREEN_IMAGE"; fi
}

image_id_for() {
  if [[ $1 == blue ]]; then printf '%s' "$BLUE_IMAGE_ID"; else printf '%s' "$GREEN_IMAGE_ID"; fi
}

docker_image_id() {
  docker image inspect --format '{{.Id}}' "$1"
}

container_image_id() {
  docker inspect --format '{{.Image}}' "$1"
}

container_node_name() {
  local container=$1 configured
  configured=$(docker inspect --format '{{range .Config.Env}}{{println .}}{{end}}' "$container" 2>/dev/null |
    sed -nE 's/^NODE_NAME=(.*)$/\1/p' | head -n1)
  if [[ -n $configured ]]; then
    printf '%s\n' "$configured"
    return 0
  fi
  docker inspect --format '{{.Config.Hostname}}' "$container"
}

node_name_for() {
  if [[ $1 == blue ]]; then printf '%s\n' "$BG_BLUE_NODE_NAME"; else printf '%s\n' "$BG_GREEN_NODE_NAME"; fi
}

validate_node_names() {
  local active_name other_name
  if [[ $ACTIVE_COLOR == blue ]]; then
    active_name=${BLUE_NODE_NAME:-}
    other_name=${GREEN_NODE_NAME:-}
  else
    active_name=${GREEN_NODE_NAME:-}
    other_name=${BLUE_NODE_NAME:-}
  fi
  [[ -n $active_name ]] || die "NODE_NAME is missing for active color $ACTIVE_COLOR"
  if [[ -n $other_name && $active_name == "$other_name" ]]; then
    die 'blue and green instances must use different NODE_NAME values'
  fi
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
    blue:image_id) BLUE_IMAGE_ID=$value ;;
    green:image_id) GREEN_IMAGE_ID=$value ;;
    blue:node_name) BLUE_NODE_NAME=$value ;;
    green:node_name) GREEN_NODE_NAME=$value ;;
    blue:drain_status) BLUE_DRAIN_STATUS=$value ;;
    green:drain_status) GREEN_DRAIN_STATUS=$value ;;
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
  BLUE_IMAGE_ID=
  GREEN_IMAGE_ID=
  BLUE_NODE_NAME=
  GREEN_NODE_NAME=
  BLUE_DRAIN_STATUS=legacy
  GREEN_DRAIN_STATUS=legacy
  set_color_value "$ACTIVE_COLOR" container "$BG_INITIAL_CONTAINER"
  set_color_value "$ACTIVE_COLOR" port "$BG_INITIAL_PORT"
  local initial_image=${BG_INITIAL_IMAGE:-}
  if [[ -z $initial_image ]]; then
    initial_image=$(docker inspect --format '{{.Config.Image}}' "$BG_INITIAL_CONTAINER") || die 'cannot read initial container image'
  fi
  set_color_value "$ACTIVE_COLOR" image "$initial_image"
  local initial_image_id
  initial_image_id=$(container_image_id "$BG_INITIAL_CONTAINER") || die 'cannot read initial container image id'
  set_color_value "$ACTIVE_COLOR" image_id "$initial_image_id"
  local initial_node_name=${BG_INITIAL_NODE_NAME:-}
  if [[ -z $initial_node_name ]]; then
    initial_node_name=$(container_node_name "$BG_INITIAL_CONTAINER") || die 'cannot read initial container NODE_NAME'
  fi
  [[ -n $initial_node_name ]] || die 'BG_INITIAL_NODE_NAME is required when the initial container has no hostname'
  set_color_value "$ACTIVE_COLOR" node_name "$initial_node_name"
  CANDIDATE_COLOR=
  DRAINING_COLOR=
  ROLLBACK_COLOR=
  PENDING_COLOR=
  PENDING_PORT=
  PENDING_PHASE=
  LEGACY_ACTIVE=${BG_INITIAL_LEGACY_ACTIVE:-yes}
  if [[ $LEGACY_ACTIVE == yes ]]; then
    LEGACY_COLOR=$ACTIVE_COLOR
    LEGACY_CONTAINER=$BG_INITIAL_CONTAINER
    LEGACY_RESTART_POLICY=$(docker inspect --format '{{.HostConfig.RestartPolicy.Name}}' "$BG_INITIAL_CONTAINER" 2>/dev/null || true)
    [[ -n $LEGACY_RESTART_POLICY ]] || LEGACY_RESTART_POLICY=no
  else
    LEGACY_COLOR=
    LEGACY_CONTAINER=
    LEGACY_RESTART_POLICY=
  fi
  if [[ $LEGACY_ACTIVE == no ]]; then
    mkdir -p "$(dirname "$BG_LEADER_GATE_FILE")"
    : >"$BG_LEADER_GATE_FILE"
  fi
  mkdir -p "$BG_DRAIN_STATUS_DIR"
  detect_drain_status "$ACTIVE_COLOR"
  validate_node_names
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
    -e SHUTDOWN_TIMEOUT_SECONDS="$BG_SHUTDOWN_TIMEOUT_SECONDS" \
    -e SHUTDOWN_CANCEL_AFTER_SECONDS="$BG_SHUTDOWN_CANCEL_AFTER_SECONDS" "$BG_SERVICE" || {
      log "schema compatibility check failed for $image"
      return 1
    }
}

start_container() {
  local color=$1 image=$2 container port desired_id actual_id status_file desired_node_name actual_node_name
  container=$(container_for "$color")
  port=$(port_for "$color")
  status_file=$(drain_status_file "$color")
  desired_node_name=$(node_name_for "$color")
  [[ -n $container ]] || die "no container name configured for $color"
  [[ -n $port ]] || die "no port configured for $color"
  [[ -n $image ]] || die "no image configured for $color"
  set_color_value "$color" node_name "$desired_node_name"
  validate_node_names
  mkdir -p "$BG_DRAIN_STATUS_DIR"
  desired_id=$(docker_image_id "$image") || die "cannot inspect requested image: $image"
  set_color_value "$color" image_id "$desired_id"
  if docker inspect "$container" >/dev/null 2>&1; then
    actual_id=$(container_image_id "$container") || die "cannot inspect container image: $container"
    actual_node_name=$(container_node_name "$container") || die "cannot inspect container NODE_NAME: $container"
    if [[ $actual_id != "$desired_id" ]]; then
      if [[ $(docker inspect --format '{{.State.Running}}' "$container") == true ]]; then
        die "running container $container has image $actual_id, expected $desired_id"
      fi
      log "removing stopped $color container with stale image: $container"
      docker rm "$container" >/dev/null
    elif [[ $actual_node_name != "$desired_node_name" ]]; then
      if [[ $(docker inspect --format '{{.State.Running}}' "$container") == true ]]; then
        die "running container $container has NODE_NAME $actual_node_name, expected $desired_node_name"
      fi
      log "removing stopped $color container with stale NODE_NAME: $container"
      docker rm "$container" >/dev/null
    fi
  fi
  if docker inspect "$container" >/dev/null 2>&1; then
    if [[ $(docker inspect --format '{{.State.Running}}' "$container") == true ]]; then
      log "$color container already running: $container"
      return
    fi
    rm -f "$status_file"
    docker start "$container" >/dev/null
  else
    rm -f "$status_file"
    export NEW_API_IMAGE=$image
    compose_prefix
    docker compose "${COMPOSE_ARGS[@]}" run -d --no-deps \
      --name "$container" -p "${BG_BIND_ADDRESS}:${port}:3000" \
      -v "$(dirname "$BG_LEADER_GATE_FILE"):/run/newapi-bluegreen:ro" \
      -v "$BG_DRAIN_STATUS_DIR:/run/newapi-drain:rw" \
      -e NODE_TYPE=slave -e NODE_NAME="$desired_node_name" -e PORT=3000 \
      -e NEW_API_LEADER_ELECTION=true \
      -e NEW_API_LEADER_WAIT_FOR_HANDOVER=true \
      -e NEW_API_LEADER_ACTIVATION_FILE=/run/newapi-bluegreen/leader-active \
      -e NEW_API_DRAIN_STATUS_FILE="/run/newapi-drain/drain-${color}.status" \
      -e SHUTDOWN_TIMEOUT_SECONDS="$BG_SHUTDOWN_TIMEOUT_SECONDS" \
      -e SHUTDOWN_FLUSH_RESERVE_SECONDS="$BG_SHUTDOWN_FLUSH_RESERVE_SECONDS" \
      -e SHUTDOWN_CANCEL_AFTER_SECONDS="$BG_SHUTDOWN_CANCEL_AFTER_SECONDS" "$BG_SERVICE" >/dev/null
  fi
  actual_id=$(container_image_id "$container") || die "cannot inspect started container image: $container"
  [[ $actual_id == "$desired_id" ]] || die "container $container started with unexpected image $actual_id, expected $desired_id"
  actual_node_name=$(container_node_name "$container") || die "cannot inspect started container NODE_NAME: $container"
  [[ $actual_node_name == "$desired_node_name" ]] || die "container $container started with NODE_NAME $actual_node_name, expected $desired_node_name"
  # Blue-green containers are stopped by this script after drain. They must not
  # restart behind the operator's back during that state transition.
  docker update --restart=no "$container" >/dev/null
}

start_legacy_container() {
  local container
  container=$(legacy_container_for)
  [[ -n $container ]] || {
    log 'legacy container is not recorded'
    return 1
  }
  if ! docker inspect "$container" >/dev/null 2>&1; then
    log "legacy container is missing: $container"
    return 1
  fi
  if [[ $(docker inspect --format '{{.State.Running}}' "$container") == true ]]; then
    log "legacy container already running: $container"
    return 0
  fi
  docker update --restart=no "$container" >/dev/null || return 1
  docker start "$container" >/dev/null
  if [[ $(docker inspect --format '{{.State.Running}}' "$container") != true ]]; then
    log "legacy container did not start: $container"
    return 1
  fi
  if [[ -n ${BG_TEST_KILL_SCRIPT_SIGNAL:-} && ${BG_TEST_KILL_PHASE:-} == legacy_started ]]; then
    kill -"$BG_TEST_KILL_SCRIPT_SIGNAL" "$$"
  fi
  log "started legacy container without changing its image or environment: $container"
}

legacy_container_running() {
  local container
  container=$(legacy_container_for)
  [[ -n $container ]] || return 1
  docker inspect "$container" >/dev/null 2>&1 || return 1
  [[ $(docker inspect --format '{{.State.Running}}' "$container") == true ]]
}

restore_legacy_color_state() {
  local color=$1 container image image_id node_name
  container=$(legacy_container_for)
  [[ -n $container ]] || die 'legacy container is not recorded'
  image=$(docker inspect --format '{{.Config.Image}}' "$container") || die "cannot inspect legacy container image: $container"
  image_id=$(container_image_id "$container") || die "cannot inspect legacy container image id: $container"
  node_name=$(container_node_name "$container") || die "cannot inspect legacy container NODE_NAME: $container"
  set_color_value "$color" container "$container"
  set_color_value "$color" image "$image"
  set_color_value "$color" image_id "$image_id"
  set_color_value "$color" node_name "$node_name"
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

set_container_restart_policy() {
  local container=$1 policy=$2
  [[ -n $container ]] || return 0
  docker inspect "$container" >/dev/null 2>&1 || return 0
  docker update "--restart=$policy" "$container" >/dev/null
}

set_color_restart_policy() {
  local color=$1 policy=$2
  set_container_restart_policy "$(container_for "$color")" "$policy"
}

set_active_restart_policy() {
  local color=$1
  if is_legacy_container_color "$color"; then
    set_container_restart_policy "$(container_for "$color")" "${LEGACY_RESTART_POLICY:-no}"
  else
    set_color_restart_policy "$color" unless-stopped
  fi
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

leader_ready() {
  local color=$1 port=$2 deadline=$((SECONDS + BG_LEADER_WAIT_TIMEOUT)) headers
  [[ ${BG_LEADER_ELECTION:-1} != 1 ]] && return 0
  while (( SECONDS < deadline )); do
    headers=$(curl --silent --show-error --fail --max-time 5 -D - -o /dev/null "http://127.0.0.1:${port}${BG_HEALTH_PATH}" || true)
    if grep -Eiq '^X-New-API-Leader:[[:space:]]*true[[:space:]]*$' <<<"$headers"; then
      log "$color holds the primary lease"
      return 0
    fi
    sleep 1
  done
  return 1
}

leader_released() {
  local port=$1 headers
  headers=$(curl --silent --show-error --fail --max-time 5 -D - -o /dev/null "http://127.0.0.1:${port}${BG_HEALTH_PATH}" || true)
  grep -Eiq '^X-New-API-Leader:[[:space:]]*false[[:space:]]*$' <<<"$headers"
}

release_leader_gate() {
  local color=$1 port=$2 deadline=$((SECONDS + BG_LEADER_WAIT_TIMEOUT))
  [[ ${BG_LEADER_ELECTION:-1} == 1 ]] || {
    log 'stopped-legacy rollback requires NEW_API_LEADER_ELECTION=1'
    return 1
  }
  rm -f "$BG_LEADER_GATE_FILE"
  if [[ -n ${BG_TEST_KILL_SCRIPT_SIGNAL:-} && ${BG_TEST_KILL_PHASE:-} == legacy_release ]]; then
    kill -"$BG_TEST_KILL_SCRIPT_SIGNAL" "$$"
  fi
  while (( SECONDS < deadline )); do
    if leader_released "$port"; then
      log "$color released the primary lease"
      return 0
    fi
    sleep 1
  done
  log "$color did not release the primary lease before handover timeout"
  return 1
}

restore_leader_gate() {
  local color=$1 port=$2
  activate_leader_gate
  leader_ready "$color" "$port"
}

run_smoke() {
  local color=$1 port
  port=$(port_for "$color")
  if [[ -n ${BG_SMOKE_COMMAND:-} ]]; then
    log "running smoke command against $color"
    BG_PORT=$port BG_COLOR=$color bash -c "$BG_SMOKE_COMMAND"
  fi
}

verify_traffic() {
  local color=$1 port deadline headers route response http_status
  port=$(port_for "$color")
  [[ -n ${BG_VERIFY_TRAFFIC_COMMAND:-} || -n ${BG_VERIFY_LEGACY_TRAFFIC_COMMAND:-} || -n ${BG_TRAFFIC_URL:-} ]] || {
    log 'BG_TRAFFIC_URL or a traffic verification command is required to verify the Nginx backend after reload'
    return 1
  }
  log "verifying Nginx traffic reaches $color"
  deadline=$((SECONDS + BG_LEADER_WAIT_TIMEOUT))
  while (( SECONDS < deadline )); do
    route=$(current_nginx_port || true)
    if [[ $route != "$port" ]]; then
      sleep 1
      continue
    fi
    if is_legacy_traffic_target "$color"; then
      [[ -n ${BG_TRAFFIC_URL:-} ]] || {
        log 'BG_TRAFFIC_URL is required to verify legacy traffic without New API response headers'
        return 1
      }
      if response=$(curl --silent --show-error --fail --max-time 10 -D - -o /dev/null -w '\n%{http_code}' "$BG_TRAFFIC_URL"); then
        http_status=${response##*$'\n'}
        headers=${response%$'\n'$http_status}
        if [[ $http_status == 200 ]] && ! grep -Eiq '^X-New-API-Node:' <<<"$headers"; then
          if [[ -z ${BG_VERIFY_LEGACY_TRAFFIC_COMMAND:-} ]] || BG_PORT=$port BG_COLOR=$color bash -c "$BG_VERIFY_LEGACY_TRAFFIC_COMMAND"; then
            log "Nginx include selected legacy color $color and its traffic probe succeeded without X-New-API-Node"
            return
          fi
        fi
      fi
      sleep 1
      continue
    fi
    if [[ -n ${BG_VERIFY_TRAFFIC_COMMAND:-} ]]; then
      if BG_PORT=$port BG_COLOR=$color bash -c "$BG_VERIFY_TRAFFIC_COMMAND"; then
        return
      fi
    elif headers=$(curl --silent --show-error --fail --max-time 10 -D - -o /dev/null "$BG_TRAFFIC_URL"); then
      if grep -Eiq "^X-New-API-Node:[[:space:]]*newapi-${color}[[:space:]]*$" <<<"$headers"; then
        return
      fi
    fi
    sleep 1
  done
  log "Nginx traffic did not reach $color within ${BG_LEADER_WAIT_TIMEOUT}s"
  return 1
}

activate_leader_gate() {
  mkdir -p "$(dirname "$BG_LEADER_GATE_FILE")"
  : >"$BG_LEADER_GATE_FILE"
}

current_nginx_port() {
  [[ -f $BG_NGINX_INCLUDE ]] || return 0
  sed -nE 's/^server [^:]+:([0-9]+);$/\1/p' "$BG_NGINX_INCLUDE" | head -n1
}

update_nginx() {
  local port=$1 temporary backup
  mkdir -p "$(dirname "$BG_NGINX_INCLUDE")"
  temporary=$(mktemp "${BG_NGINX_INCLUDE}.tmp.XXXXXX")
  backup=$(mktemp "${BG_NGINX_INCLUDE}.bak.XXXXXX")
  if [[ -f $BG_NGINX_INCLUDE ]]; then cp -p "$BG_NGINX_INCLUDE" "$backup"; else : >"$backup"; fi
  printf 'server %s:%s;\n' "$BG_NGINX_UPSTREAM_HOST" "$port" >"$temporary"
  chmod 644 "$temporary"
  if [[ -n ${BG_TEST_KILL_SCRIPT_SIGNAL:-} && ${BG_TEST_KILL_PHASE:-} == before_include ]]; then
    kill -"$BG_TEST_KILL_SCRIPT_SIGNAL" "$$"
  fi
  if [[ -n ${BG_TEST_BEFORE_INCLUDE_COMMAND:-} ]]; then
    BG_PORT=$port bash -c "$BG_TEST_BEFORE_INCLUDE_COMMAND"
  fi
  if [[ -n ${BG_TEST_KILL_SCRIPT_SIGNAL:-} && ${BG_TEST_KILL_PHASE:-} == legacy_handover && ${PENDING_PHASE:-} == legacy_handover ]]; then
    kill -"$BG_TEST_KILL_SCRIPT_SIGNAL" "$$"
  fi
  mv -f "$temporary" "$BG_NGINX_INCLUDE"
  case ${PENDING_PHASE:-} in
    legacy_handover|legacy_started) PENDING_PHASE=legacy_include_written ;;
    legacy_include_written|legacy_reloaded) PENDING_PHASE=legacy_include_written ;;
    legacy_abort) PENDING_PHASE=legacy_abort_include_written ;;
    legacy_abort_include_written|legacy_abort_reloaded) PENDING_PHASE=legacy_abort_include_written ;;
    *) PENDING_PHASE=include_written ;;
  esac
  write_state
  if [[ -n ${BG_TEST_KILL_SCRIPT_SIGNAL:-} && ${BG_TEST_KILL_PHASE:-} == after_include ]]; then
    kill -"$BG_TEST_KILL_SCRIPT_SIGNAL" "$$"
  fi
  if [[ -n ${BG_TEST_KILL_SCRIPT_SIGNAL:-} && ${BG_TEST_KILL_PHASE:-} == after_abort_include && ${PENDING_PHASE:-} == legacy_abort_include_written ]]; then
    kill -"$BG_TEST_KILL_SCRIPT_SIGNAL" "$$"
  fi
  if [[ -n ${BG_TEST_AFTER_INCLUDE_COMMAND:-} ]]; then
    BG_PORT=$port bash -c "$BG_TEST_AFTER_INCLUDE_COMMAND"
  fi
  if ! bash -c "$BG_NGINX_TEST_COMMAND"; then
    mv -f "$backup" "$BG_NGINX_INCLUDE"
    return 1
  fi
  if [[ -n ${BG_TEST_BEFORE_NGINX_RELOAD_COMMAND:-} ]]; then
    BG_PORT=$port bash -c "$BG_TEST_BEFORE_NGINX_RELOAD_COMMAND"
  fi
  if [[ -n ${BG_TEST_KILL_SCRIPT_SIGNAL:-} && ${BG_TEST_KILL_PHASE:-} == before_reload ]]; then
    kill -"$BG_TEST_KILL_SCRIPT_SIGNAL" "$$"
  fi
  if ! bash -c "$BG_NGINX_RELOAD_COMMAND"; then
    mv -f "$backup" "$BG_NGINX_INCLUDE"
    bash -c "$BG_NGINX_TEST_COMMAND" >/dev/null 2>&1 || true
    return 1
  fi
  if [[ -n ${BG_TEST_AFTER_NGINX_RELOAD_COMMAND:-} ]]; then
    BG_PORT=$port bash -c "$BG_TEST_AFTER_NGINX_RELOAD_COMMAND"
  fi
  if [[ ${PENDING_PHASE:-} == legacy_include_written ]]; then
    PENDING_PHASE=legacy_reloaded
  elif [[ ${PENDING_PHASE:-} == legacy_abort_include_written ]]; then
    PENDING_PHASE=legacy_abort_reloaded
  elif [[ ${PENDING_PHASE:-} != legacy_reloaded ]]; then
    PENDING_PHASE=reloaded
  fi
  write_state
  if [[ -n ${BG_TEST_KILL_SCRIPT_SIGNAL:-} && ${BG_TEST_KILL_PHASE:-} == after_reload ]]; then
    kill -"$BG_TEST_KILL_SCRIPT_SIGNAL" "$$"
  fi
  rm -f "$backup"
}

connection_count() {
  local port=$1
  local output
  output=$(ss -Htan state established "sport = :$port" 2>/dev/null) || return 1
  awk 'BEGIN {count=0} NF >= 4 {count++} END {print count + 0}' <<<"$output"
}

drain_status_for() {
  if [[ $1 == blue ]]; then printf '%s\n' "${BLUE_DRAIN_STATUS:-legacy}"; else printf '%s\n' "${GREEN_DRAIN_STATUS:-legacy}"; fi
}

detect_drain_status() {
  local color=$1 file ready active
  file=$(drain_status_file "$color")
  if [[ -r $file ]]; then
    ready=$(awk -F= '$1 == "ready" {print $2; exit}' "$file")
    active=$(awk -F= '$1 == "active" {print $2; exit}' "$file")
    if [[ $ready == true && $active =~ ^[0-9]+$ ]] && status_file_is_fresh "$file"; then
      set_color_value "$color" drain_status supported
      return 0
    fi
  fi
  set_color_value "$color" drain_status legacy
}

app_active_count() {
  local color=$1 file ready active
  file=$(drain_status_file "$color")
  [[ -r $file ]] || return 1
  ready=$(awk -F= '$1 == "ready" {print $2; exit}' "$file")
  active=$(awk -F= '$1 == "active" {print $2; exit}' "$file")
  [[ $ready == true && $active =~ ^[0-9]+$ ]] || return 1
  status_file_is_fresh "$file" || return 1
  printf '%s\n' "$active"
}

status_file_is_fresh() {
  local file=$1 updated now
  updated=$(awk -F= '$1 == "updated_unix_seconds" {print $2; exit}' "$file")
  [[ $updated =~ ^[0-9]+$ ]] || return 1
  now=$(date +%s)
  (( updated <= now && now - updated <= BG_DRAIN_STATUS_MAX_AGE ))
}

nginx_old_workers_drained() {
  if [[ -n ${BG_NGINX_OLD_WORKER_CHECK_COMMAND:-} ]]; then
    bash -c "$BG_NGINX_OLD_WORKER_CHECK_COMMAND"
    return
  fi
  command -v ps >/dev/null 2>&1 || return 1
  ! ps -eo args 2>/dev/null | grep -F 'nginx: worker process is shutting down' | grep -v grep >/dev/null
}

wait_for_drain() {
  local color=$1 port=$2 deadline count stable=0 drain_status kill_triggered=0
  drain_status=$(drain_status_for "$color")
  deadline=$((SECONDS + BG_DRAIN_TIMEOUT))
  while (( SECONDS < deadline )); do
    if [[ -n ${BG_TEST_KILL_SCRIPT_SIGNAL:-} && ${BG_TEST_KILL_PHASE:-} == drain && $kill_triggered == 0 ]]; then
      kill_triggered=1
      kill -"$BG_TEST_KILL_SCRIPT_SIGNAL" "$$"
    fi
    if [[ $drain_status == supported ]]; then
      if count=$(app_active_count "$color"); then
        log "draining $color with application active requests=$count"
        if [[ $count == 0 ]] && nginx_old_workers_drained; then
          ((stable += 1))
          (( stable >= BG_DRAIN_STABLE_SECONDS )) && return 0
        else
          if [[ $count == 0 ]]; then
            log "application requests drained, but old Nginx workers are still active for $color"
          fi
          stable=0
        fi
      else
        log "application drain status is unavailable for $color. Treating it as not drained"
        stable=0
      fi
    else
      if ! count=$(connection_count "$port"); then
        log "cannot read established connections for legacy $color. Treating it as not drained"
        stable=0
        sleep 1
        continue
      fi
      log "draining legacy $color, established upstream connections=$count"
      if [[ $count == 0 ]] && nginx_old_workers_drained; then
        ((stable += 1))
        (( stable >= BG_DRAIN_STABLE_SECONDS )) && return 0
      else
        stable=0
      fi
    fi
    sleep 1
  done
  return 1
}

abort_legacy_handover() {
  local target=$1 old_color=$2 target_port old_port legacy_container
  target_port=$(port_for "$target")
  old_port=$(port_for "$old_color")
  legacy_container=$(legacy_container_for)

  if [[ $(current_nginx_port || true) == "$target_port" ]]; then
    PENDING_PHASE=legacy_abort
    write_state
    if ! update_nginx "$old_port" || ! verify_traffic "$old_color"; then
      log 'could not restore Nginx traffic to the active blue-green instance during legacy handover abort'
      return 1
    fi
  elif [[ $(current_nginx_port || true) != "$old_port" ]]; then
    log 'legacy handover abort found an unexpected Nginx backend'
    return 1
  fi
  if legacy_container_running && ! stop_container_gracefully "$legacy_container" yes; then
    log "legacy container did not stop during handover abort: $legacy_container"
    return 1
  fi
  if ! restore_leader_gate "$old_color" "$old_port"; then
    log "active blue-green instance did not reacquire the primary lease after handover abort: $old_color"
    return 1
  fi
  LEGACY_ACTIVE=no
  PENDING_COLOR=
  PENDING_PORT=
  PENDING_PHASE=
  write_state
  log "legacy handover aborted and traffic remained on $old_color"
}

recover_legacy_abort() {
  local target=$PENDING_COLOR old_color=$ACTIVE_COLOR
  [[ -n $target && -n $old_color ]] || {
    log 'legacy abort recovery state is incomplete'
    return 1
  }
  abort_legacy_handover "$target" "$old_color"
}

finalize_legacy_handover() {
  local target=$1 old_color=$2 target_port
  target_port=$(port_for "$target")
  ACTIVE_COLOR=$target
  ACTIVE_PORT=$target_port
  CANDIDATE_COLOR=
  DRAINING_COLOR=$old_color
  ROLLBACK_COLOR=$old_color
  LEGACY_ACTIVE=yes
  restore_legacy_color_state "$target"
  PENDING_COLOR=
  PENDING_PORT=
  PENDING_PHASE=
  write_state
  set_active_restart_policy "$target"
  drain_and_stop "$old_color" "$target"
}

recover_legacy_handover() {
  local target=$PENDING_COLOR old_color=$ACTIVE_COLOR target_port=$PENDING_PORT old_port
  old_port=$(port_for "$old_color")
  log "recovering legacy handover for $target from phase ${PENDING_PHASE:-unknown}"
  if [[ ${PENDING_PHASE:-} == legacy_release ]]; then
    abort_legacy_handover "$target" "$old_color" || return 1
    return 0
  fi
  if ! leader_released "$old_port"; then
    abort_legacy_handover "$target" "$old_color" || return 1
    return 0
  fi
  if ! legacy_container_running; then
    if ! start_legacy_container; then
      abort_legacy_handover "$target" "$old_color" || true
      return 1
    fi
  fi
  if ! health_check "$target_port" || ! detect_drain_status "$target" || ! run_smoke "$target"; then
    abort_legacy_handover "$target" "$old_color" || true
    return 1
  fi
  PENDING_PHASE=legacy_handover
  write_state
  if ! update_nginx "$target_port" || ! verify_traffic "$target"; then
    abort_legacy_handover "$target" "$old_color" || true
    return 1
  fi
  finalize_legacy_handover "$target" "$old_color"
}

recover_pending_switch() {
  [[ -n $PENDING_COLOR ]] || return 0
  local old_color=$ACTIVE_COLOR pending_color=$PENDING_COLOR pending_port=$PENDING_PORT
  if is_legacy_slot_color "$pending_color" && is_legacy_handover_phase "${PENDING_PHASE:-}"; then
    recover_legacy_handover
    return $?
  fi
  if is_legacy_slot_color "$pending_color" && is_legacy_abort_phase "${PENDING_PHASE:-}"; then
    recover_legacy_abort
    return $?
  fi
  log "recovering pending Nginx switch for $pending_color from phase ${PENDING_PHASE:-unknown}"
  health_check "$pending_port" || die "pending candidate $pending_color is not healthy"
  detect_drain_status "$pending_color"
  update_nginx "$pending_port" || die 'pending switch recovery could not validate or reload Nginx'
  verify_traffic "$pending_color" || return 1
  ACTIVE_COLOR=$pending_color
  ACTIVE_PORT=$pending_port
  DRAINING_COLOR=$old_color
  ROLLBACK_COLOR=$old_color
  CANDIDATE_COLOR=
  PENDING_COLOR=
  PENDING_PORT=
  PENDING_PHASE=
  write_state
}

drain_and_stop() {
  local old_color=$1 expected_active=$2 old_container old_port preserve_config=no
  old_container=$(container_for "$old_color")
  old_port=$(port_for "$old_color")
  if ! wait_for_drain "$old_color" "$old_port"; then
    log "drain timeout for $old_color. It remains running for rollback or continue-drain"
    return 2
  fi
  if is_legacy_container_color "$old_color"; then
    log "waiting ${BG_LEGACY_FLUSH_WAIT}s for the legacy batch updater after connections reached zero"
    sleep "$BG_LEGACY_FLUSH_WAIT"
  fi

  flock 9
  load_state
  if [[ $ACTIVE_COLOR != "$expected_active" || $DRAINING_COLOR != "$old_color" ]]; then
    flock -u 9
    log "drain for $old_color was superseded by another switch"
    return 0
  fi
  if ! stop_container_gracefully "$old_container" "$preserve_config"; then
    flock -u 9
    log "old container did not exit within ${BG_STOP_TIMEOUT}s. It remains running for rollback"
    return 3
  fi
  if is_legacy_container_color "$old_color"; then
    activate_leader_gate
    LEGACY_ACTIVE=no
    set_color_value "$old_color" container "$(bluegreen_container_name "$old_color")"
    set_color_value "$old_color" image ''
    set_color_value "$old_color" image_id ''
    set_color_value "$old_color" node_name "$(node_name_for "$old_color")"
  elif is_legacy_traffic_target "$expected_active"; then
    LEGACY_ACTIVE=yes
  fi
  set_active_restart_policy "$expected_active"
  if ! is_legacy_color "$expected_active" && ! leader_ready "$expected_active" "$ACTIVE_PORT"; then
    log "active color $expected_active is serving traffic but has not acquired the primary lease"
    flock -u 9
    return 4
  fi
  DRAINING_COLOR=
  write_state
  flock -u 9
  log "drain completed for $old_color"
}

switch_traffic() {
  local new_color=$1 old_color old_port new_port
  [[ $new_color == blue || $new_color == green ]] || die 'switch color must be blue or green'
  [[ $new_color != "$ACTIVE_COLOR" ]] || die "$new_color is already active"
  new_port=$(port_for "$new_color")
  old_color=$ACTIVE_COLOR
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
  if ! verify_traffic "$new_color"; then
    log "Nginx traffic did not reach $new_color. The pending switch remains recoverable"
    return 1
  fi

  set_color_restart_policy "$old_color" no
  set_active_restart_policy "$new_color"

  ACTIVE_COLOR=$new_color
  ACTIVE_PORT=$new_port
  CANDIDATE_COLOR=
  DRAINING_COLOR=$old_color
  ROLLBACK_COLOR=$old_color
  PENDING_COLOR=
  PENDING_PORT=
  PENDING_PHASE=
  write_state

  # Nginx has switched and the state is durable. Rollback must be able to
  # acquire the lock while the previous listener is being drained.
  flock -u 9
  drain_and_stop "$old_color" "$new_color"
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
  set_color_value "$new_color" node_name "$(node_name_for "$new_color")"
  validate_node_names
  CANDIDATE_COLOR=$new_color
  write_state
  start_container "$new_color" "$image"
  write_state
  if ! health_check "$(port_for "$new_color")"; then
    log "candidate $new_color failed health check. It remains available for inspection"
    exit 4
  fi
  detect_drain_status "$new_color"
  write_state
  run_smoke "$new_color"
  log "candidate $new_color is ready. Run switch $new_color after review"
}

rollback_to_stopped_legacy() {
  local target=$1 old_color=$ACTIVE_COLOR old_port
  old_port=$(port_for "$old_color")
  if [[ ${BG_LEADER_ELECTION:-1} != 1 ]]; then
    log 'stopped-legacy rollback requires NEW_API_LEADER_ELECTION=1'
    return 1
  fi

  PENDING_COLOR=$target
  PENDING_PORT=$(port_for "$target")
  PENDING_PHASE=legacy_release
  write_state
  if ! release_leader_gate "$old_color" "$old_port"; then
    abort_legacy_handover "$target" "$old_color" || true
    return 2
  fi

  PENDING_PHASE=legacy_started
  write_state
  if ! start_legacy_container; then
    abort_legacy_handover "$target" "$old_color" || true
    return 3
  fi
  if ! health_check "$PENDING_PORT" || ! detect_drain_status "$target" || ! run_smoke "$target"; then
    abort_legacy_handover "$target" "$old_color" || true
    return 4
  fi

  PENDING_PHASE=legacy_handover
  write_state
  recover_legacy_handover
}

switch_command() {
  recover_pending_switch
  local color=${1:-$CANDIDATE_COLOR}
  [[ -n $color ]] || die 'no candidate color, use deploy IMAGE first'
  switch_traffic "$color"
}

rollback() {
  recover_pending_switch
  local target=${1:-${DRAINING_COLOR:-$ROLLBACK_COLOR}} container port image switch_result=0
  [[ $target == blue || $target == green ]] || die 'no rollback color available'
  [[ $target != "$ACTIVE_COLOR" ]] || die "$target is already active"
  port=$(port_for "$target")
  [[ -n $port ]] || die "rollback state is incomplete for $target"
  if is_legacy_default_rollback_target "$target"; then
    if [[ ${LEGACY_ACTIVE:-no} != yes ]] || ! legacy_container_running; then
      rollback_to_stopped_legacy "$target"
      return $?
    fi
    restore_legacy_color_state "$target"
  else
    container=$(container_for "$target")
    image=$(image_for "$target")
    [[ -n $container && -n $image ]] || die "rollback state is incomplete for $target"
    start_container "$target" "$image"
    health_check "$port" || die "rollback health check failed for $target"
    detect_drain_status "$target"
    write_state
    run_smoke "$target"
  fi
  switch_result=0
  switch_traffic "$target" || switch_result=$?
  if [[ $switch_result == 0 ]]; then
    return 0
  fi
  if [[ $switch_result == 2 && $ACTIVE_COLOR == "$target" ]]; then
    log "rollback traffic is active on $target. The previous color remains available for continue-drain"
    return 0
  fi
  return 1
}

rollback_legacy() {
  recover_pending_switch
  local target=${1:-${LEGACY_COLOR:-}} switch_result=0
  [[ $target == blue || $target == green ]] || die 'no legacy color is recorded'
  is_legacy_slot_color "$target" || die "$target is not the recorded legacy color"
  [[ $target != "$ACTIVE_COLOR" ]] || die "$target is already active"
  if [[ ${LEGACY_ACTIVE:-no} == yes ]] && legacy_container_running; then
    restore_legacy_color_state "$target"
    switch_traffic "$target" || switch_result=$?
  else
    rollback_to_stopped_legacy "$target" || switch_result=$?
  fi
  return "$switch_result"
}

continue_drain() {
  recover_pending_switch
  [[ -n $DRAINING_COLOR ]] || die 'no draining color is recorded'
  local expected_active=$ACTIVE_COLOR draining_color=$DRAINING_COLOR
  flock -u 9
  drain_and_stop "$draining_color" "$expected_active"
}

abandon_candidate() {
  recover_pending_switch
  [[ -n $CANDIDATE_COLOR ]] || {
    log 'no candidate is recorded'
    return 0
  }
  [[ $CANDIDATE_COLOR != "$ACTIVE_COLOR" && $CANDIDATE_COLOR != "$DRAINING_COLOR" ]] || die 'cannot abandon active or draining color'
  local color=$CANDIDATE_COLOR container
  container=$(container_for "$color")
  stop_container_gracefully "$container" || die "candidate $color did not stop within ${BG_STOP_TIMEOUT}s"
  CANDIDATE_COLOR=
  write_state
  log "candidate $color abandoned"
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
  printf 'pending_phase=%s\n' "$PENDING_PHASE"
  printf 'legacy_active=%s\n' "$LEGACY_ACTIVE"
  for color in blue green; do
    local container port image image_id actual_image_id running drain_status active_count
    container=$(container_for "$color")
    port=$(port_for "$color")
    image=$(image_for "$color")
    image_id=$(image_id_for "$color")
    drain_status=$(drain_status_for "$color")
    running=absent
    if [[ -n $container ]] && docker inspect "$container" >/dev/null 2>&1; then running=$(docker inspect --format '{{.State.Status}}' "$container"); fi
    printf '%s_container=%s\n' "$color" "$container"
    printf '%s_port=%s\n' "$color" "$port"
    printf '%s_image=%s\n' "$color" "$image"
    printf '%s_image_id=%s\n' "$color" "$image_id"
    printf '%s_drain_status=%s\n' "$color" "$drain_status"
    printf '%s_status=%s\n' "$color" "$running"
    if [[ $running == running && -n $port ]]; then
      local connection_count_value
      if connection_count_value=$(connection_count "$port"); then
        printf '%s_connections=%s\n' "$color" "$connection_count_value"
      else
        printf '%s_connections=unavailable\n' "$color"
      fi
      if active_count=$(app_active_count "$color"); then printf '%s_active_requests=%s\n' "$color" "$active_count"; fi
    fi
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
  newapi-bluegreen.sh rollback-legacy [blue|green]
  newapi-bluegreen.sh continue-drain
  newapi-bluegreen.sh abandon-candidate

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
  rollback-legacy) rollback_legacy "$@" ;;
  continue-drain) continue_drain "$@" ;;
  abandon-candidate) abandon_candidate "$@" ;;
  *) die "unknown command: $COMMAND" ;;
esac
