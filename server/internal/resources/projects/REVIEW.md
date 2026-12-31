# Project review

- Check new provider and pool creation restrictions against project copy.
  Use `services.CopiedName` for previously valid names the current API rejects.
- Check every new secret field against `copySecret`. Preserve provenance
  of addresses and images supplied by people. Never carry an existing
  credential across an endpoint change without authority to do so.
- Test a default-project change with configuration-managed resources and
  check rollback on conflicts. Check membership removal on live streams.
