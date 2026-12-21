# 26-12-04-512 — A client may answer a pool's credential request with a discobox secret

- **Status**: Proposed. Would extend
  [26-11-04-253](26-11-04-253-git-credential-delivery-is-an-explicit-client-policy.md)
  §1's "exactly `ask`, `lend`, `local`", for the `--git-credentials` flag
  alone, and §2's table, with a fourth policy, `secret:NAME`. It would extend
  [26-11-24-142](26-11-24-142-a-push-refreshes-a-remote-sources-pool-copy-of-its-remote.md)
  §3's refresh table with the same policy. It would narrow
  [26-10-27-880](26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md)
  §1, under which a secret is used only through a binding: a named pull uses
  one with no binding, held to the secret's own routes (§3). And it would
  narrow
  [26-10-23-948](26-10-23-948-a-pool-pulls-a-cached-source-first-and-a-client-supplies-what-the-pull-could-not.md)'s
  rejection of "Pull with a project secret the proxy swaps in", carried over
  from 0128, to a secret no request names (§4).
- **Date**: 2026-12-04
- **Relates to**:
  - [26-10-23-948](26-10-23-948-a-pool-pulls-a-cached-source-first-and-a-client-supplies-what-the-pull-could-not.md),
    the anonymous pull, `needs_credential`, and the lent credential this
    reuses.
  - [26-12-14-049](26-12-14-049-a-person-signs-in-through-an-identity-provider-and-a-projects-admins-grant-their-role.md)
    §2: who may give a sandbox secrets or bindings, and the cache key of a
    source whose creator is not an admin.
  - [26-12-02-549](26-12-02-549-an-external-workload-presents-an-oidc-id-token-and-acts-in-one-project-with-a-fixed-role.md),
    a workload, which holds no secret authority.
  - [0011](0011-oauth-secrets-refresh-server-side-on-resolve.md), the renewal
    of an `oauth` secret on resolve.
  - [26-10-10-545](26-10-10-545-git-reaches-a-pool-only-from-a-client-and-is-cached-there-per-remote.md)
    §§5–7, the per-remote cache a pull fills.

## Context

Checked against `main` at `62645be0d`.

A pool pulls a box's source anonymously first (948 §1). When a private remote
answers with an auth challenge, the source is recorded as `needs_credential`.
The client then answers under its policy (253 §2). It can `ask` the person,
`lend` what this machine's `git credential fill` returns for one request, or
fetch `local`ly and push.

`lend` and `local` both spend **the launching user's own Git credential**, the
one in their credential helper or Git configuration. For the pull, that is
wrong for a client that starts boxes for someone else:

- **The pool's pull reads as one person.** The fetch reaches the pool with
  that person's credential, for every role the client starts, and the forge
  attributes the read to them.
- **The credential a team wants used is already in discobox.** A deployment
  that gives each agent role its own forge account stores those tokens as
  project secrets. There is no way to say "fill this cache with that one".

A dispatcher that is itself a discobox already has a way. A person gives it
`DiscoboxAPI` and a `Use` binding on a read credential. It fetches its
children's sources through its own proxy and pushes them (948 §5), and passes
each child its working credentials with `Delegate` bindings (880 §3). What has
no way is a client outside discobox.

The launching machine still reads a remote source itself before any pull. The
CLI resolves the ref with `git ls-remote`, even for a full commit
(`resolveRemoteGitRef`, `cli/internal/sandboxcreate/source.go`). It also reads
the source's `.discobox/settings.json` (`readRemoteSettings`), and a create
fails if either read fails. Both use this machine's Git configuration. So a
create still needs a launcher that can read the remote. This decision is about
the pool's pull, not those reads (Deferred).

## Decision

### 1. A fourth policy, `secret:NAME`, given as a flag

`--git-credentials` accepts `secret:NAME` beside `ask`, `lend` and `local`,
where `NAME` is a secret's name or ID in the box's project. The flag is taken
by `run`, `attach`, `start`, the console entrypoints, and `push`, which uses
it for a refresh (142 §3).

`git.credentials` in `client.yaml` does not accept it. That setting applies to
every server and project the client uses, but a secret's name belongs to one
project. A saved name would fail in a project without that secret, or name a
different secret there.

