# Request identity and authorization

The same [middleware](middleware.go) serves generated and hand-wired routes.
An authenticator establishes the principal. An authorizer decides whether
that principal may act on this specific route. Both chains stop at the first
decision. Declining to handle a request passes it to a later rule, so an
applicable but invalid credential or forbidden action must return an error.

## Authentication

Pool and sandbox credentials and carrier isolation precede an OIDC bearer.
Consume or reject the bearer before considering the enrolled iroh peer or
single-user fallback. With `authRequired` the default user fallback is absent.
Keep only identity and authorization metadata in context.

[Pool-agent request tokens](poolagent/DESIGN.md) travel in the other direction.
The server owns the issuer key. Workloads retain their own private keys.
A request's path must agree with the authenticated pool, even on a connection
opened through its control-plane channel.

Public routes support discovery and startup. SSH discovery publishes the
host key. The [SSH connection](../sshd/DESIGN.md) requires operator access
and then its own SSH authentication.

## People

A people issuer maps issuer and subject to a person. Project membership
assigns a role. [PersonRoutes](person.go) is the explicit route policy for
people, including creator checks and operator-only host operations. Services
enforce body-dependent restrictions and redact private data. Workload rules
and sandbox delegation use separate policies. See [issuer setup](../resources/oidc/DESIGN.md).

## Held requests

Revocation must reach already open streams. Peer holds begin after identity
is known. Person holds need the authorization result. [Holds](holds.go)
rechecks live access on notification and periodically, including changes
committed on another server. A confirmed denial ends the affected requests.
A temporary failure to recheck does not revoke all active connections.
A person's token expiry still bounds access.
