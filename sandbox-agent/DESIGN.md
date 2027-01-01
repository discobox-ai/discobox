# Sandbox Agent Design

This module owns the sandbox runtime environment and in-sandbox agent REST API
implementation.

The Go implementation serves `api/openapi/sandbox.yaml` using the generated `api/sandboxgen`
server scaffold.
It validates the sandbox's hard-coded project/sandbox identity, accepts
short-lived control-plane-signed tokens, and owns the sandbox-local exec,
terminal, and service runtime.

Docker daemon activation has a separate configuration prerequisite, placed by
`agentlayer` before boot. Bundle intake and proxy/trust preparation publish the
selected inputs; the prerequisite and background feature share the provisioning
runner's configuration phase. Managed Docker commands wait for feature readiness,
while native socket consumers are fenced at daemon startup. See
[`provision`](provision/DESIGN.md#daemon-configuration).

## Package Map

| Package/path | Ownership |
| --- | --- |
| `cmd/discobox-sandbox-agent` | Binary entrypoint, config loading, signal handling, and server startup. It does not assume the bootstrap is in place: when `sandbox.json` is absent it waits for it (`sourcesready.Wait`, on every OS) rather than exiting, then — on a box made from a snapshot, carrying the seal `agentlayer.SealedFile` — gives the box a new machine ID (`daemon-reexec`, a journald restart) and SSH host keys and removes the seal (`takeIdentity`, ADR 26-11-03-986 §3), then calls `boot.Provision` before loading it — the bootstrap must be placed whole (a rename), since what appears is read. On a systemd image `discobox-sandbox-agent.path` (`PathExists=` on the bootstrap) is what starts the service, so a machine with no sandbox in it runs no agent ([ADR 26-10-09-143](../docs/adr/26-10-09-143-a-vm-sandbox-starts-its-agent-when-its-bootstrap-arrives.md) §1); in a container `discobox-wire.service` bound the file in place before `local-fs.target`, so it fires at boot. Its units are root [`agentlayer`](../pkg/agentlayer)'s and run it from `/opt/discobox/current`: a pool lays them with the agent before a container starts. On Linux it takes the bootstrap's proxy-trust env into its own (`proxyenv.Vars`), so what it provisions reaches the network through the pool. A box whose pool placed pins (`/opt/discobox/bundles/pins.json`) brings them into its content store (`bundlestore`) once its first runtime-config document is applied — the bridge every fetch crosses is up then — retrying a few times before readiness fails, and only then provisions. Also dispatches the `wire` subcommand that unit runs (and `wire --in-place`, `boot.WireInPlace`, which `discobox-wire-in-place.service` runs), the **`snapshot`** subcommand its taker runs as one blocking exec in a box started with an `agentlayer.SnapshotPlan` on its stdin in place of a bootstrap ([ADR 26-10-16-423](../docs/adr/26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md) §8, [ADR 26-11-03-986](../docs/adr/26-11-03-986-a-machine-pool-snapshots-a-plan-by-committing-a-vm-it-provisioned-and-shut-down.md) §1: run by an exec outside systemd's mount namespace — boxd gives each exec a private one, where its mounts never reach PID 1 — it first starts itself again inside it (`nsenter --target 1 --mount`), so the tmpfs and the material on it are the ones the units it starts see; it waits for systemd and has it read the units placed, puts `/etc/discobox` on a tmpfs unless it is a mount already, applies the plan's proxy material there through the intake, fetches the pins' bundles, provisions them with every step blocking and what a feature keeps out of a snapshot left out (`provision.Apply`), refuses a box with any feature not done or failed, stops its bridge and gives back the provider's resolver its DNS stub took over (`dnsstub.RestoreSystemResolver`), empties `machine-id`, removes SSH host keys and untrusts the build's proxy CA (`runcca.UntrustAnchor`), empties `agentlayer.SnapshotDir`, removes the agent's start link (`agentlayer.AgentStartUnit`), and writes the seal `agentlayer.SealedFile`; its exit status and stderr are the result, its stdout a progress line on each change of its provisioning status (`agentlayer.SnapshotProgressLine`, ADR 26-11-23-004 §1), and it leaves the box running for its taker to stop and commit), the per-exec `exec-shim`, the `workload-hold` that holds a command the agent starts until it is in the workload (see [`workload`](#the-workload-and-the-agents-reserve)), the `files-helper` the files API runs each operation in (see `files`), the `desktop` viewer, the `git-credential` helper source origins are configured with (see `sourceconverge`), the `monitor-run` runner an enabled monitor instance's exec runs and the `monitor-builtin` subcommand a built-in monitor's declared script execs (see [`monitors`](monitors/DESIGN.md)), and, invoked by `argv[0]` under another name through the symlinks the image lays, is each of its **personalities** ([ADR 26-10-16-423](../docs/adr/26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md) §7): `discobox-hook-publish`, `discobox-ca-anchor`, `discobox-power`, `discobox-monitor`, `discobox-ssh-proxy` and `runc` (the `runcca` wrapper) and `docker` (`dockercache`) and `discobox-provision` (see `provision`). `discobox-provision` is also the one command whoever makes a box runs in it ([ADR 26-10-24-953](../docs/adr/26-10-24-953-every-box-is-provisioned-from-an-ordered-list-of-bundles-and-a-pool-is-a-box.md) §§2, 4), run from the placed agent's path as its `provision` subcommand, since no feature has laid the personality's link yet: **`identity --key PATH`** prints the public half of the box's identity key, making the key there first when the box has none — the private half never leaves the box — for its maker to enroll; **`apply [--wait]`** selects delivery from the placed contents. Locally supplied blobs under `agentlayer.PlacedDir` are imported without a network fetch, then their features run in the foreground. Otherwise it starts the sandbox agent, which retains its efficient bundle pulls through the pool cache after runtime-config intake; on a machine, whose pool placed `discobox-wire-in-place.service` (`agentlayer.WireInPlacePath`), it first starts that unit and waits for it, and `--restart-agent` (a placement that moved) stops the agent and its path unit before it and starts them after ([ADR 26-11-23-458](../docs/adr/26-11-23-458-a-machine-sandbox-is-provisioned-in-place-and-only-docker-and-containerd-restart-around-its-mounts.md)). While it runs, apply writes a heartbeat to stdout (`agentlayer.ApplyHeartbeat`: once as it starts, then every `agentlayer.ApplyHeartbeatEvery` with the step it is on), which nobody reads for anything else, so the pool can tell a guest that stopped answering from a long wiring in place moving a machine's data onto its volume (#2319). **`can-mount-in-place`** exits 0: the pool asks the agent it placed, and one from before answers its usage, so the pool restarts that machine instead. `--wait` also joins that agent's background provisioning; it never selects a pool/sandbox mode. Both paths use `provision.Apply`, with feature settings and execution options. Consumed local blobs are removed while their delivery directory remains for retries. They always ship at the agent's version, so one Go runtime serves them all; each keeps the flags and behavior it had as a binary of its own, and a test holds the links the features lay (core's `link-agent.sh`, docker's `link-personalities.sh`) to the dispatch table. `discobox-access` is not one (see [Boundary Rules](#boundary-rules)). `--console-pty` runs the pool console's terminal (`consolepty`); it is a flag, not a subcommand, because an agent from before it starts as the box's agent given a bare word it does not know, and exits 2 given an unknown flag. |
| `boot` | Provisioning a sandbox, from one of two entrypoints, and a third that finishes it on a delivered box's first boot (**`JoinFeatureGroups`**: once the agent has fetched its bundles, the features' wiring and the account's joining of the groups they made, which no tree existed for when `Wire` or `Provision` ran). **`Wire`** is a pool container's boot, the `wire` subcommand `discobox-wire.service` runs from the container's own systemd ([ADR 26-10-10-767](../docs/adr/26-10-10-767-a-container-sandbox-boots-systemd-and-a-unit-wires-its-volumes.md)): it resolves the sandbox user from the bootstrap's `user` and adds it to the manifest's `additionalGroups`, binds the config volume onto `/etc/discobox` (writable: the intake writes there) and the secrets volume onto `/run/discobox/secrets`, wires image-declared data/cache volumes and manifest sources from the primary volumes, creates the working root and gives it to the sandbox user, along with any directory it has to invent on the way to a source target (the image ships the working root root-owned, before that user exists, and a sandbox with no source has no source target under it for anything else to chown), and, where no source or declared volume backs the working root, makes it a data volume of the box's own before the declared ones (`wireWorkingRoot`, [ADR 26-11-14-302](../docs/adr/26-11-14-302-a-boxs-working-root-is-durable-when-no-source-backs-it.md)): kept at the data root's `.working-root`, apart from a machine's sources at their targets' paths, and at every boot whatever is at it moved in (`moveIn`, a name the volume already has set aside as `<name>.carried`) then bound, in a container as on a machine, never overlaid, so a no-source box's work from before, in its layer or carried in by the pool, lands on the volume, seeds the user's `~/.gitconfig`, `~/.config/direnv/direnv.toml`, and `~/Desktop` launchers, writes the session-bus and desktop drop-ins, and reloads the manager. See ADR 0007. **The sandbox's account is made, never adopted** ([ADR 26-10-16-423](../docs/adr/26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md) §14): an account already exactly the sandbox's (name, uid, gid, home) is kept, and any other holding its uid or name — a provider's image commonly has one at uid 1000, the uid macOS and Windows clients send — is deleted, whenever boot finds one, before the volumes are wired and before the group is resolved (userdel takes the account's own group): logind's sessions for it ended where it has some, what remains at the uid killed, `userdel --force`. Its home goes with it — a plain directory at the sandbox's home path included, so the new account gets `/etc/skel` rather than a dead uid's files — unless it is or contains a mount point or is not a directory the account owns (a system account's); seeding fills the sandbox's home only where it is empty. No account is renamed or given a new uid, gid or home in place, root (uid 0) is never deleted, and a client account named `root` at another uid is refused. A manifest that names no home takes the uid's account's only when that account is the one named (`runuser` completes nothing from an account in the way); otherwise the home is `/home/<name>`. What it deleted is not yet recorded anywhere. **Features first:** before the account, both entrypoints run the box's features' wiring alone (`provision.Apply` with `wireOnly`; see [`provision`](provision/DESIGN.md)) — their groups, so the account joins groups already there, and their env — which also writes `provision.json` saying which features are off; the direnv whitelist, the launchers, and the session-bus and desktop drop-ins are then skipped for a feature it reports off (`booter.off`), and wired as before for one it does not report. A failure there is logged, not fatal: the agent's own run tries again and fails readiness. The unit is ordered before `local-fs.target` and required by `sysinit.target`, so every unit that uses a wired path starts after it; as written it runs where the config volume is (`ConditionPathExists=`), and on a machine where its drop-in says (below), and its failure exits the container non-zero (`FailureAction=exit-force`), or powers the machine off, rather than letting services write into the image layer or onto a machine's bare paths. It runs on every boot: a container's mounts and account do not survive a restart or a rebuild. Everything it wires comes from the **bootstrap**, `sandbox.json`, which carries the whole create-time config: the config is complete before the wiring runs because the bootstrap carries it, not because the flow fetches it first ([ADR 26-10-08-127](../docs/adr/26-10-08-127-a-sandboxs-bootstrap-is-static-and-the-intake-carries-the-rest.md) §2). Nothing that can change while the sandbox exists is read here — secrets and the proxy credential arrive through the intake once the agent is up. **A machine** — a VM guest boots its own init, and its backend places `sandbox.json` through the running guest ([ADR 26-10-09-143](../docs/adr/26-10-09-143-a-vm-sandbox-starts-its-agent-when-its-bootstrap-arrives.md) §1) — has no config volume, and is provisioned from `discobox-wire.service` too ([ADR 26-11-02-023](../docs/adr/26-11-02-023-every-machine-sandbox-mounts-its-volumes-from-its-own-data-and-cache-roots.md)): its pool places a drop-in (`agentlayer.MachineUnits`) that runs the unit where the bootstrap is placed (`/etc/discobox/sandbox.json`), after the roots' own mounts where a driver attached volumes, and powers the machine off when it fails; its `ExecCondition` asks the agent `wire --can-mount-machine`, which an agent pinned from before this ignores, running its own wire, which on a machine either skips the unit or does what it did. **`WireInPlace`** is a machine's wiring on the running machine ([ADR 26-11-23-458](../docs/adr/26-11-23-458-a-machine-sandbox-is-provisioned-in-place-and-only-docker-and-containerd-restart-around-its-mounts.md)): the `wire --in-place` subcommand of `discobox-wire-in-place.service`, which only a machine's pool places and `discobox-provision apply` starts and waits for, before it starts the agent (the agent's service is ordered after it), so its binds land in PID 1's mount namespace. A machine boots before its bootstrap is placed, so its first placement is wired here, not at a boot: where this start has no mounts (no `MachineWiredFile`) it provisions and mounts as a boot does, moving in (`wireMachine`); where it has them, it mounts only what the placed bootstrap declares and this start's mounts lack, or now take from another directory (`wireMachineLacking`), against the record each moving-in wiring keeps of what it mounted (`/run/discobox/machine-mounts.json`, which the mount sites add to as they mount, `booter.mounted`, written after each mount, so one cut short is finished by the next apply); a path no longer declared stays bound until the next boot, a newly declared path that holds one already mounted this start waits for the next boot (renaming a mount point fails), and a start whose mounts were not recorded (the agent's start, or an older agent) is mounted nothing more. A machine never mounts a container runtime's state directory (`machineVolumes`, `harness.ContainerRuntimeStatePaths`), which a box made before ADR 26-11-23-993 still declares. Mounts unchanged, it does nothing. No service is stopped or restarted around it: Docker and containerd hold no declared path (ADR 26-11-23-993). Apply given `--restart-agent` (a placement that moved) stops the agent and its path unit before the wiring and starts them after; `discobox-provision can-mount-in-place` answers 0, which is how the pool tells this agent from one it must restart the machine onto. A placement the machine is restarted onto (an older agent) starts nothing, so the unit runs at a boot, before anything uses the paths. `provisionMachine` names the machine for its sandbox at every wiring, a sandbox already provisioned too (`nameMachine`: `/etc/hostname` where it differs, the `127.0.1.1` line of `/etc/hosts` replaced and every other kept, and the running kernel's name where it is another; a failure is only logged), with the name the pool gives a container sandbox's runtime (`sandboxconfig.Hostname`): no runtime names a machine, which otherwise keeps its base's (#1599), as one pinned to an agent from before this still does. It makes `/.discobox/data` and `/.discobox/cache` as directories of the disk where the driver attached no volumes there (`ensureMachineRoots`; `machineDataVolume` says it did, disco-vm ADR 26-11-03-782), and mounts from them as a container does from its primary volumes: its declared volumes as `volumeDir` lays them out, and each source bound onto its target from the target's own path on the data root (`wireMachineSources`), so the intake's clone lands there — the data contract of [pool-agent's machine sandboxes](../pool-agent/DESIGN.md#machine-sandboxes). A machine path is a bind: the first time one is mounted, what the machine already has there is moved into its volume an entry at a time — a rename, or across filesystems a copy through names of its own that a boot cut short finishes (`finishCopy`) — a name already there refused, and the layout recorded only once all of it has moved (`moveIn`); a layout already recorded is kept and nothing is moved: one a data-volume machine recorded before, and those of a container's tree its pool placed on the data root (the tree's own, an overlay among them, and a bind the pool writes for each source it placed, [ADR 26-12-08-382](../docs/adr/26-12-08-382-a-container-box-is-imported-onto-a-machine-pool-and-a-same-server-move-is-a-new-box.md) §3), so what the machine had there is hidden under the tree. Sources go parents first, as volumes do. On first provisioning it also does what a container's `Wire` does — the user and its groups, the working root, the home skeleton, `~/.gitconfig`, direnv config and launchers, and the session-bus and desktop drop-ins — then reloads the manager. **`Provision`**, the agent's start, does nothing on a start the unit provisioned, and otherwise provisions from there (an agent layer an older pool placed with no drop-in, which a newer pinned agent can run under) moving nothing (`wireMachineStarted`): the machine's services are running on its paths by then, so a data volume is wired as before that ADR (layouts decided as a container's, sources bound), a working root with work in it is left on the machine's root and reported not durable for the next boot to move in, and roots on the disk mount nothing, only their source targets made; it then also recreates the session bus's socket for the user and renders the proxy-trust environment, which their units did without it at boot. Every start whose machine wiring has run, mounted or not, keeps a random token in its `/run` (`sandboxconfig.MachineWiredFile`, so a start wires once), and, where the data root is a data volume, says on the volume that the sandbox's data is kept there (`sandboxconfig.MachineDataWiredFile`: the sandbox's ID and that token, and `working-root` when its working root is durable too, `sandboxconfig.MachineDataWiredLine`), which a later boot reads (`adoptLegacyLayouts`, below) and a pool from before disco-vm dropped data volumes read before it gave the machine a new root; a pool since rebuilds every machine in place and reads none of it, and roots on the machine's disk say nothing. A machine's account and seeding run once per sandbox, and only its mounts at every start (`wireMachineBoot`): the box's provisioning records (`provision.Records`, `/opt/discobox/provision/sandbox`, on the root filesystem) name the sandbox the disk was provisioned for, so an agent restart (the user's processes running) or a stop and start does not redo it; a disk provisioned before the records were kept carries the `/var/lib/discobox/provisioned` marker they replaced into them once, and the marker is removed. An older agent bound a data volume's cache paths and sources without recording a layout: on a volume `sandboxconfig.MachineDataWiredFile` says was wired for the sandbox and no agent marked adopted, each whose volume directory is there is recorded bound before anything moves, once (`adoptLegacyLayouts`), and a boot's wiring marks the volume adopted, so a path declared on it later is moved in like any first mount. A config volume says `Wire` ran, and then `Provision` does nothing; only a Linux guest is provisioned, since a macOS or Windows sandbox has one account, the image's (ADR 0145 §5). Also the **export mode**, `discobox-sandbox-agent export <subtree>...` (`export.go`, [ADR 0129](../docs/adr/0129-the-sandbox-agent-reads-the-tree-an-export-carries.md)): PID 1 of a one-shot container the pool agent starts from the sandbox base image, with the agent of the sandbox's platform pin bound in, to read a stopped sandbox's tree. It resolves the declared volumes exactly as `Wire` does — only the sandbox can say where a `%HOME%` path lives — with the user from the `DISCOBOX_USER_*` environment the pool agent gives it, then writes `data` and/or `sources` from the primary volumes to stdout as a `sandboxtree` archive, leaving out each `excludeFromExport` data path's `volumeDir`. It wires, chowns and starts nothing; the trees are mounted read-only, and only the archive goes to stdout, so everything it says goes to stderr, which the pool agent reports when it fails. **`ClearCaches`** is a machine pool's clear-cache, which the server's `POST .../cache/clear` runs: it empties every cache path the bootstrap declares, in place — the declared path, never the volume behind it, so it is the same on a box that wired its volumes and one that did not — keeping each directory, and touches no data path ([ADR 26-10-23-551](../docs/adr/26-10-23-551-a-vm-pool-bootstraps-its-own-agent-from-a-bundle-and-provisions-its-machines.md) §3: a machine's caches are its own, on its disk or on its own cache volume, which no other machine shares). |
| [`provision`](provision/DESIGN.md) | Provisioning a box from its features ([ADR 26-10-16-423](../docs/adr/26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md) §§3–6): the runner that applies a feature's idempotent typed steps, what becomes of each feature (off, adopted, installed), the order readiness and the background run them in, `/run/discobox/provision.json`, and the placeholders and `discobox-provision` that wait on it. What a feature's `provision.yaml` may say is the root [`provisionspec`](../pkg/provisionspec) contract. The agent runs it beside its server on every boot; boot runs its wiring alone before the account exists; `discobox-sandbox-agent snapshot` runs every step blocking for a snapshot; `discobox-provision apply` runs a pool's box every step blocking (`Apply`); a reprovision — the agent's `reprovision` route, or `discobox-provision retry` in the box — runs the failed features again on the agent's tracker, in place ([ADR 26-11-11-560](../docs/adr/26-11-11-560-reprovision-reruns-a-running-boxs-failed-features-in-place.md)). The same records hold the sandbox `boot.Provision` last ran for. |
| `config` | Decodes `/etc/discobox/sandbox.json` — the static bootstrap, the effective config pool-agent already computed; nothing is merged here — into the config the agent runs on, with defaults and validation. It carries the keys the agent trusts (the control plane's, and the pool's for runtime-config deliveries alone), where the pool serves the sandbox (`provider.pool`), and whether a pool delivers it runtime config at all (a pool key named) — never a private key, a secret or the idle timeout ([ADR 26-10-08-127](../docs/adr/26-10-08-127-a-sandboxs-bootstrap-is-static-and-the-intake-carries-the-rest.md) §1). Carries the image-contributed `volumes` declaration; its `%HOME%`/`%UID%`/`%GID%` tokens are resolved by the root `harness` package when `boot` wires the volumes. |
| `server` | HTTP router, generated OpenAPI handler adapter, PASETO auth middleware, and identity/scope validation. The agent status the pool polls (`GetSandboxAgentStatus`) is one computation at a time (`sharedrun.Group`, from `discobox-ai/x`): polls that overlap share it, and it is canceled once every poll waiting on it has given up, so a poll that times out leaves no work behind. Serves `GET .../provision/logs` (`exec:read`, `provision_logs.go`): the provisioning status as a `status` event, then the feature logs' lines, merged and redacted by `provision.LogReader`, as `line` events; followed, it polls them, sending the new lines and then the status if it changed (and, asked for every item, reading each feature the box comes to report, as one still fetching its bundles reports none), so a change comes behind the lines written before it, pings (`: ping`) a follow it has written nothing to for `sse.PingEvery`, and flushes each write ([ADR 26-11-25-752](../docs/adr/26-11-25-752-a-box-serves-its-provisioning-log-per-item-or-combined-and-a-client-waiting-on-it-tails-it.md) §4). Serves `GET .../watch` (`exec:read`, `watch.go`, [ADR 26-12-15-192](../docs/adr/26-12-15-192-a-box-streams-its-execs-and-hooks-to-a-watcher.md)): every exec as an `execs` event (the listing's exec with its program's title, status and screen change joined in), first and again on any change, and each harness hook recorded after it opened as a `hook` event. An exec's record changing is the store's `ExecSignal`, on which it lists the execs; what a running exec's program shows is read on a 500 ms tick the watch keeps while it runs (`execs.Manager.Live`: the shim's status socket, or the rex run's live state, never systemd); two `execs` events are at least 250 ms apart, a burst between them sent as one; hooks are read past the hook clock's resume point on `HarnessHookSignal`; a quiet watch is pinged every `sse.PingEvery`; and each write is flushed. Also hand-registers the exec attach/start routes and, for ADR 0024's SSH ingress, `GET .../tcp/attach` (`tcp_attach.go`): dials `host:port` from inside this process — sharing the sandbox's network namespace, unlike the pool-agent's container-IP-only `/http/{port}` — and bridges the raw TCP bytes to `pkg/execstream/frame` `Input`/`Stdout`/`CloseInput`/`CloseOutput` frames over a websocket, gated by the `tcp:connect` scope. Each direction ends on its own: a `CloseInput` half-closes the TCP conn's write side, and the target's own EOF sends `CloseOutput` and keeps the tunnel open for whatever the client is still sending. `GET .../udp/attach` (`udp_attach.go`, scope `udp:connect`) is its datagram twin ([ADR 0109](../docs/adr/0109-a-bound-udp-port-is-listed-and-forwarded-as-datagrams.md)): a *connected* UDP socket, so only the target's replies arrive and each tunnel has its own source port, bridged one datagram per `Input`/`Stdout` frame. It has no half-close, and a refused datagram (`ECONNREFUSED` from ICMP) does not end it; the tunnel ends when the websocket does. `GET .../unix/attach` uses the same framed stream and half-closes with scope `unix:connect`. It dials an absolute socket path as the default exec user. On Linux, a helper applies the exec credential, including supplementary groups, and returns the connected descriptor to the agent. On single-account platforms the agent dials as that account. A token the pool signs carries exactly one pool-only scope, on a route that requires it: `runtime-config` (the intake and a source's state and project layer), `autostop-confirm` (the power-down confirmation and the resumed and woken routes), and `cache-clear` (`POST .../cache/clear`, `boot.ClearCaches`). No wildcard grants any of them. |
| `runuser` | The sandbox's run identity: merges the image/manifest/request layers ([`sandboxuser`](../pkg/sandboxuser/DESIGN.md)) and completes them against the image's own passwd/group database — on Linux. Completion is a per-platform seam: off Linux a sandbox has one account and no POSIX ids, so the answer is the agent's own account and a request naming anything else is refused (ADR 0145 §5). The **only** package that reads those files for resolution, so faking them fakes them for every consumer including the `setuid` path. Imported by `boot` and `execs`; `terminal` reaches it only through `execs.Manager.ResolveUser`, so none of them derives identity separately. See [runuser/DESIGN.md](runuser/DESIGN.md). |
| `execs` | The sandbox runtime primitive: exec lifecycle, runtime metadata, the unit abstraction (`UnitManager`, see [Supervision](#supervision)), stdout/stderr or PTY logging, shim launch and its argv contract (`shimargs.go`; the exec's environment and its commands are not on it — the shim reads them from the owner-only runtime record), status socket, and attach. Harness terminals are execs. A run is on the shim or, for any exec with a terminal (the terminal layer's, `discobox exec -t`, and SSH sessions) in a box whose rex feature is ready, on rex (`Exec.Runtime`, `rex.go`; [Terminals under rex](#terminals-under-rex)): its launcher (`rexlaunch_linux.go`, the agent's `rex-launch` subcommand) execs the program, and its keeper (`rexkeeper_linux.go`, `rex-keeper`) does for the run what a shim does from outside it. `SystemdRunner` (linux) drives systemd over one persistent D-Bus connection on the system bus — `StartTransientUnit` for a launch, unit properties for status — rather than forking `systemd-run`/`systemctl` per call, and `Watcher` converges exec state from that connection's unit signals plus the runtime directory's file events ([ADR 0115](../docs/adr/0115-exec-state-converges-on-notifications-not-a-poll.md)). It is the system bus specifically because signal subscription needs a dbus-daemon, which systemd's private socket does not provide. A variable a harness config's sign-in displaces is left out of every exec's environment, as a sentinel or as a raw secret (`sandboxconfig.DisplacedVariables`), so the CLI reads only the sign-in; the sign-in's own variable stays, for a CLI that reads it there. |
| `sharedfile` | The one retry a file shared between processes by renaming it into place needs on Windows, where a handle another process holds refuses an open, a rename or a remove for a moment: `Retry` waits out `ERROR_SHARING_VIOLATION` and `ERROR_ACCESS_DENIED`, and a missing file only as long as its caller says, and is the call alone everywhere else; `ReadFile` is a read through it. Used by the exec runtime records, the monitors' event queue, and the files the intake replaces, both its replacements and `secretswatch`'s reads of them. |
| `execs` (`shim.go`) | Per-exec child process: the local Unix socket attach/status/start API, the terminal screen/input/wait routes, the audit log, and the runtime status file. The runtime file is on tmpfs, so it outlives an agent restart and not a reboot; a read that finds it marks the exec `CurrentBoot`, and one answered from the durable record alone does not. An earlier boot's live record demoted to `lost` gets a runtime file, so it reads `CurrentBoot` afterwards; a settled (exited, failed or lost) one is never rewritten, so an exited `CurrentBoot` record ended in this boot. A command it cannot run (not on the exec's PATH, or `procio.NotRunnableError`) ends the exec with a shell's exit status for it, not as a failed start: the reason on its stderr (the terminal's one stream on a TTY) and as its error, status `failed` with 127 or 126, and no `startedAt` or PID since no process ran (#1542); `Manager.Start` records that as `exec.start.failed`, not `exec.started`. A working directory it cannot enter stays a failed start. The process itself is `procio`'s. |
| `primaryrun` | The agent binary's `runner` verbs, which the platform's runner script `discobox-primary-run` and the restore hooks call: the source's pre-harness gate, the OSC 7501 record of how the harness ended, a runner's report that it started its harness, and a restored shell's takeover. See [the launch gate](#harness-runner-and-launch-gate). |
| `rexexec` | The agent's side of the box's rex-server ([ADR 26-12-08-817](../docs/adr/26-12-08-817-rex-server-runs-every-terminal-and-exec-in-a-box-and-the-sandbox-agent-keeps-its-api-over-it.md) §§3–5): its one control connection (`rex.control.v1`) and session, kept up across rex restarts; the launch socket, where a run's launcher is admitted (`SO_PEERCRED`, in rex's group, the block's own program) and adopted into the run's scope before it is given its spec, and where a restored shell's hook and a runner call; the hold, takeover window and sweep around a new rex instance ([Restore](#restore)); the data connections a run's keeper records its transcript from and each attach is fed by, with rex's in-band messages taken out; the snapshot decoder and VT renderer (`ghostsnp`) and the query filter an attach uses; and each run's live state from rex's events — title, program status (a live report counts only from the terminal's foreground group), screen and output times — with the screen read, input, typing and wait the shim's routes give. No caller of `execs` sees it. An attach to a run, and the box's Rex route a Rex client reaches rex by, are described under [Terminals under rex](#terminals-under-rex). |
| `consolepty` | The pool console's terminal (`--console-pty`, ADR 26-12-11-469): a program on a pty it makes with `procio`, its Input, Resize and Signal frames read from stdin and its Stdout frames and one Exit written to stdout, so a console opened through an exec with no terminal still gets one. A program it cannot start is an Error frame and a failed Exit; its stdin ending hangs the program up. Typed input is queued apart from reading frames (`pkg/execstream/inputqueue`), never dropped: past 8 MiB unread the console ends, saying why. It is spelled as a flag because an agent from before it, given an unknown bare word, starts as the box's agent, while an unknown flag makes it exit 2. |
| `procio` | Running a process and owning its descriptors: a PTY of its own or pipes, stdin close, signal mapping (each request reported as a `Delivery` of what it became), exit status and the signal that ended it, and which failed starts were the program's own (`NotRunnableError`: not there, or not executable, with the shell's 127 or 126; the working directory's stays a plain error). No sockets, no frames, no attach — which is what makes its traps testable with a real process and nothing else. |
| [`services`](services) | The sandbox's declared services, from the repository's `.discobox/services` and the image's own directory in the same format, which the sandbox starts at boot and `discobox admin service` and the workspace act on afterwards ([ADR 0070](../docs/adr/0070-services-are-declared-execs-the-sandbox-starts-for-you.md)). Like `terminal` it is a typed layer over `execs` and owns no runtime of its own: a service is an exec created with `Shell`/`ShellCommandLine` (the script, under the run user's login shell), on pipes rather than a PTY, tagged `serviceId`/`serviceName` in exec metadata, and run in the repository root it was declared in. That workdir is named on the request rather than left to the exec default: discovery is rooted at the primary source's own directory (`execs.Manager.SourceRoot`), which the exec default leaves when the create named a directory inside the source to start in (ADR 26-10-15-664 §3), and a service script reads its own repository through relative paths, so which directory those are relative to must be a property of the declaration rather than a coincidence of two derivations agreeing. It keeps no state — declarations are re-read from disk on every listing, and run state is the exec record — so two clients, or a client and the boot flow, cannot disagree about what is running. A declaration may also name the ports it serves, which `ports` reports whatever the scan finds ([ADR 0076](../docs/adr/0076-a-service-may-declare-a-port-discovery-cannot-see.md)); `Declarations` is the seam it is asked through, and it reads the files rather than the exec records, because a port is declared by a file and not by a run.  A declaration is a script with front matter or, for one with nothing to run, a `.yaml` file, which starts never; the file shapes are the root `declared` package's ([ADR 0125](../docs/adr/0125-tools-are-declared-in-files-the-way-services-are.md) §1). It reads two directories in the same format ([ADR 26-09-05-409](../docs/adr/26-09-05-409-an-image-declares-services-in-the-format-a-repository-does.md)): the repository's, and the image's at `/usr/local/share/discobox/services` — the same pairing `.discobox/skills` has with the image's skills directory (ADR 0080), because some services are true of the sandbox whatever repository is worked on in it. A repository declaration wins on a shared id. Four front-matter keys exist for the image's case: `feature:`, the feature an image declaration belongs to, which drops it while provisioning reports that feature off (the desktop's is `desktop`; a repository's is ignored); `protocol:`, reported instead of probing the port and the default transport of the ports that name none — `protocol: udp` makes them UDP, the remedy for a UDP server discovery cannot see ([ADR 0109](../docs/adr/0109-a-bound-udp-port-is-listed-and-forwarded-as-datagrams.md)) — while a port's own `/udp` or `/tcp` suffix sets its transport alone, so `ports: 53, 53/udp` is one service on both; each `Definition` port carries its transport and stated protocol, and the API reports them in `declaredPorts` beside the bare numbers older readers take ([ADR 26-11-24-806](../docs/adr/26-11-24-806-a-declared-port-may-name-its-transport-and-the-services-api-reports-each-ports.md)); `start: never`, which declares ports without declaring anything to run — a socket-activated unit already serves them, and a declaration with nothing to run is not a broken script; and `id:`, a stated lowercase reverse-DNS identity replacing the filename-derived one, so a client can recognize `ai.discobox.desktop` whatever the file is called. That prefix is reserved for image declarations, because a repository wins on a shared id and one claiming the desktop's would take its link with it. |
| [`monitors`](monitors/DESIGN.md) | The sandbox's event monitors ([ADR 26-10-31-073](../docs/adr/26-10-31-073-a-box-runs-the-monitors-its-agent-enables-and-queues-their-events-until-it-pops-them.md)): declared like services, in the repository's `.discobox/monitors` and the image's `/usr/local/share/discobox/monitors`, or named by path from anywhere — a skill's own ([ADR 26-11-01-375](../docs/adr/26-11-01-375-a-monitor-is-enabled-by-its-path-an-instance-changes-its-options-in-place-and-test-starts-in-the-past.md)) — and run only once an agent enables an instance. The agent's part is the `Reconciler`, a typed layer over `execs` that keeps one pipe exec, tagged with the monitor, the instance's name and its per-enable identity (`monitors/DESIGN.md`), running each enabled instance's runner and removes the exec of one no longer enabled; the runner, the queue and the instance files are the package's own and need no agent. Monitors written in Go run behind a declared script through `monitors/builtin`; `monitors/githubrepo` is the image's `github-repo`, and `monitors/discoboxbox` its `discobox-box`. |
| `terminal` | Harness-terminal layer built on top of `execs`: image harness resolution, configured-file setup, primary-terminal lifecycle, and revive-in-place. A terminal is an exec created in harness mode, tagged `harnessId`/`primary` in exec metadata, and its exec id is its durable identity across runs (ADR 0038); all runtime mechanics belong to `execs`. Also owns the two rules about an installed file that outlives its install. The first is a non-credential file's: the installer writes it again only when its content changes, and an edit made in the box lasts until then (`installedfiles.go`). The second is a credential document's (`secretfiles.go`). Every login Discobox delivers into a declared credential document is what the document holds, whether the difference is a login made in the box, an emptied field, or an earlier sentinel. A harness that reads an upstream 401 as an expired login clears its own credential file, and the harness cannot restore the file itself. The refresh token in the file is a placeholder, because the control plane does the refreshing. A loop that runs for the agent's whole life puts the delivered login back, and then runs the bundle's credential restore command for the logins the CLI keeps in stores of its own. See [Harness credential documents](#harness-credential-documents) and ADR 0059. Owns the skills install (`skills.go`): the trees and created-with skills copied, and the skills sources linked, into `~/.claude/skills` and `~/.agents/skills` on the primary terminal's *first* launch only — the image's own at `/usr/local/share/discobox/skills`, which every sandbox gets whatever it was made from (ADR 0080), then the primary source's `.discobox/skills`, which exist only while that repository is worked on inside a sandbox, beside the `.discobox/services` [`services`](services) reads (ADR 0072). The repository is copied second, so it wins on a name the two share, and the skills the sandbox was created with are written third, from content (ADR 26-10-09-395). It hangs off the first launch rather than the per-terminal installer because the copies belong to the harness once they land, and because it reads the source tree, which only that launch is sequenced behind. An absent image tree installs nothing — that is an older image, not a misconfiguration. The skills sources' skills are linked in last, from their checkouts, so an edit can be pushed back (ADR 26-10-14-294). Every launch — `Create`, the primary's, and `Revive`, which an attach by a terminal's own id reaches — first waits for provisioning's readiness (`AwaitProvision`, the agent's `provision.Tracker`), on the caller's context, so a harness never starts before what it requires, and a failed readiness is the launch's error, naming each failed feature's log. While a sign-in applies, the installer leaves out of a credential document the entries for a variable that the sign-in holds or displaces, and merges the remaining entries into the file already in the box. |
| `shimruntime` | The platform half of an exec attach: Unix socket setup, the HTTP upgrade, the PTY, and the screen emulator behind repaint-on-attach. The stream itself — attachers, ordering, buffering, exit retention — is the root module's `pkg/execstream/host`, which this drives and implements `host.Replayer` for. An attach to a run on rex uses only its frame connection (`FrameConn`) and scrollback default: it drives `pkg/execstream/host` itself ([Attach](#attach)). |
| `shimproxy` | The agent's client of a shim's Unix socket: status reads on a short dial timeout, JSON calls (`CallJSON`), and bridging an exec attach through to the caller as an HTTP upgrade or a websocket (`AttachHTTPUpgrade`, `AttachWebSocket`). An attach to a run on rex has no shim socket to bridge to: it takes the client's websocket with the same keepalive (`AcceptWebSocket`). A websocket attach whose client asks for the subprotocol `discobox-exec-keepalive` (the CLI and the SSH server do) carries its keepalive as frames in its own stream, `pkg/execstream/keepalive` ([ADR 26-11-24-684](../docs/adr/26-11-24-684-an-exec-attachs-keepalive-is-a-frame-in-its-own-stream.md)): the bridge reads frame headers (`bridgeFrames`), writes the shim's output as frames of at most 64 KiB through one frame writer with the keepalive's frames between them, strips the client's keepalive frames before the shim, and takes the client for gone only when a read of it has waited 40s, plus the grace below, with nothing arriving. Once it has written the shim's exit frame it writes nothing more but keepalive frames and leaves the close to the client, still reading it; a shim stream that ends without an exit frame closes the attach at once. A rex attach that agreed it serves the stream over the same `keepalive.Conn`; the host stream's close of it after the exit leaves the connection open, draining the client (`keepalive.Conn.Close`), and the host stream's `Attach` returns only once its reader's read of the client has failed, so the handler, and the request context the `Conn` lives on, lasts until the client closes, as `bridgeFrames` does by waiting for its input copy. The grace on that 40s is the stops of the reads, summed, as in the fallback, but a pong clears only the stops counted before its ping was written. Every other client gets the websocket keepalive below, and on its attach the bridge stays a byte pipe that never decodes a frame. That fallback runs `pkg/wskeepalive`'s keepalive, the one the CLI's end runs too: it pings its client every 30s, only while the attach is idle (a read waiting on the client, no output write pending), and ends the attach when the connection closes under a ping or a ping fails or goes 10s unanswered with the attach idle the whole time. An unanswered ping is judged only once the read of the client has waited as long as the reads were stopped (input backed up behind a shim that is not reading, or reading slowly), summed since the client last answered a ping and capped at 2 minutes; pings are still sent meanwhile, and an answer starts the count again: a segment TCP dropped while the reads were stopped is sent again only when a timeout backed off through them runs out, and until then nothing arrives and the client, its input write still pending, answers no ping ([ADR 26-12-11-473](../docs/adr/26-12-11-473-a-keepalive-waits-out-the-quiet-a-stall-of-reads-leaves.md)). While an output write is pending it answers no ping either. A client that paused reading (`| less`) backs that write up, and input backed up behind a shim that is not reading stops the agent's reads; either way the exec is held back as a pipe would hold it. A client that dies behind a blocked output write is left to the transport to fail that write (TCP's retransmission timeout, where the agent's peer is the client's end); one that dies while its input is backed up is not found until the command reads its input (and the agent's read has then waited out that grace) or exits, since the agent can neither read a pong nor has a write to the client to fail. An attach whose reading of the client has ended (the client closed the websocket, or a read failed) ends too, since no pong could be read; one whose shim has stopped taking input is left to deliver the shim's last output and exit frame. One window is open on the fallback alone (#1695): a ping or pong is written only while no write is pending, but a full kernel send buffer stalls it with none pending, and the websocket library closes the connection 5s into a stalled ping or pong. |
| `hooks` | Local Unix-socket collector and publisher protocol for coding-harness lifecycle payloads: one JSON line in, one reply line (`ok` or the error) out, which the publisher reads to its newline and never to EOF (REVIEW.md). Arbitrary run users publish through a dedicated sibling runtime directory (0711) and writable socket (0666), while terminal attach sockets remain private. These events are not an authorization boundary: anything in the sandbox may publish one. They are recorded for `discobox admin audit hooks` to read back and for a terminal wait to match (ADR 0137 §3). The collector records the hook under the name its harness used; the canonical name beside it is the store's to derive, on the way in and in one place (ADR 0146 §4, `harness.CanonicalHookEvent`). |
| `secretswatch` | Watches the resolved-secrets file (`/run/discobox/secrets/secrets.json`) and serves its current env-name → sentinel map, which the binary wires in as `SecretEnv`, and the per-variable secret metadata beside it (`sandboxconfig.SecretMetadataFile`, ADR 26-12-03-730), wired in as `SecretMetadata`. The agent says it takes the metadata with `secretMetadata: true` in its status, and that it takes a sign-in with `signIns: true` in both its status and its health; the pool sends a sign-in's metadata only to an agent that says so. Watched live rather than read at boot, because bindings, rotations, and OAuth refreshes rewrite it independently of `sandbox.json` (ADR 0012 §3). It makes the file's directory if it is not there yet (`/run` is empty at boot on some machines), so the watch is on from the start. The intake also has it re-read (`Reload`) once it has replaced the files and before it publishes readiness, so whatever the gate lets through sees the delivery. A watch error that only says an entry vanished (kqueue stats each new temp file, which the writer's rename may already have taken) is not reported. |
| `sourcesready` | The readiness gate: the wait the sandbox's boot work clears before it runs, for every sandbox a pool delivers runtime config to — its secrets and proxy credential arrive in the first document ([ADR 26-10-08-127](../docs/adr/26-10-08-127-a-sandboxs-bootstrap-is-static-and-the-intake-carries-the-rest.md) §6) — and for one whose source is still being delivered by the client (`Source.AwaitsDelivery`): the `/etc/discobox/ready` signal the intake writes when an applied document grants readiness, watched with fsnotify and backstopped by a one-second re-check. Two things wait on it — the *first* harness launch, and the start of the repository's declared services, whose launches wait for their declared provisioning dependencies — and they share one gate built in `newRouterAndManager` rather than each constructing one, because anything reading the working tree at boot has to be behind the same answer. A sandbox no pool delivers to and whose sources were in place when its container was built acquires no wait at all, and the boot path stats nothing. It cannot live in `boot`: blocking in `Wire` would hold `sysinit.target`, and so every unit, and blocking in `Provision` would hold the agent's own start — either keeps the agent from serving and fails the pool host's create handshake. See ADR 0055. |
| `intake` | The runtime-config intake ([ADR 0126](../docs/adr/0126-a-sandbox-does-not-share-a-host-or-a-filesystem-with-its-pool.md) §3, [ADR 26-10-08-127](../docs/adr/26-10-08-127-a-sandboxs-bootstrap-is-static-and-the-intake-carries-the-rest.md)): `PUT`/`GET .../runtime-config` (`server/runtime_config.go`) take and return one revisioned [`sandboxconfig.RuntimeConfig`](../pkg/sandboxconfig/DESIGN.md#runtime-config) — the dynamic half of what the sandbox is — and the status payload reports the applied revision as `runtimeConfigRevision`, so the pool converges on what was applied rather than on what it sent. Applying writes **the files the agent's readers already read** — the secrets file `secretswatch` watches, the proxy material under `/etc/discobox/proxy`, and the readiness file `sourcesready` waits on — and never `sandbox.json`, the static bootstrap. Each bridge config is rendered here from three parts: where the pool serves it (`provider.pool` in the bootstrap), where the sandbox listens (`sandboxconfig`'s `Sandbox*ListenAddress` constants, the sandbox's own), and the delivered credential by where this sandbox keeps it; a bridge exists only where all three do, and the nested-Docker one names no listener, which it discovers. The idle timeout the held document carries is set on the running idle stop by the handler, at start from the kept document and on every delivery after. The units that read the proxy material — `discobox-trust-ca`, the three bridges — read it when they start and are gated on it being there (`ConditionPathExists`), so on a first boot they do not run: `UnitActivator` restarts each unit whose inputs a delivery changed (or stops it when its config went away; the nested-Docker bridge only while dockerd runs) — except that a delivery changing only a bridge's mTLS material (the CA and keypair, as a certificate renewal does) *starts* it, a no-op while it runs, since a running bridge reads that material afresh on every handshake (`bridge.Material`) and a restart would only drop the connections it carries — after the files are in place and **before** readiness is published, so a harness never launches over a hop that is not up. A started bridge counts once its address accepts a connection — its unit is `Type=simple`, so a finished start job says only that it forked. A unit systemd has no file for is skipped rather than failed: on a delivered box's first boot the docker feature's two bridges are not laid yet, and that first delivery is what the agent waits on before it fetches the bundles that lay them ([ADR 26-10-16-423](../docs/adr/26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md) §7). The feature starts them once it lays them, from the files the delivery left — the BuildKit bridge through its `systemd` step, which runs `enable --now` on a running box, the nested-Docker one by `docker.service`'s `Upholds=` — so readiness can arrive before the BuildKit bridge is up, and a `docker build` that early fails until the docker feature is ready. A unit that does not come up fails the delivery with `ErrActivation` (503): the files stay in place, but the state file and readiness — written only after the units are up — are not, so the revision is neither applied nor kept and an agent restarted before the pool redelivers claims neither it nor readiness; the next delivery — the pool's convergence redelivers the same document — tries the same units again though no file changed. A delivery is all or nothing: the document is validated whole, every file is staged beside its target before any target changes, targets are replaced in order, and a failed replacement puts back each one before it. The readiness file is removed first in every delivery, and written again last — after the state file, whose failed rename rolls the rest back, and after the units are started — when the document grants it, so a gate never opens over files from two documents. sandbox-agent itself is never held. Each source's target, origin and pin are handed to `sourceconverge`, which clones it; readiness still follows `Delivered` alone. A source's origin token is kept with the document, unlike the client key: it expires, is signed by its pool for this sandbox, and fetches nothing but this sandbox's origins. The document is kept at `/var/lib/discobox/runtime-config.json` (0600) in the same change, with the project, sandbox and pool it was applied for, and the binary reapplies it before serving, since a restart empties `/run`. It is restored only into that same sandbox and pool: the data volume travels with an export, and a document from another pool would otherwise order every delivery its new pool makes by a revision the new pool never sent. A restore that fails or does not match is logged and left for the next delivery. The client private key is delivered and never kept or answered: `/var/lib/discobox` is a data volume an export carries, so the kept document and both routes' answers leave it out (`WithoutPrivateKeys`), `client.key` in the proxy directory is its one copy on disk, and a restore reads it from there. The same holds for the agent's TLS key, which a document carries in `agent.tls` only to an agent whose bootstrap told it to serve TLS: it is written to `/etc/discobox/agent-tls` ([`agenttls`](#package-map)), and a document carrying none leaves the keypair the pool placed there before the agent started. Each bridge config also carries the pool's `address` when its bootstrap names one: discobox's own answer for the pool's private name, which the bridge dials in the name's place (`bridge.DialConfig.Address`). A document whose `proxy.edge` is set, for a pool whose bootstrap names tunnels (`wss`), is written to the edge file (`bridge.EdgeFile`, 0600) and named by every bridge (`edgePath`): the address each tunnel dials in place of the edge's name and the credential it sends (ADR 26-11-16-619 §§2–3). A running bridge reads it at each tunnel it opens, so a delivery that changes only it starts the bridge rather than restarting it, as the mTLS material does. Ordering comes before validation: an older revision is ignored and answered with the held document, the same revision with other content is a 409, and only a newer document is validated, an invalid one being a 422 (the schema leaves even `revision` to that check, so every invalid document is answered alike). The routes take the `runtime-config` scope, which is the pool's alone: `*` does not grant it, and the token that carries it is signed by the pool with the key the bootstrap names, which `SignedTokenAuthenticator` accepts for exactly that scope, naming this sandbox's pool, on any route whose required scope is `runtime-config` — today the document, the sources' states and a source's project layer, all the pool's to read — and on nothing else. Adding a route under that scope gives the pool that route. The credentials endpoint (`serveCredentials`) waits for the egress bridge config to appear rather than looking once at start, and its relay rebuilds its client when that config or the material it names changes, so a renewed certificate or a new CA is presented from the next call. Applying never waits a reader: the applied document is read without the lock a delivery holds while it starts units, so the status poll is not held up by one. |
| `agenttls` | The keypair the agent serves its API over TLS with, where its pool serves its sandboxes' agents over TLS ([ADR 26-10-29-481](../docs/adr/26-10-29-481-a-machine-sandbox-and-its-pool-reach-each-other-at-their-private-urls-over-tls-the-pools-ca-issues.md) §3): its bootstrap says which (`agentRuntime.tls`), and the agent serves TLS alone or plain HTTP alone on its one port, as its pool dials it. `Keypair` is the one its pool placed in the config volume (`/etc/discobox/agent-tls`), signed by the pool's mTLS CA for the sandbox's private name (`sandboxconfig.AgentServerName`), read for every handshake and loaded again whenever what its files hold changes — by content, since a renewal is almost always the same size and a machine's place step writes its files with the same time at every start — so a renewal the intake writes is served from the next handshake. |
| `sourceconverge` | Materializing as convergence ([ADR 0126](../docs/adr/0126-a-sandbox-does-not-share-a-host-or-a-filesystem-with-its-pool.md) §4): for each source the applied runtime-config document names with an origin, clone it onto its `target` — which a Linux box's boot has made and mounted the source on, a container's and a machine's alike ([ADR 26-11-02-023](../docs/adr/26-11-02-023-every-machine-sandbox-mounts-its-volumes-from-its-own-data-and-cache-roots.md) §1), so on Linux a missing target is refused as the box's mounts not having come up rather than cloned into; on a macOS or Windows guest, whose boot makes none, a home-relative one is made below the sandbox user's home, each directory it makes given to that user and a link on the way refused ([ADR 26-11-01-692](../docs/adr/26-11-01-692-a-skills-source-is-checked-out-under-home.md) §3) — check out the pin (on `sandbox.json`'s `refName` when it is a branch, detached otherwise), restore its dirty-workspace snapshot, set up its remotes — `origin` as the source's own remote beside the pool remote the manifest names (`poolRemote`, ADR 26-10-10-545 §6), or for a source delivered before that the pool as `origin` and the remote as `upstream` — check out its **submodules** ([ADR 26-12-01-215](../docs/adr/26-12-01-215-a-local-sources-checked-out-submodules-are-delivered-with-it-and-the-rest-are-named.md) §3, `submodules.go`): for a source in its pool's cache, each gitlink of the tree it materialized (the snapshot's when dirty) with a ref under `refs/submodules/` in its namespace is fetched from the pool into the checkout's own `refs/discobox/submodules/`, then laid out as `git submodule update --init` lays it — `git submodule init` with the branch's remote forced to `origin`, so a relative URL resolves against the source's own remote and not the pool the branch may track; a Git directory at `modules/<name>` fetched from the source's, its `core.worktree` and the working tree's `.git` file relative (written through an `os.Root`, since the agent may be root); the submodule's `origin` at the URL; its tree detached at the gitlink — and the same again inside it, at every depth; every other gitlink is left uninitialised and recorded, with why, in `.git/discobox-submodules.json` — not checked out by the client (the namespace has `refs/discobox/submodules-considered`), a remote URL (`remoteUrlSource`), not delivered (neither), or failed to check out (no name in `.gitmodules`, one that climbs out, or a fetch or checkout git refused, leaving no `.git` behind) — and write `sandboxconfig.SourceMaterializedMarker` inside its `.git`, holding the commit materialized — once. Every later pass only asserts the remote the checkout reaches its pool under (URL, default refspec, credential helper), because re-materializing would discard the sandbox's work; a `.git` carrying neither that marker nor this package's in-progress one is someone else's: one with a commit checked out and an `origin` that is a filesystem path is a checkout a pool made before it marked what it materialized, adopted as it stands — marked at what it has checked out, its `origin` asserted — and any other is refused, not reset. A materialized checkout with no HEAD for its pool remote — cloned before the pool pointed the origin's HEAD at what arrived — gets one (`remote set-head --auto`) on a later pass. git runs as the **owner of the target** (the sandbox user, resolved with its home and groups, when that is who it is), with the sandbox's own env so the clone takes the proxy route a user's git does — no chown afterwards, no `safe.directory`. The origin is asked for its refs first (`ls-remote`): one with none yet (a push not landed), or with only the submodules a client delivers ahead of the source (`pkg/sourcecache`'s `refs/submodules/`), is `waiting` and changes nothing. A clone then lands in a scratch directory of its own *inside* the target (the target can be a mount point, which a rename does not cross) — `.discobox-materializing-*`, uniquely named per attempt and carrying a marker file, so only directories the agent made are ever removed — with no checkout, and its `.git` is renamed into place only once whole, so an interrupted clone never leaves a partial `.git` that fails every retry (#30). Everything after the rename writes the tracked tree whole — `checkout --force` at the pin, `restore --worktree` from the snapshot — and never cleans, so files the target held before the clone survive the first attempt and every retry, and a retry simply goes on from the checkout. The materialized marker is written under the converger's lock and only when the current document still names the same target, origin and pin: a document that re-pins a source while an attempt runs leaves that attempt unfinished, and the next pass goes on from its checkout to the new pin. A pass runs on every delivered document and again, backing off to two minutes, while any source is `failed` or `waiting` on an origin; per-source state (`waiting`/`cloning`/`materialized`/`failed`, the commit the marker records, the error, the revision, and while cloning how far the clone has got) rides the status poll as `sourceStates`. The clone runs with `--progress` in git's own words (`LC_ALL=C`), and its stderr is parsed as it arrives: each meter (`counting` for the remote's enumerate/count/compress, `receiving`, `resolving`) updates the cloning state's progress, and only git's other lines are kept for the error, so the pool can say how far a minutes-long clone of a remote has got. The pool reads the same states on demand through `GET .../sources` (`runtime-config` scope), which it waits on while it settles a create. A materialized source is **not** the ready signal: the pool reads its project layer through `GET .../sources/{slug}/project-layer` — the source's `.discobox/settings.json`, or the `project.json` it replaces when there is none, found by `sandboxconfig.ReadSettings` and decoded by its `Settings`, answering the project layer alone and none when it sets nothing (a repository holding both kinds is a 422, and the old file alone is logged as a warning) — (`runtime-config` scope, checked before any other path test because a slug can spell one; read through an `os.Root` so a symlink cannot reach outside the checkout; 409 until materialized), settles the spec, and only then sets `Delivered` (ADR 0055). **Origin credentials** never enter the checkout: each origin that takes a token (`originToken`) is configured with `credential.<originUrl>.helper` set to an empty value (clearing any helper configured before it, so a user's `store` is never handed the token) and then this binary's `git-credential` mode, plus `useHttpPath`; the helper asks the agent over `/run/discobox/git-credential/credential.sock` for the token of the origin git names and answers it as a bearer credential (`authtype=Bearer`, `ephemeral`), so it needs git 2.46 or later: while the box's git is older (the core feature installs a newer one in the background), a source with a token about to be cloned is reported `waiting` on the sandbox (`waitingOn: sandbox`) with an error saying so, rather than failing attempts its origin would refuse; one already in place is not, since only the clone sends the token. An origin without one — a remote-URL source — gets no helper configuration at all, so the user's own helper for it stands. The socket answers any account in the sandbox: a token fetches only this sandbox's own origins, which anyone there can already do. |
| [`runcca`](../pkg/runcca) (root module) | The sandbox's runc wrapper, the agent's `runc` personality (`cmd/discobox-sandbox-agent/runc.go`): linked as `runc` ahead of the real one on containerd's and dockerd's PATH, and execing the real one as the first `runc` on that PATH that is not itself — wherever the box keeps it, Docker's `/usr/bin/runc` or Ubuntu's `/usr/sbin/runc` (`runcca.RealRunc`) — it mounts the sandbox's CA trust bundles and injects proxy-trust env into every container's OCI spec, so a user's Dockerfile or `docker run` never needs MITM awareness. Installing the bundle also *names* it — `SSL_CERT_FILE`, `NODE_EXTRA_CA_CERTS`, `REQUESTS_CA_BUNDLE`, `PIP_CERT` — because Node, Python's `ssl`, requests/certifi and pip each carry a root store of their own and ignore the system one; that comes from the mount rather than from `sandbox.json`, so a pool-side build container, which has no manifest to read, gets it too. Only where nothing has set them already, with one exception: a value naming the sandbox's loopback forwarder (`127.0.0.1:17008`) is the sandbox's own proxy env forwarded in by a tool like kind or `docker run -e HTTP_PROXY`, not a user choice, so it is retargeted at the bridge forwarder like an injected value — or dropped while that forwarder has published no address — unless the container shares the sandbox's network namespace, where it works as written (ADR 26-10-01-425). See ADR 0020, which supersedes 0015's NRI plugin — containerd invokes NRI only from its CRI path, which dockerd does not use. Handles both `runc create` (the `docker run` path, via the containerd shim) and `runc run` (the `docker build` path, via BuildKit's executor). Bundles are staged per boot by `discobox-trust-ca.service` under `/run/discobox/proxy/ca-bundles`; they cannot live beside the CA in `/etc/discobox/proxy`, which is pool-agent's read-only mount. |
| `nestedbridge` | Discovers the nested Docker daemon's bridge address and publishes it under `/run` for the bridge-facing proxy forwarder and the runc wrapper. Also enumerates this sandbox's own directly-connected IPv4 networks (`LocalSubnets`), the resolution target for `sandboxconfig.LocalSubnetsToken`. |
| `dnsstub` | The sandbox's DNS stub, run inside the sandbox's proxy bridge (`proxy-bridge --dns`, set in `discobox-proxy-bridge.service` and not in the nested-Docker instance): it reaches the pool with the same keypair as egress, and its failing is logged rather than stopping the bridge. The container is created with a link-local DNS server the pool names in `bridge.json` (`dnsListenAddress`); the stub claims that address on `lo`, drops anything for it arriving on the network the box is on — `eth+`, a container's, and `en+`, a machine's predictably named NICs ([ADR 26-10-16-423](../docs/adr/26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md) §9) — (every sandbox of a pool shares that network, so a neighbor could route it through this sandbox and be asking under this sandbox's certificate), and listens there on UDP and TCP 53, so Docker's embedded resolver hands it every name it cannot answer without the query leaving the sandbox. The nested Docker's `daemon.json` names the same address, so its containers ask the stub across its bridges, which nothing outside the sandbox reaches ([ADR 26-10-15-760](../docs/adr/26-10-15-760-nested-docker-containers-resolve-through-the-sandboxs-stub.md)). A machine whose pool asks for system DNS uses the stub as its resolver, preserving the provider's resolver for its bridges; see [Machine system DNS](#machine-system-dns). It asks the pool's `dnsServer` — a wire URL, through `bridge.Dialer` like everything else that reaches the pool, so a pool behind an edge is asked through a tunnel ([ADR 26-10-23-719](../docs/adr/26-10-23-719-a-sandbox-may-reach-its-pool-through-a-websocket-tunnel-with-its-mtls-inside.md)) — as DNS over TLS with the sandbox's client certificate, verifying the pool's — both read afresh on every dial, so a renewed certificate reaches its next connection — over at most `maxConns` connections kept open between queries — under the pool's per-sandbox admission, so a burst waits for a connection instead of being refused; trims an answer too large for a UDP client to a truncated reply; and answers SERVFAIL, without dialing, for the pool's own name, which reaches it only when the pool is off the network, and for the edge's, which it could only resolve through the pool it is trying to reach. A `bridge.json` from a pool that serves no DNS names neither field and the stub exits cleanly ([ADR 0148](../docs/adr/0148-a-sandbox-resolves-names-through-its-pool-over-mtls.md)). |
| `proxyenv` | Renders `sandbox.json`'s proxy-trust env (`Env`/`ProxyEnvs`) as a systemd `EnvironmentFile`, for `docker.service`, `nix-daemon.service` and the Xfce session (`xfce4-session@.service`) — all started by systemd, not spawned by sandbox-agent, so they inherit no container env and cannot be reached by any per-container injection. The two daemons do their own fetching (image pulls; substitutions and builds the `nix` client hands off), so their egress is the sandbox's egress; the session passes the env to everything launched from the desktop, a browser included. `NO_PROXY` is resolved once, at boot, so a network created later (the default Docker bridge, which appears when dockerd first starts) is missing from it. Harmless for the daemons, which only fetch off-box; for the desktop it means a container's bridge IP is sent to the proxy. Resolves `sandboxconfig.LocalSubnetsToken` against `nestedbridge.LocalSubnets()`, the same substitution `runcca.proxyEnv` applies for nested containers. Run at boot by `discobox-render-proxy-env.service`, ordered before both daemons, writing to `/run/discobox/proxy/proxy.env` (not `/etc/discobox`, which is pool-agent's read-only mount). |
| `discobox-ssh-proxy` | Core's system SSH client configuration (`features/core/ssh-proxy.conf`) invokes this personality. It forwards the SSH stream through the sandbox egress bridge with SOCKS5, where the pool terminates it and authenticates to the remote with the sandbox's bound keys (ADR 26-12-12-398 §5). Localhost and literal addresses on directly connected subnets dial locally, as in the HTTP bridge. On a connect to the pool it presents the sandbox's SOCKS credential (RFC 1929, `socksEgress`, from `sandboxconfig.SOCKSCredentialFile`), and only over the egress bridge's Unix socket (`sandboxconfig.SSHEgressSocket`, in a directory only the box's user enters, which the bridge makes and serves from `bridge.File.SSHSocket`), never to the loopback port, whose traffic a nested container on the box's network can capture; without the socket or the credential it connects to the port and presents nothing. The credential is the only proof the pool spends a key on: a relay of the stream (a nested container dialed directly, a hop behind `ProxyJump`, an alias into the box's subnets) opens a connect of its own without it, so the SSH config decides nothing about it (ADR 26-12-12-398 §5). It warns on stderr when no key may be used for the host and port: neither an identity the pool holds nor a raw key, whose routes the pool gives on passthrough hosts alone. The pool terminates SSH to any host that isn't passthrough and never spends a raw key, so the warning says a raw key works only for a passthrough host it is routed to (ADR 26-12-12-398 §§7, 8). The intake is the one writer of the SSH files under `/run/discobox/ssh` (`intake/ssh.go`), in each delivery and its restore: from the runtime document, `ca_known_hosts`, the pool's SSH CA as `@cert-authority *`, the first known-hosts file the config names, the route hints of the identities the pool holds (`identities.json`) and, apart, one entry for each raw key (`raw_identities.json`), and `identities.conf`: each explicitly approved raw key file in a `Match host` block for its own SSH route hosts (matched after a source alias's `HostName`), so every other destination keeps OpenSSH's default `~/.ssh/id_*` keys, which naming any `IdentityFile` would turn off; the config names no identity for the pool. The SOCKS credential is proxy material (`/etc/discobox/proxy/socks-credential`, kept in one copy as `client.key` is), owned by the box's user alone (`intake.Config.User`), so a build step or nested container reaching the pool as the box holds nothing to prove itself with; from the bootstrap's sources (`intake.Config.Sources`, ADR 26-12-12-398 §3), each SSH alias's Host block (`sources.conf`) and the host keys the client knows for them (`known_hosts`). The box holds no SSH agent. |
| `discobox-power` (`cmd/discobox-sandbox-agent/power.go`) | The agent's personality that is the in-sandbox CLI for holding the box up, putting it to sleep, and naming when to wake it ([ADR 26-10-16-337](../docs/adr/26-10-16-337-a-discobox-asks-to-sleep-and-names-when-to-wake.md) §3): `keepalive`, `sleep`, `wake`, `status`. It only writes the files `autostop` reads — each under a dot name, dated, and renamed into place; `sleep --note` with no wake writes a note for the next start into `~/.discobox/wake/.next/` — and reads them back through `autostop`'s own scans (`ReadLeases`, `ReadRequests`), so `touch` and `mv` remain the whole interface and what it shows is what the agent reads. The image's `discobox` skill is where an agent learns it. |
| `discobox-monitor` (`cmd/discobox-sandbox-agent/monitor.go`) | The agent's personality that is the in-sandbox CLI for event monitors ([ADR 26-10-31-073](../docs/adr/26-10-31-073-a-box-runs-the-monitors-its-agent-enables-and-queues-their-events-until-it-pops-them.md) §1): `list`, `show`, `enable` (by id or path; `--update` changes an enabled instance's options in place; `--queue` names the queue its events go to, and with `--update` moves it), `disable`, `status`, `logs`, `pop`, `peek` (each reads one queue, the one `--queue` names or the default), `read` (an id carries its queue: `chat/e3`), `emit` (`--queue`), `test` (`--since` starts a monitor that declares `since: true` from a past baseline). Named queues are [ADR 26-12-15-675](../docs/adr/26-12-15-675-an-instance-names-the-queue-its-events-go-to-and-a-pop-reads-one-queue.md)'s. Like `discobox-power` it only reads and writes the files [`monitors`](monitors/DESIGN.md) defines — an instance's enabled file, each queue's event files — and asks the agent nothing; the repository's monitors are found through `config.Load`'s `ExecDefaults.SourceRoot`, the derivation the agent's own discovery is rooted at, and every monitor runs there. The image's `discobox-monitor` skill is where an agent learns it. |
| `dockercache` | The sandbox's `docker` CLI wrapper, the agent's `docker` personality: linked as `docker` ahead of the real CLI on PATH, it points `docker build` at the pool-shared BuildKit builder so a build in one sandbox is reused by the others (ADR 0044). It provisions a buildx `remote` instance against the pool mediator, rewrites the build to push its result to the pool registry, then pulls the result back and applies the user's tags — `--load` would reship the whole image on every build, cached or not. Only `docker build` is rewritten; `docker buildx` and everything else is exec'd straight through, so a user who reaches for buildx directly gets buildx. |
| `rawsecrets` | The sandbox's raw secrets ([ADR 26-10-27-840](../docs/adr/26-10-27-840-a-binding-may-hand-over-the-raw-value-held-in-memory-and-watched-for-at-the-proxy.md)): values a raw binding hands the sandbox itself instead of a sentinel. **Told, then pull**: the applied runtime-config document names them, variable to `env` or `file` and never a value (`RuntimeConfig.RawSecrets`), and `Holder.SetApplied` is told that set by the delivery handler, by the start's restore of the kept document, and by the start hold below. A change to it — the first one included — asks the pool at once (`credentials.Relay.RawSecrets`, `GET sandboxconfig.RawSecretsRoute` over the agent's own mTLS link, once the relay is up); while it is not empty the pool is asked again every 10s and before a value expires, and while it is empty nothing is asked and nothing held. Only a name the set names, with the delivery it names, is kept from an answer. Each value is at `sandboxconfig.RawSecretPath(name)` — `/run/discobox/raw-secrets`, a 0700 directory and 0400 files owned by the sandbox user, each replaced by a rename — and is removed when the answer stops naming it, on a failed ask only once expired, and all of them when the agent stops. The start sweeps the directory before anything else (`Sweep`): a previous run's values are not trusted to still stand. It refuses to write unless the directory is on tmpfs or ramfs (`onMemory`), so a value never reaches a disk; it is not under `/run/discobox/secrets`, which a Docker sandbox bind-mounts from its pool's disk, and export never reaches `/run`. **A start waits for them** (`AwaitFetched`, through `execs.ManagerConfig.AwaitRawSecrets`): every exec, terminal — the primary harness launch included — and one-shot command waits until the pool has answered for the set applied, at most 30s after that set changed (`AwaitBound`), then starts without them and logs it. The status advertises `rawSecrets: true`, so the pool sends the field only to an agent that takes it. `Deliveries` says, with no value, which variables are held and how. |
| `approvalwait` | The waits for a person's answer in flight in the sandbox ([ADR 26-12-02-054](../docs/adr/26-12-02-054-a-box-idle-while-waiting-on-a-person-powers-down-as-blocked-and-the-answer-wakes-it.md) §1): `credentials` records each credential or trust request it relays answered `pending` and forgets it when it relays a settled answer, and `autostop` reads those answered pending within the last minute — a waiting client polls every 2 seconds, so a wait that ended ages out with nothing to tell it. |
| `credentials` | The in-sandbox *server* half of the agent credentials protocol (ADR 0031): a loopback endpoint on the protocol's well-known address that relays every verb of the protocol to the pool over the sandbox's own mTLS client certificate, dialed through `proxy/bridge`'s `Dialer` from the `credentialsUrl` in `bridge.json`, so the URL's scheme picks the transport exactly as it does for egress. It holds no credential and makes no authorization decision — it puts a URL in front of the sandbox and carries each call one hop out, where the certificate is the identity. What it adds is what only the box sees ([ADR 26-12-04-514](../docs/adr/26-12-04-514-a-grant-is-reported-once-the-box-can-use-it.md) §2): a use the pool reports granted, or lists as delivered, is answered `delivering` (pending delivery in `list`) until the box hands it to the processes it starts — the variable in its secret environment with the sentinel the pool publishes for it, or for a raw grant the value `rawsecrets` holds in that variable and delivery as the pool answered for the set applied now (`Holder.Holds`) — and `environment` leaves out a raw file the box does not hold yet. It only ever holds a grant back, never reports one. A pending credential or trust request records the wait in `approvalwait` for the idle stop. A settled answer ends the wait. Over the same client it asks the pool for the agent's raw secrets (`Relay.RawSecrets`), a call that is the agent's own: the loopback endpoint serves the protocol alone and never that route. The client half is the separate [`access`](../access/DESIGN.md) module, so the CLI stays liftable into another repository. |
| `agentstatus` | Computes the status a pool agent polls (ADR 0030): per-source git status and a diff stat against the manifest's base commit via bounded `git status`/`git diff --shortstat` shelling, beside it the submodules `sourceconverge` recorded leaving uninitialised that still have no `.git` (`uninitializedSubmodules`: git calls them clean, and the CLI shows such a source `partial`), and per terminal session (every terminal still on record, never one-shot execs) its exec status, attacher count, the OSC title the session's program last set, and the status that program last reported of itself over OSC 7501 (`programStatus`), both read from its shim's emulator. What the harness inside a session is doing is that report: it is never derived from hooks or screens, because that needs a per-harness hook-event mapping, and a program that knows what it is doing says so ([ADR 26-10-16-424](../docs/adr/26-10-16-424-a-terminals-status-is-what-its-program-reports-over-osc-7501.md) §3). The one thing joined on is the box's own tags, read from the meta file first in the same call: the primary session of a box tagged `needs-input` or `blocked` whose program reports `idle` or `done` is posted `blocked` with the tag as its kind (`sandboxmeta.AgentStatus`, [ADR 26-12-04-064](../docs/adr/26-12-04-064-a-box-tagged-as-waiting-whose-agent-is-idle-reports-its-agent-as-blocked.md)), so every reader downstream takes it as posted. The idle stop reads each exec's own record, never this. Computed fresh on every call, never cached. Listening ports travel in the same payload but come from `ports` instead, and the idle stop's view from `autostop`. |
| `ports` | The ports the sandbox serves: a standing watcher that reads the platform's socket table through `Scanner` (see [Observation Per Platform](#observation-per-platform)) — on Linux a netlink `sock_diag` dump of `TCP_LISTEN` sockets, which walks only the kernel's listening hash where `/proc/net/tcp` walks the host-sized established one, or `/proc/net/tcp{,6}` for good once a kernel without `INET_DIAG` (a VM box's) refuses the dump — for sockets in `TCP_LISTEN` owned by the run user's uid, and probes newly seen sockets to classify them `http`/`https`/`tcp` (ADR 0046, narrowed by ADR 26-11-11-176). Undeclared TCP ports in the kernel's ephemeral range are listed as `tcp` immediately without a probe; the scanner supplies that scan's range, floored for TCP only at the platform default's low end (32768 Linux, 49152 darwin). This skip is re-decided each scan, separately from the cached probe result, so declarations and range changes apply to existing sockets. Other TCP ports are probed immediately, with one repeat on the first scan at least three seconds after a silent `tcp` result; application reply bytes or bytes from a failed TLS handshake exclude that repeat; a successful TLS handshake alone does not. The silent completion time and repeat state share the probe's socket/declaration key and are discarded with it. Discobox's own listeners — sandbox-agent, the credentials endpoint, the forwarders the pool stages bridge configs for, and the desktop stack's listeners behind its viewer (`desktop.InternalTCPPorts`, which skip its access token) — are excluded by port and never reported or probed (`ExcludeTCPPorts`), since the uid filter misses them when the sandbox user is root and a probe of a forwarder would leave the sandbox. The same scan lists that uid's unconnected UDP sockets outside the kernel's ephemeral range — where a client's socket lands when it binds nothing; on Linux `/proc/net/udp{,6}` and `ip_local_port_range`, on darwin `lsof` and the `net.inet.ip.portrange` sysctls, and reports each as `udp` without probing it: there is no question a datagram can safely ask ([ADR 0109](../docs/adr/0109-a-bound-udp-port-is-listed-and-forwarded-as-datagrams.md)). A port is keyed by number *and* transport, so a TCP 53 and a UDP 53 are two entries, and `protocol: udp` on the wire is what says which one is UDP. It has a second input — the ports `services` declarations name, folded into the same snapshot and marked `declared`, for the sockets the uid filter cannot see because root holds them ([ADR 0076](../docs/adr/0076-a-service-may-declare-a-port-discovery-cannot-see.md)). The only status component that is a cached snapshot rather than computed per request, because classifying a port means connecting to a user's process. The table is rescanned every 500 ms on Linux and every 5 s on darwin, whose scan is an `lsof` process (`platformInterval`). The snapshot is read live, with `GET .../status?only=ports`, and a change of it does not wake the pool, which reports no ports ([ADR 26-12-31-025](../docs/adr/26-12-31-025-a-sandboxs-periodic-reports-live-in-tables-of-their-own.md) §6). A declaration may also state what its port speaks, and then it is believed rather than measured ([ADR 26-09-05-409](../docs/adr/26-09-05-409-an-image-declares-services-in-the-format-a-repository-does.md)) — not an optimization: classifying a port means connecting to it, and connecting to a socket-activated port is what starts the service behind it, so probing the desktop's 6900 would boot an X server, a window manager and a VNC server in every sandbox on a timer. The declaration's id and display name also reach the snapshot as `serviceId`/`serviceName` — the pair the exec metadata carries, for the same reason — so a client recognizes `ai.discobox.desktop` and draws it as a Desktop link rather than as an HTTP port on 6900. |
| `meta` | The sandbox's meta file, `~/.discobox/meta.json` in the run user's home — its name, description and tags, each optional, and their system of record ([ADR 0136](../docs/adr/0136-a-sandboxs-meta-lives-in-the-sandbox-and-the-server-caches-it.md), [ADR 26-10-12-026](../docs/adr/26-10-12-026-a-sandboxs-name-is-meta-and-renaming-it-is-a-meta-write.md) for the name). Read fresh on every status call and reported as `meta` (or `metaError`, never empty meta, when it does not read); `PATCH .../meta` applies a change with a read-change-rename under a lock and answers with the result, refusing a file that is already invalid (409) rather than overwriting it. The file and any directory made for it are given to the run user, resolved through the exec manager. At startup the create-time name, description and tags in `sandbox.json` seed the file when there is none, before the harness starts ([ADR 26-11-16-207](../docs/adr/26-11-16-207-a-box-is-named-at-creation-by-seeding-its-meta-name.md) for the name). |
| `files` | The files API ([ADR 26-10-22-499](../docs/adr/26-10-22-499-a-discobox-has-a-files-api-that-acts-as-its-user.md)): stat, list, read (a byte range), write, mkdir, remove, move and copy under `.../files/`, gated by `files:read` (stat, list, read) and `files:write` (the rest), scopes of their own told by the whole route (`filesRoute`), so an exec named `files` is still an exec. Every operation acts as the discobox's default user, resolved as an exec that names nobody is (`execs.Manager.ResolveUser`), and a relative path or a leading `~` is that user's home; there is no user field, since root is exec's. On Linux the agent, root, does each operation in a helper process — this binary's `files-helper` — started with the user's credential (`execs.AgentSysProcAttr`), so the kernel refuses what the user may not touch and no check races the path it checked; off Linux the agent is the one account (ADR 0145 §5) and does it itself (`service_linux.go`, `service_other.go`). The helper takes the request as a line of JSON on stdin, a write's content after it in length-prefixed frames ended by an empty one — so content cut short is told from whole content, and not written — and answers a line of JSON, a read's content streaming after it. A write lands whole or not at all: it is written beside the file and renamed over it (linked, for a write that must create), keeps an existing file's permissions, and goes through a link to what it points to. A version tag (mtime, size and inode) lets a write replace only what was read. A replacing move clears its destination and renames again only when the rename was refused for what is there (`inTheWay`), never for anything else; on Windows the two are one error code, so it replaces a file only. The handler (`server/files.go`) holds the idle stop off for a write, and not for a stat, a listing or a read, which are never activity. A refused write that had to create answers 412, as an `If-None-Match` does, not 409, which is also every refusal on the way to the discobox. |
| `autostop` | The sandbox's idle stop, sleep and wake ([ADR 0108](../docs/adr/0108-a-sandbox-stops-itself-when-its-terminals-go-quiet.md), [ADR 26-10-16-337](../docs/adr/26-10-16-337-a-discobox-asks-to-sleep-and-names-when-to-wake.md)): a standing loop that, until the pool hands the sandbox's power to the control plane, powers the sandbox off — on Linux by starting `poweroff.target` (non-blocking, `replace-irreversibly`) — once nothing has happened in the sandbox for the idle timeout — the pool's, from its provider instance's pool policy, delivered in the runtime-config document and set on the running policy when it is (`SetIdleTimeout`), 30 minutes when unset. Activity is the latest of each exec's screen *change* (its text or title, [ADR 0124](../docs/adr/0124-a-terminal-is-active-while-what-it-shows-changes.md)) — or, for an exec whose program reports a live status over OSC 7501, that status in its place: `working` is activity for as long as it lasts, `idle` and `blocked` on a person are idle from the report that said so, and a kept `done` or `error` result leaves the screen to count again, since whatever runs next reports nothing ([ADR 26-10-16-424](../docs/adr/26-10-16-424-a-terminals-status-is-what-its-program-reports-over-osc-7501.md) §4) — attachers and last access (detach included), all reported by its shim; every client connection this process serves — exec attaches, one-shot attaches, and TCP tunnels — and every files API write, held through `Policy.Hold` for as long as it is open, its leaving recorded as activity (a files API stat, listing or read is not held: reading is never activity); the mtimes of keepalive leases, any regular file in the sticky `/run/discobox/keepalive`, a future mtime included; and the agent's own start, or its last thaw from a suspend (`Resumed`: the wall clock runs on through a freeze). Exec activity and leases are re-read on every evaluation. Sleep reads the primary identity through `terminal.Service.PrimaryProgramStatus` and the current shim report through `execs.Manager.ProgramStatus`; unlike display-oriented list/get, this read preserves failures so they cannot masquerade as an absent report. Kept besides are the open connections and the latest non-lease activity ever seen, because an exec that ends takes its shim's record of access with it; leases are never remembered, so removing one releases it. It does not call the pool: the container exiting is the whole signal, reported `stopped` like any other exit, and the pool agent's auto-start latch brings it back (ADR 0017 §§10, 12). Once the runtime-config document sets `agent.controlPlanePower` (`SetControlPlanePower`) — which the pool sends only to an agent whose status advertised `autostop.controlPlanePower`, because an older agent refuses a whole delivery over an unknown field — it powers nothing off and only reports: `idle` when the timeout has passed, an eligible `sleep` (any regular non-dot file in the sticky `/run/discobox/sleep`, gated by [ADR 26-11-04-746](../docs/adr/26-11-04-746-a-sleep-request-has-a-fifteen-second-grace.md): 15 seconds from the latest request mtime, then deferral while the primary reports effective OSC 7501 `working` or its shim cannot be read, up to two minutes from that mtime; pending sleep suppresses idle shutdown), `primaryExitedAt` while the primary terminal's latest run has ended ([ADR 26-11-16-372](../docs/adr/26-11-16-372-a-sandbox-powers-down-when-its-primary-terminals-shell-exits.md): its login shell, not the harness typed into it; read through `terminal.Service.CurrentPrimary`, which never revives; only a run that started and is of this boot (`execs.Exec.CurrentBoot`, set when the record was read from its tmpfs runtime file), so a failed launch or an earlier boot's run never counts; confirmed as reason `exit` only if that run is still over, whatever else is attached, held or pending, and before control-plane power it is a power-off at the next tick, ahead of a sleep), `blocked` beside `idle` when the idle sandbox is waiting on a person — its primary's program reports `blocked`, or a credential or trust request's answer was relayed `pending` within the last minute (`approvalwait`) — confirmed as reason `blocked` only if idle and still waiting now, with an `idle` confirmation refused while it is, and leaving `~/.discobox/wake/.next/blocked` naming each wait and its resume command ([ADR 26-12-02-054](../docs/adr/26-12-02-054-a-box-idle-while-waiting-on-a-person-powers-down-as-blocked-and-the-answer-wakes-it.md)), and `wakeAt`, the earliest future wake (any non-dot file in `~/.discobox/wake`, its mtime the time; a note for the next start, any non-dot file in `~/.discobox/wake/.next/`, is no wake and asks for no start, [ADR 26-11-17-583](../docs/adr/26-11-17-583-a-sleep-may-leave-a-note-for-the-next-start.md)). The control plane then asks the pool to power the sandbox down, and the pool, under its power lock, calls `POST .../autostop/confirm` with a pool-signed token of the pool-only `autostop-confirm` scope; `Confirm` re-evaluates idle now, or rechecks sleep eligibility against the current request files and live primary status, then consumes every pending sleep request (so a frozen sandbox does not resume into another sleep), and answers with the earliest pending wake — a due one no boot has handed over first — its time rounded up to the whole second, the precision every hop to the control plane keeps (the generated clients, a pool agent of any release, the store), because a start before the file's time would leave the wake pending for the next confirmation to undo that sleep with (it covers truncation; a sandbox clock behind the control plane's is covered by the start naming its wake, below). Before control-plane power a sleep request is honored the one way the sandbox can, a power-off after the same eligibility check. At boot, before the primary is ensured, `TakeDueWakes` moves the wakes that fell due, and the notes for the next start, into `~/.discobox/wake/.done/` (a note whose name a wake moved in the same pass took gets the first free `<name>.<n>`) and the `terminal` service hands their paths to the primary's next launch as `DISCOBOX_WAKE` (given back if that launch fails); a boot is the only place a wake is handed over, and `/run/discobox/wakes-handed-over` keeps an agent restarting within the boot from taking them again. A sandbox the pool froze (a sleep on a Docker pool or on a machine pool whose driver can freeze, [ADR 26-11-21-395](../docs/adr/26-11-21-395-a-machine-pool-freezes-a-sleeping-sandbox-where-its-driver-can-and-stops-it-where-it-cannot.md), or a suspend) boots nothing when it thaws: the pool calls `POST .../autostop/resumed` on the same pool-only scope, and `Resumed` moves the wakes now due, and the notes for the next start, into `.done/` whatever the marker says, so the wake that thawed it is not returned by its next confirmation ([ADR 26-10-16-420](../docs/adr/26-10-16-420-a-docker-pool-freezes-a-sleeping-sandbox-and-a-person-can-suspend-one.md) §4); the frozen harness is not relaunched and gets no `DISCOBOX_WAKE`. A start the control plane made for a wake names that wake's time, as it judged it due, so a pool or guest clock running behind the control plane's does not leave it pending to undo the next sleep ([ADR 26-12-05-903](../docs/adr/26-12-05-903-a-start-made-for-a-wake-names-it-and-the-sandbox-sets-it-aside-whatever-its-clock-says.md)): a thaw's `resumed` body carries `wakeAt`, and `Resumed` sets aside what is due by the later of it and its own clock; a boot's pool calls `POST .../autostop/woken` with `wakeAt` once the agent answers, and `Woken` takes every wake still pending that is due by it, which joins the boot's handover while no launch of the primary has taken it (`terminal.Service.HandWake` answers whether it did) and otherwise moves on into `.next/` as notes for the next start, under the first free `<name>.<n>` where a note already has its name. `/run/discobox/control-plane-power` exists while the control plane holds the power, for `discobox-power` to warn when nothing will act on a wake. Its view rides the status payload as `autostop`. |
| [`desktop`](desktop/DESIGN.md) | The sandbox's desktop as a page: the branded viewer on `127.0.0.1:6900` that embeds noVNC, behind an access token the agent makes at its start each boot and the service listing reports on the desktop's declaration, sizes the X screen to the browser window, and records what a person draws on that desktop where the agent in the same sandbox can read it. It joins the socket-activated desktop stack rather than replacing any of it — `xvfb.service` pulls it up as a companion beside `xfce4-session@<user>.service`, and `/websockify` reverse-proxies the existing 6080 socket so the whole desktop is one port to forward. Size follows the window continuously through `POST /api/display` (server-side, not by reconnecting, because x11vnc's `-xrandr resize` pushes the change to a live client); scale does not. Scale is an integer settled once per session — at boot from what `scale.env` remembers, 2× when it remembers nothing, and afterwards only when a viewer reports its screen or a person picks one — and the unit is `Type=notify` with `xfce4-session@.service` ordered after it, because readiness here means "the scale is settled": `GDK_SCALE` is read once per process, so a session started before the scale is known draws its panel and window manager at the wrong one, and changing it afterwards means restarting that session. Density is written to xfconf's `xsettings` channel rather than with `xrdb`, because `xfsettingsd` owns that value and publishes it to both XSETTINGS and the resource database; reaching xfconf from a separate unit is why the desktop shares `discobox-session-bus.service`, the sandbox user's socket-activated session bus on a fixed path, which every sandbox terminal is also given so that no D-Bus client autolaunches one through `:0` (ADR 26-09-25-146). Annotations land in `~/.discobox/desktop-feedback/feedback.md` — the Markdown *is* the store, appended to and parsed tolerantly, because an agent's reply to a note, written into that file, must not also have to be written into a sidecar index it does not know about. Ticking a note done is the viewer's, never the agent's. |
| `resources` | `Sampler`, one per platform: the sandbox-wide cumulative usage the status endpoint reports (`usage.go`; see [Resource Reporting](#resource-reporting)), and an exec's opaque resource snapshot (`collector.go` — cgroup/procfs on Linux). |
| `oomwatch` | The kernel's out-of-memory kills in the sandbox ([ADR 26-12-01-242](../docs/adr/26-12-01-242-an-out-of-memory-kill-in-a-box-is-recorded-by-its-sandbox-agent-and-reported-as-the-boxs-state.md) §2), reported as the status's `oomKills`. The count is the sum of `oom_kill` in `memory.events` over the top-level groups under the box's cgroup root (hierarchical, so every process in the box); the root is the group of the box's init above its `init.scope`, so a box sharing its host's cgroup namespace counts only its own, and a group whose read fails while it is still there keeps its last count, so its next read counts no kill twice (one removed since it was listed is forgotten). The terminal is the exec unit (`execs.IsExecUnit`, under `execs.UnitSlice`) whose own counter rose, each unit's file watched (inotify) because a collected unit takes its counter with it; a unit's rise and the sum's may be read in either order. The process and the limit are the kernel log's `oom-kill:` line, read from `/dev/kmsg` from when the agent starts (an older line may be another boot's, and its clock cannot be compared with the box's); a box with no log (a Windows guest, a container not given `/dev/kmsg`) says so once and names no kill, and any other failure to open or read it is retried, backing off to a minute, for as long as the agent runs. Only facility-0 records, the kernel's own, are read, and in a container a line counts only when it names an exec unit whose own counter rose with it: the log is the pool VM's, and another box's root can write to it or name a group of its own after this box's unit. A machine (`boxcgroup.IsMachine`) reads its own kernel's lines. The limit is the box's for a machine running out of memory, for a container's own limit (`oom_memcg` its root) and for the workload's cap (`oom_memcg` the box's `system.slice`, sized as the cap `workload.Apply` set, [ADR 26-12-12-200](../docs/adr/26-12-12-200-a-box-caps-its-workload-below-its-memory-and-keeps-a-reserve-for-its-sandbox-agent.md) §5), the host's for a container where it runs ran out, and none for any other group's limit inside the box. The record is kept in `/run/discobox/oom-kills.json`: an agent restart keeps it, a new boot of the box starts with none. Its change signal wakes the pool's status wait. darwin has no watcher. |
| `workload` | The box's memory split ([ADR 26-12-12-200](../docs/adr/26-12-12-200-a-box-caps-its-workload-below-its-memory-and-keeps-a-reserve-for-its-sandbox-agent.md)): `system.slice` is the workload, capped at the agent's start (`Apply`, runtime properties over D-Bus) at the box's memory less a reserve, with no swap; the agent, dbus and journald run in `discobox.slice` outside it, and rex-server in `discobox-terminals.slice` under half the reserve. See [The workload and the agent's reserve](#the-workload-and-the-agents-reserve). |
| `boxcgroup` | Where the box is in the cgroup tree and what memory it runs in, read one way for `resources`, `oomwatch` and `workload`: `IsMachine`, `BoxCgroupRoot` (the group of the box's init, above its `init.scope`) and `MemTotalBytes`. |
| `statuswait` | The version behind `GET .../status/wait` (`status:read`): each part of the status that wakes the pool keeps a `Signal` — a per-process epoch and a change count — and `Wait` joins them into one opaque version, answering at once unless the caller names the current one, which is held until any signal moves or 25 s pass. Two parts do: provisioning (`provision.Tracker.Changes`), which moves when the document's state, its readiness or a feature's state does, never a step ([ADR 26-11-11-560](../docs/adr/26-11-11-560-reprovision-reruns-a-running-boxs-failed-features-in-place.md) §6), and with a running step's progress at most once per `provision.ProgressSpacing`, 5 s ([ADR 26-11-24-336](../docs/adr/26-11-24-336-a-provisioning-step-reports-its-progress-and-the-agent-counts-what-the-box-receives.md) §5); and out-of-memory kills (`oomwatch.Watcher.Changes`), which move when a kill is recorded or learns its process ([ADR 26-12-01-242](../docs/adr/26-12-01-242-an-out-of-memory-kill-in-a-box-is-recorded-by-its-sandbox-agent-and-reported-as-the-boxs-state.md) §3). The response field is still `portsVersion`, so a pool and an agent upgraded apart read each other. |
| `store` | Sandbox-local SQLite/GORM audit log, exec records and observed state snapshots, retained resource blobs, harness hook events (what `discobox admin audit hooks` reads), each under the name its harness used and the canonical name for it when Claude Code has one (ADR 0146), filled for rows written before the column by a backfill on open, and exec events, both readable across terminals and execs with a `since` bound and forward order for a follower and an `until` bound for a reader paging back, the primary-terminal launched marker (`AgentState`), and compressed exec/terminal transcript chunks (see ADR 0028). `ExecSignal` is closed by a write that changes an exec's recorded state — an observation that differs from the stored one, an event, a deleted record — and never by an observation that finds the exec as it was, which every listing makes. Such an observation writes nothing either, so `ExecState.ObservedAt` is when the state last changed. The agent is the only process that writes `exec_records` and `exec_states`, so the store keeps both in memory, loaded on first use, and reads of them never scan the tables. An exec's history is pruned (`execs`' `Manager.Prune`; see [Exec history](#exec-history)). `gormdb` sets `journal_size_limit` on every connection, so a checkpoint that resets the WAL also truncates it. The agent alone gives the file back its freed pages (`KeepReclaimed`, ADR 26-12-21-349 §4): once as it starts, before it serves, and in the background after each exec's transcript is deleted and after a prune of old rows ([Exec history](#exec-history)). The first start on a store from before converts the file with one `VACUUM`. The pass at the start is told to stop after 2 minutes, which a `VACUUM` already copying its result back ignores. A conversion that fails or is stopped waits for the next start, and never runs while the agent serves. An exec's shim and a rex launcher open the same store and never do either, since the agent writes it beside them. |
| `image.json` | The platform's manifest layer, which the server composes under every harness bundle's own (ADR 26-10-16-423 §2), baked into the platform bundle as the `io.discobox.image.v1.10-platform` label (every build of it takes `IMAGE_LAYER_METADATA`, the watcher's included): the env and PATH (including `DISPLAY` and the session bus's `DBUS_SESSION_BUS_ADDRESS`, which go together — see [`desktop`](desktop/DESIGN.md#one-session-bus)), the data/cache volumes `boot` wires, the `additionalGroups` the sandbox user joins (`brew`, `docker`, `kvm`, and `systemd-journal`, so a Discobox server run inside a sandbox can read its Docker daemon's journal for `pool logs`), and seed harness files. A group grant on a host device such as `/dev/kvm` lands only where the image's GID for that group matches the host's; the sandbox base image pins `kvm` at 992 for that reason (see `REVIEW.md`). |
| `image.darwin.json` | The platform's manifest layer on the platform bundle's darwin entry ([ADR 26-11-11-963](../docs/adr/26-11-11-963-one-vm-provider-type-every-pool-runs-a-linux-pool-agent-in-a-machine-its-driver-makes.md) §9), passed as `DARWIN_IMAGE_LAYER_METADATA` by every build that includes darwin: a macOS sandbox's env and PATH (Homebrew at `/opt/homebrew`, nix's profiles, the same home-relative tool directories and placeholders as Linux's), and no volumes, groups, desktop or nested Docker, which a macOS sandbox lacks and its manifest declares absent by leaving out ([ADR 0145](../docs/adr/0145-a-sandbox-declares-its-platform-and-a-non-linux-one-is-a-vm-template.md) §§3, 7). It names no account or shell: the macOS sandbox's, which its manifest gains where it is composed. |
| `bundlestore` | The box's content store ([ADR 26-10-16-423](../docs/adr/26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md) §7), `/opt/discobox/bundles` on the root filesystem (layout: root [`agentlayer`](../pkg/agentlayer)): given the pins its pool placed, it fetches each pin's manifest and only the layers it lacks from `assets.discobox.internal`, every pin's layers at once (at most eight together, each once however many pins share it: a cold pool answers each layer with an upstream round trip, and a bundle is dozens of small layers), checks every manifest and blob against its digest before it reads or extracts it, extracts each layer once (`layers/<hex>`, whole once its `.complete` marker is written, so a placement cut short is fetched again), composes each bundle's tree side by side from hard links (`trees/<hex>`, two layers holding one file refused, whole once its `.json` is written), syncing each layer and tree and its rename before the marker that vouches for it, and links each bundle by its name at `by-name/<name>` (`agentlayer.BundleTree`), recording the names in the pins' order (`state.json`, read back by `Trees`), which is the order provisioning loads them in; a bundle no longer pinned loses its link. It keeps the trees the current and previous pins name and removes every layer no kept tree uses but the agent's (`/opt/discobox/current`). A sandbox's store fetches through the environment's proxy (`HTTPFetcher`), trusting the CA `SSL_CERT_FILE` names as read at each fetch, since the runtime config delivers it after boot. Boot retries transient network, HTTP 408/429 and upstream 5xx failures until recovery or cancellation, with exponential backoff capped at 30 seconds. Invalid pins, HTTP authorization or missing-content responses, digest/content errors and local filesystem failures remain terminal, and so does a `CONNECT` the sandbox's bridge answers marked as the pool's edge refusing the box's credential (`bridge.EdgeRefusedHeader`, `ErrEdgeRefused`, ADR 26-12-01-339 §2): it fails provisioning with that reason at once, and the automatic reprovision fetches again once the box's next runtime-config document carries the credential the server places in its stead. Missing pool cache entries are fetched on demand by the pool; a pool's reads what its maker placed in the box instead (`PlacedFetcher`, `agentlayer.PlacedBlob`), checked against its digests the same way. |
| `Dockerfile` | The **platform bundle** (`discobox-platform`, [ADR 26-10-16-423](../docs/adr/26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md) §7), its `platform` stage and the `FROM scratch` stages it picks between: every `features` tree under `/features/<name>/`, each `COPY --link` and stablest first so an edit to one feature moves one layer and a box fetches only what moved, carrying no whiteout, and the platform layer label. One index, an entry per platform: Linux on amd64 and arm64, and darwin on arm64 ([ADR 26-11-11-963](../docs/adr/26-11-11-963-one-vm-provider-type-every-pool-runs-a-linux-pool-agent-in-a-machine-its-driver-makes.md) §9), each picked by `FROM platform-${TARGETOS}`: `platform-features` is every feature but the desktop and nested Docker, `platform-linux` adds those two and labels `image.json`, and `platform-darwin` labels `image.darwin.json`. The release builds every entry (`SANDBOX_BUNDLE_PLATFORMS`), the agent bundle's too; a development build, its own Linux platform alone; `task test:darwin-bundles` builds them as the release does and serves them through the asset service's tests. The stages before it build what it carries: the binaries (`discobox-access`, `discobox-review`, the `discobox` CLI) are copied into their features' directories. A release passes `DISCOBOX_VERSION`, which stamps the in-box CLI with the release so `discobox --version` in a box names it; its layer therefore differs between every release and main build, even from one commit, and is the only one that does. The **agent bundle** (`discobox-agent`, [ADR 26-10-24-953](../docs/adr/26-10-24-953-every-box-is-provisioned-from-an-ordered-list-of-bundles-and-a-pool-is-a-box.md) §2) is the `agent` stage: `FROM scratch`, the agent alone in one layer, which whoever makes a box places in it before the box applies its bundles (`agentlayer.ExtractAgent` refuses anything else), and one label, `io.discobox.agent.v1.sandbox-config`, listing the `sandbox.json` `apiVersion` values the agent reads (`sandboxconfig.ReadAPIVersions`, held equal by a test), from which the pool chooses the one it writes ([ADR 26-11-24-519](../docs/adr/26-11-24-519-an-agent-bundle-declares-the-sandbox-json-versions-it-reads-and-the-pool-writes-one-it-reads.md)); the platform carries no agent, and core links the placed one. Nothing here is an image a box runs: every box is its provider's image — on the Docker driver, the [sandbox base image](../server/providers/dockerworker/sandbox-image/Dockerfile) that supplies Ubuntu resolute, Docker, and the trimmed systemd unit set — and the agent provisions the platform onto it at boot (§§3, 10). Harness bundles live in their owning `harness/<type>` folders. |
| `features` | The platform's features ([ADR 26-10-16-423](../docs/adr/26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md) §4): `core` and one directory per feature, each a `provision.yaml` and the files its steps name ([`provision`](provision/DESIGN.md)). Every file the image installs is a step of the feature it belongs to, and the build copies in what lives elsewhere in the repository: the brand directory into `desktop`, and the `discobox-access` skill into `core`. |
| `features/desktop` | Everything that makes the sandbox's Xfce desktop *the brand's* desktop: the xfconf channel defaults that replace Debian's (theme, backdrop, one workspace, no compositing), the single bottom panel that replaces its two, the `wallpaper.svg` the backdrop is rendered from, and `brand-theme`, which derives the GTK and xfwm4 theme at image build — including one pre-scaled decoration variant per desktop scale, because xfwm4 scales no custom theme and would otherwise wear 1x title bars on a 2x desktop. The theme is **derived, not authored**: Debian's Greybird-dark is a complete maintained dark theme whose only problem is that it is Ubuntu blue, and hand-writing ten thousand lines of GTK3 CSS to replace it is not work this repository wants to own. `brand-theme` puts every color in it through one hue transform — near-greys tinted toward the brand's purple-black, the blue accent moved onto the brand purple, **everything else left alone**, because Greybird's red, orange and green are its error, warning and success colors and a blanket recolor erases the one distinction they exist to make. Lightness is preserved throughout, so every contrast ratio the theme was built with survives. The window decorations are pinned by hand instead, because they are the one part of another program's window that is ours to draw: a focused window is outlined in the mark's purple and an unfocused one in the line color, the same treatment the viewer gives the desktop it frames. Being a transform rather than a color list is what lets it survive Debian shipping a new Greybird. |
| `features/nix/nix-seed` | Puts a nix store back at `/nix`, on first use (ADR 0075). In a snapshot build, the `nix` feature installs nix and then moves the whole store to `/usr/local/lib/discobox/nix`, leaving `/nix` empty so the pool-shared cache volume can bind over it without hiding the snapshot's content. A booted box — every box its pool delivers the platform to, which provisions at first boot ([ADR 26-10-16-423](../docs/adr/26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md) §7) — already has that volume at `/nix`, so `install-nix.sh` installs in a mount namespace of its own with an empty directory bound over `/nix` and makes that directory the seed: the same seed, which this unit then merges into the shared cache like any other, and the cache is never written by the install. The base layer in `sandbox-agent/image.json` declares `/nix` as `cache`, and a cache path is always a plain bind, so a populated `/nix` would simply vanish behind the volume. Run as a oneshot unit that `nix-daemon.service` requires; nix-daemon is socket-activated, so a sandbox that never touches nix never copies a byte. Socket activation needs a `nix-daemon.socket.d` drop-in to survive that empty `/nix`: both vendored units guard on `ConditionPathIsReadWrite=/nix/var/nix/daemon-socket`, so with the store moved aside the socket is skipped at boot and never created — the client's symptom is `cannot connect to socket at '/nix/var/nix/daemon-socket/socket'`, not a failed unit. The drop-in resets the condition; systemd creates the socket's parent directories itself, so binding on an empty `/nix` costs a mkdir and nothing more. In a sandbox the directory is not the shared `/nix`'s: `image.json` declares `/nix/var/nix/daemon-socket` a per-sandbox data volume, because the socket is an address — on a shared directory one path names one listener for the whole pool ([ADR 26-10-14-129](../docs/adr/26-10-14-129-a-discobox-keeps-its-own-nix-daemon-socket.md), which also records why the socket keeps its default path rather than moving under `/run`). `boot`'s `Wire` (`discobox-wire.service`) wires it before `sockets.target`: a plain bind on a fresh pool cache, and an overlay on one whose shared `daemon-socket` still holds an older image's `socket` — the target is non-empty, so the usual overlay rule applies, the box's socket lands in its upper layer, and the shared copy stays masked. Whichever the box's first boot chose, its later boots keep (the recorded layout, under volume wiring below). Either way systemd unlinks the name it finds there, the last boot's or the shared one, before binding. Nothing is seeded into it. Two scopes with separate guards: store and `db` go to the pool cache under a `flock` on the cache filesystem, while `profiles` and `gcroots` are per-sandbox data volumes mounted inside `/nix` and seeded per sandbox — they are keyed by username, and every sandbox in a pool shares the store — `/nix` is the one cache path that declares `"scope": "shared"` (ADR 0094) — so sharing them would let one sandbox's `nix profile install` rewrite another's default profile. Each stamp lists the seed stores merged into its scope, one id per line, appended only after that copy finishes (ADR 0085): an interrupted copy is redone rather than trusted, and a cache seeded by an older image build is re-seeded rather than believed — a boolean stamp would let a rebuilt image hand a sandbox a default profile whose generation link points into a store the pool cache never received. A cache that already holds a database takes the merge path: store paths only, then `nix-store --load-db`, because the pool's `db.sqlite` records everything its sandboxes have built since and a file copy would discard it. The build writes what only it knows beside the seed and never inside it — `/usr/local/lib/discobox/nix-seed.env` (the store's id, a hash of its own content hashes, and the `/nix` path of the `nix-store` binary it delivers) and `nix-db.dump`. The unit is a `Type=oneshot` that does not remain active, so a shim's `systemctl start` re-runs it; an up-to-date run is two file reads under the lock. In-sandbox `nix-collect-garbage` is unsupported: `temproots` are named by pid and each sandbox has its own PID namespace, and per-sandbox gcroots hide each other's live roots. |
| `features/nix/nix-shim` | Installed as `nix`, `nix-shell`, `nix-build`, `nix-env`, `nix-store` and `devenv` on `/usr/local/bin`, it starts `discobox-nix-seed.service` and then execs the real binary. Socket activation alone cannot trigger the seed: the client binaries live in the store too, so before the first seed there is nothing to run and nothing ever reaches the daemon socket. It disarms itself — PATH puts the store's own bin directories ahead of `/usr/local/bin`, so the shim is reachable only while those are empty. Same injection point `dockercache` uses, for the same reason. |
| `features/core/harness-run` | Core's `discobox-harness-run` (`harness.RunCommand`), the convention every harness conforms to (ADR 0086 §3): a harness terminal types `discobox-harness-run [--resume]` into its login shell, with nothing after it (ADR 26-12-01-209 §2). A harness bundle's feature overwrites it; this copy runs no agent and says so, leaving the user at the shell. |
| `features/core/harness-prompt` | Core's `discobox-harness-prompt`, how a harness's wrapper reads the box's prompt from the file `DISCOBOX_PROMPT_FILE` names (ADR 26-12-01-209 §3): the prompt when it fits in one argument, else nothing and status 3; with `--message`, a pointer asking the agent to read the file in its place. The 100,000-byte limit, under `MAX_ARG_STRLEN` with room for a flag in front, is defined here and nowhere else. Tested by `featurescripts`. |
| `features/core/discobox-shell` | Installed as `/usr/local/bin/discobox-shell`: the launcher `execs.PreferredShellCommand` runs for a shell a client asked for by name (ADR 0138). Takes `PREFERRED FALLBACK ARG...`; looks for the preferred path, else its basename on PATH, in a subshell that has sourced `/etc/profile` (so `sandbox-direnv.sh` has exported the starting directory's `.envrc`), and `exec`s what it found with `SHELL` set to it, else the fallback, after setting the terminal title to that shell's name. zsh, nu and any other shell that reads no `/etc/profile` start with the loaded environment; the fallback and any shell that reads `/etc/profile` itself (bash, sh, dash, ksh, mksh) start from the one the launcher was given, because a second profile run resets PATH and direnv, seeing the `.envrc` already loaded, would not restore it. |
| `features/shells-editors`, `features/direnv` | What makes zsh and nu (ADR 0138) as usable on first start as bash. `zsh-newuser` is installed as `/usr/share/zsh/scripts/newuser`, the site-wide script zsh's newuser module prefers to its own: for a user with no zsh startup files it seeds Debian's `newuser.zshrc.recommended` instead of starting the `zsh-newuser-install` questionnaire. `nushell-direnv.nu` is nu's direnv pre-prompt hook, in `/usr/local/share/nushell/vendor/autoload`. zsh is a Debian package; nu is the pinned upstream static musl build, per-architecture checksums in the `shells-editors` feature's `download` step. |
| `features/desktop/services` | The image's own service declarations, installed at `/usr/local/share/discobox/services` for `services` to read: `10-desktop.yaml` declares `ai.discobox.desktop` on 6900 with `protocol: http` and nothing to run (a `.yaml` service starts never), because `discobox-desktop.socket` already serves it. |
| `features/review/tools`, `features/shells-editors/tools` | The image's own tool declarations, installed at `/usr/local/share/discobox/tools`: `10-diff.yaml` runs `discobox-review` and `20-fresh.sh` records fresh's workspace trust and runs `fresh`, whose carried files' defaults sit beside it under `fresh/`. The agent only lists them — with the primary source's `.discobox/tools` — at `GET .../tools` (`server/tools.go`), re-read per request; which tools exist and run is the client's merge ([ADR 0125](../docs/adr/0125-tools-are-declared-in-files-the-way-services-are.md)). |
| `features/rex` | rex-server, in the Linux entry alone and off unless a box's `features` turn it on ([ADR 26-12-08-817](../docs/adr/26-12-08-817-rex-server-runs-every-terminal-and-exec-in-a-box-and-the-sandbox-agent-keeps-its-api-over-it.md) §§2, 8, [ADR 26-12-13-257](../docs/adr/26-12-13-257-the-rex-feature-is-off-until-a-box-turns-it-on.md)). The bundle carries no rex: `download-rex.sh` fetches rex's public installer and `install-rex.sh` runs it; it takes the newest stable release as an apt package, unpinned. `discobox-rex-user.service` runs it as the box's run user, in `discobox-terminals.slice` outside the workload's cap, on `/run/discobox/rex/server.sock` (mode 0600) with its state in `/var/lib/discobox/rex-user`. The feature installs the unit and starts nothing: the agent writes its user, restore setting and config, and starts it ([ADR 26-12-12-338](../docs/adr/26-12-12-338-a-terminal-comes-back-through-rexs-restore-and-resume-covers-a-harness-that-reports-nothing.md) §1). `disable-root-rex.sh` disables the root unit an earlier version enabled, and the package's own units stay disabled. Once it is ready, a box's execs with a terminal run on it ([Terminals under rex](#terminals-under-rex)). What Discobox relies on of it is [`test/rexconformance`](../test/rexconformance/README.md)'s live suite, and, for how a run ends with it (it drops its clients before it hangs up its blocks' programs), `execs/rexlive`'s `TestRexRestartLosesTheRun`, and, for what its snapshot holds, `rexexec`'s `snapshot_live_test.go`. |
| `features/core/skills` | The image's own skills. `discobox` is the skill for the sandbox itself — what a discobox is, what it can and cannot reach, how work leaves it as commits, and what the user's side looks like — and this is exactly where ADR 0080 §3 puts it: the sandbox's behavior is this module's interface, so changing it puts somebody in front of the file. It exists because an agent is dropped into an environment it has no other way to learn: told nothing, it treats `origin` as pushable, reads a sentinel as a real credential to repair, and reports "the server is running" for a port the user's window has already forwarded. `discobox-review` is the other case — a tool this image installs that no module in this repository owns, whose binary the `Dockerfile` builds from `discobox-ai/review`. Its placement **deviates from ADR 0080 §3**, which puts a skill beside the interface it documents so that changing a flag lands in front of the person editing it. That interface is in another repository, so no location here achieves it. Shipping the skill from `discobox-ai/review` would, and is the alternative this rejects: the image takes that binary with `go install <module>@version`, which delivers a binary and no other files, so one Markdown file beside it costs a second checkout of that source, separately pinned and separately bumped. The residual cost is unmitigated and belongs to whoever bumps the pin — `ARG REVIEW_VERSION` can invalidate every command in the skill with nothing in the diff pointing at this file, so **re-read the skill when bumping it**. Every reviewer approves files under its own name, and the skill stops when each has approved them all (`status --by <name>`), because the binary keeps an approval for each reviewer — which the pin must be at or past `4f0ca443f7cf` to have (discobox-ai/review#6); before it a file had one approval and a second `approve` replaced the first. Its reviewers run in parallel with no lock of their own because the binary takes one around every write, which the pin must be at or past `c86837f0edb1` to have (discobox-ai/review#2). Each approval is of the change itself, measured by one comparison whatever context the diff is read at, so reviewers reading at different contexts and approving at once all keep their approvals, which the pin must be at or past `c619e62616ff` to have (discobox-ai/review#18, its ADR 26-11-04-506); before it the same unchanged file got a different digest at each context, and each reader nullified the others' approvals. That binary writes a review holding an approval as version 4, which an older binary refuses to read as it does a card's version 3, and reports an approval an older one gave that it cannot prove as `legacy` for its reviewer to give again. Once they have signed off, a last subagent writes the review card the window opens on with `discobox-review card set`, which the pin must be at or past `b39a99befe76` to have (discobox-ai/review#14, its ADR 26-10-21-407); a review with a card is written as version 3, which an older binary refuses to read. The console's pull request tab runs the same binary as `discobox-review -base <BaseSHA> -head <HeadSHA> -fallback-base origin/<base>` for a pull request's files changed ([ADR 26-10-23-614](../docs/adr/26-10-23-614-a-pull-requests-files-changed-are-discobox-review-run-in-its-discobox.md)), which the pin must be at or past discobox-review's `-head` and `-fallback-base` to have; before it the session exits at once and the tab goes back to the conversation. The skill also defines a contract of its own that the binary knows nothing of: each `.discobox/review/<name>.md` in the primary source is one more reviewer the skill runs beside its default, in parallel, signing as `<name>`, within the name rule and the cap the skill sets. It is read by the agent following the skill, not by this module's code, so the skill is the contract's only owner — which is why it is stated here. A skill for an interface a module here owns still lives in that module, as `discobox-access`'s does in [`access/skills`](../access/DESIGN.md). Core installs these skills in `/usr/local/share/discobox/skills` before readiness so the primary terminal can copy them on its first launch. The review feature links its command asynchronously. Nothing mirrors this tree into `.agents/skills`, where this repository keeps the skills it wrote for itself: what these skills describe exists only inside a discobox, so the sandbox is the only thing that installs them. A checkout on a laptop does not get it, and a sandbox created before it shipped gets it when it is next recreated rather than in place. |

## Service provisioning dependencies

A runnable service waits for the whole provisioning run by default, including
async features. Its front matter can say `features: [go, docker]` to wait only
for those features and their provisioning requirements. An omitted or empty
list means all features. Features turned off do not prevent the default
start; explicitly depending on an off feature fails, as does a failed required
feature, with its provisioning log named. Features absent from a started plan
are the image's, as for `discobox-provision wait`.

`services.Manager` gates every launch, including manual starts and restarts,
through `Tracker.AwaitFeatures`. Boot launches wait independently, after the
shared source-delivery gate, so a service waiting for all features cannot delay
one whose stated dependencies are ready. Once provisioning ends, boot discovery
checks again for newly installed image declarations; newly added repository
services still wait for the next boot. Provisioning waits hold no service
lifecycle lock, so Stop can run while a start or restart waits.
Starting an existing live service
skips provisioning; restarting waits before stopping its current process.
The agent serves throughout provisioning and the harness keeps its earlier
`Tracker.AwaitReady` gate. The monitors' reconciler waits as a default service
does — the source-delivery gate, then the whole run, async features included —
since the image's monitors and their tools are the async `cli` feature's; see
[`monitors`](monitors/DESIGN.md).

## Resource Reporting

The status endpoint reports this sandbox's own CPU and memory as **cumulative
counters, never rates** (ADR 0071). On Linux, `resources.Procfs` reads cgroup
v2 at `/sys/fs/cgroup` — a private cgroup namespace makes that this container's
own cgroup presented as the root. On a machine — a provider's VM the box has
to itself — `/sys/fs/cgroup` is the hierarchy's real root (it has no
`cgroup.type`) and systemd recorded no container (`/run/systemd/container`),
facts the kernel and init own, so they are read rather than declared. The root
is no cgroup of the box's: the whole machine is the
sandbox, so the totals are `/proc/stat`'s and `/proc/meminfo`'s, memory in use
being everything but free pages, against the machine's size and online CPUs
(`source: machine`). It falls back to a per-process rollup over `/proc` when
neither can be read, recording which in `source`. On darwin the sandbox is a
whole guest with no cgroup, so its CPU totals are always the rollup (`source:
proc`), read from `ps` and the kernel's process table, plus the CPU time of
every process seen to exit, at its last sample — without that a sum over live
processes falls whenever one exits, and the pool reads a falling counter as no
rate; `currentBytes` and
`limitBytes` are the machine's own memory in use and size, because a guest's
summed resident size counts every shared system library once per process.

Turning counters into "how busy" belongs to the pool agent, which polls every
sandbox in its pool on one tick and can therefore difference all of them over
the same window. Computing a rate here would give each sandbox its own slightly
different window and make the pool's ranking incomparable. It also keeps this
endpoint genuinely computed-fresh, with no sampling state of its own — except
darwin's exited-process CPU above, the one thing a cgroup keeps that a darwin
guest has nowhere to read from.

Memory is reported twice because both numbers are true and neither substitutes
for the other: `currentBytes` is what the host charges the cgroup (including
page cache and kernel memory), while `virtualBytes`/`residentBytes` are what the
processes think they hold and double-count every shared page. Summed resident
routinely exceeds `currentBytes`.

Processes are offered as a **candidate list** — the union of the top by
cumulative CPU and the top by RSS — each carrying `startTicks` alongside its
PID, because PIDs are reused and the pool agent differences per process.

## Observation Per Platform

What the sandbox reports about itself — listening ports, resource counters,
and when it has gone idle — is read differently on each platform, behind one
required seam per question ([ADR 0145 §4](../docs/adr/0145-a-sandbox-declares-its-platform-and-a-non-linux-one-is-a-vm-template.md)).
The API and the status payload do not fork: a field means the same on every
platform.

| Question | Seam | Linux | darwin |
| --- | --- | --- | --- |
| Which ports does the sandbox's user serve? | `ports.Scanner` (sealed) | `sockDiag`: `sock_diag` for TCP listeners, `/proc/net` for UDP and where the kernel has no `sock_diag`, by socket uid | `lsof -F`, by process uid |
| What has the sandbox used? | `resources.Sampler` | `Procfs`: cgroup v2, `/proc` rollup | `ps` rollup, start time from `kern.proc.all` |
| What did the kernel kill for want of memory? | `oomwatch.New` | cgroup v2 `memory.events`, `/dev/kmsg` | none: no watcher |
| How does an idle sandbox stop? | `autostop`'s default `PowerOff` | `poweroff.target` | `shutdown -h now` |

- **Selected at compile time.** `platform_darwin.go` and a `!darwin` file in
  each package pick the implementation. Every non-darwin build takes Linux's,
  because the tree must still cross-compile for Windows (`check:windows`),
  where no sandbox runs yet and the procfs readers find nothing. A new
  sandbox platform adds its own file and narrows the `!darwin` tag; nothing
  fails the build until it does. `ports` is the exception: its Linux scanner
  makes netlink calls only Linux has, so it has a file per platform —
  `platform_linux.go`, `platform_darwin.go`, and `platform_windows.go`, which
  takes procfs and finds no ports — and no fallback.
- **Only the reading is platform code.** What `lsof` and `ps` print is parsed
  in untagged files, so those parsers' tests run in every CI lane; the tagged
  files only run the program or the sysctl. darwin shells out rather than reading
  the kernel directly because its socket tables are private, versioned structs
  and per-process CPU time sits behind libproc, which is cgo.
- **What does not drift.** Counters are cumulative and never a rate
  (ADR 0071); a process's `startTicks` is 100 Hz ticks since boot everywhere,
  so it identifies a process with its PID; a port is one the sandbox's own
  user holds; and the idle clock is moved by a changed screen, never by
  output (ADR 0124) — that part of `autostop` is the same code on every
  platform.

## Exec history

`Manager.RunPruner` runs as the agent starts and every hour after. It removes
what is older than `execs.HistoryRetention`, 14 days:

- **An ended exec** goes 14 days after its end, with its record, its state,
  its runtime files, and its rex run. It is let go of as `Delete` lets go of
  it (`Manager.release`): a run of this boot loses its unit, a rex run's
  keeper and its block too. An earlier agent recorded some ends without their
  time; those runs count as ended when that agent last observed them.
- **Events and transcript chunks** go 14 days after they were written,
  whichever exec they are of. A kept or running exec keeps adding both, and a
  deleted exec's events outlive its record.

A prune that deletes rows wakes the store's background reclaim, which gives the
file back the pages they held. Without it, a box that is not restarted keeps
them.

`keepExec` in `server` names the execs kept whatever their age: harness
terminals, the primary among them, and the execs of services and monitors.
Each can run again under its ID. `execs` cannot tell these apart from other
execs, so the server passes the rule in.

## Supervision

Supervision is one of the three per-platform seams behind the sandbox-agent API
([ADR 0145 §4](../docs/adr/0145-a-sandbox-declares-its-platform-and-a-non-linux-one-is-a-vm-template.md)).
`execs.UnitManager` is the seam: every implementation is required and
complete, and which one a `Manager` gets is chosen by build
(`units_linux.go`, `units_other.go`), never probed at runtime. The default is
the opposite way round from observation's: what every non-Linux build lacks
is systemd, so the `Supervisor` is what any other platform gets — Windows
included, until its lock is written — where observation's readers default to
Linux's.

```mermaid
flowchart LR
  Manager["execs.Manager"] -->|Start/Stop/Status/List/Watch| UM{{"UnitManager"}}
  UM -->|linux| Systemd["SystemdRunner: transient units over D-Bus"]
  UM -->|darwin, windows| Supervisor["Supervisor: the agent's own shims"]
  Systemd --> Shim["exec-shim"]
  Supervisor --> Shim
  Shim -->|"runtime file: exit status"| Watcher["execs.Watcher"]
  UM -->|"Watch: unit gone"| Watcher
```

- `SystemdRunner`'s units are `KillMode=control-group`,
  `CollectMode=inactive-or-failed` (ADR 0038 §2) and `OOMPolicy=continue`: an
  out-of-memory kill takes the process the kernel chose, not the unit, so a
  terminal ends after one only when its shell was the process (ADR
  26-12-01-242 §1); [`oomwatch`](#package-map) reports the kill. They name no
  `Slice=`, so they run in `system.slice`, the capped workload
  ([The workload and the agent's reserve](#the-workload-and-the-agents-reserve)).
- Both run the same `exec-shim` (`shimArgv`/`ParseShimArgs` are its one argv
  contract), and both answer only whether a run is still there. The exit
  status is always the shim's own runtime write (ADR 0115).
- A shim can die before it listens, for instance when it starts while a
  package install is replacing glibc and the loader and `libc` don't match.
  It then writes nothing, so the agent asks the unit how it ended and records
  the result and exit status in the exec record and the agent's log.
  `Manager.Start` does this when the shim does not answer. The reconcile does
  it for a `starting` record over a failed unit, because an attach that cannot
  reach the shim never asks for a start.
  `SystemdRunner` starts each service unit with `AddRef=true`, which stops
  systemd unloading a failed unit before the agent has read it.
  The agent calls `UnitManager.Release` once the shim has answered or the
  status is recorded. `SystemdRunner.Stop` releases too, so an exec stopped or
  deleted before its start keeps no reference. `Supervisor` learns nothing from
  its lock about how a shim ended, so its `Release` does nothing.
- The agent can be replaced after it writes a `starting` record and before the
  command runs. Each agent remembers the runs it wrote or was asked to start,
  and treats any other `starting` record as one an earlier agent left
  (`execs.Manager.LeftStarting`). A restored shell that is being taken back is
  not one of them. The reconcile records a left run as `failed` when its unit
  is not loaded, so nothing can run it. A rex run has no unit before it starts,
  so the reconcile leaves it. A left run whose shim still waits stays
  `starting`, so that a client that created an exec can still start it. The
  primary terminal is ended and relaunched instead, as described under
  [Runtime Rules](#runtime-rules). A service, a monitor, or a revived terminal
  that the earlier agent was about to start gets no such relaunch: it stays
  `starting` while its shim waits, or on rex, until something starts or stops
  it.
- A shim can take longer to listen than one dial waits. `Manager.Start` keeps
  dialing for 30 seconds while the shim's unit is active. It then stops the
  unit before it records the failure, so a late shim cannot write `starting`
  over it.
- An exec whose launch ran nothing is `failed` with no `startedAt`
  (`Exec.NeverRan`), so launching it again repeats nothing. `NeverRan` is about
  the last launch only. `Exec.HasRun` says whether any launch ran. A relaunch
  keeps that in `ran`, and the store keeps `ran` with the observed state, so it
  survives a reboot. When a start's
  answer is lost but the shim's record says the command started, the record
  stands. The boot launches a primary terminal that never ran again, after 2
  seconds and once more when the whole provisioning run is over. Declared
  services are not launched again
  ([ADR 0070](../docs/adr/0070-services-are-declared-execs-the-sandbox-starts-for-you.md)
  §5).
- `Supervisor` starts each shim in a session of its own, so it outlives the
  agent, and passes it a descriptor holding an exclusive **flock** on
  `<runtime>/units/<unit>.lock`. The kernel releases that lock when the shim
  exits however it exits, so a held lock is a running unit, a free one is a
  shim that is gone — collected (removed) and reported on `Watch` — and no
  file at all is an unloaded unit. Only the shim holds it exclusively; the
  agent's own probes and waits take it shared, so they never read as a shim.
  The unit is put in place, locked, before the shim starts, and the shim
  writes its own pid and identity into it as well as the agent does, so an
  agent that dies starting one leaves neither an invisible shim nor a unit
  naming none.
  One goroutine blocks on each lock; nothing polls. An agent that restarts
  finds the same locks held and waits on them, which is how it converges on
  shims it did not start.
- Stopping a unit ends its command and everything in the command's session,
  not only its shim — what systemd's control group does for a unit, done here
  without one. The command leads a session of its own, so the session, not
  the process group, is the unit of a stop: an interactive shell puts every
  job in a group of its own, and a group kill would leave a terminal's
  `cmd &` holding its port. `Stop` sends the shim SIGTERM; the shim sends the
  session SIGTERM — and, for a terminal, SIGHUP, since a stopped terminal is
  one that went away and an interactive shell exits on that, not on SIGTERM,
  then closes the terminal's PTY master, so a shell that only recorded the
  SIGHUP while starting up reads a hangup instead of waiting for a key (the
  master is a blocking descriptor with the shim's read pending on it, so the
  close lands with the program's next output: for a starting shell, its
  prompt) —
  and SIGKILLs what is left of it once the command has exited or a grace
  period runs out; `Stop` SIGKILLs a shim that has not gone within a timeout
  derived from the shim's own. A shim that goes without recording its
  command's exit — killed outright, or that last resort — has the command's
  session killed when its lock is collected. Every one of those signals is
  sent only while the session is still the command's: a live process holding
  the number must have the kernel identity the shim recorded the moment the
  command started — its exact start, as the kernel counts it (Linux start
  ticks and boot id, darwin's start timeval), never a clock reading within a
  tolerance — and each member is checked again right before it is signaled.
  The shim's own pid is checked the same way before `Stop` signals it. Once the leader is gone, the shim's own stop — which ran
  that command a moment ago — still ends what is left of its session; the
  collection of a dead shim, which may come any time later, ends nothing
  without a live, matching leader. The shim lingers after its command exits and the agent
  may have been down when a shim went, so by the time anything signals, the
  number may be another exec's. What escapes is a
  process that left the session on purpose (`setsid`) — and, unlike under
  systemd, what a command leaves running after it exits on its own: a stop
  ends a session, but a unit whose command simply finished is never stopped,
  and its shim's exit takes no control group with it.
- The shim's own output goes to `<unit>.log` beside its lock, never to the
  agent's stderr: a shim outlives the agent, and a Go process writing to a
  pipe whose reader is gone dies of SIGPIPE. The log is collected with the
  unit when it is empty and kept when it is not — a shim writes there only
  when it fails, or when it detaches an attach client that stopped keeping up
  (below), which is the one place that reason is left.
- The Windows half of the lock is not written yet. It builds and reports
  every lock as unsupported, which the supervisor never reads as a shim that
  ended.

### Terminals under rex

A box whose rex feature is ready runs each new run of an exec with a
terminal on its rex-server instead of a shim ([ADR 26-12-08-817](../docs/adr/26-12-08-817-rex-server-runs-every-terminal-and-exec-in-a-box-and-the-sandbox-agent-keeps-its-api-over-it.md) §§4–7,
[ADR 26-12-12-338](../docs/adr/26-12-12-338-a-terminal-comes-back-through-rexs-restore-and-resume-covers-a-harness-that-reports-nothing.md)):
the terminal layer's terminals, `discobox exec -t`, and SSH sessions. The
feature is off unless a box's settings turn it on; every other box runs them
on the shim. A run the
terminal layer launches in a box whose rex feature is still provisioning waits
for it: the feature is async, and the primary would otherwise always start
before it. Terminals wait until 1 minute after the first of them
began to (`rexexec.Config.FeatureWait`, under the 90 seconds a caller waits for
a terminal), then run on the shim. The installer is fetched outside the apt
lock and run under it, and both have time limits, so a stalled one fails rather
than holding the lock.
`discobox exec -t` and an SSH session do not wait: they start on the shim until
the feature is ready.
A pipe exec, and any exec in a box whose feature failed or is off, stay on
the shim; a reprovision that makes the feature ready brings the agent's side
up then. `execs.Manager`'s methods are the same either way, save where the
bullets below say, and the run's `runtime` (`shim`|`rex`) and `blockId` are
kept with its state (a row from before reads as `shim`).

rex runs as the run user, so a terminal goes to it only when its user ID,
group ID and groups are rex's. Any other runs on a shim. The agent keeps the
ID of the session it created and takes up no other. It kills the processes of
a block it did not open, and reads a caller's PID from `SO_PEERCRED` and
`/proc`, never from what the caller or rex says.

```mermaid
sequenceDiagram
  participant M as execs.Manager
  participant R as rexexec.Runtime
  participant X as rex-server
  participant L as launcher (rex-launch)
  participant K as keeper (rex-keeper)
  M->>R: Launch(spec)
  R->>X: session.new_window (command: agent rex-launch)
  X->>L: start on the block's terminal
  L->>R: hello on the launch socket
  R->>R: SO_PEERCRED: in rex's group, the block's program
  R->>R: UnitManager.Adopt: L into discobox-exec-<id>[-gN].scope
  R->>K: start discobox-keeper-<id>[-gN].service
  K->>X: a client of its own: data ticket, data connection (transcript)
  R->>L: spec: user, env, raw secrets
  L->>L: exec the program in its own place
  M->>R: Type(startup command)
  K-->>M: exit, in the run's runtime record
```

- **The launcher execs the program.** rex trusts a program's resume report
  only when no parent but a shell stands between them, so `rex-launch` becomes
  the login shell. It resolves the program first and reports one that cannot
  run, as a shell's 126 or 127.
- **The keeper holds the run from outside.** One root process per run, in a
  unit of its own in `discobox-terminals.slice`, started before the launcher
  is released. It writes the transcript from its own data connection, reports
  the line editor ready from the pty's modes, records the exit rex reports in
  the runtime record, and serves the run's socket only to say when output came
  and that the program exited. It writes that exit only once the record no
  longer says the run is starting, so an instant exit is never overwritten. It outlives an agent restart. The agent signals the terminal's
  processes itself.
- The transcript is whole before the exit is recorded. The program's last
  output comes round through rex after the program has exited, and rex says
  nothing of when. So the keeper writes an output mark (`rexexec.NewOutputMark`,
  an APC string terminals ignore, with a random name) to the program's terminal
  after it, and drains until its data stream carries the mark, bounded by
  `outputDrain`. `DataStream` takes marks out, so neither the transcript nor
  an agent's attach sees one. A Rex client's data connection is relayed as it
  is (`Runtime.ServeData`), so it gets the mark and its terminal ignores it. A
  quiet stream is not the end of the output. An attach still takes a
  quiet stream for the end of an ended run: it learns of the end after the
  keeper has read the mark, so only delivery on its own connection is left.
- The scope is the run's unit, made by `UnitManager.Adopt` (the
  `Supervisor` refuses: no rex off systemd) with the properties a shim's
  service has (`runUnitProperties`), and `SendSIGHUP` with a
  short stop timeout, since an interactive shell exits on a hangup, not on
  SIGTERM. Stopping a run stops its scope, which ends everything in it; an
  ended run's scope is stopped too (what a service's end did to what its
  command left), in the background so the observation that found the end
  does not wait on it, and its block closed a minute later, so its last
  screen stays readable, unless a later run holds the block by then or a
  restore is still deciding. `oomwatch` reads `.scope` exec units as it reads
  services.
- Screen, input, send-key and wait read rex: the screen from the block's vt
  form, the screen-change time from comparing it once output pauses, and at
  least once a second while it does not (rex has no screen-changed event; a
  title change counts as a change), the title and program status
  from rex's events, read again from rex once the session is up when an
  agent restart takes a run up. A wait follows the shim's rules exactly:
  both runtimes call `shimruntime.Wait` over their own view of the run.
  Input is recorded in the transcript by the agent.
- A startup command is typed once the run's start is recorded, again while the agent's session in rex comes back, for
  up to half a minute. One that cannot be typed leaves the run at its shell
  prompt, with an `exec.startup.failed` event, where the shim fails the
  start: the rex run's start is already recorded, and ending it then would
  read as the program's own end (a primary's powers the box down) and could
  overwrite a stop.
- A start first stops any scope of the run's unit, and closes any block
  with its label, that an agent which died mid-start left: one block and
  one scope per run. A stop that lands while the launch is in flight stands:
  the launch ends the block and scope it made instead of recording a start,
  and a stop that outlasts the launch closes the block it recorded.
- A run whose rex-server went away is `lost`, never `exited`: a terminal
  revives, and the primary does not power the box down. The keeper asks
  rex, on its own client, once the program has exited
  (`rexexec.RunData.Answers`): rex drops its clients before it hangs up its
  blocks' programs, and a crashed rex answers nothing, so a rex that does
  not answer (and no stop asked) is gone, however the program took the
  hangup. Neither the exit status nor the data stream decides it. The agent's restart loses nothing:
  the keeper records the transcript, on a data connection it opened on a
  rex client of its own (`rexexec.OpenRunData`) because rex ends a stream
  when the client that opened it leaves, and the next agent takes the same
  session up, closing only blocks no current run claims. An agent whose
  box's rex-server already answers takes the session up at once rather than
  after provisioning settles again, so live runs are read and typed into
  meanwhile; a terminal call made while there is no session is `ErrNotUp`
  (409, for the caller to make again). The agent's own
  client leaves with a close frame, so rex drops it at once rather than
  keeping it a minute for a reconnect.
- An ended run is refused input and wait as a shim whose socket is gone is
  (`ErrSessionGone`), and the agent never takes up again a run it retired.
  Its screen stays readable, `Exited`, from its block for a minute after it
  ended while the block lingers, as a shim serves its screen through its
  own linger, with the title and output and input times the agent kept of
  it, which a wait counting from the last input reads. A lost run's is
  refused (`ErrExecLost`), and so is one the agent kept nothing of, after
  an agent restart.
- A run's end reaches a wait however the agent hears it: the keeper sends
  its watches the end before it exits, and retiring a run ends a wait on it.
  A wait whose run ended lost is refused as lost, never answered as an
  exit.

#### Restore

A new instance of the unit (a new `InvocationID`: a rex crash, a
`rex server stop`, a box start) restores the terminals rex saved. The agent
takes each harness terminal's restored shell back before anything runs in it
([ADR 26-12-12-338](../docs/adr/26-12-12-338-a-terminal-comes-back-through-rexs-restore-and-resume-covers-a-harness-that-reports-nothing.md) §§3–7).
Restore is off for a root run user and for a login shell with no startup hook
(anything but bash, zsh, sh, dash and fish). Plain shells, tool sessions and
other execs are not brought back.

```mermaid
sequenceDiagram
  participant A as agent
  participant X as rex-server (new instance)
  participant H as restored login shell's hook
  participant K as keeper
  A->>A: hold every start, attach and revive on rex
  A->>X: list blocks
  A->>A: expect the blocks of running harness terminals
  X->>H: start the login shell, which reads its profile
  H->>A: runner takeover (helper of the block's program)
  A->>A: adopt shell and helper into a new run's scope
  A->>K: start
  A-->>H: environment, secrets, preparation command
  H->>A: runner confirm
  A-->>H: acknowledged
  X->>H: type the resume command, if rex has one
  A->>X: kill what is left in rex's cgroup, release the hold
```

- **What rex runs.** Where the harness reports, rex resumes its report. Where
  it does not, the agent's detect rule on the runner
  (`terminal.Restart.RexRules`) runs
  `discobox-primary-run --resume`. Where rex held no trusted record, or the
  runner never started its harness, the agent does not take the shell back,
  and revive starts the terminal with `--resume`. Where the user had quit the
  program, the agent takes the shell back and it stays a shell.
- **The hook** (`execs/restorehook/`) is the first line of `/etc/profile`,
  `/etc/zsh/zshenv` and a fish `conf.d` file. It acts only in a shell with
  `DISCOBOX_EXEC_ID` in the rex unit's cgroup. A takeover that fails ends the
  shell with status 119, the block closes, and revive starts the terminal, so
  the box does not power off on it. A takeover that fails after the agent
  confirmed it is a failed start too: the record's start is cleared, as the
  agent's own `failTakeover` clears it, and the keeper's last watch line says
  it was a takeover, which makes the agent revive the terminal.
- **Declarations.** A harness's image says in
  `/usr/local/libexec/discobox/harness-restart.json`, a file only root can
  write, whether its CLI reports, the preparation a resume that skips the
  launcher would lose, and rex rules of its own (`terminal.Restart`). Every
  harness installs its own, with a `check` as its launcher has, because a
  switch removes nothing the last harness installed and a step whose record
  matches is skipped: the check is what puts the selected harness's declaration
  back, on a switch and on a switch back. The shell harness is the one exception: it has no feature, and `Restores` returns false for it before the file is read, so a stale declaration is never used.
- **The hold** waits at most a minute for a list of blocks. A lost instance
  that stays away that long is killed and started again from its saved state.
  A new instance that lists nothing has its state discarded, and its
  terminals run on the shim. A connection that returns to the same instance
  releases the hold at once. The whole hold is bounded from its first new
  instance (`holdCap`, 2.5 minutes), which a listing does not reset, so a rex
  that lists and crashes on every restart cannot keep it open.
- **The window** gives expected shells 30 seconds to call in and a taken-back
  shell a minute to confirm.
- **Across an agent restart** the instance last restored is kept under
  `/run` with what its rex runs as, so the agent takes a rex that is still
  that instance up at once, with nothing to prepare again. rex's user and
  groups are otherwise read from its process at each instance.
- **Across an upgrade** of a running box (one with runtime records), a root
  rex is kept until the box starts again: it restores nothing, the agent starts no
  unit beside it, and runs made by its launchers are signaled through them.
- **What is kept.** The session ID, each exec's latest run (block, instance,
  user and groups, outcome, rex's record) and the harness the saved state was
  made under are in the agent's database. A harness switch discards rex's
  state. Run scopes and keepers are ordered `Before=` the rex unit, so at
  shutdown rex saves its records before the programs exit.

#### Attach

A shim is one host stream for all of a run's clients. An attach to a run on
rex (`execs/rexattach.go`) gives each client its own `host.Stream`, fed by
its own data connection to the block. rex sends a terminal's state only as
the start of a data connection, so a repaint is a new connection, and only
the client that asked is repainted. The attaches of one run share one
`resume.Server`, so a client resumes on whichever attach takes it, after an
agent restart too (**Across an agent restart**, below).

```mermaid
sequenceDiagram
  participant C as client
  participant A as rexAttach
  participant X as rex-server
  participant L as keeper
  participant P as the run's program
  C->>A: websocket, Resize, Ready
  A->>X: a client of its own: data ticket, data connection
  X-->>A: GHOSTSNP snapshot, then output
  A-->>C: snapshot as VT, then output without answered queries
  C->>A: input
  A->>X: terminal.write
  A-->>C: Ack
  C->>A: Resize
  A->>X: own_block, terminal.resize
  C->>A: Signal
  A->>P: the signal, to its foreground group in the run's scope
  L-->>A: exit, on the keeper's watch
  A-->>C: Exit
```

- **The snapshot.** `rexexec/ghostsnp` decodes rex's binary snapshot
  (`GHOSTSNP` version 1, Ghostty's format) and renders it as VT, with up to
  1000 lines of scrollback. A version it does not know is passed over and
  the live output goes on. Palette and default colors a program redefined
  are not restored. Its conformance tests draw with a real rex, decode,
  render, replay into a second terminal and compare the two
  (`snapshot_live_test.go`, run by `ci:rex`).
- **Queries.** rex answers a program's terminal queries itself, whoever is
  attached, and its data stream still carries them. `rexexec.QueryFilter`
  takes out the ones rex answers, so a client's terminal does not answer
  them a second time and type the reply into the program. The others, such
  as the default colors and the clipboard, pass.
- **Before the start.** A client attached before the start, as a one-shot and
  `discobox exec -t` are, asks `rexexec.Runtime.AwaitData` for a data stream
  that `Launch` opens before it answers the launcher, so it is sent all the
  program writes.
- **Input** is acknowledged once `terminal.write` returns, which is when rex
  has queued it. rex takes it as text: a character split between frames is
  held for the next, and bytes that are not UTF-8 arrive as U+FFFD. A write
  rex has been sent is waited for (`rexexec.writeWait`), so a rex slow to take
  input holds the client, as a full terminal does. Sending any request is
  bounded by `callTimeout`: one that cannot finish holds the control
  connection's write lock, so it closes the connection, which is redialled. A write that fails is a
  transport error (`host.ErrRetry`): the input stays unacknowledged, the
  connection closes with no `Error` frame, and a resumable client reconnects
  and sends it again. Where rex took it and only the answer was lost, it is
  typed twice. A direct attach cannot send it again, so it is sent the error
  and ends, as is any attach whose write rex refused (`rexexec.IsRefused`: a
  4xx other than 408 and 429, or 501). Input to a program that has exited is
  dropped without being sent.
  **Resize** takes the block's ownership first, so the last client to ask
  wins. **Signal** is sent by the agent to the terminal's foreground group. One that cannot be delivered is recorded on
  the run and leaves the client attached.
- **Across an agent restart.** The program lives on, so what a client was
  told arrived does too: each run's resume host (its instance and each
  session's applied position, saved before the acknowledgement) and a held
  character are kept in the runtime directory (`<exec>.attach`). A client that
  reconnects resumes and sends what was not acknowledged, as with a shim. Input
  rex took just before the agent stopped, and not yet saved, is typed twice.
  A save that fails removes the file. The next agent then starts a new host,
  because one behind what the clients have discarded would reject them.
- **The end.** An attach sends `Exit` once the run's record has its exit and
  its data connection has been quiet. A run that was lost, deleted, or
  relaunched closes the attach without one, as a shim that goes away does.
  An ended run stays attachable while its block lingers. A stopped or lost
  one is not.

#### The box's Rex route

`/api/projects/{projectId}/sandboxes/{sandboxId}/rex/api/control` and
`.../rex/api/data` carry a Rex client, the rex CLI, Rex Desktop or the
server's project endpoint, onto the box's rex-server (`rexexec/route.go`,
[ADR 26-12-08-817](../docs/adr/26-12-08-817-rex-server-runs-every-terminal-and-exec-in-a-box-and-the-sandbox-agent-keeps-its-api-over-it.md) §9).
They need what an attach needs (`exec:write`), reach the agent through the
pool agent and the server as an attach does, and answer 503 in a box whose
rex feature is not ready.

- **Data** connections pass through as they are, with the subprotocol rex
  chose.
- **Control** connections are read, and every message is passed on as the
  route read it, re-encoded by its exact keys (`rexrelay.ReadRequest`,
  `rexrelay.CanonicalHello`): rex is never handed a key spelled twice, or in
  other cases, that it could read differently from the route.
- **Allowed, not refused.** The route passes on only the methods
  `rexrelay.Forwarded` lists, which the project endpoint passes on too, and
  answers every other `not_supported` without reaching rex: rex is not
  pinned, so a method a later rex adds reaches no box until it is read and
  listed. Left out are creating, destroying or relabeling the session (the
  box has the one its agent made and stored the ID of); opening or
  reopening a block (a split, a window, a layer, `client.undo_close`), which
  would start a program outside any exec; client actions and scripts and
  their replies, which can do either; and rex's administration (`server.*`
  but its version, status and identity, and the host list's changes). A
  `block.event` passes only for a key or a paste (`rexrelay.Refused`), the
  input the route records (below). rex 1.0.1 takes `mouse`, `wheel` and
  `focus` events from a client too. They are refused, since they put bytes
  into the terminal that no input record holds (a wheel in an alternate
  screen is arrow keys), so a Rex client's mouse, scroll and focus reports
  do not reach a box's terminals.
- **Input** a client types into an exec's terminal (a terminal write, a
  paste, a key) is recorded as the exec's input, read by exact keys as rex
  reads it, and counts as access to the run, as an attach's does
  (`ClientRecorder.Input`). A key is its text; one that types none (Enter, an
  arrow, Ctrl+C) is the bytes a terminal sends for it in its default
  encoding, so the transcript keeps the Enter that ran a command.
- **Bounded.** The route holds one message per direction: it reads the next
  only once the last is written, so a slow client is held back by rex,
  which drops a client whose backlog outgrows its own limit. The client's
  end runs `pkg/wskeepalive`'s keepalive (`rexrelay.Client`), so a client
  backed up behind the route's writes is not taken for gone.

## The workload and the agent's reserve

A box that runs out of memory kills the process that outgrew it; it never
stalls the agent on reclaim ([ADR 26-12-12-200](../docs/adr/26-12-12-200-a-box-caps-its-workload-below-its-memory-and-keeps-a-reserve-for-its-sandbox-agent.md)).

```mermaid
flowchart TB
  root["box cgroup root"] --> sys["system.slice: the workload<br/>MemoryMax = memory - reserve, MemorySwapMax = 0"]
  root --> agent["discobox.slice: MemoryMin=256M"]
  root --> init["init.scope"]
  sys --> execs["exec units, rex run scopes"]
  sys --> other["Docker's containers, nix builds, feature services"]
  sys --> contained["discobox-provision-PID.scope, discobox-once-PID.scope"]
  agent --> a["discobox-sandbox-agent.service<br/>oom_score_adj -1000, MemoryMin=192M"]
  agent --> bus["dbus.service, systemd-journald.service<br/>MemoryMin=32M each"]
  agent --> term["discobox-terminals.slice<br/>MemoryMax = reserve / 2"]
  term --> rex["discobox-rex-user.service"]
  term --> keep["discobox-keeper-ID.service, one per rex run"]
```

- **The reserve** is `max(512 MiB, memory / 8)`, at most 2 GiB
  (`workload.Plan`). A box whose cap would be 512 MiB or less is not capped,
  and the agent logs it. The box's memory is a machine's `MemTotal`, a
  container's own `memory.max` at its cgroup root, or for a container with
  none, `MemTotal` where it runs (`workload.BoxMemory`).
- **Set at every agent start.** `workload.Apply` writes `system.slice`'s
  `MemoryMax` and `MemorySwapMax=0`, and `discobox-terminals.slice`'s
  `MemoryMax`, as runtime properties: a reboot clears them, and the next start
  sets them from the memory it sees. Nothing caps a box before the agent
  starts. What it reports, and `oomwatch` sizes a kill at the cap by, is the
  `memory.max` it reads back from the slice's group, not what systemd
  accepted: where the memory controller is not delegated, systemd accepts a
  limit it cannot write, and the box runs uncapped, as before, which is
  logged.
- **The reserve's protection.** `discobox.slice` has `MemoryMin=256M`, and
  its members each claim a share (the agent 192M, dbus and journald 32M
  each): without the cgroup2 mount's `memory_recursiveprot`, which an archil
  guest lacks, a slice's `memory.min` protects only what its children claim.
  In a container box it holds against the box's own workload only: the
  container's group has no protection on the pool.
- **Only an agent in its own slice acts.** An agent whose group is not
  `discobox.slice/discobox-sandbox-agent.service` (a unit placed before this,
  not yet reloaded and restarted; a test) sets no cap, contains nothing,
  protects nothing and unprotects nothing: the cap would cover the agent
  itself.
- **The agent protects itself, not its unit.** `workload.Protect` sets the
  agent's own `oom_score_adj` to -1000 as it starts, before it forks
  anything. The pool places the units beside whichever agent the box is
  pinned to, so a unit's `OOMScoreAdjust=-1000` would reach an agent from
  before, which takes it off none of its children: provisioning, git and
  the files helper would run at -1000, and a global kill would choose
  another box's processes instead.
- **The units.** `pkg/agentlayer/units` holds `discobox.slice`,
  `discobox-terminals.slice`, the agent's `Slice=`, and an `agent-slice.conf` drop-in that moves `dbus.service` and
  `systemd-journald.service`. A running box placed new units moves those two
  only when they next start, normally its next boot. The rex feature's unit
  names `discobox-terminals.slice`. `discobox.slice` has journald's own
  `DefaultDependencies=no` and `IgnoreOnIsolate=yes`: a slice's default
  dependencies stop it at shutdown, and journald in it, early. The proxy bridges stay in the workload:
  they carry the box's egress, not the agent's answer to its pool.
- **What the agent starts that runs the box's code goes back in the
  workload.** A feature's provisioning command starts through
  `workload.Start`: the agent's own binary (`/proc/self/exe`) takes the
  program's place as its `workload-hold` subcommand, blocked on a pipe;
  `execs.UnitManager.Contain` puts it in a scope of its own under
  `system.slice`, bound to the agent's unit so stopping the agent ends it as
  it ended the agent's children; its score is reset; and only then does it
  exec the program, with the argv, environment, directory and credentials
  the command was given, reporting a failed exec back as `cmd.Start` would.
  Nothing the program forks is left in the agent's group, as a rex run's
  launcher is adopted before its program starts. A contain is bounded at 10
  s; one that fails is logged and the program runs in the agent's group. A
  `SystemdRunner` starts the scope over provisioning's own connection,
  because a runner's unit watch takes the one subscriber that a connection
  has.
  `workload.Apply` dials once more at the agent's start, for the limits. A
  monitor needs nothing: its runner is an exec.
- **No child keeps the agent's -1000.** The agent's own short tool calls
  (`git`, `docker`, `systemctl`, the files helper) stay in its group;
  `workload.Unprotect` reads the group once a second and resets any child
  below 0. Go starts a program with no hook between the fork and the exec,
  so the score cannot be set before the program runs.

## A macOS Sandbox

The same agent, built for darwin, is a macOS guest's
([ADR 0145](../docs/adr/0145-a-sandbox-declares-its-platform-and-a-non-linux-one-is-a-vm-template.md)).
It forks no API and no path; what differs is how it starts and what is
absent.

- **Started by launchd, not PID 1.** Its unit is
  [`agentlayer.LaunchdUnits`](../pkg/agentlayer/units.go): one launch daemon,
  `ai.discobox.sandbox-agent`, which, as root, removes the last start's
  provisioning files as `discobox-sandbox-agent.service` does and makes the
  directories at the root of the agent's state (nothing inside them: a test
  holds it to what the service makes), then runs the agent from
  `/opt/discobox/current` with `--drop-to-account`. That flag is not a platform's: once the bootstrap
  names the sandbox's account (`runuser.LookupAccount`, never root), a root
  agent hands it `/run/discobox`, `/var/lib/discobox` and what the bootstrap
  names for the database and the working root, each directory alone, and
  lets it add to `/etc/discobox`, which stays root's and sticky, handing it
  the intake's `agent-tls` and `proxy` there with the single-named regular
  files the pool placed in them (its TLS key is root's alone), only while
  root alone holds them, as the pool places them at each machine start, and
  after clearing any ACL on them (macOS keeps one through a change of owner
  or mode, so the account could have left itself an entry); then it
  takes the account's groups (at most 16 on macOS), gid and uid
  (`runuser.Become`) and makes its terminals' directory as the account. An
  agent already the account changes nothing, and any other refuses. A macOS
  sandbox's agent is its one account, which every exec inherits (ADR 0145
  §5); the Linux unit leaves the flag off, and the agent stays root and
  starts each exec as the user. The account is given sudo, as a Linux
  sandbox's user is, and the agent halts the guest through `sudo -n`; but the
  drop holds without it. The account can end its agent, which launchd then
  starts as root again, so root reads only a bootstrap that is root's alone
  in a directory no one else may replace it in, and opens each directory it
  hands over from `/`, following a link only where root alone can have made
  it (root's link, in a directory only root writes: macOS's `/etc`, `/var`
  and the template's `/run` are such links), and changes it through the
  descriptor: no bootstrap, link or hard link the account makes reaches root. launchd has no path units, so it starts the
  agent at boot and the agent waits for `sandbox.json` itself
  ([ADR 26-10-09-143](../docs/adr/26-10-09-143-a-vm-sandbox-starts-its-agent-when-its-bootstrap-arrives.md)
  §1); `KeepAlive` restarts it after a failure and leaves a clean exit. There
  is no `wire` step and nothing to provision: the guest has one account, the
  image's (0145 §5).
- **The paths are Linux's.** `/run/discobox`, `/etc/discobox`,
  `/var/lib/discobox` and `/workspace` are where the agent, its pool, the
  in-box skill and the ADRs that fix the keepalive and sleep directories say
  they are, on every platform. macOS's sealed system volume has no `/run` or
  `/workspace` and refuses one at its root, so the template makes both on its
  data volume through `synthetic.conf`, as `sandboxpath` says of the working
  root: the template's job, not a reason for a path to differ. A directory
  there is on disk, not in memory, so raw secrets stay refused on darwin
  (`rawsecrets`' memory check is Linux's alone).
- **Absent, and declared absent**: nested Docker and `runc`, and the
  desktop. Their code builds for darwin and finds no subject; the agent
  fetches no pinned bundles there.
- **nix and Homebrew, carried but not installed**: neither is declared
  absent on a macOS sandbox
  ([ADR 26-11-24-780](../docs/adr/26-11-24-780-a-macos-sandbox-has-nix-and-homebrew-installed-on-its-own-disk.md),
  superseding 0145 §7's clause for them). The
  darwin platform entry carries the nix and brew features, and
  `image.darwin.json` their env (Homebrew at `/opt/homebrew`,
  `NIX_REMOTE=daemon`, nix's profiles on PATH). Their steps are Linux's
  alone, so nothing installs either on darwin: a macOS sandbox has
  their env and no `nix` or `brew`.
- **Its bundles are pinned as Linux's** (ADR 26-11-11-963 §9): the agent
  bundle and the platform bundle each carry a darwin/arm64 entry, under the
  same names and pins, served by the same asset routes. The agent's entry is
  the agent built for darwin. The platform's entry is every feature but the
  desktop and nested Docker, nix and brew included, with darwin's
  `discobox-access`, `discobox` CLI and `discobox-review`, and
  `image.darwin.json` as its manifest layer. The features' steps are
  Linux's: nothing applies them on darwin.
- **Tested on darwin.** CI's `darwin-test` job (`ci:test:darwin`) runs this
  module's tests and `agentlayer`'s on the macOS runner, after
  `scripts/darwin-sandbox-dirs.sh` gives the runner the template's `/run`,
  including the agent booted as its launch daemon starts it, at the paths the
  pool's bootstrap names (`cmd/discobox-sandbox-agent/boot_darwin_test.go`);
  `ci:check`'s `check:darwin-cross` type-checks every darwin file on Linux.

## Boundary Rules

- Implement the in-sandbox REST API from `api/sandboxgen`;
  canonical definitions live in `api/openapi/server.yaml` for shared operations
  and `api/openapi/sandbox-agent-only.yaml` for agent-only operations and schemas.
- Depend on root contracts and generated API types only for cross-module data.
- Do not import server internals or provider implementation packages.
- Keep pool registration and control-plane bootstrapping in the `pool-agent`
  module unless a shared contract belongs in the root module.
- Do not call back to the pool agent or server; resolved config is injected
  into the sandbox and read locally. What the pool tells a running sandbox
  arrives as a request to it — the runtime-config intake — never as a new
  file contract, and never as a route per fact (ADR 0126 §§1, 3).
- A built-in monitor may read the discobox API, as a process of the box run
  as its user, through the pool's gate as the box's `discobox` CLI does
  (`discobox-box` follows the sandbox event stream, ADR 26-11-01-560). That is the box asking, not the agent
  fetching its configuration, which the rule above still forbids.
- The desktop viewer's framebuffer arithmetic exists twice, in `desktop.NormalizeSize`
  and in the page's `quantize()`, and the two must round identically. The page
  sizes its frame to the framebuffer it is about to ask for, so a disagreement of
  one bucket puts the desktop inside a frame that is the wrong shape for it.
  Change one and change the other; the bounds are served to the page as
  `limits` on `/api/session` rather than duplicated in the script.
- Nothing in the desktop viewer may derive the scale from the viewport, the
  device pixel ratio, or the framebuffer size on an ongoing basis. It is settled
  once, before `xfce4-session@.service` is released, and changed afterwards only
  by restarting that session. The channels it travels on do not move together —
  `Xft/DPI` over XSETTINGS reaches running programs at once, `GDK_SCALE` is read
  when a process starts — and they are correct only in combination, so anything
  that moves one without the other puts 2× text inside 1× widgets.
- `scale.env` is written by boot (`seedDesktopScale`) before anything runs as
  the sandbox user, and every session start applies its server half (`desktop
  prepare-session`, the session unit's `ExecStartPre`). The first is what puts
  `GDK_SCALE` in the harness's login shell: the viewer is socket-activated and
  starts only after the harness has read its environment. The second keeps a
  session that a program on `:0` brought up, with no viewer, from starting
  `GDK_SCALE=2` programs against a 96 DPI server. Removing either brings back
  the mixed-channel state above.
- `scale.env` is written once per run whatever the value does, and read back at
  startup. `AdoptScale` does the write, from `settleScale`, with no X server in
  the call; `SetScale`'s `&& d.applied` condition is what makes a display that
  was never adopted write an unchanged value too. `%HOME%` is a data volume: the
  file outlives the process while the in-memory scale resets to 1, so skipping
  either leaves a restarted sandbox running its session at one scale and its
  server at another.
- `SetScale` commits `d.scale` with the `scale.env` write and sets `d.applied`
  after applying the X settings. A pending session restart keeps the same
  density request retryable until logout succeeds.
- The desktop's density and cursor size are written to xfconf's `xsettings`
  channel, never with `xrdb`. `xfsettingsd` owns those values and writes the
  matching X resources itself, so a merge behind its back is undone at its next
  refresh. That is also why the desktop shares `discobox-session-bus.service`:
  xfconf is only reachable over a session bus, and the viewer and the Xfce
  session are separate units that must read the same one.
- `Gdk/WindowScalingFactor` stays at 1, and the desktop scale is delivered as
  `GDK_SCALE` instead. Raising the window scale is the normal way to make an
  Xfce desktop HiDPI and it does not work here: `xterm` reads only `Xft.dpi`, so
  the density has to be raised, and GTK and Chromium then multiply the window
  scale by that raised density and come out at 4×. `GDK_DPI_SCALE` divides that
  back out of GTK but not out of Chromium. The measured comparison is in
  [`desktop/DESIGN.md`](desktop/DESIGN.md); do not "fix" this by reaching for
  the window scale.
- The window decorations are the exception, and are selected rather than scaled.
  xfwm4 draws them from fixed-size pixmaps and scales no custom theme at all, so
  the image ships `Discobox`, `Discobox-2x` and `Discobox-3x` and
  `desktop.decorationTheme` picks one. A new scale needs a new variant:
  `MaxScale` and `brand-theme`'s `DECORATION_SCALES` are one agreement.
- Any code that reads `sandbox.json`'s `Env` to actually launch or configure
  something (an exec, a nested container's OCI spec, a systemd
  `EnvironmentFile`) must resolve `sandboxconfig.LocalSubnetsToken` via
  `nestedbridge.LocalSubnets()` first — pool-agent cannot know a sandbox's own
  directly-connected networks and leaves the token as a placeholder. Resolve it
  at the point of use, not once and cached: the nested Docker bridge and any
  user-created networks only exist after the sandbox has booted, so a value
  resolved earlier goes stale. `execs.EnvWithRuntimeDefaults`, `runcca.proxyEnv`,
  and `proxyenv.Resolve` (behind `proxyenv.Render`, and a snapshot build's
  `WriteVars`) are the three current call sites. `proxyenv.Render` is
  the known exception: it runs once at boot, so the long-lived units that read
  its file (dockerd, nix-daemon, the Xfce session) see the networks that existed
  then, and not the default Docker bridge, which appears later. Only the desktop
  session is affected, because it launches browsers that may address a
  container by its bridge IP.
- Where home is, when nobody is named. A sandbox whose manifest carries no user
  runs as this process's identity (ADR 0025 §5) — saying nothing about *who* is
  not knowing nothing about *where*. `EnvWithRuntimeDefaults` completes home
  from that identity's own account when no layer supplies one, which is what
  expands `%HOME%` in the image's PATH, defaults `HOME`, and gives `~` and the
  harness file installer somewhere to resolve to.
- Load the single immutable harness contract from `sandbox.json`'s image layer,
  which the control plane resolved at registration from the harness bundle's
  manifest labels, composed on the platform bundle's (ADR 26-10-16-423 §2 —
  there is no file inside the bundle). Commands and static files are
  image-owned; the sandbox manifest contributes selection and a non-secret
  project file overlay. Every sandbox is worked in: there is no harness mode
  (ADR 26-11-02-152 §2), and a bootstrap from before that still naming one,
  or an image configure command, has both ignored.
- Volume wiring is declarative and image-owned. The image's manifest lists the
  paths it needs persisted (`data`) or shared across the pool's sandboxes
  (`cache`) — for every harness that is the platform bundle's `10-platform`
  layer, `sandbox-agent/image.json`, which the server composes under the
  harness bundle's own (ADR 26-10-16-423 §2); the pool host mounts the primary volumes (`/.discobox/{data,cache,config,sources,secrets}`)
  and `boot`'s `Wire` wires each declared path onto its backing volume — in
  a container, bind when the target is empty, overlay (lower = image content)
  when it ships content; on a machine, a bind, after what the target
  held is moved in (`moveIn`, ADR 26-11-02-023 §2), unless a layout is
  recorded already (an imported container's tree, ADR 26-12-08-382 §3) — or, for a data path nested under an earlier mount, whatever that
  mount already holds there (a pool's shared `/nix` can hold an older image's
  nix daemon socket under `daemon-socket`, ADR 26-10-14-129). That rule decides
  a data volume's layout once, on the boot that first wires it, and every
  later boot keeps it whatever the target then holds: the target is whatever
  the current image put there, which a re-pin or a recreate changes, and a
  volume never converts between layouts (an upper is a diff over its lower).
  The record is `/.discobox/data/.layouts/<escaped target>`, outside every
  volume directory, since a bound volume's directory is the target itself;
  on a machine the same directory also holds a cache path's record, a
  source's (`source:<escaped target>`) and the `.adopted` marker
  (`adoptLegacyLayouts`), each written durably. A
  volume wired before records were kept is read from its directory — `upper`
  and `work` with the kernel's `work/work`, or the two alone and empty, is an
  overlay; anything else non-empty, a bind — and recorded. An
  `excludeFromExport` volume's record stays behind with it. An overlay's
  upperdir is given the target's own ownership and mode before the mount ([ADR 0107](../docs/adr/0107-homebrew-is-image-content-on-an-overlay-handed-to-a-group.md)), because overlayfs reports the
  *upperdir's* attributes for the merged root: left at the `0755` root-owned
  directory that creating it produces, every overlayed path would present as
  `root:root 0755` however the image built it, and the path's top level alone
  would reject writes that everything beneath it accepts. Cache paths are always a direct shared bind, never an overlay, because
  the cache volume is shared across concurrently running sandboxes. By default it
  is shared only with the ones running as the same uid: a cache path is backed by
  `/.discobox/cache/.users/<uid>/<target>`, because everything under it is
  chowned to the sandbox user and two clients of one server disagree about uids
  whenever their local accounts do (ADR 0094). A path that declares
  `"scope": "shared"` stays at `/.discobox/cache/<target>` and is one directory
  for the whole pool; `/nix` is the only one, being root-owned and
  content-addressed. This flow picks the partition rather than the pool host,
  since the uid is resolved here and may exist only in the image (ADR 0025 §4). A
  data path is unpartitioned — it is this sandbox's alone. Sources are
  bind-mounted from `/.discobox/sources/<slug>` onto the targets named in the
  manifest. See ADR 0007. Boot never walks home to fix ownership: each
  mountpoint is chowned as declared, the directories a nested path invents
  inside home on the way to it (`~/go/pkg` above `~/go/pkg/mod`) are given to
  the user as they are made (`mkdirAllOwned`), and `seedHome` chowns only the
  `/etc/skel` copy it puts into an empty home. What boot did not create keeps
  the owner it has: content an image ships under home, and a path declared
  under home with no `uid`, stay as the image left them. On a Docker pool every
  one of these volumes is a bind from one host filesystem, so a walk bounded by
  device would cross into all of them (#234).
- Homebrew ([ADR 0107](../docs/adr/0107-homebrew-is-image-content-on-an-overlay-handed-to-a-group.md)) is installed by the `brew` feature at
  `/home/linuxbrew/.linuxbrew` — the only prefix its
  bottles are built for, so any other makes every formula a source build — and
  `sandbox-agent/image.json` declares that prefix a `data` volume, so a
  sandbox's own `brew install` persists. The box's first boot chooses how the
  prefix is wired, by the rule above. If the box's first container started from
  a snapshot, the prefix holds the snapshot's Homebrew, so boot wires an
  overlay with the snapshot's tree as the lower layer. If that container
  started from the base image, the prefix is empty, so boot wires a plain bind
  and the feature installs into it. Later boots keep the choice, even when a
  new container starts from a different image. A machine gets a bind, and its
  first boot moves what the prefix already holds into the volume. Every box
  therefore has a Homebrew at the prefix without nix's seed machinery.
  ADR 0075 exists because `/nix` had to be a pool-shared *cache* volume, and a cache path is always a plain bind that
  would hide what the image shipped. Ownership cannot follow the usual route
  either: the sandbox user's uid is not known until boot, and a recursive
  chown across an overlay copies every inode into the sandbox's volume. So the
  tree is `root:brew`, group-writable, setgid, with `brew` in
  `additionalGroups` — boot adds whatever uid the sandbox runs as to the group,
  and the build's ownership stands unchanged. Bottle *downloads* land in Homebrew's
  default cache, `~/.cache/Homebrew`, on the `%HOME%/.cache` cache volume, so
  they are shared with the pool's same-uid sandboxes rather than pool-wide
  (ADR 0094); only the Cellar is per-sandbox. `HOMEBREW_NO_AUTO_UPDATE` is set because,
  on an overlay, brew's pre-install `git pull` of its own repository would copy
  the repository up, so `brew update` is not how formula data refreshes here — the JSON API is.
  A root sandbox (a manifest that named no user, ADR 0025 §5) gets a working
  brew rather than a refusal: Homebrew's root guard stands down inside a
  container, and every sandbox is one, so root simply installs root-owned kegs
  and the group arrangement is moot for it. Brew sits **after** `/usr/local/bin`
  on PATH, not before: that is where the image's required shims live, and
  `brew install docker` would otherwise replace the ADR 0044 `docker` shim for
  good, leaving a nested `docker build` to succeed against the wrong daemon.
  The hazard is narrowed rather than closed — `~/.npm-global/bin`, `~/.local/bin`,
  `~/.cargo/bin`, `~/go/bin` and the nix profiles all still precede `/usr/local/bin`, so a `docker` CLI
  installed through any user prefix disarms ADR 0044 the same way.
- A source's origin is never in the sandbox's filesystem: it is a URL, the
  runtime-config document's `originUrl`, which `sourceconverge` clones from
  (ADR 0126 §4). For every source a client delivers it is the pool's
  git-origins route at `git.discobox.internal`, which the pool proxy answers by
  forwarding to its pool agent (ADR 26-10-08-561). A fetch takes the proxy
  route every other request does. Nothing is bound at `/.discobox/origins`.
- What the checkout calls that remote is the manifest's `poolRemote`
  ([ADR 26-10-10-545](../docs/adr/26-10-10-545-git-reaches-a-pool-only-from-a-client-and-is-cached-there-per-remote.md) §6).
  When it is set — `discobox`, for a source delivered into the pool's cache —
  the clone is made under that name, and `configureOrigin` then makes the
  checkout read as a clone of the source's own remote: it fetches the
  namespace's `refs/remotes/origin/*` from the pool once, points `origin` at
  the manifest's `upstreamUrl`, and has the branch track `origin/<branch>` when
  the remote has it. A delivery carries no symbolic refs, so `origin/HEAD` is
  written from the manifest's `defaultBranch` (the branch the client last saw
  the remote's HEAD name) when that branch was delivered, and left unset
  otherwise; nothing asks the remote. A source with no remote has the pool remote alone, and
  its branch tracks that. Every pass asserts only the pool remote's URL and
  credential helper; `origin` is the sandbox's from materialization on. When
  `poolRemote` is absent — a source delivered before that — the pool is
  `origin` and the source's remote is added as `upstream`.
- Install ordinary harness files literally. Only declared credential documents
  resolve exact `{"$secret":"ENV_NAME"}` objects against the current sentinel
  map, using JSON encoding; no executable file templates or sandbox-config
  context exists.
- `workingDir` is the directory this sandbox's terminals start in, resolved by
  the exec layer that starts them (`execs.Manager.DefaultWorkdir`): the
  directory the create named inside the primary source to start in
  (`sandbox.json`'s `workingDirectory`, ADR 26-10-15-664 §3), else the primary
  source's target when there is one, the working root when there is not. What
  the repository declares — services, tools, `.discobox/skills` — is read from
  the source's own directory (`execs.Manager.SourceRoot`) whichever it is. It is
  what a harness that gates work on directory trust is told to trust. It is not
  derived from `sources`: a source-less sandbox — `discobox run` with nothing to
  clone — would then trust nothing, and its harness
  would open on a trust prompt for the directory it is already sitting in.
- Skills are copied, never reconciled, from three sources in order: the image's
  (`BuiltinSkillsDir`), the repository's `.discobox/skills`, and the ones the
  sandbox was created with (`sandbox.json`'s `skills`, written from content).
  Each later one wins on a name it shares with an earlier one, file by file;
  none deletes. They are installed once — on the primary terminal's first
  launch — and from then on the copies are the harness's files: it prunes,
  renames, and rewrites them, and restoring them underneath it would undo that.
  Nothing re-reads them afterwards, so a skill added to the repository later
  reaches a new sandbox, not this one. The created-with skills are validated
  again before anything is written under home. See ADR 0072 and ADR
  26-10-09-395.
- Skills sources (`sandbox.json`'s `skillsSources`) are linked, not copied, on
  that same launch and after every copy: each directory, in order, links every
  subdirectory holding a `SKILL.md` into both skill directories (a symbolic
  link; a directory junction on Windows), replacing whatever an earlier layer
  or directory put at that name. A link is the point: an edit lands in the
  skills source's checkout, where it is committed and pushed back. An existing
  link is removed as a link, never walked, so replacing one never deletes from
  another checkout. A directory the checkout lacks fails the launch, as an
  unreadable skills directory does. See ADR 26-10-14-294.
- A skills source is checked out below home, its target home-relative
  (`~/.discobox/skill-sources/<name>`) in `sandbox.json` and in every
  runtime-config document. It is expanded once, where each is read: boot's
  `provision` against the home it resolved, the agent's runtime against the
  run user's home (`runUserHome`), and `sourceconverge.Converge` for each
  document, which the intake keeps as delivered so a retry still compares
  equal. Nothing past those reads a `~`. Convergence creates such a target, and
  the directories between home and it, for the user, refusing a link on the
  way; a container's is already bound there at boot. A home that does not
  resolve leaves the target unexpanded, and converging it fails naming why.
  See ADR 26-11-01-692.
- Treat the unit manager as the source of truth for terminal unit liveness —
  systemd on Linux, the agent's own `Supervisor` elsewhere (see
  [Supervision](#supervision)). Runtime JSON
  files identify known terminals; reconciliation joins those files with unit
  status and shim status. That join is driven by notifications, never a timer
  ([ADR 0115](../docs/adr/0115-exec-state-converges-on-notifications-not-a-poll.md)):
  `execs.Watcher` reconciles one exec when its runtime file changes — the shim
  writing its own exit — and when systemd reports a change to its unit, which is
  the only way to see an end the shim did not survive. It sweeps once at
  startup, and on an interval only when no subscription could be established.
  Readers of that file take no lock, so every
  write replaces it whole — staged beside it, then renamed over it — and a
  reader never meets one truncated or one record spliced with another's tail.
  The shim's write is the sole accurate source of an **exit status**: a
  transient unit is collected as it dies, so its `ExecMainStatus` reads zero by
  the time anything can query it. What systemd is authoritative for is whether
  the unit is still *there*. Durable database-only exec records must be reconciled
  before they are returned: restore manager-owned runtime/socket paths, and do
  not preserve stale `starting` or `running` state when the unit is gone. "Gone"
  means unloaded, not inactive: `systemctl show` succeeds for a unit systemd
  never heard of and calls it inactive, so `UnitStatus.Loaded` — not a status
  error — is what demotes a vanished exec to `lost`. For a terminal, `exited`/
  `failed`/`lost` means "not running, revivable" rather than gone: its exec id
  is a durable identity, and attach/start relaunches it in place (ADR 0038).
  An observation is a read-modify-write, and asking systemd what became of a
  unit costs a D-Bus round trip, so its write is a compare-and-swap: under a
  per-exec record lock it re-reads the runtime file and drops its conclusion
  when the record moved on — a newer unit generation, a run that started or
  settled (`lost` included) since it was read, or an exec that was deleted. Every write to that file takes the same lock,
  in whichever process: the agent, a shim, or a rex keeper. The lock is a
  file beside the record (`<record>.writelock`, root `internal/filelock`). A
  refresh of a settled record writes only the database row, so it takes no
  file lock and makes no lock file. A lock file is never removed, `Delete`
  included, because a writer that holds a removed one excludes nobody. It
  stays in the runtime directory until a reboot. Without the lock a run's exit written between the
  agent's re-read and its write is written back over, and the run reads `lost`
  once its unit goes. The agent holds it across no systemd or shim call. Stop, Relaunch and Delete
  are what it guards: each stops a unit, which is itself what makes systemd
  report the change the observation came from, so "no longer loaded" routinely
  arrives after the record says stopped, starting, or nothing. Writing it
  anyway pins the exec at `lost` — a service reading `failed` for the life of
  the sandbox, since a settled record is never reconciled again — or brings a
  deleted exec back.
- Resolve an exec's workdir after its run user and env, never before: an empty
  request takes the sandbox's configured default (the primary source
  directory), a relative path joins the working root, and a leading `~`/`~/`
  expands against the run user's home directory (`execs.HomeDir`, shared with
  the terminal layer so the two cannot disagree). `~` is how a caller outside
  the sandbox — the SSH ingress, whose sessions must start where a login shell
  would — names a path only the sandbox can resolve. An unresolvable `~` is an
  error, not a fallback to the default: silently starting somewhere else is
  what puts `scp` uploads in the source tree.
- Keep terminal and exec history local. The SQLite store records append-only
  lifecycle events, latest observed runtime state, and retained opaque resource
  samples, but REST runtime state should be derived from runtime/systemd/shim
  observations instead of an in-memory cache.
- The agent credentials endpoint is loopback-only and carries no token, for the
  same reason the hook socket has none: everything inside the sandbox is equally
  untrusted, so a secret shared between in-sandbox processes authenticates
  nothing. Authority comes from the mTLS client certificate one hop out, which
  no in-sandbox process can forge without already having root here — at which
  point it has the listener too. A sandbox with no staged proxy material simply
  does not bring the endpoint up; that is not a startup failure.
- No protocol call carries a credential's value. A granted credential reaches
  the sandbox the way any sandbox secret does — a sentinel in its variable,
  which the egress swaps on the routes its secret and its binding allow
  ([ADR 26-10-27-880](../docs/adr/26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md)) —
  so the relay asks, lists and waits, and never hands anything out.
- The CLI is a real binary, not an `argv[0]` personality of `discobox-sandbox-agent`
  the way `discobox-power` is. It is the client of a portable protocol
  and is meant to leave for its own repository, so it must not be welded to the
  runtime that serves it: it depends only on the stdlib-only `agentcreds`
  package. `execs.EnvWithRuntimeDefaults` advertises the endpoint through
  `agentcreds.URLEnv` so a harness can find it without the address being
  compiled into anything but a default.
- The status endpoint (`GET .../status`, `status:read` scope) is answered
  fresh on every request from the authenticated caller — pool-agent's standing
  poll loop, per ADR 0030 — with one exception, `ports`. Sandbox-agent never
  pushes status anywhere on its own initiative, consistent with the boundary
  rule above.
- The pool agent reduces a status before it reports it, so most of a status is
  served only to a client that asks for it while the sandbox runs
  ([ADR 26-12-31-025](../docs/adr/26-12-31-025-a-sandboxs-periodic-reports-live-in-tables-of-their-own.md) §6). `only=ports` answers the ports
  alone. It runs no Git command and reads no process, because a client asks for
  it every few seconds. A member that a listing must show, or that the server
  must act on, is also added to [`pkg/agentreport`](../pkg/agentreport). The
  scope is told by the whole route, so it reads no exec or service named
  `status`.
- `ports` is that exception, and the reason is specific to it
  ([ADR 0046](../docs/adr/0046-listening-ports-are-polled-and-probed-in-the-background.md)):
  what a listening port speaks can only be learned by connecting to a user's
  process and writing a request at it, and the answer does not change while
  that socket lives. So `ports.Watcher` scans and probes on its own interval —
  every 5 s — caches each result against the socket inodes behind the port, and the handler
  reports its snapshot. Discovery is a socket-table read (`/proc/net/{tcp,udp}{,6}` on Linux) filtered
  by the uid `execs.Manager.ResolveUser` returns — never a uid derived some other way,
  and never the manifest layer unresolved (see [REVIEW.md](REVIEW.md)) — so a
  port belongs to the sandbox's own processes by construction rather than by a
  guess about which ports are "user" ports. A new component wanting the same
  exemption needs the same argument; this is not a precedent for caching status
  in general.
- **The uid filter is not widened; a declaration is what covers what it cannot
  see** ([ADR 0076](../docs/adr/0076-a-service-may-declare-a-port-discovery-cannot-see.md)).
  A port published by a nested container or bound by a socket-activated unit is
  root's socket, so the filter excludes it however plainly the sandbox's own
  work is behind it — and dropping the filter would report sshd and every image
  daemon beside it. A service declaring `ports:` is the missing fact, because it
  is intent rather than an observation. Declared ports are folded into the same
  state map, probed like any other (connecting does not care who owns the far
  end), and marked `declared`; `addresses` stays what the scan actually saw, so
  the record never claims the sandbox user is listening somewhere it is not. A
  declared port is listed while it is declared, not while its service runs: the
  script that publishes one has usually exited by the time the port matters.
- A **service is the second typed layer over `execs`**, and the rules that make
  it one are worth stating separately from the terminal's. It is declared in the
  repository, not in the manifest: nothing about pool-agent, `sandbox.json`, or
  sandbox creation knows services exist, and the sandbox discovers them from
  inside itself once it is running. Its exec id is a durable identity the way a
  terminal's is (ADR 0038), so `Restart` is `execs.Relaunch` plus `Start` under
  the same id and a client keyed on it keeps its place. Nothing supervises it:
  a service that exits is reported with its exit status and left alone
  (ADR 0070 §4), so there is no desired state to persist and no reconcile loop
  to run. And it runs on **pipes, never a PTY** — a service's output is read
  after the fact, and `frame.Stdout`/`frame.Stderr` stay distinct all the way to
  `discobox admin service logs`.
- `execs.Manager.Stop` is not `Delete`. Stop ends the run, removes the shim's
  socket so an attach reports the session gone rather than dialing a dead one,
  and marks the record `stopped`; Delete also discards the record — runtime
  file, durable `ExecRecord` and `ExecState` — and the transcript, keeping only
  the events, which are history and expire by age ([Exec history](#exec-history)). A durable record left behind reads exactly
  like an exec a reboot stranded, so it would be listed again as `lost`, and
  since `SaveExecRecord` never overwrites, an id created again (the primary
  terminal's is fixed) would keep the deleted exec's identity. The record goes
  first, because it is the removal that can fail: a failed Delete leaves an
  ended exec with its record whole, which a retry finishes. Deletion is
  recorded on the per-exec record lock, under which the observed status row is
  also written, so an observation or lifecycle write already in flight
  recreates neither the file nor the row; only Create clears it. The
  `stopped` flag is written at the one place a stop is
  requested because it cannot be inferred afterwards — a stopped process and one
  killed by a signal it did not choose leave the same record — and it is
  persisted (`ExecState.Stopped`) because the runtime file carrying it is on
  tmpfs, so after a reboot the record is all there is. Without it a sweep finds
  the unit gone and calls the exec `lost`, which is true of a unit that vanished
  underneath a live exec and wrong for one that was asked to stop.
- A terminal is one primitive: an exec created in harness mode. The `terminal`
  layer resolves the image harness (or the `shell` fallback harness — a login
  shell — when the image has no harness, or when the manifest declares a
  harness with no command, which is the control plane's way of naming that
  same shell without knowing which shell the run user has: ADR 0032), applies
  image/project files and hooks,
  injects the hook/terminal env, then calls `execs.Manager` with `TTY`,
  `harnessId`/`primary` metadata and `Shell: true`. A nonempty harness command
  becomes `StartupCommand`; an empty command means that this login shell is
  already the harness, whether it has a registered config ID or is the literal
  `shell` fallback. On Linux a primary's startup is composed with the platform
  runner, which runs the source's pre-harness gate and reports how the harness
  ended (see [the launch gate](#harness-runner-and-launch-gate)); a primary that
  types nothing is composed only when the source has a gate, and that empty
  continuation returns to the original shell. Startup is typed in
  once the shell's line editor has taken the
  terminal (`procio.WaitForLineEditor`). Written the instant the process starts,
  those bytes reach a PTY whose ECHO is still on: the kernel echoes them and the
  editor then displays the same line again when it reads them, so the command
  lands on screen twice, once above the prompt and once on it. It is a poll
  because Linux offers nothing to wait on — a PTY in packet mode is documented
  to report slave state changes as `TIOCPKT_IOCTL`, but that bit is BSD's and is
  not implemented here, verified against a real shell. A shell was measured
  taking ~10ms to prep, about ten checks; the wait is capped, and a program that
  never takes the terminal is written to anyway. `execs.Manager` never learns what a harness is;
  `StartupCommand` is a generic exec-primitive capability, not a harness concept.
  One `execs.Manager` runtime backs both plain execs and terminals.
- A terminal's exec id is its durable identity (ADR 0038). Attaching to or
  starting an ended terminal — its own id or the virtual `primary` alias —
  revives it in place: `terminal.Service.Revive` re-resolves env/secrets and
  the sandbox's harness and its relaunch command, and for the primary rewrites
  the prompt file its wrapper reads (`terminal.PromptFileEnv`, ADR
  26-12-01-209 §1); another terminal keeps the file its create request left,
  which a reboot takes. Nothing is typed after the relaunch command. On rex,
  a restore brings a harness terminal back first, and revive is what starts
  one that rex could not ([Restore](#restore)).
  It runs the sandbox's harness, not the `harnessId` the record names: a
  config ID is local to a server (ADR 0123), so a transferred discobox's
  records carry the source server's. It re-ensures hooks and
  files, and calls the generic `execs.Manager.Relaunch`, which fences the old
  run and starts a fresh transient unit generation (`discobox-exec-<id>-g<N>`)
  under the same exec id, socket, and runtime paths. Exec fields describe the
  current run, except the metadata (`harnessId`, `primary`), which is the
  terminal's identity: written once at create (`SaveExecRecord` never
  overwrites) and never by a relaunch, so `harnessId` is the harness the
  terminal was created for, which a transferred discobox's revived terminal
  no longer runs. Per-run history is in the append-only event log and
  transcript store, for 14 days ([Exec history](#exec-history)). Plain execs are never revived. `EnsurePrimary` revives the
  newest dead primary record on later boots instead of creating a sibling, so
  the session list holds one entry per terminal identity. A primary whose
  launch ran nothing is launched again by the same boot
  (`Exec.NeverRan`, [Supervision](#supervision)), and keeps any wake it had
  been handed. A terminal whose record shows no launch ever ran (`Exec.HasRun`) is revived
  with the harness's run command, not its relaunch command, and with what its
  create request added to the environment. The agent keeps that addition in
  memory only. A primary must also not be recorded as launched.
  `Service.Start` records that for every start of the primary that ran. It
  writes the mark once, and logs a failed write rather than failing the start,
  because a client starts the running primary on every attach.
- A harness terminal never execs the harness binary directly. `execs.Manager`
  resolves `Shell: true` to the run user's login shell (as for a plain `shell:
  true` exec) and reports that shell as the exec's `Command` — what is literally
  executed. `StartupCommand`, when set, is a second argv the shim types into that
  shell's PTY once it starts, quoted with `execs.QuoteShellCommand` and followed
  by a newline, exactly as if the user had typed it at the prompt: the harness
  therefore runs as the shell's foreground job, not as the exec's own process.
  The bytes need no handshake to arrive — the PTY's cooked-mode input queue
  holds them until the shell's own first read, regardless of profile/rc timing
  — and the bounded line-editor wait above exists only so they are not echoed
  twice. This is why Ctrl-Z can suspend a harness at all: see the orphaned
  process group rule below. `SandboxExec.command` and `.startupCommand` report
  the two argvs separately; CLI/API display prefers `startupCommand` when set.

## Builds Leave the Sandbox

`docker build` runs on the pool's shared BuildKit, not this sandbox's dockerd
([ADR 0044](../docs/adr/0044-builds-run-on-a-pool-shared-buildkit.md); the pool
side is in [pool-agent/DESIGN.md](../pool-agent/DESIGN.md)). The pieces here:

- `dockercache` rewrites `docker build` onto a buildx `remote` instance and
  brings the result back through the pool registry. It pushes to a name
  synthesized per build, pulls it back, and applies the user's tags locally.
  The registry is `registry.discobox.internal`, a host the pool proxy answers
  ([ADR 26-10-29-160](../docs/adr/26-10-29-160-a-sandbox-reaches-its-pools-build-registry-at-a-host-its-pool-proxy-answers.md)):
  dockerd reaches it over HTTPS through the egress proxy like any registry,
  trusting the MITM CA it already trusts, and is admitted to this sandbox's
  namespace alone — its ID, which the shim reads from `sandbox.json`. Every
  name the shim pushes or points a build at is under it; with no ID to read,
  the build is left to run here.
  Attestations are disabled unless asked for: buildx attests provenance
  whenever the output is a registry, and that provenance describes the build
  rather than its result, so identical content would otherwise get a different
  image ID in every sandbox. A tagged build's synthesized name is removed
  however the build ends; an untagged one keeps it, because removing an image's
  last reference deletes the image and there is no way to untag a pulled image
  into the `<none>:<none>` entry a local build leaves.
- Local base images are published and redirected. The pool builder has no
  access to this daemon's image store, so `FROM discobox-sandbox-agent:local`
  normalises to docker.io/library and goes to Hub — the one way a pool-shared
  build visibly is not a local one. The shim scans the build's `FROM`
  instructions (`localbase.go`), and for each reference that names no registry
  and exists locally, pushes it into this sandbox's registry namespace and adds
  `--build-context <ref>=docker-image://<that>`, which BuildKit's frontend
  resolves before it resolves an image. The push is metadata for anything the
  pool built, since the registry already holds its layers. It is here rather
  than in the mediator because the mediator cannot see a build's sources
  (ADR 0044); it degrades to leaving the build untouched at every step. See
  ADR 0047.
- Tagging retries. `docker tag` is not atomic in the containerd image store —
  the daemon creates the record, and finding the name taken, deletes it and
  creates it again — so two builds tagging one name with different targets can
  interleave and leave the loser with `AlreadyExists`. Bringing the result back
  through the registry is what exposes this: a local `docker build -t` names
  the image as part of the build, while this shim tags it afterwards. `task
  dev`'s image watcher rebuilding a `:local` image alongside a hand-run build
  is the case that hits it.
- `discobox-buildkit-bridge.service` is a second `proxy/bridge` instance —
  `127.0.0.1:17082` to the pool mediator over mTLS — for the same reason the
  proxy bridge exists at all: buildx would otherwise need the sandbox's client
  certificate, and the sandbox user cannot read a key only root should hold.
- `daemon.json` names the DNS stub's address (`sandboxconfig.SandboxDNSAddress`)
  as the nested containers' name server. The sandbox's own `nameserver` is
  Docker's loopback `127.0.0.11`, which the nested daemon discards, so its
  default bridge would otherwise fall back to public resolvers the sandbox
  cannot reach; its user-defined networks' embedded resolvers forward there
  too. `dnsstub`'s tests hold the two to the same address.

The sandbox's own dockerd still runs builds for anything not rewritten — a
direct `docker buildx` — so `runcca`'s handling of BuildKit's `runc run` path
below remains load-bearing.

## Trust Store on the Boot Path

`discobox-trust-ca.service` is ordered `Before=discobox-sandbox-agent.service`,
so nothing about a sandbox exists — no agent, no primary terminal, nothing to
attach to — until it finishes. It is therefore held to a different standard than
the rest of the boot: it must be proportional to the CAs it is actually adding.

It does not run `update-ca-certificates`. That tool rebuilds the whole store at
a flat ~0.8s whether it is adding one certificate or 150, measured at 1.7s of a
~4.2s wait for an attachable terminal. Instead:

- The image ships the finished system store at **`/opt/discobox/ca-certificates`**,
  built by core's `prebuild-ca-store.sh`, a copy of `update-ca-certificates` with
  `ETCCERTSDIR` redirected there.
- At boot `discobox-ca-anchor -store /etc/ssl/certs` seeds what is missing from
  it, appends every anchor to the bundle, and hashes only the anchors
  (`runcca.MaterializeTrustStore`). ~85ms.

Two constraints on any change here:

- **The prebuilt store cannot live at `/etc/ssl/certs`.** `runcca` bind-mounts a
  staging directory over that path in every container this sandbox's dockerd
  starts, *including BuildKit's*, so a build running inside a sandbox writes
  there into the mount and loses it at layer commit. That is why anything
  built for the store goes under `/opt`.
- **An existing bundle is never replaced.** A nested sandbox boots with one its
  host's wrapper already placed, carrying the host's CA; overwriting it with the
  image's cuts off the egress path the outer proxy owns. Anchors are appended to
  whatever is there. The same rule is what lets a provider's machine keep its
  trust store: it has no prebuilt store to seed from and a finished bundle of
  its own, any CA its provider installed in it, so Discobox's CA joins it and
  the provider's certificates and links stay as they were (ADR 26-10-16-423 §9).

NSS reads the same bundle. The image replaces NSS's built-in roots module,
`libnssckbi.so`, with p11-kit's trust module (a `dpkg-divert` into a
directory of its own, so neither a libnss3 upgrade nor `ldconfig`, which
would link the soname back to the diverted file, can undo it; the browser
feature's check re-applies it if anything does), and that module serves
`/etc/ssl/certs/ca-certificates.crt`. Chromium, which on Linux takes its roots
from NSS only, therefore trusts every anchor the boot step appends, with no
per-user nssdb import.

The MITM CA itself arrives in the pool's runtime-config document, after the
agent is up, so on a sandbox's first boot the unit's condition fails and the
ordering above holds nothing; the intake starts the unit once the CA is in place
and before it publishes readiness. Every later boot finds the CA the intake
wrote and runs it in place as described.

Subject hashes come from `openssl x509 -hash`, not from Go. The value is a
digest over a canonicalized subject encoding, and getting it subtly wrong would
misplace a link on the path that decides what the sandbox trusts, to save one
10ms exec.

## Development Images

`task build` is the no-argument build entry point for binaries and all local
images and bundles. `task build:images` builds the sandbox base image, the
pool, agent and platform bundles, and each included harness's bundle. No harness
and no sandbox is an image of its own (ADR 26-10-16-423 §10).

`task dev` starts `internal/cmd/discobox-docker-image-watch`, which initially
builds the sandbox base image, the agent, pool and platform bundles, and for Codex,
Claude Code, OpenCode, Copilot, omp, pi, and Shell the bundle
(`discobox-harness-<name>`, `DISCOBOX_HARNESS_<NAME>_BUNDLE`). The bundles are
`FROM scratch`. The watcher tracks shared Docker/runtime inputs plus this
folder's own `image.json` (the platform's manifest layer) and each harness
folder, which is its feature. A harness-specific change rebuilds only that
harness's bundle. Every successful build writes its content-addressed
development reference to `.env` (`DISCOBOX_PLATFORM_BUNDLE` for the platform
bundle). On Linux (copy-mode) a bundle
never enters a Docker daemon, since nothing runs it: the watcher exports it
with `docker buildx build --output type=oci` to
`build/assets/<name>/<hex>.tar`, an OCI image layout named by the manifest
digest its index lists, and its `.env` reference is a dev tag of that digest.
The server reads the bundle's labels from that layout and serves its blobs to
pools from it (ADR 26-10-16-423 §13). The OCI exporter needs the containerd
image store (or a buildx builder other than the `docker` driver); on the
classic store every bundle export fails, and buildx says why. On macOS and
Windows (build-mode) a bundle is recorded as its build, content-addressed over
its inputs: the server builds it on the first pool daemon it converges, saves
it from that daemon as a layout of its own (`server/internal/devbundles`), and
seeds the built-in harnesses onto it and resolves the platform again; until
then its labels come from the manifest's build arguments and no box can be
created on it. The watcher atomically writes the complete reference-to-image-ID
set, with each bundle's reference and its digest and layout or its build, as
`.tmp/discobox-dev-images.json` and enables development image synchronization
in `.env`. On restart the server converges that manifest onto every Docker
daemon before reconciling its pool-agent container, so local-VM, cloud, exec,
and host-Docker providers use the same development images without a registry.

## Harness credential documents

A harness declares which of its files are credential documents. The
declaration is `config.Harness.Declaration`, which comes from
`harness.credentialFiles` and `credentialSettings` in the harness's bundle.
Each `{"$secret": NAME}` leaf in a credential document resolves to the box's
sentinel for that variable. A leaf resolves only where the document's schema
types the leaf as a secret ([`pkg/harnesscred`](../pkg/harnesscred/DESIGN.md)).

- **A `sandbox.json` from an earlier release declares them in `saveBack`.**
  When `harness.credentialFiles` is absent and `harness.saveBack` is there,
  the agent takes `credentialFiles` and `credentialSettings` from `saveBack`
  and nothing else of it (`sandboxconfig.Harness.CredentialDeclaration`; the
  sponsor's decision on PR #2639, beside ADR 26-12-18-506 §6). This agent boots on such a file in two cases. A pool not
  yet upgraded built the box for a server that had already pinned it to this
  agent, while servers are upgraded one at a time. Or a machine pool resumed
  a box on the bootstrap it recorded before the upgrade. Without the
  fallback, the agent would write the box's credential documents as literal
  files. The server reads a config's declaration by the same rule
  (`HarnessConfig.CredentialDeclaration`).

Nothing reads a harness's files out of a box. Save-back, and the capture that
fed it, are removed
([ADR 26-12-18-506](../docs/adr/26-12-18-506-save-back-is-removed-and-what-it-saved-stays-with-its-config.md)
§1). An older agent kept its capture state in `/run/discobox/harness-capture`
and in the `harness-capture` directory beside its database. An agent of this
release empties both directories when it starts (`terminal.RemoveCaptureState`).
Before it empties them, the agent adds the sentinels that the older agent
recorded in its capture checkpoint to the sentinel history
(`terminal.ImportCaptureSentinels`, ADR 26-12-18-506 §5, which covers the
restore loop, the lock, and the sentinel history). So the restore loop knows
a credential file that still holds one of those sentinels holds nothing of the
box's own. Boot still keeps the `harness-capture`
directory out of an export, for a box that stopped before its agent was
upgraded.

```mermaid
flowchart LR
  install["FileInstaller.EnsureInstalled<br/>(terminal create, revive)"] --> lock["harness-capture.lock"]
  restore["RestoreSecretFiles<br/>(every 30 s)"] --> lock
  restore --> command["bundle's restore command<br/>(sign-ins, databases)"]
  command -->|"only when something differs"| lock
  launchers["launchers' init and<br/>restore command"] --> lock
  install --> history["SentinelHistory<br/>(harness-sentinels.json beside the agent DB)"]
  restore --> history
  history --> context["~/.config/discobox/harness-sentinels.json"]
  context --> launchers
```

- **The lock.** The install, the restore loop, and the launchers' credential
  writers all take the lock file `~/.config/discobox/harness-capture.lock`
  (`terminal/credentiallock.go`). An install with nothing to do takes no
  lock: a harness with no files, no sentinel, no sign-in, and no launchers'
  context to take back, such as the shell harness of a box with no
  credentials, never opens the home's `.config/discobox`. The lock file keeps its old capture name
  because every bundle's launcher takes it at that path, an older bundle's
  launcher too. The agent opens the lock file through `os.Root`, so opening it
  never follows a symlink out of the home, and fails on a symlink with an
  absolute target. An install
  waits up to 3 minutes for the lock, the longest a restore command may run,
  since a command holds it while a CLI rewrites its store. It waits only while
  another writer holds the lock, and fails at once on any other error. A restore doesn't wait: it tries again at its next
  tick.
- **The sentinel history** (`terminal/sentinels.go`, `SentinelHistory`). The
  agent records each sentinel it delivers. It keeps 32 sentinels per variable,
  and drops the oldest first, for at most 128 variables. The agent stores the
  history in `harness-sentinels.json` beside its database, with mode 0600.
  The run user cannot write the agent's own state, so no value the user adds
  can make the restore loop remove a login. The history file outlives the
  agent and the box's restarts, because a home keeps an earlier sentinel
  across both. The history file travels in an export together with the home
  whose files hold those sentinels. A sentinel that the history has dropped
  reads as the box's own. So when the bounds drop a sentinel, the restore loop
  keeps an entry that holds it once nothing is delivered in its place.
- **The launchers' context.** At every install and every restore tick, the
  agent publishes `~/.config/discobox/harness-sentinels.json` for the
  launchers. The agent publishes it for every harness, including a harness
  with no credential document. The file holds the current `sentinels`, every
  sentinel the agent delivered (`knownSentinels`), and the variables'
  `metadata`, which names sign-ins. The agent writes the file while there is
  something to put in it, and also while the file exists, so a sign-out
  reaches the launcher. Nothing in the file is a credential.
- **The restore loop** (`terminal/secretfiles.go`, ADR 26-12-23-117).
  `harnesscred.Declaration.Restore` decides what each declared credential
  document should hold. A login is delivered when the box has a sentinel for
  it now. The loop writes back a delivered entry when any value Discobox
  writes there differs or is gone, apart from the values the bundle declares
  its CLI derives (`credentialSettings[].derived`). It writes the other typed
  values the document sets with it. It removes the fields the CLI would use
  instead (`credentialSettings[].competing`), in any declared credential
  document, unless every secret in the field is a current sentinel. It removes an entry
  that is no longer delivered and holds only earlier sentinels, and deletes a
  file left with nothing but what Discobox wrote. Everything else in the file
  stays. The loop leaves alone a createOnly file, a file that is no longer
  JSON, and a document whose schema types no field, like Copilot's
  `config.json`.
- **A restore never widens a file or leaves the home.** A rewritten file keeps
  its permissions. The agent follows a symlink on a credential document's path
  while it stays in the home, whether its target is relative or absolute, and
  writes where it leads, so the link stays. A file that a link takes out of
  the home is neither read nor written, because the agent reads as root. The
  agent warns about it, and terminal create and revive carry on. They carry on
  too past a failure in a declared file the harness is not given. A file that changed
  between the read and the rename is left for the next pass, since a CLI
  writes it without the lock.
- **The bundle's restore command** (`terminal/restorecommand.go`,
  `harness.credentialRestoreCommand`). After the files, the agent runs the
  command as the box's user in their home, once the launchers' context has
  been published. The command reads without the lock, takes it only when
  something differs, and writes. The agent holds no lock while it runs, runs
  one pass at a time, discards what it prints, and kills its process group
  after 3 minutes.
- **The install applies the loop's rules.** `EnsureInstalled` restores each
  credential document the same way, and also writes the delivered document's
  literal fields.
- **A harness file that is not a credential document is written when it
  changes.** The install writes such a file when it is missing, or when its
  delivered content differs from what the agent last wrote at its path. The
  agent keeps the digest of what it last wrote at each path in
  `harness-files.json` beside its database (`terminal/installedfiles.go`,
  `InstalledFiles`). The run user cannot write that file, and it is on the
  box's data volume, so a repair keeps it. An edit made in the box, such as
  to `.claude/settings.json`, lasts through every terminal and every restart
  of the agent, until the harness config changes the file.
  A record the agent can't write down doesn't stop a launch. The agent logs a
  warning and launches the harness with the file already written. A later
  launch may write that file again, over an edit made in the box since.
- **A box built before this release has its harness files written once.**
  Such a box has no `harness-files.json`, so no path has a digest. At the
  box's first launch on this release's agent, the agent writes every harness
  file that is not a credential document, over any edit made in the box,
  such as to `.claude/settings.json`. A create-only file that already exists
  is the exception: the agent never writes over it. After that launch each
  file has a digest, and an edit lasts until the harness config changes the
  file. The sponsor accepted this one-time overwrite on PR #2639 (comment
  7955732616), rather than seeding the record from the older agent's
  save-back checkpoint. The amendment in #2770 records it in
  [ADR 26-12-18-506](../docs/adr/26-12-18-506-save-back-is-removed-and-what-it-saved-stays-with-its-config.md)
  §5 and its Consequences.
- **A box owns an untyped document once the document exists.** An untyped
  document is a credential document whose `credentialSettings` types no
  field, like Copilot's `config.json`. The install writes an untyped document
  only where no file exists yet, because nothing in the file tells a
  delivered file from one that a `/login` wrote into.

## Runtime Rules

- **Every sandbox is worked in.** It launches a primary terminal, starts the
  repository's declared services, and powers itself off when idle; there is no
  mode in which it does less ([ADR 26-11-02-152](../docs/adr/26-11-02-152-a-harness-is-set-up-in-the-box-it-runs-in-and-configure-is-removed.md)
  retired the one that did).
- **The sandbox serves its own repositories** (`server/git.go`,
  [ADR 0126 §4](../docs/adr/0126-a-sandbox-does-not-share-a-host-or-a-filesystem-with-its-pool.md)).
  `.../git-repositories/{slug}.git` runs `git http-backend` through the shared
  [`gitbackend`](../pkg/gitbackend) bridge against the checkout of the source
  named `slug`, as the sandbox's user (the identity `agentstatus` already runs
  git as), with a push updating the checked-out branch in place
  (`updateInstead`). This is what a Git client fetches and a client clones
  and pushes through; the pool forwards its worktree route here. A fetch takes
  `sandbox:read` and a push `sandbox:write`, decided from the route segment
  before any suffix rule, since a slug may read like another route. A slug
  resolves only among this sandbox's sources, so no name reaches another
  sandbox or any other directory; a checkout that has not arrived — a
  source before its client delivers it — is not found. Each request
  holds the idle stop while it runs.
- Every sandbox has a default terminal: on sandbox start the harness always
  launches exactly one primary terminal (`terminal.Service.EnsurePrimary`), so
  clients such as `discobox run` can rely on one existing and attach to it. The
  first start runs the resolved harness; later starts run the harness's
  `relaunchCommand` to resume the previous session. Neither types the prompt
  (ADR 26-12-01-209): before every launch the agent writes it, words joined
  with single spaces, to a file the run user alone can read
  (`/run/discobox/prompts/<terminal id>` on Linux, beside the terminals'
  runtime directory) and names it in the primary's `DISCOBOX_PROMPT_FILE`,
  where the wrapper reads it whatever its size; a box with no prompt gets
  neither, and a stale file is removed. A resuming wrapper ignores it. A
  terminal created through the API takes a `prompt` the same way and no
  arguments: a command with arguments is a plain exec. A shell terminal
  refuses one, and deleting a terminal removes its file. First-vs-subsequent is decided by a durable
  marker in the SQLite store (`AgentState`), so it survives restarts. When no
  harness is configured the primary terminal is a login shell (harness id `shell`)
  and gets no prompt, since a shell would run it as a command. The
  launched exec is tagged `primary` in metadata by the sandbox-agent; that tag
  cannot be requested through the terminal create API.
- Bringing a terminal up is single-flighted, keyed by what is being brought up
  (`Service.singleFlightLaunch`). Boot launches the primary from a goroutine
  started just before the HTTP server serves, and clients attach without first
  polling for a terminal (ADR 0039), so boot and a first attach overlap by
  construction. Both a first launch and a revive are check-then-act over records
  nothing else serializes — `execs.Manager` keeps no in-process lock and `List`
  re-reads from disk — so concurrent callers otherwise both act:
    - A duplicated **first launch** gives the sandbox two primary terminals, and
      both callers read the durable launched-marker before either writes it, so
      the prompt runs twice.
    - A duplicated **revive** is worse than wasted work. Both callers derive the
      next unit generation from the same stale record, so they land on the same
      unit name, and the second one's socket removal — which exists to fence the
      *previous* run — deletes the socket the first one's shim has just bound,
      leaving a live run nothing can attach to.
  The primary launch is keyed by the virtual `"primary"` id, which is never a
  real exec id; a revive is keyed by the terminal's own exec id, which is its
  durable identity (ADR 0038). A primary launch that decides to revive uses the
  record's id, so an attach addressing that terminal directly contends on the
  same key rather than reviving it a second time.
- A primary launch does not take a primary that an earlier agent left
  `starting` for one being launched. The earlier agent was the one that would
  have asked for the command to start, so the launch ends the left run
  (`execs.Manager.EndLeftLaunch`): it stops the leftover unit, records the run
  as `failed` without having run, and relaunches it under the same exec id. The
  relaunch installs the harness files again and carries the wakes the earlier
  agent took. Until the relaunch writes its record, a terminal call to the
  primary is refused as not up yet, not as ended, because its program never
  ran. If stopping the leftover unit fails, the boot launches the primary again.
- Joining a launch is also the readiness wait: it completes only after install
  and start, so `ResolvePrimary` never hands back a terminal whose shim is not
  listening yet. The whole decision runs under the latch, not just the launch —
  a record exists in `starting` from the moment `execs.Create` writes it, so a
  liveness check outside the latch would return a terminal nothing can attach to
  yet. Each launch runs under a context detached from whichever caller started
  it — an attach that times out must not abort an install that boot and other
  joiners are waiting on — while each joiner waits under its own context,
  bounded by `terminalReadyTimeout` after blocking provisioning. API callers first
  join provisioning until readiness, failure, or request cancellation. Silent
  package installs and cold bundle fetches have no attach deadline. Running terminals
  bypass this gate during agent re-provisioning. A failed launch is reported to everyone
  joined to it and clears the key, so the next attach retries.
- `"primary"` (`terminal.PrimaryExecID`) is a virtual exec id accepted anywhere
  the exec API takes one. It always names the sandbox's current primary
  terminal; attach and start resolve it through `terminal.Service.ResolvePrimary`, which
  relaunches a stopped primary and returns the terminal that launch produced
  rather than re-scanning, while reads (get, logs, events, delete) resolve
  it read-only so a client's done-check observes a real exit instead of
  triggering a resume. A real exec id never relaunches: an id names one session,
  and once the shim behind it is gone the attach fails with `execs.ErrSessionGone`
  → `409`, whose message reports the exit status and points at `"primary"` when
  the dead exec was the primary terminal. The control plane proxies exec ids
  opaquely, so clients just send this value.
- Git authorship is seeded per key, never overwritten. `boot.seedGitConfig`
  applies `sandbox.json`'s `git` object to `<home>/.gitconfig` after `seedHome`
  — after, because `seedHome` fills only an empty home from `/etc/skel`, and
  because git's lock-and-rename leaves a rewritten file owned by boot. It sets `user.name` and
  `user.email` independently, and only where `git config --get` resolves nothing;
  the unit is the key, not the file, since a `.gitconfig` holding only aliases
  has no identity and is exactly the case that needs seeding. The read is not
  scoped to `--global`, so an identity the image shipped in `/etc/gitconfig`
  counts as an answer. Git is asked rather than the file parsed — the same rule
  the CLI follows reading the identity on the way in — and an image with no `git`
  skips the step rather than failing to boot. Changing your local git identity
  therefore does not propagate into existing sandboxes; see
  [ADR 0042](../docs/adr/0042-git-authorship-identity-is-a-first-class-sandbox-property.md)
  for the condition for revisiting that.
- A source tree's `.envrc` loads without anyone typing `direnv allow`, in two
  halves. The hook is static, so it ships in the image:
  `/etc/profile.d/sandbox-direnv.sh` installs `direnv hook bash` in an
  interactive shell and runs `direnv export bash` once in a shell with no
  prompt — a service is `bash -lc <script>`, which never reaches
  `PROMPT_COMMAND` and would otherwise see none of its repository's
  environment — and `/etc/bash.bashrc` sources the same file for the
  interactive shells `/etc/profile` does not reach. zsh and nu, which read
  none of that, get their own: `direnv hook zsh` appended to `/etc/zsh/zshrc`,
  and `features/direnv/nushell-direnv.nu` in nu's vendor autoload directory
  (ADR 0138). The trust is per-sandbox, so
  `boot.seedDirenvConfig` writes it: `<home>/.config/direnv/direnv.toml`
  whitelisting every manifest source target, after `seedHome` for the reason
  `seedGitConfig` is. It has to be the whitelist rather than an `allow`, because
  an `allow` is a hash of the `.envrc`'s path *and* contents — unwritable before
  the checkout exists and revoked by the first edit to the file — while a prefix
  is a property of the directory and also covers an `.envrc` below the root.
  Written only when absent: direnv reads exactly one config, so a prefix
  somebody adds by hand has nowhere else to live.
- The agent version a harness sandbox runs is chosen from the pool-cached
  version store, by `/etc/profile.d/sandbox-agent-store.sh` calling the image's
  `discobox-agent-store`
  ([ADR 0114](../docs/adr/0114-a-sandbox-pins-its-agent-version-from-a-pool-cached-store.md)).
  The login sequence is the hook because the harness command is *typed* into a
  terminal's login shell (ADR 0027), so it runs before the agent in every
  harness, ours and other people's, with no launcher changes. `pin` is
  synchronous and touches only symlinks and directory names, and replaces a
  pin into another package's store directory — left by an image whose agent
  was another package under the same command, as opencode 1 was — since it
  would run a program the image no longer ships (ADR 26-10-15-848 §7); `refresh` is
  `setsid`-detached and returns immediately unless the store's 12h stamp has
  expired, so no login waits on the network and a sandbox that powers off
  mid-fetch (ADR 0108) loses a temp directory rather than a version. The script
  is shell, in the image, rather than anything the agent runs: its whole
  vocabulary is symlinks, version directories and npm, and nothing outside the
  sandbox reads or decides any of it. The npm it fetches with, and the prefix
  it reads the image's own copy from, are the node feature's record
  (`/usr/local/lib/discobox/node.env`), never an npm on PATH
  ([`provision`](provision/DESIGN.md#where-a-feature-installs)).
  `sandbox-agent/agentstore` exists to test it, and
  `sandbox-agent/featurescripts` the features' scripts that choose where a
  tool goes and what PATH finds.
- Run identity is owned by [`runuser`](runuser/DESIGN.md): one call resolves who
  a process runs as, so nothing re-derives it. `execs.User` is that package's
  type. `execs.Manager.ResolveUser` is the entry point for execs and terminals —
  it applies the request-vs-manifest and group rules, then resolves the
  platform's whole identity (`runuser.Identity`) — and `terminal` asks it rather
  than rebuilding the user from `ExecDefaults`. Turning that identity into a
  launch credential is per platform too: `execs/credential_linux.go` drops the
  exec to the resolved uid, gid and group set; on darwin and windows an exec
  inherits the agent's own account, the sandbox's only one, and a request that
  named another user or a group set was already refused by `ResolveUser` with
  that reason (ADR 0145 §5). See
  [REVIEW.md](REVIEW.md) for the mistakes this prevents and
  [ADR 0025](../docs/adr/0025-the-sandbox-user-is-one-contract-resolved-inside-the-sandbox.md)
  for why.
- Which shell a user has is sandbox knowledge, so an exec request asks for one
  (`shell: true`) instead of naming it. `execs.ResolveShell` answers from the run
  user's passwd entry — the current process user when the exec inherits the
  agent's identity — falling back to `$SHELL` from the exec environment and then
  a `/bin/bash`, `/bin/sh` probe when the entry is missing (a bare UID) or names
  a login-refusing shell. `execs.ShellCommand` wraps it as a login shell argv,
  and the `shell` fallback harness uses the same call, so a shell terminal and a
  `shell: true` exec can never resolve differently. The resolved argv is what the
  exec record reports, so a shell exec is self-describing after the fact.
  `shell` is mutually exclusive with `command` and `harnessId`: an empty command
  still means "run the harness" for every caller that did not ask for a shell.
  `CreateRequest.ShellCommandLine` (API field `shellCommandLine`) is the one
  exception to "shell means an interactive login shell": set alongside
  `shell`, it runs the resolved shell with `-lc <ShellCommandLine>` instead.
  It exists for ADR 0024's SSH ingress — SSH's `exec "cmd"` channel type
  carries one opaque command-line string, and sshd, running outside the
  sandbox, cannot resolve a login shell path itself the way a `shell: true`
  request already lets a caller avoid naming one.
- A client may still say which shell its *person* prefers: `DISCOBOX_SHELL`
  (`sandboxshell.PreferredEnv`) in the request's own env, which `discobox
  exec` with no command at a terminal and the console's shell pane set from the
  local `DISCOBOX_SHELL`, else `nu` under nushell (`NU_VERSION`), else `$SHELL`
  ([ADR 0138](../docs/adr/0138-a-shell-opened-for-a-person-is-their-own-shell-when-the-sandbox-has-it.md)).
  `execs.PreferredShellCommand` honors it only for an interactive shell with no
  `startupCommand` and no `shellCommandLine` — both are written for the login
  shell — by running the image's `discobox-shell <preferred> <login shell> -l`,
  unless the preference names the login shell itself (same path or name),
  which runs unwrapped so the record names it.
  The login shell is still `ResolveShell`'s answer, passed as the fallback; the
  launcher finds the preferred one after the login profile and `.envrc` load.
  Never read from the merged env, so an image or manifest cannot set it.
- There is one shim (`execs/shim.go`) and one framed attach mechanism, which a rex run's attach (`execs/rexattach.go`, [Attach](#attach)) serves too, from the agent. Attacher
  tracking, frame writes, output broadcast, exit frame emission, and pending
  resize state belong to `pkg/execstream/host` in the root module; keep Unix socket
  setup, the HTTP upgrade, and everything touching the PTY in `shimruntime`; keep
  process startup, status persistence, stream logging, and stdin-close behavior
  in `execs`. Before publishing terminal status or an exit frame, drain the
  PTY/pipes and flush the asynchronous log queue so status means all command
  output is available. The exec shim serves both TTY (terminal, `exec -t`) and
  stdout/stderr-pipe (plain exec) modes.
- A TTY exec is also read, typed into, and waited on without attaching
  ([ADR 0137](../docs/adr/0137-a-terminal-can-be-read-typed-into-and-waited-on-without-attaching.md)):
  `.../screen`, `.../input` and `.../wait` (`server/terminal_io.go`) each ask
  the shim, which alone holds the emulator, the PTY, and output as it happens.
  The screen is text rendered from the emulator's cells, never the raw stream.
  Input is encoded against the modes the program set (bracketed paste,
  application cursor keys) and counts as access, like an attach's input frames.
  A wait counts from one point: `after`, the terminal's last input
  (`fromLastInput`, read from the shim's `sentAt`, which only the input route
  stamps: an attach's frames carry what a person's terminal sends unasked,
  focus reports and query answers, and one landing after the agent's report
  would hide it; a terminal never sent input counts from the start of its
  current run, whose launch carried its first input, so a harness that ended
  and said so before the wait is found, ADR 26-12-01-895 §3), or its start
  ([ADR 26-11-04-204](../docs/adr/26-11-04-204-help-is-grouped-and-colored-and-a-terminal-is-driven-from-the-top-level.md) §4).
  The shim answers quiet, exit and the program's status (`shimruntime.Await`).
  Quiet counts from the latest of output, input, and that point, so a wait
  right after typing cannot be satisfied by output that predates it, and one
  made again after 60s does not restart a quiet period it was halfway
  through. Quiet is suppressed while the effective OSC 7501 status is
  working or blocked, even if its report predates the wait's starting point
  ([ADR 26-12-07-631](../docs/adr/26-12-07-631-wait-names-the-states-an-agent-reports.md)).
  A suppressed quiet wait rechecks the foreground job once a second so a
  job that returns silently to its shell can release the wait.
  A program status holds on the effective status (ADR 26-10-16-424
  §3) after a report past the point, so a state that held before the input
  never ends the wait; a report arrives as output, which wakes the wait under
  the lock the emulator is fed under. A shim that predates `since`, `program` and
  `sentAt` would ignore them, and a program wait on it would only ever time
  out. That cannot happen in a running box: a shim outlives an agent restart
  but not a stop, and a new agent arrives only with a start, when it is placed
  in the box (`pkg/agentlayer`), so every shim a wait reaches is its agent's
  own version. Exit is the shim's own `exited` signal, since
  `done` closes only after the post-exit linger, and a screen read during that
  linger says `exited`. The linger is for late attachers to replay output,
  not to be typed into: once `exited` closes the shim refuses input with the
  agent's own 409 for an ended exec (`execs.ExecEndedMessage`), and every
  wait it answers ends on exit, ahead of quiet, whatever the wait named. So
  every wait asks the shim, a hook-only one too. Once the shim is gone the
  exec's status says why (`liveSocket`): exited or failed is answered exit
  as well, except a primary ended as left and not yet relaunched, which is
  not up; lost (`ErrExecLost`) is refused 409, since a primary lost with an
  earlier boot is revived in place under the same id and a wait made before
  that is a wait on the new run; not yet ended is not up (`ErrNotUp`), also
  409. The CLI retries the primary's 409 for a while. Meanwhile the agent watches the
  hook record for the named hook events (`store.HarnessHookSignal`,
  `FirstHarnessHookSince`, which matches the events in the query so a turn's
  end is found behind any number of tool-call hooks, and matches a name against
  either a hook's own event or its canonical one, so `Stop` ends a wait on
  every harness that has a turn-end hook — ADR 0146 §6), and the first to hold
  answers. A wait is bounded at 60s and is `exec:read`. Every answer, and
  every input, carries a resume point (`resumeAfter`, an opaque nanosecond
  timestamp, since an API date-time is whole seconds). Points and hook stamps
  come from one store clock that never repeats (`HarnessHookResumePoint`), so a
  hook in the same wall-clock tick as a point still falls after it: just past the hook a
  wait ended on, just past the report a program status was read from, or the
  point it counted from, or just before the input was delivered. The shim's
  sent and report stamps are the same box's wall clock, from another process. A caller waiting longer passes it back as `after`, so nothing
  between two calls is missed. The pool serves a screen or a wait only while
  the sandbox runs (`requireRunning`); reading never starts it. A wait is also the one route that outlasts the shim server's own
  write timeout, so it sets a deadline of its own: without it a wait that holds
  longer answers nothing and the caller reads the closed connection as an
  unexpected EOF.
- stdout and stderr are separate frames, never merged by the shim: `frame.Stdout`
  and `frame.Stderr` (and the matching `LogStream` values on the audit log), so a
  client can route each the way a local command does — `discobox exec box cmd
  2>/dev/null` drops only stderr. Merging is the client's to do and loses no
  information; merging in the shim is irreversible. A TTY exec has nothing to
  split, since the kernel merges both onto the PTY before the shim reads them, so
  it emits `frame.Stdout` only and simply never uses `frame.Stderr`. Nothing on
  the wire distinguishes that from a pipe exec that wrote nothing to stderr, and
  nothing should. Only `frame.Stdout` is screen state.
- Frame types take the file descriptor numbers they carry — `Input` 0, `Stdout`
  1, `Stderr` 2 — with control frames after them (`Resize` 3 through `Repaint` 14, including the
  `pkg/execstream/resume` session frames), then the in-band keepalive's
  `KeepalivePing` 15 and `KeepalivePong` 16, which the agent's websocket
  bridge strips and never passes to a shim. The
  wire format and its types live in the root module's `pkg/execstream/frame`, shared
  with the CLI, so the two ends of a stream cannot disagree about it. See
  [ADR 0008](../docs/adr/0008-attach-stream-packages.md).
- A pipe exec's output pipes are created by `procio` (`os.Pipe`), never by
  `cmd.StdoutPipe`/`StderrPipe`. `cmd.Wait` closes the pipes it made as soon as
  the process exits, and the owner waits in a goroutine alongside the readers, so
  those pipes race the readers and silently discard a fast command's entire
  output. `procio` also closes its copies of the write ends right after `Start`,
  so the readers see EOF at exit.
- Signal frames are delivered by `procio.Process.Signal`, which reports what
  each became (`procio.Delivery`). The protocol carries POSIX names; where a
  platform cannot carry one as itself it uses its nearest real mechanism, and
  the shim records an `exec.signal.mapped` event in the exec's audit trail
  saying what was delivered and why (`exec.signal.undelivered` for a name
  nothing carries), through its own `ShimConfig.Events` connection to the
  database (ADR 0145 §4). A delivery is recorded as made only once the platform
  call succeeded; one that failed is `exec.signal.failed`, with the error.
  Windows has no signals: the terminating ones end the process
  (`TerminateProcess`), and `TSTP`/`CONT` suspend and resume its threads
  (`NtSuspendProcess`/`NtResumeProcess`), none of it reaching the processes it
  started. Those calls go through a handle `procio.Start` opens before anyone
  can `Wait` and holds until `Close`, never a PID reopened later, which Windows
  may by then have given to another process. On Linux and darwin signals act on a process
  group (`kill(-pgid)`). For a TTY exec, a signal that ends a program
  (`INT`, `TERM`, `HUP`, `QUIT`, `KILL`) goes to the terminal's foreground group
  (`procio.ForegroundGroup`), where a local terminal's signal lands: a harness
  terminal's exec is a login shell running the harness as a job of its own
  (see above), and the shell's own group is the shell alone, which ignores
  SIGTERM and survives SIGINT, so a client's `timeout` or `kill` aimed at the
  harness would never reach it. `TSTP` and `CONT` stay on the exec's own group:
  a stopped job hands the terminal back to its shell, and a `CONT` from outside
  would resume it in the background, to stop again on its next read; only the
  shell's `fg` puts it back in front. Every other signal, and every signal to an
  exec without a PTY or whose PTY names no group, goes to the exec's own group,
  which is its own session because every exec starts with `Setsid`. That also means the group is
  permanently *orphaned* — no member has a parent in the same session — and the
  kernel discards SIGTSTP, SIGTTIN, and SIGTTOU sent to an orphaned group. A
  `TSTP` frame therefore maps to **SIGSTOP**, which is never discarded, and is
  recorded as mapped; mapping it to SIGTSTP silently does nothing. Ctrl-Z typed into a TTY exec is unaffected
  by this rule when it is a byte, not a frame, and there is a shell in front of
  the command: the remote line discipline signals the foreground job, whose
  group has a parent (the shell) in the same session and so is not orphaned.
  This is exactly what a harness terminal's `Shell: true` + `StartupCommand` buys
  it (see above) — the harness is never the exec's session leader, so its
  process group is never orphaned in the first place. A command that *is* the
  session leader (a plain exec, `discobox exec box -- sleep 30`) cannot be stopped by
  Ctrl-Z for the same orphan rule — `ssh host sleep 30` behaves identically —
  which is why terminals do not take that path.
- Exit status uses the shell convention for signal deaths: `128+signum`, so an
  interrupted command reports 130 rather than Go's `ExitCode() == -1`, which
  loses the signal and reads as a generic failure. `procio.Status` carries it.
- An attacher joins the broadcast set before the `101` response is written, not
  after: a client that sees `101` may start the process immediately, and output
  broadcast before registration is lost. That ordering is structural rather
  than a convention — `host.Attach` registers, then invokes
  `AttachOptions.Ready`, which is where `HandleAttach` writes its `101`, so a
  caller cannot reorder the two. The attacher registers holding its output, so
  live frames cannot race the handshake bytes onto the wire.
- `host.Attach` returns only after its reader has, so no frame is being applied
  and no resume state being saved once the caller releases what they write
  into: a rex attach closes its input logger, and its input is no longer in
  flight. A handler can block for as long as its program does not read (a shim's
  write to stdin, or a write rex has been sent, which outlives the attach's
  context), so what follows the client leaving runs from `AttachOptions.Ended`,
  which `Attach` calls before that wait, with the attacher already out of the
  set. The shim records the access there. A rex attach cancels its context,
  leaves the exec's attach count, records the access and the closed event, and
  releases the box's autostop hold.
- Terminal attach supports `?replay=true`, which repaints the current screen
  before live output so a client that connects after a program has been running
  sees its state, not just output produced from the attach onward. The repaint
  is a snapshot of an in-memory terminal emulator (`shimruntime.screenBuffer`, reached through `host.Replayer`,
  backed by `charmbracelet/x/vt`), not the raw transcript: the emulator is fed
  every output chunk in `Broadcast`, and a snapshot serializes the current
  screen, capped scrollback (`DefaultScrollbackLines`), the cursor position, the
  input/rendering modes a TUI set before the client connected (mouse, bracketed
  paste, cursor keys, cursor visibility — tracked by scanning the output stream,
  since the emulator does not expose them), and the window title (held from the
  emulator's OSC callback, since it has no accessor either, and replayed as
  `OSC 1`/`OSC 2` — a title that was never set writes nothing rather than an
  empty one, which would clear whatever the client's own terminal had). Only TTY execs have a
  screen: `Runtime.EnableScreen` installs the `Replayer` once the PTY exists, so a
  pipe exec never waits on a repaint handshake it cannot satisfy. The
  durable transcript (`AsyncLogger`) is not used for attach — it backs only
  the `terminal logs` command (full forensic transcript). It batches an
  exec's output into compressed rows in the sandbox-local sqlite store
  (`store.ExecLogChunk`) rather than tmpfs files, so transcripts survive a
  pool container restart; see ADR 0028 for why and the read-staleness
  tradeoff that follows from batching.
- A shim lives as long as its command and is idle most of that time, so what
  it holds between bursts of output is kept small: the emulator keeps
  scrollback as rendered strings, not cells; the transcript's zstd encoder
  compresses with a window about a bucket's size (`logEncoderWindow`, 512 KiB;
  a bucket of many small writes runs past it, for a negligible loss of ratio),
  not zstd's 8 MiB default, which sized its tables to ~18 MB; and the shim process
  collects at GOGC=50 (`shimGCPercent`), so it keeps less of the heap a burst
  grew, with a 64 MiB soft memory limit (`shimMemoryLimit`) only as a backstop
  far above an idle shim's heap — a limit near the live heap thrashes the
  collector. Each is skipped when `GOGC` or `GOMEMLIMIT` sets it, and both are
  set in the process, not as the unit's environment, which the shim passes on
  to its command.
- The screen also records when what the program shows last changed — the
  screen's text, or the title to a *different* value — reported on the shim's
  `/status` as `screenChangedAt` and cleared with the run like
  `lastAccessedAt` ([ADR 0124](../docs/adr/0124-a-terminal-is-active-while-what-it-shows-changes.md)).
  The text is compared as a hash of cell content and the alternate-screen
  flag — never styles, the cursor, or the scrollback, which the emulator fills
  on every full-screen erase — so a redraw of the same screen, a self-drawn
  blinking cursor, or a title re-sent on redraw is not a change, and a resize
  re-baselines without counting. The screen is compared once output pauses
  for 50ms (by the next write or `/status` read), not part-way through a frame
  split across PTY reads, and at least every second of output that never
  pauses; a change is dated to the burst's last write. A still screen is what
  the idle stop reads as a program that is not busy.
- The screen also keeps what the program reports of itself over OSC 7501, the
  Program Status Protocol ([ADR 26-10-16-424](../docs/adr/26-10-16-424-a-terminals-status-is-what-its-program-reports-over-osc-7501.md)):
  the root module's [`programstatus`](../pkg/programstatus) parses each report by
  the spec's grammar and limits and keeps the records (`programstatus.Set`),
  and the shim reports the one that stands for the terminal on `/status` as
  `programStatus`, cleared with the run like `screenChangedAt`. Where present
  it is the session's status (`SandboxAgentSessionStatus.programStatus`), and
  nothing is derived beside it but the box's waiting tags on the primary
  (`agentstatus`). The shim never reads the tags: a terminal wait on the
  primary that names `blocked` (no kind, or a tag's) is also matched against
  that join in the sandbox agent, reading the meta file and the shim's record
  on each pass and each second, and judging the shim's own answer by it
  (`WaitSandboxExec`, ADR 26-12-04-064 §3). A plain `blocked` wait is answered
  without the tag's kind. When the box was given its tag is the meta file's
  modification time when `meta.File` first read that tag, kept until the tag
  goes or changes. Each report is attributed to the PTY's
  foreground process group (`TIOCGPGRP`, read through `SyscallConn`); a
  harness is a shell's typed-in job (ADR 0027), so the shim drops a group's
  `working`, `blocked` and `idle` records once that group has left the
  foreground, and every group's on an OSC 133 `A` prompt and on exit. `done`
  and `error` stay; RIS removes everything. Windows reads no group and drops
  only on exit.
- Race-free snapshot: `host.Stream.Broadcast` feeds the `Replayer` and snapshots
  the attacher set under one lock, and registration captures the `Replayer`
  snapshot under that same lock. Every output chunk
  therefore falls on exactly one side of the attach: already absorbed into the
  snapshot, or queued as a live frame behind it from registration onward, the
  queue held until the join ends — so nothing is lost or duplicated. The shim withholds the
  snapshot until the client sends a `frame.Ready` (the CLI sends it once its
  output reader is running): writing during the HTTP upgrade handshake risks
  losing the leading bytes at an intermediate proxy hop that buffers them before
  its tunnel is wired up. `frame.Ready` proves the tunnel is established end to
  end; a bounded timeout still repaints (best effort) for clients that never
  send it.
- A terminal viewer's delivery speed decides nothing but its own delivery
  (`pkg/execstream/host`). `Broadcast`, called by the shim's output readers
  (`execs` `copyOutput`, one per output stream; a TTY exec has one), queues each
  chunk per attacher and returns. Each attacher has one writer goroutine and one
  queue bounded in bytes (`Options.MaxPendingBytes`; a replay's snapshot is
  queued outside it, so a reconnect is not detached by its own repaint).
  - On a terminal stream a viewer that falls more than its budget behind is
    detached (`ErrFellBehind`), and so is one whose frame write makes no
    progress for `Options.WriteTimeout` (`ErrStalled`): its connection is
    closed, its client reconnects and is repainted, and the output keeps
    draining to everyone else.
  - A pipe exec cannot repaint, and its viewer is usually the command's only
    reader, so it is never detached for being slow: a full queue holds the
    producer, with no deadline, as an ordinary pipe would. A second viewer of
    the same pipe exec waits with it.

  `HandleAttach` logs a detach's reason to the shim's log. An attach that is
  closed (the exit frame sent) writes everything queued before closing its
  connection, with no deadline beyond each terminal write's, and the shim does
  not shut down after its exit linger until the last attach has ended
  (`lingerThenFinish`), since shutting down (`Options.Done`) detaches whatever
  is still attached. A replay snapshot rides outside the budget one at a
  time; a repaint asked for while one is still queued counts.
- Reconnecting terminal clients establish an opaque logical session through
  `pkg/execstream/resume`. Input, signal, and close-input actions are positioned and
  acknowledged only after the shim applies them. The host retains the highest
  applied position for the process lifetime, so retransmission after a lost
  acknowledgement is deduplicated rather than applied twice. A revived
  terminal's shim is a new host instance: a client that last spoke to its
  predecessor starts its session over rather than being rejected. Ready remains
  connection-local and resize remains coalesced idempotent state. Repaint is
  neither: it is unpositioned like both, and retained like neither, because a
  reconnect replays on its own and a repaint held across one would land behind
  the repaint that reconnect already did.
- Terminal-query answering: the screen emulator responds to queries in the
  output stream (DA1, DSR, DECRQM, ...) by writing answers to an unbuffered
  internal pipe. `Runtime.pumpScreenResponses` must always drain that pipe —
  an undrained pipe blocks `Broadcast` inside the runtime mutex and deadlocks
  the whole shim (Claude Code emits DA1 right after its first paint). While no
  client is attached the answers are fed to the PTY so a headless TUI blocked
  on a startup query comes up; while a client is attached they are dropped,
  because the client's real terminal sees the query in the raw stream and
  answers it. The OSC 7501 feature query is the exception, answered whatever
  is attached: a program probes once, when it starts, an unanswered probe
  means it never reports, and the client's terminal may not know the
  protocol. A second answer from one that does is harmless. Its reply is
  written into the emulator's own response pipe (`SendText`), inside the
  write that parsed the query, so it leaves in query order with DA1 — which
  a program may read as "unsupported" if it arrives first — and the pump
  tells it from the emulator's answers by its bytes: each pipe read is one
  write, so the reply arrives as a chunk of its own.
- The screen fails open, never closed: every emulator call runs under
  `Runtime.runScreenLocked`, which recovers a panic by dropping the screen —
  repaint-on-attach degrades to plain live streaming instead of the emulator
  bug killing the exec. The PTY handle outlives the screen for this reason.
- The program's repaint is authoritative: after a replay (snapshot present or
  not), `Runtime.AfterReplay` jiggles the PTY one row smaller and back,
  so SIGWINCH makes the program redraw itself and the client converges to the
  program's real screen even when the snapshot was imperfect or missing.
- A client can ask for that same repaint mid-attach (`frame.Repaint`,
  `host.Stream.repaint`): the snapshot, ahead of the live frames buffered behind
  it, then the redraw jiggle — the replay half of an attach, at a moment the
  client chooses. It is answered in `readFrames` rather than through `OnFrame`
  because the snapshot goes to the attacher that asked and to nobody else. Only
  the snapshot: the re-sent size retimes the shared PTY, and `AfterReplay`'s
  jiggle makes the program redraw at it, which is output every attacher
  receives — the client that was laid out correctly becomes the one that is not.
  That is inherent to one PTY with one size, where the last client to name it
  wins, as it did before this frame existed; the frame decides only who asks and
  who is sent a screen. It exists for the size, which is the one piece of
  terminal state a fan-out stream cannot give every client at once: the PTY is
  whatever size the last client to send one asked for, so the others are drawing
  a layout for a window they do not have and cannot tell. The client re-sends
  its size and asks for this; the resize is what makes the program lay out
  again, and the repaint is what makes the screen arrive without waiting for the
  program to produce output. A pipe exec has no screen and ignores the frame.
- The PTY handle is the runtime's while the process holds it, and the size
  ioctls run under `Runtime.mu` for that reason. Asking a `*os.File` for its
  descriptor is not safe against the close that ends the exec, and a resize or a
  repaint can arrive in the moment the process is exiting, so `shimRuntime.close`
  calls `Runtime.ReleaseTTY` before `procio.Process.Close`, and a terminal's
  stop (`shimRuntime.stop`) calls it before `procio.Process.Hangup`, at the
  start of the stop grace: afterwards there is no terminal to resize, which is
  the truth about an exec that is ending or hung up. Reads
  and writes on the handle need no such care — those are refcounted against
  close; only the descriptor is not.
- No phantom deadlines on attach: `http.Server` per-request read/write
  deadlines survive hijacks and websocket accepts, so long-lived attach
  streams must not inherit them. The shim and `shimproxy.AttachHTTPUpgrade`
  clear conn deadlines after hijacking, the harness HTTP servers set no
  `ReadTimeout`/`WriteTimeout` (only `ReadHeaderTimeout`/`IdleTimeout`), and
  both websocket ends of an attach (CLI dial, `shimproxy.AttachWebSocket`)
  run a keepalive that closes the tunnel when the peer is gone: the in-band
  one when the attach agreed it, websocket pings otherwise.

Harness switching (ADR 26-10-24-650) preserves terminal IDs and creation metadata
but promises no conversation transfer. Exec responses and session status expose
`currentHarnessId` from the sandbox's resolved harness separately from the
historical `harnessId`. Revival uses that resolved harness; the provisioning
readiness gate still holds its launch until its required features are ready.

## Harness runner and launch gate

On Linux, `terminal.Service` types one command for every harness terminal,
`discobox-primary-run` (`--resume` for a relaunch), and passes the resolved
command and relaunch command, manifest overrides included, in the
environment (`startupCommand`, ADR 26-11-05-719, ADR 26-12-01-895, ADR
26-12-12-338 §4). The command line is the same in every box, so one rex rule
matches it. The primary also gets the source checkout for the gate and the
ending report. A primary that runs no harness (the shell harness) has the
runner only when the source has an `.discobox/scripts/pre-harness`.
`execs.Manager.SourceRoot` selects the checkout independently of a requested
working subdirectory. Shells, services and plain execs bypass it. A running
terminal is attached without running the runner again.

The runner is a POSIX shell script (`features/core/discobox-primary-run`). It
runs as the login shell's foreground job after readiness and environment/file
setup, so a long interactive hook holds no readiness or lifecycle lock:

- **Gate.** For the primary. A present hook must be a regular executable whose
  resolved path stays inside the checkout; it runs through its interpreter by
  normal process execution, on the same PTY, with no prompt arguments. Failure
  or interruption prints the path and status and leaves the shell without
  launching a harness. An absent hook is no gate.
- **Harness.** The command runs as the runner's child, in the job's process
  group: terminal signals and Ctrl-Z reach both. The runner keeps `SIGINT`,
  `SIGQUIT`, `SIGTERM` and `SIGHUP` from ending it while it waits, with
  handlers that do nothing, which the harness does not inherit, and exits with
  the harness's status (128 plus a killing signal).
- **Report.** When the primary's harness ends, at any time, or never starts
  (not found, a failed gate), the runner writes one OSC 7501 root record with
  `app=discobox` to the terminal: `done`, with no msg, for a zero exit, and
  `error` with a msg naming the status or the reason otherwise. The shim or
  keeper's run keeps it as it keeps any report
  ([ADR 26-10-16-424](../docs/adr/26-10-16-424-a-terminals-status-is-what-its-program-reports-over-osc-7501.md)
  §2); `done` and `error` are not live, so it stands until the next report or
  run. Nothing powers down for it (ADR 26-11-16-372). A primary that rex
  resumed from its harness's report has no runner and writes no record.

The runner inherits the terminal's user, environment, working directory and
wake environment; it grants no additional credentials or API access. The
runtime has no completion marker: repository code owns a hook's repeat
behavior. The hook is rechecked on revival.

## Execution secret environment

`execs.Manager.Environment` owns the environment shared by plain commands,
login shells, harness terminals, relaunches, and one-shot executions. It reads
the live sentinel map for each execution: base environment, then secret
sentinels, then explicit request overrides. The harness's file-delivered
credentials are excluded from automatic export; the file installer retains
the complete sentinel map for rendering. Existing processes keep their inherited
environment. Agent-requested credentials do not enter the delivered map.

Raw secrets (`rawsecrets`, ADR 26-10-27-840) join it by delivery. A
file-delivered one's variable is the path of its file, an ordinary variable.
An env-delivered one's is never in the map: `Create` and `Relaunch` name it,
with its file, in `StartRequest.RawEnv` (unless the request sets the variable
itself), and the exec shim reads the value into the command's environment as
it starts it (`rawEnvList`). So no
exec record (the runtime file, the durable record and the API), no shim argument and no unit property ever
carries the value, and a running process keeps the value it started with
while a file-delivered one reads the current one. Harness credential references resolve from the sentinel map alone, which never
names a raw secret, so credential installation never writes a raw value into `$HOME`.

Git clone meters are parsed by the shared `pkg/gitprogress` package, also used
by pool pulls. Source convergence keeps ownership of clone state and reporting.

A primary-terminal read with no current terminal answers 409 with preparation guidance even after provisioning is ready,
until the first terminal record exists. A screen of a starting terminal also
answers 409 while installation and launch prepare its shim. A
failed preparation names its failure; concrete unknown exec IDs remain 404.
These reads never launch or wait. Command and login-shell creation wait for
blocking provisioning on the request context before making an exec record;
cancellation leaves no record. Existing terminals remain readable during a new
provisioning run.

## Who started an exec

Every exec records who created it, and each event somebody caused records who
that was ([ADR 26-12-21-903](../docs/adr/26-12-21-903-an-exec-records-its-caller-from-a-claim-the-server-signs.md)).
The type is [`execcaller.Caller`](../pkg/execcaller).

- **The caller comes from the verified token.** `SignedTokenAuthenticator`
  reads the `caller` claim. A handler gets it with `requestCaller` and passes
  it on as an argument. Nothing else in a request is read for it. A token with
  no claim leaves the caller unknown. A claim that names no kind, or that names
  `agent` or `unknown`, is a 401. A pool-signed token's claim is dropped.
- **A request cannot make its exec look like the agent's.** The agent knows its
  primary terminal, services, and monitors by keys in exec metadata.
  `CreateSandboxExec` refuses a request that sets one (`agentMetadata`).
- **`execs.Manager` takes the caller as an argument** of `Create`, `Start`,
  `Relaunch`, `Stop`, `Delete`, `Attach`, `ConnectOneShot`, and `Input`. A
  context value would be lost, or wrong, on a launch that outlives its request.
- **The exec keeps its creator.** `Exec.Caller` is written once, to
  `exec_records`. A later run's caller is on that run's events only.
- **The agent's own launches name the agent and a reason.** The reasons are
  `primary terminal`, `service <name>`, and `monitor <name>`. A service that
  starts after a reprovision is the agent's too, because one run can answer
  several requests.
- **The primary terminal is the agent's until its launch at the agent's start
  has ended** (`terminal.Service.launchCaller`), whether the launch succeeded,
  failed, or found the terminal running. A first attach races that launch, so
  the one that began it says nothing. Afterwards, an attach that resumes the
  terminal is recorded as its own caller's. Callers that join a launch in
  flight are not recorded on it.

| Event | Caller |
| --- | --- |
| `exec.created`, `exec.started`, `exec.relaunched`, `exec.stop.requested`, `exec.stopped`, `exec.deleted`, `exec.attach.opened`, `exec.attach.closed` | who asked for it |
| `exec.input` | who typed: once for each call of the input route, and once for each Rex connection and exec, at its first input. The text is in the transcript only |
| `exec.signal.*` | the attached client for a run on Rex. None from a shim, which does not know who is attached |
| every other event | none: it reports what happened |

A Rex client that closes a block, a window, or a floating layer records
`exec.stop.requested` on the exec in each block it closes. The route records
it before it forwards the request, so a close is on the trail even when the run
ends first. When rex cannot say which blocks a window or layer holds, the agent
logs a warning and forwards the request.

The store keeps a caller in columns, so `ListEvents` filters by it in the query
and a limit counts matches only. The columns are NULL on rows from before they
were added, and those rows read as unknown. The exec listing and both event
listings take `caller`, and name the filter they applied in `callerFilter`. A
filtered exec listing also counts the execs with no recorded caller.

## Files copy extensions

The default-user files helper also serves access-time stat, metadata updates,
and streamed copy-archive export/import. Import content uses the helper's
existing complete-body framing; export errors terminate the helper stream.
The shared codec is [`pkg/copyarchive`](../pkg/copyarchive/DESIGN.md), separate
from sandbox restore archives. Content writes with `copy=true` use its rooted
atomic single-file publication and ordinary-mode/umask rules. Metadata updates
pin the target and reject symlinks; no operation selects another user.

## Machine system DNS

The egress bridge's DNS stub owns system resolver takeover only when the pool's
bootstrap sets `pool.dnsSystemResolver` (ADR 26-11-12-355). After binding UDP
and TCP, `dnsstub.systemResolver` atomically records the provider's resolver
content and symlink in `/var/lib/discobox/provider-resolver.json`, syncing the
file and directory before replacing `/etc/resolv.conf` with a regular file.
Only the stub remains a nameserver; search, domain and options lines survive.
The provider's symlink target is never modified. The persistent record is outside
the intake-managed proxy directory. Every bridge reads it independently; see
[`proxy`](../proxy/DESIGN.md#machine-sandbox-resolver).

A directory watch notices provider renames, with a one-second reconciliation
also covering changes through symlinks. Each reclaim saves the new provider
resolver first. At most three writes per minute are allowed; a fourth or a write
failure logs once and leaves the provider's file in place for this process's
lifetime. It keeps recording provider changes after yielding, so DHCP renewals
still reach every bridge. The stub and proxy keep serving. With the flag off, the `--dns`
bridge restores the recorded file or symlink and removes the record. A running
machine takes the pool's changed setting at its next start.

## Managed skills publication

The runtime-config intake supplies complete managed snapshots to the
terminal service. That service serializes publication with terminal starts
and puts managed entries above the baseline installed on first launch.
Replacing or restoring a directory entry moves the entry itself, so an
existing skills-source symlink can be shadowed and restored. The agent
keeps a transaction journal beside its database and uses it to recover
interrupted moves before applying a revision. Status reports the applied
skills revision and the names visible in the harness directories. While a
publication or start holds the skills lock, status serves its last inventory
snapshot without waiting. Shadowed skills are kept in a private directory
owned by the run user.

An agent waiting for the pool’s current document omits its restored runtime
revision from status until the pool delivers. That prompts redelivery even
after an in-place restart, and a fresh boot still waits for the pool to
include publications made while the sandbox was stopped.

A reset with an already locked Git index retries before writing an in-flight
record. If Git reports it could not acquire the index lock after admission,
the agent clears the fence so it can retry. Other failures keep the fence
and require a new explicit reset, protecting edits made since an attempt
with an uncertain outcome. Git runs outside the desired-document lock, and
status reads acknowledgments from the atomically replaced journal.

A work-source reset is independent of initial materialization. The source
converger fetches the published ref and verifies its exact commit before
resetting the tracked index and tree as the checkout owner. It records an
in-progress revision in agent-owned state before running Git. Success
replaces that fence with an applied acknowledgement. An interruption with
ambiguous completion requires a fresh explicit reset, which avoids erasing
edits made after the first reset.
