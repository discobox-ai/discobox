# 26-12-29-690 — Discobox trusts no Discobot assertion, and always refuses a request that carries one

- **Status**: Accepted. Supersedes
  [26-10-07-005](26-10-07-005-discobot-asserts-who-a-person-is-and-discobox-keeps-no-users.md)
  except its §4 (OAuth refresh with a client secret) and its `authRequired`
  setting. Amends
  [26-12-02-549](26-12-02-549-an-external-workload-presents-an-oidc-id-token-and-acts-in-one-project-with-a-fixed-role.md)
  §6: a Discobot key no longer satisfies `authRequired`, and an assertion is
  refused with or without a bearer token
- **Date**: 2026-12-29
- **Accepted by merging [#2966](https://github.com/discobox-ai/discobox/pull/2966), 2026-12-30**
- **Issue**: [#2964](https://github.com/discobox-ai/discobox/issues/2964)
- **Relates to**:
  [26-12-14-049](26-12-14-049-a-person-signs-in-through-an-identity-provider-and-a-projects-admins-grant-their-role.md),
  which gave people a way to sign in without Discobot. Its decisions stay as
  they are.

## Context

Discobot was a separate front end for teams. It signed in its own users and
sent their requests to discobox. Each request carried a signed token, the
assertion, in the `X-Discobot-Assertion` header. The assertion named the user
and one project. Discobox checked the signature against a configured public
key and trusted Discobot to decide what the user could do (ADR 26-10-07-005
§§2 and 3).

Discobot's repository is archived. People now sign in to discobox with a token
from an identity provider, and hold a role in each project (ADR 26-12-14-049).
The Discobot path still works, and it costs three things:

- **A key that can name any user.** Whoever holds the private key matching
  `discobotPublicKey` can act as any user in any project, with every scope.
- **A second set of permission rules.** `Principal.Asserted()` has special
  cases in authorization, project listing, creation, copying and defaults,
  provider defaults, harness sign-in, and `/api/whoami`.
- **A startup check that a key alone satisfies.** With `authRequired` on, the
  server starts if `discobotPublicKey` is set, even when nothing else can sign
  in (`checkTrustWithoutIroh`, `server/internal/server/server.go`).

Two facts make deleting the code unsafe without a decision:

- **The default user answers unclaimed requests.** With `authRequired` off,
  `DefaultUserAuthenticator` accepts any request that no earlier authenticator
  claimed, and gives it every scope. Today `DiscobotAuthenticator` refuses a
  bad assertion before that point. Triage removed only that authenticator, and
  a request with an assertion then got 200 as the default user instead of 401.
- **The configuration file refuses unknown keys.** If the `discobotPublicKey`
  field is deleted, a server whose `server.yaml` still sets the key does not
  start.

## Decision

### 1. Discobox no longer accepts Discobot's word for anything

The assertion verifier, its authenticator, and `Principal.Asserted()` are
removed, with every rule that depends on them. Nothing replaces them. People
sign in through an identity provider.

Every other caller keeps the permissions it has today:

- **People keep the same server routes.** The list of routes a person reaches
  outside a project is currently the list written for Discobot's users
  (`personServerPaths` is an alias of `assertedAllowedPaths`). The list stays,
  with the same entries, as the person's own.
- **Checks for the operator still admit only the operator.** SSH, secret
  account metadata, and provider defaults keep requiring a user principal.
  Harness sign-in keeps admitting the operator, and people by their role.
  These checks lose only their `Asserted()` clause.
- **`Principal.Issuer` and `Principal.Expires` stay.** People and workloads
  have an issuer. A person's open connections end when their token expires.

`/api/whoami` drops `asserted` from its `kind` values. Only a request with a
valid assertion ever received that value, so no other client loses anything.

### 2. The server always refuses a request that carries the header

A request with an `X-Discobot-Assertion` header gets a 401, whatever the
header's value, including an empty one. The response says that Discobot sign-in
was removed.

- **The check runs before every authenticator.** No other credential on the
  request changes the answer. This replaces the narrower rule that refuses an
  assertion sent together with a bearer token.
- **It does not depend on configuration.** It applies with `authRequired` on
  or off, on every listener.
- **Public paths are exempt**, as they are from all authentication. Examples
  are `/healthz` and `/openapi.yaml`.
- **It is permanent.** No release removes it. A test covers it with
  `authRequired` off, where a missing check would make the caller the
  operator.

### 3. `discobotPublicKey` is ignored for one release, then refused

The key follows the rule for every retired `server.yaml` key
(`server/REVIEW.md`):

- **In the first release without Discobot**, the server reads the key, ignores
  its value, and logs a warning that says to remove it. The schema keeps the
  key, marked as retired. The value is not parsed, so a malformed key does not
  stop the server.
- **In the release after that**, the key is removed from the schema, and a file
  that sets it stops the server.
- **`DISCOBOX_DISCOBOT_PUBLIC_KEY` stops being read at once**, with no warning.
  An unknown environment variable never stops the server. The operator notes
  name the variable.

**The key does not count toward `authRequired` in either release.** A server
with `authRequired` on, and a Discobot key as its only way in, refuses to
start. The error names what does count: an iroh endpoint in `listen`, or a
trusted workload issuer.

### 4. Stored records are not changed

No migration rewrites or deletes what Discobot's users left behind.

- **IDs stay.** Project owners, sandbox creators, grants, audit records, and
  exec records keep the Discobot user IDs they have.
- **Projects stay, and the operator reaches them.** A project that a Discobot
  user created has an owner but no member row for that user. Someone who used
  Discobot and now signs in through an identity provider has a different ID.
  The operator adds that ID to the project. Discobox does not try to match the
  two IDs.
- **Sandboxes keep running with the access they have.** A Discobot user's ID is
  not a person's ID, so no project role limits a sandbox that user created.
- **SSH keys stay.** A key that a Discobot user added to a project still opens
  that project's sandboxes. It works only through a connection the operator's
  client makes, as today.

The operator notes tell operators to review those sandboxes and SSH keys, and
to delete the ones they no longer want.

### 5. What stays from ADR 26-10-07-005

- **`authRequired`** keeps its meaning: no request is answered as the default
  user. Only the list of ways in gets shorter.
- **OAuth refresh (§4)** stays. Discobox stores and sends a client secret when
  it refreshes a token, for any client that supplies one.

ADR 26-10-07-005 and the other accepted ADRs that mention Discobot keep their
text. Their `Status` lines are updated when this ADR is accepted.

## Alternatives rejected

- **Delete the authenticator and ignore the header.** Discobox ignores other
  unknown headers. Here, an old Discobot deployment that is still running would
  become the operator on every server with `authRequired` off. Its users would
  gain every project.
- **Refuse the header for a fixed number of releases.** An old client does not
  stop sending the header because discobox released a new version, and a server
  can skip releases when it upgrades. Dropping the check later brings back the
  same risk, and keeping it costs one header lookup per request.
- **Refuse the header only when `authRequired` is off.** That is the only case
  where the default user could answer. But the result would then depend on a
  setting and on the order of the authenticators, and an enrolled iroh peer's
  request with the header would change from refused to accepted.
- **Refuse `discobotPublicKey` at once**, as the issue asks by removing it from
  the schema now. A server that also has another way in would stop on upgrade
  because of a key that does nothing. The warning gives its operator one
  release to remove the key.
- **Let the retired key satisfy `authRequired` for one release.** The server
  would start, but no operator and no user could reach it. A startup error that
  says what is missing is easier to act on.
- **Turn Discobot's users into people**, by rewriting their IDs or giving them
  member rows. Discobox has no record linking a Discobot ID to an identity
  provider's subject. A wrong match would give one person another's projects.

## Consequences

- Only the operator, people, workloads, pools, and sandboxes can authenticate.
  One permission model covers people.
- **An operator who still uses Discobot must act before upgrading.** Its users
  lose access at the upgrade. A server with `authRequired` on and only a
  Discobot key needs an iroh endpoint in `listen` first, because nobody on that
  server can add an OIDC issuer: that route is the operator's.
- While several servers on one database are upgraded one at a time, a server
  not yet upgraded still accepts assertions. Discobot access ends when the last
  one is upgraded.
- The header name `X-Discobot-Assertion` stays in the server's code for good,
  with the reason beside it.
- An exec record's caller kind `user` means the operator in new records. In
  older records it may also mean a Discobot user.
- A client generated from the new API description cannot decode `asserted` from
  an older server's `/api/whoami`. That server sends it only to a request with
  an assertion, which the CLI never sends.
- `DESIGN.md`, `server/DESIGN.md`, and the design docs for auth, projects,
  secrets, and the project Rex endpoint stop describing Discobot, in the same
  change as the code.

## Open in implementation

- The wording of the 401 response, the warning, and the startup error.
- Where the operator notes are published.
