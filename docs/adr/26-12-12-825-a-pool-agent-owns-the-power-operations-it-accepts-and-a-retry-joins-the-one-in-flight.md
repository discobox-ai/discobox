# 26-12-12-825 — A pool agent owns the power operations it accepts, and a retry joins the one in flight

- **Status**: Proposed (depends on #2444's ADR, still being written, for the
  bound on a detached operation and the stalled outcome, §4; narrows
  [0017](0017-resource-state-is-desired-and-observed-with-no-operations.md)
  §10's "the response to `start` says the instruction was accepted and
  nothing more" for a pool agent's start, restart, ensure-running and
  create, §3; takes up
  [26-12-02-430](26-12-02-430-a-machine-stop-or-removal-whose-driver-outlives-its-request-is-abandoned-and-lets-go-of-the-power-lock.md)'s
  Deferred "abandoning a start, resume, freeze or create" for every one of
  them but the freeze, §1)
- **Date**: 2026-12-12
- **Issue**: [#2446](https://github.com/discobox-ai/discobox/issues/2446)
- **Relates to**: [26-12-09-772](26-12-09-772-a-machine-create-cut-short-is-made-again-not-taken-over.md)
  (§6), [26-12-05-248](26-12-05-248-updates-and-power-calls-to-a-pool-agent-are-bounded-as-teardowns-are.md)
  (§5), [26-11-15-829](26-11-15-829-a-scheduled-wake-is-kept-until-its-pool-takes-the-start.md)
  (the start epoch, §2), [26-11-26-536](26-11-26-536-a-disco-vm-pool-hands-over-to-its-new-agent-and-the-old-one-drains.md)
  (the handover, §7)

## Context

A server restart cuts off the power operations a pool agent is running.
#2443 is one case: a new archil box's `provision apply --restart-agent` was
killed partway at a server restart, the retry found systemd refusing its
bus, and the box was marked "guest init lost" for good. From the code at
`8cde15bf1`:

- **Every power operation runs under the request's context.**
  `PoolStartSandbox` and `PoolStartAdmittedSandbox`
  (`pool-agent/server/sandbox_handlers.go:195`, `:212`) pass the request's
  `ctx` to `StartSandbox`. `MachineSandboxRuntime.StartSandbox`
  (`pool-agent/sandboxruntime/machinepower.go:44`) takes the power lock and
  runs `startLocked` with it, down to the in-guest apply. `CreateSandbox`
  (`machine.go:647`), `RestartSandbox` and `EnsureSandboxRunning` have the
  same shape. When the server's control-plane channel drops, the context
  ends and the operation is cut off where it stands. #2446's triage
  reproduces it: the apply is killed with `operation was canceled` and the
  box stays `stopped`.
- **The handler's comment says the start "answers with acceptance alone"
  (ADR 0017 §§9-10).** It doesn't. It answers once the start has finished,
  with its error if it failed, and the server waits for that answer
  (`server/providers/poolruntime/agent_client.go:634`).
- **The server's callers need the outcome, and the state channel can't
  carry it.** An explicit start returns the pool's refusal to the person
  who asked (`runtimeRefusal`, `server/internal/resources/sandboxes/service.go:1302`).
  A scheduled wake spends itself on an answered failure and keeps itself on
  one not answered (`startNotTaken`, `power_reconcile.go:306`). A create
  records an answered failure as `failed` (`reconciler.go:344`). The state
  report has no error and no `failed` (`PoolSandboxState`; the server
  rejects the pool agent's unused `error` field as unknown), and its
  60-second complete sync reads a start in progress as `stopped`
  (`stateFromStatus`, `pool-agent/sandboxruntime/statereport.go:358`).
- **A caller's deadline is shorter than a healthy start.** An explicit
  start's wait caps each attempt at a 2-minute stall deadline
  (`attach_wait.go:160`, `:292`), below the provider's 30-minute
  `poolAgentStartDeadline`. A machine start that takes longer is cut off
  at each attempt, and the machine pool stops the machine when the request
  ends (`provider.go:91`). A create has no call deadline and ends only with
  the reconcile's context, which a server restart cancels
  (`reconcile/engine.go:240`).
- **What a retry finds.** A retry today queues on the power lock behind
  the operation it retries, if that is still running, then runs it again
  from the start. The create's resend finds "whatever the first left"
  (`provider.go:660`). A start's retry reruns the apply on a guest the cut
  apply left half done, which is #2443.
- **What identifies an operation today.** The start epoch
  (`Sandbox.WakeEpoch`) fences an explicit start or a scheduled wake: the
  pool agent asks the server, under the power lock, whether it is still
  the sandbox's epoch (`authorizeExplicitStart`, `power.go:1096`). It is a
  fence, not an operation's identity. Every explicit start, stop and
  restart raises it once at admission, and all of that request's retries
  reuse it. A scheduled wake and its retries share the epoch they read,
  and two wakes in a row can share one. Restart, ensure-running and create
  carry none (`agent_client.go:660`, `:776`, `:1088`).
- **Stops and removals already outlive their request.** ADR 26-12-02-430
  abandons their driver call when the caller goes, because a stop ends
  with the machine off whoever finishes it. It deferred the same for a
  start, resume, freeze or create, since an abandoned start leaves a
  machine booting that nobody places or records. This ADR takes that up a
  different way: the operation is not abandoned, it is kept running.

## Decision

### 1. A pool agent owns every operation that brings a sandbox up, from the moment it accepts it

A start, an admitted start, a restart, an ensure-running and a create run
on a context of the pool agent's own, made with `context.WithoutCancel`
from the request's context, so it keeps the request's values and loses its
end. The operation holds the power lock as today, and every step of it
runs to its end whether or not a caller still waits: the driver calls, the
placement, the in-guest apply, the machine record and the published state.
A caller that goes away stops waiting and nothing more (§3).

What a pool agent accepts is an operation that got past what the request
itself decides:

- authorization of the project and pool;
- for an admitted start, the start epoch's authorization (§2), which runs
  under the power lock as today, on the request's context: an operation
  that ends before its epoch is confirmed was never accepted;
- the request's own validation.

The wait for the power lock runs on the request's context, as today. A
request that gives up while queued was never accepted, and nothing of it
runs later.

This holds for both runtimes, machine and Docker: the contract is the pool
agent's, not one runtime's. Out of scope, and unchanged:

- a stop, archive or removal, which ADR 26-12-02-430 already covers;
- a suspend, and a power-down that freezes. A freeze cut off leaves the
  machine running or paused, and the next operation reads which. No
  incident has shown one cut off. Deferred.

### 2. A retry finds the operation in flight by its sandbox, not by a new operation ID

The pool agent keeps, per sandbox, the one operation that brings it up and
is in flight, in memory: its kind, the start epoch it carries (if any), its
sequence among the operations the sandbox's power lock has accepted, and a
channel closed with its outcome. Nothing is added to the API.

A request for a start, admitted start, ensure-running or create **joins**
the operation in flight when both hold:

- **Nothing was accepted after it.** The operation in flight is the last
  one the sandbox's power lock accepted, and nothing waits on the lock
  behind it. A stop queued behind a start keeps a later start from joining
  the first: the later start queues behind the stop, as today, so the
  operations still run in the order the pool accepted them.
- **The request's own fence holds.** A request carrying a start epoch has
  it authorized when it joins, the same callback §1 runs. A request whose
  epoch is no longer current is refused as today
  (`ErrStartNotAuthorized`), and joins nothing.

Kinds that may join: a start, an admitted start and an ensure-running join
any operation in flight that brings the sandbox up, including a restart: each
of them asks only that the sandbox end up running. A create joins only a
create. A restart never joins: it asks for a stop first, so it queues as
today.

A joiner waits for the operation's outcome while its own context lives,
and answers it as the operation's caller would have (§3).

**The outcome outlives the operation until someone reads it.** When an
operation ends with no caller waiting, the pool agent keeps its outcome
for the sandbox, in memory, until one of these:

- a request that would have joined it arrives, reads it, and answers it
  without running the operation again;
- the sandbox's power lock accepts another operation;
- the pool agent exits.

So a server that comes back after the operation ended reads how it ended,
as one that came back in time would have. A success kept this way answers
a start the same as finding the sandbox running. A failure answers the
failure instead of a second attempt on what the first left. This is the
part #2446's "Done when" asks a test for.

The key is the sandbox, not the epoch: the epoch is a fence shared by every
retry of one admission and sometimes by two wakes, and restart,
ensure-running and create carry none. It decides whether a request may join,
not which operation it joins.

### 3. A start answers with its outcome; state stays on the state channel

The answer to a start, admitted start, restart, ensure-running or create is
the outcome of the operation it accepted or joined: success, or the error it
failed or stalled with (§4). It is not acceptance alone. This narrows ADR
0017 §10's "the response to `start` says the instruction was accepted and
nothing more" for these calls. It matches what the pool agent and the
server already do, and the handler's comment changes to say so. §10's other
rule stands: state (`starting`, `running`, `stopped`) is published only on
the state channel.

Every caller keeps its own rule for an answered failure, unchanged (Context,
third bullet). What changes is the case of no answer: a caller whose wait
ended before the operation did reads it as the pool not answering, and
sends the same request again, which joins (§2). Concretely, on the server:

- An explicit start's attempt that ends on its own stall deadline is
  retried with the same epoch, as `ErrPoolNotReachable` is today, rather
  than returned as the context's error. Its wait already re-arms while the
  progress mark moves, and keeps its pool-down cap.
- A scheduled wake keeps itself on a start not answered, as today, and the
  next attempt with the same epoch joins or reads the outcome.
- A create resent after a server restart joins the create in flight or
  reads its outcome, and a create whose answer was lost no longer reruns
  the operation.
- An ensure-running sent again on the next use joins.

A server restart drops the explicit start's HTTP caller with it. A person
who asks again sends a new explicit start, with a new epoch, which joins the
start in flight when §2 allows.

**Rejected here:** answering at acceptance and reading the outcome from the
state channel. The channel would need an outcome per operation with its
error, and a server that missed the delta would need it again in the
complete sync. That is a second channel for what one answer already
carries. #2444 decides how a stalled operation maps onto `State` and
`ErrorMessage`; if it puts outcomes on the state channel, that is the time
to revisit this (Deferred).

### 4. A detached operation is bounded by #2444's progress deadline, and by nothing of the caller's

The caller's deadline bounds how long the caller waits, never how long the
operation runs. A detached operation ends in one of three ways:

- it finishes: succeeds or fails;
- it runs past the progress deadline #2444's ADR decides, and ends with
  the stalled outcome that ADR defines. This ADR doesn't define either
  one. It requires only that the outcome is an error a caller and a joiner
  can tell from a failure, that it releases the power lock, and that it is
  kept for a later reader like any other outcome (§2);
- the pool agent exits (§6, §7).

**Aligned with #2444, which is being written now.** #2444 picks where the
progress deadline lives, which signals each driver watches, and how
`stalled` maps onto the sandbox's state. This ADR takes all of it as given
and depends on it for the bound. Until #2444 is decided, a detached
operation keeps the fixed bounds inside it today (`machineStartTimeout`
10 minutes, `sandboxAgentReadyTimeout` 5 minutes, the driver's own), so
detaching never leaves an operation unbounded: it removes only the
caller's bound, which was the shortest one. If #2444 decides that the
server owns the deadline rather than the pool agent, a detached operation
has no one to stop it, and this section must be amended before either
ADR is implemented.

### 5. The server's start deadline becomes a wait, not a cut

ADR 26-12-05-248's 30-minute `poolAgentStartDeadline` and 5-minute
`poolAgentCallDeadline` stay as they are. They now bound how long one
server call waits for its answer, which keeps the reconcile slot and the
caller from waiting for ever. An operation that outlives one of them goes on
on the pool agent, and the next call joins it. The constants' comments,
which say a machine pool stops the machine when the request ends, change to
say this.

### 6. A create cut short by the pool agent's exit is still made again

ADR 26-12-09-772 stands. A create a server's restart cut short no longer
exists after this ADR: the create goes on, and the server's resend joins it.
A create is now cut short only by the pool agent's own exit (a crash, a
kill, a host restart), which runs no undo and leaves the
`machine-create-begun` mark. The mark's rule, made again and not taken
over, applies to that case alone.

### 7. A handover does not carry the operations in flight

The in-flight record of §2 is the pool agent process's memory. During a
handover (ADR 26-11-26-536) the old agent keeps running what it accepted,
holding the power lock file, and the new agent's requests wait on that file
as today. A request that reaches the new agent cannot join the old agent's
operation. It waits for the lock and runs its own operation, which finds
the sandbox as the old one left it: running, for a start that succeeded.
The outcome of an operation that failed in the old agent is not seen by the
new one, and its retry runs the operation again. Deferred.

## Alternatives rejected

- **An operation ID the pool agent returns, which the server sends back on
  retry.** The server would have to store the ID durably to survive its
  own restart, which is the case this is for, and a person's second
  `discobox start` has no ID to send. Every power operation is already
  serialized per sandbox by the power lock, so the sandbox names the one in
  flight. The ID would add an API field and a column to tell apart what
  the lock never lets run together.
- **Key on the sandbox and the start epoch together.** The epoch is not
  unique per operation (two wakes can share one), and restart,
  ensure-running and create carry none. It stays the fence a joiner must
  pass (§2), not part of the key.
- **Answer every start at acceptance and read the outcome from the state
  channel,** as ADR 0017 §10 says. Rejected in §3.
- **Keep the request's context and only lengthen the server's deadlines.**
  A server restart cancels the context however long the deadline is, which
  is #2443.
- **Abandon the start's driver call when the caller goes,** as ADR
  26-12-02-430 does for a stop. That ADR rejected it for a start: an
  abandoned start leaves a machine booting that nobody places or records.
  Running the whole operation to its end leaves nothing half done.
- **Let a retry run the operation again once the first ends.** That is
  today's behaviour, and the second run is what found the guest half
  configured in #2443. Reading the first's outcome (§2) costs one kept error
  per sandbox.
- **Persist the in-flight record and the kept outcome on disk,** so a
  handover or a restart of the pool agent carries them. A pool agent that
  exits has stopped the operation, so a persisted "in flight" would be
  false, and ADR 26-12-09-772 already covers the one leftover (a create)
  that matters. Deferred for the handover (§7).
- **Let a stop cancel a start in flight.** A stop today queues behind a
  start, and §2 keeps that order. Cancelling a start partway is the half
  done state this ADR removes. Not taken up here.

## Consequences

- A server restart no longer cuts off a start, restart, ensure-running or
  create on a pool. The box ends up running if the operation succeeds,
  whether or not the server came back in time.
- A slow, healthy machine start is no longer cut at each 2-minute attempt
  of an explicit start: the attempts join it until it ends.
- A retry after a failure reads that failure, once. The next request runs
  the operation again, so a box whose start failed can be started again
  without anything being cleared.
- The pool agent holds one record per sandbox with an operation in flight
  or an unread outcome, in memory, for as long as its process lives.
- A stop sent while a start runs still waits for that start to end, now up
  to #2444's progress deadline rather than up to the server's call
  deadline. The server's 5-minute teardown deadline still reads it as not
  answered, and retries (ADR 26-11-24-783).
- The pool agent's API does not change.

## Open, for implementation

- Which test covers a canceled caller during a start followed by a
  reattach. #2446's triage test covers the first half. The second asserts
  that a second `StartSandbox` with the same epoch, sent after the first's
  caller went away and its apply failed, answers that failure and runs no
  second apply.
- Whether `EnsureSandboxRunning`'s wait for the sandbox agent to answer
  (`sandboxAgentReadyTimeout`) is part of the operation a joiner shares or
  stays the request's own.

## Deferred

- **A freeze cut off** (a suspend, a sleep's power-down). Revisit when one
  is seen leaving a machine half frozen.
- **Outcomes on the state channel.** Revisit if #2444 puts a stalled or
  failed outcome on the state channel: then a start may answer at
  acceptance, as ADR 0017 §10 says.
- **Joining across a handover.** Revisit when a failed start's outcome is
  seen rerun after a handover.
