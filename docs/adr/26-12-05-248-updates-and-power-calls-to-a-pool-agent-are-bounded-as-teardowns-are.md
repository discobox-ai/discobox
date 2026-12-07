# 26-12-05-248 — Updates and power calls to a pool agent are bounded, as teardowns are

- **Status**: Accepted with #2124
- **Date**: 2026-12-05
- **Issue**: [#2085](https://github.com/discobox-ai/discobox/issues/2085)
- **Relates to**: [26-11-24-783](26-11-24-783-a-teardown-the-pool-does-not-answer-in-time-is-not-answered-and-frees-its-reconcile.md),
  whose deadline this extends from archive and remove to the provider's
  other writes. It takes up that ADR's first Deferred item (bounding the
  power instructions), whose revisit condition this report meets. Nothing
  in it is changed.

## Context

On one server, credential grants approved for running boxes never reached
them, on every pool. The `sandboxSentinels` marks of 42 boxes and the
`sandboxProxyPolicy` marks of 29 sat in `reconcile_dirty` unclaimed, some for
more than a day. A goroutine dump showed 11 reconciles blocked in
`net/http.(*persistConn).roundTrip` for up to 1090 minutes, every one of them
a `PoolUpdateSandbox` to one archil pool whose edge accepted connections and
sometimes never answered: four `sandboxSentinels` (its cap is 4), four
`sandboxProxyPolicy` (cap 4) and three `sandboxPower`.

A second dump from the same kind of server (2026-12-04, at `d67c8972a`)
showed the same ten reconciles stuck for 3h47m from about 3 seconds after
start, each in `roundTrip` under `discovm.edgeCredential.RoundTrip` and
`poolAgentClient.Update` or `PowerDown`. A restart brought the same hang
back within a minute: the stuck rows are claimed first and hang again. A
`sandboxProxyPolicy` row of a box on a local Docker pool sat pending with 0
attempts behind them, as a Daytona box's had for 3.5 hours before the
restart. The edge itself answered an unauthenticated request in 0.13s over
healthy connections, so the requests were taken and the stall is between
the edge and the agent, or in the agent: most likely a holder of the
sandbox's power lock (#1944) with the updates and power-downs queued behind
it. The boxes involved were failed or long `starting`.

From the code at `d67c8972a`:

- **`poolruntime.Provider.Update` has no deadline.** It sends the agent's
  `PATCH …/sandboxes/{id}` under the caller's context alone
  (`server/providers/poolruntime/provider.go`, `Update` →
  `agent_client.go`, `poolAgentClient.Update`). Its callers are the sentinel
  delivery (`resources/sandboxes/secrets.go`), the proxy-policy reconciler
  (`proxy_policy.go`) and the harness-change reservation
  (`harness_change.go`), all under the engine's context, which ends only when
  the server stops.
- **Neither do the power calls.** `Start`, `Stop`, `Restart`, `Suspend` and
  `EnsureRunning` go through `Provider.instruct`, and `PowerDown` calls the
  agent directly, all under the caller's context. The power reconciler
  (`power_reconcile.go`) sends `PowerDown` and the wake's `Start` from the
  engine.
- **Nothing below bounds them either.** The archil edge's client
  (`server/providers/discovm/pooledge.go`, `edgeHTTPClient`) has no
  `Timeout` and its transport no `ResponseHeaderTimeout`. The reconcile engine
  puts no deadline on a reconcile (ADR 26-11-24-783 rejected one, and that
  reasoning holds).
- **`Archive` and `Remove` are already bounded** (ADR 26-11-24-783 §§1–2):
  `poolAgentTeardownDeadline`, 5 minutes, armed with a sentinel cause, its
  expiry reported as `sandbox.ErrPoolNotReachable`. That ADR deferred the
  power instructions because "the agent stops a start's work when its request
  ends, so a deadline shorter than a slow healthy start would make that start
  never succeed".

What the agent does with these requests now (`pool-agent/server/sandbox_handlers.go`,
`pool-agent/sandboxruntime`):

- Every one takes the sandbox's power lock first, and that wait is abandoned
  when the request ends (`lockPower` selects on the request's context; ADR
  26-11-24-783 §3 made the lock abandonable, and every holder uses it). An
  update writes the proxy's files under the lock
  (`updateSandboxProxyPolicy`).