Otherwise precedence and scope are 253 §1's: one policy for every Git source
of the operation. At the point a client would otherwise answer
`needs_credential` (253 §2):

| Policy | Behavior |
| --- | --- |
| `secret:NAME` | Ask the control plane to pull this source with `NAME`, without a question and without running a credential helper. |

No credential leaves the client: it sends only the name.

**A client inside a discobox rejects `secret:NAME`**, as it rejects `lend`
(253 §2), and tells the person to use `local`. The server refuses it as well
(§2).

`admin box create` has no client policy (253 §1), so it never answers
`needs_credential`, and it keeps that contract.

### 2. Who may name a secret, and for which box

The request is the existing synchronous pull (`PullSandboxSource`), with
`secret` in place of `username` and `password`. The control plane refuses it
in these cases:

1. **From a discobox**, as it refuses a discobox lending (948 §5, 253 §2). A
   discobox reads a private source with a binding of its own, through its
   proxy.
2. **From a workload.** A workload holds no secret authority (549), and naming
   a secret here would give it some.
3. **From a caller who may not bind the project's secrets.** Those who may
   bind them are a `project_admin`, the operator (the default user, or an
   enrolled iroh peer acting as it), and a person discobot asserts, who keeps
   the rules they have today (049 §2). A `project_member` is refused.
4. **Into a box another principal created.** A box's creator can read its
   source. If an admin's named pull filled a member's box, the member, or an
   agent in a box with `DiscoboxAPI`, would read a repository the secret can
   read and they cannot. A person who wants another's box to have that source
   delivers it with `lend` or `local`.

### 3. The secret's own routes bound the pull

A secret's `Routes` are the furthest it may ever be sent (880 §1). Before
reading or renewing the value, the control plane matches the pull's remote
against them: its host and path, for the requests a Git fetch over HTTPS
makes (`GET …/info/refs`, `POST …/git-upload-pack`). It uses the same
matching as any route (880 §4). A remote off the secret's routes is refused,
and nothing is resolved.

This matters because one policy covers every Git source of the operation,
including sources that the repository's own `.discobox/settings.json`
declares. A repository could declare `https://evil.example/x.git` and answer
the anonymous pull with a 401. Without the route check, that remote would
receive the token. `lend` mostly avoids this because Git's helper is asked for
that host. Here the secret's routes do the same job.

The secret need not be bound to the box. A binding would add three things:

- routes that narrow the secret's,
- an expiry within `MaxBindingTTL`,
- a record in the binding history.

A named pull keeps the first in the form of the secret's own routes. It needs
no expiry, because nothing outlives the request. It replaces the record with
§6's log. Requiring a binding as well would force the box to hold a credential
it may not need, when the point is to fill its cache with a read credential
while it works with another, or with none.

What the pull can reach is still only what the create named (948 §6): one
remote, the source's cache key, into that cache.

### 4. The secret is lent for one request, as a client lends its own

The control plane:

1. Looks the secret up in the sandbox's project, by name or ID. An anonymous
   secret (an inline value a create made for one box) is never named this way.
2. Resolves it. An `oauth` secret due for renewal is renewed first (0011). Any
   other type is handed out as it is stored. A `token` secret, such as a GitHub
   App installation token stored by hand, is not renewed, and an expired one
   is refused by the remote (§5). A secret that yields no token is refused, and
   the error says so.
3. Hands the token to the pool in `PullRequest.Credential`, exactly as a lent
   credential travels today, with the username `x-access-token`, which GitHub
   accepts with a token.

The token is never written to the cache's configuration, a credential store,
a resource or a log. It is gone when the pull returns, as 948 §5 requires of a
lent credential.

948 rejected pulling with a project secret because "the server would own a
user's Git credential, usable by every later create on the pool". That does
not apply here:

- **It is not a person's credential.** It is a project secret, stored for the
  project's use by someone who may bind it.
- **No later create uses it unasked.** Only a request that names it, from a
  caller allowed to bind it (§2), into the caller's own box, within the
  secret's routes (§3), uses it. The pool holds nothing afterwards.

