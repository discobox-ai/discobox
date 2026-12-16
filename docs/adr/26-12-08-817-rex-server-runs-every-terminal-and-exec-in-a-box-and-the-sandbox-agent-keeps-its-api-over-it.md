# 26-12-08-817 — rex-server runs every terminal in a box, and the sandbox agent keeps its API over it

- **Status**: Accepted. It supersedes the owner's decision on
  [#2114](https://github.com/discobox-ai/discobox/issues/2114) to implement the
  Rex protocol in Discobox for a box's terminals (§9). It leaves
  [0145](0145-a-sandbox-declares-its-platform-and-a-non-linux-one-is-a-vm-template.md)
  §4's supervision seam (`execs.UnitManager`, systemd or the agent's own
  `Supervisor`, each running `exec-shim`) in place for execs without a TTY
  (§6). It narrows
  [26-10-16-423](26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md)
  §4's "every feature is on unless opted out" until §11's phase 3: before it,
  the `rex` feature was off until a box's settings turned it on (§8). That ADR
  rejected opt-in features because they would take away what every box had; a
  new one takes nothing away. Its default after phase 3 is superseded by
  [26-12-13-257](26-12-13-257-the-rex-feature-is-off-until-a-box-turns-it-on.md):
  the feature stays off until a box turns it on.
  Superseded in part by
  [26-12-12-338](26-12-12-338-a-terminal-comes-back-through-rexs-restore-and-resume-covers-a-harness-that-reports-nothing.md):
  rex runs as the box's run user with restore on, a terminal of another user
  or group stays on the shim, the launcher `exec`s the program, and a keeper
  holds its transcript and exit.
