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
   Enable `NEW_API_LEADER_ELECTION`. Mount only the leader gate directory
   read-only at `/run/newapi-bluegreen` and mount the separate drain status
   directory read-write at `/run/newapi-drain`. The script state and lock
   directory must not be mounted into New API. A stopped-legacy rollback
   removes the gate so the active blue-green process releases its primary
   lease before the original legacy master starts. The gate is restored if
   the handover cannot complete.
4. Set `NODE_TYPE=master` only on the existing color. The candidate always
   receives `NODE_TYPE=slave` from the script. The slave serves normal HTTP
   billing traffic and therefore still needs the shared database and Redis.
   Startup migrations remain master-only. Primary maintenance acquires the
   database lease before running and releases it at the beginning of shutdown.
   Configure different stable `NODE_NAME` values for blue and green. The
   script rejects a deployment when both colors would use the same value.
   The initial legacy container is recorded separately with its original
   image, environment, hostname, and container name. It is never removed or
   recreated by the blue-green Compose service.
5. Change only the two New API Nginx locations so their `proxy_pass` points to
   a named upstream. Put `include /private/path/newapi-upstream.conf;` inside
   that upstream. Preserve the existing request, WebSocket, buffering, and
   timeout directives. Do not change other sites in the shared Nginx file.
   `BG_BIND_ADDRESS` defaults to `127.0.0.1`. Keep it when Nginx shares the
   host namespace with the containers. If Nginx runs in another network
   namespace, set it to a reachable bind address and set
   `BG_NGINX_UPSTREAM_HOST` to the corresponding address written in the
   private include.
6. Run `nginx -t` once after this private bootstrap. The script repeats this
   check before every reload.

The existing Nginx workers may retain HTTP/2, keepalive, or streaming
connections to the old port after reload. The script never treats a fixed
grace period as a successful drain. A current New API build publishes a
loopback-only status file every 500 milliseconds with readiness, draining
state, an update timestamp, and the number of active HTTP and WebSocket
handlers. The script sends TERM only after that number has stayed at zero for
`BG_DRAIN_STABLE_SECONDS`. A supported status file older than
`BG_DRAIN_STATUS_MAX_AGE`, which defaults to two seconds, is treated as
unavailable. A failed status write removes the previous file so an old
`active=0` value cannot be reused. If the file is missing, unreadable, or not
ready for a legacy instance, the script requires zero `ESTABLISHED` upstream
connections plus no old Nginx worker in the shutting-down state. `TIME-WAIT`
sockets are excluded. A failed `ss` command is treated as not drained. The
optional `BG_NGINX_OLD_WORKER_CHECK_COMMAND` can provide the worker check for a
custom Nginx process layout.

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
export BG_LEADER_DIR=/private/state/newapi-bluegreen
export BG_DRAIN_STATUS_DIR=/private/state/newapi-bluegreen/drain-status
export BG_INITIAL_COLOR=blue
export BG_INITIAL_CONTAINER=newapi-app-current
export BG_INITIAL_PORT=3001