What 948 rejected, a stored credential the pool or proxy applies to pulls
that did not ask for it, stays rejected.

### 5. Any pull that does not deliver fails

A pull with a named secret that does not deliver its source fails, whatever
the cause, and the client does not fall back. The causes include:

- `needs_credential`: a 401, or a 403 that challenges.
- `unreachable`: GitHub, for one, answers 404 when the token cannot read the
  repository.
- `missing_commit`.

The launcher named which identity reads the source. Reading it with the
launcher's own credential instead, as the `local` fallback would, is what this
policy exists to avoid. The source stays awaiting delivery, and a person can
deliver it later with `attach` and another policy.

**On a refresh** (`push`), the source is already delivered, and the route
reports the refused pull with a 200 and its status. `push` reports that source
as **failed**, naming the secret and the pull's status, and leaves the pool's
copy as it was. It exits non-zero, as it does when a source that `--source`
names fails.

### 6. Recorded where a person can see it

The control plane logs each use: project, sandbox, source, remote, the
secret's ID, and the actor. The secret's own renewals are recorded as they
already are.

## Alternatives rejected

- **The pool picks one of the box's bindings that admits the fetch.** This is
  what this ADR first proposed. It needs no flag, but it guesses. When two
  bindings admit the fetch, a rule decides which identity reads the source,
  and nobody said so. It also reads with the box's working credential, which
  is impossible when the box has no Git binding.
- **Require the secret to be bound to the box.** See §3: the secret's routes
  already bound it, and requiring a binding forces the box to hold a
  credential it may not need.
- **Let anyone who may write the sandbox name a secret**, as the lent pull
  allows. A `project_member` would then read a remote with a credential they
  may not bind (049 §2), and a workload would gain the secret authority 549
  withholds.
- **Fill any box the caller may write**, including another person's. The box's
  creator would read what the secret reads (§2, case 4).
- **A saved `secret:NAME` in `client.yaml`.** A name belongs to one project,
  and the setting spans them (§1).
- **A separate flag, `--git-secret NAME`.** The policy is a choice between
  ways of answering one request. A second flag would need rules for when it
  overrides `--git-credentials`.
- **Fall back to `lend` or `local` when the pull fails.** See §5.

## Consequences

- A client outside discobox, running as a `project_admin`, as the operator,
  or as a person discobot asserts, can fill its own boxes' caches from private
  HTTPS remotes with a role's secret instead of its user's credential. A
  workload or a `project_member` cannot, and uses `lend` or `local` as today.
- The launcher still needs to be able to read the remote's refs and settings
  file for a create (Context). The gain is that the pool's pull, which moves
  the history, does not carry the launcher's credential.
- The identity that reads a box's source is chosen by whoever creates the
  box, and can differ from the identity the box works with.
- A named pull fills the shared cache for its remote's key. That cache serves
  later boxes of admins, the operator, workloads and discoboxes on the pool,
  as 948 already accepts for a lent credential. A member's sources use a cache
  of their own (`sourcecache.CreatorKey`, 049 §2), so a member's box never
  reads what a named pull fetched.
- A secret used this way needs routes that cover its forge's Git paths.

## Deferred

- **Reading the ref and settings file with the secret.** Under `secret:NAME`,
  the launcher still runs `ls-remote` and reads `.discobox/settings.json` with
  its own Git configuration. Revisit when a launcher that cannot read the
  remote must create boxes from it. That would move both reads behind the
  control plane, with the same checks as §2 and §3.
- **Which username a secret fetches with.** `x-access-token` is GitHub's.
  Revisit when a forge in use wants another, with a non-secret `gitUsername`
  on the secret.
- **A delivery record field** naming the method (`pulled`, `lent`, `pushed`,
  `secret`) and the secret, so a box's history shows which credential filled
  its cache. Until then §6's log is the record. Revisit when someone needs
  that history outside the server log.
- **A discobox naming a secret it may delegate**, for a pull into a child's
  cache. It would fit 880 §3, but a discobox already reads a child's source
  with a binding of its own and pushes it. Revisit when a discobox needs to
  fill a child's cache with a credential it may pass on but not use.
