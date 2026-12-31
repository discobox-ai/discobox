# Pool agent

The pool agent translates control-plane intent into local sandbox operations
and reports what the runtime observes. It owns pool state, placement, power
and shared services. The [sandbox agent](../sandbox-agent/DESIGN.md) owns
processes, checkouts and configuration inside a sandbox.

```mermaid
flowchart LR
    provider["Provider client"] --> front["Pool API"]
    front --> runtime["Sandbox runtime"]
    runtime --> docker["Docker"]
    runtime --> machine["Machine driver"]
    runtime -->|"config and status"| agent["Sandbox agent"]
    agent -->|"mTLS"| proxy["Pool proxy"]
    proxy --> services["Origins, assets and credentials"]
    proxy --> egress["Upstream"]
```

## Startup Flow

The pool's maker enrolls the identity and places the bootstrap and bundle.
[Bootstrap](bootstrap.go) selects the runtime and transports. The agent
loads the enrolled key from durable storage and signs its own pool assertions.
Generating a replacement key at startup would break enrollment.

[Front](server/front.go) can accept the authenticated control-plane channel
before the runtime router exists. This breaks a startup dependency for
remote pools. The server opens a [channel](cpchannel) carrying pinned TLS
inside a WebSocket, and the agent forwards outgoing control-plane requests
over it. The first status report must succeed before startup completes.

### The Pool Bundle

The [bundle](bundle) provisions the pool using the same feature machinery
as a sandbox. Its units run the agent, the proxy and the BuildKit mediator.
The agent renders shared configuration before dependent units read it.
Resolve state paths through the supplied layout root so each process
addresses the same records.

## Worker-local HTTP server

The [pool contract](api/model/DESIGN.md) covers operations on hosted
sandboxes. The provider supplies transport and base URL together. Pool
routes authenticate the control plane and check the delegated scope.
The token's use claim controls on-demand starts. A sandbox-directed request
reaches the guest through its runtime dialer, including the TLS choice
recorded for that sandbox.

[Create protocol](createprotocol) binds revision discovery and creation to
one WebSocket. Its HTTP requests still authenticate independently. After
reconnecting, discover again because an upgrade could have changed the
serving process.

## Sandbox State Channel

[Sandbox runtime](sandboxruntime/DESIGN.md) supplies observations. Boot ID
and sequence order reports. A complete state report describes membership,
while progress always describes individual work. A phase can change without
a power transition. A running workload can still be waiting for the guest
agent, runtime configuration or source materialization.

[Status polling](statuspoll.go) reports agent health and inventory separately.
Change notifications wake that loop. A second publisher could overwrite
new results with older ones. Resource reports derive rates from samples
and relay the proxy's model usage counters.

### A box's size

The control plane resolves pool defaults before creation. The runtime applies
the requested CPU and memory limits. An unset dimension leaves the runtime
default intact. Machine snapshot reuse must accommodate the requested size.

### Power operations

[Operation admission](sandboxruntime/operation.go) separates waiting for
the power lock from accepted work. A caller can give up while waiting.
After acceptance the agent owns completion, allowing retries to join an
operation across a server disconnect.

Explicit starts validate the admission epoch under the lock. Suspend stages
a durable completion receipt so a lost callback can be retried before another
power transition changes the evidence. A stopped-only harness replacement
has a separate durable fence keyed by change ID. Applying it does not start
the sandbox.

## Sandbox Runtime Config

Bootstrap defines the initial sandbox. The pool keeps its own record outside
guest-writable mounts. [Runtime configuration](sandboxruntime/runtimeconfig.go)
carries changes such as proxy material, secret delivery metadata and source
state. Boot and later status convergence compare applied revisions and
redeliver missed changes. The guest's advertised capabilities determine
which extensions it can consume.

## Machine Sandboxes

A machine pool opens its driver in pool scope. Placement delivers the
agent and bootstrap. Subsequent updates use in-place provisioning where
supported. The machine's root can be the only copy of the user's work.
Keep a failed placement recoverable, including when a driver call finishes
after its caller has gone away.

### The Hop

The server reaches the pool at its ingress URL. Sandboxes use the pool URL
for proxy, DNS, credential and build traffic. A terminating HTTPS edge can
carry a WebSocket with the sandbox's mTLS connection inside it. The inner
certificate identifies the sandbox. A provider credential authenticates to
the edge only. Machine guests [preserve provider DNS](../sandbox-agent/DESIGN.md#machine-system-dns)
to reach that hop independently of their own stub.

## Sources and snapshots

The [Git cache](gitcache) shares an object store by normalized remote and
isolates sandbox sources with separate namespaces. The pool serves fetches
for those origins. The sandbox materializes its own checkout and serves
worktree Git requests. A bound remote pull goes through the pool proxy
under the sandbox's identity after its policy is available.

The [asset cache](assetcache) serves each sandbox's pinned bundle content.
A snapshot is reusable by provisioning plan. Its build has a separate
identity and excludes sandbox-specific data. Machine snapshots depend
on driver commit support. A snapshot accelerates first placement and
cannot replace the durable root of a previously started machine.

## Pool-Shared Builds

[BuildKit mediation](buildkitagent) shares solver work while binding
registry references to a sandbox namespace. Build-step traffic goes through
the proxy as the owning sandbox. Nested container execution stays local
because its mounts refer to sandbox paths.

## Reading the Proxy's Audit

The [proxy](../proxy/DESIGN.md) owns audit persistence and artifact lookup.
The pool agent relays scoped reads and requests deletion on purge. Ordinary
archive retains the trail. [Proxy integration notes](proxyagent/REVIEW.md)
cover persisted policy, bound Git pulls and the control-plane gate.

## Runtime Observability

The agent, proxy and mediator each have an opt-in loopback profiler through
[pprofserve](../pkg/pprofserve). The pool agent relays administrative reads.
Each listener and token belongs to one process, even across an upgrade.

## Handing Over

[Pool units](poolunits) can replace the active slot while the previous
process drains. Systemd holds shared listeners. The new process accepts
connections while the previous one finishes accepted work. Reclaiming
shared data must wait until the draining process can no longer use it.
The [handover package](handover) coordinates across processes. A moved
listener requires rebinding and cannot use the same handover.
