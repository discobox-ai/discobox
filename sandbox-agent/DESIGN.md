# Sandbox agent

The agent runs inside the sandbox. It serves the [sandbox API](../api/openapi/sandbox.yaml)
using [generated handlers](../api/sandboxgen). The pool controls placement,
power and delivery. The agent resolves identities, materializes sources and
starts workloads in the guest's own namespace. It authenticates signed
requests against the local project and sandbox identity.

## Runtime Rules

```mermaid
flowchart TD
    pool["Pool runtime"] -->|"runtime document"| intake["Intake"]
    intake -->|"proxy and trust material"| provision["Feature provisioning"]
    intake --> sources["Source convergence"]
    sources -->|"project layer"| pool
    pool -->|"settled delivery"| intake
    provision -->|"blocking readiness"| launch["Terminal launch"]
    intake -->|"source readiness"| launch
    provision -->|"feature requirements"| services["Declared services"]
```

The agent can answer requests before the workspace is usable. Boot consumes
the static bootstrap. [Intake](intake/intake.go) restores runtime material
only for its recorded owner. It applies changes, reloads in-memory readers
and starts affected units before signaling readiness. While waiting for a
fresh pool document, the agent withholds its restored revision so the pool
will redeliver.

[Provisioning](provision/DESIGN.md) separates blocking readiness from the
end of background work. Services can name feature dependencies. An omitted
or empty list waits for the full run. Reprovisioning can install new image
declarations, so discovery must run again. [Monitors](monitors/DESIGN.md)
also wait for full provisioning. The [desktop](desktop/DESIGN.md) uses
socket activation and declares its port without probing it.

## Sources and files

[Source convergence](sourceconverge/converge.go) runs Git as the checkout
owner. Initial delivery clones and materializes a workspace once. Later
passes repair its origin without discarding work. Materialization alone
does not signal readiness. The pool first settles the project layer and
confirms delivery. Repository discovery uses the source root even when
the default working directory is a subdirectory.

An explicit work-source reset fetches and verifies the requested commit.
The agent journals the revision before changing the tracked tree. A known
index-lock refusal is retryable. An ambiguous interruption requires new
intent because repeating the reset could erase edits made since the attempt.

The files helper runs as the default user. [Copy archives](../pkg/copyarchive/DESIGN.md)
support incremental publication and differ from durable sandbox restore.
The agent also serves Git against the live checkout. The pool owns the
separate cached origin.

## A macOS Sandbox

The macOS root volume is read-only. The template uses `synthetic.conf`
to expose writable `/workspace` and `/run` on the data volume. The launch
daemon needs `/run/discobox`. Keep the [default workspace](../pkg/sandboxpath/sandboxpath.go)
consistent with the CLI and pool so sources land where the agent expects.

## Supervision

[Exec management](execs/manager.go) separates durable exec identity from
each run and its live terminal. Linux uses systemd units. Other platforms
use the agent's supervisor. A shim can continue through an agent restart.
An unsuccessful status query leaves the last observation intact.
`Loaded` on a successful lookup distinguishes a missing unit from an
unreachable manager. Misclassifying a live run as lost can trigger a second
launch.

A ready Rex feature can handle terminal runs. The terminal service waits
for provisioning within a bound. Interactive exec and SSH sessions can use
a shim while the feature is pending. Pipe execs stay on shims.

### Restore

A restarted Rex server can restore eligible harness terminals. The agent
holds new activity while reclaiming their shells through login hooks,
reconstructing the run environment and choosing the resume command.
Root users and shells without a supported hook cannot use that path.
Ordinary shell and tool sessions have different lifetimes.

### Attach

Shim attaches share a host stream. On Rex each attach has its own data
connection because the initial data includes terminal state. Repainting one
client replaces its connection without repainting other clients. A run's
attaches share [resume state](../pkg/execstream/resume/DESIGN.md).
Restoring a program and reconnecting a client are separate operations.

## Harness runner and launch gate

On Linux the terminal service launches the harness through
[discobox-primary-run](features/core/discobox-primary-run). The primary
can run an executable pre-harness hook contained in the checkout on the
same PTY. A failed hook leaves the shell available. An attach to an existing
terminal does not repeat the hook. Long interactive preparation runs
outside the readiness lock.

Managed skill publication serializes with terminal launch. A journal
protects moves that shadow or restore existing entries, including symlinks.
The applied skills revision travels independently of the runtime revision.
Status can return the last inventory while publication holds the lock.

## Harness credential documents

[Harness declarations](../pkg/harnesscred/DESIGN.md) identify typed secret
leaves. Legacy bootstraps may carry the declaration under `saveBack`.
Reading that declaration does not authorize capture or uploading home files.

Render current sentinels into declared login locations. Preserve unrelated
user logins and use agent-owned sentinel history to recognize stale entries.
The user's copy of that history cannot authorize deleting a login.

### Execution secret environment

Each launch merges eligible sentinels and raw-file paths before explicit
overrides. File-only harness credentials and displaced variables are
excluded from automatic export. A raw environment binding passes a file
reference to the launch path, which reads the value for the child without
putting it into the durable exec record. Existing processes retain their
inherited environment.

## Machine system DNS

When the bootstrap requests DNS takeover, the stub saves the provider
resolver and its symlink before replacing the system resolver. Bridges use
that record to reach the pool independently of the stub. Even after the
stub yields to repeated provider changes, it must keep updating the saved
resolver. Docker supplies DNS at container creation instead.

The [pool proxy](../proxy/DESIGN.md) identifies bridge traffic by client
certificate. Managed builds use the [pool builder](../pool-agent/DESIGN.md#pool-shared-builds).
Local Docker activation depends on a separate [configuration prerequisite](provision/DESIGN.md#daemon-configuration).

## Resource reporting and idle stop

The agent reports cumulative counters. The pool computes rates. Linux
workload limits reserve capacity for the agent and supporting services.
Observation and power-off use platform implementations behind one API.

Attached clients and file writes hold the sandbox awake. Passive reads
must allow it to idle. Once the pool has assumed power control, the guest
reports idle, sleep and wake intent for confirmation instead of acting on
its own.
