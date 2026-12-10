# 26-12-09-609 — An enrolled peer acts as a named user, in one project, with a role

- **Status**: Accepted with [#2321](https://github.com/discobox-ai/discobox/pull/2321). Narrows
  [26-10-07-005](26-10-07-005-discobot-asserts-who-a-person-is-and-discobox-keeps-no-users.md)
  §1 a second time, as
  [26-12-02-549](26-12-02-549-an-external-workload-presents-an-oidc-id-token-and-acts-in-one-project-with-a-fixed-role.md)
  did: discobox still keeps no users, membership rows or roles for people, but
  an enrollment, a trust record, now names the user a peer acts as, its
  project and its role. Takes up what
  [0095](0095-an-enrolled-iroh-id-is-a-managed-resource.md) §1 deferred
  (project scoping, "when a server has more than one user to map IDs onto").
  Nothing else in either changes.
- **Date**: 2026-12-09
- **Issue**: [#2309](https://github.com/discobox-ai/discobox/issues/2309)
- **Relates to**:
  [0140](0140-a-discobox-reaches-the-discobox-api-through-its-pool-with-a-fixed-role.md)
  §4 (a role is a fixed list of routes, the precedent for the roles here);
  [26-12-02-549](26-12-02-549-an-external-workload-presents-an-oidc-id-token-and-acts-in-one-project-with-a-fixed-role.md)
  §§4–5 (the workload principal and role, the shape a member takes);
  [0118](0118-whoever-serves-an-api-is-strict-and-whoever-reads-it-is-tolerant.md)
  (Proposed, deferred: tolerant clients, whose revisit condition this ADR
  starts to meet; see Deferred).

## Context

`discobox admin peer add <id>` enrolls a client on a server.
`IrohPeerAuthenticator` answers every enrolled peer as the server's default
user with `ScopeAll` (ADR 0095 §1). An enrollment carries only an ID and a
label (`model.Peer`).

So letting an engineer connect a client to a shared server hands them the
operator's whole identity: every box and terminal, secret approvals and
bindings, pools and providers, and enrolling more peers. Nothing can be
narrower, and nothing records which peer did what: `createdByUserId`, a
request's `decidedBy` and a binding's actor all name the default user.

26-10-07-005 keeps people in discobot and rejected "users, membership and roles
in discobox". 26-12-02-549 already narrowed that once for OIDC workloads: a
trust record (an issuer and its rules) maps a caller to one project and a fixed
role, and a federated `UserID` is what discobox records, with no user row. An
enrolled peer is the same kind of thing: a trust record the operator keeps on
the server, for a caller discobot never sees.

## Decision

### 1. An enrollment names a user, a project and a role

An enrollment is still a server-scoped trust record (ADR 0095 §1). It gains
three fields:

- **User**: the name the peer acts as, such as `alice`. Lower-case letters,
  digits, `.`, `_` and `-`, starting with a letter or digit, at most 63
  bytes. Several peers may name the same user (one engineer's laptop and
  desktop): they act as one principal, own the same boxes, and appear as one
  name in every record. A user is the name its enrollments share; there is no
  user row.
- **Project**: the one project the peer acts in, or none, which means every
  project and the server itself: the operator.
- **Role**: `viewer`, `member` or `admin` (§3). Required: there is no default,
  so full access is never given by leaving a flag out.

A peer enrolled in a project has a user; a peer enrolled on the whole server
has none. The combinations allowed:

| Role | Project | User |
|---|---|---|
| `viewer`, `member` | required | required |
| `admin` | a project | required |
| `admin` | none: the whole server | none: acts as the default user |

An `admin` of the whole server is exactly today's enrollment: the operator's
own client, acting as the default user. It is what the `authorized_ids` file
still grants, and what every enrollment made before this is (§6).

### 2. The principal, and what records name

`IrohPeerAuthenticator` reads the peer's enrollment on every request, as it
checks admission today, and builds the principal from it:

- **The whole server**: the default user with `ScopeAll`, as today.
- **A project**: a `PrincipalTypeUser` with `UserID` `peer:<user>`, `Role` the
  enrollment's role, `ProjectID` its project, `IrohPeer` the peer, and
  `ScopeAll` for `admin` alone.

The `peer:` prefix is reserved to enrollments. It cannot equal the default
user (`user_default`) or 549's federated IDs, and discobot is not to issue it.

That `UserID` is what discobox already records wherever it records a
principal, so nothing new is written to name the peer's user:

- `createdByUserId` on the boxes it creates, which is also what a member's
  "own boxes" are (§3);
- a secret request's `decidedBy`, a trust request's, an adoption or API-access
  request's;
- a binding's history (`Principal.Actor`), and the boxes a box it created goes
  on to create (`ActingUserID`).

No member row is written for it. A named peer reaches projects by its
enrollment, never by membership (§4).

### 3. Three roles, each a fixed list of routes

A role is decided by the route, and no grant is read, as the sandbox role is
(ADR 0140 §4). A **`PeerRoleAuthorizer`** answers every request a `viewer` or
`member` makes, and only those, ahead of every authorizer that admits by
membership or by being authenticated, as `SandboxRoleAuthorizer` does. What its
role does not list is refused, including `/ssh/connect`, `/peers` and
`/shutdown`.

- **viewer** reads, in its project:
  - the project, its boxes (list, get) and its sandbox event stream;
  - on any box: its terminals' listing, records, transcript, screen, events
    and resource use, waiting on a terminal to exit, its services and their logs, its provisioning log, and
    the files API's reads (stat, list, content, archive);
  - the project's pools (narrowed to the fields a discobox is sent, ADR
    26-11-23-743), skills sources and harness configurations;
  - and the server's read-only catalogs (`/harness-definitions`,
    `/providers/catalog`, `/server`, `/server/peer`) and `GET /projects`,
    which answers its one project.
