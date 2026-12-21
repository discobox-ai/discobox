# 26-12-21-520 — A box's first source pull is authenticated by a git route binding, through the pool proxy

- **Status**: Accepted (supersedes the proposal in
  [#2698](https://github.com/discobox-ai/discobox/pull/2698), ADR
  26-12-04-512, which was never merged; extends
  [26-10-27-880](26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md)
  §4 with a Git protocol block; narrows
  [26-10-23-948](26-10-23-948-a-pool-pulls-a-cached-source-first-and-a-client-supplies-what-the-pull-could-not.md)
  §1, for a source a git route binding covers, which the pool no longer pulls
  anonymously first, and §4, where a client no longer lends a credential for
  such a source; narrows
  [26-11-04-253](26-11-04-253-git-credential-delivery-is-an-explicit-client-policy.md)
  §2 and
  [26-11-24-142](26-11-24-142-a-push-refreshes-a-remote-sources-pool-copy-of-its-remote.md)
  §3 the same way)
- **Date**: 2026-12-21
- Accepted by merging #2730, 2026-12-21
- **Issue**: #2728
- Sponsored by the owner, 2026-12-21: "can you takeover 2698, but rewrite the
  ADR to our design and supercede 2698. I'll sponsor the issue/PR."
- **Credit**: @ekristen stated the problem and proposed the first design in
  #2698, and agreed with this design there.

## Context

Checked against `main` at `78faeab41`.

When a box is created from a remote Git source, the pool agent pulls that
remote into its source cache (948 §1). It pulls anonymously: no credential
helper, no prompt, and no SSH agent (`pullArgs` in
`pool-agent/gitcache/pull.go`). When the remote refuses the pull for
authentication, the pool records `needs_credential`. A client then answers
under its credential policy (253 §2): it lends the launching user's Git
credential for one request, or it fetches on its own machine and pushes. A
push refresh follows the same order (142 §3).

Both answers use the launching user's own credential. A client that starts
boxes for agent roles wants each box to read its repository with that role's
credential, which the project already stores as a secret. #2698 proposed a
fourth client policy, `secret:NAME`, under which the control plane lends a
named project secret to the pool's pull. Its review on #2698 found that the
design had to rebuild what a binding already gives: the secret's routes
checked against the remote, an expiry, a record of who allowed it, and a rule
for who may name the secret for which box. It also used a secret with no
binding, which 880 §1 does not allow.

A box already has a way to send a credential to a forge: a binding, enforced
by the pool proxy. The proxy swaps a sentinel for the secret's value in the
request, after it checks the binding's routes (880 §4). The proxy can swap a
sentinel inside `Authorization: Basic`, which is how Git sends a password
(`proxy/internal/secrets/encoded.go`). It already recognizes Git's
smart-HTTP requests to word its refusals so that Git prints them
(`gitSmartRequest` in `proxy/gitrefusal.go`). The pool agent already sends
requests through the proxy as a box: the build forwarder dials the proxy with
the owning box's client certificate
(`pool-agent/buildkitagent/buildforwarder_linux.go`).

What a route cannot say today is "Git fetches of this repository". A Git
fetch is a `GET` of `<repo>/info/refs?service=git-upload-pack` and a `POST`
of `<repo>/git-upload-pack`. A path route that allows both also allows every
other request under the repository's path. On GitHub, `github.com/acme/web/**`
also covers the repository's web pages and its archive downloads.

## Decision

### 1. A route may carry a Git block: `git=fetch`, `git=push`, or both

A route gains a Git block beside its GraphQL, MCP, body and WebSocket blocks.
Typed, it is `git=` followed by `fetch`, `push`, or `fetch,push`:

```text
github.com/acme/web git=fetch
'gitlab.example.com/platform/** git=fetch,push'
```

A route with a Git block matches only Git smart-HTTP requests for a
repository whose path its paths match:

| `git=` | Requests matched |
| --- | --- |
| `fetch` | `GET <repo>/info/refs?service=git-upload-pack` and `POST <repo>/git-upload-pack` |
| `push` | `GET <repo>/info/refs?service=git-receive-pack` and `POST <repo>/git-receive-pack` |

The repository path is the request's path with the smart-HTTP suffix removed,
and then one trailing `.git` removed when it has one. The route's paths are
matched against that repository path under the same path readings as any
route (ADR 26-12-12-118). So `github.com/acme/web git=fetch` matches a fetch
of `https://github.com/acme/web` and of `https://github.com/acme/web.git`. A
route with no paths matches a fetch of any repository on its hosts.

The rules for writing one:

- A Git block names its methods itself. A route with a Git block names no
  methods, and no GraphQL, MCP, body or WebSocket block.
- A path in a route with a Git block names the repository without `.git`.
  A path that ends in `.git` is refused when it is written, since it would
  never match.
- An `info/refs` request matches only when its query names exactly one
  `service`, and that service is the one the block allows.
- The credential goes where a route without a body or WebSocket block allows
  it: in the headers or the query.

A Git block in a box's own binding works for every Git client in the box. A
binding limited to `git=fetch` lets the box clone and fetch that repository
and nothing else on the forge, including its API. `git=push` lets the box push
to it. Routes stay allow-only (ADR 26-12-08-015), and a request with a
sentinel must still be allowed by every list it is held to: the secret's, the
binding's, and each parent's (880 §4).

### 2. The pool pulls a source a git route binding covers through its proxy, as the box

A **git route binding** for a pull is a binding of the box being created
that has `Use` and whose effective routes allow both of the pull's requests,
where at least one list allows them through a route with `git=fetch`. The
effective routes are the secret's, the binding's, and each parent's, as the
proxy holds them for the box's sentinel. The Git block is the opt-in. A
binding whose routes allow the forge only through plain host or path routes
is not a git route binding, even though it could authenticate the fetch.

When exactly one git route binding covers a source's remote, the pool agent
pulls that source through the pool proxy, under the box's identity:

- It connects to the proxy with the box's client certificate, as the build
  forwarder does. The proxy reads the box's ID from it.
- Git sends the box's sentinel for that binding as the password of
  `Authorization: Basic`. The pool agent never holds the secret's value.
- The proxy decides the request as it decides any request from the box: the
  box's egress rules, the binding's routes, the swap, and the audit row with
  the binding's ID (880 §6). The control plane renews an `oauth` secret on
  resolve, as it does for any swap (ADR 0011).
- The pull runs this way from the start. The pool does not first try the
  remote anonymously.

The pull otherwise keeps every rule 948 §1 and §2 set for a pull: HTTPS only,
no credential helper, no prompt, no SSH agent, and a stall bound. It is a
credentialed pull to the cache, like a lent one today. It does not join or
start the shared anonymous fetch (`fetchFlight`), and what it fetches is
pinned only into this box's namespace through its own scratch refs.

A source that no git route binding covers is pulled as today: anonymously,
outside the proxy, and answered by the client's policy when it falls short.

### 3. Two git route bindings for one remote are an error, not a choice

The pool never picks between bindings. When two or more git route bindings
cover a source's remote, the pool does not pull that source, and records the
source as failed for that reason, naming the bindings. A person removes or
narrows one, and asks for the source again (§4).

Exactly one binding applies per env name (880 §2), so the case is two bindings
under different env names whose routes both carry `git=fetch` for the remote.

### 4. A bound pull that fails is final for the client's credential

A source whose pull used a git route binding, or failed under §3, is a
**bound source**. The pool records, beside the pull's result (948 §3), the
binding the pull used.

When a bound source's pull does not deliver, whatever the reason (a `401`,
a `403`, a `404`, a missing commit, an unreachable remote, or a proxy
refusal), no client lends a credential for it and no client fetches it with
its own Git configuration. 253's policy does not apply to a bound source. The
pull's identity is the one a person bound to the box, and a client's
credential would be another.

