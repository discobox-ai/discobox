# 26-12-14-049 — A person signs in through an identity provider, and a project's admins grant their role

- **Status**: Accepted. Supersedes
  [26-10-07-005](26-10-07-005-discobot-asserts-who-a-person-is-and-discobox-keeps-no-users.md)
  §1 where it says discobox gains no membership or roles for people, and
  [26-12-02-549](26-12-02-549-an-external-workload-presents-an-oidc-id-token-and-acts-in-one-project-with-a-fixed-role.md)
  §1 where it says a person's token acts only with the workload role. Narrows
  [0140](0140-a-discobox-reaches-the-discobox-api-through-its-pool-with-a-fixed-role.md)
  §4 (a sandbox whose creator lost their role is refused, §3 here);
  [26-10-27-880](26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md)
  §9 and
  [26-12-01-790](26-12-01-790-a-discobox-asks-for-discobox-api-access-and-a-person-turns-it-on-until-turned-off.md)
  §2 (only a `project_admin` sets or approves a sandbox's discobox API access);
  [26-11-03-970](26-11-03-970-a-discobox-adopts-another-as-its-child-when-a-person-approves.md)
  §3 and §7 (a person answers an adoption, and does anything to any box,
  only as a `project_admin`, and an adoption is refused across a member's
  boxes, §3 here);
  [26-10-27-840](26-10-27-840-a-binding-may-hand-over-the-raw-value-held-in-memory-and-watched-for-at-the-proxy.md)
  §2 and
  [26-12-09-907](26-12-09-907-a-lead-hands-a-value-on-raw-only-under-a-delegation-that-passes-it-on-raw.md)
  §1 (no raw value reaches a member's sandbox, however it is bound or handed on);
  [26-10-31-694](26-10-31-694-a-providers-credentials-are-sealed-in-its-row-and-never-returned.md)
  §1 and
  [26-11-11-080](26-11-11-080-each-disco-vm-driver-is-a-provider-type-of-its-own-name-configured-by-its-own-fields.md)
  §3 (writing a provider instance is the operator's, not any project member's);
  and [26-10-10-545](26-10-10-545-git-reaches-a-pool-only-from-a-client-and-is-cached-there-per-remote.md)
  §2 and §7 (a member reaches source only through their own sandboxes).
  Extends [26-12-10-585](26-12-10-585-revoking-a-peer-ends-the-requests-it-holds-open.md)
  to people: what a person holds open ends when their role is removed or
  narrowed (§9 here). Workloads, enrolled peers, and discobot's people are
  unchanged. Narrowed by
  [26-12-29-690](26-12-29-690-discobox-trusts-no-discobot-assertion-and-always-refuses-a-request-that-carries-one.md):
  every Discobot assertion is refused, not only one naming a person's ID (§1),
  and the rules here for discobot's people apply to nobody who signs in.
- **Date**: 2026-12-15
  Accepted by merging #2525, 2026-12-16
- **Issue**: [#2502](https://github.com/discobox-ai/discobox/issues/2502)

## Context

A team wants to share one discobox server. Each person signs in with the
company's identity provider, WorkOS in the first deployment, and shares
projects with some of the others.

Today a caller is one of these:

- the operator: the default user, or an enrolled iroh peer acting as it
  (ADR 0095 §1), with `ScopeAll`;
- a person discobot asserts, held to the project the assertion names
  (26-10-07-005 §2);
- a workload, whose OIDC token matches a rule and acts in one project with a
  fixed role (26-12-02-549, `auth/workload.go`);
- a sandbox, calling through its pool with the sandbox role (0140), acting as
  the user who created it (`auth/authenticators.go`, `SandboxForwardAuthenticator`);
- a project SSH key's holder, with four exec and connect scopes
  (`sshd/server.go`).

`project_members` has a `role` column. Nothing reads it, and only a project's
creator is ever added, as `owner` (`resources/projects/service.go`,
`service/defaults.go`), or as `member` when the store fills an empty role
(`store/projects.go`, `CreateProjectMemberIfNotExists`). The operator is
refused a project that has no member row for it (`auth/authorizers.go`,
`ProjectAuthorizer`).

The server already verifies OIDC tokens against trusted issuers, and an
issuer's URL cannot be changed once it is added (`resources/oidc/service.go`).

## Decision

### 1. A valid token from a people issuer is a person

A trusted issuer is for workloads, as every issuer is today, or for people.
The operator chooses when adding it, and it cannot change afterwards.

- **A token from a people issuer needs no rule.** If its signature, issuer,
  expiry, and audience verify (26-12-02-549 §3), the caller is a person. A
  people issuer refuses rules.
- **The audience is the only check that the token was meant for this server.**
  It must be one that only this server uses: with WorkOS, the server's
  resource identifier (RFC 8707), which the operator registers there.
  Whatever gets the token asks for that resource on every request, refreshes
  included. A token carrying the environment's shared audience is refused.
- **Nothing else in the token is checked**, including a WorkOS organization.
  Who may use the server is the identity provider's to decide, and someone who
  should not is deleted there. A machine-to-machine token from that issuer
  with this audience is a person too, named by its `sub`.
- **People need `authRequired`.** The server refuses to add a people issuer
  while `authRequired` is off, and refuses a people issuer's tokens if it is
  turned off later. Without it the default-user authenticator answers every
  request that leaves out its token (`server/router.go`), so a person would be
  the operator by leaving theirs out.
- **People need an iroh endpoint.** With `authRequired` on, the operator
  reaches the server only as an iroh peer: the default user is gone, and
  operator tokens are deferred. The server refuses to add a people issuer
  without an iroh endpoint in `listen`, and refuses to start with a people
  issuer and none. The startup check that accepts any trusted issuer in place
  of an iroh endpoint (`server/server.go`) stops counting a people issuer. So
  the operator enrolls their own peer first, then adds the people issuer.
- **A person's ID is built from the issuer URL and the token's `sub`**, with a
  prefix of its own, as a workload's is built with `oidc:`. A sandbox records
  only its creator's ID, and §3 tells a person's from anyone else's by the
  prefix. A discobot assertion naming an ID with that prefix is refused, as
  one naming an `oidc:` ID is (`auth/discobot/assertion.go`). Discobox keeps
  no record of people beyond the roles it grants them.
- **A person is a new kind of principal.** Every check that branches on who
  is calling is decided again for people, including those that limit only
  sandboxes or workloads and those that fall back to the default user. A
  check not yet decided refuses a person.

How a person gets a token is not part of this decision. The CLI sends one
with `--token` or `--token-file`, as it does today.

### 2. Three roles in a project

| Role | What it allows in the project |
|---|---|
| `project_view` | Read it, without any secret's value, a sandbox's output, the values of environment variables or harness files, recorded traffic, or source. |
| `project_member` | Also create sandboxes, and do anything in the sandboxes they created, including exec, files, ports, and source. |
| `project_admin` | Also everything else in the project: its settings, pools, secrets, harnesses, and members, and everyone's sandboxes. |

- **Roles are kept in `project_members`**, one row for each person in each
  project, and are granted only to person IDs. A person with no row cannot see
  that the project exists.
- **These roles are for people.** The operator counts as `project_admin` in
  every project, whether or not it has a row there. Workloads, discobot's
  people, and sandboxes keep the rules they have today. Where this ADR says
  "a person who is not a `project_admin`" it means a person ID with no
  `project_admin` row; no other creator or caller is one.
- **A member's sandboxes are those whose creator is that member.** A sandbox
  that one of their sandboxes created records them as its creator already.
- **Only a `project_admin` gives a sandbox more access.** A member cannot set
  a sandbox's secrets, written into the request or bound, its discobox API
  access, its own egress level, or its passthrough, even on their own
  sandbox. Each of these lets a sandbox reach further than the project's
  admins chose. A person's request for any of them is refused, and a
  sandbox's request for any of them, or to adopt another sandbox, is answered
  by a person only with `project_admin`. The operator and discobot's people
  answer as they do today. A lead that an admin let hand on a secret still
  hands it to the sandboxes it leads, within §3.
- **Anything that changes the project needs `project_admin`**, such as saving a
  harness change.
- **Source is reached through the sandbox it is in.** A member delivers and
  reads source only through their own sandboxes' routes, as a workload does.
  The pool's Git caches need `project_admin`. #2338 asks whether a push into a
  shared cache key can change what another person's later sandbox receives.
  That is open: the implementation traces it, and if it can, the cache key
  takes the creator into account before members share a pool.
- **Every project route names the role it needs, in one table.** It replaces
  the project membership check for people. A project route missing from the
  table is refused, and a test that walks the router's routes, the hand-wired
  ones (`server/sandbox_events.go`) and `/rex/{projectId}` (#2489) included,
  fails for one that is missing.
- **The authorization layer decides what it can read before the handler
  runs**: the route's role, and for a member, who created the sandbox the route
  names. The service layer decides what depends on the request body or the
  answer, and asks the auth package whether the principal holds a role, never
  reading `project_members` itself. Tests cover each of these:
  - a member's create or update that sets secrets, bindings, discobox API
    access, egress, or passthrough is refused, and an import drops the
    secrets with a warning;
  - listings and the event stream filter what `project_view` may not read;
  - gateway header values are shown only to a `project_admin`, and the values
    of a sandbox's environment variables, and its prompt, to its creator and
    to admins.
- **A sandbox reads no more than its creator.** The sandbox role's
  project-wide reads, the sandbox listing and the event stream
  (`auth/authorizers.go`, `sandboxRole`), return full sandbox models. For a
  sandbox whose creator is a person, they are filtered by that person's role
  as the person's own reads are, so a member's agent does not read other
  people's environment values or prompts.

### 3. A member's sandbox never gets a secret's real value

A sandbox normally gets a placeholder for a secret. The pool's proxy puts in
the value, and only on the routes the secret allows. A member can work in a
sandbox that uses secrets without seeing one.

Raw delivery (26-10-27-840) puts the value itself in the sandbox, where its
routes cannot be relied on. **A sandbox is never given a raw value if its
creator, or the creator of any sandbox leading it at any depth, is a person
who is not a `project_admin` when the value is handed over.** A sandbox the
operator, a workload, or one of discobot's people created, led only by such
sandboxes or an admin's, gets raw values as it does today
(`resources/secrets/service.go`).

- **How the value would arrive does not matter:** bound to the sandbox, its
  harness, or the project, or handed on by a lead under 26-12-09-907.
- **The server checks at each handover**, including each refresh. A sandbox
  that fails it starts without that secret and says so. A value handed over
  before its creator lost the role stays in that sandbox's memory until it
  restarts.
- **Adoption cannot move a sandbox under a member.** If any sandbox in the
  requester's lead chain, the requester included, was created by a person who
  is not a `project_admin`, then every sandbox in the child's subtree, the
  child included, must have been created by such a person too. Otherwise the
  member's sandbox would reach a raw value through a child's terminal, files,
  and ports (`auth/authorizers.go`, the sandbox role's `childDiscobox`
  routes), directly or through a child that leads the holder. The adoption
  check reads both trees and refuses it under the project's lock
  (`store/adoptions.go`, `checkAdoptionTx`). A demotion after the adoption is
  covered by the raw check above, which reads the whole lead chain at each
  handover.
- **A sandbox whose creator is a person with no role of `project_member` or
  above is cut off.** Its every discobox API call is refused, and the server
  refuses to resolve any secret for it, so the pool's proxy stops putting in
  values (`resources/secrets/service.go`, the resolve path). Removing someone
  from a project stops what their sandboxes do with the project's API and
  secrets. Their sandboxes keep running until an admin archives them.

The sandbox role and secret resolution read the creator's role for these
checks and the read filter in §2, and for nothing else. Tests cover each way
a raw value can arrive, adoption with mixed creators in either tree, and the
API call and secret resolution of a sandbox whose creator was removed.

### 4. Anyone can create a project

- **A person may create a project, and becomes its `project_admin`.**
- **A `project_admin` gives any person any role in that project**, changes it,
  or removes it. They name the person by ID.
- **A project keeps at least one `project_admin`.** Removing or demoting the
  last one is refused. The check and the write run in one transaction that
  locks the project's row, so two admins cannot remove each other at once.

### 5. The operator, and what stays theirs

The operator is who it is today: the default user, or an enrolled iroh peer.
Peers keep acting as the operator (ADR 0095 §1), and this decision adds no
narrower peer role.

- **The operator reaches every project**, and their project list shows every
  project. Names are unique only for each owner (`model.Project`), so anyone
  in several owners' projects can see one name twice. The CLI refuses a name
  that matches more than one project and asks for the ID.
- **The operator's default project stays one they are a member of.** The server
  finds it through membership when it starts. Moving the default flag to a
  project the operator is not a member of is refused, and so is removing the
  operator from their default project.
- **Server routes are the operator's.** People reach what discobot's people
  reach today (`assertedAllowedPaths`): listing and creating projects and the
  read-only catalogs. Issuers, rules, peers, the server's own settings, and
  shutdown are refused to people, as they already are to workloads and
  asserted people.

**Anything that uses what the server itself holds is the operator's.** Anyone
who signs in can be the admin of a project they create, so this applies to
admins too. The server holds its environment, its files, its local Docker
daemon, its registry logins, and its place on the network. A setting that
would make the server use one of these on a person's behalf is either refused
to people or checked by the address rule below. What this covers today:

- writing provider instances, which can name the server's Docker daemon or
  bind its socket (`providers/docker/provider.go`);
- a pool's console, host logs, profiling, and the guest-image rebuild;
- SSH keys and SSH;
- a pool's outbound proxy mode `inherit`, which hands the pool the server's
  proxy settings, their credentials, and its trust store
  (`pkg/pooloutbound/config.go`). People may set `direct`, or `explicit`
  with a proxy under the address rule. A pool that sets no mode gets the
  operator's configured default, as every pool does;
- an image a person names. It is never read from the server's local daemon,
  which `InspectBundle` looks at first today
  (`resources/harnessconfigs/image.go`), and never pulled with the operator's
  registry logins.

The implementation lists every field this rule covers. A test refuses each
one for a person, and a field added later is classified when it is added.

**The address rule.** The server does not connect to a private address that a
person gave it, unless the operator allowed that address, as a provider's
endpoint is checked today (`sandbox.EndpointPolicy`). This covers an OAuth
secret's token address, which the server renews with no caller present, an
explicit proxy, and a registry.

- **It is checked when the server dials**, so a redirect, a registry's token
  address, and its blob addresses are each checked. Clients that use the
  default transport today, the OAuth renewal client
  (`resources/secrets/renew.go`) and the registry client, dial through the
  policy instead.
- **Through the operator's own proxy, the proxy decides**, as it does for
  providers today: the server refuses only a literal private address there.
  An operator whose proxy reaches private addresses restricts it there.
- **A secret, harness, or pool records whether a person set its address or
  image**, because a renewal or a later fetch has no caller to ask. A person's
  copy of a project counts as set by that person. Addresses and images
  stored before this count as the operator's, and keep working.

### 6. New projects get the default providers

A project with no provider can run nothing, and its admin cannot add one (§5).
So **the operator marks provider instances as default, and each project a
person creates gets a copy of each.** Its admin makes pools on them, but cannot
change them or read their credentials.

- **None is marked until the operator marks it**, including the one the server
  installs on first start. Every person can run sandboxes on a default
  provider, so marking one is a choice.
- **On a provider whose pools run on the server's machine (`docker`, `vz`), a
  person's pool does not get the server's network.** Egress is open by
  default and the pool's proxy refuses only its own loopback (`proxy/dial.go`),
  so without a rule every person's sandbox would reach the server's LAN and
  the cloud metadata address. The pool's proxy refuses any destination that
  resolves to an address that is not public, checked on the resolved address
  as the loopback refusal is, unless the operator allowed it. This applies to
  every pool on such a provider in a project where a person holds a role, and
  to every pool on a copied default provider. Adding a person to a project
  turns it on for that project's pools.
- **Breaking out of a sandbox on `docker` or `vz` still reaches the server's
  machine.** Marking one default trusts everyone who can sign in with that
  machine. The server allows it and warns that this is what it does.
- **On `boxd` and `archil`, every copy uses one account**, and a pool's machine
  can control all of that account's machines. Someone who broke out onto one
  could reach other people's projects, so marking either gets the same
  warning.
- **A default that cannot be copied is skipped**, such as one whose backend is
  down. The project is still created, the answer names what was skipped, and
  the operator can add it later. A disabled default is not copied.
- **Copying a project needs `project_admin` in it.** The copy gets its
  harnesses and the secrets bound to them or to the project. Providers and
  pools are not copied for a person, so a provider the operator gave one
  project does not spread. The new project gets the default providers.

### 7. `/projects/default`

People are refused the `/projects/default` alias, and setting which project
is the default. The default is a flag on the project, not on the person, so a
shared project cannot be one person's default without being everyone's. People
name their project by ID or name.

**The default project is the operator's, and people get no role in it
automatically.** It is an ordinary project to them. A person reaches it only
if the operator grants them a role there, and then names it like any other.
Making everyone a `project_member` of it would trust everyone who can sign in
with the operator's own project: its secrets reach members' sandboxes through
the proxy (Trust within a project), and its provider is the one the server
installed on first start, on the server's own machine, which §6 keeps from
people until the operator marks it default. A person who wants somewhere to
work creates a project (§4).

### 8. Upgrading

- **Existing members become `project_admin`.** They are the projects' creators
  and already have full access. A migration rewrites `owner` and `member` to
  `project_admin`, and the server reads both old values that way, since an
  older server sharing the database still writes them during a rolling
  upgrade. Each server start rewrites any such row again.
- **The column has no default, and an empty role is an error.** Today's
  `'member'` default would make an admin of any write that leaves the role
  out. Older servers always set the role themselves, so they are not affected.
- **An older server refuses people.** It sees a people issuer as one with no
  rules and refuses its tokens. A test covers it.
- **A people issuer is added only once every server is upgraded.** An older
  server sharing the database still acts for pools and renews secrets, and
  applies neither §3, the address rule, nor the cut-off of a removed
  person's sandboxes. Every server sharing a database keeps a `member/<id>`
  lease while it runs, renewed every few seconds, older ones included
  (`cluster/cluster.go`, `LiveMembers`). So each server records its version
  under its member ID, and adding a people issuer is refused while any live
  member has no version record or reports an older version. A server idle at
  that moment is still a live member, so it cannot slip past. Tests cover an
  older member and an unversioned one.
- **A rollback deletes the people issuer first.** An older binary started
  after the issuer exists cannot be refused by code it does not have, so the
  upgrade docs say to delete the people issuer before rolling back. A newer
  server checks the live members by the same rule while a people issuer
  exists. When one fails it, the server logs an error and marks the issuer
  impaired in its listing.

### 9. A removed or narrowed role ends what the person holds open

A person's role is read on every request, so their next request after a change
is refused or narrowed. What they already hold open, an event stream, an
attach, a tunnel, or HTTP to a port, ends too, the way a revoked peer's does
(26-12-10-585).

- **Every request a person makes is held**, as a peer's is: served with a
  context the server cancels when the request is no longer allowed. The
  registry of held requests moves out of `irohd` (`Admission.Hold`) into
  `internal/auth`, and peers and people share it.
- **The re-check runs the route's role check again**, against the person's role
  now: the role the route needs, and for a member's route, that they still
  created the sandbox it names. A request ends when that check fails, whether
  the person was removed or only narrowed, such as a member made
  `project_view` who holds an attach. This is #2368's requirement: a request
  ends once its principal is wider than what the person holds now, not only
  once they hold nothing.
- **A sandbox's held requests follow its creator.** When a person is cut off
  (§3), what their sandboxes hold open through the API ends as well.
- **An event stream ends on any change to its person's role**, because it was
  filtered by the role it opened with. The client reconnects and gets the new
  filter. Re-filtering a live stream is not attempted.
- **When it runs.** Changing or removing a role asks for a re-check at once on
  the server that made the change. Every server also re-checks every 15
  seconds, so a change made on another server takes effect there within that
  time, as a peer's revoke does under 26-12-08-417. No cross-server signal is
  added. The re-checks read the roles of all the people holding requests in
  one query.
- **A re-check that cannot answer ends nothing**, as 26-12-10-585 §3 says for
  peers: a store that does not answer leaves held requests open, and the next
  request is still refused.
- **A hijacked connection is closed when its context ends.** Today an attach,
  tunnel, or port connection whose handler does not watch the context outlives
  it (`Admission.Hold`'s comment). Each held route that hijacks its connection
  closes it on cancel, which also closes this gap for peers. A test covers
  each such route.

Peers stay the operator, so the case #2336 and #2368 describe for peers, a
request held under a wider principal than the enrollment now gives, does not
arise from this decision.

## Trust within a project

The security boundary is the VM, not a sandbox's container (#1781), and a
pool's sandboxes usually share one. `project_member` limits what someone does
through the API, not what they could reach by breaking out of a sandbox.

Without breaking out, members can also read and change what a pool's sandboxes
share: the build cache, and the agent memory kept for each source. An admin's
sandbox on the same pool uses those too. So §3 does not protect a raw value in
an admin's sandbox on a pool that members use. The docs say to make someone a
member only if they are trusted with the whole project, and to keep raw
bindings on pools that only admins use.

**Giving a member's sandbox a secret trusts them with what its routes allow.**
Routes say where a secret can be sent, not what it is used for. A secret bound
to the project or a harness reaches every member's sandbox with no approval, so
binding it there trusts every member. The docs say so where they explain
binding and approving.

## Deferred

- **Signing in from the CLI**, and finding a person by name. An admin adds
  someone by the ID the person gives them. Revisit when that is the common
  complaint.
- **Operators who sign in with a token.** Revisit when the operator's one
  identity becomes a burden.
- **SSH for people.** It stays the operator's. Revisit when a member needs it.
- **Limits on what a person can create.** Revisit when projects or pools cost
  a team more than it expects.
- **Keeping roles when an issuer's URL changes**, such as a move to a WorkOS
  custom domain. Every person's ID changes with it. Revisit when an operator
  needs to move one.

## Alternatives rejected

- **Permissions on OIDC rules.** Only the operator writes rules, so nobody
  could share a project of their own.
- **Requiring a WorkOS organization (`org_id`).** Everyone who can sign in to
  WorkOS may use the server, so it adds nothing. Someone who should not is
  deleted.
- **Roles from the identity provider's token.** WorkOS says who someone is. Its
  roles could not differ by project, or be given by a project's admin.
- **The first person to sign in becomes admin of the server.** The operator
  can already grant a role by ID, and two people signing in at once on two
  servers could both claim it.
- **Keeping members out of sandboxes that use secrets.** A member chooses what
  their agent does, so they could use the secret anyway, and their agent would
  lose its terminal as soon as a secret was approved.
- **Building a person's ID from the issuer record's ID.** The issuer URL
  cannot change in place, so a record ID protects against nothing the URL does
  not, and deleting and re-adding an issuer would lose every role.
- **Every person a `project_member` of the default project.** It would give
  everyone who can sign in the operator's project and its secrets, and the
  provider the server installed on its own machine. A person creates a
  project of their own instead (§7).
- **A user table.** It would copy the identity provider and have to be kept in
  step with it.
- **Leaving `authRequired` to the docs.** A server set up without it makes
  everyone the operator with no error.

## Consequences

- Anyone who can sign in to the identity provider can create projects and run
  sandboxes on the default providers. Opening sign-up there opens the server.
- Any app in the same WorkOS environment, including one with client
  credentials, can get a token for this server's resource and act as a person.
  The operator trusts every app there, or gives discobox its own environment.
- WorkOS's audience behaviour was tested on 2026-12-15 with a public app in
  staging (#2503). Signing in through a browser gave the server's resource
  identifier. Signing in with a device code gave the shared audience until the
  first refresh that asked for the resource. An unregistered resource was
  refused. A deactivated organization member could still sign in, so someone is
  removed by deleting them.
- A default provider's credentials are copied to each project, so changing
  them means changing each copy.
- Sandboxes keep running after their creator loses access, but cannot call the
  API or have secrets put in. A `project_admin` or the operator archives them,
  and the docs on removing someone say so.
- A server that people use reaches its operator only over iroh. The operator
  enrolls their own peer before adding the people issuer, and loses the
  default user's local access.
- People's sandboxes on `docker` and `vz` pools reach only public addresses
  and those the operator allows. A person who needs a private service on that
  network asks the operator to allow it.
- A server with no people issuer works as it does today, except that the
  operator reaches every project.
- Once this is built, `DESIGN.md` in `server/internal/auth`,
  `server/internal/resources/oidc`, and `server/internal/resources/projects`
  describe people, roles, and default providers, and the docs cover setting up
  WorkOS, sharing a project, choosing a role, and removing someone.
