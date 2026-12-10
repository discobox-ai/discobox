# 26-12-10-628 — Removing an SSH key ends the connections it admitted

- **Status**: Accepted with #2365 (supersedes
  [26-12-10-585](26-12-10-585-revoking-a-peer-ends-the-requests-it-holds-open.md)
  §5, "SSH key revocation stays as 0095 §6 left it", and with it what
  [0095](0095-an-enrolled-iroh-id-is-a-managed-resource.md) §6 left for the
  SSH key layer)
- **Date**: 2026-12-10
- **Issue**: [#2344](https://github.com/discobox-ai/discobox/issues/2344)

## Context

ADR 26-12-10-585 made revoking an enrolled iroh peer end the requests it
holds open, and deferred the same for the SSH key layer (§5): removing a key
from `<data dir>/authorized_keys`, or deleting a project's SSH key, refuses
that key's next handshake and leaves a session it already opened running.
`internal/sshd` checks the key once, in `PublicKeyCallback`, and the grant it
records there fixes the connection's principal for the connection's life
(`principalFromPermissions`). Nothing keeps a list of open connections, so
nothing can end one.

0095 §6 asked that both layers get the same semantics once either could end
what it admitted. The iroh layer can now; this gives the SSH key layer the
same.

## Decision

### 1. The unit that ends is the SSH connection, by the grant that admitted it

`sshd.Server` registers every connection, once its handshake succeeds, with
`sshd.Grants`, keyed by the grant `PublicKeyCallback` recorded: a file grant
by the key's fingerprint, a project grant by its project ID and key ID. A
connection whose grant is gone is ended by closing it, which ends every
channel on it: shells, execs, forwarded streams.

The connection is the unit here, not a request as in 26-12-10-585 §1,
because the grant is the connection's: it is decided once, at the handshake,
and every channel on the connection runs on it.

### 2. A connection ends when the grant that admitted it is gone

A re-check asks whether that grant still holds: the fingerprint still in
`authorized_keys` for a file grant, the key ID still among the project's keys
for a project grant. It does not ask whether some other grant would admit the
key. A connection admitted by `authorized_keys` whose line is removed ends,
even when the same key is also one of the project's keys.

### 3. Re-checked at once on an API delete, and every 15 seconds

Deleting a project's SSH key through the API asks `Grants` for a re-check at
once (the SSH keys service's `SSHKeyRevoked` hook, as the peers service asks
`irohd.Admission`). The interval, the same 15 seconds peers get, catches what
never passes through that path: a line removed from `authorized_keys`, a
project deleted with its keys, and a connection that registered just after
the re-check its revocation asked for. The re-check runs only while some
connection is open. It reads the keys through the current-read store, so a
replica that lags a delete does not keep the connection to the next interval.

### 4. A re-check that cannot answer ends nothing

As 26-12-10-585 §3: an unreadable `authorized_keys`, or a store that does not
answer within the re-check's timeout, ends nothing. The key's next handshake
is refused all the same (the handshake fails closed), so this does not widen
what a removed key can start.

### 5. Deferred: deleting the sandbox a connection targets

A connection whose sandbox is deleted keeps its grant; its channels fail as
they reach the deleted sandbox, and the connection stays open until the client
leaves. Revisit if an open connection to a deleted sandbox is ever found to
hold anything the deletion should have released.

## Alternatives rejected

- **Keep a connection whose admitting grant is gone while another grant still
  admits its key.** It would need the connection to change principal mid-life
  (a file grant has every scope, a project grant only exec and forwarding,
  and they authenticate as different users), and the principal is fixed at the
  handshake for every channel on the connection. Ending it costs a reconnect,
  which the remaining grant admits.
- **Re-scope the live connection's principal on re-check.** The same problem:
  channels already running hold the principal they started with.
- **Polling only, no immediate re-check on an API delete.** Bounded, but the
  owner who deletes a key would watch its session stay up for the interval
  every time (26-12-10-585 rejected this for peers too).
- **Event only, no polling.** `authorized_keys` is a file an operator edits;
  removing a line from it raises no event.
- **Ending everything on a re-check that cannot answer.** A database blip
  would end every SSH session on the server, for keys it says nothing about.

## Consequences

- Removing an SSH key ends the connections it admitted: at once when deleted
  through the API, within 15 seconds when removed from `authorized_keys` or
  when its project is deleted.
- The SSH and iroh layers now have the same semantics, as 0095 §6 asked.
- Every new path that deletes one SSH key by itself must ask `Grants` for a
  re-check as it does, or its connections are bounded only by the interval.
  Deleting a project, which takes its keys with it, is left to the interval
  (§3).
- As 26-12-10-585 assumes, one active process per database: a server ends only
  the connections its own process holds.