A client that already holds the source's checkout commit still pushes it
(948 §4). A push sends data the client holds, and spends no credential.

A bound source left undelivered waits in `awaiting_source` and fails when
that times out, as an undelivered source does today. A later `discobox
attach` or `start` asks the pool to pull the source again, through the same
`pull` route with no credential (142 §4). The pool decides again from the
box's bindings as they are at that time. The client's output names the
binding and the remote's answer, so a person knows to fix the binding rather
than the client.

### 5. A push refresh uses the git route binding too

A refresh of a delivered source (142 §§1, 3 and 4) is decided the way a first
pull is. When exactly one git route binding covers the source's remote, the
pool refreshes through the proxy with it, and a refresh that fails is
reported as failed, with no lend and no local fetch. Otherwise the refresh is
anonymous and then follows the client's policy, as today.

### 6. It adds no authority

A git route binding is an ordinary binding. Who may write one is who may
write any binding at its level (880 §§2, 3 and 5, and ADR 26-11-04-389 for a
lead box). A box may hold one only through a person, its harness config, its
project, or a lead box's delegation.

The pool's pull reaches what the box's own processes could reach with the
same binding: the box could clone the repository through its proxy the moment
it runs. So:

- A repository that declares another source in its `.discobox/settings.json`
  gets a bound pull only for a remote some git route binding's routes allow.
  A remote it names on another host gets nothing.
- A box created by someone who cannot read the repository, in a project with a
  project-level git route binding for it, gets the repository. It would get it
  anyway, by running `git clone` inside the box under that binding.

