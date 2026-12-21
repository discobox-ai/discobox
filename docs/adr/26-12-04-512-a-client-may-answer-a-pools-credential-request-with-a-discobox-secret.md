# 26-12-04-512 — A client may answer a pool's credential request with a discobox secret

- **Status**: Proposed. Would extend
  [26-11-04-253](26-11-04-253-git-credential-delivery-is-an-explicit-client-policy.md)
  §1's "exactly `ask`, `lend`, `local`" and §2's table with a fourth policy,
  `secret:NAME`, and
  [26-11-24-142](26-11-24-142-a-push-refreshes-a-remote-sources-pool-copy-of-its-remote.md)
  §3's refresh table with the same policy.
- **Date**: 2026-12-04
- **Relates to**:
  - [26-10-23-948](26-10-23-948-a-pool-pulls-a-cached-source-first-and-a-client-supplies-what-the-pull-could-not.md),
    the anonymous pull, `needs_credential` and the lent credential this reuses.
  - [26-11-04-253](26-11-04-253-git-credential-delivery-is-an-explicit-client-policy.md),
    the client's credential policy this extends.
  - [26-10-27-880](26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md),
    bindings, which a person makes and a discobox never does.
  - [0031](0031-agent-credentials-are-a-portable-protocol-with-ephemeral-sentinels.md),
    the resolver and the renewal it runs before handing a token out.
  - [26-10-10-545](26-10-10-545-git-reaches-a-pool-only-from-a-client-and-is-cached-there-per-remote.md)
    §§5–7, the per-remote cache a pull fills.

## Context

Checked against `main` at `62645be0d`.

A pool pulls a box's source anonymously first (948 §1). A private remote
answers with an auth challenge, the source is recorded `needs_credential`, and
the client that created the box answers it under its policy (253 §2): `ask`
the person, `lend` the result of this machine's `git credential fill` for one
request, or fetch `local`ly and push.

Each of those spends **the launching user's own Git credential**, the one in
their helper or their Git configuration. That is right for a person at a
terminal, and wrong for a client that starts boxes for someone else:

- **A dispatcher starting agent boxes reads every private source as one
  person.** Saving `lend` or `local` makes it work, but the read reaches
  everything that person can read, for every role the dispatcher starts, and
  the forge attributes it to them.
- **The credential a team wants used is already in discobox.** A deployment
  that gives each agent role its own forge account or GitHub App stores those
  tokens as project secrets, so boxes can be bound to them. There is no way to
  say "fill this box's cache with that one".
- **`ask` cannot finish without a terminal** (253 §2), so a detached create
  from such a client fails before any credential is involved.

## Decision

### 1. A fourth policy: `secret:NAME`

`git.credentials` in `client.yaml` and `--git-credentials` accept
`secret:NAME` beside `ask`, `lend` and `local`, where `NAME` is a secret's
name or ID in the box's project. Precedence, scope and the console's handling
are 253 §1's, unchanged: a flag over the saved setting over `ask`, one policy
for every Git source of the operation.

At the point a client would otherwise answer `needs_credential` (253 §2):

| Policy | Behavior |
| --- | --- |
| `secret:NAME` | Ask the control plane to pull this source with `NAME`, without a question and without running a credential helper. |

No credential leaves the client: it sends only the name. A client with no
interactive input can use it, which is the point.

A refresh (142 §3) resolves the same policy, so `push --git-credentials=secret:NAME`
calls the source's `pull` route again with the name after an anonymous pull is
refused. `admin box create`, which has no client policy (253 §1) and so never
answers `needs_credential`, keeps that contract.

### 2. The control plane lends the secret, as a client lends its own

The request is the existing synchronous pull (`PullSandboxSource`) with
`secret` in place of `username` and `password`. The control plane:

1. Refuses it from a discobox, as it refuses a discobox lending (948 §5,
   253 §2). A
   discobox never chooses which of its project's credentials fills a cache.
2. Requires the caller to be able to write the sandbox, as the lent pull does.
3. Looks the secret up in the sandbox's project, by name or ID. An anonymous
   secret (an inline value a create made for one box) is never named this way.
4. Resolves it as it would for a box's proxy (0031): an OAuth or GitHub App
   token due for renewal is renewed first. A secret that yields no token cannot
   be used to fetch, and the request is refused saying so.
5. Hands the token to the pool in `PullRequest.Credential` exactly as a lent
   credential travels today, with the username `x-access-token`. GitHub accepts
   any username with a token, and Forgejo and Gitea accept this one.

The token is never written to the cache's configuration, a credential store,
a resource or a log, and is gone when the pull returns, as 948 §5 requires of
a lent credential.

### 3. The secret need not be bound to the box

Anyone who may create a box in a project may bind any of its secrets to it
(880 §1). Requiring the named secret to be one of the box's bindings would add
nothing that person could not do in the same command, and it would rule out
the case a dispatcher needs: filling the cache with a read credential while
the box itself holds another credential, or none.

What the pull can reach is still only what the create named (948 §6): one
remote, the source's cache key, into that cache. Naming a secret does not let a
create name a different remote.

### 4. A refused secret fails the delivery

If the remote refuses the secret (401/403), the request fails with that
answer and the source stays `needs_credential`. The client does not fall back
to its own credential: the launcher named which identity may read the source,
and silently reading it as the launcher instead is the outcome this policy
exists to avoid. A person can still deliver the source later with `attach` and
another policy.

### 5. Recorded where a person can see it

The control plane logs each use: project, sandbox, source, the secret's ID and
the actor. The secret's own renewals are recorded as they already are.

## Alternatives rejected

- **The pool picks one of the box's bindings that admits the fetch.** This is
  what this ADR first proposed. It needs no flag, but it guesses: when two
  bindings admit the fetch, a rule (narrowest, then ID) decides which identity
  reads the source, and nobody said so. It also reads with the box's working
  credential, which is wrong when the box should be able to read its source but
  not fetch it again, and impossible when the box has no git binding at all.
  Naming the secret says which identity reads, every time.
- **Require the secret to be bound to the box.** See §3: the creator could bind
  it anyway, and requiring it forces the box to hold a credential it may not
  need.
- **A separate flag, `--git-secret NAME`.** The policy is a choice between ways
  of answering one request; a second flag would need rules for when it
  overrides `--git-credentials`, and `client.yaml` would need a second key.
- **Fall back to `lend` or `local` when the secret is refused.** See §4.

## Consequences

- A dispatcher can create boxes from private HTTPS remotes without a terminal
  and without its user's credential, by naming the secret each role reads
  with.
- The identity that reads a box's source is chosen by whoever creates it, and
  can differ from the identity the box works with.
- A private repository pulled with a named secret sits in a cache the project
  shares, as 948 already accepts for a lent credential.

## Deferred

- **Which username a secret fetches with.** `x-access-token` works for GitHub,
  Forgejo and Gitea tokens. Revisit when a forge in use wants the token's
  account, with a non-secret `gitUsername` on the secret.
- **A delivery record field** naming the method (`pulled`, `lent`, `pushed`,
  `secret`) and the secret, so a box's history shows which credential filled
  its cache. Until then the log in §5 is the record. Revisit when someone needs
  that history outside the server log.
- **Reads on the launching machine.** Resolving a branch with `ls-remote` and
  reading the source's `.discobox/settings.json` still use this machine's Git
  configuration. A source pinned to a full commit skips the first, and an
  unreadable settings file is a warning, not a failure. Revisit when a client
  without the launcher's Git credential needs a branch resolved.
