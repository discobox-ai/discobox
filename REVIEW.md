# Cross-package review

## Ownership and compatibility

- For a lifecycle change, trace the transaction through the dirty mark and
  [reconciliation](server/internal/reconcile/DESIGN.md). Check a retry after
  a crash and a second update arriving while the first is being reconciled.
- Keep public DTOs at the API boundary. Providers use domain types and the
  pool's own contracts. A new shared package belongs under `pkg/` and in
  the [package map](DESIGN.md#root-module-package-map).
- Exercise both sides of a wire or storage change across upgrades. A new
  server can meet an older agent, a draining process can still write, and a
  rollback may read files the new release produced.
- When renaming a command or concept, check skills, help, examples and prose
  references as well as callers. Keep ADR identifiers out of user-facing text.

## Contracts and trust

- Check the [source specs](DESIGN.md#api-contracts) and generated clients
  together. Extending a closed object with `allOf` leaves its base rejecting
  the added fields. For time cursors, preserve subsecond precision across
  serialization and test multiple records in the same second.
- At a relay, bind the caller's identity to the resource being accessed.
  Try omitted and conflicting scope parameters. For tokens verified on
  another clock, apply skew to both issued-at and not-before.
- Check what a [credential route](pkg/secretroute/DESIGN.md) actually
  constrains. A repository in a query parameter or a ref in a Git push
  does not narrow a host/path grant. Verify examples against the matcher.
- Treat sandbox output as untrusted even in logs, terminal titles and links.
  Keep bracketed-paste handling consistent in the terminal and agent.
  Removing one embedded marker can join two fragments into another marker.
- Verify hosted sandbox isolation at creation, fork and restore. Provider
  defaults may supply account credentials or access to other machines.
  Keep `pool-agent/vmtest` out of production binaries.

## Durability and streams

- Use [fsdurable](pkg/fsdurable) for state trusted after a host crash.
  Persist referenced data before publishing its marker. A directory sync
  can fail after rename. Check what is already visible before retrying or
  removing anything. Repeating a failed sync cannot prove lost bytes survived.
- For an attach change, exercise a stalled reader, half-close, reconnect and
  exit. A peer blocked writing data can also be unable to answer a heartbeat.
  Check [positioned delivery](pkg/execstream/resume/DESIGN.md) at both ends.
  Require an explicit exit where a disconnect could be mistaken for success.
- Keep sandbox name and program activity separate. A combined display label
  cannot safely initialize a rename or identify a resource.

## Build and release

- Write generated output through [genfile](pkg/genfile) to avoid triggering
  watchers on unchanged files. Build into fresh outputs before publishing.
- Put reproducible steps in the Taskfile. Check path filters and working
  directories in CI, including the docs-only path. Portable tests must work
  without Docker. Tests on fixed ports can receive sandbox agent probes.
- Run `go tool task ci:e2e:cli` before merging changes to the smoke runner
  or E2E helpers. Those files alone select no tests on a pull request.
- For a repostd upgrade, compare rules and starter files across versions.
  Sync skips the Taskfile, local docs and [.repocheck.yaml](.repocheck.yaml).
  Check for waivers that no longer match a finding.
- Stage every release asset before attestation. Check the signing workflow
  and ref against trusted release metadata. Verify embedded assets for each
  target architecture and check [main-build pruning](internal/cmd/discobox-main-build/REVIEW.md).
- Keep [Ubuntu pins](DESIGN.md#ubuntu) aligned across architectures. Test
  mirror fallback and index freshness when changing apt setup.
