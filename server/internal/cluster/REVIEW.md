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
- A lease test that waits on a renewal's timing gives that renewal room on a
  PostgreSQL busy with other packages' tests: after a hung renewal and its
  retry, a hold has a tenth of its TTL left, so a test of that path uses a
  TTL of seconds, not `testTTL`.
- Bound each statement a duty's own lease loop makes (a poll's length):
  one on a connection that died without a word hangs until TCP gives up.
