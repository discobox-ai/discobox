# 26-12-05-248 — Every sandbox write to a pool agent is bounded, as a teardown is

- **Status**: Proposed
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
- A start answers once the boot is done, but the boot does not run under the
  request: `finishBoot` waits for the sandbox's agent in a detached goroutine,
  and the handler returns at whichever comes first, the boot ending or the
  request ending. A start whose request ends mid-boot leaves the boot going,
  and a start sent again finds the sandbox running. So the deferral's premise
  holds only for the steps before the container starts (placing the agent,
  `ContainerStart`), which take seconds.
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

### 1. One deadline on every sandbox write the provider sends a pool agent

`poolruntime.Provider` runs each call it makes to a pool agent that writes a
sandbox under a deadline of its own: `Archive` and `Remove` as now, and
`Update`, `Start`, `Stop`, `Restart`, `Suspend`, `EnsureRunning` and
`PowerDown`. It is one bound, **5 minutes**, the teardown's
(`poolAgentTeardownDeadline` becomes `poolAgentCallDeadline`, still a
constant in `server/providers/poolruntime`, not configuration), armed the
same way, with `context.WithTimeoutCause` and a sentinel cause. As for
teardowns, the bound is on the agent call only: resolving the provider,
reaching the agent (`agentClientFromState`) and what the caller does with
the answer are not under it.

One number fits because every one of these calls waits on the same thing:
the sandbox's power lock, held at worst by a start through its boot. A
healthy write is answered in seconds. One behind a boot waits as long as that
boot, which is the teardown's sizing again.

The create (`createOnPool`) is not under it. It keeps its own budgets for
waiting on capacity and on an agent coming back, and ADR 26-11-24-783
deferred bounding its dispatched call separately.

### 2. Its expiry is the pool not answering, whichever call it ends

As for a teardown (ADR 26-11-24-783 §2): when the call fails and its context's
cause is the sentinel, and the caller's own context has not ended, the
provider returns `sandbox.ErrPoolNotReachable`, wrapping an error that names
the pool, the call and the bound: `pool <id> did not answer the update of
sandbox <id> within 5m0s` (`start`, `stop`, `restart`, `suspend`,
`power-down` likewise). Each caller then does what it does today for a pool
that is not reachable, listed under Context. Nothing is resent inside the
provider (`instruct` keeps its reasons).

`poolAgentUnanswered` is unchanged: only this deadline's own expiry, told by
its cause, is read as the pool not answering.

### 3. The edge's transport is not given a response timeout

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
  sooner. One bound is also one thing to reason about. Deferred, with the
  per-pool cap, below.
- **Leaving the power instructions unbounded**, as ADR 26-11-24-783 did. The
  report shows `sandboxPower` slots held for hours. The reason for the
  deferral no longer holds: a start's boot outlives its request (Context), so
  a start cut at 5 minutes, then sent again, finds the sandbox running or its
  boot still going rather than starting over.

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
  5 minutes is answered "try again shortly", as when the pool's agent went
  away, instead of hanging the request until the client gives up.

## Deferred

- **A per-pool cap on reconcile slots** (the issue's third suggestion), so
  that one slow pool cannot hold every slot of a type at once even for a
  deadline. It needs the pool on the dirty row or a claim that can skip a
  row, which is a schema and engine change. Revisit, together with a shorter
  `Update` bound, if deliveries to healthy pools are seen waiting minutes
  behind a pool cycling through its deadlines.
- **The agent's own lock holders.** What held the reporter's pool is not known.
  If it was the agent (a start that never finished holding the lock, #1944),
  that is fixed there.

