# 26-12-01-339 — A pool probes its edge with its sandboxes' credential, and a refusal is renewed and shown

- **Status**: Accepted with #1992
- **Date**: 2026-12-01
- **Issue**: [#1880](https://github.com/discobox-ai/discobox/issues/1880)
- **Relates to**:
  - [26-11-16-619](26-11-16-619-a-pool-on-a-driver-with-no-networks-fences-each-sandbox-at-the-providers-edge-and-starts-systemd-in-the-guest.md)
    §2: the one credential a pool's sandboxes share, which the server mints
    and places. This ADR adds a way for it to be replaced early. Its rule
    that the guest never holds a credential is unchanged.
  - [26-11-19-797](26-11-19-797-a-box-reprovisions-its-failed-features-on-its-own-a-few-times-and-shows-what-still-failed.md)
    §§1–2: the automatic reprovision a refused fetch now leads to.
  - [26-12-01-798](26-12-01-798-a-pool-whose-host-is-broken-is-repaired.md)
    §4: the `host` condition, the pattern the `sandboxEdge` condition follows.
  - [26-10-23-719](26-10-23-719-a-sandbox-may-reach-its-pool-through-a-websocket-tunnel-with-its-mtls-inside.md):
    the tunnel through the edge.

## Context

On an edge-fenced pool (archil), every box reaches its pool through the
provider's edge. It sends the pool listener's credential, which the server
mints, places beside the bootstrap, and renews at half its life
(`ensureSandboxEdge`, `server/providers/discovm/pooledge.go`). The pool agent
hands it to each box in its runtime-config document (`poolEdge`,
`pool-agent/pooledge.go`).

When the edge stops taking that credential before it expires (a revoke at the
provider, #1879), nothing notices, as of `cb96c124d`:

- **The box sees a reset.** The bridge's tunnel gets `401` at its opening
  request, and the forwarder logs it and closes the client's connection
  (`proxy/bridge/forwarder.go`, `forward`). The bundle fetch through it sees
  `unexpected EOF`. `bundlestore.Retryable` calls that transient, so
  `applyBundles` (`sandbox-agent/cmd/discobox-sandbox-agent/bundles.go`)
  retries every 30 s, without limit. The box stays `starting` with
  `provision.state: pending` and no error anywhere.
- **The pool never learns of it.** `poolEdge.currentCredential` hands out the
  placed file while its expiry is ahead. The agent has no signal that the
  edge refused it, and no way to ask for another. The server replaces it only
  at half its life, up to 12 hours later.

An open fix for #1879 (#1888) re-places the sandboxes' credential when the
server finds the edge refusing its **own**. A revoke of the sandboxes'
credential alone still goes unseen. Its PR records that the owner chose this
over the server checking the sandboxes' credential on every reconcile.

## Decision

### 1. The bridge answers a request it cannot carry, and marks the edge's refusal

When the forwarder cannot reach the pool and the client's connection starts
with an HTTP proxy request (a `CONNECT`, or an absolute-form request), it
answers `502 Bad Gateway` instead of closing. The body is one line: the
bridge could not reach the pool, and why. A client that speaks anything else
(SOCKS, TLS) is closed as today.

When the tunnel sent the edge file's credential and its opening request was
answered `401` (the edge refused the credential), the answer also carries
`X-Discobox-Pool-Edge-Refused: 401`. `wstunnel` reports a refused opening as
a typed error carrying the status, and the bridge checks for that error. The
tunnel listener behind the edge never answers 401 itself, so a 401 there is
the edge's. A tunnel with no edge file sends no credential. A 401 in front of
it comes from an edge a person runs, with an authentication of its own, and
nothing the pool's server places would mend it, so it is answered unmarked.

### 2. A box's bundle fetch takes the mark as final, and provisioning fails with it

The fetcher (`bundlestore.HTTPFetcher`) reads the mark in the proxy's
`CONNECT` answer. It fails the fetch with an error that names the edge's
refusal, and that error is not retryable, so `applyBundles` returns it at
once. `provisionBox` then fails the tracker (`Tracker.Fail`), so
`provision.json` carries the error and `ready: false` within seconds of the
first fetch. The server, `discobox ls` and the console show it as they show
any failed readiness (797 §4).

The fetch does not wait for a new credential. 797's automatic reprovision
already runs the whole boot path again, bundles first, after 15 s, 1 min
and 4 min. Once §3 has renewed the credential and the box's next document
carries it, one of those attempts succeeds. When all three fail, the failure
stands until someone reprovisions, restarts or repairs the box, as for any
other failure.

### 3. The pool agent probes its own edge with the credential it hands its sandboxes

On a pool whose sandboxes are handed an edge credential, the agent sends a
probe once a minute: `GET <pool URL>/healthz` over HTTP/1.1, carrying the
credential `poolEdge` hands out. The pool URL is the same host its sandboxes'
tunnels reach. The edge checks the credential before anything reaches the
agent, so:

- **`401`**: the edge refused it. The agent logs a warning and records the
  refusal: the credential's expiry and when the refusal was first seen.
- **Any other answer** (the agent's `200`, its `503` while starting, or the
  edge's `502`): the edge took it.
- **No answer** (the request failed): nothing is learned. The last verdict
  stands while it is about the same credential.

The probe is bounded at 10 s and never runs twice at once. It runs on its own
schedule, apart from the status report, so a slow edge never delays a
heartbeat.

### 4. The agent reports the verdict, and the server renews a refused credential

Every status report carries the last verdict as a `sandboxEdge` condition:

```json
"sandboxEdge": {"status": "refused", "expires": "…", "since": "…", "reason": "…"}
"sandboxEdge": {"status": "accepted", "expires": "…"}
```

It is absent on a pool with no such credential, and until the first verdict.

The server acts on it in two places:

- **The status intake** (`UpdatePoolStatus`) marks the pool dirty when a
  report carries a refusal the previous one did not carry for that credential
  (by its expiry). The reconcile that follows doesn't wait for the drift scan.
- **`ensureSandboxEdge`** treats the recorded credential as due when the
  pool's fresh report says the edge refused the credential with that expiry,
  and the recorded one has been kept long enough: a minute, doubled for each
  refusal in a row that placed it, up to half its life. The record counts
  those refusals; a placing for any other reason starts the count again. A
  refused credential is then minted and placed again, as at half its life. The agent reads the
  new file on the next document it decides, and running boxes take it with
  their next revision, with no restart.

Matching the refusal by expiry makes the signal level-triggered and safe to
repeat. A report about a credential the server has since replaced says
nothing about the new one, and the next probe judges that one. A new
credential that is refused too is renewed again after the doubled wait, and
the warning keeps saying so. Each placing mints a token the driver neither
keeps nor revokes until it expires, so an edge that refuses every new one,
or a probe that misreads its edge, falls back to the half-life's rate of
minting instead of one a minute.

Neither the agent nor the server ever puts the token in a report, a log or an
error. The report names the credential only by its expiry, which the server's
record already holds.

## Consequences

- A revoke of the sandboxes' credential alone heals in about two minutes: up
  to a minute for the probe, then one reconcile. Before, it waited for the
  half-life renewal, up to 12 hours.
- A box that starts meanwhile shows `ready: false` with the edge's refusal
  within seconds, and recovers on an automatic reprovision once the
  credential is renewed.
- Each edge-fenced pool sends one request a minute to its own edge. It
  reaches the pool's own machine, which is running, so it starts nothing.
- Any client in a box that goes through the bridge now gets a `502` with a
  reason, instead of a reset, when the pool cannot be reached. A client that
  already retries on 5xx is unaffected.
- A probe whose 401 is not the edge's refusing the credential would renew
  needlessly. The backoff bounds what that costs.
- This composes with #1888's rule (re-place when the server mints its own
  afresh): either one makes the credential due.

## Alternatives rejected

- **A plain `502` from the bridge, with no mark.** `bundlestore` retries
  every 5xx, so the fetch would still retry silently. Only a mark tells the
  edge's refusal apart from a pool that is briefly down.
- **Keep retrying the fetch, and add a "waiting" field to
  `provision.json`.** That is a new field for the server, the CLI and the
  console to read and show. Failing the run already shows the error through
  797's surfaces, and 797's automatic reprovision already retries it.
- **Boxes report their refusals.** A box can't reach the pool through the
  edge that refused it. The only way back is the pool's poll of each box's
  agent (ADR 0030), so the pool would learn of a refusal only after a box hit
  one and the poll came round. A pool with no boxes, or none that had dialed
  yet, would learn nothing. The probe needs no box, and judges exactly the
  credential the boxes are handed.
- **A new agent-to-server call asking for a new credential.** It would need a
  new route and scope, and a call lost while the server is down would have to
  be retried. The status report already carries conditions the server acts
  on (798 §4), every 30 s. A condition is level-triggered, so a lost report
  is followed by another.
- **The server probes the sandboxes' credential on every reconcile.** This is
  the alternative #1888 records the owner declining. It puts a request
  through the edge in every pass of every pool, from a server that may be far
  from it. The agent's probe is the pool's own, once a minute, and the server
  does nothing until a refusal is reported.
- **Name the refused credential by a digest of its token.** The server's
  record deliberately keeps no token or digest. The expiry is already held on
  both sides, and two credentials minted a reconcile apart do not share one.

## Open

- **That the pool machine reaches its own URL through the edge** is assumed.
  Boxes on the same provider reach that URL the same way, so it should hold.
  If the edge does not route the pool machine back to itself, every probe
  fails without an answer, no verdict is reported, and the pool falls back to
  the half-life renewal. That is today's behaviour, not a new failure.
