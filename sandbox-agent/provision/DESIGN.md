# Feature provisioning

[Provisionspec](../../pkg/provisionspec) defines the plan and status formats.
The runner applies features from the ordered bundle trees. Boot wiring
prepares the account and environment. Full provisioning resolves dependency
order, adoption and opt-outs, then runs blocking work before background work.
Agent startup units must be available before any feature can run, so they
belong to the agent layer.

## Readiness and recovery

A feature required for readiness brings its dependencies into blocking work.
A deferred step also defers the subsequent steps in that feature. Failed
steps block their dependants while independent features can continue.
`Tracker` publishes the resulting status and owns reruns. A caller cancelling
its readiness wait leaves the run active.

A command can launch after blocking readiness. A service with named feature
requirements waits for those features, including asynchronous ones. A
service without an explicit list waits for the complete run. This distinction
matters when adding a service that invokes a tool installed late in boot.

Successful step records live on the root filesystem. Digests include inputs
and placement. Checks detect drift even on a matching digest. Package steps
also inspect local package state. Serialize apt work, including recovery
of interrupted configuration, across features.

A snapshot leaves machine-specific steps and the work that depends on them
unrecorded. The real sandbox performs that work on boot. Keep the snapshot
choice separate from the digest of what a step does.

## Where a feature installs

An adoption probe selects a usable existing tool. Once an install step has
succeeded, future runs manage that copy. Record the selected executable for
later steps so PATH changes cannot silently select another one.

Install into a controlled prefix without following another user's links.
Use core's `link-command` for managed command links. It moves foreign files
aside so they can be recovered. Check both the installed tool and the
effective link on subsequent runs. Agent bootstrapping and command
personalities have separate linking paths.

## Daemon configuration

A socket can activate Docker before its asynchronous feature finishes.
The agent layer therefore orders Docker and containerd after a configuration
prerequisite. Full intake publishes a boot-local plan after preparing the
bundle and network trust. A missing plan must wait or fail, since it cannot
prove a feature is off.

The prerequisite and normal runner share selected configuration steps,
records and a process-safe lock. Validate even inherited snapshot contents.
The prerequisite cannot start a daemon or await general readiness without
risking a cycle. Ordinary provisioning handles pending restarts after the
lock is released. Docker command dispatch also waits for feature readiness.
