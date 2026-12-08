# 26-12-01-961 — The SSH host key is kept sealed in the database

- **Status**: Accepted (§4 amended before release: a key file that cannot be removed after import is logged, and the server starts)
- **Date**: 2026-12-01
  Accepted by the owner by merging #1915, 2026-12-02.
- **Issue**: [#1550](https://github.com/discobox-ai/discobox/issues/1550)
- **Supersedes**:
  [0024](0024-ssh-is-a-control-plane-ingress-onto-execs.md)'s Consequence that
  "the server holds a persistent host key in its data directory", and its claim
  that rotating the key makes every enrolled client's `known_hosts` entry
  mismatch (§6 says what a changed key costs instead); the SSH host-key cell of
  [0052](0052-iroh-is-an-optional-endpoint-scheme.md) §5's table; and the clause
  of [0117](0117-every-server-has-a-peer-id.md)'s Consequences that the data
  directory carries the key, "as the SSH host key already is". That the key is
  written once and never regenerated implicitly stands.

## Context

The server's SSH host key is an ed25519 key in a file,
`<data dir>/ssh_host_ed25519_key`, PKCS#8 PEM. `sshd.LoadOrCreateHostKey`
(`server/internal/sshd/hostkey.go`) generates it on the first start with
`privatefs.WriteExclusive` (private from creation, first writer wins) and
restricts it again on every load. Its public half is what `GET /ssh` serves and
every client pins (ADR 0057). It is never regenerated implicitly.

Its only caller, `resolveSSHIngress` (`server/internal/server/ssh.go`), runs in
`server.go` after `database.New`, the migration and `encryption.New`, and before
`NewApp`: the database and the keyring are already open when the key is read.
This is the one way it differs from the iroh endpoint key, whose endpoint
binds before the database opens and which needed §3 of ADR 26-11-24-664 to
move.

Everything else the server keeps secret is in the database, sealed by the
keyring in its scope (ADR 26-11-02-902). The pool-agent issuer key is the
nearest case: a `server_state` row (`worker_agent_request_issuer`), its private
half sealed in the `server` scope, created first-writer-wins and sealed again
at startup by `poolagent.Manager.Reseal` once a provider is configured
(`server/internal/auth/poolagent/auth.go`). With no `encryption.provider`,
sealed fields are stored unsealed; #40 is to turn sealing on by default, with
the encryption key in the OS keychain.

#40's owner decision (2026-11-21) kept the server's key files as files for the
time being and opened this issue and #1551 to decide each one. The triage here
leaned towards keeping the key a file, decided together with #1551. The owner
decided otherwise (2026-11-24, on this issue): the host key is stored in the
database, sealed, and need never be on disk. #1551 went the same way (ADR
26-11-24-664). On this issue the owner also kept the supplementary authorized
IDs on disk, and put the SSH client keys the CLI keeps on disk out of scope.

What a leaked key costs: little on its own. SSH reaches the server only through
the API transport (`GET /ssh/connect`, ADR 0057), and the pin comes from
`GET /ssh` over that same transport, so impersonating the server needs the
TLS or iroh transport broken as well. It is still a credential, and a copy of
the data directory is today a copy of it, unsealed, whatever the server's
encryption setting.

## Decision

### 1. The key is a `server_state` row, sealed in the server scope

The key is kept in `server_state` under the key `ssh_host_key`, beside the
pool-agent issuer key and the iroh endpoint key, and kept the same way:

- Its private half is sealed with `encryption.Field{Scope: ServerScope,
  Purpose: "ssh_host_key.private_key", ResourceID: "ssh_host_key"}`, so the
  sealed bytes open nowhere else. The value also holds the public half (what
  `GET /ssh` serves), unsealed. How the value is encoded is the
  implementation's.
- With no `encryption.provider`, the private half is stored unsealed, as every
  other sealed field is today. When #40 makes sealing the default, this key is
  sealed with no further change.
- A key stored unsealed, or sealed by an earlier release, is sealed again in the
  current format at startup once a provider is configured, as ADR 26-11-02-902
  §4 does for every sealed value. A provider change is a rewrap of the `server`
  scope (§5 there), which touches no row.
- A sealed key with no provider to open it fails startup, naming
  `encryption.provider`. The server never generates a key in its place.

### 2. Created once, first writer wins, never regenerated

With no row (and no file to import, §4), the server generates a key and creates
the row. If the create conflicts with a row another process wrote first, it
reads that row and uses its key, as `EnsureTrustKey` does for the issuer key
and `privatefs.WriteExclusive` does for the file today. Nothing rotates the key,
and a rotation command stays out of scope (§6).

### 3. Startup order does not change

The key is read where it is now: after the database has opened and migrated and
the keyring has connected, before the router is built, because `GET /ssh` is an
ordinary generated handler reading `services.SSHIngress`. `resolveSSHIngress`
takes the store and the keyring in place of the data directory. Whether the
load stays in `resolveSSHIngress` or moves into `NewApp` beside the issuer
key's reseal is the implementation's choice, as long as `GET /ssh` still has
the key when the router is built. No listener binds later than it does today.

