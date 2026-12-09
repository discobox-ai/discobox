# 26-12-09-728 — A namespace drops its copy of the remote once its box has read it

- **Status**: Proposed
- **Date**: 2026-12-09
- **Issue**: [#2275](https://github.com/discobox-ai/discobox/issues/2275)
- **Supersedes**, once accepted:
  [26-10-23-948](26-10-23-948-a-pool-pulls-a-cached-source-first-and-a-client-supplies-what-the-pull-could-not.md)
  §1's "`refs/remotes/origin/*` and `refs/tags/*` from what it fetched" as a
  namespace's lasting contents, and
  [26-10-10-545](26-10-10-545-git-reaches-a-pool-only-from-a-client-and-is-cached-there-per-remote.md)
  §3's table row for `refs/remotes/origin/*` and `refs/tags/*` the same way:
  both are still delivered, and are dropped once the box has read them.
- **Relates to**:
  [26-11-24-142](26-11-24-142-a-push-refreshes-a-remote-sources-pool-copy-of-its-remote.md)
  (a refresh writes them again, and they stay).

## Context

Checked against `main` at `4c72a844c`.

A pool keeps one bare Git cache per remote. Every source of every box has a
namespace in it, and 948 §1 and 545 §3 put into that namespace a copy of every
branch and tag of the remote: `refs/remotes/origin/*` and `refs/tags/*`. That
copy lasts until the sweep removes the box's namespace.

So a cache holds about boxes × (branches + tags) refs. In #2275, the archil
pool's cache of `discobox-ai/discobox` held about 95,000 refs: 53,000 of them
in namespaces, and 32,000 loose files. Every Git command in the cache reads
them all. That includes each pull's fetch, its connectivity check, and each
box's upload-pack. Several creates at once each took minutes before their
source arrived (#2261).

#2274 makes reading these refs cheaper without changing which refs a
namespace holds:

- concurrent anonymous pulls share one fetch;
- a fetch hides the namespaces from its connectivity walk;
- the refs are packed after each delivery.

Git still reads every ref on each command. With N boxes, a cache grows by N × the remote's ref count.

The copy is read at two moments, never in between:

- **Materialization.** `configureOrigin`
  (`sandbox-agent/sourceconverge/git.go`) fetches the namespace's
  `refs/remotes/origin/*` into the checkout's `origin/*`, once. The clone takes
  the tags. From then on the box's `origin` is the real remote.
- **After a refresh** (142). `discobox push` writes the namespace's copy again,
  and the box reads it with
  `git fetch discobox '+refs/remotes/origin/*:refs/remotes/origin/*'`.

The pool agent already knows when the first moment has passed:
`awaitSourcesMaterialized` (`pool-agent/sandboxruntime/sources.go`) waits for
each source to report `materialized`.

## Decision

### 1. The first delivery's copy of the remote is dropped once the box has materialized

The pool still writes a namespace's `refs/remotes/origin/*` and `refs/tags/*`
as 948 §1 and 545 §3 say: from its own pull, or from a client's push or pin.
The pool agent sees each source report `materialized`. When it does, the agent
deletes those refs from that source's namespace in one `update-ref`
transaction, under the cache's shared-write lock. It keeps:

- `refs/heads/*`, which are the box's own branches and what `discobox push`
  adds;
- the snapshot ref;
- `HEAD`.

A box that materialized has copied what it needs. A namespace from then on
holds only the box's own refs: a handful, where it used to hold the remote's
hundreds.

### 2. A refresh's copy stays

A refresh (142) writes `refs/remotes/origin/*` and `refs/tags/*` again, for the
box to fetch whenever its person runs the command. The pool cannot tell when
that happens, so this copy stays until the next refresh replaces it or the sweep
removes the namespace. Refreshes are rare and made one box at a time. A cache
then holds a copy of the remote per refreshed box, not per box.

### 3. Namespaces written before this

A cache's existing namespaces keep their copies until their box is removed.
Nothing rewrites them on upgrade: the sweep removes them on its usual schedule.

## Alternatives rejected

- **Keep the copies, and only make reading them cheaper** (a shared fetch,
  hidden refs, packing). #2274 does that, and it stands alongside this ADR.
  It leaves the ref count at boxes × refs, and Git reads every ref on every
  command, so the cost still grows with each box the pool has ever served
  from that remote.
- **Copy only the checked-out branch and the default branch at delivery**,
  like `clone --single-branch`. The box would not see its remote's other
  branches until it fetched the real remote. A private remote's box has no
  credential to fetch with, so it would never see them. This changes what a
  box is (545 §6: it reads as a clone of its remote).
- **Share one copy per state of the remote**, which every namespace points at.
  The pool serves a namespace with `GIT_NAMESPACE`, under which upload-pack
  advertises only that namespace's refs. It does not follow a symbolic ref out
  of the namespace. So the pool would need an advertisement of its own, in
  front of Git's.
- **Drop the copy on a timer, or at the sweep.** A timer can fire before a slow
  box has materialized. The sweep runs daily, and the burst of creates that
  hurts happens within minutes.

## Consequences

- A cache holds about its live boxes × their own branches, plus one copy of the
  remote per box still materializing or refreshed. It no longer holds a full
  copy per box ever created there.
- A box whose checkout is lost after materialization, and is rebuilt from its
  namespace, gets a checkout with no `origin/*` refs. Its branch is left
  tracking the pool remote, as for a source with no remote, until the box
  fetches its remote or the person runs `discobox push`.
- `Export` (545 §9) of a materialized box's namespace carries no
  `origin/*`. The box's own checkout carries them.
- The pool agent gains a write to the cache at materialization, as part of
  `awaitSourcesMaterialized`. A failed write is logged and left for the
  sweep. Nothing waits on it.

## Deferred

- **Rebuilding a lost checkout with its `origin/*` refs**, by having
  materialization read the cache's `refs/cache/*` when the namespace has none.
  Revisit when boxes are rebuilt from their namespaces as a matter of course.
- **Dropping a refresh's copy** once the box has fetched it. That needs the box
  to report the fetch. Revisit if refreshes become frequent enough to matter in
  a cache's ref count.
