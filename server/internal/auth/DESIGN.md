# Auth Design

`internal/auth` owns request authentication, request authorization, and the
request principal context used by server packages. Credential helpers live in
subpackages (see [Subpackages](#subpackages)).

## Pipeline

HTTP requests pass through auth in two explicit phases before generated handlers,
with a request an iroh peer was authenticated as held for that peer between them:

```mermaid
flowchart LR
    req[HTTP request] --> authn[Authentication chain]
    authn --> ctx[Principal in context]
    ctx --> hold[Held for its iroh peer]
    hold --> authz[Authorization chain]
    authz --> handler[Generated/hand-wired handler]
    handler --> service[Service]
```

`internal/server`'s `NewApp` installs them as chi middleware on the one router
that serves every listener, in this order:

- `Authentication(SandboxForwardAuthenticator, PoolAuthenticator, CarrierPoolAuthenticator, DiscobotAuthenticator, IrohPeerAuthenticator, DefaultUserAuthenticator)`,
  with `DefaultUserAuthenticator` left out when `authRequired` is set
- `HoldIrohPeerRequests`, after authentication because it reads the
  principal: a request authenticated as an enrolled iroh peer is served with a
  context the admission gate ends once that peer is revoked
- `Authorization(SandboxRoleAuthorizer, PeerRoleAuthorizer, ProjectAuthorizer, PoolRouteAuthorizer, SSHConnectAuthorizer, AuthenticatedAuthorizer)`,
  the list `Authorizers` returns, so the router and the authorization tests
  run one chain

Paths matched by `IsPublicPath` bypass both phases: `/healthz`,
`/openapi.yaml`, `/docs`, `/docs/*`, and `/ssh` (the SSH endpoint discovery
document, only the host's public key).

`/ssh/connect`, SSH carried over HTTP, is not public: it passes both phases
like any route, and `SSHConnectAuthorizer` admits it only for the default
user (`DirectUser`) — the CLI, its one client, directly or as an iroh peer
enrolled on the whole server. A pool agent, a sandbox, an asserted person, or
a peer enrolled in a project is refused, and with `authRequired` only the CLI over iroh reaches
SSH. Past that gate `internal/sshd`'s SSH
control-plane ingress (ADR 0024) does not use `Authentication`/`Authorization`
again: identity is decided during the SSH key exchange. Its `PublicKeyCallback`
records the matched grant in `ssh.Permissions`; after the handshake it builds
an `auth.Principal` from that grant and carries it via `WithPrincipal` on the
connection's context — a transport-specific authenticator. See
[`internal/sshd/DESIGN.md`](../sshd/DESIGN.md).

## Authentication

`Authentication` runs authenticators in order. The first authenticator that
returns `ok=true` wins and writes a `Principal` into the request context.
Returning `ok=false` means "not applicable" and allows the next authenticator to
try. Returning an error rejects the request with 401. If none applies, the
request is rejected with 401.

Current authenticators:

- `SandboxForwardAuthenticator` applies to a request naming a forwarded
  sandbox (`poolauth.ForwardedSandboxHeader`): a sandbox's own call to the
  discobox API, which the pool hosting it forwarded from the reserved host
  ([ADR 0140](../../../docs/adr/0140-a-discobox-reaches-the-discobox-api-through-its-pool-with-a-fixed-role.md)
  §3). It takes the pool's word for which sandbox is calling, and checks what
  makes that word good: the pool named by `poolauth.ForwardingPoolHeader` is
  not revoked, its bearer assertion verifies against that pool's key and
  carries `poolauth.ScopeSandboxForward`, and the sandbox is one the control
  plane placed on that pool. The principal is `PrincipalTypeSandbox`, with the
  sandbox, its project, its pool, and as `UserID` the user who created it. It
  runs first and **fails rather than stepping aside** once a request names a
  forwarded sandbox: the authenticator after the next answers every request as
  the default user.
- `PoolAuthenticator` applies only to pool agent runtime routes:
  `/pool-agent/{poolId}/{action}` where `action` is in the `poolRuntimeActions`
  allow-list, plus trailing segments only for an action that takes them, and
  no more than it takes: a resource ID for one addressing a resource, and the
  OCI-distribution-shaped paths of the asset API under `assets`
  ([ADR 26-10-16-423](../../../docs/adr/26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md)
  §13). Unlisted routes are not pool routes, so they fail closed; add the action
  in the same change that adds the route. On an applicable route it requires a
  bearer PASETO assertion, loads the route pool, rejects a revoked pool or
  unsupported key type, verifies the assertion with the pool's stored Ed25519
  public key, and requires the signed `project_id` and `pool_id` claims to
  match the route pool. The principal carries the signed `PoolID` and
  `Scopes`. It must not trust the URL or body alone for pool identity.
- `CarrierPoolAuthenticator` applies to every request on a pool's
  control-plane stream: a connection the carrier hub served, which the
  server's `ConnContext` tags with its pool (`WithCarrierPool`), whether a
  local guest's (wslc, vz) or a remote pool's channel
  ([ADR 26-10-30-875](../../../docs/adr/26-10-30-875-a-remote-pool-reaches-its-control-plane-over-a-channel-the-server-opens.md)
  §3). The two authenticators before it also hold such a request to its
  stream's pool — an assertion or a forwarded call for another pool is a
  401 — and this one refuses, with 401, whatever neither claimed. Nothing
  after it may answer: the iroh peer's and the default user's principal is
  the operator's, and a pool machine runs other people's code. Public paths
  still answer, since they bypass both phases.
- `DiscobotAuthenticator` applies to a request carrying a discobot assertion
  (`discobot.AssertionHeader`): discobot, the team-facing control plane in
  front of this server, vouching for the person the request is for
  ([ADR 26-10-07-005](../../../docs/adr/26-10-07-005-discobot-asserts-who-a-person-is-and-discobox-keeps-no-users.md)
  §2). discobox keeps no users of its own: the assertion is a PASETO
  v4.public token verified against discobot's configured public key
  (`discobotPublicKey`), issued by `discobot` for `discobox`, expiring within
  five minutes. The principal is `PrincipalTypeUser` with the asserted
  person as `UserID`, the signed project as `ProjectID`, `Issuer` `discobot`,
  and `ScopeAll` within that project. Like the sandbox authenticator it
  **fails rather than stepping aside** once a request carries an assertion,
  and a server not configured with the key refuses every assertion.
- `IrohPeerAuthenticator` applies to a request on an iroh stream, when
  nothing before it claimed the request. The iroh listener tags each stream
  with the enrolled identity its peer proved at admission
  (`endpoint.IrohPeerConn`, read in the server's `ConnContext`: the
  certificate's identity for a client that dialed with an ephemeral key, ADR
  0104), and this checks that identity against the enrollments
  (`irohd.Admission`) again on every request, so a revoked peer is refused on
  its next request rather than its next connection. `HoldIrohPeerRequests`,
  right after authentication, serves each request authenticated as a peer
  with a context the gate cancels once that peer is refused, so what it
  already holds open (an event stream, an attach, a tunnel) ends as well. A
  request another authenticator claimed on the same stream is not held. A
  peer no longer enrolled is a 401, never passed on to the default user. The
  principal is what the
  enrollment names
  ([ADR 26-12-09-609](../../../docs/adr/26-12-09-609-an-enrolled-peer-acts-as-a-named-user-in-one-project-with-a-role.md)
  §2), with `Principal.IrohPeer` naming the peer:
  - a peer enrolled on the whole server (always an admin, and what an
    `authorized_ids` entry and every enrollment from before roles is) is the
    operator's own client and acts as the default user with `ScopeAll` (ADR
    0095 §1);
  - a peer enrolled in a project acts as `peer:<user>` (`model.Peer.UserID`)
    with `ProjectID` its project and `Role` its role, holding `ScopeAll` only
    as an admin. That user ID is what `createdByUserId`, a request's
    `decidedBy` and a binding's actor record.

  A row whose role, user and project do not go together is a 401, never read
  as the operator's.
- `DefaultUserAuthenticator` authenticates every other request as the
  configured default user with `ScopeAll`, in the current single-user server
  mode. With `authRequired` (ADR 26-10-07-005) it is not in the chain at all,
  on any listener: a request is discobot's, an enrolled iroh peer's, a pool
  agent's, or a sandbox's, or it is a 401. That is configuration, not
  transport — over local IPC or HTTP the CLI is refused like anything else;
  over iroh it is its enrolled peer. The public paths still answer.

## Authorization

`Authorization` runs authorizers in order. The first authorizer that returns
`ok=true` lets the request through. Returning `ok=false` means "not applicable"
and allows the next authorizer to try. Returning an error rejects the request
with the error's `StatusCode()` if it has one, 404 for `store.ErrNotFound`, and
403 otherwise. If none applies, the request is rejected with 403.

Current authorizers:

- `SandboxRoleAuthorizer` answers every request a sandbox principal makes, and
  only those: it allows the routes of the sandbox role (`sandboxRole`) in the
  sandbox's own project, resolving `default` to it, and refuses everything
  else — including the any-authenticated routes below, which is why it runs
  first. A sandbox whose `DiscoboxAPI` is off is refused every ordinary route
  (`authorizeDiscoboxAPI`): the pool forwards any sandbox's call to the API's
  host and does not read the flag, so the control plane is where one without
  it is turned away, told to ask a person with `discobox api-access request`
  (the one set of routes it keeps)
  ([ADR 26-10-27-880](../../../docs/adr/26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md)
  §9). The routes
  [ADR 26-10-14-320](../../../docs/adr/26-10-14-320-a-discobox-acts-on-any-discobox-in-its-project-and-the-judge-decides-which.md)
  §3 added to the role stay under ADR 26-10-27-880 §9; only their reach
  changed, from any discobox in the project to the discoboxes the caller
  leads. It is decided by the route; no grant is read
  ([ADR 0140](../../../docs/adr/0140-a-discobox-reaches-the-discobox-api-through-its-pool-with-a-fixed-role.md)
  §4). The role is:
  - discobox create and list, and the project's sandbox event stream, whole
    as the list is
    ([ADR 26-11-01-560](../../../docs/adr/26-11-01-560-discobox-box-watches-other-boxes-through-the-sandbox-event-stream.md)
    §1) but for the refused credentials, which its stream leaves out
    ([ADR 26-12-02-358](../../../docs/adr/26-12-02-358-the-sandbox-event-stream-carries-what-raises-a-console-band.md)
    §3); on a discobox the caller leads: get;
    source delivery — the pin and the push into its `git-origins`, and
    `complete-source-push`
    ([ADR 26-09-24-630](../../../docs/adr/26-09-24-630-a-discobox-delivers-the-source-of-the-discoboxes-it-creates.md)
    §2), and the anonymous pool pull of a source's remote,
    `sources/{slug}/pull`, which never takes a credential from a sandbox
    ([ADR 26-11-24-142](../../../docs/adr/26-11-24-142-a-push-refreshes-a-remote-sources-pool-copy-of-its-remote.md)
    §4); its terminals — the exec listing, one exec, its `logs`, `events`,
    `screen`, `wait`, and `input`, plus exec create/start/attach/delete and the complete files API
    ([ADR 26-10-01-397](../../../docs/adr/26-10-01-397-a-discobox-reads-and-types-into-the-terminals-of-the-discoboxes-it-creates.md));
    its power — `start`, `stop`, `restart`, `repair`, and `upgrade`
    ([ADR 26-10-02-478](../../../docs/adr/26-10-02-478-a-discobox-starts-and-stops-the-discoboxes-it-creates.md));
    its archive — `DELETE sandboxes/{id}`, which keeps its data for the
    project's retention
    ([ADR 26-11-03-724](../../../docs/adr/26-11-03-724-a-discobox-archives-the-discoboxes-it-created.md));
    its meta — `PATCH .../meta`
    ([ADR 26-10-08-447](../../../docs/adr/26-10-08-447-a-discobox-tags-the-discoboxes-it-creates.md));
    its update, for its passthrough alone (ADR 26-10-31-819 §5);
    its services — list, get, `logs`, `start`, `stop`, and `restart`; and
    HTTP to any of its ports, any method (`http/{port}`);
  - secret requests list, get, approve, and deny, and secrets list;
  - `POST sandboxes/{id}/secret-bindings` on an immediate child, with
    transactional delegation checks in the secrets service (ADR 26-11-04-389);
    general binding reads and writes remain outside the role;
  - the project's skills sources list
    ([ADR 26-10-14-894](../../../docs/adr/26-10-14-894-a-project-names-skills-repositories-every-discobox-is-created-with.md)
    §1);
  - the project's pools, list and get, so a create names one and is spelled
    for its platform; every other pool route is a person's. What a discobox
    is sent of a pool, read itself or embedded in a sandbox, is a fixed list
    of fields (`services.PoolToAPI`): no provider instance or its
    configuration, agent key, host credential, proxy, egress, conditions or
    errors
    ([ADR 26-11-23-743](../../../docs/adr/26-11-23-743-a-discobox-reads-its-projects-pools-without-their-secrets.md)).

  A route naming a discobox (`childDiscobox`) takes only one the caller
  leads (`Sandbox.ParentSandboxID`, ADR 26-10-27-880 §9); a discobox is
  not its own parent, so it never acts on itself. Not in the role: purge
  and unarchive, on any discobox (ADR 26-11-03-724 §§2, 4), TCP and UDP tunnels, and fetching an
  origin or what a pool's cache remembers of a remote (`git-caches`)
  ([ADR 26-10-10-545](../../../docs/adr/26-10-10-545-git-reaches-a-pool-only-from-a-client-and-is-cached-there-per-remote.md)
  §7). No role path matches a segment that is empty, `.`, or `..`, so a path
  under `http/{port}` names where it goes.

  A route that writes to a discobox or sends into it (`withinCaller`) — source
  delivery, terminal `input`, power, archive, meta, a service's `start`,
  `stop` or `restart`, and HTTP to a port — is also held to egress: the target's
  effective egress policy must be covered by the caller's
  (`store.EffectiveSandboxEgress`, `egress.Covers`;
  [ADR 26-10-01-032](../../../docs/adr/26-10-01-032-a-sandboxs-egress-is-denied-when-any-of-its-levels-says-so.md)
  §4). Otherwise a restricted discobox would reach the world through a wider
  one. Coverage includes passthrough, whether or not either is restricted, so
  a discobox never sends through another what its own proxy would have read
  ([ADR 26-10-31-819](../../../docs/adr/26-10-31-819-an-egress-policy-may-pass-a-hosts-connect-through-unread.md)
  §5). The sandbox update itself is a `withinCaller` route for that ADR: the
  sandboxes service refuses the sandbox role every field but the target's
  passthrough, and passthrough the caller does not hold. Reads bring data to
  the caller, never out of it, and are not held to it.

  A secret request's get, approve, and deny (`ownedRequest`) are allowed only
  when a discobox the caller leads filed it — the request's owner. A request
  filed by no discobox, or by one that is gone, has no owner and is a person's
  to answer. A discobox is never its own parent, so it never approves its own
  request and two discoboxes never approve each other's, which keeps a
  delegation from becoming a use.
  The request and secret listings cannot be decided by their routes, so the
  secrets service filters them: to the caller's owned requests, and to the
  secrets of the live delegate bindings covering it
  ([ADR 26-09-30-782](../../../docs/adr/26-09-30-782-a-discobox-answers-its-own-discoboxes-requests-within-what-it-may-delegate.md)
  §2 and §3 respectively). `ActingUserID` is the user such a call acts as: the sandbox's
  creator.
- `PeerRoleAuthorizer` answers every request a peer enrolled as a viewer or a
  member makes (`Principal.Limited`), and only those, before every authorizer
  that admits by membership or by being authenticated (ADR 26-12-09-609 §3).
  Those authorizers refuse a viewer or member themselves too, so the chain's
  order is not all that holds it.
  It allows its role's routes (`peerRole`) in the peer's project, `default`
  meaning it, and of the server only `GET` of the read-only catalogs,
  `/server`, `/server/peer` and `/projects`; everything else is refused,
  `/peers`, `/shutdown` and `/ssh/connect` included. No grant is read:
  - **viewer**: the project; its boxes (list, get) and its event stream; on
    any box its terminals' listing, records, transcript, screen, events,
    resource use and `wait`, its services and their logs, its provisioning
    log, and the files API's reads; the project's pools, skills sources and
    harness configurations.
  - **member**: a viewer's routes, creating a box, and on a box whose
    `CreatedByUserID` is its user: terminal create, start, attach, input and
    delete, the files API's writes, power (start, stop, restart, suspend,
    repair, upgrade, reprovision), archive, meta, its services' start, stop
    and restart, HTTP to its ports, TCP and UDP tunnels, and source delivery
    (pin, receive-pack, `complete-source-push`, `sources/{slug}/pull`). The
    sandboxes service refuses a member's create bindings, inline secret values
    and `DiscoboxAPI` (ADR 26-12-02-549 §5's floor for a workload).

  Neither role reaches a secret, binding, request, approval, trust, adoption,
  API-access, audit, provider, gateway or SSH-key route, and what each is sent
  of a pool and of the event stream is narrowed as a discobox's is
  (`services.PoolToAPI`, the stream's withheld refusals).
- `ProjectAuthorizer` authorizes `/projects/{projectId}/...` routes by user principal and project
  membership. It resolves `/projects/default` to the
  user's default project and rewrites the path before the handler sees the
  request. A principal bound to a project (`ProjectBound`) is authorized by
  that project instead: a person discobot asserted, by the signed project, and
  a peer enrolled in a project, by its enrollment. That project and no other,
  `default` meaning it, and no member row read (membership is discobot's, or
  the enrollment's). One naming no project reaches no project route.
- `PoolRouteAuthorizer` authorizes pool principals on the same allow-listed
  pool runtime routes `PoolAuthenticator` applies to. Services still verify
  resource-specific authorization, such as matching the authenticated
  principal's `PoolID` to the path `poolId`.
- `AuthenticatedAuthorizer` authorizes explicitly allow-listed routes for any
  authenticated principal. It exists for routes that require authentication but
  do not have a resource-specific authorizer. A person discobot asserted holds
  a project, not the server: of these routes they reach only
  `assertedAllowedPaths` (listing and creating projects and the read-only
  catalogs), never `/shutdown` or `/peers`. A peer enrolled as one project's
  admin reaches the same, less creating a project.

The authenticated allow-list is hard-coded in `authenticatedAllowedPaths`.
Entries ending in `/` are prefixes; entries without a trailing `/` require exact
path equality:

- `/harness-definitions`
- `/harness-definitions/`
- `/peers`
- `/peers/`
- `/server/peer`
- `/projects`
- `/providers/catalog`
- `/shutdown`

`/peers` is the enrolled-peer resource
([ADR 0095 §1](../../../docs/adr/0095-an-enrolled-iroh-id-is-a-managed-resource.md)).
It is server-scoped, so there is no project membership to authorize on. It is
reached only by a principal holding the whole server: the default user,
directly or as a peer enrolled on the whole server (ADR 26-12-09-609 §5). A
viewer or member is refused by `PeerRoleAuthorizer`, and an asserted person or
a project's admin by `AuthenticatedAuthorizer`, so a peer is never enrolled
with more than its enroller holds. ADR 0095 §1 accepts the rest: such a
caller already holds `ScopeAll`, so no new scope is granted; what is new is
that it can mint a durable external credential, and that it can revoke every
enrollment. `authorized_ids` is deliberately unreachable from the API and is
what bounds that. A pool guest's carrier stream never authenticates as a
user.

`/server/peer` serves this server's own peer ID
([ADR 0098](../../../docs/adr/0098-a-server-serves-its-own-peer-id.md)). It is
server-scoped like `/peers`, and the value is one any authenticated caller is
entitled to know.

Do not authorize by broad exclusion, such as "any route that is not project or
pool scoped." Add an exact path or prefix to the allow-list only when the
route intentionally has no narrower resource authorizer.

Authorization must be decidable from request attributes available before body
interpretation: authenticated principal, method, route/path parameters, query
parameters, headers, and resource ownership loaded from those attributes. If a
body field is needed to identify the resource being authorized, move that
identity into the URL or another request attribute. There is no exception: a
pool has no unauthenticated route, because its maker records its key before
its agent starts
([ADR 26-10-24-953](../../../docs/adr/26-10-24-953-every-box-is-provisioned-from-an-ordered-list-of-bundles-and-a-pool-is-a-box.md)
§4).

## Principal Context

`Principal` (`Type`, `UserID`, `PoolID`, `SandboxID`, `ProjectID`, `Issuer`,
`IrohPeer`, `Role`, `Scopes`) is the only request identity stored in context.
`Issuer` names who vouched for a user principal (discobot) and `Asserted()`
reports one. `Role` is a project-enrolled peer's role and `NamedPeer()`
reports one; `ProjectBound()` is either kind of principal bound to one
project, and `Limited()` a viewer or member. `DirectUser` is the default user,
however it arrived: never a project-bound principal. Use `WithPrincipal`, `PrincipalFromContext`, and `UserID` to
read/write it. `WithPrincipal` trims fields and de-duplicates scopes.

Rules:

- Authentication writes the principal once at the HTTP boundary.
- Project alias resolution happens only in `ProjectAuthorizer`; downstream
  handlers, services, stores, and resource managers must receive concrete
  project IDs and must not branch on the literal `default` alias or the fixed
  default project ID.
- Services may read the principal to enforce operation-specific authorization,
  but should not parse credentials.
- User context means a `Principal{Type: PrincipalTypeUser, UserID: ...}`. Use
  `UserID(ctx)` when service logic needs the authenticated user.
- Pool context means a `Principal{Type: PrincipalTypePool, PoolID: ...}`.
  Pool IDs come from validated credentials, not path or body fields.
- Operation-specific scope checks use `Principal.HasScope`: `ScopeAll` (`*`)
  grants every scope and a `prefix:*` entry grants every `prefix:` scope. Pool
  scopes come from the signed assertion (for example `secret:resolve`,
  `credential:broker`); user scopes come from the authenticator (`ScopeAll`
  for the default user, a narrower set for a project-layer SSH key).

## Credential Flows

Every key-based credential follows one shape:

```text
long-lived key identity -> proof or issuer use -> short-lived scoped token
```

Pool assertions are the root module's [`pkg/poolauth`](../../../pkg/poolauth/assertion.go),
verified by `PoolAuthenticator`; pool enrollment is
[`internal/resources/pools`](../resources/pools/DESIGN.md); pool-agent request
tokens are [`poolagent`](poolagent/DESIGN.md) (package `poolagentauth`).

### Pool Auth: Workload Identity

Pools have their own identity. The pool private key stays on the pool host.
It is enrolled by the pool's maker, over the channel it made the box with
([ADR 26-10-24-953](../../../docs/adr/26-10-24-953-every-box-is-provisioned-from-an-ordered-list-of-bundles-and-a-pool-is-a-box.md)
§4); no token is minted for it.

```text
1. When a runtime provider creates a pool's box, it places the agent bundle
   there and runs `discobox-provision identity`, which generates an Ed25519
   key on the box's durable storage (or keeps the one there) and prints its
   public half.
2. The provider records that public key as the pool's (EnrollPool, through
   poolruntime's PoolMaker): the key and key type on the pool row.
3. It places the bootstrap — control plane URL, project ID, pool ID and the
   control plane's public key, no credential — and runs `discobox-provision
   apply`, which fetches the pool's bundles with that key and starts the agent.
4. The pool agent signs each pool-to-control-plane request with a poolauth
   assertion (audience discobox-control-plane). Its first heartbeat stamps
   the pool registered.
5. PoolAuthenticator verifies it (Authentication, above).
```

Rules:

- Only a pool's maker records its key, over the channel it made the box with,
  each time it provisions the box: at create, at repair, and when it applies
  moved bundles in the running box. `provision identity` keeps a key the box
  already has, so each enrollment after the first records the same key, and
  nothing else writes `Pool.PublicKey`.
- Runtime assertions use PASETO v4.public with Ed25519, a 5-minute TTL, and
  `iat`/`nbf` backdated 5 minutes for local VM clocks.
- Pool authorization should be scoped to assigned work and provider/sandbox
  scope.

### Key Ownership

| Flow | Private key owner | Purpose |
| --- | --- | --- |
| Pool auth | Pool | Proves workload identity to the control plane. |
| Pool-agent requests | Control plane (`server_state`) | Signs control-plane requests to pool and sandbox agents. |

## Subpackages

- `discobot`: verifies discobot's assertions of the person a request is for
  (`Verify`), and `Sign`, the format's reference. discobot's own signer is
  outside this repository.
- [`poolagent`](poolagent/DESIGN.md) (`poolagentauth`): the server-owned
  issuer key that signs the control plane's requests to pool agents and
  sandbox agents, and the operation scope names those tokens carry.

## Adoption (ADR 26-11-03-970)

`childDiscobox` and `ownedRequest` read the parent, never the immutable creator.
The sandbox role files adoption requests and reads only its own; it cannot
approve or deny any. The listing is requester-filtered in the service.
`release` is a child check without `withinCaller`, since giving up authority
sends nothing into the child. Approval is exclusively a user principal's.
The ancestor check forbids cycles, so parents cannot approve one another's
credential requests. Create-time bounds and passthrough keep reading the creator.

`SandboxRoleAuthorizer.AuthorizeChild` is shared with service acquire. It reads
API access, direct parenthood and effective egress from the primary database,
never a lagging replica. Files reads/export are child reads, while exec attach
(including GET), create/start/delete and files writes/import/metadata require
egress coverage. Created and adopted children have identical permissions;
refusals name that provenance only after verifying current parenthood. A
caller that is not the direct parent is told to file `discobox adopt` for a
person to approve when `Store.CheckAdoption`, the adoption request's own
rules, would accept one, and why not otherwise.

## API access request bootstrap

Only POST/GET `api-access-requests` and GET `api-access-requests/{id}` bypass
the off-setting gate for an existing, non-deleting sandbox in its own project.
The ordinary role allowlist still runs; individual reads check requester
ownership and the service filters lists to that requester. Approve and deny
never bypass the gate and are absent from the sandbox role, even for a parent.
A service-level person check protects decisions as well. The new request
contract reuses the fixed API role and persistent on/off setting.
See [ADR 26-12-01-790](../../../docs/adr/26-12-01-790-a-discobox-asks-for-discobox-api-access-and-a-person-turns-it-on-until-turned-off.md).
