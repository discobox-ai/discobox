# Access review

- Check transitive portability with `go list -deps ./...` from this module.
  Keep dependencies within the standard library and the repository's
  dependency-free protocol code.
- Validate examples against [requestInput.check](commands.go) or a stub.
  Cover SSH without a variable, delegation alone, combined use and
  delegation, and policy-only destinations. Keep policy flags on one
  ordered scope so each argument modifies its preceding policy.
- Update help and the [skill](skills/discobox-access/SKILL.md) together.
  The [CLI conventions test](../cli/internal/cli/command_conventions_test.go)
  checks the route grammar copy against `secretroute.Syntax`.
- Show each grant's required route lists separately. Treat an omitted list
  field as unreported, since earlier services may ignore the query.
- In [wait tests](wait_test.go) distinguish approval, delivery and partial
  denial. Check JSON with and without timeout fields alongside timeout
  flags. Keep credentials and authorization headers out of debug output.
