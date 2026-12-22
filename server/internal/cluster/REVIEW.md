# Cluster Review

- A duty only one server may do takes a lease here and stops when `Lost`
  closes. A process-local mutex or singleflight alone is not enough once two
  servers share the database.
- A duty that can't stop part-way (an OAuth refresh already sent) checks
  `Lost` before it starts the step, and a waiter waits at least as long as
  the holder's worst case before giving up.
- After waiting for a lease, re-read from the primary (`store.WithPrimaryRead`)
  whatever decides whether the work is still needed: a lagging replica shows
  the value from before the previous holder did the work, and sends the
  waiter to do it again. This is about another server's write; a read after
  this process's own write uses `store/REVIEW.md`'s `CurrentRead`.
- Startup work that resets what running servers observe is gated on
  `OthersLiveAtJoin`.
- Release leases when a duty ends, and wait for the release when the server
  stops; expiry is for servers that die.
- A duty held per resource (a pool's channel) stops when the resource is
  gone, on every server: only the server whose reconcile removed it is told.
- Name work by `RunID`, not `ID`, when a later run must not take it for its own.
- A lease test uses `keptTTL` (12s), which `join` gives it, unless it waits
  for a lease to expire. With `testTTL` (1.2s), one database write of 600ms
  loses the lease, and CI runners have writes that slow. Use `testTTL` in a
  test that waits for an expiry, so that the test stays fast. Call
  `t.Parallel()` in a test that waits for seconds.
- Bound each statement a duty's own lease loop makes (a poll's length):
  one on a connection that died without a word hangs until TCP gives up.
