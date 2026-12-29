# New API blue-green deployment

This package keeps two New API containers on loopback ports and changes only a
private Nginx include that belongs to the New API upstream. The script uses a
file lock, records an atomic state file, starts mutating operations through
`setsid`, and writes detached operation logs. The configuration file and the
environment file stay outside the public repository.

## One-time private bootstrap

1. Create a private compose file based on `compose.bluegreen.example.yml`.
   Add the same volumes and runtime settings used by the current New API
   container. Set `NEW_API_IMAGE` through the environment when running the
   script.
2. Set one stable `SESSION_SECRET` for both colors. Set `CRYPTO_SECRET` to the
   same stable value used by the current deployment when it is configured.
   New API refuses to start a slave without an explicit `SESSION_SECRET`.
   Keep `BG_INITIAL_LEGACY_ACTIVE=yes` for the first cutover from a legacy
   master so the script waits through the legacy batch interval before TERM.
3. Set `SQL_DSN`, `LOG_SQL_DSN`, `REDIS_CONN_STRING`, upstream credentials, and
   all other private values through a private runtime env file. Both colors
   must use the same database and Redis. Set `SQL_MAX_OPEN_CONNS` and
   `SQL_MAX_IDLE_CONNS` explicitly so the two pools fit the database limit.
   Enable `NEW_API_LEADER_ELECTION` and mount the script state directory at
   `/run/newapi-bluegreen` so the database lease can move primary duties to the
   candidate. The gate stays absent until the first legacy master has stopped.
4. Set `NODE_TYPE=master` only on the existing color. The candidate always
   receives `NODE_TYPE=slave` from the script. The slave serves normal HTTP
   billing traffic and therefore still needs the shared database and Redis.
   Startup migrations remain master-only. Primary maintenance acquires the
   database lease before running and releases it at the beginning of shutdown.
5. Change only the two New API Nginx locations so their `proxy_pass` points to
   a named upstream. Put `include /private/path/newapi-upstream.conf;` inside
   that upstream. Preserve the existing request, WebSocket, buffering, and
   timeout directives. Do not change other sites in the shared Nginx file.
6. Run `nginx -t` once after this private bootstrap. The script repeats this
   check before every reload.

The existing Nginx workers may retain HTTP/2, keepalive, or streaming
connections to the old port after reload. The script never treats a fixed
grace period as a successful drain. A current New API build publishes a
loopback-only status file with readiness, draining state, and the number of
active HTTP and WebSocket handlers. The script sends TERM only after that
number has stayed at zero for `BG_DRAIN_STABLE_SECONDS`. If the file is
missing, unreadable, or not ready, the script treats the instance as legacy
and requires zero `ESTABLISHED` upstream connections plus no old Nginx worker
in the shutting-down state. `TIME-WAIT` sockets are excluded. The optional
`BG_NGINX_OLD_WORKER_CHECK_COMMAND` can provide the worker check for a custom
Nginx process layout.

The default `BG_DRAIN_TIMEOUT` is 900 seconds. A timeout leaves the old
container running and keeps rollback available. The lock is released while
waiting, so `rollback` can run immediately. `continue-drain` resumes a timed
out or interrupted drain.

## Commands

```sh
export BG_STATE_DIR=/private/state/newapi-bluegreen
export BG_COMPOSE_FILE=/private/deploy/compose.bluegreen.yml
export BG_RUNTIME_ENV_FILE=/private/config/newapi-runtime.env
export BG_NGINX_INCLUDE=/private/nginx/newapi-upstream.conf
export BG_INITIAL_COLOR=blue
export BG_INITIAL_CONTAINER=newapi-app-current
export BG_INITIAL_PORT=3001

./newapi-bluegreen.sh init
./newapi-bluegreen.sh status
./newapi-bluegreen.sh deploy REGISTRY/IMAGE:TAG
./newapi-bluegreen.sh status
./newapi-bluegreen.sh switch green
./newapi-bluegreen.sh rollback blue
./newapi-bluegreen.sh continue-drain
./newapi-bluegreen.sh abandon-candidate
```

The initial state command only records the currently serving container. It does
not reload Nginx. Before the first use, verify `BG_INITIAL_PORT` matches the
server line in the private include and that the recorded container is the New
API container.

