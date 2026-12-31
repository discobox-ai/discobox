# Provider review

- Preserve existing config bytes for semantically equal writes. Unnecessary
  cache invalidation can stop a local VM when the previous driver closes.
- Merge credentials under the row lock. Check omission, null, rotation
  and privileged endpoint changes, including nested fields.
- Keep API-only refusals out of shared store paths used by startup.
  Report refused endpoint fields without printing values or URL queries.
- Test configuration takeover and release on both drivers, including
  [PostgreSQL](configured_postgres_test.go), and check
  [pool marks](pool_mark_test.go) for changed instances.