### 4. An existing key file is imported once, then removed

On the first start of a server with this change:

| Row | `<data dir>/ssh_host_ed25519_key` | What the server does |
| --- | --- | --- |
| absent | absent | Generates a key (§2). |
| absent | present | Stores the file's key (§§1–2), then deletes the file. The host key clients pin does not change. |
| present | absent | Uses the row. |
| present | present, same key | Deletes the file. This is a start interrupted between the row's create and the file's deletion. |
| present | present, another key | Refuses to start, naming the file and both keys' fingerprints. |

A file that is not a parseable ed25519 key fails startup, as it does today. The
file is deleted only after its row is committed, so a crash in between leaves
the same key in both places and the next start completes the import. After
import the server never reads or writes the file again, unless it could not
delete it.

A file holding the row's key that cannot be deleted, because it is bind-mounted
read-only, does not stop the server: the row is already the key, so refusing
would only make every start fail the same way (a restart loop for a container).
The failure is logged as an error naming the file on every start, since it is
an unsealed copy of the key an operator should delete, and the file is checked
against the row on every start, as the table above says. A read-only data
directory never reaches this: the server's startup lock is written there
first.

The mismatch case refuses, like ADR 26-11-24-664 §4, rather than preferring the
row. Its cost is lower here (a wrong choice costs clients a refreshed pin, not
an address), but it means a data directory or database was mixed up with
another server's, which an operator should see before anything is deleted.

### 5. What stays on disk

`<data dir>/authorized_keys`, the operator-edited file of extra SSH public keys
(`sshd.LoadAuthorizedKeys`), stays a file, as iroh's `authorized_ids` does. It
holds no secret. The SSH client key the CLI keeps in its own state directory is
not the server's and is not covered here. Only the host key moves.

### 6. Backup, rotation and a changed key

Losing the database, not the data directory, now changes the host key. A server
on SQLite in its default place keeps both in the data directory, so a copy of
the directory still carries the key. A server on PostgreSQL carries it in the
database. With a provider configured, a backup restores the key only with the
provider's key as well, the same as every sealed secret.

A changed host key costs less than ADR 0024 says. The CLI fetches `GET /ssh`
every time it writes the managed ssh_config (`cli/internal/cli/ssh_config.go`)
and pins the key in its own managed `UserKnownHostsFile`
(`cli/internal/cli/ssh_config_write.go`), which that write replaces. A changed
key is a host-key mismatch for tools using the old config until the CLI writes
it again; it does not lock anyone out. That cost is why the key is still never
regenerated implicitly. It is not a reason to keep the key on disk, so it
decides nothing here.

## Alternatives rejected

- **Keep it a file.** This was the triage's recommendation: `privatefs` already
  makes it private on every platform, a file works headless and in containers,
  a copy of the data directory carries it, and a leaked key alone gives an
  attacker almost nothing. Rejected by the owner: no secret needs to be on disk
  outside the store that seals secrets, and a file stays unsealed whatever the
  server's encryption setting.
- **The OS keychain.** Rejected by the owner: the keychain holds only the
  encryption key (#40). Putting more there would also take on #40's questions
  for this key (naming the entry when two servers share an account, a headless
  fallback), and a copy of the data directory or database would no longer carry
  the key.
- **Wait for #40 to make sealing the default.** Until then the row is unsealed,
  as the issuer key's is. Rejected: the move costs nothing extra now, it takes
  the key off disk for every server that already sets a provider, and the rest
  are sealed by #40 with no further change (§1).
- **Generate a fresh key instead of importing the file.** Simpler, with no
  import table. Rejected: every client's pin would mismatch on upgrade, and so
  would every tool on an old ssh_config, for no gain.
- **Keep the file as a cache, or for a release after importing it so a
  downgrade finds it.** Rejected: an unsealed copy on disk is what this decision
  removes, and two copies of one key can drift.
- **A table of its own for the server's keys.** Rejected: `server_state`
  already holds the server's other keys, sealed in the `server` scope. A new
  table for one more row adds a migration and nothing else.

## Consequences

- A fresh data directory has no `ssh_host_ed25519_key` file. An upgraded one
  loses its file on the first start, and keeps its host key.
- A downgrade to a release before this one, after the import, finds no file and
  generates a new key. Clients see a host-key mismatch until the CLI next
  writes their ssh_config (§6).
- A broken database, or an unreachable encryption provider, already fails
  startup before the key is read, so no working path is lost.
- Servers that share one database present one host key.
- `discobox-secret-dump` and `secret reveal` are unchanged: the key is not a
  project's secret and neither lists it.
- `server/internal/sshd/DESIGN.md` ("Persistent host key", which also describes
  how the iroh key is kept), the comments in `hostkey.go` and `ssh.go` that call
  the key a file, and `server/DESIGN.md` where it says the same are updated
  with the implementation.