- A start answers once the boot is done. How much of it runs under the
  request depends on the runtime:
  - On a Docker pool, little: `finishBoot` waits for the sandbox's agent in a
    detached goroutine, and the handler returns at whichever comes first, the
    boot ending or the request ending. A start whose request ends mid-boot
    leaves the boot going, and a start sent again finds the container
    running. Only placing the agent and `ContainerStart` run under the
    request, which take seconds.
  - On a machine pool (`MachineSandboxRuntime`; archil, the reporter's, is
    one), the deferral's premise holds: giving the machine a new root
    (`upgradeMachine`), the engine's start, with up to 10 minutes of its own
    for the boot (`machineStartTimeout`), and placing the agent all run under
    the request, after a stop of up to 2 minutes for a restart or a new root.
    When the placement moved (a new agent that cannot wire the running
    machine in place), the same request stops the machine and boots it a
    second time, with another 10 minutes. A request that ends mid-start stops
    the machine. A server bound shorter
    than that work would cut a slow healthy start on every retry.
- A stop, a suspend and a power-down are a container stop or freeze under the
  lock. The server's own stop timeout (`defaultSandboxStopTimeout`) is far
  inside 5 minutes.

Every caller already handles `sandbox.ErrPoolNotReachable` as "not now": the
three `Update` callers fail the reconcile and the engine retries with backoff;
the wake keeps its wake (`startNotTaken`); an explicit power instruction
answers "try again shortly" (409); an action's ensure-running is a 409 the
attach wait waits out. `instruct` already returns it for an agent that went
away mid-call.

## Decision

### 1. A deadline on each update, power call and teardown the provider sends a pool agent

`poolruntime.Provider` runs each call it makes to a pool agent that writes a
sandbox under a deadline of its own: `Archive` and `Remove` as now, and
`Update`, `Start`, `Stop`, `Restart`, `Suspend`, `EnsureRunning` and
`PowerDown`. Two bounds, both constants in `server/providers/poolruntime`,
not configuration, armed the same way, with `context.WithTimeoutCause` and
one sentinel cause:

- **5 minutes** for a call that cannot start the sandbox: archive, remove,
  update, stop, suspend, power-down. It is the teardown's
  (`poolAgentTeardownDeadline` becomes `poolAgentCallDeadline`). A healthy
  one is answered in seconds, or in a container's or machine's stop.
- **30 minutes** for a call that can start it: start, restart,
  ensure-running (`poolAgentStartDeadline`). It is longer than everything a
  healthy machine start does under the request (Context): a stop, a new
  root, a boot the agent itself allows 10 minutes, and a second stop and
  boot when the placement moved. A bound under the agent's own would turn
  its slow-but-healthy start into a start that never succeeds. The remake
  of a machine whose first boot from a snapshot never answered is a
  recovery from a failed boot, not a healthy start, and is not sized for:
  cut there, the machine counts as started, and the next start boots it
  again.

A call that cannot start the sandbox and waits on its power lock behind a
slow start is cut at 5 minutes and sent again; it lost nothing it had done.

As for teardowns, the bound is on the agent call only: resolving the
provider, reaching the agent (`agentClientFromState`) and what the caller
does with the answer are not under it.

Two writes are not under it:

- **The create** (`createOnPool`). It keeps its own budgets for waiting on
  capacity and on an agent coming back, and ADR 26-11-24-783 deferred
  bounding its dispatched call separately.
- **The tree import** (`Provider.ImportTree`). It streams a tree of any size
  to the agent under the importing request's own context, not a reconcile's,
  so it holds no slot, and a fixed bound would cut a large restore. Its
  caller already ends it.

### 2. Its expiry is the pool not answering, whichever call it ends

As for a teardown (ADR 26-11-24-783 §2): when the call fails and its context's
cause is the sentinel, and the caller's own context has not ended, the
provider returns `sandbox.ErrPoolNotReachable`, wrapping an error that names
the pool, the call and the bound: `pool <id> did not answer the update of
sandbox <id> within 5m0s` (`stop`, `suspend`, `power-down` likewise, and
`start` and `restart` within `30m0s`). Each caller then does what it does today for a pool
that is not reachable, listed under Context. Nothing is resent inside the
provider (`instruct` keeps its reasons).

