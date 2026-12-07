# 26-12-02-918 — Uninstall has the staged server remove its pools on a shared Docker daemon

- **Status**: Accepted with #1995 (reverses the choice, made when `admin uninstall` was
  added, to leave what a Docker provider created; keeps
  [0099](0099-the-cli-downloads-the-server-it-starts.md) and
  [0113](0113-the-cli-stages-the-images-its-server-loads.md) §1 as they stand)
- **Date**: 2026-12-02
- **Issue**: [#1765](https://github.com/discobox-ai/discobox/issues/1765)
- **Relates to**: [0099](0099-the-cli-downloads-the-server-it-starts.md)
  (the CLI downloads the server it starts);
  [0113](0113-the-cli-stages-the-images-its-server-loads.md) §1 (the CLI asks
  the staged binary a question it answers without serving);
  [0063](0063-a-pool-agent-keeps-its-identity-key-and-registers-once.md) (no
  reaper enumerates identity keys);
  [26-10-01-876](26-10-01-876-the-control-plane-decides-which-sandbox-trees-a-pool-may-reap.md)
  (a reaper's retention, which an authorized deletion skips).

## Context

On a Linux machine without libkrun, the local server's Default pool runs on
the local Docker driver. `discobox admin uninstall` stops that server and
deletes its directories. The pool's container keeps running, with its network
and anonymous volumes, and it still bind-mounts `/home` and the runtime
directory the uninstall has just removed (#1765). The help says the uninstall
deletes "pool disks".

What is true at `b53913ffc`:

- **The uninstall only handles files.** `cli/internal/cli/uninstall.go`
  (`planUninstall`, `uninstall`) stops every local server that answers
  (`POST /shutdown`), waits for the data directory's `server.lock`, removes
  the `~/.ssh/config` Includes and then the directories. Nothing in it reaches
  Docker. Its `Long` help says it leaves "the containers, volumes and images a
  Docker provider created". The plan it prints before asking, which is all the
  person reads, says nothing about that. It also labels the data directory
  "pool disks and VM images", which is only true on a VM driver.
- **Stopping the server leaves a Docker pool running, by design.**
  `server/providers/docker/local.go` (`LocalDriver.Close`, `StopVM`,
  `DeleteVM`) does nothing to pools: every pool on the host daemon shares it,
  and a server restart picks its pools up where they are. The VM drivers are
  different. Their VMs die with the server, and their disks are in the data
  directory the uninstall deletes (`server/providers/DESIGN.md`, "VM
  Lifetime").
- **A Docker pool leaves this on the host daemon:**
  - its container `discobox-vm-<pool>` and its console;
  - every box's container, which the pool agent creates on the same daemon
    (`pool-agent/sandboxruntime/runtime.go`), labelled
    with the pool, project and sandbox;
  - the anonymous volumes the sandbox base image's `VOLUME`s give each of
    those containers;
  - the pool's `discobox-sbnet-<pool>` network
    (`pool-agent/proxyagent/proxyagent.go`), and an older pool's legacy
    `discobox-pool-<id>-docker` volume;
  - the pool's state trees (`layout.PoolTrees`: data, cache, proxy, identity),
    which hold every box's home, sources and config. They are root-owned, under
    the daemon's `/var/lib/discobox`, so they are outside the data directory
    and, with Docker Desktop, inside its VM;
  - the images it pulled, built or committed.
- **The server already removes most of this, for one pool.**
  `Engine.RemovePool` → `removePoolHost` (`server/providers/dockerworker/engine.go`)
  removes the state trees with a short-lived root container on the pool's own
  image, then calls `RemovePoolRuntime` for the container, console, network and
  legacy volume. It tolerates what is already gone and a daemon it cannot
  reach. It does not remove box containers, because a pool with a sandbox row
  cannot be deleted (`pools.Service.DeletePool`). The project's default pool
  cannot be deleted either.
- **Only the server knows which of these are its own.** The labels
  (`discobox.pool_id`, `discobox.project_id`, `discobox.provider_instance_id`)
  name a pool but not the server that owns it. Another person's server on the
  same daemon labels its pools the same way. The pool IDs, which are random,
  are in this server's database.
- **The staged server already answers questions without serving.**
  `discobox-server images` and `manifest` (`server/cmd/discobox-server/main.go`)
  read the configuration and start nothing. The CLI finds the binary with
  `serverResolver.choose` and can tell, with `needsDownload`, whether it would
  have to download one first (`cli/internal/cli/server_resolve.go`).

The issue asks for one of three things: (a) a server that answers deletes its
pools through the API before it stops; (b) the CLI removes containers and
networks by label; (c) the uninstall keeps leaving them, says so, and prints
the commands that remove them.

## Decision

### 1. The staged server removes its pools from a shared daemon, through `RemovePool`

The server binary gets one more subcommand, `discobox-server teardown`. Like
`images`, it reads the server's configuration (`server.yaml`, the
environment). It serves nothing, and it starts no reconciler. It takes the
data directory's singleton lock, the same one a running server holds, so it
cannot run beside a server. It opens the database and, for every pool on a
**shared daemon**:

1. it force-removes every container labelled as a box of that pool
   (`discobox.sandbox.managed`, `discobox.project_id` and the pool's
   `discobox.pool_id`, which is the set the pool agent lists as its own), with
   `RemoveVolumes`;
2. it calls the engine's `RemovePool` path (state trees, then container,
   console, network and legacy volume), unchanged.

A pool on a shared daemon is one whose engine runs with `DedicatedDaemon`
false. Today that is only the local Docker driver. Pool IDs come from the
database, so nothing another server owns is touched, whatever is on the same
daemon.

Teardown changes no rows. Uninstall deletes the database right after, and a
pool the database still described would be rebuilt by the next server that
opened it.

It is idempotent, as `RemovePool` already is. A run that fails partway is
finished by running it again. A daemon it cannot reach is handled the way
`RemovePool` already handles it: logged and reported as left, with what it
left, and not an error (§4).

### 2. The plan lists each pool before asking

`discobox-server teardown --dry-run` prints, as JSON, what the teardown would
remove. For each shared-daemon pool that is its name, ID, provider, daemon
host and number of boxes. It also lists the pools teardown leaves (§5). The dry
run reads the database read-only and does not take the singleton lock, so the
plan is complete while the server is still running. It contacts no daemon.
The plan is built from what the database says is there. A container already
missing is something `RemovePool` tolerates.

`writeUninstallPlan` gets a section for these pools, such as:

```
  Docker pool "Default" (pool_q8za1kzb80wa5s5h) on unix:///var/run/docker.sock
      its container, 3 boxes' containers, its network and volumes,
      and its state under /var/lib/discobox on that daemon
```

The exact wording is left to implementation. The plan is still the whole of
what gets deleted: nothing teardown removes is missing from it.

### 3. Order: stop, teardown, then files

After the "yes", the uninstall:

1. stops every answering local server and waits for `server.lock`, as today;
2. runs `discobox-server teardown` on the binary `serverResolver.choose`
   picks, and waits for it to finish;
3. removes the Includes and the directories, as today.

Teardown runs before anything is deleted because it needs the database and
the configuration. It also needs no running server. That covers the machine
whose server was never started this session, and one whose server will not
answer. A teardown that fails with anything other than an unreachable daemon
ends the uninstall there, with nothing deleted. The person is told what
failed. Running the uninstall again retries it, and the pool IDs are still in
the database.

### 4. When teardown cannot run, the plan says what is left and how to remove it

Teardown is skipped, and the plan lists the Docker resources under "left"
instead of under what gets deleted, when:

- no server binary is on the machine without a download (`needsDownload`). The
  uninstall never downloads;
- the binary refuses the database (one newer than the binary);
- the database is not one this uninstall deletes, because the configuration
  names a database outside the directories it removes. Removing the hosts of
  pools whose rows outlive the uninstall would lose every box's data without
  losing the pools.

In those cases the CLI does not know the pool IDs. It prints the `docker`
commands that list what Discobox made on the daemon (by the
`discobox.vm.managed` and `discobox.sandbox.managed` labels, and the
`discobox-sbnet-` networks), and names
the daemon's `/var/lib/discobox` as where the state is. It also says that
those commands match every Discobox server using that daemon. A daemon that
teardown could not reach gets the same note, naming its pools' IDs, which
teardown does know.

### 5. Out of scope: remote pools, VM pools and images

- **Remote pools are listed, not deleted** (owner, 2026-12-02). A pool on
  DigitalOcean, or on an exec-driver machine, keeps running after the
  database that holds its credentials is gone. The plan lists each one, with
  its name and provider, under "left", and warns that it keeps running and
  may keep costing money. Deleting cloud machines is not part of a local
  cleanup.
- **Local VM pools** (libkrun, vz, wslc) need nothing new. Their VMs stop with
  the server, and their disks are in the data directory, which the plan
  already lists. The data directory's label stops saying "pool disks" when
  there are no such pools.
- **Images stay**, listed under "left" with the command that removes them (by
  the `io.discobox.reclaimable.v1` label). They are a cache, not this
  server's state. Another server on the same daemon may be running from
  them, and nothing marks which server pulled or built an image.

### 6. The help says what the command does

The `Long` help stops saying that a Docker provider's containers and volumes
are left. It says that the uninstall removes the local server's Docker pools,
with their boxes, and leaves images and remote pools. It also stops saying
"pool disks" for every install.

## Alternatives rejected

- **(a) A running server deletes its pools through the API before it stops.**
  The API cannot do it. A pool with boxes cannot be deleted, so every box
  would have to be deleted first, through the pool agent, one reconcile at a
  time. The default pool cannot be deleted. The server's own default data
  (`service.ensureDefaultPool`) and its reconcilers would recreate what was
  removed while the uninstall waited. Relaxing those rules for one caller is a
  second deletion path with its own rules. It also only works while a server
  answers, so the issue's fallback (c) would be the only path whenever the
  server is down. A teardown that runs with no reconciler, against the
  database, uses the existing removal and works either way.
- **A local-only `POST /shutdown?teardown=1` on the running server.** This is
  the same work inside a process whose reconcilers have to be stopped first
  without stopping the providers. It still needs a separate path for a server
  that is not running. The subcommand covers both cases with one path.
- **(b) The CLI removes containers and networks by label.** The labels do not
  say which server owns a pool, so on a shared daemon this deletes another
  person's boxes. Adding a server-identity label fixes nothing that already
  runs. The state trees are root-owned, and with Docker Desktop they are inside
  its VM, so the CLI cannot remove them without starting a container on the
  pool image. That would duplicate `removePoolStateTrees` in the CLI.
- **(c) Keep leaving them, and only say so.** This is the smallest change.
  But a pool container keeps running with `/home` bind-mounted and a
  root-owned copy of every box's data on disk after the person has asked for
  Discobox to be removed. It also gives every person who uninstalls
  cleanup to do by hand. It stays only as the fallback in §4.
- **Teardown downloads the server when none is staged.** An uninstall that
  needs the network, and starts a download of the program it is removing,
  is worse than listing what is left (§4).

## Consequences

- An uninstall on a Docker-pool install leaves nothing from that server in
  `docker ps -a --filter label=discobox.vm.managed=true` (or
  `discobox.sandbox.managed=true`) or `docker network ls`, which is the
  issue's "done when". It does leave images.
- Every box on a Docker pool is deleted, with its data, by an uninstall. That
  was already true of a VM pool, whose disks are in the data directory. The
  plan lists the boxes' count per pool before asking.
- The server binary gains a subcommand that opens the database outside
  `Run`. It shares configuration loading and database resolution with `Run`,
  never a copy of them.
- `cli/internal/cli/uninstall.go`'s package comment and the uninstall section
  of the CLI's `DESIGN.md` describe the new step. `server/providers/DESIGN.md`
  "Pool Runtime Lifecycle" names teardown as the second caller of
  `RemovePool`.

## Open for implementation

- The subcommand's name and the shape of its JSON. `teardown` and `--dry-run`
  are this ADR's working names.
- How teardown asks a provider whether its pools are on a shared daemon. It can
  read the engine's `DedicatedDaemon` through a required method on the
  provider contract, or something already on it. This must not be an optional
  interface.
- Whether box containers are removed by the engine (a new step in the shared
  `RemovePool` path, which also protects against a box that outlived a pool
  delete) or by teardown before it calls `RemovePool`.
- How long the uninstall waits for teardown, and how it shows progress for a
  pool whose state trees are large.
