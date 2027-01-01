# 26-12-02-780 — The desktop asks for a token the sandbox makes, and forwarding stays as it is

- **Status**: Accepted (the control plane no longer keeps the token, since
  [26-12-31-025](26-12-31-025-a-sandboxs-periodic-reports-live-in-tables-of-their-own.md) §6 removed the inventory)
- **Date**: 2026-12-02
  Decided by the owner on [#1582](https://github.com/discobox-ai/discobox/issues/1582),
  2026-12-02, and recorded with its implementation.
- **Issue**: [#1582](https://github.com/discobox-ai/discobox/issues/1582)
- **Relates to**: [0049](0049-forwarded-ports-are-bound-near-their-number-and-held.md)
  (the forward), [26-09-05-409](26-09-05-409-an-image-declares-services-in-the-format-a-repository-does.md)
  (the desktop's declaration). Both stand.

## Context

An attached console forwards every port a box serves to the loopback of the
machine it runs on, for as long as the attach lasts. The desktop
(`ai.discobox.desktop`, 6900) is one of them, and it had no authentication. It
is a shell in the box: any program on that machine, or a browser page through
DNS rebinding, could open it. #1582 found three workers' desktops open this
way for 21 hours.

## Decision

1. **Forwarding stays as it is.** Ports opening on attach is how the console
   works, and the desktop is forwarded with the rest.
2. **The desktop itself asks for a token.** The sandbox makes a random token
   each boot. The viewer refuses every request without it, trading the token
   in its link for a cookie.
3. **The services API reports it.** The token is `accessToken` on the image's
   own desktop declaration in the service listing. The console and
   `discobox proxy` read it there and put it in the link they offer.

## Alternatives rejected

- **No forward of the desktop until someone opens it.** It closes the window
  only until the desktop is first used, and then the port is as open as
  before. It would also make the desktop unlike every other forwarded port.
- **Both: forwarded on demand and token-gated.** The token alone closes the
  hole. On-demand binding adds a second path through the console's forward
  for no further protection.
- **Auth in the client's forward** (a proxy in the CLI checking a token it
  made). It protects only the console's forward, not `discobox proxy`'s or
  any other way to the port, and makes the forwarder speak HTTP.

## Consequences

- The token is readable by an `exec:read` caller and rides the box's
  inventory, so the control plane keeps the last one it saw. Using it takes
  the desktop's port, which a caller reaches only through the box's TCP
  tunnel (`tcp:connect`) or the server's HTTP proxy to its ports
  (`sandbox:http`, which a lead box also holds on its children). Either
  caller could open the desktop with no token before, so reading the token
  gives nothing a caller who can reach the port did not have. The kept copy
  dies with the boot.
- A box whose agent predates the token reports none, and its desktop still
  opens without one. Clients link it without a token.
- The desktop stack's own listeners behind the viewer (5900, 6000, 6080,
  6081) are never reported, so no forward opens a way round the token. A
  program of the box's own on one of those numbers is not listed either.
