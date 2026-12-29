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
3. Set `SQL_DSN`, `LOG_SQL_DSN`, `REDIS_CONN_STRING`, upstream credentials, and
   all other private values through a private runtime env file. Both colors
   must use the same database and Redis. Set `SQL_MAX_OPEN_CONNS` and
   `SQL_MAX_IDLE_CONNS` explicitly so the two pools fit the database limit.
4. Set `NODE_TYPE=master` only on the existing color. The candidate always
   receives `NODE_TYPE=slave` from the script. The slave serves normal HTTP
   billing traffic and therefore still needs the shared database and Redis.
5. Change only the two New API Nginx locations so their `proxy_pass` points to
   a named upstream. Put `include /private/path/newapi-upstream.conf;` inside
   that upstream. Preserve the existing request, WebSocket, buffering, and
   timeout directives. Do not change other sites in the shared Nginx file.
6. Run `nginx -t` once after this private bootstrap. The script repeats this
   check before every reload.

The existing Nginx workers may retain HTTP/2, keepalive, or streaming
connections to the old port after reload. `switch` observes the old loopback
port and waits for the connection count to remain zero before sending TERM to
the old container. A drain timeout leaves the old container running and keeps
rollback available.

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
```

The initial state command only records the currently serving container. It does
not reload Nginx. Before the first use, verify `BG_INITIAL_PORT` matches the
server line in the private include and that the recorded container is the New
API container.

`deploy` runs the binary's read-only schema compatibility preflight before it
starts the candidate. The preflight refuses missing tables, missing columns,
incompatible column families, and incompatible nullability. A failed
preflight stops the blue-green path and requires the normal maintenance
migration procedure with a backup and a rollback plan.

`deploy` starts the candidate and runs the direct health check. It leaves
traffic on the old color. Run any private smoke command through
`BG_SMOKE_COMMAND`, then invoke `switch`.

`switch` writes a pending state before the Nginx change, runs `nginx -t`,
reloads Nginx, waits for old-port connections to drain, and sends TERM to the
old process. It never sends KILL. If the reload, drain, or stop fails, inspect
`status` and the detached log. A failed drain leaves the new color active and
the old color available for rollback.

`rollback` starts the previous color if it is stopped, checks it, and performs
the same Nginx switch and drain sequence. It does not run a migration.

Mutating commands detach automatically so an SSH disconnect does not cancel
them. Use `BG_FOREGROUND=1` when an attached log is preferred. The lock covers
the detached operation, so a second deploy, switch, or rollback exits without
changing state.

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
