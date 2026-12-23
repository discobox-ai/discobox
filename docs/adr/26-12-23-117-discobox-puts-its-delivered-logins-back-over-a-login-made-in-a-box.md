# 26-12-23-117 — Discobox puts its delivered logins back over a login made in a box

- **Status**: Accepted. It supersedes:
  - in
    [26-12-18-506](26-12-18-506-save-back-is-removed-and-what-it-saved-stays-with-its-config.md)
    §5, the rule that leaves a credential file alone once it holds a login made
    in the box, the rule that the restore loop considers only entries whose
    delivered form carries a sentinel, the same protection at install, and the launchers' `guard` for
    opencode and omp; in §8, the requirement that an in-box login survives the
    restore loop; and, in its Consequences, that a login made in a box stays
    there;
  - in
    [26-10-30-457](26-10-30-457-harness-settings-are-literal-and-credentials-use-json-bindings.md),
    the protection of newer local logins that Discobox delivers over, and, for
    omp, the rule that a database is written only through the CLI's export and
    import commands;
  - in
    [26-10-14-718](26-10-14-718-the-omp-harness-imports-its-credentials-and-publishes-through-an-extension.md)
    §2, delivery through `omp auth import`;
  - in
    [26-10-15-848](26-10-15-848-the-opencode-harness-runs-opencode-2.md), the
    rule in §3 that an account connected inside a box is never logged out; and
  - in
    [26-12-15-359](26-12-15-359-a-client-signs-in-to-a-harness-from-its-bundles-declaration.md)
    §3, that a running box's files change only at the next harness launch, that
    a login made in a box for a provider with no sign-in works as before, and
    that one made over a sign-in lasts until the next launch.
- **Date**: 2026-12-23

  Accepted by merging #2835, 2026-12-23.
- **Issue**: [#2822](https://github.com/discobox-ai/discobox/issues/2822)

## Context

A box holds no real credential. Discobox gives it a sentinel, a stand-in value
that the pool's proxy swaps for the real one on the way out. A person can still
log in inside a box with a CLI's own `/login`. That login writes real tokens to
the box's disk.

ADR 26-12-18-506 §5 has the sandbox agent keep such a login. Its 30-second
restore loop leaves the whole credential file alone once any secret field holds
a value Discobox didn't deliver. The launchers for opencode and omp, which keep
logins in a SQLite database, skip their import in the same case.

Save-back, which copied a box's login into the harness config, is gone (506
§1). A login made in a box now stays only there. The real tokens stay on disk,
and a later login set in the harness config never reaches that box. This has
happened in two of the owner's boxes.

A harness config's login reaches a box in four ways:

1. A credential file the agent writes, such as Codex's `auth.json`.
2. A sign-in (ADR 26-12-15-359), which the harness's launcher writes into the
   CLI's own store at each launch. The restore loop skips the variables a
   sign-in holds.
3. An entry in opencode's or omp's database, which the launcher imports from a
   delivered document or a sign-in.
4. An environment variable the CLI reads itself, which is how Copilot gets its
   login.

## Decision

**Every 30 seconds, each login Discobox delivers into a file or a database is
put back wherever the box holds something else.** This covers the first three
ways above, whether the difference is a login made in the box, an emptied field,
a deleted entry, or an old sentinel. An environment variable can't be
overwritten by a login, so there is nothing to put back for the fourth way (see
Deferred).

A login is delivered when the box has a sentinel for it now. The box's current
sentinels and sign-ins decide this, not a file in the home. A document that an
earlier sentinel is still written in, such as
`.config/discobox/opencode-credentials.json` after an unbind, delivers
nothing. Discobox leaves alone a login made in the box for a provider it
delivers nothing for. It still removes what it wrote itself for a provider it no longer delivers, for
example after a sign-out or an unbind.

### 1. Credential files

The restore loop writes back each delivered entry that differs. An entry is one
login, such as one provider's object in pi's `auth.json`. It differs when any
value Discobox writes there holds something else or is gone, account IDs, claims,
and scopes included. The one exception is a value the CLI derives and stores
itself, such as the Copilot token and expiry pi keeps in its sign-in entry.

One login can take more than the entry. The loop writes these back together:

