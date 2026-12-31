# CLI review

## Command surface

- Walk the actual Cobra tree with the [conventions tests](internal/cli/command_conventions_test.go).
  Check inherited flag shadowing, where parsing stops and callers that pass
  arguments on to a tool. Keep examples and skills in sync. Regenerate the
  [public reference](../docs/public/cli.md) with `go tool task docs:generate`.
  Help and reference export must work offline.
- Test what a user can paste back from a listing, including quiet output,
  blank arguments, duplicate names, ID-shaped names and the same ID on two
  servers. Use the selected App for follow-up calls and errors.
- Preserve meaningful input order when times tie. For unordered inputs use
  a deterministic tie-breaker so a refresh cannot shuffle rows.

## Output and host boundaries

- Keep machine results on stdout and progress out of them. In full-screen
  mode send notes and questions through the frontend. Clear status rows
  before handing the terminal to another program.
- Trace sandbox-supplied text through errors, summaries, picker labels,
  styled spans, JSON and debug paths. Escape the final representation,
  bound work on untrusted content, and keep authoritative verdicts visible
  even when a label is truncated.
- Check what a child inherits, especially the primary token, Git overrides
  and proxy settings. Never put a bearer in Git arguments, diagnostics or
  a saved resume command. Validate remote paths and option-like arguments
  even when using an argument vector.
- Require consent before reading local paths named in pasted text or
  contacting a bundle-declared sign-in destination. Claim downloads inside
  a rooted directory. Check a single-file copy's length before publication
  even on a clean HTTP EOF.
- Lock the user's SSH config across installations. Preserve unrelated
  Includes and check both Windows and WSL path spellings in the
  [SSH tests](internal/cli/ssh_include_test.go). Keep elevated writes
  independent of user-supplied output paths.

## Streams and compatibility

- Test a stalled peer separately from local backpressure. Verify a blocked
  write stays blocked throughout the assertion. Exercise hangup, reconnect,
  cancellation and missing exit status in the [attach tests](internal/cli/attach_reconnect_integration_test.go).
- Check response changes against older peers. A new required response body
  can make a successful write look like a failure after the change already
  took effect. Avoid blindly retrying it.
