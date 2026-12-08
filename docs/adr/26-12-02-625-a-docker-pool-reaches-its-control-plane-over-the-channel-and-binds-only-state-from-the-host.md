# 26-12-02-625 — A Docker pool reaches its control plane over the channel, and binds only state from the host

- **Status**: Accepted
- **Date**: 2026-12-02
  Accepted by the owner by merging #1938, 2026-12-08
- **Issue**: [#1544](https://github.com/discobox-ai/discobox/issues/1544)
- **Amends**: [26-10-30-875](26-10-30-875-a-remote-pool-reaches-its-control-plane-over-a-channel-the-server-opens.md)
  §3's "a local Docker pool over the server's mounted socket" and §4's "Local
  providers (Docker, …) are unchanged": a Docker pool with no
  `controlPlaneUrl` uses the channel, whatever its daemon.
- **Relates to**: [26-11-06-567](26-11-06-567-the-local-socket-follows-tmpdir-and-a-dev-shell-pins-its-address.md)
  (where the local socket lives; unchanged),
  [26-11-17-503](26-11-17-503-a-stopped-pool-container-that-has-not-drifted-is-started-in-place.md)
  (a moved `configRevision` still rebuilds a pool container).

## Context

On Windows with Docker Desktop's WSL integration, every WSL restart leaves
`/run/user/<uid>/discobox` empty and owned by `root:root 0755`. The next CLI
command fails with `open /run/user/1000/discobox/server.sock.lock: permission
denied`, and only `chown` as root fixes it. The reporter has hit it four times
(#1544, #1591).

Checked against `main` at `11478a243`:

- With no `controlPlaneUrl`, the Docker provider picks the pool's transport from
  the server's listeners (`resolveControlPlaneReach`,
  `server/providers/docker/provider.go`). When the daemon is local and the
  server listens on a Unix socket, the agent dials that socket. The engine binds
  the socket's directory, `path.Dir(<socket>)`, into the pool container at the
  same path (`RelaySocketDir`, `containerMounts` in
  `server/providers/dockerworker/engine.go`). By default that directory is
  `$XDG_RUNTIME_DIR/discobox` (`pkg/endpoint/default_unix.go`), a tmpfs that a
  WSL restart wipes.
- The pool container has no restart policy, so after `wsl --shutdown` it is
  still there, stopped, with a bind whose source no longer exists. Docker
  Desktop's in-distro bind-mount helper runs as root and recreates a missing
  bind source as an empty root-owned directory. Nothing in discobox creates the
  directory as root. The triage read this from the code and from the report. It
  has not yet been observed on a Windows box.
- The CLI then fails before any server runs. `acquireLaunchLock`
  (`pkg/endpoint/autolaunch_unix.go`) finds the directory already there, and
  `OpenFile` returns a bare `EACCES` that names neither the directory nor its
  owner.
- The bind is left over from a design in which the pool agent ran on the
  host. The agent has since moved into a container that is a box of its own
  (ADR 26-10-24-953), and binding a host directory into it for transport no
  longer fits that design (the owner, on #1544).
- Remote pools need no bind and no address the pool can dial. The server opens
  the control-plane channel to the agent (ADR 26-10-30-875):
  `poolruntime.Provider` holds one per pool when it is built with the
  carrier hub, and the agent serves `unix:///run/discobox/control-plane.sock`
  inside its own box (`ControlPlaneChannelURL`). The holder dials the agent on
  the lease every server call already uses (`AcquirePoolAgentClient`). The
  local Docker driver answers that with the agent port it publishes on
  `127.0.0.1` (`server/providers/docker/local.go`, `agentPortBinding`).
  The server builds the hub on every OS (`server/internal/server/server.go`),
  but `docker.newFromInstance` passes `nil` to `poolruntime.New`.

## Decision

### 1. A Docker pool with no `controlPlaneUrl` uses the control-plane channel

The Docker provider is built with the carrier hub
(`poolruntime.ControlPlaneStreams`), as `digitalocean` and `execvm` are. When
`controlPlaneUrl` is empty, the pool's bootstrap says `controlPlaneChannel`.
Its control-plane URL is then the agent's own socket, and the server holds a
channel to the pool over its published agent port. A configured
`controlPlaneUrl` is dialed as it is today, and no channel is opened.

This applies to every Docker daemon, local or remote. The channel needs only
the agent port the server already reaches for every other call to the pool.
`resolveControlPlaneReach` and its local-socket and host-gateway choice are
removed. Its error for a remote daemon with no HTTP listener goes too, because
the server's listeners no longer decide anything. The Docker provider stops
reading `FactoryOptions.ListenEndpoints`, which then has no reader in
`server/providers`.

### 2. A Docker pool container binds only state from the host

The engine's `RelaySocketDir` bind is gone for the Docker provider. From the
host, a pool container binds only:

- its state trees, from the host state root (`stateMounts`, `layout.MountRoots`);
- the Docker socket of the daemon it drives, which is what the pool is for. It
  is a system path the daemon owns, never in a user's runtime directory;
- the `/dev/null` mask over `docker.socket`, which is a file, not a directory
  anything recreates;
- the `hostMounts` an operator names in the provider's configuration.

A new bind of any other host path into a pool container needs a reason of
this kind. Transport to the control plane is never one: it goes over the
channel.

`wslc` keeps `RelaySocketDir`. Its directory, `/run/discobox` in the WSL
Containers guest, is made by discobox's own relay inside that guest. It is not
a directory on the user's machine, and Docker Desktop never manages it. Moving
`wslc` to the channel would retire the field and the relay. That is deferred
until `wslc` needs to change for its own reasons: nothing breaks today, and
the relay also carries the server's traffic across the VM boundary.

### 3. An existing pool container is rebuilt once

Dropping the bind and changing the bootstrap's URL both change the engine's
`configRevision`. The first reconcile of each Docker pool by the upgraded
server therefore removes its container and makes it again (ADR 26-11-17-503
keeps a moved `configRevision` as a reason to rebuild), and the old bind goes
with the old container. Nothing else migrates. The pool's identity key and
state trees are host binds that survive a rebuild.

A WSL restart that comes after the upgrade but before that first reconcile
can still recreate the directory as root once. §4 covers that case.

### 4. A launch lock in a directory the user cannot write names it

When the CLI cannot create its launch lock because the lock's directory is not
writable, the error names the directory and its owner's uid, and gives the
command to give it back to the user (`sudo chown <user> <dir>`, or under WSL
`wsl -u root -- chown …`). It does not stop at the bare `open …: permission
denied`. The CLI never removes or repairs the directory itself.

## Alternatives rejected

- **The server also listens on a socket in a durable, user-owned directory
  (under its data dir), and the pool binds that.** The triage suggested this
  first. A bind source that survives a reboot would not be recreated. But it
  keeps a host bind for transport, which the owner ruled out. It adds a second
  socket to every server, and a data-dir socket path can exceed the 104–108
  byte `sun_path` limit on a long home directory.
- **Bind a dedicated child of the runtime directory.** A root `mkdir -p` of the
  child still creates the parent as root, so the CLI still fails.
- **Remove or recreate stale pool containers when the server starts.** This is
  racy, because Docker Desktop recreates the bind source when its own helper
  starts, before any discobox process runs. It also leaves the bind in place.
- **The CLI removes an empty, foreign-owned runtime directory and recreates
  it.** The user owns the parent, so this works without root. It treats the
  symptom, and once §2 lands nothing recreates the directory. A repair of
  something root made also needs a consent decision of its own (compare the
  superseded ADR 26-11-05-240).
- **The pool dials the server over HTTP through the host gateway.** HTTP is
  opt-in. A default install opens no TCP port, and this would make one
  necessary for every Docker pool.

## Consequences

- Every Docker pool's requests to the control plane cross one more hop: the
  agent's socket, the cpmux stream, and the pinned TLS over the published
  loopback port. A pool reaches its control plane only while the server holds
  its channel. That was already true with the bound socket, which exists only
  while the server runs.
- Local Docker pools, remote pools and machine pools that use the channel now
  share one transport and one test surface. The Docker provider no longer
  depends on what the server listens on.
- Each Docker pool is rebuilt once on upgrade (§3). That costs the build time
  ADR 26-11-17-503 measured, about 15–19 seconds per pool. It happens once.
- `server/providers/DESIGN.md`'s Control Plane Reachability table and the
  Control-Plane Channel section, which say local providers never use the hub,
  change with the code.

## Open for implementation

- **Confirm the mechanism on Windows.** On a Windows box with Docker Desktop's
  WSL integration, run `wsl --shutdown`, then check `docker ps -a` for the
  stopped pool container and `/mnt/wsl/docker-desktop-bind-mounts/`. After the
  change, check that `/run/user/<uid>/discobox` stays absent or user-owned
  across a restart. The decision does not depend on what this shows, because
  no runtime-directory bind remains. It is evidence that the reported failure
  is gone.
- **The exact wording of §4's error**, and whether it detects WSL
  (`WSL_DISTRO_NAME`) to give the `wsl -u root` form.