./newapi-bluegreen.sh init
./newapi-bluegreen.sh status
./newapi-bluegreen.sh deploy REGISTRY/IMAGE:TAG
./newapi-bluegreen.sh status
./newapi-bluegreen.sh switch green
./newapi-bluegreen.sh rollback blue
./newapi-bluegreen.sh rollback-legacy blue
./newapi-bluegreen.sh continue-drain
./newapi-bluegreen.sh abandon-candidate
```

The initial state command only records the currently serving container. It does
not reload Nginx. Before the first use, verify `BG_INITIAL_PORT` matches the
server line in the private include and that the recorded container is the New
API container.

`deploy` runs the binary's read-only schema compatibility preflight before it
starts the candidate. The preflight refuses missing tables, missing columns,
incompatible column families, and incompatible nullability. `quota_data`
retains the schema used by `origin/main`, including its node dimension, and
does not require a blue-green-only unique index or startup deduplication. A
failed preflight stops the blue-green path and requires the normal maintenance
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

`rollback` uses the image recorded for the target color by default. It selects
the recorded legacy container only while that color still owns the legacy
container, or after the legacy container has just retired and the color has no
blue-green release recorded. Once a color has held a newer release, use the
explicit `rollback-legacy` command when returning to the original container.
This prevents a later rollback from silently starting the oldest legacy image.

`rollback-legacy` handles the recorded legacy container separately. If it is
still running, the script switches to it directly and then drains the
blue-green instance. If it is stopped, the script first removes the leader gate
and waits for the serving blue-green process to report
`X-New-API-Leader: false`. The legacy master then starts while traffic still
uses the blue-green process. The script runs the legacy health and smoke
checks, reloads Nginx, verifies a successful response without
`X-New-API-Node`, and only then sends the serving traffic to legacy. It drains
and stops the blue-green process after the route has moved. The script never
deletes or recreates the legacy container. A handover failure restores the
include and the leader gate while traffic stays on the blue-green process. It
does not run a migration.

The serving color is changed to Docker `unless-stopped` after a successful
switch. A drained color is changed to `no`. The original legacy restart policy
is recorded during `init`, temporarily changed to `no` while the legacy
container is retired, and restored after an explicit or eligible legacy
rollback. A reboot during drain therefore starts the Nginx-selected color and
does not auto-start a retired legacy master.

The long blue-green drain happens before TERM and can use up to
`BG_DRAIN_TIMEOUT`, which defaults to 900 seconds. After TERM, New API uses a
short bounded shutdown. It rejects new requests immediately, keeps active
requests until `SHUTDOWN_CANCEL_AFTER_SECONDS`, gives request and background-
task draining the first seven seconds by default, and reserves two seconds
for batch and dashboard flushing. The two phases share the nine-second
`SHUTDOWN_TIMEOUT_SECONDS` budget.
When a process loses the primary lease, the system-task runner stops claiming
new primary work, cancels claimed handlers, waits for them to finish, and only
then reports that the lease was released. A task cancelled during a handover
is requeued for the next primary node.
Subscription reset, Codex credential refresh, and channel balance detection use
the same primary-duty gate. They stop accepting new rounds when handover
starts, cancel the current round, and keep the lease until the round has
finished or the handover deadline is reached. A failed handover leaves the
serving process primary and reopens the duty gate after the in-flight work
finishes.
The example Compose file gives Docker a twelve-second stop grace period so the
application deadline has a small external margin. The script uses the same
four, two, nine, and twelve-second application values.

Mutating commands detach automatically so an SSH disconnect does not cancel
them. Use `BG_FOREGROUND=1` when an attached log is preferred. The lock covers
state transitions and container replacement. It is released while waiting for
drain, which leaves rollback available.

For a legacy master whose shutdown does not flush the five-second batch window,
keep `BG_INITIAL_LEGACY_ACTIVE=yes` and set `BG_LEGACY_FLUSH_WAIT` above the
configured batch interval. The first cutover waits this period before sending
TERM. A stopped-legacy rollback releases the blue-green lease through the
leader gate before starting the original master, then restores the gate if the
handover is aborted.

`SHUTDOWN_TIMEOUT_SECONDS` applies to ordinary TERM handling. It does not
shorten the blue-green pre-TERM drain. Keep the private runtime environment,
Compose stop grace period, and script values aligned when changing the four or
nine-second defaults. Keep `SHUTDOWN_FLUSH_RESERVE_SECONDS` aligned with the
reserved flush window as well.

The `BG_TEST_KILL_SCRIPT_SIGNAL` and `BG_TEST_KILL_PHASE` variables are test
hooks for the local regression script. They are intended for rehearsal only.
The supported phases are `before_include`, `after_include`, `before_reload`,
`after_reload`, `drain`, `legacy_release`, `legacy_started`,
`legacy_handover`, and `after_abort_include`. The regression suite also
exercises a kill while an aborted legacy handover is writing its restore
include. After an interrupted operation, run `status` and then
`continue-drain`, `rollback`, or `rollback-legacy` as appropriate. Recovery
re-runs `nginx -t`, reloads the expected include, and verifies the node through
the private entry point before finalizing state.

`BG_TRAFFIC_URL`, `BG_VERIFY_TRAFFIC_COMMAND`, or
`BG_VERIFY_LEGACY_TRAFFIC_COMMAND` is required. New colors are verified with a
request through the New API Nginx entry point and the expected
`X-New-API-Node` value. Legacy verification requires `BG_TRAFFIC_URL`, a
successful response, and no `X-New-API-Node` response header. The active
private include must select the legacy port as well. A private
`BG_VERIFY_LEGACY_TRAFFIC_COMMAND` can add a legacy-specific response check.
Direct health checks alone do not prove that Nginx reloaded the new include.

`NEW_API_DRAIN_STATUS_FILE` is an internal file path mounted only into the
application containers. Do not expose it through an HTTP route or the shared
Nginx ingress. The status directory is the only writable host directory
mounted into the application. The leader gate is read-only, and the script
state and lock directory remain outside the container. The status writer
updates the file atomically on a 500 millisecond timer. A status read failure
or stale timestamp keeps the old instance in the pre-TERM drain phase.

## HTTP/2 client note

The WSL rehearsal found a client-specific behavior in httpx 0.28.1 with
`http2=True`. During a normal Nginx GOAWAY, httpcore can raise
`RemoteProtocolError` to a stream that had already been accepted. The observed
stream IDs were within the GOAWAY `last_stream_id`. Concurrent curl HTTP/2,
Go `net/http`, and Node `http2` requests completed through ten reloads with no
failures, and HTTP/1.1 httpx requests also completed without failures.

httpx keeps HTTP/2 disabled by default. Users that explicitly enable
`http2=True` can see this client exception during a reload and should retry the
request according to their client policy. The server-side drain and reload
path does not treat this client behavior as proof that an accepted stream was
lost.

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
