# Model review

- Update `AllModels`, upgrade steps and DTOs together. Keep enum tags,
  registry values and [OpenAPI](../../../api/openapi/server.yaml) aligned.
  Check [enum synchronization](enumsync_test.go) and [contracts](enum_contract_test.go).
- For each manifest edit test both fingerprints against existing containers.
  Check hot delivery, restart and rebuild separately.
- Preserve whole-state comparison in `SandboxEventData.SameState`, excluding
  `At`. A field missing from comparison can suppress its own event and backfill.
- Justify indexes with the actual store query, including project scope.
  Retire obsolete indexes explicitly. Check uniqueness after hard deletion.
