# 26-12-23-131 — The iroh admission gate is built with its store

- **Status**: Accepted (supersedes
  [0095](0095-an-enrolled-iroh-id-is-a-managed-resource.md) §4's "learns the
  store later" and its wait for the store, as narrowed by
  [26-11-24-664](26-11-24-664-the-iroh-endpoint-key-is-kept-sealed-in-the-database-and-the-iroh-endpoint-binds-once-it-is-read.md)
  §3's step 5; what §4 says of the endpoint contract and the listener's
  context stands; narrows
  [26-12-10-585](26-12-10-585-revoking-a-peer-ends-the-requests-it-holds-open.md)
  §3, whose "a store not yet installed" case no longer exists: the rest of
  §3, that a re-check that cannot answer ends nothing, stands)
- **Date**: 2026-12-23
- Accepted by the owner by merging #2840, 2027-01-01
- **Issue**: [#2351](https://github.com/discobox-ai/discobox/issues/2351)

## Context

ADR 0095 §4 built `irohd.Admission` before the database existed, because the
iroh listener bound before the server opened it, and handed the gate its store
(`SetStore`) once `NewApp` returned. Until then a peer that was not in
`authorized_ids` parked in `awaitStore`, for up to 60 seconds, rather than
being told it was not enrolled. The wait had one reason: there was no store to
ask.

26-11-24-664 §3 moved the iroh bind after the database opens, migrates and the
keyring connects, so the server can read its sealed key first. It kept the
wait, because the store the gate was handed was still the app's, which
`NewApp` builds.

26-12-10-585 (#2345) then changed which store the gate reads: the one the
server's identity is read through, `store.New(db.Write, db.CurrentRead())`, so
a revocation's re-check cannot read a lagging replica. That store is built
before `configureIroh`, on a migrated database. The wait's reason is gone,
and nothing else was found that needs it:

- The `peers` table is complete once `db.Migrate` returns. Only the peers API
  writes it, and the API serves nothing before `NewApp` returns.
- Admitting a peer early opens nothing. Until `NewApp` returns, every request
  on every listener gets the startup handler's 503 naming the phase, and a
  peer in `authorized_ids` is already admitted into that window.
- `PeerExists` is a one-row read. It needs nothing `NewApp` seeds or starts.
- With several servers on one database, this server holds the startup lock
  from before its migration until after `NewApp`, so no other server migrates
  the schema under the read.

## Decision

`configureIroh` builds the gate with its store:
`irohd.NewAdmission(dataDir, store)`, the current-read store the identity is
read through. An enrolled peer is admitted as soon as the iroh endpoint binds.

`SetStore`, `awaitStore` and its 60-second deadline go, and so does the "not
finished starting" answer of a re-check made before the store arrived: there
is no such moment. A connection and a re-check now read the store the same
way. A store that cannot answer, for any reason, still fails closed ("cannot
read its enrollments"), and a re-check that cannot answer still ends nothing
(26-12-10-585).

`endpoint.IrohConfig.Authorize` keeps its `(ctx, id) error` shape. The error
is still the close reason the peer reads, and the context is still the
listener's, which bounds the store read when the endpoint closes. The client's
hints for "not finished starting" and "shutting down" stay, for servers from
before this change.

## Alternatives rejected

- **Keep the wait, for a store that might not be ready.** Rejected: on a
  migrated database the store is ready when it is built. The wait would
  remain a cost with no reason: every non-file peer parked for the window,
  holding a goroutine before authorization, at an endpoint whose ID is not
  secret (ADR 0095 §4).
- **Bind the iroh endpoint after `NewApp`.** This also removes the wait, and
  26-11-24-664 rejected it: iroh clients would get no answer through service
  start and the harness check. That holds: the bind order does not change
  here, only when the gate has its store.
- **Keep `SetStore`, called with the current-read store right after
  `configureIroh`.** Rejected: the gate would keep a settable field, a lock,
  a state in which it has no store and the code for that state, all for a
  value known when it is built.

## Consequences

- A peer enrolled through the API, connecting while the server starts, is
  admitted at once and gets the startup handler's 503 with the phase, the
  same answer a peer in `authorized_ids` gets, instead of waiting up to 60
  seconds for an answer.
- The gate has one state. Its tests construct it with a store; the tests of
  the wait go with it.
