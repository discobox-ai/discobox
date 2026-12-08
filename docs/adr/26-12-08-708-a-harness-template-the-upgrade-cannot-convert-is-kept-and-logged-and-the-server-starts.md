# 26-12-08-708 — A harness template the upgrade cannot convert is kept and logged, and the server starts

- **Status**: Accepted with #2228 (supersedes [26-10-30-457](26-10-30-457-harness-settings-are-literal-and-credentials-use-json-bindings.md) §5 only for the server's
  database migration's refusal of an unknown executable template)
- **Date**: 2026-12-08

## Context

ADR 26-10-30-457 retired harness file templates. Its §5 upgrades stored
documents in place: exact credential references and the trust suffixes a
release shipped are converted, and an unknown executable template "fails
explicitly, preserving the original stored state".

In the server that failure is the whole database migration
(`migrateHarnessFileBindings`), so it is every start. Releases through
v0.18.x copied a bundle's files, `template` flag included, into a harness
config's `files`, and from there into `configured_files` and capture receipt
baselines. A user who registered a harness with a template of their own
(`{{ .secrets.X | json }}`, say) has a server that cannot start, and no API
to fix the row, since the API is what does not start.

The owner's requirement since (2026-12-08) is that a database is never too
old to migrate.

## Decision

1. The migration upgrades file by file. Every file it can convert is
   converted, as 26-10-30-457 §5 says, whatever sits beside it in the same
   document.
2. A file holding a template it cannot convert keeps its content verbatim,
   and loses the retired `template` flag. That is what the server's model
   already reads it as (the flag is no part of it, and the next write of the
   row drops it anyway), so nothing a reader sees changes, and nothing is
   evaluated or discarded. A capture receipt's copy of the file is kept the
   same way.
3. The migration logs each such file once, as it converts it: the harness
   config's ID, slug and project, the column, the path, why it was refused,
   and where to rewrite it as literal settings with `{"$secret": "NAME"}`
   bindings. A file saved from discoboxes (`configured_files`) is rewritten
   with `admin harness edit <harness> <path>`. A bundle's file is rewritten in
   the bundle, which is then refreshed (`admin harness refresh`): a refresh
   reads a bundle that still declares a template and refuses it
   (26-10-30-457, Consequences), and an edit of a bundle's file is the
   person's override, which a config registered before overrides refuses
   until that refresh.
4. A document that is not JSON at all is left as it is and logged on every
   start, and the migration goes on. No release wrote one: the column is
   only ever written by the model's JSON serializer. Such a row was
   unreadable before the upgrade and stays so, and the upgrade cannot write
   in its place what it held; the log on every start is what names it.

## Alternatives rejected

- **Keep the refusal, and say how to get out of it.** The way out would be
  editing the database by hand, and it contradicts the requirement that a
  database is never too old to migrate.
- **Keep the whole document as stored, template flag and all, and log it on
  every start until fixed.** The flag is not in the model, so any write of
  the row (a capture save, a refresh, an unrelated update) drops it and ends
  the warning without fixing anything; and one unconvertible file would hold
  back every convertible file beside it.
- **Drop the file the upgrade cannot convert.** It may be the only copy of a
  template the person wrote, and the person needs it to write the literal
  file.
- **Mark the harness config unusable, and refuse discoboxes on it.** A new
  state on the row and in the API for a case only a custom template from
  before v0.19.0 reaches, for a harness whose other files and credentials
  still work.

## Consequences

An affected server starts, and every other harness and file works. The
affected file reaches boxes as the template's text until it is edited. A
credential file then holds no credential, so the harness starts signed out;
a settings file may stop the harness reading its settings, or starting, the
way any malformed settings file would. The warning is in the server's log
once, at the upgrade. The sandbox agent's own reads of a delivered config or
a capture checkpoint still refuse an unknown template (26-10-30-457 §5):
those documents come from a server that already converts, and a refusal
there fails one box, not the server.
