# 26-12-14-049 — A person signs in through a trusted issuer, and discobox grants what they may do

- **Status**: Proposed. Supersedes
  [26-10-07-005](26-10-07-005-discobot-asserts-who-a-person-is-and-discobox-keeps-no-users.md)
  §1 where it says discobox keeps no membership or roles for people, and
  [26-12-02-549](26-12-02-549-an-external-workload-presents-an-oidc-id-token-and-acts-in-one-project-with-a-fixed-role.md)
  §1 where it says a person's token acts only with the workload role,
  [26-10-31-694](26-10-31-694-a-providers-credentials-are-sealed-in-its-row-and-never-returned.md)
  §1 where it gives writing a provider to the role that administers a project's
  pools, [26-10-10-545](26-10-10-545-git-reaches-a-pool-only-from-a-client-and-is-cached-there-per-remote.md)
  §2 and §7 where they trust a project's members with each other's source and a
  cache's record of its remote, and
  [26-10-27-840](26-10-27-840-a-binding-may-hand-over-the-raw-value-held-in-memory-and-watched-for-at-the-proxy.md)
  §2 where a raw binding reaches every sandbox it covers. Workloads and discobot's
  people are unchanged.
- **Date**: 2026-12-14
- **Issue**: [#2502](https://github.com/discobox-ai/discobox/issues/2502)

## Context

A team wants to share one discobox server. People sign in with the company's
identity provider, WorkOS in the first deployment, and share projects with each
other.

Today a person is either the operator, who can do everything, or someone discobot
vouches for. The server does verify OIDC tokens (26-12-02-549), but treats every
caller as a workload with one fixed role. Projects have a `project_members` table
with a `role` column, but nothing reads the role, and only a project's creator is
ever added.

## Decision

### 1. A valid token from a people issuer is a person

A trusted issuer is either for **workloads**, as every issuer is today, or for
**people**. The operator chooses when adding it, and it does not change after.

- **A token from a people issuer needs no rule.** If its signature, issuer, expiry
  and audience are valid (26-12-02-549 §3), the caller is a person. A people issuer
  refuses rules.
- **The audience is the check that the token was meant for this server.** Nothing
  else in the token is checked, so the audience must be one that only this server
  uses. If other apps share it, their tokens work here too.
- **With WorkOS, that audience is the server's address**, which the operator registers
  there as a resource indicator. Whatever signs people in must ask for it (`resource`,
  RFC 8707) every time it gets a token, including each refresh. Otherwise WorkOS puts
  in an audience that every app in the environment shares, and the token is refused.
- **Who may use the server is the identity provider's to decide.** Someone who
  should not have access is deleted there. They can get no new token, and the one
  they have soon expires.
- **A person's ID** is built from the issuer and the token's `sub`, with a prefix of
  its own. A sandbox records only its creator's ID, and §3 has to tell a person's from
  a workload's. Discobot cannot assert an ID with that prefix, as it cannot a
  workload's. Discobox keeps no record of people beyond the roles it gives them.
- **A person is a new kind of caller in the code.** Of the two kinds of user there
  today, one can list every project and the other can use SSH. Every check of who is
  calling is decided again for people, including those that limit only sandboxes or
  workloads, and those that fall back to the default user. Until then it refuses them.

How a person gets a token is not part of this decision. The CLI sends one with
`--token` or `--token-file`, as it does today.

### 2. Three roles in a project

| Role | What it allows in the project |
|---|---|
| `project_view` | Read it. Never a secret's value, nor what can contain one: a sandbox's output, the values of environment variables, and recorded traffic. |
| `project_member` | Also create sandboxes, and do anything in their own, including exec. |
| `project_admin` | Also everything else in the project: its settings, pools, secrets, harnesses and members, and everyone's sandboxes. |

- **Roles are kept in `project_members`**, one for each person in each project. A
  person with no role in a project cannot see that it exists.
- **Only a `project_admin` gives a sandbox more access.** A member cannot bind a
  secret to a sandbox, even their own, or turn on its discobox API access. When a
  sandbox asks for either, or for anything else a person must approve, only a
  `project_admin` can answer. A sandbox that an admin let hand a secret on can still
  give it to the sandboxes it leads, as today.
- **Anything that changes the project needs `project_admin`**, such as saving a
  harness change.
- **Through the API, source is private to the sandbox it is in.** A member delivers
  and reads source only in their own sandbox's part of the pool's shared Git cache, as
  a workload does. The rest of the cache needs `project_admin`, and `project_view`
  reads no source.
- **Every project route names the role it needs, in one table.** A route that is
  not in it is refused, and a test fails for one that is missing. The authorization
  layer decides from the role, and for a member, from who created the sandbox.
- **Some limits are on what a request or an answer contains**, which a table of
  routes cannot see. Tests cover each:
  - A member who creates or changes a sandbox cannot set its secrets, including one
    written into the request, its bindings or its API access. When they import one,
    its secrets are left out with a warning.
  - Gateway header values, and the contents of harness files, are shown only to a
    `project_admin`. The values of a sandbox's environment variables are shown to its
    creator as well.

### 3. A member's sandbox never gets a secret's real value

A sandbox normally gets a placeholder for a secret. The pool's proxy swaps in the
value, and only for requests the secret's routes allow. So a member can work inside a
sandbox that has secrets, and use them, without seeing one.

The exception is raw delivery (26-10-27-840), which puts the value in the sandbox,
where its routes cannot be relied on. **A sandbox created by a person who is not a
`project_admin` is never given a raw secret.**

- **It does not matter how the secret would reach it:** bound to the sandbox, its
  harness or the project, or handed on by a sandbox that leads it. A sandbox that a
  member's sandbox creates counts as the member's.
- **The sandbox starts without that secret, and says so.** One that is bound to the
  project does not stop members from working.
- **The server checks the creator's role each time it hands over a raw value.** A test
  covers each way one can arrive.

### 4. Anyone can create a project

- **Any person may create a project, and becomes its `project_admin`.**
- **A `project_admin` gives any person any role in that project**, changes it, or
  removes it. They name the person by ID.
- **A project always keeps one `project_admin`.** Removing or demoting the last is
  refused. The check and the write lock the project's row, so two admins cannot
  remove each other at once.

### 5. The operator

The operator administers the whole server. Who that is does not change: the
default user, or an enrolled iroh peer. Three things do:

- **The operator reaches every project.** Today they are refused in a project they
  are not a member of, which would be every project a person creates. Their default
  project must still be one they are a member of, and they cannot be removed from it,
  because the server looks it up that way when it starts.
- **The operator's project list shows every project.** Names are unique only for each
  owner, so the CLI refuses a name that matches more than one project and asks for
  the ID.
- **Only the operator reaches what is not a project's.** People may list and create
  projects, and read the server's info and catalogs. Issuers, rules, peers and
  shutdown are refused, where today any signed-in user reaches them.

Some things inside a project stay the operator's, because they reach the server's
own machine: writing provider instances, a pool's console, host logs and profiling,
the guest-image rebuild, SSH keys and SSH.

**The server does not contact private addresses for a person.** It renews an OAuth
secret at whatever address the secret names, and anyone who signs in can store one.
So an address a person gives must be public, or one the operator has listed, as a
provider's must today.

- **It is checked on every connection**, including a redirect, and an address that a
  registry names.
- **A secret or a harness records whether a person set its address**, because a
  renewal, or a later fetch of a harness's files, has no caller to ask about. A
  person's copy of a project counts as theirs. Addresses stored before this count as
  the operator's, and keep working.
- **The operator's registry logins are not used for an image a person names.**
  Otherwise anyone could read the operator's private images.

A server that people share sets `authRequired`. Without it, anyone who leaves out
their token is the operator.

### 6. New projects get the default providers

A project with no provider can run nothing, and its admin cannot add one (§5). So
**the operator marks provider instances as default, and every project a person
creates gets a copy of each.** Its admin makes pools on them, but cannot change
them or read their credentials.

- **None is marked until the operator does it**, including the one the server
  installs on first start. Every person can run sandboxes on a default provider, so
  it must be a choice.
- **On `docker` and `vz`, a sandbox is not fully separated from the server's
  machine.** Marking one trusts everyone who can sign in with that machine. The
  server allows it, with a warning that says so.
- **On `boxd` and `archil`, every copy uses one account**, and a pool's machine can
  control all of that account's machines. Someone who broke out onto one could reach
  other people's projects, so marking either gets the same warning.
- **A default that cannot be copied is skipped**, such as one whose backend is down.
  The project is still created, and the answer names what was skipped. The operator
  can add it later. A disabled default is not copied.
- **A person copying a project gets its harnesses and the secrets bound to them or to
  the project**, and needs `project_admin` in it. Copying providers or pools stays the
  operator's, so a provider the operator gave one project does not spread.

### 7. `/projects/default`

It is refused for people, who name the project instead, and so is changing which
project is the default. The default is a mark on the project, not on the person, so
a shared project could not be one person's default without being everyone's.

### 8. Upgrading

- **Existing members become `project_admin`.** They are the projects' creators, and
  already have full access. The roles written today, `owner` and `member`, are read
  that way, because an older server sharing the database still writes them.
- **An older server refuses people.** It knows a people issuer only as one with no
  rules, and refuses its tokens. A test covers it.
- **The operator adds a people issuer once every server is upgraded.** An older server
  can still act for a pool or renew a secret, and does not know §3 or the address
  rule. The docs say so.

## Trust within a project

The security boundary is the VM, not a sandbox's container (#1781), and the
sandboxes of a pool usually share one. So `project_member` limits what someone does
through the API, not what they could reach by breaking out of a sandbox.

Without breaking out, they can also read and change what a pool's sandboxes share
today: the build cache, and the agent memory kept for each source. An admin's sandbox
uses those too. The docs say to make someone a member only if they are trusted with
the whole project.

**Giving a member's sandbox a secret trusts them with what its routes allow.** Routes
say where a secret can be sent, not what it is used for. A secret that reaches a code
host can do there whatever its token can. One bound to a project or a harness goes to
every member's sandbox with no approval, so binding it there trusts every member. The
docs say this where they explain binding and approving.

## Deferred

- **Signing in from the CLI**, and a way for people to find their ID or be picked
  by name.
- **Operators who sign in with a token.** Revisit when the operator doing everything
  becomes a burden.
- **Ending what someone holds open when their role is removed.** Their next request
  is refused, but an open terminal or event stream finishes, as for a workload
  today. Revisit when a team needs a removal to take effect at once.
- **SSH for people.** It stays the operator's. Revisit when a member needs it.
- **Limits on what a person can create.** Revisit when projects or pools cost a team
  more than it expects.

## Alternatives rejected

- **Giving people permissions through OIDC rules.** Only the operator writes rules,
  so nobody could share a project of their own.
- **Requiring a WorkOS organization (`org_id`).** Everyone who can sign in to WorkOS
  may use the server, so it would add nothing. Someone who should not is deleted.
- **Roles from the identity provider's token.** WorkOS is to say who someone is. Its
  roles could not differ by project, or be given by a project's admin.
- **Keeping members out of sandboxes that have secrets.** A member chooses what their
  agent does, so they could use the secret anyway. It would also take away their
  agent's terminal as soon as a secret was approved.
- **A user table.** It would copy the identity provider, and have to be kept in step
  with it.

## Consequences

- **Anyone who can sign in to the identity provider can create projects and run
  sandboxes** on the default providers. Opening sign-up there opens the server.
- **Any app in the same WorkOS environment can ask for a token for this server**, once
  someone signs in to it. The operator trusts every app there, or gives discobox its
  own environment.
- **How WorkOS sets the audience was tested on 2026-12-15**, with a public app in
  staging. Signing in through a browser gave the server's address. Signing in with a
  code gave the shared audience, even when the address was asked for, until the first
  refresh that asked for it. An address that was not registered was refused.
- Removing someone from a WorkOS organization does not stop them. In a test on
  2026-12-15, a deactivated member could still sign in. They must be deleted.
- A default provider's credentials are copied to each project, so changing them
  means changing each copy.
- Sandboxes keep running after their creator loses access. A `project_admin` or the
  operator archives them.
- A server with no people issuer works as it does today, apart from the operator
  reaching every project.
- Once this is built, `DESIGN.md` in `server/internal/auth`,
  `server/internal/resources/oidc` and `server/internal/resources/projects` describe
  people, roles and default providers, and the docs cover setting up WorkOS and
  sharing a project.
