# Sandbox providers

The [server](../DESIGN.md) owns authorization, desired state and reconciliation.
Providers translate that intent into host operations and observations.
[Registration](providers.go) installs built-ins before linked disco-vm drivers
so a driver cannot silently replace a built-in type.

## Provider layers

```mermaid
flowchart TD
    provider["poolruntime.Provider"] --> engine["dockerworker.Engine"]
    provider --> machines["discovm.Runtime"]
    engine --> local["Local Docker"]
    engine --> vm["libkrun, vz or wslc"]
    machines --> driver["Linked machine driver"]
```

[poolruntime](poolruntime/provider.go) implements the common provider contract.
It checks placement on the selected pool, coordinates bootstrap and uses the
[pool API](../../pool-agent/api/openapi/pool.yaml) for sandbox operations.
The pool runtime implements the host side of that contract.

- [Docker engine](dockerworker/engine.go) manages the pool container,
  networks, images and drift. Sandbox containers run beside the pool
  container on the same daemon. The [driver](dockerworker/driver.go) owns
  the host lifecycle, connection leases and host diagnostics.
- [disco-vm](discovm/DESIGN.md) manages machines. It shares the pool API
  and provisioning protocol without requiring a Docker daemon.

## Pool runtime lifecycle

A registered pool can own persistent data even when its runtime disappears.
Repair preserves that state wherever possible. The pool's first registration
distinguishes a failed initial create from a failure to reconcile an existing
pool. See [pool reconciliation](../internal/resources/pools/DESIGN.md).

### Pool runtime drift

A backend detects divergence and signals reconciliation. Re-read authoritative
ownership before orphan cleanup. On a shared daemon, stop the agent before
removing its containers and state. Match both project and pool, and leave
the runtime removal until cleanup has the image it needs.

### Sandbox base image

The [base](dockerworker/sandbox-image/Dockerfile) supplies the OS for both
Docker sandbox and pool containers. Their provisioned roles differ. A VM's
[guest image](../../vm-image/DESIGN.md) boots the daemon underneath them.

### Pool bundle

Both runtimes use [box provisioning](poolruntime/box.go) to apply the agent
layer and pool bundle. Resolve outbound routes and install trust before
network-dependent steps. A failed update can leave the previous agent
serving. Report that outcome separately from a newly provisioned agent or
a host failure.

### Development image convergence

The development synchronizer copies or builds images on the target daemon.
The engine owns Docker operations. Server services react to new bundle
contents. A running pool must be able to reconcile through a registry outage
when it already has the material it needs.

### Box size

The sandbox service resolves CPU and memory against the provider definition.
A pool size can be a per-box default or size a shared VM. In the latter
case copying the entire VM size to every box would turn a host limit into
individual container settings.

## Control plane reachability

A pool can reach the server directly or over a transport supplied by its
provider. For Docker and remote pools without a control-plane URL the server
can open a channel back through the agent front. The channel must work before
agent readiness because registration itself can depend on it. In a cluster
only the server holding the channel lease should maintain it.

### Pool-agent client leases

Acquire a fresh client per call, including retries. The lease carries the
transport that makes a logical pool address reach the right host. Its
acquisition context can end before the client is used. A VM may share
connections across leases within a boot.

A lost create reply leaves the control plane without runtime state even if
the agent created the sandbox. Use the persisted placement as a fallback.
[Tree import and export](poolruntime/tree.go) stream durable state outside
the generated client. Import can precede creation of the sandbox row.

### Pool host console

Where supported, the console reaches the host through the driver even
when the agent is unhealthy. Docker console helpers have a separate
identity so drift detection cannot mistake one for the pool agent.
The [local machine driver](discovm/hostagent.go) refuses console access
because that would run commands on the server itself.

### Pool host logs

The driver supplies the source and stream separately. A guest serial console
can be the only evidence available before Docker starts.

## VM lifetime

[libkrun](libkrun/DESIGN.md), [vz](vz/DESIGN.md) and [wslc](wslc) own live
VMs for the lifetime of their drivers. A replacement driver must not reopen
writable disks until its predecessor has stopped. Stop preserves persistent
disks for repair. Deletion removes them.

On Windows, wslc uses a guest relay and its own storage lifecycle. Growing
persistent storage involves both the host VHDX and the filesystem inside the
guest. A smaller configured limit must leave existing data intact.