`poolAgentUnanswered` is unchanged: only this deadline's own expiry, told by
its cause, is read as the pool not answering.

### 3. The agent stops waiting where the server does

A deadline on the server alone frees the server's slot, but where the
server's going away does not reach the agent, the cut call stays queued on
the sandbox's power lock. Those calls pile up on the agent, one per retry,
and each runs when the lock frees, unasked and possibly after its own
retry. An update replaces egress, gateways and sentinels whole, last writer
wins (`UpdateSandbox`, `proxyagent.UpsertSandboxSentinels`), so a stale one
landing after its retry puts back what the retry took away (a secret
unbound, egress narrowed), and nothing sends the newer state again. Before
this ADR the hung call kept its delivery claimed, and deliveries could not
reorder.

So every call the provider bounds tells the agent how long the server will
wait, and the agent serves it for no longer:

- The provider marks the call's context when it arms the deadline, and its
  HTTP client sends the time left on that deadline, in whole milliseconds,
  in an `X-Discobox-Call-Budget-Ms` header with each request
  (`pkg/callbudget`). A call it does not bound (the create, the tree import,
  every read) carries none, so the agent never cuts a create's work at one
  of the server's waits.
- The agent's control-plane routes run a request that carries the header
  under that budget, less a margin of a tenth of it up to 5 seconds, ended
  with a cause of its own. Every power-lock wait already ends with its
  request's context (ADR 26-11-24-783 §3), so a call queued on the lock
  gives up there before the server's deadline, and before the retry the
  server sends after it. A retry then finds the old call either gone or
  holding the lock, in which case it queues behind it and lands after it.
- A call the agent stops at its budget is answered 503 with an error type
  of its own (`call-budget-spent`), whatever its handler returned as the
  context ended, and the provider reads that as its own deadline expiring
  (§2): the same `sandbox.ErrPoolNotReachable` and the same "did not answer
  … within" message. When the earliest deadline on the call, the one sent,
  is the caller's own (an action's attach wait gives each attempt one), the
  agent's answer is that deadline a margin early: the provider waits out the
  margin for the caller's end and reports it as itself, as before. The agent
  gives up a margin before the server would,
  so on every transport that carries its answer back this is the error a
  cut call ends with. A plain 500 there would read as the agent's answer: an
  archive settled as failed, a wake spent, a start answered 500.
- The budget is relative, measured from when the agent reads the request,
  so the hosts' clocks never meet. A request an edge holds before handing it
  to the agent starts its budget late; the margin covers a few seconds of
  that, not more (Consequences).
- An agent from before the header ignores it and keeps the server-side
  bound alone, until its pool moves onto the current agent.

### 4. The edge's transport is not given a response timeout

`edgeHTTPClient` keeps its transport as it is. The provider's bound covers
every pool kind, archil's edge included.

## Alternatives rejected

- **A `context.WithTimeout` in each reconciler** (the issue's first
  suggestion). It bounds only the callers someone remembered: the harness-change
  reservation, the explicit power instructions and the action's ensure-running
  would each need their own, and each new caller of `Update` would start
  unbounded. Its expiry would read `context deadline exceeded`, not which pool
  did not answer which call, and a caller could not tell it from its own
  context ending. The bound belongs where the call to the other party is made,
  as ADR 26-11-24-783 put the teardown's.
- **A `ResponseHeaderTimeout` on the edge's transport** (the issue's second
  suggestion, as the fix or beside it). It covers only archil's edge; Docker,
  libkrun and the other pools' transports would stay unbounded. The transport
  is shared with the pool's control channel, whose `Upgrade` answer and
  long-lived stream would need excluding. One transport-wide number cannot
  follow the call: a teardown legitimately waits minutes for its answer, and
  a timeout long enough for it adds nothing to §1. With §1 in place it guards
  nothing further, so it is not added as defence in depth either.
- **A per-type deadline on the engine at `Register`** (also suggested). It
  bounds the whole reconcile, not the call: a sentinel reconcile also reads
  the store and writes rows, and its expiry would be `context deadline
  exceeded` again. The rest of ADR 26-11-24-783's reason for rejecting an
  engine-wide cap (b) applies too.