- **The other fields the delivered document sets**, among those the file's
  schema types. In Codex's `auth.json` they are `OPENAI_API_KEY` and
  `last_refresh`. Without this, a box's own `last_refresh` would make Codex try,
  after 28 days, a refresh that a box can't complete.
- **It removes what the CLI would use instead**, as the sign-in writers do. The
  harness bundle declares these fields. For Codex they are `auth_mode`, and
  `tokens` when the delivered login is an API key. For Claude Code they are
  `primaryApiKey` when the delivered login is OAuth, and `claudeAiOauth` when it
  is an API key. They are removed from whichever credential file holds them,
  even one the config delivers nothing into. Claude Code keeps an API key in
  `.claude.json` and an OAuth login in `.claude/.credentials.json`, so this is
  what removes a `/login` of the other kind. A field that the delivered logins
  themselves fill is never removed. Finding one of these fields is a difference
  on its own.

The loop also removes an entry that is no longer delivered, while that entry
holds a sentinel the box was delivered earlier and no longer has. It removes the
other fields Discobox wrote with that login too, and deletes a file that is left
with nothing else. An `auth.json` with no login in it could otherwise stop Codex
from starting or make it look signed in. An entry holding anything else is the
box's own. The loop keeps the rest of the file.

These current rules stay:

- A create-only file is never restored.
- A file that is no longer JSON is left alone.
- A variable that a sign-in holds or displaces is left to the sign-in (§2).

Copilot's `config.json` is never restored, because its schema types no field.

A restore or an install never widens an existing file's permissions. The file
may still hold a real token for a provider Discobox delivers nothing for.

The install at terminal create and revive no longer skips a file that holds a
login made in the box. It applies the same rules as the loop to each delivered
login, and keeps the box's other entries. A file whose schema types no secret field,
such as Copilot's, still belongs to the box once it exists, because nothing in
it says which value Discobox wrote.

### 2. Sign-ins and databases

The agent doesn't learn any CLI's file or database format. Each harness bundle
that needs the CLI's knowledge declares a command that puts its sign-ins and
database logins back. The agent runs it as the box's user on the same 30-second
pass. The launcher runs the same command before it starts the CLI, in place of
today's sign-in step, guard, and import.

The periodic command reads first, and writes only when something differs.
Every field Discobox writes counts, the account ID and claims included. A box
keeps its sentinel when its config signs in to another account, so comparing
only the token would send the new token with the old account ID. A field the
CLI would use instead counts too. The one exception is a value the CLI derives
and stores itself. pi keeps the Copilot token it exchanged, and its expiry, in
its sign-in entry, and resetting them every pass would force a new exchange
each time.

- **Sign-in files** (Claude Code, Codex, pi). The sign-in writer writes the
  sentinel back and removes what the CLI would prefer over it. After a sign-out
  it removes what it wrote.
- **opencode.** It compares `opencode auth export` with what is delivered.
  Discobox's account for a provider is `cred_discobox_<provider>`. When that
  account is missing or holds another value, the command logs it out and
  imports it again. When it isn't the active account, the command switches to
  it. It logs out every other account of a delivered provider, after
  Discobox's account is active. It logs out a `cred_discobox_` account whose
  provider is no longer delivered.
- **omp.** It compares `omp auth export` with what is delivered. When a
  delivered provider's accounts differ, it replaces all of them through omp's
  own store library, as the sign-in writer does today. It never uses `omp auth
  import` to overwrite. That command adds an OAuth login as a second account,
  and a running session stays on the first. For a provider that is no longer
  delivered, it removes the accounts that hold a sentinel Discobox delivered.

A database the CLI hasn't created yet holds no login, so the periodic pass
leaves it for the launch to import into. Neither command writes a database with
SQL.

What `auth export` returns can include real tokens. The command passes it only
through memory and pipes. It never puts it on a command line, in an
environment, in a file, or in output that gets logged. Other users in the box
can read command lines, and resource reports carry them out of the box.

At launch, opencode keeps its current shortcut: it runs no command when what is
delivered hasn't changed since the last successful sync. Each command can take
10 to 40 seconds in a busy box, and the periodic pass catches a login made in
the box. A CLI started just after a `/login` may use that login until the next
pass.

### 3. The credential lock

