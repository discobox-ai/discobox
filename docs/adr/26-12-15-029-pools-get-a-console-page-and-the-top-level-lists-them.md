# 26-12-15-029 — Pools get a console page, and the top level lists them

- **Status**: Proposed. Decided by the owner on the Dec 15, 2026 call.
  Changes two current-state rules, no ADR's: `cli/DESIGN.md`'s "`pool` is not
  a root command" and `cli/internal/tui/DESIGN.md`'s "the machine … is never
  called a pool", which named pools in two places only.
- **Date**: 2026-12-15
- **Relates to**: [0112](0112-the-top-level-is-for-people-not-a-transport-diagnosis.md) §1
  (the top level holds what serves somebody using discobox),
  [26-11-04-204](26-11-04-204-help-is-grouped-and-colored-and-a-terminal-is-driven-from-the-top-level.md) §1
  (root help groups),
  [0131](0131-the-launcher-answers-every-servers-credential-requests-and-names-the-server-its-config-screens-edit.md) §2
  (a config page is one server's, and the header names it),
  [26-11-17-316](26-11-17-316-a-pool-reports-its-snapshots-and-each-box-what-it-started-from.md) §7
  (the pool cards).

## Context

Pools are the only way to put discoboxes on a provider, and adding providers
is getting cheap: the new-driver skill writes a driver from a provider's
documentation. Making and changing a pool is still only `discobox admin pool`,
which is raw CRUD: a pool needs a provider instance first, and each takes its
own flags. Nothing friendlier exists.

Somebody who is not an administrator meets pools too. `discobox run --pool`
places a discobox on a pool by ID, short ID or name, and the only listing that
says which pools exist is `discobox admin pool ls`. The console names pools in
two places only: the run options' Pool row, when a project has more than one,
and the pool cards, reached by name from the palette.

## Decision

### 1. The top level lists pools, and only lists them

`discobox pool` (`pools` is its alias, as every group's plural is) lists the
project's pools when run with no subcommand: the same listing, columns, JSON and
`-q` as `discobox admin pool ls`. `discobox pool ls` is the same listing, the
spelling every group lists with. It has no other subcommand. It sits in the
Resources group, next to `secret` and `trust`.

This is the top level 0112 §1 describes: what somebody using discobox needs,
here the pool to pass to `run --pool`.

### 2. Making and changing a pool stays under `admin`

`discobox admin pool` keeps create, update, remove, set and clear the
default, and the operator's commands (clear-cache, resources, console, logs,
pprof, guest-image). Making a pool means choosing a provider instance and
sizing a machine: it is administration, and its being involved is acceptable
there.

### 3. The console has a Pools page

The Pools page is a page right of the tree, beside Harnesses (F3) and Secrets
(F4), on F5, built the way they are: a list on a function key, one letter per
action, and every action the same API call `admin pool` makes. It is one
server's, and the header names it (0131 §2).

- It lists the project's pools: name, platform, state and readiness, and which
  is the default.
- It creates a pool: a name, one of the project's provider instances picked
  from a list, and the sandbox OS, with the sizes left to the provider's
  defaults unless given.
- It edits a pool's name and sizes, sets it as the project's default, and
  removes it after a confirmation that defaults to No.

This is the friendly way to make and change pools that §2 leaves out of the
CLI.

The console's rule that a person never meets the word "pool" no longer holds.
The machine row under the list is unchanged; the word is now on a page of its
own as well as on the run options' Pool row and the pool cards.

## Consequences

- `cli/DESIGN.md` drops `pool` from its list of commands that are not root
  commands, and says the root `pool` only lists.
- `cli/internal/tui/DESIGN.md` describes the Pools page with the other pages,
  and its machine-row section no longer says the word appears in two places
  only.
- The page needs data-source calls the console does not have yet: create,
  update, delete, and set the default, each the API call `admin pool` makes.

## Open

- The pool cards (26-11-17-316 §7) stay palette commands. Whether they move
  onto the Pools page, as a pool's own card, is left until the page exists.
- Egress, clear-cache, the host console and logs stay `admin pool`'s. The page
  may offer them later, one action each.

## Alternatives rejected

- **A friendlier `discobox pool create` at the root.** Considered by the owner
  on the call and dropped: creating and changing pools is an administrative
  task, it stays under `admin`, and the console is where it gets friendly.
- **Managing pools at the root as well as listing them.** The same reason: a
  user needs to find a pool, not to make one.
- **Only the console page, no root command.** Somebody passing `--pool` to
  `run` from a shell needs the pool's name or ID from a shell.
