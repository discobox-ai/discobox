# 26-12-07-469 — A running box can have an unreachable agent

- **Status**: Accepted; its unconfirmed idle stop (Decision, second paragraph)
  is superseded by [26-12-09-943](26-12-09-943-a-box-that-asked-to-power-down-is-put-down-without-its-agent.md)
- **Date**: 2026-12-07
- **Amends**: [ADR 0030 §2](0030-pool-agent-polls-and-pushes-sandbox-agent-status.md)
  and [ADR 26-10-16-337 §5](26-10-16-337-a-discobox-asks-to-sleep-and-names-when-to-wake.md)

## Context

In issue #2140 the pool continued to see a running machine for hours after
its sandbox agent stopped answering. The last successful status hid the
failure. An idle request already received by the control plane kept retrying
confirmation, and a repair retry only exposed its error in the jobs log.

## Decision

The pool reports three consecutive transport failures spanning at least 30
seconds on the sandbox status channel. A response from the agent breaks the
transport failure streak. A successful status clears the reported failure. Failure-only batches keep
ordinary status reports compatible with older servers. The pool clock orders
probes against one another and against power-state transitions.
The control plane preserves the last good status and displays the running
box as degraded with the latest reason.

A pool may finish a previously observed idle request for the current run
when a fresh confirmation under the power lock also fails at the transport
layer and the status poll has established sustained unreachability. A live
agent's refusal always wins. Sleep and exit still require confirmation.
The pool still requires confirmation if the last sample advertised a pending
wake. An unconfirmed idle stop preserves the wake already known to the server.
A wake created after the last sample may remain in the guest until next boot.

A guest known to have lost init receives repair guidance. Repair is explicit
because it rebuilds disposable guest state and a transport failure can also
be a partition. Machine provisioning records the classified failure so a
repeat start or restart can direct the user to repair before issuing power
operations. Archive and repair keep retrying unanswered teardowns and
expose the latest retry error while the same intent is pending.

## Consequences

A single missed probe leaves the display alone. A sustained partition can
complete a current idle request even when the guest still has clients.
Requiring confirmation in every case would leave dead guests running and
incurring costs indefinitely. Treating every failed probe as permission to
stop would let transient network failures interrupt healthy guests.

A CLI built before the new display state can reject a list or get response
containing a degraded box. Update the CLI alongside the server.
