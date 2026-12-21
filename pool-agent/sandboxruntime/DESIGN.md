
## Harness credential declaration

The resolved harness config carries the bundle's credential declaration, its
`credentialFiles` and `credentialSettings` (ADR 26-12-18-506 §2).
`buildSandboxDocument` places the declaration on the image layer and validates
it before any manifest is written. A declaration that does not validate fails
the build of the sandbox document, because the box would otherwise install
those documents as literal files. The pool receives no credential values and
reads nothing out of a box.

## Machine agent endpoints

The machine runtime resolves the sandbox's service in pool scope. It keeps the
endpoint and any driver-issued edge credential in memory. Concurrent lookups
share a refresh, and the runtime refreshes before expiry and clears the endpoint
on machine lifecycle changes or a failed dial.

A credentialed endpoint uses verified TLS to the edge with HTTP/1.1. The
transport sets the URL's authority as the HTTP Host and uses the header named by
the driver. It leaves the sandbox-agent bearer token in Authorization.

The edge forwards plain HTTP to the guest. A sandbox recorded as serving TLS
is rejected on this route. Each request waits for the shared endpoint lookup
with its own context, while the provider lookup has its own timeout.

## Machine freeze

A machine's sleep and suspend freeze it with `engine.Pause` where the driver
reports `Capabilities.Pause`. The machine record's `Frozen` field, written before
the pause, is what makes a paused machine `StatusSuspended` instead of a pause
its provider made (`StatusPaused`). Every start thaws it with `engine.Start`,
detached, then runs `afterThaw`, which it shares with the Docker runtime's
unpause. The state poll settles a frozen machine that something else resumed or
stopped (`settleFrozen`). The record's `PoweredDown` field, written before a
confirmed power-down on the sandbox's own request and left by a stop, makes the
next start hand over the wakes even when it finds the machine running in the
boot it slept in; the state poll's resume of such a machine, paused with no
freeze recorded, leaves it for the wake's start. See `pool-agent/DESIGN.md`,
machine runtime, and ADR 26-11-21-395.

## Managed skills

The runtime reads desired skills as the hosting pool and includes a
snapshot in runtime config for agents that advertise support. It checks
the latest revision at boot, resume and during convergence. A conditional
revision read keeps unchanged snapshots out of recurring response bodies.
The sandbox's applied skills revision drives retries independently of the
runtime-config revision.

If a capability probe or intent read fails during boot or resume, the pool
delivers base runtime config and retries intent through status convergence.
During that outage a session can start with the previously installed skills.
