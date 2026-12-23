# 26-12-23-322 — A pool machine authenticates in-machine only where its driver, checked with the provider's key, says it can

- **Status**: Accepted (supersedes in part
  [26-11-11-080](26-11-11-080-each-disco-vm-driver-is-a-provider-type-of-its-own-name-configured-by-its-own-fields.md)
  §9: that every boxd pool authenticates in-machine, that in-machine auth
  follows from the driver's definition, that a boxd pool machine is never
  shared, and, for an `org` key, its rejection of a sentinel for boxd's key)
- **Date**: 2026-12-23

  Accepted by merging #2825, 2026-12-23

## Context

A pool's machine runs an engine that makes the sandboxes' machines, so it
needs a credential. ADR 26-11-11-080 §9 gives it the first of these the driver
offers:

1. The machine's own credential ("in-machine").
2. A key the driver issues for the pool.
3. A stand-in (a "sentinel"). The pool's proxy replaces it with the provider's
   key, only where the driver declares it sends the key.

The server picks in-machine when the driver's `Definition` has an in-machine
setting (`newPoolKeys`, `server/providers/discovm/poolkey.go`). A definition
is the same for every key.

disco-vm now takes a boxd `org` key (its ADR 26-12-22-440). Every machine an
`org` key makes is shared with the boxd org. A shared machine's own token
cannot run the driver. disco-vm reports this as `Capabilities.InMachine`
false, and `Capabilities.Keys` as `KeysNone`. Both depend on the key.
`Capabilities` makes no calls, so it reports a `member` key's values until
`Check`, or another call that reads the kind, has run.

A run against boxd on 2026-12-22 showed that an `org` key may create, fence,
network, snapshot, start, stop, and remove shared machines (disco-vm
`docs/drivers/boxd.md`, "With an org key").

Archil pools already use the sentinel.

[ADR 26-12-07-232](26-12-07-232-discobox-drives-disco-vm-through-an-interface-of-its-own-and-sees-nothing-of-how-a-pool-is-isolated-or-authenticated.md)
would move the choice of credential into disco-vm and remove the code this ADR
changes. It is not built, and it waits for disco-vm work of its own. This ADR
changes the code as it is now, so that `org` keys do not wait. Building 232
replaces this ADR too.

## Decision

The server and the pool agent gain no code that names boxd. They change how
they read what disco-vm already declares.

### 1. In-machine follows the capability, not the definition

The server picks in-machine only when the driver's
`Capabilities().InMachine` is true. The definition still names the setting to
turn on, and the endpoints the pool agent blocks. The order of the three ways
does not change. With a boxd `org` key the driver offers neither in-machine
nor an issued key, so the pool gets the sentinel.

### 2. The capability is read only after `Check` passes

For a driver whose definition has an in-machine setting, the server trusts
`Capabilities` only after `Check` has passed on that driver with the current
key.

The server runs that `Check` itself, when it needs the answer and the driver
has not passed one. It does not wait for the machine-limit check, which runs
every ten minutes on a timer kept in the pool's row. Every server shares that
timer, and a failed check sets it too. A server keeps one driver per provider
until the provider's row changes, so each server needs one passing `Check` per
key.

- **What is placed on a pool's machine.** Until `Check` passes, the server
  keeps what the pool's record says was placed, in-machine or sentinel. With no
  record, it does not place the pool agent at all, and tries again at the next
  reconcile. So a server restart or a boxd outage does not move a running `org`
  pool to in-machine.
- **The provider's key.** A pool's proxy asks the server for it
  (`resolve-driver-key`). Until `Check` passes, the server answers with an
  error the proxy retries, not the permanent refusal. After it passes, the
  server hands out the key only while the driver reports `InMachine` false. A
  `member` key, which reaches every machine of its owner's in the org,
  therefore never reaches a shared pool machine.

### 3. A place a key is sent is chosen by the key's prefix

disco-vm marks each place a driver sends its key with the `Prefix` of the keys
that go there. boxd sends an API key (`bxd_`) to the token exchange alone. It
sends a token on every API call, to hosts it lists at run time.

`proxyagent.DriverKeySends` today considers every place, and rejects boxd
because of the run-time hosts. It instead takes the places that match the key's
prefix, by disco-vm's rule for `SecretSend.Prefix`. The server matches the
provider's key, and the pool agent matches the sentinel, which is shaped like
the key.

A provider whose boxd key is a token, not an API key, has no usable place. An
`org` pool on it is blocked, with that reason.

### 4. What the pool machine holds

With an `org` key the pool machine is shared with the org, like every machine
the key makes. It holds the sentinel, as an archil pool does. The pool's proxy
replaces it with the `org` key in the body of the token exchange, and does not
record the token that comes back. The pool agent then calls boxd with that
token. The key is never on the machine's disk.

The pool agent still blocks the proxy and the builder from the machine's own
token endpoint, which a shared machine has too.

### 5. A pool keeps the way it was set up

disco-vm says a pool keeps the kind of key it was made with (its ADR §8). An
`org` key cannot see a `member` pool's private machines, so they would look
gone. The server compares the pool's record with the checked driver, and blocks
a pool on a mismatch:

| The pool's record | The driver, after `Check` passes | The server |
| --- | --- | --- |
| sentinel | `InMachine` true (a `member` key) | blocks the pool |
| in-machine | `InMachine` false, and the recorded machine is not found | blocks the pool |
| in-machine | `InMachine` false, and the recorded machine is found | places the sentinel |

On a blocked pool the server creates, moves, and removes nothing, and refuses
the key to its proxy. The pool shows an error that says to restore a key of the
kind the pool was made with. Deleting the pool fails and is tried again. A new
pool on the same provider takes the new kind.

The third row is a pool that an older server moved to in-machine auth. Its
machine is shared, so the `org` key finds it.

A missing answer never counts as a missing machine:

- A pool with a sentinel record is removed, or has its machine made again, only
  after `Check` passes.
- A pool with an in-machine record is handled as today while its machine is
  found. When it is not found, the server removes the pool or makes a machine
  again only after `Check` passes.

## Alternatives rejected

- **Logic in the server that reads the boxd key's kind.** disco-vm already
  reports what the kind changes. The server would have to be changed again for
  the next driver.
- **A list in discobox of where boxd sends its key.** disco-vm declares it.
- **The server exchanging the key and placing a one-hour token on the
  machine.** The key would never reach the machine, even in memory. It needs a
  disco-vm operation that returns a token, and a second way to deliver and
  renew a credential beside the one archil uses.
- **The provider's key on the pool machine.** It does not expire, and builds
  run on that machine (ADR 26-11-11-080).
- **A second, `member` key for the pool machine.** It reintroduces the person
  whose key the `org` key replaces, and that key makes private machines.
- **Only documenting that a provider must not change kind.** Machines that hold
  sandbox credentials could be left running and billed, and deleting the pool
  could report success without removing them. The owner chose the block on
  2026-12-23.
- **Refusing the provider update that changes the kind.** The write would have
  to call boxd, so an outage would stop a key rotation. A provider named in
  `server.yaml` changes at a restart, with no write to refuse.
- **Reading `Capabilities` without `Check`.** It answers as a `member` key,
  so a restarted server would move an `org` pool to in-machine.

## Consequences

- **Every member of the boxd org can open a shell on every sandbox and on the
  pool machine.** On the pool machine a member can read the `org` key from the
  proxy's memory, and the real values of the sandboxes' secrets. The owner
  accepted that the org is trusted (discobox-ai/vm#405).
- **Root on the pool machine** can use or read the `org` key, which reaches
  every shared machine in the org, other pools' included. Recovering takes more
  than revoking the key. A token already exchanged lives up to an hour, and
  disco-vm has not shown that revoking the key ends it. Committed VMs
  (snapshots) are visible to the org and keep what was on the disk. So the
  owner also deletes the pools concerned, their snapshots, and any machine
  discobox did not make.
- **An older server moves an `org` pool back to in-machine auth**, after a
  rollback or during a rolling upgrade. It chooses from the driver's definition
  alone, and removes the sentinel. The pool makes no boxes until a server with
  this change places it again.
- **A provider with pools can rotate to a key of the same kind, not the other.**
  Moving to the other kind means new pools. The old ones are deleted with a key
  of their own kind first.
- **A boxd provider with a `member` key behaves as today,** except when a
  pool's machine is not found and `Check` fails, for example on a host-bound
  secret. Removing that pool then waits until `Check` passes.
- **`docs/public/boxd.md`** must say who can reach an `org` pool, that the org
  must hold no host-bound secret of scope `all` or `shared` (the check cannot
  see them), how rotation differs, and how to recover from a taken-over pool
  machine, snapshots included. Its statement that the server's key manages API
  keys is wrong for every API key, and is removed. Its statements that a pool
  machine holds
  no key and no sentinel become true of `member` keys only.
- **discobox moves its disco-vm pin** to `ecc9d48` or later, in `server` and
  `pool-agent`.
- **Not yet shown:** a discobox pool on an `org` key against boxd, including
  the server and the sandboxes reaching the shared pool machine. The
  implementation has to run one.
- **Open:** the pool agent sends a connection through the proxy by host name
  alone. boxd's defaults use different hosts for the token exchange and the
  API. A cluster that serves both on one host needs the port matched too.
