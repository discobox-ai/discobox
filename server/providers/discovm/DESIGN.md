# Machine-backed pools

## Drivers

Each linked disco-vm driver registers as its own provider type. See
[portable imports](drivers.go) and [Windows imports](drivers_windows.go).
Use the driver's definition and checked capabilities for configuration,
sizing, authentication and network isolation. Importing the whole driver
catalog would also register test drivers and collide with built-ins.

The [runtime](runtime.go) opens a machine engine for a provider instance.
Remote drivers run the pool agent in its own Linux machine. The provider
scope owns that host. The pool's own scope contains the sandbox machines
and snapshots that its agent manages. Deleting the host alone leaves those
resources behind.

The local-driver path selects [hostAgent](hostagent.go). Its ensure,
repair and client acquisition methods return `errHostAgentNotStaged`.
Registration alone does not imply a usable local pool.

## The pool's box

[Convergence](poolmachine.go) locates or creates the host and applies
[pool provisioning](../DESIGN.md#pool-bundle). Adoption by name depends
on provider scope and the expected isolation. A driver may isolate a
pool on its own network or use a credentialed edge with no network peers.

A machine already running when adopted can still have an old agent.
Distinguish creation, boot and in-place replacement when reporting the
start so a stale heartbeat cannot acknowledge a new agent.

[Edge access](pooledge.go) separates the server's credential from the one
delivered to sandboxes. A URL lookup can mint a token. Cache by machine
and renew on expiry pressure or evidence of refusal. Distinguish a rejection
by the edge from an answer by the agent.

## How a pool's machine authenticates

[poolKeys](poolkey.go) prefers in-machine authentication when available.
Otherwise it requests an issued key. A driver without key issuance can
instead declare destinations where the proxy exchanges a sentinel.
A pool without a usable method is blocked. Never copy the provider's
account key to the host to work around issuance failure.

On drivers where the account determines the method, check the driver
before inferring capabilities. The persisted method constrains replacement
even after the host disappears. Switching account scope could make existing
sandbox machines invisible. During a check outage, `settle` can reuse
evidence of an existing setup under narrower conditions than creation.

## Images

The [base selection](base.go) honors an explicit provider base. Drivers
accepting OCI images otherwise use a digest from an already published
Discobox release. The provider must be able to pull it independently of
the server's registry credentials. Other formats retain driver defaults.
