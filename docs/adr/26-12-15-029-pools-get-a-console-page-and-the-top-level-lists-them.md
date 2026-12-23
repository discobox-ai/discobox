# 26-12-15-029 — Pools get a console page, and the top level lists them

- **Status**: Accepted. Decided by the owner on the Dec 15, 2026 call.
  Changes current-state rules, no ADR's: `cli/DESIGN.md`'s "`pool` is not a
  root command", and in `cli/internal/tui/DESIGN.md` "the word appears in two
  places only", the machine row's reason for not saying pool, the window's own
  keys (F1, F3, F4 and Ctrl-O) and the header's offer of F3 and F4, and the
  pool cards' reason for being palette-only.
- **Date**: 2026-12-15
  Accepted by merging [#2530](https://github.com/discobox-ai/discobox/pull/2530), 2026-12-16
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
is getting cheap: `discobox-ai/vm`'s `new-driver` skill
(`.agents/skills/new-driver`, vm#353) writes a driver from a provider's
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
spelling every group lists with. It has no other subcommand, `get` included:
finding the pool to pass to `run --pool` needs its name or ID, which the
listing gives, and what `get` adds (the provider instance, the sizes, the
snapshots) is what somebody administering the pool reads. It sits in the
Resources group, next to `secret` and `trust`.

This is the top level 0112 §1 describes: what somebody using discobox needs,
here the pool to pass to `run --pool`.

### 2. Making and changing a pool stays under `admin`

`discobox admin pool` keeps everything it has: `ls` and `get`, create,
update, remove, set and clear the default, and the operator's commands
(clear-cache, resources, console, logs, pprof, guest-image). Making a pool
means choosing a provider instance and sizing a machine: it is
administration, and its being involved is acceptable there.

The listing is then at two paths, `discobox pool` and `discobox admin pool
ls`, on purpose. 0112 rejected a second path for `status` because the command
was leaving the top level and an alias would have kept the word there. Here
nothing leaves: `admin pool` stays the whole of a pool's administration,
reading it included, and the root gains a listing because somebody who is not
administering pools needs one.

### 3. The console has a Pools page

The Pools page is a page right of the tree, beside Harnesses (F3) and Secrets
(F4), on F5, built the way they are: a list on a function key, one letter per
action, and every action the same API call `admin pool` makes. F5 is one of
the window's own keys with F1, F3, F4 and Ctrl-O, answered from every screen,
and the header offers it from everywhere, as it does F3 and F4, to every
project, one pool or many. It is one server's, and the header names it (0131
§2).

- It lists the project's pools: name, platform, state and readiness, and which
  is the default.
- It creates a pool: a name, one of the project's provider instances picked
  from a list, and the sandbox OS, with the sizes left to the provider's
  defaults unless given.
- It edits a pool's name and sizes, and sets or clears the project's default
  pool. A size change asks first, with a confirmation that defaults to No and
  says the pool's machine may be replaced to take the new size, which stops
  the boxes on it: a provider that cannot resize a machine in place replaces
  it. A name change asks nothing.
- It removes a pool after a confirmation that defaults to No. The server
  refuses to delete the project's default pool, so on the default the remove
  action is shown disabled, saying to clear the default first; nothing is
  cleared on the person's behalf. The server also refuses to delete a pool
  that still holds boxes, archived ones included, which the page cannot all
  see: that refusal is shown as the server gives it, after the confirmation,
  and no box is removed on the person's behalf.

This is the friendly way to make and change pools that §2 leaves out of the
CLI.

The machine row under the list is unchanged, and still does not call the
machine a pool. Its reason changes: not that the person reading the window has
never heard of pools, since the header now names Pools to everybody, but that
the row answers what somebody about to start another discobox wants to know,
how much of this machine is in use, and the word adds nothing to that. What
changes is where else the word appears: no longer "in two places only" (the
run options' Pool row and the pool cards), but also on the header's F5 and a
page of its own.

The pool cards stay palette commands bound to no key. Their reason changes:
not that only somebody who already knows there are pools should reach them,
since the page now shows pools to anybody who presses F5, but that they are a
diagnosis of snapshot builds rather than something a person managing pools
needs on a key.

## Consequences

- `cli/DESIGN.md` drops `pool` from its list of commands that are not root
  commands, and says the root `pool` only lists.
- `cli/internal/tui/DESIGN.md` describes the Pools page with the other pages,
  adds F5 to the window's own keys and to what the header offers from
  everywhere, gives the machine row its new reason, and no longer says the
  word appears in two places only.
- `tui.DataSource` gains what the page needs, each the API call the matching
  CLI command makes: the project's provider instances (`admin provider ls`),
  for the create form's pick list; create, update and delete a pool
  (`admin pool create`, `update`, `rm`); and set and clear the default
  (`set-default`, `unset-default`). Its pool listing (`Pools`) also carries
  each pool's provider instance, state, readiness and sizes, which the page
  shows and edits.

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
- **Offering F5 only to a project with a second pool.** It would keep the
  machine row's old reason, but the page is where a person makes their second
  pool, so it cannot wait for one to exist.
