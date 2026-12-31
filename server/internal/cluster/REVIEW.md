# Cluster review

- After waiting for a lease, recheck the work against the primary. A replica
  can miss the previous holder's write. Stop on `Lost` and check it before
  irreversible steps such as sending an OAuth refresh.
- Bound individual renewal attempts. Wait for release at shutdown and ensure
  a resource-specific duty notices deletion by another server.
- Keep `ID` for continuity and `RunID` for per-run work. Test restart, a live
  twin and a lease handed to another holder.
- Use `keptTTL` in tests that expect a hold to survive ordinary database
  delays. Reserve `testTTL` for expiry tests.
