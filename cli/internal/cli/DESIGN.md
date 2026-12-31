# Command adapters

This package wires Cobra, server-specific clients and the console's
[DataSource](../tui/DESIGN.md). Shared creation and delivery decisions belong
in [sandboxcreate](../sandboxcreate/DESIGN.md). See the [CLI design](../../DESIGN.md)
for transport, server selection and local state.

## Requests and progress

Keep the selected App and project through an operation. When a response fails
to decode, ask the server that answered about its version. Preserve structured
API problems through `sandboxcreate.ResponseError` so machine consumers can
distinguish a refusal from a transport failure.

Different streams answer different questions. Request progress describes
an outstanding operation, provisioning logs come from the box, and the
project event stream invalidates cached state. A quiet connection may need
a deadline even when a productive operation can take arbitrarily long.
`idleReader` is shared by read paths. A copy also needs upload progress to
reset its timeout.

The console's event follower marks boxes for another read. A slow listing can
finish after a newer mutation or delete. Retaining a mark across that race
lets the next read converge on the server's answer.

## Credentials and edits

A policy supplied by the operator for a binding is resolved by the client.
For a box's credential request, show what the server resolved, grouped by
document digest. A role name and description are supplied by the requester.
They cannot establish what the person is granting. Use and delegation are
independent parts, and a decision about one can leave the other intact.

A harness edit carries the revision the editor opened. Reading a new revision
at save time would silently overwrite a concurrent edit. Inline runs and the
console share the launch sign-in question. After sign-in, recheck the
harness that the create will actually use.

## Local API and reference

[API serving](api_serve.go) lets a local HTTP program reach registered servers
through this client's transports. The selected server determines outbound
credentials. A TCP listener needs browser-origin and Host checks even on
loopback. A local socket needs user-only permissions.

[Reference export](reference.go) inspects visible commands, aliases and flags
on the same tree as interactive help. It must avoid callbacks that read user
state, start a server or execute a command.