`harness-capture.lock` keeps the agent's and the launchers' writes apart. A CLI
command can take seconds, so:

- The command reads without the lock. It takes the lock only when something
  differs, reads again under it, and writes.
- The install at terminal create and revive waits for the lock, up to a limit.
  Today it fails at once when another writer holds the lock.
- The agent starts no new pass while the last one still runs, and it stops a
  command that runs too long.

## What a running session sees

Measured on 2026-12-23 against a stand-in API, with Claude Code 2.1.356 in `-p`
mode, `opencode serve` 2.6.7, and `omp --mode rpc` 19.8.11. opencode was tested
with API keys only. The opencode and omp results are
[on the issue](https://github.com/discobox-ai/discobox/issues/2822#issuecomment-7977547896).

- Claude Code, with its credentials file replaced between turns, sent the new
  token on its next request.
- Reading with `auth export` during a turn caused no lock errors, failed
  requests, or dropped sessions.
- opencode and omp sent the new credential on the next request, with no
  restart.
- In opencode, rewriting Discobox's own account takes a logout and then an
  import. A request between the two has no credential and gets a 401, which
  ends that turn. The session works on the next message.
- One export took about 0.6 CPU-seconds and 150 MB for opencode, and 0.9
  CPU-seconds and 210 MB for omp.

**Running Codex and pi sessions were not tested.** Either one may keep a login
it has already read until it is restarted.

## Alternatives rejected

- **Keep a login made in the box, as 506 §5 does.** Real tokens stay on disk,
  and the box stops following its config.
- **Restore only credential files, and leave sign-ins to the next launch.** A
  `/login` over a sign-in would keep real tokens on disk for the life of the
  CLI session.
- **Put database logins back at launch only.** It has the same gap in opencode
  and omp.
- **Write the two databases with SQL.** Each CLI owns its schema, and omp
  encrypts through its own library. A CLI update could break the write or
  corrupt the store.
- **Have the agent write each CLI's formats in Go.** The formats belong to the
  bundle that installs the CLI, and they change with it.
- **Stop the running CLI and relaunch it after a restore.** Claude Code,
  opencode, and omp re-read their credentials without it, and a relaunch
  interrupts the person's work.

## Deferred

The following logins made in a box are not put back. Revisit when someone
reports a box that stopped following its config, or left a real token on disk,
in one of these ways.

- **A login delivered as an environment variable**, sign-ins included. A
  `/login` in Copilot writes a real token into `.copilot/config.json`, and that
  token stays.
- **A bound secret that no credential document carries**, such as a Claude
  token bound with `secret bind`. Claude Code's `init` still keeps a newer
  login.

Restarting a running CLI after a restore is also deferred. Revisit if Codex or
pi turns out to keep using a box's login after its file is restored.

## Open to implementation

- How a bundle declares the command, and how the declaration reaches the agent.
  A pool refuses fields it doesn't know, so a new field on the pool's create
  request follows 506 §6.
- How a bundle declares the fields a restore removes.
- The limits on the lock wait and on a command's run time.
- Whether the opencode and omp `guard` code is deleted or reused.

## Consequences

- A person who runs `/login` over a delivered login loses it within one pass.
  A running Claude Code, opencode, or omp session carries on with the config's
  account. To use another account, they set it in the harness config or bind a
  secret.
- A second account connected by hand in opencode or omp, for a provider
  Discobox delivers, is removed.
- A login for a provider Discobox delivers nothing for stays, real tokens
  included.
- **Neither database erases a removed token from its file.** After the
  overwrite, opencode and omp no longer list or use the box's login, but its
  bytes were still in the database file in both. omp keeps the replaced row,
  marked disabled. Removing the bytes needs SQL.
- One pass is 30 seconds plus the time the commands take. A comment in
  `harness/opencode/credentials.sh` records `opencode auth` commands taking 10
  to 40 seconds in busy boxes.
- Every opencode and omp box spends 2 to 3% of one CPU on the exports, measured
  on an idle 2-CPU box.
- A CLI update that changes `auth export`, `auth import`, or omp's store
  library stops the restore for that harness until the bundle follows.
- A running box gets the new behavior when its agent and harness bundle are
  upgraded. Upgrading the server alone doesn't reset the two boxes that hold
  hand-made logins.