- **member** is a viewer that also creates boxes and uses the boxes it
  created (`CreatedByUserID` is its `UserID`):
  - creates a box;
  - on a box it created: its terminals (create, start, attach, input,
    delete), the files API's writes, power (start, stop, restart, suspend,
    repair, upgrade, reprovision), archive, meta, its services' start, stop
    and restart, HTTP to its ports, TCP and UDP tunnels, and delivering its
    source (the pin, the push into its origin, `complete-source-push`, and the
    anonymous pull of a source's remote).

  This is 549's workload role, held to the same floor, for a person: a member
  never acts on another user's box, and its create gives a box no authority
  its creator does not hold. The create is checked against a list of the
  fields a member may set, so a field added later is refused to it until it
  is classified. Off that list are secret bindings, inline secrets and
  `DiscoboxAPI`, and the box's own egress level, which is merged with the
  project's, pool's and harness's and so would widen what an admin set. A
  secret reaches a member's box only through a binding an admin made, such
  as on the project.
- **admin** holds `ScopeAll`. In a project it is what discobot's assertion is
  (26-10-07-005 §2): every route of that project, and of the server only what
  an asserted person reaches (`assertedAllowedPaths`) and the read-only
  `/server` and `/server/peer` a viewer reads, less creating projects.
  Like an asserted person, it is not a `DirectUser` (§4), so it does not
  reach `/ssh/connect`: an SSH key it enrolls in its project is one its own
  client cannot connect with. Giving project-bound principals SSH is left to
  a decision for both together.
  With no project it is the operator, the default user: every project it is a
  member of, and the server's routes.

Neither viewer nor member reaches any secret route: secrets, bindings,
requests and their approval, refreshes, trust requests, adoption and
API-access requests, the audit routes, providers, gateways and SSH keys. So
"approvals stay with whoever holds the secret" holds as the sandbox role holds
it: a member holds no secret, so it approves none. A member's box files its
requests through the agent credentials protocol as any box does, and an admin
answers them.

### 4. Project access without member rows

`ProjectAuthorizer` treats a peer enrolled in a project as it treats a
discobot assertion: its project and no other, `default` meaning that one, and
no member row read. `GET /projects` answers such a peer with that project
alone. The operator's peers read membership as the default user does, because
they are the default user.

`DirectUser` (the CLI's own user: SSH, and a secret's account metadata) is a
user principal that is neither asserted nor bound to a project: the default
user, however it arrived. A peer enrolled in a project is not one.

### 5. Enrolling stays the operator's

`/peers` (list, enroll, revoke) is reached only by a principal holding the
whole server: the default user, over any transport, or an admin enrollment
with no project, which is the default user. A viewer, a member or a project's
admin is refused all of it, listing included.
So a peer is never enrolled with more than its enroller holds: only someone
who holds everything enrolls.

The CLI is `discobox admin peer add <id> --role viewer|member|admin
[--user <name> --in-project <project>]`, and `peer ls` shows each enrollment's
user, project and role. Re-scoping an enrollment is removing it and adding it
again; there is no update route.

### 6. Upgrade: every existing enrollment is the operator's

The three fields are new columns. `role` defaults to `admin` and the other two
to empty, so every enrollment made before this, and every `authorized_ids`
entry, is an admin of the whole server acting as the default user: what it was.
Nobody is locked out by the upgrade. The user docs say how to re-scope one.

Admission reads `authorized_ids` before the table, and a peer in the file is
the operator whatever a row says. So enrolling a file ID with less than admin
of the whole server is refused, naming the file: a narrower row would be
listed and never applied. Narrowing it is taking it out of the file first.

A downgrade fails open: a server from before this reads every row as the
default user with `ScopeAll`, viewers and members included. Downgrading the
server past this is not supported, as
[26-10-02-393](26-10-02-393-a-credential-request-and-its-grant-may-name-several-hosts.md)
said of its own columns; failing closed would take moving narrowed peers to a
table an older server cannot see. The user docs say to revoke narrowed peers
before going back instead.

## Deferred

- **A member holding secrets.** A member that creates its own secrets, binds
  them to its own boxes and answers its boxes' requests for them would need
  each secret to record who holds it, and the secrets service to check it on
  approve, where the secret is named in the body rather than the route.
  Revisit when members need to bring their own credentials, rather than use
  the project's.
- **Live read-only attach for a viewer.** There is no attach that carries
  output and refuses input; a viewer reads a terminal's screen and
  transcript instead. Revisit when watching a terminal live is what viewers
  need.
- **More than one project per enrollment.** Revisit when one person must act
  in two projects and two enrollments will not do.
- **A project's admin enrolling peers into its project**, no wider than
  itself. Revisit when projects have owners other than the operator to
  delegate it to (549's reason for keeping rules with the operator).
- **A role per OIDC rule.** 549's rules map a token to the workload role,
  which is the member role's floor for a workload. Giving a rule a role from
  this ADR's list is the step that makes the two one model. Revisit when a
  workload needs a viewer's or an admin's reach.
- **A named admin of the whole server.** It would be a second operator with
  its own user ID, which every membership read (the project listing, the
  default project, copying a project) would have to learn not to ask about,
  for attribution between people who already hold everything. Revisit when a
  server has more than one operator and telling them apart in its records
  matters.
- **Clients that keep working against a newer server**
  ([0118](0118-whoever-serves-an-api-is-strict-and-whoever-reads-it-is-tolerant.md)).
  Peers handed to engineers are several people's CLIs on one server, the
  condition 0118 waits for. This ADR does not take it up: an enrolled
  engineer upgrades their CLI with the server, as the operator does, and a
  breaking client is still the signal to (see Consequences). Revisit when a
  shared server's clients cannot be upgraded with it.
- **Recording who enrolled a peer** (0095 §1 deferred it to "more than one
  user"). The enroller is always a whole-server principal here, so the record
  would almost always name the operator.

## Alternatives rejected

- **Users in discobox, with peers (and later OIDC subjects) grouped under
  them.** It supersedes 26-10-07-005 §§1, 3 and makes discobox a second
  identity model beside discobot's, to be kept in sync, for a need a name on
  the trust record meets: peers sharing a user name already act as one
  principal and own the same boxes.
- **Per-enrollment scopes or route lists.** A second authorization system,
  when three fixed roles, two of them drawn from roles that exist, cover what
  the issue asks. 549 rejected the same for rules.
- **A member acts on any box in its project.** A member's client is an
  engineer's laptop; typing into another person's box should take an admin.
  "Created by" needs no new column, and it is how 549 bounds a workload.
- **A default role.** Defaulting to `admin` keeps today's behaviour for a
  bare `peer add`, but makes full access what an omitted flag gives;
  defaulting to `viewer` silently changes what the bootstrap `peer add` on a
  server host does. Required, it is always said out loud.
- **Keep the default user's ID and record the peer beside it.** Every record
  would need a second field, and a member's "own boxes" could not be told
  apart from the operator's.
- **Migrate existing enrollments to a narrower role.** It would lock out the
  operator's own clients on upgrade, the failure the issue rules out.

## Consequences

- An enrollment can be handed to an engineer without handing over the server.
  An admin enrollment is still the operator's whole identity, and is given on
  purpose.
- The `peers` table gains `user_name`, `project_id` and `role`. The API's
  `Peer` and `CreatePeerBody` gain `user`, `projectId` and `role`. The schema
  marks `role` optional in both, so the service, not the decoder, answers an
  enrollment without one, with a message naming the roles, and a client
  reads a peer listed with none, by a server from before this, as an admin of
  the whole server, which is all such a server has.
- This breaks older CLIs against a new server, which is
  [0118](0118-whoever-serves-an-api-is-strict-and-whoever-reads-it-is-tolerant.md)'s
  standing rule (compatibility across versions is not maintained) as
  [26-11-23-522](26-11-23-522-a-frozen-box-is-paused-everywhere-with-no-deprecated-alias.md)
  applied it: an older `peer add` is refused for naming no role, and an older
  `peer ls` fails to decode a peer with fields its copy of the schema does not
  have. The CLI replaces an older local server it starts, so the usual
  pairing is never mismatched.
- A box's `createdByUserId` can be `peer:<user>`. The console and CLI show it
  as they show any creator.
- Once built, these docs change: `server/internal/auth/DESIGN.md` (the peer
  principal, `PeerRoleAuthorizer` and its routes, `ProjectAuthorizer`'s peer
  branch, `/peers` held to the whole server), `server/internal/resources`'s
  peers notes, and the user docs on enrolling and re-scoping a peer.
