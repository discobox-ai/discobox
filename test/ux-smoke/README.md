# Docker UX smoke

`nix develop -c go tool task ci:ux-smoke` is the required Linux CI lane. It
tests three flows. The first is send, then send-key, then wait, then capture,
including the timeout exit code 124. The second is harness reset. The third
is adoption that a sandbox requests, with the person approving or denying it,
and the release. Missing prerequisites and failed cases fail the
job; there are no opt-in gates or skipped cases. It needs a Docker daemon.

With a box running, the runner also stops the control plane until the pool has
failed a heartbeat, waiting up to 90 seconds: a beat with no control-plane
channel fails only at its 15-second report timeout, so the first failed one
comes up to about 45 seconds after the stop. It then starts the control plane
on the same database. It requires the pool to report fresh ready health within
120 seconds, after the server's own health
has settled (ready, no pool still upgrading), whose wait it prints as its own
`TIME` line, with the same agent invocation
and terminal, and checks service and exec access. The following terminal flow
drives send and capture through that recovered pool. Artifacts retain the agent
binary digest, invocation identity, pool status and journal across the restart.

The runner builds the CLI, server, sandbox base and OCI bundles from this
checkout. `test/cli-e2e/ci.py` imports the runner for the same boot, under its
own directory (`UX_SMOKE_NAME`) and with the real `shell` bundle. Each run has its own image tag, database, directories,
port and socket under `build/ux-smoke/<run>`. It never joins `task dev` or
uses the enclosing box's API identity. OCI builds use the host builder with
the containerd image store, or a run-owned fallback builder on classic Docker.
The selected builder is bootstrapped before concurrent builds connect, so a
new fallback container must have a ready BuildKit socket first. On failure its
container state and daemon logs are retained before the builder is removed.
The synthetic shell harness ships a JSON settings file and declares an
optional token. It needs no login and no external credential. The run checks
that a plain reset keeps a file override, and that a new box receives the
override beside the bundle's settings file. It then checks that
`reset --include-overrides` removes the override.

Bootstrap runs at most three builds concurrently, with both host binaries built
in one Go invocation. It keeps the existing Go/BuildKit caches and performs a
fresh bootstrap on every run. The terminal box also serves as the adoption
requester; three boxes retain every flow and the distinct creator assertion.
Build, flow and cleanup timings are printed in CI, and command durations remain
in the logs. Concurrent builds have separate logs and are joined before cleanup.
Image builds use plain BuildKit output. On a command timeout the runner kills
its process group and prints the log tails along with any apt mirror list
captured earlier in the build.

Every command and readiness wait is bounded; Taskfile bounds the whole run to
25 minutes and passes that bound to the runner (`UX_SMOKE_LIMIT`, in seconds).
The sandbox base image's build gets what is left of it less five minutes, the
time the boot, flows and teardown after it need, rather than a fixed limit: a
slow mirror has the time to be retried on another one, and a build that still
runs out times out in the runner, with its log tails and mirror list, before
the run's bound stops it. Before teardown it records screens, container logs and system journals. The runner
purges its boxes, unsets its default pool, deletes its pools and removes its
builder and base image tag. If purge returns the specific 409 promising a
background retry, cleanup observes the sandbox for up to 60 seconds until GET
returns 404, without resending purge. It retains the pending sandbox state and
error in `*-purge.json`; a timeout or any other purge/observation error still
fails cleanup. Pool removal waits for this observation. Its fallback uses only pool IDs from its private
database, including a pool seeded during failed bootstrap. Diagnostic collection
is best effort: failures are printed and retained in
`diagnostic-errors.log`, and collection continues for the other containers.
Teardown errors fail an otherwise successful run and remain in
`cleanup-errors.log`; they do not replace an existing smoke failure. On
failure, CI retains the command, server, and pool logs and the screen
captures for seven days. Build archives and binaries are removed rather than
uploaded.