`deploy` runs the binary's read-only schema compatibility preflight before it
starts the candidate. The preflight refuses missing tables, missing columns,
incompatible column families, incompatible nullability, and the unique
`quota_data` bucket index required for concurrent dashboard writes. A failed
preflight stops the blue-green path and requires the normal maintenance
migration procedure with a backup and a rollback plan.

`deploy` starts the candidate and runs the direct health check. It leaves
traffic on the old color. Run any private smoke command through
`BG_SMOKE_COMMAND`, then invoke `switch`.

`switch` writes a pending state before the Nginx change, runs `nginx -t`,
reloads Nginx, verifies the expected node through the Nginx entry point, waits
for the old application or legacy connection state to drain, and sends TERM to
the old process. It never sends KILL. If the reload, drain, or stop fails,
inspect `status` and the detached log. A failed drain leaves the new color
active and the old color available for rollback. `continue-drain` is safe to
repeat.

`rollback` starts the previous color if it is stopped, checks it, and performs
the same Nginx switch and drain sequence. It does not run a migration.

The long blue-green drain happens before TERM and can use up to
`BG_DRAIN_TIMEOUT`, which defaults to 900 seconds. After TERM, New API uses a
short bounded shutdown. It rejects new requests immediately, keeps active
requests for four seconds, cancels remaining request contexts at
`SHUTDOWN_CANCEL_AFTER_SECONDS`, and gives request settlement and batch or
dashboard flushes one shared nine-second deadline from `SHUTDOWN_TIMEOUT_SECONDS`.
The example Compose file gives Docker a twelve-second stop grace period so the
application deadline has a small external margin. The script uses the same
four and nine-second application values and waits up to twelve seconds for the
container to exit.

Mutating commands detach automatically so an SSH disconnect does not cancel
them. Use `BG_FOREGROUND=1` when an attached log is preferred. The lock covers
state transitions and container replacement. It is released while waiting for
drain, which leaves rollback available.

For a legacy master whose shutdown does not flush the five-second batch window,
keep `BG_INITIAL_LEGACY_ACTIVE=yes` and set `BG_LEGACY_FLUSH_WAIT` above the
configured batch interval. The first cutover waits this period before sending
TERM and activates the leader gate only after the legacy color has stopped.

`SHUTDOWN_TIMEOUT_SECONDS` applies to ordinary TERM handling. It does not
shorten the blue-green pre-TERM drain. Keep the private runtime environment,
Compose stop grace period, and script values aligned when changing the four or
nine-second defaults.

The `BG_TEST_KILL_SCRIPT_SIGNAL` and `BG_TEST_KILL_PHASE` variables are test
hooks for the local regression script. They are intended for rehearsal only.
The supported phases are `before_include`, `after_include`, `before_reload`,
and `after_reload`. After an interrupted operation, run `status` and then
`continue-drain` or `rollback` as appropriate. Recovery re-runs `nginx -t`,
reloads the expected include, and verifies the node through the public entry
point before finalizing state.

`BG_TRAFFIC_URL` or `BG_VERIFY_TRAFFIC_COMMAND` is required. The verification
must make a request through the New API Nginx entry point and confirm the
expected `X-New-API-Node` value. Direct health checks do not prove that Nginx
reloaded the new include.

`NEW_API_DRAIN_STATUS_FILE` is an internal file path mounted only into the
application containers. Do not expose it through an HTTP route or the shared
Nginx ingress. The status writer updates it atomically. A status read failure
keeps the old instance in the pre-TERM drain phase.

## Resource guardrails

Measure disk space and active build jobs before the WSL build or rehearsal.
Keep at least 40 GB free in the WSL ext4 build directory and run only one heavy
build or rehearsal at a time. On the host, reserve memory for PostgreSQL,
Redis, Nginx, and the second application process. The observed application
process was about 200 MiB in the read-only check, so two application processes
fit the observed available memory with headroom, subject to upstream request
buffers and Go heap growth. The database pool values must still be checked
against the actual PostgreSQL `max_connections` and other clients.

This deployment does not change CRAG authorization, store, AFO, or usage-board
Nginx locations. Do not place host names, addresses, credentials, image
registries, or real request samples in this directory.
