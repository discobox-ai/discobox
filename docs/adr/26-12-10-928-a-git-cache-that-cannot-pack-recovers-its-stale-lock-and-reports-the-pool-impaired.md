# 26-12-10-928 — A Git cache that can't pack recovers its stale lock, and reports the pool impaired

- **Status**: Accepted with #2363 (amends
  [26-11-26-003](26-11-26-003-a-pool-whose-disk-is-nearly-full-takes-no-new-sandboxes-and-says-why.md)
  §3: a condition may now be `impaired`, which is reported and does not keep
  the pool from scheduling; the rest of §3, schedulable derived by the agent
  from its conditions, stands)
- **Date**: 2026-12-10
- **Issue**: [#2359](https://github.com/discobox-ai/discobox/issues/2359)

## Context

A pool's Git cache (ADR 26-10-10-545) packs its refs after every delivery
(#2275): a namespace's refs are written loose, and every git in the cache
reads every loose ref it holds. Every pack and every ref delete takes
`packed-refs.lock`. A git killed holding it (the agent's cgroup killed at a
handover or stop, or `stopGently`'s kill after its grace) leaves the lock
behind, and git never removes a lock it did not take.

On 2026-12-10 one such lock sat in the `discobox-ai/discobox` cache of a dev
pool for 21 hours. Every pack and every scratch-ref delete failed on it, and
`packRefs` dropped its error, so nothing said so. 90,000 loose refs piled up;
each fetch's connectivity walk read them all, on a networked disk, and every
pull of that remote hung until it was cancelled 40 minutes later. The walks
of fetches that were stopped kept running, reparented, since only the fetch
itself was signalled.

The only way anyone could see it was the pool's journal. The pool still
served every other remote, and boxes of this one still got their source once
the walk finished. Nothing in the pool's resource said the pool was impaired.

## Decision

1. **A stale lock is removed, and the pack goes on.** Inside `writeShared`
   (which every write that takes `packed-refs.lock` runs under) no git of
   this agent holds the lock, so one older than 15 minutes has no holder:
   no git of a pool agent holds it longer than a pack's bound (5 minutes)
   and its stop grace (30 seconds), in this process or the one it took over
   from. It is removed, and logged. The daily sweep, holding the cache
   exclusively, does the same for every lock file in the cache, a ref's own
   included.
2. **A pack's failure is logged, and counted.** Three failed packs of a
   cache in a row (one can be a pack cut by a stop) name it in
   `Store.PackFailures`, until a pack of it works: a delivery's, or the
   sweep's gc, which packs refs too.
3. **A finished pull's scratch is removed by the next pack.** A pull makes
   its scratch directory before its refs and removes it after deleting them,
   so a scratch ref whose directory is gone is nobody's, in any process.
   Each pack deletes those first.
4. **A git is stopped with its children.** Every git `gitcache` starts in a
   cache runs in a process group of its own, and stopping it sends the group
   SIGTERM; the git alone is killed if it outlives the grace. The
   `git http-backend` the cache's push and fetch routes run is not among
   them: it is killed outright when its request ends, and a ref lock a cut
   push leaves is removed by the sweep once stale. Bring it under the same
   stop if a cut push is seen leaving receive-pack running.
5. **A condition may be `impaired`: reported, and holding nothing.** The
   status report carries a `gitCache` condition: `impaired` while any cache
   is named by `PackFailures`, with a message naming the cache, the failures
   and git's error, and `ok` otherwise. `poolhealth.HealthyStatus` counts
   `impaired` as healthy, so the agent's `schedulable` is unchanged by it and
   the server's placement never reads it; the CLI shows it in `pool get` and
   the pool's message, after any condition that holds the pool. A CLI or
   server of an earlier release reads `impaired` as a status that holds the
   pool, but only to word a message: the agent decides `schedulable`, and
   the server reads conditions to explain a refusal only when the pool is
   unschedulable.

## Rejected

- **Hold the pool unschedulable while a cache fails to pack.** A cache is one
  remote's: every other remote's boxes, and this one's once its walk ends,
  are still served. Refusing every create on the pool for it turns one slow
  remote into a pool that takes nothing.
- **Log only, with no condition.** What made the incident 21 hours long is
  that nothing but the journal said so. The pool's resource is where an
  operator reads what is wrong with it.
- **Put the failure in the opaque `conditions` blob.** 26-11-26-003 rejected
  that for the disk: a client reading one key of an undocumented blob depends
  on a contract the API document doesn't state.
- **Remove a lock whenever a write fails on it.** Git's failure is prose on
  stderr, and a lock that is not stale may be a pack of the agent this one is
  taking over from. The age is what tells the two apart.
- **Count loose refs, and refuse new scratch past a threshold.** Every
  delivery already packs; the refs piled up because packs failed, which this
  recovers and reports. Counting means reading every loose ref's directory,
  which is the cost being avoided.
- **Kill a stopped git's group, at once or after the grace.** A gc's own
  pack-refs, killed before it removes its lock, would leave the lock this
  ADR exists to recover; and a kill sent after the git has been reaped can
  reach another git's group under a reused id. The group gets SIGTERM,
  which every git tool ends on, and only the git itself is killed after
  the grace.
