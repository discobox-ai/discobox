# Auth Review Notes

- A new project route adds its row to `PersonRoutes` in the same change. Give it the least role that may see its answer, `ownSandbox` when it reaches into a sandbox, and `OperatorOnly` when it reaches the server's own machine or network.
- A new check that branches on the principal type, or falls back to the default user, decides the person case too. A case not decided refuses the person.
- A new field of a sandbox or harness that can carry a secret is added to the redaction in `internal/services`.
- Keep credential parsing and validation in `internal/auth` authenticators, not in handlers or services.
- Authenticators should return `ok=false` only when they do not apply to the request; malformed credentials for an applicable route should return an error.
- Authorizers should return `ok=false` only when they do not apply to the request; denied access for an applicable route should return an error.
- Authorizers should assert what a route is, not what it is not. Avoid negative checks like "not a pool agent route" as authorization criteria because new or misspelled routes can be unintentionally allowed.
- One successful authorizer is sufficient to allow the request; order authorizers from most specific to broadest.
- Avoid authorization by exclusion. General authenticated authorization must use an explicit exact-path or path-prefix allow-list (`authenticatedAllowedPaths`).
- A new pool agent route must add its action to `poolRuntimeActions` in the same change. Unlisted routes are not pool routes and answer 403 to the real agent, which no service-level test notices; `TestEveryPoolRouteInTheContractIsAllowlisted` fails for any path under `/api/pool-agent/{poolId}/` in `server.yaml` that is not on it, so a route there that is not the pool agent's must be named as an exception in that test. Mark an action as taking a trailing resource ID only if it does; accepting one everywhere lets an unlisted subroute inherit pool access.
- Do not authorize from request-body fields. Use principal, method, path parameters, query parameters, headers, and resource ownership loaded from those attributes. There is no exception; do not add an unauthenticated registration route for a pool or a box — its maker enrolls its key over the channel it made it with (ADR 26-10-24-953 §4).
- Pool authentication must derive the principal's `PoolID` from the validated assertion, never from the URL or request body; the URL pool ID is only checked against it.
- Pool runtime operations must compare the authenticated pool principal's `PoolID` to the path `poolId` before updating state.
- Keep the request context limited to identity/authorization metadata; do not store mutable resource payloads or credentials in context.
- Preserve public-path bypass (`IsPublicPath`) only for `/healthz`,
  `/openapi.yaml`, `/docs`, `/docs/*`, and `/api/ssh`. `GET /api/ssh`
  (ADR 0024) serves the SSH endpoint discovery document — the advertised
  address and the server's SSH host *public* key, neither of which is a
  credential; publishing the key is the point, the same as a `known_hosts`
  line — and, like docs/openapi, it must be fetchable
  (`discobox admin ssh-config`) before any other credential exists.
  `/api/ssh/connect` carries an SSH connection over HTTP and is not public:
  `SSHConnectAuthorizer` admits the CLI's own user only.
  Do not widen this list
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
- Server work done while answering a person's request calls
  `model.AsServerWork` before it writes. Why: the store records whatever is
  written under `model.WithPersonWrite` as a person's choice, and holds it to
  the public-address and image rules from then on.
- Do not store pool private keys centrally: a workload's key lives with the workload, and only the issuer keys the control plane signs with live with it (`Credential Flows` in `DESIGN.md`).
- Prefer short-lived, audience- and scope-bound tokens. Token validation checks expiry, audience and scope, resource ownership, and revocation where applicable.
- Do not issue a credential nothing verifies. A key or token added without its verifier in the same change is a second trust root that nobody checks.

- An OIDC bearer is consumed or refused before iroh and default user admission.
  Pool credentials and carrier isolation run first. Keep the bearer out of
  downstream requests and check issuer and rule records on the authoritative
  database on every request, even when signature keys are cached.
- Workloads hold the workload role only. Every route naming a box in that
  role must check its exact ID and recorded creator. A prefix can resolve to a
  different row on a replica. Never admit workloads to operator
  trust-management routes or to routes for secrets and delegation.
- `project_view` reads no discobox failure text: `errorMessage`, `deleteError`,
  `automaticRepair.failure`, and the event stream's `errorMessage` and `powerOperation.message` carry
  `services.FailureTextWithheld` in its place (`FailureTextFor`, `eventData`),
  because pool and provider errors can hold a guest's stderr. `project_member`
  and above read the text. Any new field or stream that carries a failure's
  text goes through `FailureTextFor`. Keep environment values, credentials in
  URLs, and new command output out of that text anyway, or redact it for
  whoever may not read the value (`redactSandbox` for a discobox's,
  `HarnessConfigFor` for a harness's).
- A pool's failure text is also copied to fields that are not named as errors.
  `runtime.startedFrom.reason` of a discobox can hold the output of a failed
  snapshot build, as the `error` fields of the pool's snapshots can. Below
  `project_member` both are withheld (`redactSandbox`, `RedactPoolSnapshots`).
  The reason is also withheld from a discobox and a workload, which read no
  snapshots. For a new field, follow its text back to what writes it, and do not
  judge by its name.
- A person's `Principal.Expires` is their token's expiry, and `HoldPersonRequests`
  ends what they hold open then. Authentication builds no principal without it:
  without it an attach, events stream, tunnel, or port connection outlives the
  token and an identity provider's disabling of the person.
- A trailing slash is refused for every person route except one ending in `**`
  (`matchRolePath` with `trailingSlash`), which takes it as the root of what it
  proxies, such as `sandboxes/*/http/*/` for a port's root. The project's own
  root (`/api/projects/ID/`) and every other route stay refused, since the router
  reads a trailing slash as another route. Test it through `Authorize`, not
  only `MatchPersonRoute`.
- Read an issuer's JWKS through `parseOIDCKeys`, never `json.Unmarshal` into a
  `jose.JSONWebKeySet`. WorkOS publishes an `x5c` certificate with a negative
  serial number, which Go's x509 parser refuses, and that failed the whole key
  set, so no WorkOS token verified. A token is checked against the key's own
  parameters, so the certificate members are dropped. A test with an
  in-memory key cannot show this; `TestLoadOIDCKeysAcceptsAKeyWithACertificateGoRefuses`
  holds WorkOS's real key set.
- A request that must end when its access is taken away is held in a `Holds`
  with a `HoldSource` of its own, never in a new registry or a goroutine per
  request. Why: child requests each ran their own poll, and the first shared
  poll written for them copied `Holds` without its timeout, so one hung read
  would have stopped every revocation (#2651). A source says whether a check
  that cannot answer refuses.