## Alternatives rejected

- **A client lends a named project secret, `secret:NAME`** (#2698). The
  control plane would hand a secret to a pull with no binding, so it needed
  its own route check, its own rule for who may name a secret for which box,
  and its own record. A binding already has all three, and the proxy already
  enforces it. It also kept the anonymous attempt and the client's answer as
  two phases.
- **The pool agent reads the secret and lends it to its own fetch.** The pool
  agent would hold the value, and the route check, the audit and the renewal
  would each need a second implementation beside the proxy's.
- **The proxy adds a credential to a Git request that carries none.** The
  proxy would decide which binding to spend without a sentinel naming it. Every
  swap today starts from a sentinel the sender chose, and the pool agent can
  choose it (§2) without that change.
- **Any binding whose routes allow the fetch.** A binding for `github.com`
  that a person made for the GitHub CLI would start reading repositories at
  create. The Git block is the person saying the binding is for Git, and
  `git=fetch` without `git=push` keeps it to reading.
- **Pull anonymously first, then with the binding.** It costs a round trip
  and a second phase. A public repository fetched with a credential still
  delivers.
- **Try each qualifying binding in turn, or pick one by level or name.** The
  identity that read the repository would depend on an order nobody wrote
  down. An error makes a person choose.
- **Fall back to the client's policy when a bound pull fails.** The box would
  then hold a repository read with the launching user's credential, though a
  person bound another identity to it. That is the mix of identities #2698
  set out to remove.
- **Send every first pull through the proxy, anonymous ones included.** An
  anonymous fetch is shared by every box that asks for the same remote while
  it runs (`fetchFlight`), so it has no single box to run as. It is deferred
  (below).

## Consequences

- A project can give each agent role its own read credential for its
  repositories, as a project, harness config or box binding with
  `git=fetch`. A box created with it gets its source with no client
  credential, detached or not.
- The same binding lets the box's own `git fetch` work and nothing else on the
  forge. A forge's API needs another route.
- A bound pull goes through the box's egress rules. A box whose egress blocks
  the forge cannot get its source this way; an anonymous pull, outside the
  proxy, could.
- A bound pull is a credentialed pull to the cache: it does not share a fetch
  with other boxes, so two boxes created at once from the same private remote
  each fetch what the cache lacks.
- A person whose project has a git route binding for a remote no longer
  gets the `lend` or `local` question for it. A broken binding fails the
  source until a person fixes the binding.
- The pool's HTTP audit records the first pull under the box, with the
  binding's ID, as it records the box's own requests.

## Open implementation details

- **The Git username.** Git sends a username with the sentinel. GitHub
  accepts any non-empty username with a token, GitLab wants `oauth2` for an
  OAuth token, and Bitbucket wants an account name or `x-token-auth`. The
  implementation picks a default and may let the secret or the binding name
  one.
- **Order at create.** The pull starts when the pool accepts the create (ADR
  26-12-12-825 §1). The box's client certificate and its sentinels, including
  bindings given at create (880 §5), must reach the pool proxy before a bound
  pull sends a request. Whether that needs the create's steps reordered, or
  the pull to wait, is for the implementation.
- **How the pool agent reads the box's sentinels and their effective routes,**
  from the proxy's secrets file or from the proxy itself, and how it matches
  the pull's two requests against them (`secretroute`).
- **The recorded field** that marks a bound source and names its binding, and
  the reason a §3 failure records.
- **Containment of a Git block** for a lead box's delegation (ADR 26-11-04-389
  §2). A child route with a Git block is within a parent route that allows
  every request it matches: a parent with the same or a wider Git block, or a
  parent route with no protocol block over the same hosts and paths.
- **The console and CLI wording** that shows a Git block in a route and a
  bound source's failure.

## Deferred

- **The launcher's reads.** The CLI still resolves a remote's ref with `git
  ls-remote` (`resolveRemoteGitRef` in `cli/internal/sandboxcreate/source.go`)
  and reads `.discobox/settings.json` with its own Git configuration
  (`readRemoteSettings`). A launcher that cannot read the repository stops
  before the box exists. Revisit when a client that starts boxes for agent
  roles needs to create a box from a repository the launching machine cannot
  read.
- **Every pull through the proxy.** Revisit when a box's egress rules must
  also bound what its anonymous pull reaches, which needs a shared fetch to
  run under one box's identity or to stop being shared.
- **Git LFS.** An LFS batch request (`<repo>/info/lfs/objects/batch`) is not
  a smart-HTTP request, and a Git block does not match it. Revisit when a
  source needs LFS objects at create.
- **SSH remotes.** The pull is HTTPS only (948 §2), and a Git block matches
  HTTP requests only.
