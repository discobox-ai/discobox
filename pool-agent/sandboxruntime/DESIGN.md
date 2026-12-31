# Sandbox runtime

The [pool agent](../DESIGN.md) delegates placement and power operations to
this package. The stored sandbox, its current workload and the sandbox
agent's readiness are separate facts. A missing container can leave a
recoverable tree, and a running machine may still need boot configuration.

## Machine agent endpoints

The runtime resolves endpoints in pool scope. A shared lookup has its own
deadline so cancellation of one waiter cannot abort another. Cache the
endpoint and driver credential in memory only. Refresh before expiry and
invalidate on lifecycle changes or failed dials.

A credentialed edge receives verified TLS over HTTP/1.1, the URL authority
and the driver-selected credential header. Authorization still carries the
sandbox agent token. The edge forwards HTTP, so reject this route for a
guest recorded as serving TLS. Direct guest TLS has its own compatibility
rules in [agenttls_test.go](agenttls_test.go).

## Machine freeze

A provider pause and an intentional suspension both look paused to the
driver. Persist `Frozen` before a requested freeze so status can distinguish
them. Reconcile it when an outside action resumes or stops the machine.
The separate `PoweredDown` record preserves wake delivery even if a start
finds the machine already running. Cover transitions in
[machinefreeze_test.go](machinefreeze_test.go) and [machinewake_test.go](machinewake_test.go).

## Runtime documents

Validate the harness credential declaration before publishing the manifest.
The sandbox agent materializes credential files and settings. Invalid
declarations must fail here to avoid treating them as ordinary literal files.

Managed skills have their own applied revision. Send them only to capable
agents and retry stale installations during convergence even if the base
runtime revision matches. A failed capability or intent read can leave a
new session using the previous skills while base delivery proceeds.
