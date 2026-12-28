# 26-12-28-663 — An iroh gateway holds the servers' iroh identity in front of several servers

- **Status**: Proposed (narrows
  [ADR 26-12-08-417](26-12-08-417-several-servers-share-one-postgresql-database-and-lease-what-only-one-may-do.md)'s
  follow-up "an HA deployment listens on iroh from one server at most" to a
  deployment without a gateway, and
  [ADR 26-11-24-664](26-11-24-664-the-iroh-endpoint-key-is-kept-sealed-in-the-database-and-the-iroh-endpoint-binds-once-it-is-read.md)'s
  "the server binds the iroh endpoint" to a server that is not behind one)
- **Date**: 2026-12-28
- **Issue**: [#2232](https://github.com/discobox-ai/discobox/issues/2232)

## Context

Several servers can share one PostgreSQL database (ADR 26-12-08-417). They
also share one iroh identity: the ed25519 key sealed in `server_state`
(`iroh_endpoint_key`, ADR 26-11-24-664). Two endpoints bound with one key claim
one node ID at the relays and in discovery, so today at most one server of a
deployment listens on iroh, and `go tool task dev:ha` puts it on server-1.

That server is a single point of iroh downtime:

- **Every restart drops iroh.** A rolling restart, or a crash, takes iroh
  down from SIGTERM until the restarted server binds again, drain included.
  Every iroh client's connection is cut, whatever the other servers are doing.
- **Boxes made elsewhere get no address.** A server stamps a box with
  `discobox://<peer-id>/<sandbox-id>` only when it listens on iroh itself
  (`WithServerPeerID`), so a box the other servers create has none.
- **Revocation is immediate on one server only.** ADR 26-12-10-585 §2's
  re-check runs at once only in the process that runs iroh.

The owner wants iroh to stay up while servers restart.

What makes a gateway cheap is that the server already re-checks iroh peers on
every request, not only when the connection is admitted:
`auth.IrohPeerAuthenticator` asks the admission gate again for each request,
and `auth.HoldIrohPeerRequests` ends what a revoked peer holds open. The
identity reaches a request through one place: `connContext` turns an
`*endpoint.IrohPeerConn`'s `Peer` into `auth.WithIrohPeer`. A stream that
arrives some other way and carries a peer identity the server can trust is all
the server needs. Everything after it (authentication, holds, revocation,
attribution in logs) is unchanged.

## Decision

### 1. The gateway is a long-lived process that holds the iroh endpoint and forwards streams

`discobox-server gateway` runs the deployment's iroh endpoint and nothing
else. It reads the server's configuration (database, encryption, `iroh:`), so
it opens the same database and keyring the servers do. It:

1. loads the iroh key with `irohd.LoadOrCreateEndpointKey`, as a server does;
2. takes the `iroh-gateway` lease (§4) and binds the endpoint with
   `endpoint.ConfigureIroh`, admitting peers through `irohd.Admission` on the
   database's enrollments and its own data directory's `authorized_ids` (§3);
3. for each stream it accepts, dials its backend (§2), writes the gateway
   preamble (§2), and copies bytes both ways until either side closes. It does
   not parse HTTP: an upgraded attach, tunnel or SSH stream passes through as
   it does on a server's own iroh listener.

The gateway does not restart when the servers do, which is the point of it.
It is small and rarely changes. Restarting it costs what restarting the iroh
server costs today, and it is the only thing that does.

### 2. A server takes gateway streams on a listener of its own, each opened by a signed preamble

A server accepts forwarded streams on a listen endpoint of a new kind,
`gateway+unix://<path>`. No other listener honors a preamble. Each connection
on it starts with one line before any HTTP:

```
DISCOBOX-GATEWAY/1 <peer-id> <layer> <unix-millis> <nonce> <signature>\n
```

- `peer-id` is the identity the gateway admitted, as an `IrohPeerConn`'s
  `Peer` gives it: the enrolled ID, whether the client dialed with it or
  presented a certificate for it (ADR 0104).
- `layer` is `enrolled` or `file`, saying which layer of §3 admitted it.
- `signature` is the iroh key's ed25519 signature over the rest of the line.
  The server verifies it with the public half of the key it already loads at
  every start (`configureIroh`). Holding that key is already the authority to
  be this deployment on iroh, so signing with it grants the gateway nothing it
  does not have.
- The server refuses a line older than 30 seconds, from the future by more
  than 5 seconds, or whose nonce it has already seen within that window. It
  closes the connection without an answer.

A connection the line admits is presented to the HTTP server as an
`*endpoint.IrohPeerConn` with that `Peer`, so `connContext` and everything
after it treat it as a stream the server's own iroh listener accepted.

Spreading streams across servers is the backend's job, not the gateway's.
The gateway forwards to one endpoint (`gateway.backend`). In `dev:ha` that
endpoint is a second front socket the HA manager serves, which hands each
connection to a ready server's `gateway+unix://` socket as the first front
does for the API. A production deployment puts its own load balancer there.
A dial that fails closes the iroh stream, and the client retries as it does
across any server restart.

### 3. Admission happens at the gateway, and the servers keep re-checking

- **At the gateway.** `irohd.Admission` runs unchanged: the gateway's own
  `authorized_ids` first, then the database's enrollments (ADR 0095 §3).
- **Per request, at the server.** For an `enrolled` stream the server's
  `IrohPeerAuthenticator` checks the enrollments again for every request, and
  its holds end what a revoked peer holds open. This is ADR 26-12-10-585,
  unchanged, now on every server instead of one.
- **A `file` stream.** The server cannot read the gateway's `authorized_ids`,
  so it accepts the gateway's word for the life of that connection. The
  gateway re-checks every peer it holds a connection for at the holds'
  interval (15 seconds), reading its file again, and closes the iroh
  connection of a peer it now refuses. Removing a line from the gateway's file
  therefore ends that peer's access within 15 seconds.

A server behind a gateway builds its `irohd.Admission` from its own data
directory as it does today, but no client reaches its file layer: only the
gateway's file decides. The break-glass file of ADR 0095 §3 is the gateway's.

### 4. One gateway holds the identity at a time, by lease

The gateway takes the `iroh-gateway` lease (`server/internal/cluster`) before
it binds, and closes its endpoint when it loses the lease or stops. A second
gateway started by mistake waits for the lease instead of claiming the node ID
beside the first. A standby gateway is therefore free: it waits, and takes
over when the first stops. Its clients reconnect, as they do after any
restart.

A server with an `iroh://` listen endpoint takes the same lease before it
binds. So a deployment that mixes a gateway with a server that also listens on
iroh still has one holder.

### 5. Every server behind a gateway is reachable by the deployment's address

A server with a `gateway+unix://` endpoint counts as reachable over iroh
wherever the server asks whether it is:

- it stamps every box with `discobox://<peer-id>/<sandbox-id>`
  (`WithServerPeerID`), whichever server creates it;
- `PeerRevoked` re-checks its holds;
- the OIDC and `authRequired` checks that require an iroh endpoint accept it;
- `GET /api/server/peer` serves the ID.

The listener state that `GET /api/server/peer` reports (relay, sockets) is
the gateway's, and a server cannot see it. Until §Deferred, a server behind a
gateway reports the ID with no listener state, as a server with no iroh
endpoint does today.

### 6. `dev:ha` runs a gateway

`discobox-dev-ha` starts `build/discobox-server gateway` once server-1 is
ready, so the key exists, and supervises it as it does a server. It never
restarts it on a rebuild: the build renames a new binary into place, and the
running gateway keeps the old one. Restarting `dev:ha` picks up a change to
the gateway's own code. Every server listens on its own `unix://` socket and
a `gateway+unix://` socket. None of them binds iroh. `DISCOBOX_DEV_IROH=0`
leaves the gateway out.

## Alternatives rejected

- **Hand iroh over between servers by lease, with no gateway.** The holder
  closes its endpoint as it drains, and the next server binds it. That shrinks
  the outage to an endpoint bind and a relay registration, but every iroh
  connection still ends with the process that held it, so every rebuild still
  cuts every client. §4 keeps this as a standby gateway, where it costs
  nothing.
- **An identity per server, with clients enrolled to the deployment.** This
  is the only design that also survives the gateway dying, with no lease wait.
  But it changes the `discobox://` address (ADR 0097), enrollment, and every
  client's dialing and retry, to fix what a process that does not restart
  already fixes for rebuilds. Revisit it under §Deferred.
- **A header on each request instead of a preamble on each stream.** Iroh
  streams carry raw HTTP/1.1 with keep-alive and upgrades. Adding a header
  means the gateway parses every request and follows every hijack, and a
  stream that upgrades carries no more requests to add one to. A stream has
  one peer, so one line at its start says everything.
- **Trust the gateway socket's file permissions instead of a signature.**
  With `authRequired`, a local IPC client must present a bearer, so a socket
  whose mere reachability names an iroh peer would make every local process of
  that user an enrolled peer. The signature keeps the gateway listener no
  wider than the key.
- **The gateway spreads streams across servers itself.** It would need the
  servers' addresses and readiness, which members do not publish today. One
  backend endpoint keeps the gateway ignorant of membership, and `dev:ha`'s
  manager and a load balancer already know readiness.
- **The `dev:ha` manager is the gateway.** That would leave production with
  nothing to run, and the manager is a development tool. The manager runs the
  gateway instead.

## Consequences

- A rolling restart, or a crash of any server, no longer touches iroh. Only
  restarting the gateway does.
- Every box gets its address whichever server creates it, and revoking a peer
  ends what it holds open at once on every server.
- The gateway terminates iroh's encryption. From the gateway to a server, the
  API (secrets included) crosses a unix socket on one host, so the gateway runs
  on a host with a server or with the backend that fronts them.
- A third program to deploy for HA: the gateway, and the backend it forwards
  to. A single server keeps listening on `iroh://` exactly as today.
- The server gains a listen kind, a preamble parser and a nonce window, and
  treats both `iroh://` and `gateway+unix://` as "reachable over iroh".
- `dev:ha`'s server-1-listens-on-iroh arrangement (`-iroh`) goes away.

## Deferred

- **A gateway on another host.** `gateway+tcp://` with TLS, keyed by the iroh
  key, when a deployment runs the gateway away from every server.
- **Listener state behind a gateway.** The gateway records its relay and
  sockets where servers can serve them (`GET /api/server/peer`, `admin server
  status`), when an operator of a gateway deployment needs to diagnose a relay
  from a server.
- **An identity per server.** Revisit when a gateway outage, waiting out a
  standby's lease, is no longer acceptable for some deployment.
