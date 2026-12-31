# Store review

- Scope queries by project and check unique constraint handling on both
  drivers. Match named store errors through wrapping. Preserve intentional
  zero values on updates.
- Lock projects before parent changes, pools and harnesses before dependent
  sandboxes. Acquire multiple rows of a kind in stable ID order. Check
  association changes against concurrent renames and the existing PostgreSQL
  key-share locking path.
- Re-read locked state in batch writers. Keep runtime reports from overwriting
  intent, current associations or fields owned by independent observers.
- Exercise concurrent edit, transaction rollback and resumed event reads for
  new event fields. Update both direct writers and related-table notifications.
- Lock a delegation before enumerating children for a cascade. Cover project
  deletion as well as individual deletion for secret-owned tables.
- Keep sealed column registration, re-sealing and offline checks together.
  Test an unrelated edit racing a secret rotation.
