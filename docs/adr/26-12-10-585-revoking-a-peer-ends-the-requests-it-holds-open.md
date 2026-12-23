# 26-12-10-585 — Revoking a peer ends the requests it holds open

- **Status**: Accepted with #2345 (supersedes
  [0095](0095-an-enrolled-iroh-id-is-a-managed-resource.md) §6, "Revocation
  takes effect on the next connection, not the current one", for the iroh
  layer; its deferral for the SSH key layer is carried here, §5; §2's re-check
  at once narrowed by
  [26-12-08-417](26-12-08-417-several-servers-share-one-postgresql-database-and-lease-what-only-one-may-do.md)
  to a revoke taken by the server that runs iroh: one taken by another
  server sharing its database is re-checked at the 15-second pass; §3's "a
  store not yet installed" narrowed by
  [26-12-23-131](26-12-23-131-the-iroh-admission-gate-is-built-with-its-store.md)
  — the gate is built with its store, so there is no such moment)
- **§5 superseded by**: [26-12-10-628](26-12-10-628-removing-an-ssh-key-ends-the-connections-it-admitted.md) — removing an SSH key ends the connections it admitted
- **Date**: 2026-12-10
- **Issue**: [#2337](https://github.com/discobox-ai/discobox/issues/2337)

## Context

ADR 0095 §6 made revoking an enrolled iroh peer refuse its next dial and
nothing more. Since then `auth.IrohPeerAuthenticator` checks the enrollment
again on every request, so a revoked peer's next request is refused too. What
it already holds open keeps running: an event stream, an attach, a tunnel, an
SSH session carried over `/ssh/connect`. §6 deferred ending those, naming two
costs (a registry of open iroh connections keyed by endpoint ID, and a close
path into `endpoint`) and a condition: revisit when either layer gains
session termination, and give both layers the same semantics then.

That mattered little while every enrollment was the operator's own client.
Handing an enrollment to another person, as a viewer or member of a project,
is in review (#2321); once it can be, revoking that person has to end what
they have open, within a bounded time.

The server runs as one active process per database (`server/DESIGN.md`), so
everything a peer holds open on it is in that process's memory.

## Decision

### 1. The unit that ends is a request, not a connection

Every request authenticated as an enrolled peer (`Principal.IrohPeer` set,
and equal to the peer its stream proved) is registered with the admission
gate, `irohd.Admission`, for as long as it runs (`Admission.Hold`, installed
by `auth.HoldIrohPeerRequests` right after authentication). It is served with
a context the gate cancels once the peer is no longer authorized. A request
another authenticator claimed on the same stream is not the peer's access and
is not held.

Ending a request's context ends an event stream, and an attach or tunnel the
server proxies: `httputil.ReverseProxy` closes both sides of an upgrade when
its request ends. A handler that hijacks its connection or detaches from the
request's context closes the connection when the request's context ends; the
SSH connect route does so with `context.AfterFunc`. The iroh connection
itself, with nothing open on it, stays up: its next request is refused by
the authenticator.

### 2. Re-checked at once on an API revoke, and every 15 seconds

The gate re-checks every peer that holds a request open, against both layers
as admission does, when asked (`Admission.Recheck`) and every 15 seconds.
Deleting a peer through the API asks at once (the peers service's
`PeerRevoked` hook). The interval catches what never passes through the API,
a line removed from `authorized_ids`, and a request that registered just
after the re-check its revocation asked for. The re-check runs only while some
peer holds a request open.

### 3. A re-check that cannot answer ends nothing

Only a refusal that is an answer, the peer in neither layer, ends what it
holds. An unreadable `authorized_ids`, a store that does not answer within
the re-check's timeout, or a store not yet installed ends nothing. The peer's
next request is still refused (admission fails closed), so this does not
widen what a revoked peer can start; it keeps a database blip from tearing
down every open stream on the server.

### 4. Every path that revokes a peer asks for a re-check

A path that revokes a peer asks the gate for a re-check (`Admission.Recheck`)
as it revokes; deleting a peer through the API is the one such path today. A
path that forgets to ask is still bounded by the interval, not unbounded.

### 5. SSH key revocation stays as 0095 §6 left it

Removing an SSH key (`authorized_keys`, a project's keys) still refuses its
next SSH handshake and leaves an established session running. 0095 §6 asked
for both layers to get the same semantics; this ADR does not give them that.
An SSH session over iroh now ends when its iroh peer is revoked, which is
this ADR's iroh semantics applied to the request carrying it, not the SSH
layer's own. Revisit when ending a session on key removal is asked for (#2344): it
needs the SSH server to keep its open connections by the grant that admitted
them.

## Alternatives rejected

- **A registry of open iroh connections, closed on revoke** (what 0095 §6
  named). It needs a close path into `endpoint`, and a connection is the
  wrong unit: requests on one stream can belong to different principals, and
  a test or a listener that is not iroh (an `httptest` server tagging its
  connections with `auth.WithIrohPeer`) has no iroh connection to close. The
  request is the unit the authenticator already decides on.
- **Polling only, no immediate re-check.** Bounded, but an operator who
  revokes someone would watch them stay connected for up to the interval
  every time.
- **Event only, no polling.** A line removed from `authorized_ids` raises no
  event, and a request that registers just after a re-check would never be
  ended.
- **Ending everything on a re-check that cannot answer** (fail closed, as
  admission does). Admission refusing a new request costs one retry; ending
  every open stream on a transient database error costs every user's
  session, for a peer the error says nothing about.

## Consequences

- A revoked peer's open event streams, attaches, tunnels and SSH sessions end
  at once when revoked through the API, and within 15 seconds when removed
  from `authorized_ids`.
- Every new hand-wired route that hijacks its connection, or detaches from its
  request's context, must close the connection when the request's context
  ends, or a revoked peer keeps it (`server/REVIEW.md`).
- Several servers sharing one database would each end only what their own
  process holds, on their own interval; one active process per database is
  the deployment this assumes.
