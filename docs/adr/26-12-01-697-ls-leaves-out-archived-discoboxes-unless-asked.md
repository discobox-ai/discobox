# 26-12-01-697 — `ls` leaves out archived discoboxes unless `--archived` is given

- **Status**: Accepted with #1933 (supersedes [26-10-10-954](26-10-10-954-ls-lists-every-discobox-and-narrows-by-on-source-and-tag.md)
  §1's "lists every discobox in the project" for the archived discoboxes, and
  narrows §3's "a name the listing shows" to the listing `ls --archived`
  shows; its filters, §2, and which listing names resolve against, §3, stand)
- **Date**: 2026-12-01
- **Issue**: [#1581](https://github.com/discobox-ai/discobox/issues/1581)
- **Relates to**: [26-09-30-188](26-09-30-188-the-consoles-filters-open-on-everything-and-are-kept-per-directory.md)
  (the console's filters, its archived toggle among them)

## Context

`discobox rm` archives a discobox, and the server keeps it for the project's
archive retention (24 hours by default) before purging it. Since 26-10-10-954
§1, plain `discobox ls` lists every discobox in the project, so an archived one
stays on it, STATE `archived`, until it is purged (`cli/internal/cli/list.go`
filters on server, source, tags and parent, never on state). The console hides
archived boxes by default and shows them on `A` (`cli/internal/tui/list.go`,
`sandboxList.shown`), and the getting started guide says `rm` "archives it and
removes it from the normal list". So the CLI disagrees with both, and `ls` had
no way to leave the archived out but `-o json` and a filter of one's own.

## Decision

1. **`discobox ls` leaves out the archived discoboxes** by the console's own
   test: a discobox displayed `archived` or `archiving` (the console's
   `toTUIState`). One whose archive failed is displayed `error`, and stays
   listed, as it does in the console, since it is the one somebody has to
   retry or purge. This holds for every output, `-q` and `-o json` included:
   the flag says which discoboxes are listed, and the format only how.
2. **`--archived` lists them too**, beside every other discobox, so the
   listing is what it was before. It narrows nothing and is not "only the
   archived": a filter that shows one state would be a second way of spelling
   a STATE filter `ls` does not otherwise have. It combines with `--on`,
   `--source`, `--tag` and `--parent` as they do with one another.
3. **Name resolution is unchanged.** `rm`, `start`/`stop`/`restart`, `tag`
   and `rename` still match a name against the project's listing with no
   filter, archived discoboxes included (26-10-10-954 §3). A name
   `ls --archived` shows is still found, so §3's "a name the listing shows
   must not come back as no such discobox" now reads of that listing, and a
   name plain `ls` hides can still be acted on, as in the console; the pickers
   still offer only the discoboxes with a runtime. `admin box unarchive` and
   `purge` take IDs, which `ls --archived` prints.

## Alternatives rejected

- **Keep `ls` as it is and correct the guide.** The CLI and the console would
  keep listing different things by default, and the CLI still could not hide
  archived boxes. Declined by the owner on the issue.
- **`--all`** for the flag. `ls --all` meant "every directory's discoboxes"
  until 26-10-10-954 removed it; giving the same spelling a different meaning
  would surprise anybody with it in a script or in their fingers. `--archived`
  says what it adds.
- **Hide them in the table only and keep them in `-o json`.** A script reading
  JSON would then see boxes a person reading the table does not, for the same
  command; the flag is there for both.
- **Key on the desired state** (`sandboxArchived`, the test `push` makes
  ahead of the server's refusal). It hides a discobox whose archive failed,
  which the console shows as `error`, from the person who has to retry or
  purge it, and it would make `ls` and the console disagree on that row.
- **Filter in the shared listing (`listProjectSandboxes`).** Every command that
  resolves a name reads it, so `rm NAME` or `tag NAME` of an archived
  discobox would stop finding it.

## Consequences

- A discobox disappears from plain `ls` the moment `rm` archives it, as the
  guide says; `ls --archived` finds it to unarchive or purge before retention
  does.
- A script that read archived boxes from `ls` needs `--archived` now.
- `ls` and the console agree by default on the archived; they still narrow by
  different things otherwise (26-10-10-954, Consequences).
