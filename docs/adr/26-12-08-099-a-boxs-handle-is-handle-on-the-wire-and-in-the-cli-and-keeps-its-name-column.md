# 26-12-08-099 — A box's handle is `handle` on the wire and in the CLI, and keeps its `name` column

- **Status**: Proposed
- **Date**: 2026-12-08
- **Issue**: [#2241](https://github.com/discobox-ai/discobox/issues/2241)
- **Would supersede**:
  [26-11-19-075](26-11-19-075-a-boxs-name-never-holds-what-its-program-is-doing.md)
  §1's migration that renames the `sandboxes.name` column and its unique
  index, and §5's window for `config.name`. 075 §1's renaming of the API
  field, the CLI's and the console's fields, and its rule that `config.name`
  is retired and never reused, stand and are restated here (§§2–3). 075
  §§2–4 are not touched.
- **Relates to**:
  [0118](0118-whoever-serves-an-api-is-strict-and-whoever-reads-it-is-tolerant.md),
  compatibility across versions is not maintained;
  [26-11-23-522](26-11-23-522-a-frozen-box-is-paused-everywhere-with-no-deprecated-alias.md)
  §2, the last rename made as a hard switch;
  [26-10-23-600](26-10-23-600-the-cli-is-spelled-one-way-run-takes-its-source-and-only-commits-go-in.md)
  §1, old CLI spellings kept as untaught aliases;
  [26-12-01-572](26-12-01-572-an-event-names-a-box-as-its-listing-does.md)
  §3, which already gave the event its `handle`;
  [26-10-02-393](26-10-02-393-a-credential-request-and-its-grant-may-name-several-hosts.md),
  an earlier migration that made a downgrade unsafe.

## Context

A box's handle is the unique, generated identifier that commands and ssh
resolve. 075 §1 decided to rename it from `config.name` to `config.handle`,
and to rename the `sandboxes.name` column and its unique index with it. PR
#2122 implemented that together with #1462's fix. Its merge score (8/100)
asked for the rename to be split out, because it is a schema, API and CLI
break with no migration or rollback design. #1462's fix now ships without it
(the box's `name` and `activity` fields, which only add).

Where the handle is called `name` today, at `f8e2beb35`:

| Where | What | Kind |
| --- | --- | --- |
| `sandboxes.name`, unique index `idx_sandbox_project_name` (`server/internal/model/model.go`, `model.Sandbox.Name`) | the stored handle | durable state |
| `SandboxConfig.name` (required) and the create and update bodies (`api/openapi/server.yaml`) | the handle on the wire | API |
| `?name=` on `POST /api/projects/{p}/sandboxes/import` (`server/internal/server/sandbox_transfer.go`) | the imported box's handle | hand-written route |
| `sandbox.name` in an export's manifest (`sandboxexport.Spec.Name`) | the handle an import defaults to | file format |
| `--name` on `discobox admin box create`, `update`, `import` and `transfer` (`cli/internal/cli/sandbox.go`, `sandbox_transfer.go`) | the handle | CLI |
| `BoxSettings.Name` and the CLI's `ConfigName` uses (`cli/internal/tui/data.go`, `cli/internal/cli`) | the handle | code |

An event already calls it `handle` (572 §3; `model.SandboxEventData.Handle`).
`discobox run --name` sets the given name, not the handle, and is not part of
this.

The merge score found these faults in #2122's rename (`b2273b9`):

- `renameSandboxNameToHandle` renamed the column and the index before
  `AutoMigrate`, and was run only on SQLite.
- A server rolled back to an older release would find no `name` column.
  Its `AutoMigrate` adds one, `NOT NULL` with no default. SQLite refuses
  that on any table, and Postgres refuses it on a table with rows. The
  older server would not start.
- `isSandboxNameViolation` (`server/internal/store/sandboxes.go`) knows a
  duplicate handle by error text: SQLite names the columns
  (`sandboxes.project_id, sandboxes.name`), Postgres names the index. A
  rename changes both texts. If the text is missed, a duplicate answers 500
  instead of 409, and a generated handle that collides is no longer
  retried (#1987).
- `addHandleToSandboxEvents` rewrote every stored event on every start,
  outside a transaction, and skipped events it could not decode.
- `config.handle` was required in responses, so a new CLI could not read an
  older server. An import sent only `?handle=`, which an older server
  ignores.
- `--name` on the admin commands became `--handle` with no alias.

The issue requires that a rollback to the previous release still starts.

## Decision

### 1. The column keeps its name; the code calls it `Handle`

The `sandboxes.name` column and `idx_sandbox_project_name` keep their names.
There is no schema migration. `model.Sandbox.Name` becomes
`model.Sandbox.Handle` and keeps `gorm:"column:name;..."`, so the Go code
says handle everywhere and the database is unchanged.

So:

- A rollback to any earlier release finds the table as that release left
  it, and starts.
- `isSandboxNameViolation` matches the same SQLite and Postgres texts as
  today. It is renamed `isSandboxHandleViolation`, and keeps matching the
  stored names. A duplicate handle still answers 409 and a generated handle
  is still retried.
- `TestMigrateFromReleaseSchemas` needs no new step, because there is no new
  step.

The column's name is seen only by SQL in `internal/store` and
`internal/database`. A comment on the field says the column is the handle,
and why it is called `name`.

### 2. The wire says `handle`, from one release on

`config.name` becomes `config.handle` in `SandboxConfig` (required in a
response, as `name` is today), the create body and the update body. Nothing
on the API accepts or returns `config.name` any more. Per 075 §1, `name` is
retired on the create body and never given another meaning there.

The import route reads `?handle=`. It refuses `?name=` with 400 and a message
naming `handle`, so an older CLI's import does not quietly fall back to the
handle the archive carries.

Older CLIs break against a new server: their strict client requires
`config.name` and refuses the unknown `handle`. A new CLI breaks against an
older server the same way, in reverse. This is accepted, as for `paused`
(522 §2), under 0118's standing rule: compatibility across versions is not
maintained, and a breaking client is the signal to upgrade. The CLI replaces
an older local server it starts, so the usual pairing never mismatches. The
owner chose this over a window in which the server sends and accepts both
(2026-12-08, on this ADR's issue).

### 3. The CLI says `--handle`, and keeps `--name` as an alias

`discobox admin box create`, `update`, `import` and `transfer` take
`--handle`. `--name` stays on each as a hidden alias that sets the same
value, taught nowhere, under 600 §1's rule that old spellings stay working
as aliases. Giving both with different values is an error. The CLI's and the
console's fields follow (`ConfigName`, `BoxSettings.Name` → `Handle`).
`-o json` and `-o yaml` print the API's record, so they print
`config.handle`.

The alias costs a flag per command and holds no state, so it needs no end
date. Removing it later is a CLI change alone.

### 4. An export keeps `sandbox.name`

An export is a file that a server of another release imports. Its manifest
keeps the key `name` for the handle, and `sandboxexport.Spec.Name` becomes
`Spec.Handle` with `json:"name"`. The format version does not change. An
archive written before or after this change imports on either side of it.
Like the column, it is durable state, and its key is not a reader-facing
name.

### 5. No event backfill

Events already carry `handle` (572 §3). The startup step that writes a
`sandbox.updated` event wherever a box's latest event differs from the
store's projection (`store.BackfillSandboxEvents`) already covers events
written before the field existed. This change adds no event field and
rewrites no stored event.

## Alternatives rejected

**Rename the column and the index, made rollback-safe** (075 §1 as
written). Making a rollback survive the rename means keeping a `name` column
that an older server can read and write. That takes one of two forms. Both
columns can be written and kept in step: a trigger on each of SQLite and
Postgres, or every write in the store doing it, and a unique index on each.
Or a later release can drop `name`, which only moves the unsafe rollback to
that release. Either way the rename also has to carry the duplicate
detection across two index names and both databases' error wording, and get
a migration and rollback test on each database. The column's name is read by
nobody outside two packages, so all of that buys only a column that matches
the field above it. A comment does that.

**Rename the column, and declare rollback past it unsupported** (as 393
did). Rejected: the issue's done-when is a rollback that starts, and nothing
the rename gains is worth losing it. 393 accepted an unsafe rollback because
keeping the old column would have cost a column written and never read.
Here, keeping the column costs nothing.

**A one-release window on the wire** (075 §5): the server sends both
`config.name` and `config.handle`, accepts either, and refuses a body that
sets both to different values. Rejected by the owner in favour of §2. The
window helps only an older CLI against a newer server. 0118 does not support
that pairing, and the autolaunch prevents it locally. A new CLI against an
older server would also need handle to be optional in responses and a
fallback to `name`, which is a second skew path to keep and test for a
release. `paused` (522) set the precedent.

**`--name` removed outright, with no alias.** Rejected: an alias is free, and
scripts that create or import boxes with `--name` keep working. 600 §1 keeps
shipped spellings this way.

**Rename the export's key.** Rejected: an archive outlives the release that
wrote it, and reading two keys, or bumping the format version and refusing
older archives, costs more than a key that only code reads.

**Keep `config.name` on the wire as well, and rename only the CLI.**
Rejected: the wire is where `name` means two opposite things (`config.name`
and the box's `name`), which is the reason for the rename.

## Consequences

- The database schema is unchanged, so a rollback to any earlier release
  starts with the table it left.
- An older CLI cannot list, create or update boxes against a server with this
  change, and a newer CLI cannot against an older server. Both are upgraded
  together. The release notes say the field changed and that older CLIs
  must be upgraded.
- Scripts that read `.config.name` from `-o json` read `.config.handle`.
  Scripts that pass `--name` to the admin commands keep working.
- The Go field name, `Handle`, and the column name, `name`, differ. This is
  stated on the field and in `internal/store`'s `DESIGN.md`.
- The in-box `discobox` skill, `docs/public`, and the design docs that name
  `config.name` change in the implementing change.
- #2122 lands #1462's fix without the rename. 075's `Status` line is updated
  to name the parts of §§1 and 5 this ADR supersedes when either is accepted.