- **A shorter deadline for `Update`** (say 30 seconds), as it has no boot of
  its own to wait for. It would free a sentinel slot sooner behind a hung
  pool. But an update waits on the power lock, which a healthy start holds
  through its boot, so a VM boot or a pool waiting for its Docker daemon would
  make updates fail routinely and retry, with the credential delivered no
  sooner. Deferred, with the
  per-pool cap, below.
- **A fence on the agent** for the deliveries: the server stamps each one
  with a per-sandbox generation it keeps in its database, and the agent
  refuses one older than what it holds, for egress, gateways, sentinels and
  the secret environment. It closes every reorder, an edge holding a request
  for minutes included. It is a schema change, a new field on every
  delivery, and state on the agent, and it leaves the queued calls piling up
  on the agent until the lock frees. §3 stops the pile-up and the reorder it
  causes for what the evidence shows (the stall past the edge), at the cost
  of one header. Deferred, with a condition.
- **The server-side bound alone, the reorder recorded as a Consequence.** It
  frees the slots, but the agent's goroutines still pile up behind the lock,
  and a revoked secret or narrowed egress could be undone on archil with
  nothing to notice or correct it.
- **No bound on transports not known to carry the cancel.** It would leave
  archil, the reported pool, as it is.
- **Leaving the power instructions unbounded**, as ADR 26-11-24-783 did. The
  report shows `sandboxPower` slots held for hours. The deferral's reason, a
  bound shorter than a slow healthy start, is met by sizing the start's bound
  above the agent's own budget for it (§1), not by leaving it unbounded.
- **One 5-minute bound for every call, starts included.** Simpler, but a
  machine pool boots under the request and stops the machine when it ends
  (Context), so a boot between 5 and 10 minutes, which the agent allows,
  would fail on every attempt.

## Consequences

- An update, a power instruction or a power-down the pool never answers
  holds its reconcile slot for at most 5 minutes per attempt, then backs off
  (up to `DefaultBackoffMax`, 5 minutes). With one pool hung on four boxes'
  deliveries, every other box's `sandboxSentinels` and `sandboxProxyPolicy`
  marks wait at most about one deadline for a slot, not until the server
  restarts. The hung boxes' rows cycle with a `last_error` naming the pool and
  the call.
- A grant approved for a box on a pool that does not answer stays undelivered
  until the pool answers. The box being told so is #2082.
- A power-down cut at its deadline after the agent froze or stopped the box
  loses the wake its answer would have carried; the retry finds the box
  stopped and is refused as having nothing to do. A power-down whose answer
  is lost to a reset connection does the same today.
- An explicit `start` or `restart` whose pool takes it and does not answer in
  30 minutes is answered "try again shortly", as when the pool's agent went
  away, instead of hanging the request until the client gives up. A wake's
  start, which holds a `sandboxPower` slot, holds it for at most that long.
- **A transport that does not carry the cancel** (the discovm edge, an
  execvm endpoint) no longer leaves a cut call queued on the agent: the
  agent ends it on its own budget (§3). Teardowns, already bounded, get the
  same, closing the case ADR 26-11-24-783 §3 left to the transport.
- **What §3 does not cover.** A request an edge holds for longer than the
  margin before handing it to the agent starts its budget late, and can
  still land after its retry. So can any call to an agent from before the
  header. The evidence shows no edge holding requests, but nothing would
  notice one that did.

## Deferred

- **A per-pool cap on reconcile slots** (the issue's third suggestion), so
  that one slow pool cannot hold every slot of a type at once even for a
  deadline. It needs the pool on the dirty row or a claim that can skip a
  row, which is a schema and engine change. Revisit, together with a shorter
  `Update` bound, if deliveries to healthy pools are seen waiting minutes
  behind a pool cycling through its deadlines.
- **A fence on the agent for deliveries** (rejected above for now). Revisit
  if an edge is seen holding a request past its budget's margin before the
  agent reads it, or if a delivery is seen landing on an agent after a
  newer one.
- **The agent's own lock holders.** What held the reporter's pool is not known.
  If it was the agent (a start that never finished holding the lock, #1944),
  that is fixed there.

