# 27-01-02-471 — A box's user is its provider's or `discobox`, and no client chooses it

- **Status**: Proposed
- **Date**: 2027-01-02
- **Issue**: [#3146](https://github.com/discobox-ai/discobox/issues/3146)
- **Decided**: in outline by the owner, 2027-01-02, as quoted in #3146: the
  client stops naming the user, a box on boxd runs as boxd's user, and any other
  box runs as `discobox` with uid 1000 unless its provider says otherwise.
- **Supersedes**:
  - [26-10-16-423](26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md)
    §14, which creates the client's account and deletes any account in its way.
    §4 below says which deletions remain.
  - [0141](0141-a-sandbox-account-is-created-with-an-id-the-guest-gives-accounts.md)
    §1 and §2, which check the user a create names and have the client pick a
    usable uid.
  - [26-11-12-060](26-11-12-060-a-macos-sandbox-account-takes-uids-from-501.md)
    §2, which sends a macOS client's own account to a macOS box. This ADR also
    settles that ADR's Deferred question. Its uid range still applies to the
    account a macOS base image provides.
  - [26-12-08-382](26-12-08-382-a-container-box-is-imported-onto-a-machine-pool-and-a-same-server-move-is-a-new-box.md)
    §5, which keeps an imported box's user and never changes the owner of its
    files.
- **Supersedes in part**:
  - [0025](0025-the-sandbox-user-is-one-contract-resolved-inside-the-sandbox.md)
    §1 and §2, for box creation only: a create can no longer name a user, or
    replace the image's groups with its own. Both rules still hold for a single
    exec.
  - [0145](0145-a-sandbox-declares-its-platform-and-a-non-linux-one-is-a-vm-template.md)
    §5, for box creation only: its rule that naming a user on a macOS or Windows
    box is refused and never ignored. An exec that does so is still refused.
  - [26-11-19-859](26-11-19-859-sandbox-create-supplies-an-account-and-a-handle.md),
    its rule that a user with explicit fields is honored, and its 503 while the
    pool's operating system is unknown. Its default account stays.
- **When accepted**: the `Status` line of each ADR above is updated to name the
  parts this one supersedes.

## Context

Checked against `main` at `0e17f37db`, and disco-vm at `7fa7508`.

**The client chooses the account today.** `discobox run` sends the name, uid,
gid, and home directory of the person running it
(`cli/internal/sandboxcreate/user.go`). The server records them on the box, and
boot creates a matching account (`ensureUser` in `sandbox-agent/boot/user.go`).
If another account has that uid or name, boot kills its processes, deletes it,
and removes its home directory.

**That deletion breaks boxd.** boxd runs every command as its own account,
`boxd`, and disco-vm uses `sudo` from there (`pkg/machine/boxd/guest.go`). On a
boxd machine inspected on 2027-01-02, `boxd` had uid 1000, gid 1000, and the home
directory `/home/boxd`. boxd's agent process, `boxd-agentd`, also ran as `boxd`.
Every macOS and Windows client asks for uid 1000, and so do many Linux clients.
For those boxes, boot kills the command that is running it, and the start fails
with exit status 137
([#2913](https://github.com/discobox-ai/discobox/issues/2913)). The inspected
box worked because its client's uid was 1002.

**Client uids have caused other problems:**

- [#35](https://github.com/discobox-ai/discobox/issues/35): a macOS client's uid
  501 and gid 20 became a system account in the `dialout` group of a Linux box.
- [#121](https://github.com/discobox-ai/discobox/issues/121): macOS boxes needed
  a uid range of their own.
- [#256](https://github.com/discobox-ai/discobox/issues/256): renaming the
  account in the way failed when that account was logged in, which is why boot
  deletes it.
- [#1486](https://github.com/discobox-ai/discobox/issues/1486): a create that
  named no user ran as root, and Claude Code refused to start.
- [#126](https://github.com/discobox-ai/discobox/issues/126): the macOS base
  image has one account, and nothing says what happens when the client asks for
  a different one.

**An import lets the client choose too.** `ImportSandbox`
(`server/internal/resources/sandboxes/transfer.go`) copies the user from the
uploaded archive without checking it, and that user can be root.

**Most boxes already have the right account.** The base image that Docker and
archil boxes start from has a `discobox` account with uid 1000
(`server/providers/dockerworker/sandbox-image/Dockerfile`). Today boot deletes
it to make room for the client's.

## Decision

### 1. The provider decides the user, and the default is `discobox`

| Box | User | Uid and gid | Home directory |
| --- | --- | --- | --- |
| Linux, provider requires a user (boxd) | `boxd` | 1000, 1000 | `/home/boxd` |
| Linux, any other provider (Docker, libkrun, vz, wslc, archil) | `discobox` | 1000, 1000 | `/home/discobox` |
| macOS, or Windows (hcs) | the one account in the base image | the base image's | the base image's |

- No new box runs as root, and an imported box counts as new (§6). The user keeps
  passwordless `sudo`.
- A provider that requires a user declares its name, uid, gid, and home
  directory in its `ProviderDefinition`
  (`server/internal/sandbox/capabilities.go`). Code outside the provider never
  checks for boxd by name.
- macOS and Windows pools don't exist yet. Their row says what #126 and later
  work must build: the box uses the base image's account, and boot doesn't
  create, rename, or delete one.

### 2. The server records the user when it creates the box

The server knows everything it needs at create. The provider declares its user,
and a pool names its operating system (`SandboxOS`) when the pool is made. A pool
made before that field existed has it empty, which means Linux
(`server/internal/model/model.go`).

- **On a Linux pool**, the server records the name, uid, gid, and home directory
  from §1 in the same transaction as the box. The first request to the pool agent
  therefore carries the numeric uid, which the agent needs to set the owner of
  source files before the box exists.
- **On a macOS or Windows pool**, the server records no user, and the box uses its
  base image's account.
- **The 503 is removed.** A create no longer waits for the pool's agent to report
  an operating system in order to pick a user.

The recorded user doesn't change when the box is stopped, started, rebuilt,
repaired, or upgraded.

### 3. Nothing a client sends chooses the user

| Where a user can be named today | After this ADR |
| --- | --- |
| API: `config.user` on sandbox create, with uid 0 | Refused with a 400 that says a new box can't run as root. |
| API: any other `config.user` on sandbox create | Accepted, ignored, and marked deprecated. |
| API and CLI: the user in an imported archive, `discobox transfer` included | Not used for the new box. §6 says what happens to its files. |
| API: `user` in a sandbox response | Unchanged. It shows the user the box has. |
| CLI: `discobox run` and the console, which send the local account | They send no user. |
| CLI: `--user-name`, `--user-uid`, `--user-group`, and `--home-directory` on `discobox admin box create` | Removed. Using one is an error that says discobox chooses the user and to drop the flag. |
| CLI: `client.yaml` and `discobox run --json` | Unchanged. Neither has a field for the user. |
| Harness configuration: `additionalGroups`, from the harness's bundle | Unchanged. It adds the box's user to groups and can't name a user. |
| Harness configuration: `account` in a macOS or Windows manifest | Unchanged. It states which account the base image has. |
| API and CLI: `user` on exec create, and `--user`, `--uid`, and `--gid` on `discobox exec` | Unchanged. They apply to one command, as in `discobox exec --user root`, and never create or delete an account. |

**Why most requests are ignored and not refused.** Released CLIs send
`config.user` on `discobox run` whenever the person running it isn't root. They
can also talk to a server they didn't start, which may be newer than they are.
Refusing the field would stop those CLIs from creating boxes, over a value their
user never typed. The server can't tell that value from a deliberate one.

**Why uid 0 is refused.** No released CLI sends uid 0 unless someone typed
`--user-uid 0`, so a request for it is always deliberate. Giving that caller a
non-root box without saying so would hide the change from them.

ADR [0118](0118-whoever-serves-an-api-is-strict-and-whoever-reads-it-is-tolerant.md)
§3, which is only proposed, would also accept and ignore a field that older
clients still send. This ADR doesn't depend on it.

### 4. Boot never touches an account the provider requires

- **The provider requires a user.** Boot checks that the account exists with the
  declared uid, gid, and home directory. It adds the account's groups and `sudo`
  rule, and nothing else. If the account is missing or different, the start
  fails with an error that names the difference. Boot never creates, changes, or
  deletes this account, and never ends its processes. A custom boxd `base` image
  must therefore keep the `boxd` account as boxd's own image has it, and
  `docs/public/boxd.md` has to say so.
- **The provider requires none.** Boot uses `discobox` if it already matches,
  and creates it otherwise. If a custom base image has a different account with
  uid 1000 or the name `discobox`, boot still deletes that account first, with
  the protections §14 had: root is never deleted, and neither is a home directory
  with something mounted in it.

**This fixes #2913.** A new box on boxd is recorded as `boxd`, which is the
account the machine already has. Boot has nothing to delete, so the command
running the setup survives, and later `sudo` commands still find their account.

### 5. Existing boxes keep their user

- **An existing box keeps its recorded user**, including root or a uid such as
  501. One with no recorded user keeps running as its image's user. Its files
  belong to that uid, and its tools have that home directory in their paths. On
  Docker, each new container starts with the image's `discobox` account, so boot
  still replaces it with the recorded one.
- **On boxd, boot no longer deletes `boxd` for an existing box either.** If the
  recorded user already exists on the machine, the box starts as it does today.
  If creating that user would mean deleting `boxd`, the start fails with an error
  that says to create the box again.
- **A box that #2913 broke must be deleted and created again.** Its failed start
  already deleted the `boxd` account from its machine, and a repair keeps that
  machine's disk, so discobox can't run commands in it. The harness never started
  in such a box, so no work was done there. If the box was imported, import it
  again from the archive or from the box it was moved from.
- **A script that passes one of the removed flags fails** until the flag is
  dropped. In this repository that is `scripts/nested-claude-auth.sh`.

### 6. An imported box takes its new pool's user

An import makes a new box, so it gets the user from §1, whatever user its archive
records. Before the box first starts, its files are moved to that user:

- **The home directory** is placed at the new user's home directory.
- **Ownership changes only for what belonged to the archived user**: entries with
  that user's uid or gid in the home directory, the working directory, the
  sources, and the volumes declared as the user's. Nothing else changes owner.
  Discobox's own files in `/var/lib/discobox` stay root's.
- **The old home path becomes a link to the new one**, so that absolute paths
  still work, if nothing else is at that path. `/root` never becomes a link.
- **An archive that records root, or no user, is treated as root's**, with the
  home directory `/root`. The same rules apply, so its work moves to the new user
  and the box no longer runs as root. Absolute paths to `/root` stop working.
- **The archive isn't trusted.** Its home directory must be `/root` or directly
  inside `/home`, `/Users`, or `/var/home`. An import with any other is refused.
  Otherwise an archive could name a system directory as its home and have root's
  files there given to the user. Changing owners never follows a link in the
  archive.

## Alternatives rejected

- **Keep the client's user, and spare only the processes running the setup.**
  This is the smaller fix first considered for #2913. The `boxd` account would
  still be deleted, and boxd runs every later command as that account. The #2913
  report shows the next `sudo` failing because the account was gone.
- **Move the box's user to another uid when the provider has 1000.** Both
  accounts could then exist, as they do for a client with uid 1002. But the
  provider's tools, such as `boxd connect`, would log in as a user that doesn't
  own the box's files. Discobox would also have to pick and record a uid for
  each box.
- **Rename the provider's account to `discobox`.** boxd runs commands as `boxd`
  by name, so its commands would fail. Renaming a logged-in account also fails
  (#256).
- **Refuse every `config.user`.** It is clearer for a direct API caller, but it
  breaks `discobox run` for released CLIs, as §3 says.
- **Ignore uid 0 as well.** The caller asked for root on purpose and would learn
  only later, from a failing command, that the box isn't root.
- **Record the user when the box is placed on its pool.** The server builds the
  first request to the pool agent before that, so the request would carry no
  user. Waiting also gains nothing, because the pool already names its operating
  system.
- **Give each box that #2913 broke a new machine.** The pool would need a way to
  replace a machine during a repair, which today always keeps the disk, and would
  have to place an imported box's files again. Creating the box again gives the
  same result.
- **Keep the archived user on import.** An archive is client input, so a client
  could still create a box with any user, root included. On boxd, an archive with
  uid 1000 would also bring #2913 back.
- **Refuse an archive that records root.** Boxes exported before discobox had a
  default account record no user and ran as root. They could then never be
  moved.
- **Honor `config.user` only for uid 0.** A box could then still be created as
  root, which harnesses refuse. `sudo` and `discobox exec --user root` already
  give root to whoever needs it.
- **Remove `--user` from `discobox exec` too.** It selects among accounts the box
  already has, so it causes none of the problems above.
- **Move existing boxes to the new user.** Every file in the box would need a new
  owner, and absolute paths to the old home directory would break.

## Consequences

- People no longer see their own username or home directory path in a new box.
  Scripts that assume `/home/<me>` need `$HOME`. Git authorship is separate and
  still comes from the client.
- A box can no longer be given its own groups at create. It has the groups its
  harness's bundle declares. `discobox exec --gid` still sets them for one
  command.
- An import takes longer when its user's uid changes, because the files get a new
  owner. An archive that already uses uid 1000 only has its home directory moved.
- A local source still appears at its own path when a box can hold that path. A
  checkout in `/home/alice/src` stays there, outside the box's home directory.
- The pool cache is divided by uid and includes the home directory in its paths.
  Most people's first new box on an existing Docker pool starts with a cold
  cache. After that, all new boxes on the pool share one cache.
- On boxd, the box's home directory starts with what boxd put in `/home/boxd`,
  such as its nvm and its settings for coding agents. Harness provisioning has to
  work with those files present. Today a new account starts from `/etc/skel`.
- The CLI's code for translating local accounts is removed, along with the
  server's checks of a client's uid.
- `pkg/sandboxuser/DESIGN.md` and `sandbox-agent/runuser/DESIGN.md` change with
  the implementation. Their existing errors are tracked in
  [#3053](https://github.com/discobox-ai/discobox/issues/3053) and
  [#3067](https://github.com/discobox-ai/discobox/issues/3067).
- [#3142](https://github.com/discobox-ai/discobox/issues/3142), about processes
  that outlive their exec on macOS, is unaffected.

## Left to implementation

- Whether disco-vm's boxd driver reports its account, or discobox's provider for
  it holds the values.
- Where the pool moves an imported box's files, on a container and on a machine.
- Which of boxd's files in `/home/boxd`, if any, provisioning must replace.

## Deferred

- **Removing `config.user` from the create request.** Revisit when the oldest
  CLI the server supports no longer sends it.