- **Date**: 2026-12-08

  Accepted by the owner by merging #2227, 2026-12-08

  Amended 2026-12-08, with phase 1 (#2220), before anything shipped against
  it. The owner decided that rex is not pinned and that a box installs it
  with rex's own installer (§8). The re-check against rex 1.0.1 changed how
  named keys are sent (§5).

  Amended 2026-12-10, with phase 2 (#2221), before anything shipped against
  it. The launcher's command names the launch socket as well as the exec,
  and it catches job-control and termination signals rather than ignoring
  them, because an ignored signal stays ignored in the program it starts
  (§4). It opens its data connection on a rex client of its own, not on a
  ticket from the agent's: rex ends a data stream when the client that
  opened it leaves, and the agent's client leaves with every agent restart
  (§4). A new terminal run in a box whose `rex` feature is still
  provisioning waits for it, rather than starting on the shim: the feature
  is async, so the box's primary would otherwise always start before rex
  is there. Until phase 3, a terminal run on rex cannot be attached to: the
  console's terminal pane, which attaches, does not reach it, and it is
  read, typed into and waited on through the screen, input and wait routes.
  Keeping terminals a client attaches to on the shim until then was
  rejected: every terminal is attached to by someone, so phase 2 would then
  run nothing on rex, and the feature is off unless a box turns it on. An
  exec with a TTY that is not a terminal (`discobox exec`, an SSH session)
  is used only by attaching to it, so it stays on the shim until then.

  Amended 2026-12-12, with phase 3 (#2222), after phases 1 and 2 had shipped
  against it, which the owner allowed. Two decisions, both the owner's:

  - **The attach snapshot (Q3).** Neither wait for U2 nor link libghostty-vt:
    "can we just implement the ghost SnP format in go?" (#2222). The agent
    decodes `GHOSTSNP` itself, with conformance tests against a real rex (§7).
  - **Rex is for terminals only, for good.** An exec without a TTY stays on
    `exec-shim` (§6), so phase 5 is dropped and phase 7 removes only the
    shim's terminal half (§11). "yes, update the ADR. Go forward with nunning
    non-tty not in rex." (#2222), and "yeah, tty-only for good" (Slack).

  Also found with phase 3: rex refuses a client a second data connection to a
  block, so each attach has a rex client of its own; and rex answers a
  program's terminal queries itself and still sends them on, so the agent
  takes them out of what an attach is sent (§7). Every exec with a TTY moves
  to rex, and the `rex` feature is on by default for Linux (§8).
- **Issue**: [#2217](https://github.com/discobox-ai/discobox/issues/2217)
- **Relates to**:
  [0024](0024-ssh-is-a-control-plane-ingress-onto-execs.md) (SSH onto execs);
  [0027](0027-harness-terminals-run-as-a-shells-typed-in-job.md) (the harness
  is a shell's typed-in job);
  [0028](0028-exec-log-transcripts-persist-as-compressed-sqlite-rows.md)
  (transcripts);
  [0038](0038-terminal-identity-is-the-exec-id-terminals-revive-in-place.md)
  (identity and revive);
  [0070](0070-services-are-declared-execs-the-sandbox-starts-for-you.md)
  (services);
  [0108](0108-a-sandbox-stops-itself-when-its-terminals-go-quiet.md) and
  [0124](0124-a-terminal-is-active-while-what-it-shows-changes.md) (idle stop,
  activity);
  [0115](0115-exec-state-converges-on-notifications-not-a-poll.md) (exec
  state from notifications);
  [0137](0137-a-terminal-can-be-read-typed-into-and-waited-on-without-attaching.md)
  and [26-10-01-397](26-10-01-397-a-discobox-reads-and-types-into-the-terminals-of-the-discoboxes-it-creates.md)
  (read, type and wait);
  [26-08-27-302](26-08-27-302-a-tool-session-is-an-exec-the-launcher-labeled.md)
  (tool sessions);
  [26-09-25-146](26-09-25-146-sandbox-terminals-share-the-desktops-socket-activated-session-bus.md)
  (session bus);
  [26-10-16-424](26-10-16-424-a-terminals-status-is-what-its-program-reports-over-osc-7501.md)
  (OSC 7501 status);
  [26-11-16-372](26-11-16-372-a-sandbox-powers-down-when-its-primary-terminals-shell-exits.md)
  (power-down on the primary's exit);
  [26-12-01-242](26-12-01-242-an-out-of-memory-kill-in-a-box-is-recorded-by-its-sandbox-agent-and-reported-as-the-boxs-state.md)
  (OOM kills); #823 (closed: Rex blocks behind a per-exec stream protocol),
  #2114, #2116, PR #2120.

## Context

The owner (2026-12-08): "We want all terminals/exec to be managed by
rex-server." Until now, all Rex work kept Discobox's own exec manager running
the processes:

- #823 would have run Linux TTY execs as blocks on a local rex server, behind a
  per-exec protocol attribute. It was closed unmerged.
- #2114 chose to implement the Rex protocol in Discobox.
- #2116 and the PR #2120 prototype project a box's existing primary exec as a
  Rex block. In the prototype, the agent synthesizes the Ghostty snapshot from
  its own emulator.

This ADR reverses the direction those took. The real rex-server owns every
terminal in a box.

What is true at `f000b1782`:

- **One manager runs everything.** `execs.Manager` (`sandbox-agent/execs`,
  6.1k lines; built by `NewManagerWithConfig` in `sandbox-agent/server/server.go`)
  starts every exec as a transient systemd **service**,
  `discobox-exec-<id>[-gN].service`, with `KillMode=control-group`,
  `CollectMode=inactive-or-failed` and `OOMPolicy=continue`
  (`execs/systemd.go:223`). On darwin and Windows it uses the agent's own
  `Supervisor` (`units_other.go`). The Windows half of the Supervisor is stubs
  that return `ErrUnsupported`; no Windows sandbox runs.
- **The unit's process is `exec-shim`,** a subcommand of the agent binary
  (`cmd/discobox-sandbox-agent/main.go`, `execs/shim.go`). It runs as root and:
  - drops to the exec's user for the child (`credential_linux.go`);
  - reads the environment and raw-secret file paths from the owner-only
    runtime record `/run/discobox/execs/<id>.json`, never from argv
    (`shimargs.go`, #1076);
  - owns the PTY or pipes (`procio`) and a `charmbracelet/x/vt` emulator
    (`shimruntime`), which parses OSC 7501 and gives title, screen-change
    time and `/screen`;
  - serves the framed attach stream (`pkg/execstream`, with resume);
  - types a terminal's startup command once the line editor is ready
    (`writeStartupCommand`, ADR 0027);
  - writes the transcript itself, with `AsyncLogger` into the agent's SQLite
    (`exec_log_chunks` in `/var/lib/discobox/sandbox-agent.db`);
  - writes the exit status to its runtime record, which `execs.Watcher` sees
    (ADR 0115).

  The agent talks to it over HTTP on `/run/discobox/execs/<id>.sock`
  (`shimproxy`).
- **Everything else reads `execs.Exec`.** That includes `terminal` (identity,
  revive, primary), `services`, `monitors`, `autostop` (attachers, last access,
  program status, screen change, primary exit), `agentstatus`, `oomwatch`
  (keyed on the `discobox-exec-*` unit name), `files`, `sourceconverge`,
  `resources` and the agent's handlers.
- **The exec API** is the agent's `.../execs` routes (`api/openapi/server.yaml`,
  tagged `x-sandbox-agent`): create, list, get, delete, attach (WebSocket and
  one-shot), start, screen, input (text and named keys), wait, logs, events and
  resources. Signals ride the attach stream; there is no stop route other than
  delete. The server proxies the routes to the pool agent, which proxies them
  to the box. The server's sshd builds execs through the same API (ADR 0024).
  The CLI's `attach`, `exec`, `send`, `send-key`, `capture` and `wait`, and
  the console's `termpane`, use the framed stream or these routes. Exec
  records live only in the agent's SQLite; the server keeps a sealed
  inventory copy for reads while a box is stopped.
- **Bundles and platforms.** The platform bundle (`sandbox-agent/Dockerfile`)
  carries feature trees for linux/amd64, linux/arm64 and darwin/arm64. Sandbox
  OSes are linux and darwin (`pkg/platform`).
- **The pinned Rex.** `test/rexconformance` pins Rex Server 1.0.2-preview.1
  (API revision 37) by version, commit and tarball digest. Its fixtures are
  synthetic and offline, and no binary is installed anywhere. The block
  creators that release advertises (#2114's inventory) are terminal, fs,
  onboarding and tunnel. None is a pipe process.
- **What #823 found** probing an earlier rex (API revision 10), to be
  re-checked by phase 1 (§11), which found that a terminal block does take an
  environment (§5):
  - A block's processes are the server's children.
  - A transient systemd scope can adopt one with `StartTransientUnit`
    (`PIDs=`), and stopping the scope ends every descendant.
  - A terminal block takes no environment.
  - A root process on the server's socket is admitted.
  - `--restore` brings blocks back as plain shells.
  - Rex runs only on Linux and FreeBSD as a headless server.

## Decision

**rex-server runs in every Linux box and starts the process of every exec
that has a TTY. Each such exec is a block in the box's one Rex session. Each
block's command is a small launcher from the agent binary. The launcher puts
the block in a systemd scope of its own, applies the exec's user, environment
and secrets, and keeps its transcript. The sandbox agent keeps the exec
record, its identity, and every API and CLI command built on it. Below that
line it talks to rex-server's control API. An exec without a TTY stays on
`exec-shim`. The project Rex endpoint becomes a proxy onto each box's
rex-server, not a second implementation of the protocol.**

### 1. Ownership

| Stays in the sandbox agent | Moves into rex-server | Becomes the adapter (`sandbox-agent/rexexec`) |
| --- | --- | --- |
| Exec records, runs, events and identity (`exec_records`, `exec_states`, `exec_events`), revive (0038) | The PTY, and the program as its child | Create, start, stop, delete and signal, mapped onto block calls and the launcher |
| Transcript storage (`exec_log_chunks`, 0028) | The terminal emulator, scrollback and snapshot | Screen, input and wait (0137), mapped onto `terminal.format`, `.size`, `.modes`, `.write`, `block.event` and events |
| User, environment and secret resolution (`ResolveUser`, `Environment`, raw secrets) | Title, OSC 7501 parsing, process and exit events | The exec fields autostop and agentstatus read, filled from rex events |
| Autostop, power-down, `oomwatch`, `agentstatus`, services, monitors, terminals, tools | Resize ownership between clients | Framed attach served from a rex data connection (§5) |
| The exec API, its scopes and its routes | Its own client protocol (`rex.control.v1`, data) | The box's Rex route, a filtering proxy onto rex's socket (§9) |

`execs.Manager` keeps its public shape where callers depend on it: `Create`,
`Start`, `Stop`, `Delete`, `Relaunch`, `List`, `Get`, `Screen`, `Input` and
`AwaitTerminal`. For an exec with a TTY, its unit manager, shim launch and
`shimproxy` give way to `rexexec`; an exec without one keeps them. No caller
of `execs` learns about rex.

### 2. rex-server in the box: one per box, as root, on a private socket

`discobox-rex.service` runs `rex server` as root, listening only on
`unix:///run/discobox/rex/server.sock` (mode 0600, root). It runs with
restore off and its state under `/var/lib/discobox/rex`. The agent holds one
control connection, attached to the box's one session (§3).

It runs as root, not as the run user, because execs run as root as well as
the run user today. The launcher drops to the exec's user, as the shim does
now (§4). In-box root is no new power: the run user already has sudo, and
`ExecWrite` already starts root execs. No client reaches rex's socket except
through the agent (§9).

### 3. One Rex session per box, and every terminal is a block in it

The agent creates one session, labeled with the box's name, when rex starts.
It recreates the session if rex restarts.

- A **terminal** (the primary, a harness terminal, a shell, a tool session)
  is a window holding one `com.superlogical.terminal.shell` block. The
  primary's window is first.
- A **non-terminal** (a service, monitor, one-shot or sftp) has no block
  (§6).

The run's record holds its `blockId`. A revive (0038) closes the old block
and opens a new one under the same exec id, so identity stays the exec id.
A rex restart ends every block, because restore is off. Their runs become
`lost`, and terminals revive as they do today; rex's own restore is never
used.

A block that a Rex client opens in this session (a split, a new window)
becomes a shell exec **only** once rex can start a client-opened block
through the launcher (a server-side default command; §10, U3). Until then
the box's Rex route refuses block-creating methods that do not come from the
agent, so no process in the box starts outside a scope, an exec user or a
transcript.

### 4. The launcher: scope, identity, environment, transcript, exit

Every block's command is
`/opt/discobox/current/features/core/discobox-sandbox-agent rex-launch <launch-socket> <exec-id>`, with
`shell: "none"` and `exit.on_completion: false`. It replaces the shim's role
as each exec's process and drops its PTY, emulator, stream server and HTTP
API. The launcher:

1. **Connects to the agent's launch socket**
   (`/run/discobox/rex-launch.sock`, root only). The agent checks the peer's
   pid (`SO_PEERCRED`) against rex's cgroup and the exec.
2. **Is adopted into `discobox-exec-<id>[-gN].scope`**
   (`StartTransientUnit`, `PIDs=`). The scope carries today's
   `KillMode=control-group` and `OOMPolicy=continue`. Its collection rules
   are left to implementation. Adoption happens before the program starts,
   so nothing escapes it.
3. **Takes the run's launch spec over the socket:** argv, workdir, uid, gid,
   groups, environment and raw-secret paths. The spec is resolved exactly as
   `execs.Manager` resolves it today, including the login shell plus typed-in
   job of ADR 0027. The spec is single-use and never written to disk or argv,
   replacing the runtime record's environment (#1076).
4. **Starts the program as its child,** in a session of its own and as the
   terminal's foreground group, and stays its parent. It catches job-control
   and termination signals, so they do not end it and the program does not
   inherit them ignored, delivers the agent's signals to the program's
   session as `procio` does, and exits with the program's status. A fatal
   signal is re-raised, so rex's `child_exited` and the agent agree.
5. **Keeps the transcript.** It holds a data connection to its own block from
   before the program starts, opened on a rex client of its own that it
   keeps for the run, drops the snapshot and rex's APC messages, and
   writes output with `AsyncLogger` exactly as the shim does (ADR 0028). Like
   the shim, it runs as root, so it opens the agent's database just as the
   shim does now. Input comes from the agent's proxy (§5, §9), which records
   every `terminal.write` it forwards as the exec's input stream.
6. **Reports output times and the line editor.** It reports output times
   (`outputAt`) and when the line editor is ready. The agent then types a
   terminal's startup command with `terminal.write` (ADR 0027).
7. **Records the exit** in the run's runtime record, which the Watcher reads
   (ADR 0115) whether or not the agent was up. The scope going away is the
   second signal, over D-Bus as today.

On darwin (no systemd) the launcher takes the `Supervisor`'s place: a flock
on the unit's lock, and a session kill on stop, as `supervisor_unix.go`
does. That holds only once darwin has rex (§8).

### 5. Each capability, one by one

| Capability (ADR) | How rex-server provides it | What Discobox adds | Gap that blocks the move |
| --- | --- | --- | --- |
| Terminal identity, revive (0038) | A new block per run | Exec id, generations, revive logic, unchanged in `terminal` | — |
| Harness as a typed-in job (0027) | `terminal.write` | The launcher's line-editor report; the agent types the command | — |
| Primary terminal, power-down on its exit (26-11-16-372) | `child_exited` | `autostop`'s `primaryExited`, unchanged; exit from the launcher's record | — |
| Transcripts (0028) | Its data stream | Launcher-written `exec_log_chunks`; agent-recorded input | — |
| Read, type and wait without attaching (0137, 26-10-01-397) | `terminal.format` (text, vt), `.size`, `.modes`, `.title`, `.write`; `block.event` (`key`, `paste`) | `ScreenText` built from those; named keys sent as `block.event` keys, `C-i` and `C-m` as Tab and Enter (as key events they deliver nothing); `AwaitTerminal` on rex events and output times | — |
| Status from OSC 7501 (26-10-16-424) | `program_status_changed` and `program_status_removed` events | The record held by today's rules | — |
| Activity, idle stop (0108, 0124) | Output; `terminal.format` | `screenChangedAt`: hash of the screen and alt-screen mode after output pauses, as defined today; attachers and last access counted by the agent's bridge and proxy | — (a rex screen-changed event would remove the hashing; U5) |
| Services, monitors, one-shots, sftp (0070, 0024) | — | They stay on `exec-shim` (§6) | — |
| Tool sessions (26-08-27-302) | A terminal block | The opaque label on the exec, unchanged | — |
| SSH sessions (0024) | A terminal block for one with a TTY, through the exec API | sshd unchanged; one without a TTY stays on `exec-shim` | — |
| Exec state on notifications (0115) | Events on the agent's control connection | The launcher's runtime record; scope removal over D-Bus | — |
| User, home, environment, secrets, credentials | Nothing: a block's `env` option would carry secrets through rex's API | The launch spec (§4) | — |
| Shared session bus (26-09-25-146) | — | `DBUS_SESSION_BUS_ADDRESS` in the spec's environment, as today | — |
| OOM accounting (26-12-01-242) | — | `oomwatch` keyed on `discobox-exec-*.scope` as well as `.service` | — |
| Stop and process-tree cleanup | `block.close` | `StopUnit` on the scope ends every descendant; then the block is closed | — |
| Signals | — | Agent → launcher → program's session | — |
| Resize between attachers | Its owner model (`session.own_block`) | The bridge claims on attach and on focus | — |

### 6. Execs without a TTY do not run on rex

Services, monitors, one-shot execs (`POST .../attach`), sftp and an SSH
command with no TTY need separate stdout and stderr, an input close, and
binary-safe bytes. A terminal block has none of these, and rex gives a
process with no terminal nothing that `exec-shim` does not: no screen, no
snapshot and no client of its own to share it with. They stay on `exec-shim`,
which is not removed.

The split is by the exec's stdio. Both runtimes serve attach on
`pkg/execstream`, the shim for pipes and the agent for terminals.

### 7. Discobox clients keep the exec API; the agent bridges attach

The exec API and the CLI commands built on it stay as they are: `attach`,
`exec`, `send`, `send-key`, `capture` and `wait`, plus the console's
`termpane`, the sshd, port tunnels and the inventory. Nothing user-facing
changes.

`GET .../execs/{id}/attach` is served by the agent. It opens a rex data
connection to the run's block, writes the snapshot as VT in `Stdout` frames,
then copies output to `Stdout` frames. A client's `Repaint` is answered with
a new data connection. It hosts `pkg/execstream`'s resume
layer itself, so positioned, acknowledged input survives a dropped client
connection as it does today. An input position is acknowledged once
`terminal.write` returns. `Resize` maps to `terminal.resize`, `Signal` to the
launcher, and `Exit` to the exit in the run's runtime record, which the launcher
writes.

The snapshot reaches the bridge as VT because the agent decodes rex's
binary `GHOSTSNP` snapshot itself, in Go (`sandbox-agent/rexexec/ghostsnp`),
from Ghostty's published format. No cgo enters the agent. rex is not pinned
(§8), so nothing pairs the decoder with a box's rex: a format version it does
not know is passed over, the attach streams without a repaint, and the
conformance suite in CI, which runs what the install step installs, shows it.

rex answers a program's terminal queries itself, with a client attached or
not, and its data stream carries the queries on. The agent takes the ones rex
answers out of what it sends a client, whose terminal would otherwise answer
them a second time into the program's input.

### 8. Getting rex-server into a box

- **Installed by the box, not carried by the bundle.** A `rex` feature tree
  (`sandbox-agent/features/rex`) in the platform bundle, for Linux, holds the
  unit and an install step that runs rex's own installer
  (`https://pkgs.superlogical.com/rex/install.sh`, which is public). The
  bundle carries no rex binary. Since phase 3 (§11) the feature is on unless
  a box's settings turn it off. Where the feature is off or absent, the
  agent runs execs as today. This is a capability that is present or absent
  at runtime, not a build switch. A box that asked for it and could not
  install it reports the feature `failed`.
- **Not pinned.** rex moves too fast for a pin to be worth keeping (the
  owner, #2220): a box takes the newest release of rex's stable channel when
  it provisions. The whole feature is left out of snapshots: boxes that did
  have it turned off are made from the same ones. `test/rexconformance` runs a live suite in CI against what
  that same install step installs, so a release that breaks what Discobox
  relies on shows there. Its offline fixtures stay as the recorded baseline.
- **darwin guests** keep `exec-shim` under the `Supervisor` until a headless
  macOS rex-server exists (U4, phase 6).
- **Windows**: no Windows sandbox runs, and the Supervisor's Windows half was
  never written. A Windows sandbox, when one is wanted, needs a Windows rex-server and its
  own ADR. Linux boxes on a Windows host (wslc, hcs) are Linux boxes and get
  rex like any other.

### 9. The project endpoint proxies each box's rex-server (#2114, #2116, #2120)

- **The box's Rex route.** The agent serves `.../sandboxes/{id}/rex/...`,
  proxied through the pool agent and the server like attach, with the attach
  scopes (`ExecRead`, `ExecWrite`). It forwards to rex's socket:
  - control frames are read, so it can record input (§4) and refuse what §3
    refuses, the session's creation and destruction, and the `server.*`
    administration methods;
  - data connections are passed through byte for byte.
- **`/rex/{projectId}`** stays a server-side endpoint, but it routes rather
  than implements. The server answers project-scoped methods itself: session
  listing and bootstrap (one session per unarchived box), `server.*`,
  `hosts.*`, identity and authorization. Session-, block- and creator-scoped
  methods are forwarded to the owning box's Rex route, with session ids
  namespaced by box. Each box's events are merged into one ordered project
  stream, with the server assigning the sequence.
- **What that changes:**
  - #2114's inventory shrinks to the project-scoped methods. Every block,
    terminal and session method comes from rex itself.
  - #2116 becomes the routing proxy and the merged event sequence; the
    reconnect work reduces to mapping cursors.
  - #2120's agent-side `rexterminal` and synthesized snapshot are dropped.
    Its control-plane authorization and tickets are kept.
  - How `session.create` and `session.destroy` map to box lifecycle stays
    #2114's decision.

### 10. What rex-server lacks, to ask of it

The owner holds the relationship with rex's authors. Each item names the
phase it blocks.

- **U1:** a block flavor for pipe processes. No longer asked for: execs
  without a TTY do not run on rex (§6).
- **U2:** a VT-encoded snapshot at a known output position on data connect.
  No longer blocks anything: the agent decodes the binary snapshot (§7).
- **U3:** a server-side default command for blocks a client opens. Blocks
  client-opened blocks (§3), not any phase.
- **U4:** a headless rex-server for macOS. Blocks phase 6.
- **U5** (optional): a screen-changed event, replacing the agent's hashing.

### 11. Phases

Each phase is landable alone and is its own issue. Phases 2–4 are behind the
`rex` feature, which stayed off by default until phase 3 landed.

1. **The `rex` feature** ([#2220](https://github.com/discobox-ai/discobox/issues/2220)): the feature
   tree, install step, unit and live conformance suite. Re-check every claim
   about rex in this ADR against the release it installs: running as root,
   scope adoption, named keys and restore.
2. **TTY execs on rex through the launcher** ([#2221](https://github.com/discobox-ai/discobox/issues/2221)): `rexexec`, the
   launcher, scopes, the launch spec, the transcript, exit, stop and signals,
   the status fields, `ScreenText` and wait, oomwatch on scopes, and the
   run's `runtime` and `blockId`. Covers the primary, harness terminals,
   shells and tool sessions.
3. **Attach over rex** ([#2222](https://github.com/discobox-ai/discobox/issues/2222)): the framed-stream bridge with resume in the
   agent, over the decoded snapshot (§7). The `rex` feature defaults on for
   Linux.
4. **The box's Rex route and the project endpoint as its proxy** ([#2223](https://github.com/discobox-ai/discobox/issues/2223)):
   re-scopes #2116, which it carries with it.
5. **Dropped.** Pipe execs on rex
   ([#2224](https://github.com/discobox-ai/discobox/issues/2224)): they stay
   on `exec-shim` (§6).
6. **darwin guests on rex** ([#2225](https://github.com/discobox-ai/discobox/issues/2225)): after U4.
7. **Remove the shim's terminal half**
   ([#2226](https://github.com/discobox-ai/discobox/issues/2226)): its PTY,
   screen emulator, terminal repaint, screen, input and wait, and the
   feature's `off` path for Linux, once no terminal can fall back to it. Any
   terminal run still on the shim is marked `lost`. `exec-shim`, the unit
   managers and the run's `runtime` field stay for execs without a TTY.
   Update the `DESIGN.md` files.

### 12. Migration and rollback

- **Running boxes.** A run is never moved. The run's new `runtime` column
  (`shim` or `rex`; an old row reads as `shim`) says which runtime it is on.
  Runs already on the shim keep it until they end. The next run of the same
  terminal (a revive, a relaunch) and every new exec with a TTY go to rex
  once the feature is ready. A box needs no restart beyond its agent picking
  up the new bundle.
- **Records and transcripts.** The same tables, written in the same format.
  The new columns come by migration, with no backfill. Old transcripts and
  events stay readable through the same routes, and the server's inventory
  copy keeps its shape.
- **Rollback, through phase 6.** Turning the `rex` feature off for a box or a
  pool sends new runs back to the shim. Stopping rex ends its runs as `lost`,
  and terminals revive on the shim, which costs each terminal one revive.
- **Rollback, after phase 7.** An earlier platform bundle. Its agent finds no
  shim for a rex run, marks it `lost`, and revives it on the shim.

## Alternatives rejected

- **Implement the Rex protocol in Discobox over our shims (#2114's
  decision).** It means matching a large, moving API (layouts, keymaps,
  creators, `GHOSTSNP`) against a client we don't control, with our emulator
  forever behind libghostty's. The owner's goal is that rex-server owns the
  terminals, which this cannot meet.
- **Rex blocks behind a per-exec stream protocol (#823).** That put rex only
  under TTY execs run as the run user, and made every client choose a
  protocol. Here, every terminal moves, root's included, and the agent hides
  which runtime a run is on.
- **Discobox clients speak rex natively** (the CLI, console, sshd). The CLI
  would need libghostty-vt, which is C/Zig, while release CLIs build with
  `CGO_ENABLED=0` for every target. Its snapshot format would have to stay
  paired with every box's rex, and every client would be rewritten. A bridge
  in the agent owes that pairing for the snapshot alone, which it decodes
  (§7).
- **The agent keeps the transcript from its own data connection.** The
  agent's restart or crash leaves a hole. The launcher lives exactly as long
  as the program, as the shim does.
- **Blocks run in rex's cgroup, with no scope.** A stop or an OOM could not
  be attributed to an exec. A `setsid` child survives `block.close`, and
  `oomwatch` and the resources collector lose their per-exec groups.
- **Adopt the block's process into a scope after it starts.** Whatever the
  program forks first escapes. The launcher is adopted before anything runs.
- **rex-server as the run user, with root execs through sudo or a second
  server.** Two servers split a box's execs into two sessions. sudo changes
  the process tree and environment of every root exec.
- **One Rex session per terminal (#823 §4).** That breaks the project
  endpoint's one-box-one-session projection, which the proxy then could not
  route without rewriting layouts.
- **Pipe execs as terminal blocks.** A PTY merges stderr, has no input
  close and is not binary-safe, and programs change behaviour on a TTY.
- **Pipe execs relayed by the launcher inside a terminal block, or a rex
  block flavor for them.** Both add a second way to run what `exec-shim`
  already runs, and rex gives a process with no terminal nothing more (§6).
- **Carry a pinned rex binary in the platform bundle.** Every box would run
  the same rex, tested before it ships. The owner rejected it: rex moves too
  fast, and the public bundle would redistribute it.
- **rex's own restore.** It brings blocks back as plain shells, not their
  commands. Revive (0038) is the one way a terminal comes back.

## Open questions for the owner

- **Q1. Redistribution and CI.** Answered with phase 1: the bundle carries no
  rex binary, and the installer is public, so neither builds nor CI need a
  credential (§8).
- **Q2. Pipe execs.** Answered with phase 3: they stay on `exec-shim` (§6).
- **Q3. The attach snapshot.** Answered with phase 3: the agent decodes
  `GHOSTSNP` in Go (§7).
- **Q4. Client-opened blocks.** Until U3 lands, is it right for a box's Rex
  route to refuse splits and new windows from Rex Desktop?
- **Q5. Native Rex clients without a Discobox token** (Rex Desktop, the rex
  CLI). Should they reach a box through a `discobox rex <box>` local
  forwarder, or only through the project endpoint over the tailnet (#2114)?

## Consequences

- Every Linux box runs one more long-lived process. A rex crash or upgrade
  ends every run in the box, and terminals revive.
- Each run still has a process beside the program (the launcher), lighter
  than the shim: no PTY, no emulator, no server.
- A box has two runtimes for good, and the run says which. An exec without a
  TTY never shows in a native Rex client.
- Input through rex is UTF-8 text (`terminal.write`). Input that is not
  valid UTF-8 cannot reach a terminal.
- Two boxes can run different rex versions, and a rex release can break a
  box, or the live suite in CI, with no change in this repository.
- The emulator behind `capture`, `wait` and the console's repaint becomes
  libghostty's. Screens can differ in detail from `x/vt`'s.
