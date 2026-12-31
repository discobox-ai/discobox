# Server control plane

The server turns API requests into durable intent and reconciles that intent
against provider runtimes. The root module owns shared contracts. This module
owns policy, persistence, scheduling and runtime adapters.

## API Boundary

Start with [server.yaml](../api/openapi/server.yaml). The
[router](internal/server/router.go) combines generated endpoints with manually
wired routes for streams and proxies. Both pass through [authentication and
authorization](internal/auth/DESIGN.md). Keep wire adaptation in
`internal/handlers`, DTOs and service interfaces in `internal/services`, and
business decisions in [resource packages](internal/resources/DESIGN.md).

A proxy must preserve the destination protocol's error contract. An agent API
client expects structured errors, while Git and forwarded ports may need plain
text. Distinguish inability to reach a pool from an error returned by the
application before deciding whether to retry.

### Pool Host Console

The [console](internal/server/pool_console.go) terminates a WebSocket and talks
to the provider directly, so an operator can diagnose a host whose pool agent
failed to start. The server pumps frames for a command and relays the terminal
helper's frames unchanged for an interactive session. Project roles alone do
not grant this access. See [PersonRoutes](internal/auth/person.go).

### Pool Host Logs

[Host logs](internal/server/pool_logs.go) use the same direct provider path.
The source header identifies the backend. Keep the body pure log data, flush
live writes and close the provider stream on cancellation even during idle reads.

## Intent and reconcile flow

1. A resource service writes desired state, generation and the dirty mark in
   one [store transaction](internal/store/DESIGN.md).
2. The [engine](internal/reconcile/DESIGN.md) claims a key. Its reconciler
   reads current state and calls the provider through `internal/sandbox`.
3. Generation guards prevent late results from overwriting newer intent.
   A newer mark survives completion of the older run.

[Sandbox power operations](internal/resources/sandboxes/DESIGN.md#power-is-not-orchestrated)
have their own semantics. Preserve the distinction between a one-time action,
an observation and a lasting change to desired state.

## Listen Endpoints

Local IPC gives the CLI a path to the server. Additional listeners are
configured explicitly. `authRequired` applies across transports. In single-user
mode, exposing a listener can expose the default user's authority.

### The Server's Own Peer ID

The sealed iroh key in `server_state` gives the server a durable identity,
even when it has no iroh listener. `GET /api/server/peer` distinguishes that
identity from listener status. Admission checks the proven identity, which can
be the issuer behind an ephemeral endpoint. Keep admission and per-request
authorization separate.

### The Port Survives a Restart

`irohd` records bound UDP sockets in the data directory and requests them on
restart. Reuse helps clients with cached addresses. The bound address can
change independently of the peer ID.

## Startup and Readiness

[Run](internal/server/server.go) binds local and HTTP listeners early. The
startup handler reports progress through `/healthz` and serves temporary errors
until the router is ready. Iroh waits for database migration and key access.
[Service startup](internal/service/DESIGN.md) coordinates defaults, providers,
reconcilers and the pool upgrade watch.

### Single Server Per Data Directory

Hold `server.lock` from before opening the database until after listener
cleanup. A second bind can unlink an existing Unix socket, so successful
binding cannot prove exclusivity.

### Several Servers on One Database

PostgreSQL servers use separate data directories, [cluster leases](internal/cluster/DESIGN.md)
and shared reconciliation. SQLite runs alone. Local resources such as VM
drivers, an iroh listener or a resumable [Rex session](internal/rexproject/DESIGN.md)
do not become transferable by sharing the database.

## Runtime Observability

[Telemetry](internal/server/telemetry.go) configures process-wide OpenTelemetry.
Logs can leave the machine. SQL diagnostics have their own logging path.
Optional profiling starts early on a separately authenticated loopback listener.

### Server metrics

[Gauge callbacks](internal/server/telemetry_gauges.go) sample fleet state.
The engine counts failures and sandbox provisioning records an outcome once.
Keep measurements independent of HTTP request lifetimes.

## Offline uninstall teardown

[Teardown](internal/server/teardown.go) plans against local SQLite. Applying
a confirmed inventory takes the server lock and rejects changes before Docker
cleanup. File removal belongs to the CLI.

## Offline database migration

[Migration](internal/server/migrate_database.go) also requires exclusive use.
It [copies SQLite to PostgreSQL](internal/database/DESIGN.md#moving-to-postgresql)
and checks sealed values before commit. The original database remains available
for rollback.

## Server container

The [image](Dockerfile) runs the server unprivileged with [configuration](container/server.yaml)
for remote providers. It has no local hypervisor or Docker socket. The health
probe accepts pool upgrades because restarting during that phase would
interrupt convergence.
