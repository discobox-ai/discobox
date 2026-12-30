# 26-12-02-549 — An external workload presents an OIDC ID token, and acts in one project with a fixed role

- **Status**: Accepted with #1974. Narrows
  [26-10-07-005](26-10-07-005-discobot-asserts-who-a-person-is-and-discobox-keeps-no-users.md)
  §1: discobox still keeps no users, membership or roles for people, but it
  keeps the trust records that let a workload outside it be authenticated:
  trusted OIDC issuers and the rules that map their tokens to a project.
  Nothing else in 26-10-07-005 changes. People remain discobot's.
  §1's "a person's token acts only with the workload role" superseded by
  [26-12-14-049](26-12-14-049-a-person-signs-in-through-an-identity-provider-and-a-projects-admins-grant-their-role.md).
  §1's "People's authority stays with discobot" superseded by 26-12-14-049 and
  [26-12-29-690](26-12-29-690-discobox-trusts-no-discobot-assertion-and-always-refuses-a-request-that-carries-one.md),
  which also amends §6:
  a Discobot key no longer satisfies `authRequired`, and a Discobot assertion
  is refused with or without a bearer token.
- **Date**: 2026-12-02
- **Issue**: [#1969](https://github.com/discobox-ai/discobox/issues/1969)
- **Relates to**:
  [0140](0140-a-discobox-reaches-the-discobox-api-through-its-pool-with-a-fixed-role.md)
  §4 (the sandbox role, which the workload role is drawn from);
  [0095](0095-an-enrolled-iroh-id-is-a-managed-resource.md) §1 (a
  server-scoped trust record managed through the API, the shape issuers and
  rules take);
  [26-10-27-880](26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md)
  §9 (the sandbox role's reach, which this does not change).

## Context

A system outside discobox cannot say who it is with an identity it already
holds. Examples are a CI job, a Kubernetes workload, or a cloud function. The
issue's first consumer is a lasting way to run live provider checks from CI
(#1047).

What the server accepts today (`server/internal/auth/DESIGN.md`,
Authentication; `server/internal/server/router.go`, the chain):

- **No user bearer token is checked.** The CLI sends `--token` /
  `DISCOBOX_TOKEN` as `Authorization: Bearer` (`cli/internal/cli/root.go`).
  The server reads a bearer in only two places: pool assertions
  (`PoolAuthenticator`, on allow-listed pool runtime paths) and forwarded
  sandbox calls (`SandboxForwardAuthenticator`, with the forwarded-sandbox
  header). Every other bearer is ignored. Without `authRequired` such a request
  runs as the default user with `ScopeAll`.
- **With `authRequired`**, three kinds of caller can get in:
  - a person, through a discobot PASETO assertion (26-10-07-005 §2, with
    `ScopeAll` in the signed project);
  - an enrolled iroh peer, which is the operator;
  - a pool or a sandbox, with its own credential.
- **There is no machine credential to hand an outside system.** The only one
  is an iroh enrollment, and it acts as the operator with every scope.
- **discobot cannot do it either.** It federates people, but it has no API
  (26-10-07-005 §6), so a CI job cannot reach it.
- **The closest bounded role is the sandbox role.** A user principal holds
  `ScopeAll` or nothing; only the narrow sshd and pool scopes sit in between.
  The sandbox role is a fixed list of routes decided by the route, with no
  grant read (ADR 0140 §4, `SandboxRoleAuthorizer`).

OIDC is the standard way for such systems to prove who they are. GitHub
Actions, Kubernetes service accounts, the clouds' workload identity and every
company IdP issue a signed JWT ID token. A relying party verifies it against
the issuer's published keys. The owner prefers it.

## Decision

### 1. discobox verifies OIDC ID tokens itself, for workloads

The server keeps a list of **trusted issuers** and a list of **rules**, and it
verifies a presented ID token itself. Federation does not move to discobot:
that would give discobot a machine-facing API, reversing 26-10-07-005 §6.

What a token authenticates is a **workload**, not a person. discobox gains
none of the following for it:

- a user row or a membership row;
- a sign-in flow, browser redirect, or code exchange (a token arrives already
  minted).

An issuer and its rules are trust records, like an enrolled peer (ADR 0095)
or a pool's key. They are not an identity model kept beside discobot's. A
company IdP's token for a person may be trusted this way too, but it then
acts with the workload role (§4), never as that person with a person's
authority. People's authority stays with discobot.

### 2. The ID token is the bearer on every request

The caller sends the ID token as `Authorization: Bearer <jwt>` on each
request. It is not exchanged for a discobox token:

- the server keeps no token issuer key, and has no discobox token to verify or
  revoke;
- removing a rule or an issuer ends access on the caller's next request;
- the token's lifetime is the issuer's.

A token checked when a long-lived stream opened (an attached terminal or an
event stream) is not checked again while that stream stays open. That is
already true of every authenticator, since each authenticates an HTTP request.

The CLI already sends `--token` / `DISCOBOX_TOKEN` as that bearer. It gains a
**token file** (`--token-file`, `DISCOBOX_TOKEN_FILE`), read again for each
request, so a token that rotates under the caller keeps working:

- a Kubernetes projected service-account token, which the kubelet rewrites;
- a CI step that refreshes the file.

The CLI fetching a token from a CI provider itself (for example GitHub's
`ACTIONS_ID_TOKEN_REQUEST_URL`) is left open (Deferred).

The server never forwards the caller's bearer onward. The pool and sandbox
proxies already set their own `Authorization` (`sandboxagentclient`), and that
stays a rule: a box must never receive a token that could act as its caller.

### 3. Verification

An **issuer** record holds four things:

- **Issuer URL.** It must be `https`, and it must equal the token's `iss`
  exactly.
- **Audience.** Required, one string, with no default. The token's `aud` must
  contain it. This is what keeps a token minted for another relying party out.
- **Signing algorithms.** The accepted algorithms, pinned per issuer. The
  default is `RS256` and `ES256`; the allowed set is `RS256`/`RS384`/`RS512`,
  `PS256`/`PS384`/`PS512`, `ES256`/`ES384`/`ES512` and `EdDSA`. `none` and
  every `HS*` algorithm are never accepted, whatever the token or the
  discovery document says. This is the "algorithm field to get wrong" that
  26-10-07-005 rejected JWT over. Here the format is not discobox's choice,
  so the algorithm is pinned instead.
- **Static JWKS (optional).** When it is set, the server fetches nothing for
  this issuer. This is for an issuer it cannot reach, such as a private
  Kubernetes API server. Rotating these keys means updating the issuer
  record.

Without a static JWKS, keys are fetched and cached like this:

- The server reads the issuer's discovery document
  (`<issuer>/.well-known/openid-configuration`). Its `issuer` must equal the
  record's, and its `jwks_uri` must be `https`.
- The JWKS is fetched from `jwks_uri` and cached.
- A token whose `kid` is not in the cache triggers a refetch, rate-limited per
  issuer. This handles key rotation.
- The last keys fetched successfully stay in use while the issuer is
  unreachable. An issuer that is down does not lock out tokens signed with
  keys the server already holds.
- Fetches come from the server process, over its own outbound network
  (honouring its proxy environment) and never through a pool, with a bounded
  timeout.
- Adding an issuer without a static JWKS fetches its discovery document and
  keys once, and refuses the issuer if that fails.

A token is accepted when all of these hold:

- its signature verifies with one of the issuer's keys, under a pinned
  algorithm;
- `iss` matches;
- `aud` contains the audience;
- `exp` is present and not past;
- `nbf` and `iat`, when present, are not in the future.

Clock checks allow a leeway of one minute. Unlike a pool guest's clock (ADR
0062), the issuer's clock and the server's are both expected to be kept in
sync. The token's lifetime is not capped: trusting an issuer means trusting
the lifetimes it issues.

### 4. A rule maps a token to one project, with the workload role

A **rule** holds three things:

- its issuer;
- one project;
- one or more **claim matchers**.

A token matches a rule when every matcher matches. Matchers follow these rules:

- **Exact equality only, on top-level claims.**
  - A string claim matches when it equals the value.
  - An array-of-strings claim (such as `groups`) matches when it contains the
    value.
  - A claim of any other type, or a missing claim, never matches.
- **No globs, regular expressions, nested claim paths or expressions**
  (Deferred).
- **At least one matcher, on a claim other than `iss`, `aud`, `exp`, `nbf`,
  `iat` and `jti`.**
  - A rule that matched every token from its issuer would be refused. Some
    issuers are shared by everyone: any GitHub repository can mint a token
    from GitHub's issuer with any audience it names.
  - The GitHub Actions documentation therefore tells the operator to match an
    owner or repository by its immutable ID (`repository_owner_id`,
    `repository_id`). A name can be re-registered by someone else.

A token that matches **no rule** is refused (401). A token whose matching
rules name **more than one project** is also refused (401), and the error names
the rules. The principal acts in one project. Several rules into the same
project are fine.

A matched token becomes a principal of a new type, **`PrincipalTypeWorkload`**:

- `ProjectID` is the rule's project.
- `Issuer` is the token's `iss`.
- `UserID` is a federated identity built from the issuer and the token's
  `sub`. It is unique across issuers, and it can never equal a default-user or
  discobot user ID. Its exact spelling is left open (Open in implementation).

That `UserID` is what discobox records wherever it records a principal today:

- `createdByUserId` on what the workload creates;
- the actor on a binding's history (`Principal.Actor`);
- the audit trail.

The records therefore name the external identity. `ActingUserID` accepts a
workload principal, and what it creates is created as that ID. No user row is
written for it, as none is for a person discobot asserts.

### 5. The workload role: a fixed list of routes, on the boxes it created

A workload holds one role, decided by the route, and no grant is read. This
follows the sandbox role (ADR 0140 §4).

A **`WorkloadRoleAuthorizer`** answers every request a workload principal
makes, and only those. It runs before every authorizer that admits by
membership or by being authenticated, as `SandboxRoleAuthorizer` does. It
allows the role's routes in the rule's project (with `default` resolving to
it) and refuses everything else.

The role is the sandbox role's route list, with three changes and one
addition. The addition is the read-only harness and provider catalogs, which
a caller outside every box needs in order to spell a create. The changes:

- **"A discobox the caller leads" becomes "a discobox the caller created".**
  That is a box whose `CreatedByUserID` is the workload's `UserID`, so the same
  issuer and `sub`. A workload never acts on a person's box or on another
  workload's box. No new column is needed.
- **No secret routes, no delegation, no adoption.** The role leaves out:
  - secret requests (list, get, approve, deny);
  - the secrets listing;
  - `secret-bindings`;
  - adoption;
  - the API-access request routes.

  A workload holds no secret authority to delegate. A secret reaches a box it
  creates only through a binding a person made, such as on the project.
- **No egress coverage check** (`withinCaller`'s `egress.Covers`). That check
  stops a restricted box from reaching the world through a wider one. A
  workload is outside every box and has no egress policy of its own to
  compare.

So, in the rule's project, a workload may:

- create and list discoboxes, and read the project's sandbox event stream;
- on a discobox it created:
  - get it;
  - deliver its source;
  - use its terminals and the files API;
  - start, stop, restart, repair and upgrade it;
  - archive it;
  - set its meta;
  - use its services;
  - send HTTP to its ports;
- read the project's pools (the fixed field list a box is sent), skills
  sources, the harness catalog and the provider catalog.

Like the sandbox role, it never reaches:

- purge or unarchive;
- TCP or UDP tunnels;
- `git-caches`;
- any pool write or project setting;
- `/ssh/connect` (`SSHConnectAuthorizer` admits user principals only);
- any server-scoped route: `/shutdown`, `/peers`, issuers and rules.

At create, a workload may not set the two fields that give a box authority the
workload does not hold:

- secret bindings it names;
- `DiscoboxAPI`.

Which other create fields it may set is left open (Open in implementation).
The default is what a person's create allows, held to that floor.

Whether the workload role's route table is shared with the sandbox role's in
code is an implementation choice. What is decided is the list above.

### 6. Place in the authentication chain: fail rather than step aside

An **`OIDCAuthenticator`** joins the chain after `CarrierPoolAuthenticator` and
before `DiscobotAuthenticator` and `IrohPeerAuthenticator`. It applies to any
request still carrying `Authorization: Bearer`. The pool and forwarded-sandbox
authenticators run first, so they have already claimed every bearer that is
theirs.

Once it applies, it never steps aside. Each of these is a 401, never a
fall-through to the iroh peer or to the default user with `ScopeAll`:

- a bad token;
- a token from an untrusted issuer;
- a token that matches no rule;
- a server that trusts no issuer at all.

Other cases:

- **A request that carries both a bearer and a discobot assertion** is
  refused. The principal must not depend on chain order.
- **A pool's carrier stream never reaches it.** `CarrierPoolAuthenticator`
  refuses that stream's unclaimed requests first, and a pool guest runs other
  people's code.
- **Over iroh, a bearer makes the request the workload's, not the operator's.**
  The narrower identity the caller presents wins.

`authRequired`'s configuration check counts a trusted issuer as a way in,
beside `discobotPublicKey` and an iroh endpoint. Issuers are database records,
so the check cannot be made at config validation. Whether it becomes a startup
check or stays as it is left open (Open in implementation).

### 7. Managing issuers and rules: server-scoped API resources and the CLI

Issuers and rules are rows in the server's database, managed through the API
and the CLI. They are not configuration-file entries, for the reason ADR 0095
gave for peers: an operator must be able to list them, label them, and add one
without shell on the server host.

- **Routes are server-scoped**, like `/peers`. They are added to
  `authenticatedAllowedPaths`, never to `assertedAllowedPaths`, and the
  workload role does not reach them. Only the operator manages them (the
  default user or an enrolled iroh peer), never a person discobot asserts or a
  workload. A workload that could add a rule could grant itself any project.
- **The CLI gets `discobox admin oidc`.** Its `issuer` commands add, list and
  remove issuers: URL, audience, algorithms, an optional static JWKS file, and
  a label. Its `rule` commands add, list and remove rules: issuer, project,
  `--claim name=value` repeated, and a label.
- **Removing an issuer removes its rules.**
- **Records stay after a removal.** Boxes a workload created keep their
  `createdByUserId`, as boxes created by a person discobot asserted keep
  theirs.
- **Spellings are left open** (Open in implementation): route paths, resource
  names and flag names. The shapes above are decided.

## Open in implementation

- The federated `UserID`'s exact spelling (§4). It must be built from the
  issuer and `sub`, never collide with another kind of user ID, and be
  readable in a listing.
- The create fields a workload may set beyond the two refused (§5).
- How `authRequired` counts a trusted issuer (§6).
- Route, resource and CLI spellings (§7).
- The JWKS refetch rate limit and fetch timeout values (§3).
- The verification library. `github.com/go-jose/go-jose/v4` is already in the
  server's module graph, and `github.com/coreos/go-oidc/v3` builds discovery,
  a rotating remote key set and a static key set on it. Either satisfies §3 if
  algorithms are pinned per issuer.
- Whether anything outside the pool runtime paths sends a bearer to the
  server today that §6 would now refuse. The CLI's `--token` does. A pool agent
  or other internal caller must not. The implementation checks this, and a
  test drives the chain to show it.

## Deferred

- **Narrower or wider roles per rule.** For example, a project-wide role with
  every scope, like a discobot-asserted person's, or a role chosen per rule.
  Revisit when a consumer needs authority the workload role lacks, or less
  than it has.
- **Rules matching more than one project.** Revisit when one external identity
  must act in two projects and two identities will not do.
- **Glob, regex, nested-path or expression matchers** (as GitHub and the clouds
  offer for their own trust policies). Revisit when exact top-level matching
  cannot express a rule an operator needs without an unsafe breadth.
- **The CLI minting the token from a CI provider itself.** Revisit when
  writing the token into `DISCOBOX_TOKEN` or a token file proves the common
  stumbling block.
- **A box's own calls on behalf of the workload that created it.** A box a
  workload creates is a sandbox principal under the sandbox role, as any box
  is. Nothing here gives it the workload's role.

## Alternatives rejected

- **discobot federates and asserts as it does for people.** discobox would not
  change, but discobot would need a machine-facing endpoint, reversing
  26-10-07-005 §6. A CI job would then depend on a second service being up and
  reachable, only to be told who it is.
- **Exchange the ID token for a short-lived discobox token (RFC 8693).** This
  adds a server issuer key, a verifier for it, revocation for what it issued,
  and an exchange step in every client. In return it only decouples the token's
  lifetime from the issuer's. Verifying a JWT against a cached key set on each
  request is cheap.
- **A rule grants the project with every scope, as discobot's assertion
  does.** This needs no new authorization model. But the credential is a CI
  token, whose leak is far likelier than a person's session, and it would hold
  every secret, binding and approval in the project. The owner chose the fixed
  workload role.
- **A new grant model** (per-rule scopes or route lists). This is a second
  authorization system for one consumer, when the sandbox role already
  describes what driving boxes from outside needs.
- **Act on any box in the project, not only those the workload created.** A
  leaked CI token could then type into a person's box. "Created by" needs no
  new column, and it matches how the sandbox role reaches only the boxes it
  leads.
- **Issuers and rules in the server's configuration file.** Changing one would
  need shell on the host and a restart, and they could not be listed through
  the API. ADR 0095 moved peers off a file for these reasons.
- **Rules owned and managed per project, by project members.** A person
  discobot asserts holds `ScopeAll` in a project. If they could write a rule
  there, they could give a durable external credential to any issuer's
  subjects. Kept with the operator, like peers, until projects have owners
  other than the operator to delegate it to.
- **Step aside on a bearer the server cannot verify.** Without `authRequired`,
  the next authenticator answers as the default user with every scope, so a
  bad token would gain more than a good one.
- **Accept HMAC algorithms or follow the token's `alg`.** That is the classic
  JWT confusion: a public key used as an HMAC secret, or `none`. Algorithms are
  pinned per issuer instead.

## Consequences

- **A bearer the server cannot verify now fails.** A CLI user who sets
  `DISCOBOX_TOKEN` today, where it is ignored, gets a 401 once this ships,
  even without `authRequired`, until the token is removed or its issuer is
  trusted. The release notes say so.
- **New outbound calls.** The server makes discovery and JWKS fetches. An
  issuer it cannot reach needs a static JWKS.
- **A bearer can be replayed.** An ID token presented to discobox works for
  anyone holding it until it expires. The required audience keeps a token
  minted for discobox from being replayed elsewhere, and a token minted for
  another relying party from being replayed here. Short-lived issuers (GitHub
  Actions, projected service-account tokens) bound the window. A long-lived
  token from a trusted issuer is a long-lived credential.
- **Trusting a shared issuer is only as narrow as its rules.** This is why a
  rule needs a matcher beyond the standard claims, and why the docs steer to
  immutable IDs.
- **What changes once this is built:**
  - `server/internal/auth/DESIGN.md` and `REVIEW.md`: the authenticator, the
    workload principal and its authorizer, the role's routes, and the
    never-step-aside rule;
  - `server/internal/resources` gains an OIDC trust resource with its own
    `DESIGN.md`;
  - the config `authRequired` doc;
  - the root `DESIGN.md`, where it names how callers authenticate;
  - user docs: setting it up with GitHub Actions (issuer
    `https://token.actions.githubusercontent.com`, a chosen audience, a rule
    on `repository_id`) and with a Kubernetes service account (its issuer, or
    a static JWKS, and a rule on `sub`).
