# Database review

- Exercise fresh, previously upgraded and partially upgraded databases.
  Check for historical columns before reading them. Give retired enums and
  new history-dependent fields an explicit conversion.
- Keep rolling rollback possible. A previous server can recreate an old
  unique index by name and fail on newly valid data. Check compatibility
  names and PostgreSQL schema selection as well as SQLite.
- For route changes update [route table coverage and stamps](upgrade_routes.go).
  Include nullable sibling columns. Mark affected delivery work through
  `reconcile.MarkTx` in the narrowing transaction.
- Avoid wrapping SQLite migration in a writer transaction. Include the pool
  handles when constructing a DB over the PostgreSQL move transaction.
  Run `go tool task test:postgres` for driver-specific changes.
- Keep bound values out of SQL diagnostics, including GORM's separate Scan
  path. On a GORM change run [SQL logging](sqllog_internal_test.go),
  [cancellation](sqllog_cancel_internal_test.go) and [transaction tests](write_tx_internal_test.go).
- Retain automatic WAL checkpoints for bursts. Keep expensive conversion
  retries out of user-triggered pruning.
