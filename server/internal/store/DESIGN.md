# Persistence and concurrency

The store owns resource queries, conditional updates, sealed columns and
transactional event projection. [Resource services](../resources/DESIGN.md)
decide policy and translate errors. Preserve sentinel causes across that
boundary, particularly `ErrNotFound` and `ErrGenerationConflict`.

## Choosing a read

- Ordinary [reads](store.go) may use a PostgreSQL replica. Use `OnCurrentRead`
  when a committed change must already be visible, such as a newly created
  issuer key. `WithPrimaryRead` binds to the authoritative write handle.
- In [Transaction](transactions.go) always use the supplied store and DB.
  Even a current outside read misses uncommitted writes. Lock the rows that
  determine a subsequent write and capture its response before returning.
- A generation guard protects a lifecycle decision against newer intent.
  It does not protect fields another writer updates within that generation.
  Use targeted updates and SQL revisions where readers compare versions.

## Sandbox Events

[Event projection](sandbox_events.go) records a sandbox's final state in
the same transaction as the change. A nested transaction shares the outer
batch. Note each affected sandbox, including changes to related rows such
as approval requests and credential refusals. A deletion needs its own
notification because the final row is gone.

Readers need the log and cursor from the authoritative database. Advancing
past an unseen write on a lagging replica could permanently omit it from a
resumed stream. Keep the event projection aligned with listing semantics,
including display name, ancestry and failure redaction at the API.

## Secrets

[Sealing](encryption.go) binds stored values to scope and resource.
Re-encryption can change stored bytes without changing the value. Use
plaintext equality to decide value generation. Read the latest credentials
under lock before retaining them in a whole-row update. A stale writer can
otherwise reverse rotation.
