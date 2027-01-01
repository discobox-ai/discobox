# 26-12-29-800 — A server that does not listen on iroh sets `DISCOBOX_ADDRESS` to `discobox:///<box ID>`

- **Status**: Proposed
- **Date**: 2026-12-29
- **Supersedes in part**: [26-11-03-113](26-11-03-113-a-discobox-uri-names-a-box-and-the-console-opens-one-clicked-in-a-pane.md),
  for boxes created by a server that does not listen on iroh. The replaced
  parts are §1's "`DISCOBOX_ADDRESS` keeps the peer-ID form" and the
  consequence that "`DISCOBOX_ADDRESS` stays the full form". The rest of that
  ADR stands.
- **Issue**: #2959

## Context

`DISCOBOX_ADDRESS` holds a box's own address. The box skill tells agents to end
every GitHub post with it, so that a reader can find the box that wrote the
post.

The server sets the variable when it creates a box, and only if the server
listens on iroh (`server/internal/server/router.go`,
`createOptionsFromSandbox` in
`server/internal/resources/sandboxes/reconciler.go`). The value is
`discobox://<server peer ID>/<box ID>`. A client reaches a peer ID over iroh
and no other way (ADR 0116 §1), so a server without iroh sets nothing. Agents
in its boxes post with an empty footer, and nobody can tell which box wrote the
post.

ADR 26-11-03-113 added a second form, `discobox:///<box ID>`. It names a box on
the reader's own server. The CLI and the console both read it. That ADR kept
the variable in the form with the peer ID, because `discobox:///<box ID>` does
not say which server the box is on. It did not discuss servers that have no
address to give.

## Decision

### 1. Every new box has an address

| The server that creates the box | `DISCOBOX_ADDRESS` |
| --- | --- |
| listens on iroh | `discobox://<server peer ID>/<box ID>`, as today |
| does not listen on iroh | `discobox:///<box ID>` |

The pool and its provider make no difference. In both rows, the server's value
replaces one that the caller set, as it does today on a server with iroh.

The owner chose this on 2026-12-29, on #2959.

### 2. A reader on another server uses the box ID

`discobox:///<box ID>` keeps the meaning ADR 26-11-03-113 §2 gives it. A CLI
command looks for the box on the reader's primary server only. If the box is on
another server, the command says the primary has no such box.

The address still contains the full box ID, and no two boxes share one. A
reader who has registered the box's server can run `discobox attach <box ID>`,
which searches every registered server. A reader who has not registered it must
ask which server the box is on.

The CLI does not start searching other servers for `discobox:///<box ID>`.
ADR 26-11-03-113 rejected that search, and this ADR does not change it.

### 3. A box keeps the address it was created with

A container's environment is fixed when the container is built. If a server
starts listening on iroh later, its existing boxes keep `discobox:///<box ID>`.
They get the form with the peer ID only when something else rebuilds their
container. The server does not rebuild a box to change its address, because a
rebuild would interrupt the work in the box.

The old value stays correct after the change. The box is still on the same
server, and the address still names it there.

Boxes created before this decision ships, with no address, also stay as they
are until something rebuilds them.

### 4. The text that promises the full form changes with the code

The change that implements §1 also corrects these:

- The box skill, `sandbox-agent/features/core/skills/discobox/SKILL.md`, calls
  `$DISCOBOX_ADDRESS` the full form "with its server, for a link that leaves
  the server". It must describe both forms, and tell an agent that
  `discobox:///<box ID>` does not name the server. The footer rule stays: use
  the value as it is, and leave the footer off only when the variable is unset.
- The comments on `EnvSandboxAddress` in `pkg/endpoint/sandboxaddr.go` and on
  `WithServerPeerID` in the sandboxes reconciler say that a server without iroh
  sets no address.
- "The Sandbox's Own Address" in
  `server/internal/resources/sandboxes/DESIGN.md` says the same.

## Alternatives rejected

- **Keep the rule, and make the affected server listen on iroh.** This needs no
  code. Any other server without iroh would still create boxes with no address,
  and listening on iroh is optional (ADR 0117 §1). A footer should not depend
  on it.
- **Use the peer ID even when the server does not listen on iroh.** Every
  server has a peer ID, and the console could match it to a server it lists.
  But a peer ID in an address tells a client to connect over iroh. `discobox
  attach` would try that and fail, even for a reader who has registered the
  server by its http address. ADR 0117 §1 keeps such an ID from being handed
  out as an address for this reason.
- **Use the server's http address or socket.** A server knows what it listens
  on, which can be a Unix socket, a loopback address, or a port behind a proxy.
  It does not know the address that a reader elsewhere would use.
- **Leave the variable unset, and have the skill build the footer from the box
  ID in `sandbox.json`.** The skill, the manager's tools, and every other
  reader of the variable would each need the same second rule.

## Consequences

- A post from any new box names the box that wrote it.
- A footer in the form `discobox:///<box ID>` does not say which server the box
  is on. Someone who uses several servers may need the second step in §2.
- `DISCOBOX_ADDRESS` no longer implies that the server can be reached over
  iroh. A program that needs the server's address must check whether the value
  names one (`SandboxAddress.Local` in `pkg/endpoint`).
- The CLI's check for "you are already in this discobox" needs no change. It
  already accepts an own address that names no server (`certainSandboxID` in
  `cli/internal/cli/attach.go`).
