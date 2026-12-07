# 26-12-04-514 — A grant is reported once the box can use it

- **Status**: Accepted with #2084 (amends [0031](0031-agent-credentials-are-a-portable-protocol-with-ephemeral-sentinels.md):
  a request's status is no longer `granted` the moment a person answers, but
  `delivering` until the box can use what was granted)
- **Date**: 2026-12-04
- **Issue**: [#2082](https://github.com/discobox-ai/discobox/issues/2082)
- **Relates to**: [26-10-27-880](26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md)
  (a granted use is a sentinel the proxy swaps on the binding's routes),
  [26-10-27-840](26-10-27-840-a-binding-may-hand-over-the-raw-value-held-in-memory-and-watched-for-at-the-proxy.md)
  (a raw grant is the value itself, fetched by the box),
  [26-11-03-329](26-11-03-329-a-box-may-be-granted-routes-for-a-time-beside-its-binding-without-replacing-it.md)
  (a sentinel is held to grants, one a binding),
  #1911 (a raw env value never reaching a running harness).

## Context

`discobox-access request --wait` returns as soon as the request's status
reads `granted`. The control plane answers `granted` once the approval's
transaction commits (`AgentCredentialRequestStatus`,
`server/internal/services/helpers.go`). The pool agent relays that answer as
it is (`credentialBroker.RequestStatus`,
`pool-agent/proxyagent/credentials.go`).

The commit only marks the box's sentinel delivery dirty
(`MarkBindingHoldersDirtyTx`). Delivery happens after that, in four steps,
each of which can lag:

1. The `SentinelReconciler` materializes the box's bindings and pushes its
   sentinel set to the pool (`pushSandboxSentinels`). It retries with backoff
   while the pool is unreachable.
2. The pool agent writes SecretsFile (`UpsertSandboxSentinels`), then delivers
   the box's secret environment in its runtime-config document
   (`UpdateSandbox`, `pool-agent/sandboxruntime/runtime.go`).
3. The proxy unit applies SecretsFile when its watcher sees the write
   (`watchSecretsFile`).
4. For a raw grant, the box's sandbox agent fetches the value from the pool,
   at the latest within `rawsecrets.PollInterval` (10 s), and writes its file
   (`rawsecrets.Holder`).

An agent told "granted" tries straight away. It gets a 401 or 403 through the
proxy, an empty variable or a missing file, and decides the grant did not
work. The same lag kept boxes failing for minutes after a Claude login was
saved again on 2026-12-03.

The issue leaves three questions open: how the box learns delivery is done,
where "delivered" ends for a harness already running, and how long to wait.

## Decision

### 1. Delivered means a process the box starts now can use it

A granted use part is delivered when both of these are true:

- the pool's proxy enforces the grant: it holds the binding, at the revision
  the control plane answered with, on a sentinel of this box. For a sentinel
  delivery, that sentinel is in the box's variable. For a raw delivery, it is
  the raw sentinel for the box's variable and delivery;
- the box hands the variable to the processes it starts: the sentinel in its
  secret environment, or for a raw grant, the value the sandbox agent fetched
  after the grant reached the pool.

A widened route is the same check. Approving it updates the binding in place,
which moves its revision, so the old grant at the old revision does not
count.

A delegate part delivers nothing to the box, so it is granted as soon as it
is answered.

"Delivered" ends at the box. A harness that is already running inherited its
environment at launch, and nothing can change that environment from outside.
A process started from then on gets the credential. A running shell takes it
up with `discobox-access env`, as it does today. For a raw env value, that
`env` path is #1911's. Waiting until a running harness reads its environment
again is not part of delivery: nothing in the box can tell when, or whether,
a harness does that.

### 2. The pool agent confirms the proxy, the box confirms itself

Each layer checks what only it can see:

- **The control plane names what to look for.** A granted use part's status,
  and each grant in the list, carries the binding ID and its revision. The
  revision is a counter that every update of the binding advances in SQL, as
  a secret's does. It is not the binding's `updated_at`, which a coarse clock
  can stamp alike for two writes in one tick. Each grant pushed to the pool
  carries the same pair. Both are sent only to a pool agent that declares `sentinelGrantMarks`
  on its status report. The pool agent's decoder refuses a field it does not
  know, and a pool holding unmarked grants would look for a mark it can never
  find.
- **The pool agent checks the proxy's applied policy.** The credentials
  broker runs in the proxy process. It answers `granted` only when the policy
  the proxy has applied (`policyPublisher`), not the file on disk, holds that
  binding at that revision for this box, in the variable and delivery the
  part names. Until then it answers `delivering`.
- **The box checks its own delivery.** The sandbox agent's relay answers
  `delivering` for a part the pool calls granted until, for a sentinel, the
  box's secret environment holds the variable with the value the pool
  publishes for it, and, for a raw grant, its raw-secret holder has fetched
  the value after the latest applied set and holds it in that variable and
  delivery.

The relay and the broker can only turn `granted` into `delivering`, never the
other way. Neither makes an authorization decision.

### 3. `delivering` is a status of its own

- The protocol (`pkg/agentcreds`) adds `delivering` to a request's and a
  part's status: a person granted it, and the box cannot use it yet. A part
  that is delivering carries the credential with `delivery: pending` and
  `awaiting`, a sentence saying what it waits on: the pool's proxy, or this
  box.
- A request is `delivering` while any granted part is.
- `Settled` stays `granted` or `denied`, so a client polling for it,
  including a `discobox-access` from before this change, keeps waiting
  through `delivering`.
- `list` shows a credential whose grants are not all delivered as pending
  delivery, with what it awaits.
- `env` leaves out a variable whose sentinel the proxy has not applied, and
  a raw file the box does not hold yet.

### 4. Waiting for delivery is bounded, with its own exit status

`request --wait` and `wait request` wait for delivery at most
`--delivery-timeout` after the request is granted. The default is 2 minutes,
and the JSON body's field is `deliveryTimeoutSeconds`. A normal delivery
takes seconds, and the 10 s raw poll is the longest step. Two minutes covers
the sentinel reconciler retrying a pool that blinked, and is still short
enough that an agent learns something is wrong while it is working on the
task.

If the bound runs out, the command prints the request as it stands
(`delivering`, with what it awaits), says the grant exists but is not usable
in this box yet, and exits **4**. Exit 3 stays "the request is unanswered;
resume it". Exit 4 means a person said yes and delivery is stuck. Waiting
again with `wait request ID` is the same check.

### 5. Version skew

- An older control plane names no binding revision. The pool agent has
  nothing to check, so it relays `granted` as before.
- An older pool agent declares no `sentinelGrantMarks`. It is sent no marks,
  on the grants pushed to it or in the statuses and lists it relays, and it
  relays the control plane's answer as before. A pool agent upgraded in place
  holds grants pushed unmarked until its declaration is recorded and its
  sandboxes are sent again. Until the declaration is recorded, it is named
  no revision to look for either. After that, the sentinel resend is what
  delivery waits on.
- An older box relays as before, without the box check.

In every mixed case the behaviour is today's: reported granted once
answered. The one exception is the resend after a pool agent is upgraded in
place. Until the resend lands, a grant the proxy already enforces reads
`delivering`. No combination reports a grant as delivered that a newer
component would hold back.

## Alternatives rejected

- **`request` probes the credential.** Sending a request through the proxy
  to see whether it is swapped spends the credential on a call nobody asked
  for. It needs a route the grant allows and a request that changes nothing.
  It also cannot tell a missing delivery from an upstream that refuses the
  value.
- **The control plane records when its push landed.** A timestamp of the
  last successful push, compared with the approval's, says nothing about the
  proxy applying the file or the box fetching a raw value. It is also wrong
  under a race the marker does not have: a push that reads the grants before
  the approval's transaction commits can still carry a time later than the
  binding's.
- **Keep `granted` and add a `delivered` flag.** A `discobox-access` from
  before this change would still return on `granted`, which is the bug. A
  status that is not `Settled` makes every client wait.
- **Match grants by their routes and expiry instead of a marker.** The pool
  normalizes routes as it writes them (`heldList`), and drops place blocks it
  does not take. A comparison would have to repeat that normalization on both
  sides, and a mismatch would leave the grant pending forever.
- **Wait until a running harness rereads its environment.** See §1: nothing
  in the box can observe it.
- **Reuse exit 3 for a delivery timeout.** Exit 3 tells the agent to resume
  waiting for a person. Here the person has answered, and the agent needs to
  know that delivery, not approval, is what is stuck.
