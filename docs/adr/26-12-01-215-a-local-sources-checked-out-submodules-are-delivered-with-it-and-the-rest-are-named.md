# 26-12-01-215 — A local source's checked-out submodules are delivered with it, and the rest are named

- **Status**: Accepted (adds to [26-10-10-545](26-10-10-545-git-reaches-a-pool-only-from-a-client-and-is-cached-there-per-remote.md)
  §3's table of what a delivery puts in a source's namespace, and to §6's
  checkout in the sandbox; supersedes nothing)
- **Date**: 2026-12-01

  Accepted by the owner by merging #1891, 2026-12-02.

- **Issue**: [#1838](https://github.com/discobox-ai/discobox/issues/1838)
- **Relates to**: [26-10-10-545](26-10-10-545-git-reaches-a-pool-only-from-a-client-and-is-cached-there-per-remote.md)
  (per-remote cache, namespaces, §7's confinement),
  [26-10-23-948](26-10-23-948-a-pool-pulls-a-cached-source-first-and-a-client-supplies-what-the-pull-could-not.md)
  (the pool's pull of a remote-URL source),
  [0093](0093-a-local-sources-origin-is-its-git-directory.md) §2 and
  [0126](0126-a-sandbox-does-not-share-a-host-or-a-filesystem-with-its-pool.md)
  (a source that *is* a submodule checkout, which this does not change),
  [0001](0001-sandbox-origin-and-remote-source-push.md) (the dirty-workspace
  snapshot), #1730 (a private remote seen from a box).

## Context

A box cut from a repository with submodules gets the superproject's
`.gitmodules` and its gitlinks, and an empty, uninitialised directory at each
submodule's path. Nothing says so: `discobox run` prints nothing, and
`discobox ls` shows the source clean, because `git status` treats an
uninitialised submodule as clean (`sandbox-agent/agentstatus/git.go`). The
agent finds out when a build or an import fails.

Why, at `cb96c124d`:

- **A local source's delivery carries the superproject's objects only.**
  `deliverLocal` (`cli/internal/sandboxcreate/cachedeliver.go`) pins and
  pushes the branch, the dirty-workspace snapshot, the remote's branches and
  tags, all from the superproject's repository. A submodule's commits live in
  its own Git directory (`.git/modules/<name>`), and nothing pushes them. The
  triage's test shows the pool lacks the commit a delivered gitlink names.
- **The sandbox never initialises a submodule.** The agent clones the
  namespace `--no-checkout` and checks out
  (`sandbox-agent/sourceconverge/git.go`, `clone` and `checkout`), with no
  `git submodule` step. Nothing in `cli/` or `sandbox-agent/` mentions
  submodules.
- **The snapshot keeps gitlinks only.** `gitutil.CurrentWorkspaceTree` adds a
  changed submodule path to a temporary index, which records the submodule's
  `HEAD` as a gitlink; changes inside the submodule are not in it.

What a person can do in the box today depends on where the submodule lives. A
public URL: `git submodule update --init` works. A local path (`url =
/path/to/lib`): it fails, and there is no way in short of copying the files. A
private repository: it needs a credential the box may not have (#1730). The
case with no workaround is the one this has to fix.

## Decision

### 1. A local source delivers each submodule it has checked out

When a local source's delivered tree — the branch commit's, or the
snapshot's when the workspace is dirty — has a gitlink at a path whose
submodule is checked out in the client's repository, the client delivers the
commit that gitlink records, from that submodule's own Git directory.

- **Checked out means initialised and holding the commit.** A submodule
  `git submodule status` marks `-` (not initialised) is not delivered. Neither
  is one whose Git directory does not hold the recorded commit.
- **The commit is the delivered tree's, not the submodule's checkout's.**
  Where they differ (`+` in `git submodule status`), a clean source's commit
  records the gitlink it records, and a dirty one's snapshot records the
  submodule's `HEAD` (as `CurrentWorkspaceTree` already does). Either way the
  box gets what the superproject it gets says.
- **Recursively.** A delivered submodule's own checked-out submodules are
  delivered by the same rule, at every depth.
- **History, not just one commit.** A submodule is pushed as Git pushes a
  ref: the commit and whatever of its history the pool's cache lacks. The box
  can `git log` in it as in the superproject.

A source that *is* a submodule checkout (ADR 0093 §2) is unchanged; this is
about a superproject that *contains* submodules.

### 2. Into the superproject's namespace, before its branch

Each delivered submodule is a ref in the superproject's namespace,
`refs/submodules/<path>` — `<path>` the submodule's path from the source's
root, slash-separated, so a nested one is under its full path. They are
named and pinned with the rest of the source's refs (545 §3), and what the pin
cannot create is pushed from the submodule's Git directory into the same
origin route.

**The submodules land before the branch.** A sandbox clones as soon as its
namespace has a branch (`cacheDelivery.push`), so the client pushes every
submodule's ref first and the superproject's refs, in their one atomic push,
last. A box never checks out a superproject whose submodules are still on the
way.

They are in the superproject's cache, the one its remote keys (545 §2), not
in a cache of the submodule's own remote. That is a store holding a second
repository's objects; Git does not mind, and §7 below is why it is safe.

### 3. The box checks each delivered submodule out where `git submodule update --init` would

After the checkout and the snapshot's restore, the agent fetches the
namespace's `refs/submodules/*` and, for each gitlink in the working tree with
a ref there, leaves the submodule as `git submodule update --init` would have
left it:

- its Git directory at `.git/modules/<name>`, the name `.gitmodules` gives;
- `submodule.<name>.url` in the superproject's configuration as `git
  submodule init` writes it — the `.gitmodules` URL, a relative one resolved
  against `origin`, which in the box is the source's real remote (545 §6);
- the submodule's `origin` at that URL, and its working tree detached at the
  gitlink's commit.

So `git submodule status` reads ` <sha> <path>`, and a later `git submodule
update` in the box goes to the submodule's own remote, as it would in a fresh
clone. The pool is not a remote of the submodule; the fetched refs are the
agent's plumbing, kept under refs nothing else reads. A gitlink with no ref is
left as today: an empty, uninitialised directory.

The agent does this once, at materialization, like the rest of the checkout.
Whoever works in the box owns the submodules afterwards.

### 4. Every submodule left uninitialised is named

The sandbox agent is the one place that sees every submodule of every
source's checkout, whichever way the source arrived. So **the agent reports,
in each source's state, every gitlink in its working tree it left
uninitialised**, with the reason:

| Reason | When |
| --- | --- |
| not checked out | the client's repository has the submodule uninitialised, or its Git directory lacks the recorded commit |
| remote source | the source is a remote URL (§5) |
| not delivered | no ref arrived for it — a client from before this ADR |

- **`discobox run` prints them** once the source materializes: how many, their
  paths, and that `git submodule update --init` in the box brings in a
  submodule its remote serves.
- **`discobox ls` does not call such a source clean.** An uninitialised
  submodule is something the box lacks, whatever `git status` says.
- **The client names, at create, a submodule whose changes it does not
  carry.** A dirty submodule (changes inside it, not only a moved `HEAD`) is
  delivered at its `HEAD`; its uncommitted changes are not, and the create says
  which submodules those are, beside the dirty-workspace question it already
  asks.

### 5. A remote-URL source's submodules are not delivered

A remote-URL source is pulled by the pool or pushed from the client's bare
cache of the remote (ADR 26-10-23-948); neither has a submodule checked out,
so §1 has nothing to deliver. The box leaves them uninitialised, as `git
clone` without `--recurse-submodules` does, and §4 names them. The box can
fetch a public one itself; a private one is #1730's question.

### 6. Existing boxes and mixed versions

- **Existing boxes are untouched.** Materialization happens once.
- **A new client, an old agent:** the submodule refs arrive and are ignored;
  the box is as today.
- **An old client, a new agent:** no refs arrive, and §4 names every submodule
  as not delivered.
- **The pool needs no change.** It pins and receives refs in a namespace
  whatever they are called.

### 7. Confinement is unchanged

The refs are inside the source's namespace, so a sandbox reaches a delivered
submodule through its own `git-upload-pack` route, on protocol v0, exactly as
it reaches the superproject (545 §7). A discobox delivering to a box it
created is held to 545 §7's rule for each push, the submodules' included:
every object a ref reaches arrived in that push or is reachable from its own
namespaces.

## Open for implementation

- **The ref's spelling of a path** a submodule can have that a ref cannot
  (`git check-ref-format`): an escaping, or a refusal naming the path. Not
  `<name>`, which `.gitmodules` sets freely and which can repeat across
  depths.
- **How the agent makes `.git/modules/<name>`**: a clone from the
  superproject's own object store after the fetch, or a fetch from the pool
  into a fresh repository there. Either must end as §3 says.
- **The shape of §4's report** in the agent's source state and the sandbox
  API, and the wording `run` and `ls` use.

## Alternatives rejected

- **Warn only** (the issue's option b). It is the part §4 keeps, but alone it
  leaves a local-path or private submodule with no way into the box — the case
  the reporter could not work around.
- **Each submodule its own source**, with its own cache keyed by its own
  remote and its own namespace, like an `--include` (545 §4). A submodule
  would then share its remote's cache across every superproject that vendors
  it. But it is not a source: it lives inside another source's directory, is
  placed by another source's tree, and has to land with it. As a source it
  would need ordering between sources, a placement inside another's checkout,
  its own reported state, `discobox push` and diff, and an export entry, and
  a local-path URL has no remote to key a cache by anyway. One namespace keeps
  it one delivery that lands as one.
- **The box runs `git submodule update --init` from the submodules' own
  URLs.** A local-path URL does not exist there, a private one needs a
  credential the box may not have, and materialization would depend on remotes
  being reachable, which 545 took out of it.
- **Copying the submodule's objects into the superproject's object store on
  the client** (a fetch from `.git/modules/<name>` into the repository being
  delivered), so one push carries them. It writes into the user's repository
  to deliver it, which nothing else in a delivery does; pushing from the
  submodule's own Git directory needs no write.
- **Delivering the submodules' working trees as files** in the snapshot. The
  box would get the files and not the repository, so `git submodule` and the
  submodule's history would not work.

## Consequences

- A local source's checked-out submodules are in the box at the commits the
  superproject records, whatever their URLs, local paths included.
- A submodule shared by many superprojects is stored once per superproject's
  cache, not once per pool.
- A delivery of a repository with submodules pushes once per submodule before
  the superproject, the first time; after that the pin covers them.
- A submodule's uncommitted changes still do not reach the box; the create
  now says so.
- `ls` reports a source with an uninitialised submodule as not clean, which
  changes what it shows for boxes created before this when their agent
  updates.
- A box's later `git submodule update` to a commit only a local path holds
  still fails, as in any clone of that superproject.

## Deferred

- **Delivering a submodule's uncommitted changes**, as a snapshot of its own.
  Revisit if people start boxes with work in progress inside submodules.
- **A remote-URL source's submodules**, pulled by the pool as 26-10-23-948
  pulls the source or fetched by the client into its own cache. Revisit when
  people start boxes from remote URLs with submodules and #1730 has settled
  how a box reaches a private remote.
- **Keying a submodule's objects by its own remote**, to share them across
  superprojects. Revisit if vendored submodules make a pool's caches large.
