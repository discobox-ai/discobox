# Console design

The console is a Bubble Tea model with a list, prompt, workspaces and
overlays. It defines the [data source](data.go) the CLI implements. Put
rendering, focus and interaction here. Share server calls with the
[command adapters](../cli/DESIGN.md) and use [sandboxcreate](../sandboxcreate/DESIGN.md)
for decisions that must agree across launch paths.

## State and work

`Update` owns transitions. Return commands for blocking work and feed their
results back as messages. Commands in a batch can finish in either order.
Install a wait dialog or progress state before returning its command.
Associate results with the operation, server and object that requested
them. A slow answer can arrive after a user switched servers, dismissed a
dialog or started another operation.

The listing combines independent server snapshots. A server that has yet
to answer, an unreachable one and a successful empty listing have different
meanings. Preserve the server on every action, including commands launched
from a palette snapshot. A summary row can lack details such as ports.
The focused box gets a fresh read while other boxes follow events.
[Server changes](server.go) invalidate configuration data tied to the
previous selection.

## Workspace lifetime

The [workspace tree](tree.go) and full list share navigation and filtering.
Selection follows a box through list changes. Switching workspaces can park
a live attachment. Keep pane state and background work with its workspace
so a parked box can continue to receive output, forward ports and push
commits. Resolve delayed messages against [held panes](pane.go), including
ones off screen. Closing a workspace has different cleanup obligations from
parking it.

[termpane](../../../termpane/DESIGN.md) owns terminal emulation, input
encoding and the terminal grid. The console owns the surrounding UI, layout
and which pane or control has focus. Compute hit regions while drawing so
mouse, hover and selection follow the same cell geometry. A full-window
overlay takes input before the tree or a pane translates coordinates.

## User decisions

The sandbox controls its pane and much of the text around it. Reserve
visible host-owned space for provenance and actions, including in bare
attach and without color. Keep links, pasted paths and suggested commands
as data until the user chooses an action.

Escape sandbox text when mapping it into the console model. `ProvisionLogs`
passes raw records through because the shared [provisioning renderer](../sandboxcreate/provisionstatus.go)
escapes the text when drawing it.

During provisioning, [the opening workspace](tree.go) remembers the widest
status line and row block separately. Shorter updates stay in place.
Reset both widths when a new wait starts.

A credential request can ask to use a secret, to delegate it or both.
Show the resolved routes and the binding changes for the actual choices.
Use [bindingplan](../../../pkg/bindingplan) for replacement effects.
Changing scope, lifetime or routes can invalidate a previous review.
A harness sign-in runs through the client. An edit inside the sandbox does
not become a saved login.

## Testing

[Driver tests](driver_test.go) run live commands inside `synctest.Test`.
The [simpler helpers](testsupport_test.go) can skip waits marked by
`listen` and timers set through `tick`. Use the driver for live attachments
so two listeners never compete for the same output. To inspect rendered
frames from `cli`, run `go test ./internal/tui -run '^TestFrames$' -v`.
