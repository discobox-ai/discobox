# Auth Review Notes

- Keep credential parsing and validation in `internal/auth` authenticators, not in handlers or services.
- Authenticators should return `ok=false` only when they do not apply to the request; malformed credentials for an applicable route should return an error.
- Authorizers should return `ok=false` only when they do not apply to the request; denied access for an applicable route should return an error.
- Authorizers should assert what a route is, not what it is not. Avoid negative checks like "not a pool agent route" as authorization criteria because new or misspelled routes can be unintentionally allowed.
- One successful authorizer is sufficient to allow the request; order authorizers from most specific to broadest.
- Avoid authorization by exclusion. General authenticated authorization must use an explicit exact-path or path-prefix allow-list (`authenticatedAllowedPaths`).
- A new pool agent route must add its action to `poolRuntimeActions` in the same change. Unlisted routes are not pool routes and answer 403 to the real agent, which no service-level test notices; `TestEveryPoolRouteInTheContractIsAllowlisted` fails for any path under `/pool-agent/{poolId}/` in `server.yaml` that is not on it, so a route there that is not the pool agent's must be named as an exception in that test. Mark an action as taking a trailing resource ID only if it does; accepting one everywhere lets an unlisted subroute inherit pool access.
- Do not authorize from request-body fields. Use principal, method, path parameters, query parameters, headers, and resource ownership loaded from those attributes. There is no exception; do not add an unauthenticated registration route for a pool or a box — its maker enrolls its key over the channel it made it with (ADR 26-10-24-953 §4).
- Pool authentication must derive the principal's `PoolID` from the validated assertion, never from the URL or request body; the URL pool ID is only checked against it.
- Pool runtime operations must compare the authenticated pool principal's `PoolID` to the path `poolId` before updating state.
- Keep the request context limited to identity/authorization metadata; do not store mutable resource payloads or credentials in context.
- Preserve public-path bypass (`IsPublicPath`) only for `/healthz`,
  `/openapi.yaml`, `/docs`, `/docs/*`, `/ssh`, and `/ssh/connect`. `GET /ssh`
  (ADR 0024) serves the SSH endpoint discovery document — the advertised
  address and the server's SSH host *public* key, neither of which is a
  credential; publishing the key is the point, the same as a `known_hosts`
  line — and, like docs/openapi, it must be fetchable
  (`discobox admin ssh-config`) before any other credential exists.
  `/ssh/connect` carries an SSH connection over HTTP and needs no HTTP auth for
  the same reason the SSH TCP listener does not: SSH authenticates by public
  key inside its own protocol before any channel exists. Do not widen this list
  further without the same "must work pre-auth and reveals nothing sensitive,
  or authenticates in-band" justification.
- What a public path answers is held to the same bar as adding one. `/healthz`
  is read by anyone, before authentication, on every listener — pool carrier
  streams included — so it carries the server's own state and counts, never a
  project's resources: no pool or sandbox names, IDs, or error text (pool
  errors wrap provider and pool-agent responses). Detail goes to the log or an
  authenticated route (ADR 26-11-14-624 §2).
- A pool's carrier stream is held to its pool's routes only because the
  server's `connContext` sees a `*carrierhub.Conn` and tags it
  (`WithCarrierPool`); a connection it does not recognize is served untagged,
  and `CarrierPoolAuthenticator` steps aside. Anything that wraps the hub's
  listener or its connections — TLS, a limit, metrics — must keep
  `*carrierhub.Conn` visible to that type switch. Why: an untagged request from
  a pool's guest, a machine running other people's code, falls through to the
  default user with `ScopeAll` (ADR 26-10-30-875 §3);
  `TestAPoolsControlPlaneStreamReachesOnlyThatPoolsRoutes` drives a real hub to
  catch it.
- Default-project authorization and rewriting must agree on the project
  segment. Check that the escaped segment decodes to `default` before
  replacing it, and preserve the escaped suffix. A separator within that
  segment can otherwise change the authorized route during dispatch.
- Do not store pool private keys centrally: a workload's key lives with the workload, and only the issuer keys the control plane signs with live with it (`Credential Flows` in `DESIGN.md`).
- Prefer short-lived, audience- and scope-bound tokens. Token validation checks expiry, audience and scope, resource ownership, and revocation where applicable.
- Do not issue a credential nothing verifies. A key or token added without its verifier in the same change is a second trust root that nobody checks.
- A viewer's or member's peer is answered by `PeerRoleAuthorizer`'s route
  table alone (ADR 26-12-09-609 §3); a route it does not list is refused. A
  new route a member should use on its own box goes in that table with
  `own: true`, or the member is refused it; a new secret, approval, provider
  or server route goes nowhere near it. A new field on a sandbox create a
  member may set, at any depth, goes in `sandboxes/member.go`'s shape
  (`memberCreate`), or `TestMemberCreateShapeClassifiesEveryField` fails.
- An authorizer that admits by membership or by being authenticated refuses
  a `Limited()` principal itself, as `ProjectAuthorizer` and
  `AuthenticatedAuthorizer` do: being after `PeerRoleAuthorizer` in
  `Authorizers` is not enough, since a reorder would make every viewer its
  project's admin.
- A principal admitted by a route list must also hold the agent scopes those
  routes ask for (`PeerRoleScopes`): the sandboxes service checks them again
  when it acquires the box's client, and an authorizer test that ends in a
  stub handler cannot see that check.
- An enrollment is read after `authorized_ids` (`irohd.Admission`), and a
  file peer is the operator whatever its row says. Anything that writes a
  narrower enrollment must keep refusing a file ID, or the row is listed and
  never applied. When two trust layers can grant one identity different
  principals, the one an operator sees must be the one that applies.
