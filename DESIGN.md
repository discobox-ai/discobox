# Design Overview

## System Pattern

The server stores desired resource intent and reconciles actual sandbox runtime
state through sandbox providers. Providers own runtime-specific mechanics and
report or expose observed runtime state back to the server.

Accepted intent is persisted together with a dirty mark for the resource in one
transaction. The level-triggered reconcile engine (`server/internal/reconcile`)
runs that resource's reconciler against the latest persisted state; newer intent
re-marks the same resource rather than queuing or canceling work. See
[`server/internal/reconcile/DESIGN.md`](server/internal/reconcile/DESIGN.md).

The server never decides placement from resource figures it is sent (free
disk, CPU, memory): those are reported for display, stale and overcommitted
by design. A pool or box that finds it cannot take more work judges that
itself and pushes back with a typed signal, such as a pool's
`schedulable: false` and the typed health condition that caused it, and the
server obeys it.
A box is untrusted, so a signal from a box may only ever hold back that box
([ADR 26-11-26-003](docs/adr/26-11-26-003-a-pool-whose-disk-is-nearly-full-takes-no-new-sandboxes-and-says-why.md)).

## High-Level System Design

At the system boundary, Discobox comprises these cooperating concepts:

- **Server**: the control plane and API surface. It stores which sandboxes
  should exist and with what spec, and coordinates reconciliation toward that.
  It holds no opinion about whether a sandbox is running: power state is
  observed and reported by the pool agent, and start/stop/restart are
  instructions forwarded to it (ADR 0017 §9).
- **Pool**: the user-visible sharing boundary sandboxes are scheduled into,
  and its own runtime host (ADR-0003, ADR-0006). Sandboxes in one pool share a
  cache volume, the pool's CPU and memory, and a kernel/host; a pool binds immutably
  to one provider instance, and its host runtime (container/VM/pod) is
  replaceable in place under the pool's identity.
- **Sandbox provider**: the Go-level runtime integration interface implemented
  by provider backends. A provider instance is backend identity only —
  capacity and sharing policy live on pools.
- **Pool-local sandbox operations API**: the REST/OpenAPI runtime-operation
  interface exposed by a pool agent for sandboxes hosted on that pool.
- **Sandbox agent API**: the in-sandbox REST/OpenAPI interface the sandbox agent
  serves from inside each sandbox; the server reaches it through the pool
  agent's sandbox-directed routes.

A person signs in with a token from an identity provider the operator trusts
for people. The server holds them to the role a project's admins gave them
there
([ADR 26-12-14-049](docs/adr/26-12-14-049-a-person-signs-in-through-an-identity-provider-and-a-projects-admins-grant-their-role.md)).
The server keeps no record of a person beyond those roles, and it does not run
a sign-in flow. A client that runs an OAuth sign-in for a secret stores the
resulting tokens on the server, and the server refreshes them. The operator is
the server's own user, reached by the CLI. External workloads present
OIDC bearers and act under a fixed project role. See
[`server/internal/auth`](server/internal/auth/DESIGN.md).

```mermaid
flowchart LR
    cli["CLI"] -->|"generated client"| server["Server / control plane"]
    clients["API clients"] --> server
    workload["External workload"] -->|"presents OIDC ID token"| server
    person["Person"] -->|"presents OIDC token"| server
    server -->|"Go interface"| provider["Sandbox provider"]
    provider -->|"delegates access"| sandbox["Pool-local sandbox operations API"]
    server -->|"REST/OpenAPI through provider"| sandbox
    sandbox -->|"sandbox-directed routes"| agent["Sandbox agent API"]
    provider -->|"observed runtime state"| server
```

The root design intentionally stops at this integration view. Interface details
belong to the owning component docs.

## API Contracts

Use contract-first REST API development for public and provider-delegated REST
surfaces:

- Server REST API: control plane API consumed by the CLI and external clients.
- Pool-local sandbox operations API: runtime operations exposed by pool
  agents and reached through provider-delegated access.
- Sandbox agent API: in-sandbox API exposed by the sandbox-agent runtime.

The OpenAPI contract is the canonical API definition. Generate server handlers,
client types, validators, and documentation from the contract instead of deriving
the contract from Go handler code. Current contracts are intentionally split by
surface:

- `api/openapi/server.yaml` is the canonical control-plane REST API contract.
- `pool-agent/api/openapi/pool.yaml` is the canonical pool-local sandbox
  operations API contract. `pool-agent/generate.go` generates combined
  client/server transport code into `pool-agent/api/gen` and stable schema
  aliases into `pool-agent/api/model`; `pool-agent/server` adapts the
  generated server scaffold to local runtime operations.
- `api/openapi/sandbox.yaml` is the complete sandbox agent REST API contract.
  Generate it with `api/internal/gensandboxopenapi` from the shared operations
  marked `x-sandbox-agent` in `server.yaml` and the pool-facing operations in
  `api/openapi/sandbox-agent-only.yaml`. Shared schemas live in `server.yaml`.
  Schemas used only by agent operations live with those operations. The
  generator maps shared operations to the sandbox agent's existing wire
  paths independently of their public server paths. See the
  [server API boundary](server/DESIGN.md#api-boundary) for routing and aliases.
- `/etc/discobox/sandbox.json` (the sandbox's effective runtime config, and its
  static bootstrap: placed before the agent exists, never rewritten, no private
  key — ADR 26-10-08-127) is not a REST contract and is not OpenAPI-generated. It is the hand-written
  `sandboxconfig` package — see `pkg/sandboxconfig/DESIGN.md` and
  `docs/adr/0012-sandbox-config-is-three-attribute-owned-layers.md`.
- The runtime-config document a pool delivers to a running sandbox is both: a
  sandbox-agent route whose schema (`SandboxRuntimeConfig`) is in
  `api/openapi/server.yaml`, and the hand-written `sandboxconfig.RuntimeConfig`
  the pool and the sandbox share. They are one wire shape; the sandbox agent
  converts between them through JSON and a round-trip test holds them together.

## Module Boundaries

The repository root is the stable contracts/API module. Server-owned
persistence, provider contracts, and provider implementations live in the server
module so provider adapters can use server-internal control-plane contracts.
`go.work` joins the root and the nested modules below.

```mermaid
flowchart TD
    cli["github.com/discobox-ai/discobox/cli"] --> root["github.com/discobox-ai/discobox"]
    cli --> termpane["github.com/discobox-ai/discobox/termpane"]
    server["github.com/discobox-ai/discobox/server"] --> root
    server --> poolAgent["github.com/discobox-ai/discobox/pool-agent"]
    poolAgent --> root
    sandboxAgent["github.com/discobox-ai/discobox/sandbox-agent"] --> root
    agentCred["github.com/discobox-ai/discobox/access"] --> root
    root & cli & server & poolAgent & sandboxAgent & termpane --> x["github.com/discobox-ai/x"]
    root --> irohGo["github.com/discobox-ai/iroh-go"]
    server & poolAgent --> vm["github.com/discobox-ai/vm"]
    server --> envelope["github.com/discobox-ai/envelope"]
```

The diagram draws every discobox-ai module each module's own packages import.
It leaves out the development tools' modules (`discobox-ai/hooks`, which the
root module also requires for `test/repohooks`, and `discobox-ai/watchnbuild`),
and the discobox-ai forks the `go.mod` files use only through `replace`.

- Root module: public API definitions, control-plane OpenAPI documents,
  generated API clients/scaffolds, the cross-module contracts in the package
  map below, and the exec attach stream: the wire protocol
  (`pkg/execstream/frame`), the duplex `execstream.Conn`
  seam, resumable positioned delivery (`pkg/execstream/resume`), and both roles:
  `pkg/execstream/host` serves a process's output to attached clients, and
  `pkg/execstream/client` attaches a caller's stdio to a remote process.
  `pkg/execstream/inputqueue` holds a stream's input between the goroutine
  reading it and the one writing it on, bounded in bytes and never waited on
  by the reader, for both ends of the pool console's terminal (ADR
  26-12-11-469).
  `pkg/execstream/keepalive` is the attach websocket's in-band keepalive, for
  an attach that agrees its subprotocol: pings and pongs as frames queued
  with the data, one frame writer, and a peer judged gone only by a read
  waiting with nothing arriving (ADR 26-11-24-684). The agent's bridge, the
  CLI and the SSH server all use it; `pkg/wskeepalive` stays the fallback.
  `execstream.Prober` is the optional physical-transport timing capability;
  `resume` combines its heartbeat RTT with positioned-action acknowledgement
  RTT and emits transport-neutral timing events for frontends.
  `execstream.Delivery` is the optional capability reporting how far the host
  has caught up with what the client wrote, which only a positioned stream can
  answer; `pkg/execstream/client` uses it to tell an interrupt the remote applied
  from one a stalled stream swallowed. See
  [`pkg/execstream/resume/DESIGN.md`](pkg/execstream/resume/DESIGN.md) for the consumer
  contract and status interpretation. The platform halves stay with their
  platform — the PTY and
  screen emulator in `sandbox-agent`, terminal control in the CLI — so the
  shared module never grows a terminal dependency. See
  [ADR 0008](docs/adr/0008-attach-stream-packages.md).
  A one-off stream can require an explicit exit status (`client.Options.RequireExit`)
  so a lost connection, an unhandled Error frame, or input finding the stream
  closed cannot count as command success (`client.ErrNoExit`); interactive
  streams still allow detach without completion.
- CLI module: `discobox` command implementation; depends on root generated
  clients/contracts for normal user commands and talks to the control plane
  through the Server REST API. It does **not** depend on the server module:
  `discobox admin server` resolves a `discobox-server` binary — one beside the
  executable, or one staged from the manifest the release linked in — and runs
  it as a child, which is also what local auto-launch starts
  ([ADR 0099](docs/adr/0099-the-cli-downloads-the-server-it-starts.md)).
  A pull request's files changed in the console are the sandbox image's
  discobox-review binary (`REVIEW_VERSION` in `sandbox-agent/Dockerfile`), run
  in the discobox; the CLI does not import it.
- Server module: control plane implementation, persistence models, sandbox
  provider Go interfaces, provider manager, and Docker/VM/cloud/pool-backed
  provider implementations. It imports the pool-agent module for what the two
  ends of the pool hop share: the boot contract, API types, transport, and auth.
- Shared generic libraries live in [`discobox-ai/x`](https://github.com/discobox-ai/x)
  — `frontmatter`, `gormdb`, `gitutil`, `id`, `selection`, `shorttmp` — consumed
  at the latest commit on its `main`. Nothing there knows about Discobox; a
  helper that would have to is not generic and belongs in the module that needs
  it.
- Pool-agent module: in-guest pool host process, the pool boot contract
  (root `poolagent` package) that providers consume, pool-local runtime DTOs,
  the generated pool-local sandbox operations API server adapter, and the
  machine provisioner (`provisioner`: place a tree in a disco-vm machine and
  run one command there); depends on root contracts and OpenAPI types, and on
  disco-vm (`github.com/discobox-ai/vm`) by commit, so that the root module
  does not.
- Root module: the repository's own dev and build tools under `internal/cmd`,
  including the local Docker development image watcher for the sandbox base
  image and the agent, pool, platform and harness bundles, plus the versioned
  development-image manifest contract (`devimage`) shared with the server.
- Sandbox-agent module: in-sandbox agent REST API runtime environment and harness
  implementation; depends on root contracts and generated API types.
- Agent-credential CLI module: `discobox-access`, the in-sandbox client of
  the agent credentials protocol. It is its own module and its own binary — not
  an `argv[0]` alias of the sandbox agent — because it is meant to be liftable
  into another repository, and it depends on nothing but the stdlib-only
  protocol package, `agentcreds`. See
  [`access/DESIGN.md`](access/DESIGN.md).
- Termpane module: `termpane`, a Bubble Tea component that draws a live
  terminal from any stream; the CLI uses it. It depends on nothing else in
  this repository. See
  [`termpane/DESIGN.md`](termpane/DESIGN.md).

Pool-agent and sandbox-agent implementations cannot depend on packages under
Go `internal/` outside their module. Provider implementations are part of the
server module and may depend on `server/internal`.

Root module package map. Shared library packages live under `pkg/`. A
directory stays at the repository root only when it is a component in its own
right — `api` (the OpenAPI contracts and their generated code), `harness` (one
Docker image context per harness), `proxy` (the pool proxy), the nested
modules — or Go gives the location meaning (`internal`).

| Package/path | Ownership |
| --- | --- |
| [`api/openapi`](api/openapi) | Canonical OpenAPI source contracts owned by the root module: the server REST API, plus sandbox-agent-only source and the generated sandbox contract. Pool-agent-owned contracts live under `pool-agent/api/openapi`. |
| [`api/gen`](api/gen) | Generated client/server API scaffold from `api/openapi/server.yaml`, plus small handwritten helpers over generated types (list iterators). |
| [`api/sandboxgen`](api/sandboxgen) | Generated client/server API scaffold from the generated sandbox agent contract `api/openapi/sandbox.yaml`. |
| [`api/model`](api/model) | Generated stable aliases for server REST API schema types, and the hand-written `type` values of the problems a client tells apart. |
| [`api/internal`](api/internal) | The generators behind the `api/model` aliases and the `sandbox.yaml` contract, and `genogen`, which runs ogen into a temporary directory and syncs the result into `api/gen`, `api/sandboxgen` and `pool-agent/api/gen`. |
| [`pkg/requestprogress`](pkg/requestprogress) | Transient request phases carried in HTTP 102 responses, repeated on a heartbeat while a phase lasts, with a context reporter for servers and an HTTP trace observer for clients; final JSON responses remain unchanged. |
| [`pkg/gitprogress`](pkg/gitprogress) | Git clone/fetch progress meters shared by the sandbox agent and pool pulls; numeric stages, object counts and bytes, with bounded error messages. |
| [`pkg/configfile`](pkg/configfile) | The engine behind a schema-checked YAML configuration file whose Go struct is its source of truth: struct tags declare each setting, and one walk over them gives the strict decode (a key nothing defines is an error naming it), the environment overlay, the commented reference file and the JSON Schema. Shared because the server's `server.yaml` (ADR 0096) and the CLI's `client.yaml` (ADR 26-10-09-389) must be checked and documented by the same rules; a repository's `.discobox/settings.json` takes its schema from the same walk. |
| [`pkg/devimage`](pkg/devimage) | Versioned watcher/server contract for content-addressed development Docker image sets, the bundles beside them — exported as OCI image layouts, or in build-mode described for a pool's daemon to build — and their opt-in environment keys. |
| [`pkg/fsdurable`](pkg/fsdurable) | Writes that survive a crash of the host, not only this boot, and the one place a staged write syncs: a file staged beside its path, written by the caller (streamed, chmodded, chowned, checked) and committed by a synced rename or a link that refuses a taken name, its directory synced unless the caller cannot read it (`Create`, `CreateIn` inside an `os.Root`, `File.Commit`/`CommitNew`), or written whole at a mode (`WriteFile`); a symbolic link swapped in the same way (`Symlink`); a removal that sticks (`Remove`); a staged tree flushed before its rename (`SyncTree`, or `SyncDirs` when its files are durable already); a directory flushed by path (`SyncDir`) or inside an `os.Root` (`SyncIn`); and a flush of every filesystem for a write made by another process. A staged file's name is `.<name>.<random>.tmp` (`IsStaged`). |
| [`pkg/genfile`](pkg/genfile) | How a code generator writes its output: only a file whose bytes differ, staged and renamed over it keeping its mode (`WriteFile`), and a generator's temporary output directory synced into its package, removing a generated file no longer produced (`SyncDir`). Every Go generator `go tool task generate` runs writes through it (the one Node generator, `scripts/build-harness-settings.mjs`, keeps the same rules in its own `writeIfChanged`), so a run that changes nothing touches nothing the hooks watch (an in-place or delete-and-recreate rewrite sets off every Go hook). Shared because the generators live in the root, CLI, server and pool-agent modules. |
| [`pkg/agentlayer`](pkg/agentlayer) | How the sandbox agent reaches a box (ADR 26-10-16-423 §7, ADR 26-10-24-953 §§1–2): the box's content store layout (`/opt/discobox/bundles`, each applied bundle linked by name at `by-name/<name>`), the agent bundle's one layer (the agent alone) and the `/opt/discobox/current` link the agent runs from and the layer a running agent names on its `/healthz` (`RunningLayer`, `Health`), the ordered list of bundles a box applies (`Pins`), and the agent's own boot units. A pool's Docker runtime places it in a container before every start (`Archive`), and the agent fills the rest of the store itself; a pool's maker also places the pool's bundles' blobs where its store applies them from (`PlacedDir`, ADR 26-10-30-875 §5). It also holds the snapshot contract (`SnapshotPlan`, ADR 26-10-16-423 §8, ADR 26-11-03-986 §§1, 3): the plan a box provisioned for no sandbox is given on the stdin of the agent's snapshot command (`SnapshotCommand`), which its taker runs as one exec whose exit status and stderr are the result, and the seal (`SealedFile`) a box made from a snapshot takes an identity of its own by. And it holds the pool console's terminal contract (`ConsolePTYCommand`, ADR 26-12-11-469): how a backend runs the agent's helper and the exit statuses that say there is no agent, or one too old for it, which the server's console route reads. And apply's heartbeat (`ApplyHeartbeat`): `discobox-provision apply` writes it to stdout as it starts and every `ApplyHeartbeatEvery` (30 s) with the step it is on, so whoever runs apply can tell a guest that stopped answering from a long apply; an agent from before it never writes it, and `Heartbeats` tells the two apart from the agent's binary, so a pool placing an agent knows before it runs apply whether its silence can be judged. |
| [`pkg/agentcreds`](pkg/agentcreds) | The agent credentials protocol: the portable list/request contract an agent asks a person for a credential by, the environment verb a process started before a binding takes it up by, and the host-trust and egress-audit verbs, its client, an `http.Handler` over a `Service` interface, and the stable error codes and client configuration both halves share. It knows nothing about Discobox and carries no value: a granted credential is delivered by the implementation (in Discobox, a sentinel in the variable asked for, or for a raw binding the value itself or a file's path, which `list` says, [ADR 26-10-27-840](docs/adr/26-10-27-840-a-binding-may-hand-over-the-raw-value-held-in-memory-and-watched-for-at-the-proxy.md)). Standard library only, which is what lets one in-sandbox CLI work against sandbox-agent and against any other implementation. See [`docs/agent-credentials-protocol.md`](docs/agent-credentials-protocol.md) and [ADR 26-10-27-880](docs/adr/26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md). |
| [`pkg/publicaddr`](pkg/publicaddr) | Whether an address is one the internet routes, whether it is a link-local or cloud metadata address that every pool blocks, and whether an operator's allow list names a host and port. Shared because the server applies it to the addresses a person gives it, the pool proxy applies it to what a person's discoboxes reach, and the CLI's harness sign-in applies it to every address it dials ([ADR 26-12-14-049](docs/adr/26-12-14-049-a-person-signs-in-through-an-identity-provider-and-a-projects-admins-grant-their-role.md) §§5, 6). |
| [`pkg/endpoint`](pkg/endpoint) | How a client reaches the control plane and how the control plane listens, resolved from a URL scheme — and, for a `discobox://` address that names its server by DNS name, from the `_discobox` TXT record `Resolve` looks up before a dial (ADR 0116). It also owns the grammar of a discobox's own address, `discobox://<server>/<discobox>`, and `discobox:///<discobox>` for one on the reader's server (ADR 26-11-03-113). Shared because the CLI and the server must agree on what an endpoint means, and because `git`, websockets, and the generated client all reach the server through the one client it builds. The pool hops are resolved separately by [`wire`](pkg/wire). It also owns `Diagnose`, which reports reaching a server layer by layer rather than as the one error the top of the stack produces, and the transport logging behind `discobox --iroh-log` and the server's `iroh.logLevel` — both live here because the layers they describe are this package's, and nothing above it can see them. And it owns where a local server keeps its own files outside the database: its env file (`LoadServerEnvFile`) and its log (`ServerLogPath`, the launch and exit records, rotation), because the server, the CLI that launches it and reads the log back (`discobox admin server logs`), and the dev loop's run step all have to agree on them, and this root package is the one all three import. |
| [`pkg/poolauth`](pkg/poolauth) | A pool's identity and its assertions to the control plane: the identity key file on the pool's own storage (`LoadKey`, and `LoadOrCreateKey`, which makes it on demand), and PASETO v4.public assertions signed with it, audience `discobox-control-plane`, with the scopes and forwarding headers they carry. Shared because the pool agent signs them, the provisioner makes the key before its agent runs (ADR 26-10-24-953 §4), and the server verifies them. |
| [`pkg/poolassets`](pkg/poolassets) | Reading the server's asset routes as a pool (ADR 26-10-16-423 §13): a manifest or blob under `/api/pool-agent/{poolId}/assets`, signed with the pool's key, never trusted for its content. The pool agent fills its cache through it; a pool's own bundles are placed in its box by its maker instead, so the provisioner reads nothing through it (ADR 26-10-30-875 §5). The bundle client that reads through it stays the pool agent's own (ADR 26-10-24-953 §3 as amended). |
| [`pkg/goroutinedump`](pkg/goroutinedump) | Writes the process's goroutine stacks to a directory while something is stalled, rate limited and keeping the newest. The server uses it for a slow database statement, and both ends of the control-plane channel the server opens to a pool's agent use it for a stall. |
| [`pkg/wire`](pkg/wire) | How the pool agent and the control plane reach each other, and how a sandbox reaches its pool's services, resolved from a URL scheme: `http`/`https` over TCP, `vsock` over AF_VSOCK, `vsock+yamux` the same with each connection one flow-controlled stream (vz's, ADR 26-11-17-182), `unix` over a socket, for dialing and listening alike, and `wss`, a pool behind an HTTPS edge, which only `proxy/bridge` opens (through `wstunnel`). Shared because the in-sandbox `proxy/bridge` dials through it as well as the pool agent and the server's VM providers (ADR 0144 §4). Kept apart from `endpoint`, whose iroh and DNS resolution describe the client hop only. |
| [`pkg/wsrecord`](pkg/wsrecord/DESIGN.md) | Versioned WebSocket message spool format shared by the proxy capture and CLI audit viewer. |
| [`pkg/wskeepalive`](pkg/wskeepalive) | The keepalive for one end of a coder/websocket connection carrying data both ways: an end marks its reads and data writes on a `Watch`, answers pings through `Watch.AnswerPing` (`OnPingReceived`), and runs `Watch.Keepalive`, which pings only while the end is idle and calls the peer dead only for a ping failed or unanswered while it stayed idle. Shared because both ends of an exec attach that did not agree the in-band keepalive (`pkg/execstream/keepalive`) run it, the CLI's dial and the sandbox agent's `shimproxy`, and so does every Rex hop's end toward a client (`pkg/rexrelay.Client`). |
| [`pkg/wstunnel`](pkg/wstunnel) | Byte streams over WebSocket for a sandbox whose pool sits behind an HTTPS edge that terminates TLS (ADR 26-10-23-719): one stream at a time per tunnel, ended by `end`/`end-ack` so the client reuses idle tunnels. Shared because the in-sandbox `proxy/bridge` dials it and the pool's proxy unit serves it. |
| [`pkg/rexrelay`](pkg/rexrelay) | Carrying a Rex client's connections across a hop (ADR 26-12-08-817 §9): rex's control and data paths and message limits, the methods a hop passes to a box's rex (`Forwarded`, a list of what is allowed) and the canonical, exact-key reading of a request it decides by, the client's end with `wskeepalive`'s keepalive, a message-at-a-time copy, and a close passed on as the side that ended gave it (or none, so rex keeps a client that dropped for reconnecting). Shared because the sandbox agent's Rex route and the server's project endpoint both carry one. |
| [`pkg/serverroutes`](pkg/serverroutes) | The paths the Server API was served at before it moved under `/api`, and what to send for a published path so that such a server answers it. Shared because the server rewrites those paths and the CLI still sends them. |
| [`pkg/vsock`](pkg/vsock) | The AF_VSOCK listener and dialers behind `wire`'s `vsock` scheme, and the host and any-CID constants a VM guest binds and dials with. Also the framing a vz VSOCK connection carries (one flow-controlled yamux stream per connection) and the kernel parameter that asks a guest for it. Also used directly by the VM guest's `discobox-vsock-guest`. |
| [`pkg/agentreport`](pkg/agentreport) | What a pool agent reports of a sandbox agent's status: the closed set of members that the server acts on or a listing shows (`Reduce`), and whether two reports say the same thing (`Key`). Shared because the pool agent reduces a status before it sends it, and the server reduces what it receives from an older pool agent ([ADR 26-12-31-025](docs/adr/26-12-31-025-a-sandboxs-periodic-reports-live-in-tables-of-their-own.md) §2). |
| [`pkg/agentsummary`](pkg/agentsummary) | The observations a sandbox listing shows in a box's row, derived from its agent report, `runtime.agentStatus` (`Derive`): the primary program's state and kind, the primary source's Git position and diff, and a final provisioning failure. On a summary listing the server sends these in place of the report. The CLI reads the summary the server sent, or derives it from a full row (`Of`). So a row reads the same in either view, and from a server older than the summary view ([ADR 26-12-07-683](docs/adr/26-12-07-683-sandbox-listings-offer-an-agent-status-summary.md)). |
| [`pkg/programstatus`](pkg/programstatus) | OSC 7501, the Program Status Protocol: parsing a report by the spec's grammar and limits, keeping one terminal's records by its replacement and clearing rules (`Set`), choosing the record that stands for the terminal, encoding one to send on (a kind the protocol does not define left out), Discobox's own waiting kinds — `needs-input` and `blocked`, which a sandbox agent posts for a box tagged so and no report carries (`WaitingKinds`, [ADR 26-12-04-064](docs/adr/26-12-04-064-a-box-tagged-as-waiting-whose-agent-is-idle-reports-its-agent-as-blocked.md)) — and reading the status a box's agent posts for its primary terminal (`PrimaryPosted`), which `discobox ls`, the console and the server's sandbox events share ([ADR 26-10-29-316](docs/adr/26-10-29-316-sandbox-state-changes-are-a-resumable-event-stream.md)), and the window title and msg it last posted (`PrimaryTitleAndMsg`), which the server's name and activity are read from ([ADR 26-11-19-075](docs/adr/26-11-19-075-a-boxs-name-never-holds-what-its-program-is-doing.md)). Shared because the shim keeps the records of the program it runs and the console re-emits the focused box's to the terminal it runs in, and the two must read the protocol alike ([ADR 26-10-16-424](docs/adr/26-10-16-424-a-terminals-status-is-what-its-program-reports-over-osc-7501.md)). |
| [`harness`](harness) | The harness bundle contract and the hook registration drivers for sandbox terminals. The contract covers the OCI-label manifest, registration, and `Route`, the route a bundle declares for a secret or a provider. See [`harness/DESIGN.md`](harness/DESIGN.md). |
| [`pkg/programresume`](pkg/programresume) | OSC 7577, the Program Resume Protocol, from the program's side: the report that tells a terminal the command that brings its program back when the terminal starts again, or a clear, signed with the token the terminal gave the program (never sent), and the spec's limit on a sequence's length. The CLI reports its own sessions with it (`cli/DESIGN.md`, "How a Session Comes Back"). In the root module beside `programstatus` because it is a published terminal protocol, not anything of the CLI's. |
| [`pkg/releasemanifest`](pkg/releasemanifest/DESIGN.md) | Full release build inventory: source revision, CLI and server downloads with platform/size/digest metadata, named runtime image roles, and the platform, harness, agent and pool bundles. Also consumed by development builds through `DISCOBOX_RELEASE_MANIFEST`. |
| [`pkg/serverstage`](pkg/serverstage) | The description of a released server — its assets, where each is published, and what each one's SHA-256 is — and the staging that turns one into verified files on disk, one directory per version, plus the fixed run directory Windows runs a staged server from (ADR 26-11-24-372). In the root module because it is a release-format contract with two ends: the CLI decodes the manifest a release linked into it, and `internal/cmd/discobox-server-manifest` is what encodes one at build time. See [ADR 0099](docs/adr/0099-the-cli-downloads-the-server-it-starts.md). |
| [`pkg/installer`](pkg/installer) | The install scripts every release uploads — `install.sh` and `install.ps1` — and the stamp that fixes each copy to one release and its binaries' SHA-256s and sizes. In the root module for the reason `serverstage` is: a release-format contract with two ends, written by `internal/cmd/discobox-installers` when a release is published and read by the scripts on a user's machine. See [`pkg/installer/DESIGN.md`](pkg/installer/DESIGN.md) and [ADR 0110](docs/adr/0110-the-install-script-is-a-release-asset-and-a-channel-names-which-one-runs.md). |
| [`pkg/teardown`](pkg/teardown) | Offline pool inventory and removal results exchanged between uninstall and the staged server. |
| [`pkg/migratedatabase`](pkg/migratedatabase) | The capability, subcommand and environment variable by which `discobox admin server migrate-database` has the staged server copy its SQLite database into PostgreSQL ([ADR 26-12-09-704](docs/adr/26-12-09-704-a-sqlite-server-moves-to-postgresql-by-a-one-time-offline-copy-in-one-transaction.md)). |
| [`internal/cliinstall`](internal/cliinstall) | Publishes the versioned Unix CLI and records the files that the installer and CLI uninstall share. See [CLI install manager](internal/cliinstall/DESIGN.md). |
| [`pkg/imagecache`](pkg/imagecache) | The image store: images kept on this machine as an OCI image layout, and the downloader that fills it, fetching only missing blobs for one platform, resuming a blob whose transfer ended early from the bytes already on disk, and verifying each, and the blob reads and writes a layout of blobs no entry names is filled with. The CLI stages the images its server names into it before starting that server; the server keeps its asset store, which serves bundles to pools, as another, and each pool its pull-through cache of that store, both reading a bundle's manifests and walking what a pin reaches with this package (ADR 26-10-16-423 §13), and hands the CLI's to its providers, which fetch a VM guest through it, and the engine loads a container image from it into a pool's daemon before pulling, in an archive from which both Docker image stores keep the registry digest a sandbox is pinned to. The layout's format is this package's alone. In the root module because the CLI and the server both use it, and stdlib-only so the CLI's module graph gains no registry client. See [ADR 0113](docs/adr/0113-the-cli-stages-the-images-its-server-loads.md). |
| [`pkg/copyarchive`](pkg/copyarchive/DESIGN.md) | Restricted, rooted streaming copy archives shared by the CLI and default-user files helper. |
| `pkg/tarlinks` | Shared hard-link identity index for streamed copy and durable sandbox archives. |
| [`pkg/tarsums`](pkg/tarsums) | A tar archive whose last member is a `SHA256SUMS` in `sha256sum`'s own format, and a reader that ends it with `io.EOF` only once that member has arrived and matched. Shared because every hop of a discobox transfer writes and verifies one — the sandbox agent's export mode and the pool agent for a sandbox's tree, the server for a `.dbox` — and each writes its own sums only after verifying what it read. See [ADR 0123](docs/adr/0123-a-discobox-is-exported-as-its-spec-and-its-durable-tree.md) §8. |
| [`pkg/sandboxtree`](pkg/sandboxtree) | A sandbox's durable tree as a tar: its subtrees (`data`, `sources`, `origins`), the walk that writes a directory into one — hard links stored once, sockets and fifos skipped, a file that changed length ending the archive — and the check that an entry's name is inside the subtrees a writer may send. Shared because two processes write one tree: the sandbox agent's export mode writes `data` and `sources`, and the pool agent verifies that stream, re-emits it and adds its own `origins` ([ADR 0129](docs/adr/0129-the-sandbox-agent-reads-the-tree-an-export-carries.md)). |
| [`pkg/hostscope`](pkg/hostscope) | The one spelling of a destination host every side shares (`Normalize`, `List`: lowercased, no port or IPv6 brackets, no trailing dot, which is `Host`'s reading, and an IP literal as its one address: an IPv4-mapped IPv6 address, a numeric or short IPv4 spelling inet_aton reads (`3221225985`, `192.513`, `0xc0.0.2.1`) and a well-known NAT64 address (`64:ff9b::/96`) as the IPv4 address, an IPv6 zone kept only on a link-scoped address, where it names the link; a host that is not ASCII mapped as Go's transport maps it before it dials (UTS 46: `１２７.0.0.1` is `127.0.0.1`, `ＡＰＩ.h` is `api.h`); `Host` alone, the host as written, is what the proxy presents a client or dials), and what a credential's report scope covers: a scope covers itself and everything beneath it, never its parent. The proxy's match of a request against a report scope (ADR 26-10-13-595) is what still reads that rule; a secret route's host does not — it covers itself alone, and `*.h` names the hosts beneath h (`secretroute`, ADR 26-10-27-880 §4), so a route is never matched with `Covers`. Shared because the control plane stores hosts in the form the proxy reports them, and a spelling that differed would match nothing. |
| [`pkg/hostport`](pkg/hostport) | A port read as the number Go dials, written one way (`Port`: `0443` is `443`), so a rule keyed by a port is not stepped around by a padded one. Its own package, standard library only, because `agentcreds` reads a trust's port with it and must stay standard library only for `discobox-access`, while `hostscope` links `golang.org/x/net/idna`. |
| [`pkg/secretroute`](pkg/secretroute) | Shared credential allow-list normalization, containment and matching. A live grant must cover every request reading and placement in each required list. The pool enforces grants independently and in accordance with their expiry. |
| [`pkg/bindingplan`](pkg/bindingplan/DESIGN.md) | What approving one part of a credential request does to the bindings the asking discobox already holds of the secret (ADR 26-11-02-022 §5): which is kept and updated, which go, which lose their use side or are split. The server applies it; the CLI and the console show it before a person approves. Shared so the rule shown is the rule applied. Standard library only. |
| [`pkg/credentialpolicy`](pkg/credentialpolicy/DESIGN.md) | Credential policy files (ADR 26-10-30-584): the strict versioned JSON format, literal path-segment parameters, and their resolution into concrete routes. The CLI resolves a person's files before writing a binding; the server resolves the documents a credential request carries (ADR 26-11-02-022 §2). Shared so a document means one thing wherever it is read. The editor schema is `cli/credential-policy.schema.json`. |
| [`pkg/secretformat`](pkg/secretformat) | The shape of credential values: a generative template that mints a sentinel byte-identical to a real provider key, and inference of a template from a real value. The control plane mints every sentinel from it; it is shared because the console checks a format a person writes against the same grammar before sending it, so a template it accepts is one the control plane can mint from. |
| [`internal/hostid`](internal/hostid) | This machine's generated, persisted Discobox identity, which a client reports as the origin of what it creates: it files a discobox under where it was created (ADR 0111), says which machine holds a local source's directory, and keys the pool cache of a source with no remote. The control plane resolves none of its own. |
| [`internal/originkey`](internal/originkey) | Derives the origin key: where a sandbox belongs on the client that created it (ADR 0111). Shared so client and server cannot drift on it. |
| [`pkg/sourceref`](pkg/sourceref) | How a source is named — `LOCATION[@REF][//PATH]`, a directory, a Git URL or GitHub `owner/repo` — and when two names are one source: the parse, the key that compares them, the short spelling a listing shows, and the remote normalization the pool cache keys by. In the root module because the CLI, the console and the server's skills-source check read it alike. See [`pkg/sourceref/DESIGN.md`](pkg/sourceref/DESIGN.md) and [ADR 26-10-15-664](docs/adr/26-10-15-664-a-source-is-named-one-way-everywhere.md). |
| [`pkg/sse`](pkg/sse) | Reads a server-sent events stream: each event's id, type and data, an id-only block as the cursor move it is, and other fields such as `retry` to the caller, a caller-set line bound, and the streams' heartbeat (`PingEvery`, which the server's sandbox event stream and the sandbox agent's provisioning log and watch send, and `QuietAfter`, after which a reader takes the stream for dead). Shared because the server's sandbox event stream has several clients: the CLI's `discobox events` and console, and the `discobox-box` monitor in a box ([ADR 26-11-01-560](docs/adr/26-11-01-560-discobox-box-watches-other-boxes-through-the-sandbox-event-stream.md)); and the provisioning log, followed by `discobox provision -f` and the console, is a second stream with the same heartbeat, and the sandbox agent's watch on a box's execs and hooks ([ADR 26-12-15-192](docs/adr/26-12-15-192-a-box-streams-its-execs-and-hooks-to-a-watcher.md)) a third. The pool proxy also reads recorded model response streams with it. |
| [`pkg/modelusage`](pkg/modelusage) | A box's model tokens as the proxy, pool agent, server and CLI share them ([ADR 26-12-01-953](docs/adr/26-12-01-953-a-model-responses-tokens-are-recorded-on-its-proxy-audit-row-and-a-boxs-totals-are-summed-from-them.md)): a usage route (hosts, paths and a provider's wire format, its host matched as a secret route's is, its path leniently: any reading an upstream might take as the route's path counts, case and trailing `/` ignored, as does a path read more than one way or too long to read, so a box cannot hide its tokens behind one) and the formats the proxy reads, token counts and their sums per model, the server's kept usage of a box, and a subscription plan's windows. Shared because the harness declares the routes, the pool hands them to the proxy, the proxy counts on them, and the server and CLI read the counts back; one type each keeps the four from drifting. |
| [`pkg/sourcecache`](pkg/sourcecache) | Names the pool cache a sandbox's Git source is delivered into — its remote normalized, else its client's directory, else one of its own — and how the control plane addresses that cache on a pool: the routes, the pin suffix, and the headers ([ADR 26-10-10-545](docs/adr/26-10-10-545-git-reaches-a-pool-only-from-a-client-and-is-cached-there-per-remote.md) §§2–3); and the refs a delivery puts a source's submodules under, which the CLI writes and the sandbox agent reads ([ADR 26-12-01-215](docs/adr/26-12-01-215-a-local-sources-checked-out-submodules-are-delivered-with-it-and-the-rest-are-named.md) §2). Shared so the server, the pool agent, the sandbox agent and the CLI cannot drift on it. |
| [`internal/privatefs`](internal/privatefs) | Makes a file or directory this user's alone, and checks that one is: nothing on Unix, where the mode already says it, and an explicit owner-only ACL on Windows, where a mode sets nothing. The CLI's private keys and state files go through it, and each writer's test asserts privacy through the same check on every platform. The server writes no key file: its keys are sealed in its database. |
| [`internal/filelock`](internal/filelock) | Advisory exclusive file locks for resources that tolerate one process at a time: a server's data directory, a development loop's checkout, a local server's launch. A holder records who it is, so a caller that loses the race can name it. |
| [`proxy`](proxy) | The pool-scoped HTTP/HTTPS and SOCKS proxy: certificates, traffic policy, TLS and SSH termination, response caching, and audit. Run by the pool agent and sandbox agent. Its [`egress`](proxy/egress) package is the egress policy's vocabulary — validation, the merge of a sandbox's levels, matching, and the coverage check — and the control plane imports it too, since what a person writes, what the control plane merges and bounds, and what the proxy enforces must read an entry one way ([ADR 26-10-01-032](docs/adr/26-10-01-032-a-sandboxs-egress-is-denied-when-any-of-its-levels-says-so.md)). Its [`gateway`](proxy/gateway) package is a project's gateways the same way — validation, normalization, and the match and rewrite — imported by the control plane, which validates what a person writes, and the pool agent, which records it, so a route is read one way where it is written and where it is applied ([ADR 26-10-16-470](docs/adr/26-10-16-470-a-project-may-route-a-providers-api-through-a-gateway.md)). Both sit under `proxy` because what they decide is the proxy's policy. See [`proxy/DESIGN.md`](proxy/DESIGN.md). |
| [`pkg/callbudget`](pkg/callbudget) | How long the control plane will wait for a pool agent's answer, carried to the agent in a request header so the agent stops waiting at the same point even where the server's going away never reaches it ([ADR 26-12-05-248](docs/adr/26-12-05-248-updates-and-power-calls-to-a-pool-agent-are-bounded-as-teardowns-are.md) §3). Shared because the server sends it and the pool agent's routes apply it, and both must spell the header and its unit the same way. |
| [`pkg/auditid`](pkg/auditid) | How an audit record's ID is written on an API. Three of the four trails of [ADR 0130](docs/adr/0130-an-audit-record-is-read-where-it-was-written-and-names-its-attestor.md) number their records with an `x/id` value; the pool proxy's numbers them by audit-database row, because that order is the write order a follower reads along, so its IDs are written `http_<row>`, `socks_<row>` and `dns_<row>` above the database. In the root module, and deliberately dependency-free, because the proxy that owns the row, the pool agent and server that relay it, and the CLI that prints and parses it all have to spell it the same way, and the CLI cannot import the proxy to learn it. |
| [`pkg/execcaller`](pkg/execcaller) | Who caused an operation on an exec ([ADR 26-12-21-903](docs/adr/26-12-21-903-an-exec-records-its-caller-from-a-claim-the-server-signs.md)): the claim the server signs into a sandbox agent's token, the caller an exec and its events record, and `Caller.Matches`, which decides what a listing's caller filter selects. Shared because the server signs it, the sandbox agent records it and filters by it, and the CLI prints it. |
| [`pkg/gitbackend`](pkg/gitbackend) | Git's smart HTTP protocol over `git http-backend` as a CGI: the `<slug>.git/...` route grammar, telling a push from a fetch, and running the backend in an environment built from nothing. Shared because two processes serve repositories this way and must not drift on it — the sandbox agent its own worktree, the pool agent each source's origin, a namespace of its Git cache ([ADR 0126](docs/adr/0126-a-sandbox-does-not-share-a-host-or-a-filesystem-with-its-pool.md) §4). |
| [`pkg/runcca`](pkg/runcca) | The runc wrapper that injects the sandbox's MITM CA into every container a nested Docker daemon creates. |
| [`pkg/provisionspec`](pkg/provisionspec) | The `provision.yaml` contract ([ADR 26-10-16-423](docs/adr/26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md) §§3–6): a bundle tree's `features/<name>/` layout, the typed steps a feature declares, how it is adopted and what runs in the background, and what makes them valid; and `/run/discobox/provision.json`, where a box says how far its features got, and how far a running step has (its `progress`, and the line a step's script reports it on). Bundle authors write the first; the sandbox agent's runner (`sandbox-agent/provision`) applies it and writes the second, which the box's runtime integrations and the agent's status report read. |
| [`pkg/harnesscred`](pkg/harnesscred) | A harness's credential documents. It holds the bundle's declaration of its credential files and their settings (`Declaration`), validates their literal settings and exact `{"$secret": NAME}` references, and resolves and installs the documents in a box. See [`pkg/harnesscred/DESIGN.md`](pkg/harnesscred/DESIGN.md). |
| [`pkg/sandboxconfig`](pkg/sandboxconfig) | The sandbox's effective runtime config (`/etc/discobox/sandbox.json`) assembled from attribute-owned layers, the revisioned runtime-config document a pool delivers to a running sandbox (ADR 0126 §3), the contract by which a sandbox asks its pool for its raw secrets' values (ADR 26-10-27-840), and a repository's `.discobox/settings.json` (ADR 26-10-16-423 §11). See [`pkg/sandboxconfig/DESIGN.md`](pkg/sandboxconfig/DESIGN.md). |
| [`pkg/sandboxuser`](pkg/sandboxuser) | The identity a sandbox process runs as and the precedence between the layers that describe it. See [`pkg/sandboxuser/DESIGN.md`](pkg/sandboxuser/DESIGN.md). |
| [`pkg/sandboxshell`](pkg/sandboxshell) | The exec env variable through which a client names its person's preferred shell (ADR 0138), shared by the CLI that sets it and the sandbox agent that honors it. |
| [`pkg/sandboxservices`](pkg/sandboxservices) | Names of the services Discobox itself declares inside a sandbox, shared by the sandbox agent that reports them and the CLI that recognizes them. |
| [`pkg/sandboxmeta`](pkg/sandboxmeta) | A sandbox's meta — its name, description and tags: the file inside the sandbox that holds them (`~/.discobox/meta.json`, their system of record), the rules each must satisfy, how a change applies, the tag selector grammar listings filter by, and the rule that names a sandbox on screen — its set name, else its primary terminal's window title (`Name`, which a sandbox event carries, [ADR 26-12-01-572](docs/adr/26-12-01-572-an-event-names-a-box-as-its-listing-does.md)), with its OSC 7501 msg beside it and never in it (`Activity`; `Title` joins the two for a window title, [ADR 26-11-19-075](docs/adr/26-11-19-075-a-boxs-name-never-holds-what-its-program-is-doing.md)) — and the rule that a box tagged `needs-input` or `blocked` whose agent has ended its turn is blocked with that tag as its kind (`AgentStatus`, [ADR 26-12-04-064](docs/adr/26-12-04-064-a-box-tagged-as-waiting-whose-agent-is-idle-reports-its-agent-as-blocked.md)), which the sandbox agent applies and the console's stream repeats. Shared because the sandbox agent reads and writes the file, the server validates what it caches and filters on, and the CLI parses selectors ([ADR 0136](docs/adr/0136-a-sandboxs-meta-lives-in-the-sandbox-and-the-server-caches-it.md)). |
| [`pkg/declared`](pkg/declared) | The file shapes of a declaration directory — a `.yaml` that is only metadata, or a script with front matter — and the id, name, duplicate and script problems every declaration shares. Read by `services`, `tools` and `monitors` (ADR 0125 §1, ADR 26-10-31-073 §2). |
| [`pkg/tools`](pkg/tools) | What a declared tool means: where it runs (the discobox, or this machine handed the discobox as `ssh`/`git` placeholders and the CLI, server and project to reach it again), which of the builtin, image, source and user layers may declare what, and how the layers merge. Shared because the sandbox agent lists the image's and source's declarations and the CLI merges them with its own and the user's ([ADR 0125](docs/adr/0125-tools-are-declared-in-files-the-way-services-are.md)). |
| [`pkg/platform`](pkg/platform) | What a sandbox runs on: an OS and an architecture, spelled `os/arch` the way a server manifest spells one; the image kind a pool runs — OCI images, or VM images for one driver (ADR 26-10-09-106 §4); and the placement rule — a sandbox lands only on a pool of its own platform (ADR 0145 §1). A harness names neither: both are its pool's (ADR 26-11-01-122). Shared because the control plane that records and places by them and the pool agent that declares what its pool hosts and runs must spell and compare it the same way. |
| [`pkg/poolhealth`](pkg/poolhealth) | The typed health conditions a pool's agent reports of its own host, one per check (`disk`, `host`, `gitCache`), each with its own status and message ([ADR 26-11-26-003](docs/adr/26-11-26-003-a-pool-whose-disk-is-nearly-full-takes-no-new-sandboxes-and-says-why.md)); an `impaired` one is reported and holds nothing ([ADR 26-12-10-928](docs/adr/26-12-10-928-a-git-cache-that-cannot-pack-recovers-its-stale-lock-and-reports-the-pool-impaired.md)). The agent derives its schedulable flag from them; the server reads them only as signals, to repair a failed host and to tell a refused create why. Shared because the agent that reports them and the server and CLI that read them must spell them alike. |
| [`pkg/sandboxpath`](pkg/sandboxpath) | How a path inside a sandbox is spelled and judged, by that sandbox's platform rather than the host's: absolute, clean, join, the working root, and whether the platform has declared volumes at all — only Linux does ([ADR 0145](docs/adr/0145-a-sandbox-declares-its-platform-and-a-non-linux-one-is-a-vm-template.md) §6). Shared because the CLI that places sources, the pool agent that writes the manifest, and the sandbox agent that seeds the working root and wires volumes each run on a host of their own and must judge one path the same way. |
| [`pkg/layout`](pkg/layout) | Where Discobox stores state, scoped so no two pools share a writable path. Every path resolves against a `Root` the pool's shape picks: the container's view (`ContainerRoot`) for a pool whose agent runs in a container, or the user's per-OS data directory for one whose agent runs on the host ([ADR 0144](docs/adr/0144-a-pool-of-host-vm-sandboxes-runs-its-agent-on-the-host.md) §1). It also keeps the modes of the trees a pool's state hangs from, which a pool machine's agent sets at every start (`PreparePoolTrees`). |
| [`pkg/controlplane`](pkg/controlplane) | Shared control-plane endpoint defaults. |
| [`pkg/pprofserve`](pkg/pprofserve) | One process's Go pprof listener, by one set of rules: opt-in, a loopback address checked as written and as bound, its own `http.Server` and mux, a fresh token on every start in a 0600 file required as the basic-auth password, no write timeout, and a bind failure failing the start. Shared because the server and a pool's agent, proxy and BuildKit mediator each serve one ([ADR 26-11-24-418](docs/adr/26-11-24-418-a-pool-serves-pprof-on-its-loopback-and-an-admin-fetches-it-through-its-agent.md) §1). |
| [`pkg/telemetry`](pkg/telemetry) | How a discobox process exports its own OpenTelemetry traces and metrics over OTLP/HTTP: the server's setup from its `OTEL_*` settings, and `Pool`, whose exporter and sampling ratio change while the process runs. It also has the settings a pool's agent and proxy read from the server, and the list of span and metric attributes that may leave a pool. Shared because the server, the pool agent and the pool proxy each export ([ADR 26-12-30-975](docs/adr/26-12-30-975-a-pools-agent-and-proxy-ask-the-server-for-their-telemetry-settings-and-swap-only-their-exporters.md)). `telemetrytest` is a collector and an outbound proxy for tests. |
| [`pkg/health`](pkg/health) | Wire contract for the server's readiness endpoint, which the CLI polls after launching a server. |
| [`pkg/version`](pkg/version) | The release a binary was cut from, for `discobox --version` and the server's `/healthz`, and the shape of a main build's version (`v<next patch>-main.<count>.g<sha7>`, ADR 26-11-16-249 §5): `MainBuildVersion` makes one, `MainBuild` recognises one. |
| [`pkg/randomname`](pkg/randomname) | The handle a new box gets when none is given: a first and last name. |

Submodule package docs belong in their owning module trees and are intentionally
not listed here.

## Build, Check, and Release

The required Linux `ci:ux-smoke` job boots an isolated Docker stack and drives
the terminal, harness reset, and adoption flows through real boxes. Its
fixtures, bounds, ownership and failure evidence are described in
[`test/ux-smoke/README.md`](test/ux-smoke/README.md). The `E2E CLI` workflow
(`ci:e2e:cli`) boots the same stack and runs the real CLI against it.
[`test/e2e/README.md`](test/e2e/README.md) lists the commands it covers. Every
test runs nightly, by hand, and on a push to main that changes the CLI, the
server, the pool or sandbox agent, `api`, `pkg`, those tests, the smoke's
`run.py`, or the `shell` harness. A pull request runs only the tests of the
commands whose test files it adds or changes, which `scripts/e2e-changes.sh`
chooses. The `E2E upgrade` workflow (`ci:e2e:upgrade`) upgrades one published
release to another with the install script and `discobox ls`, as a person does,
and checks that its Docker pools and boxes survive. It
runs after each release, nightly against the newest main build, by hand, and on
pull requests that change the test. Portable `ci:test` stays
independent of Docker. The Linux `test-race` job runs the same suite under the
race detector (`test:race`), apart from `ci:test` because `-race` multiplies
its time and needs cgo, which the Windows job does not promise. The Linux
`test-postgres` job runs the server's tests that need a real PostgreSQL
(`test:postgres`, which starts a pinned one in Docker unless
`DISCOBOX_TEST_POSTGRES_DSN` names one): among them the move of a SQLite
database into PostgreSQL, which fails when a schema change adds a table or
column the move cannot carry
([ADR 26-12-09-704](docs/adr/26-12-09-704-a-sqlite-server-moves-to-postgresql-by-a-one-time-offline-copy-in-one-transaction.md) §7).

Three layers, and the top one holds no logic (ADR 0066):

```mermaid
flowchart TD
    workflows[".github/workflows/<br/>when, on which runner, how artifacts move"]
    action[".github/actions/task<br/>checkout done, install Nix on Linux<br/>(setup-go on macOS and Windows),<br/>run one target, once more<br/>on a dropped module download;<br/>Go's and golangci-lint's caches are Depot Cache"]
    taskfile["Taskfile.yml<br/>every step of check, test, build, release"]
    flake["flake.nix<br/>system tools and environment"]

    workflows --> action --> taskfile --> flake
```

- `flake.nix` owns the toolchain. `nix develop` (or direnv via `.envrc`) is the
  entry point; its `shellHook` exports the `DISCOBOX_*` environment and
  regenerates CLI completions. `GOTOOLCHAIN=auto` means Nix supplies a bootstrap
  Go and `go.mod` names the one that compiles. `devShells.libkrun` adds the two
  things a machine running libkrun pools needs installed — libkrun and passt —
  and stays out of the default shell because that libkrun build is not in
  cache.nixos.org; `nix build .#libkrun-runtime` is the same closure for a
  machine that is not in a dev shell.
- `Taskfile.yml` owns every step. `go tool task --list` is the index; `task`,
  `golangci-lint`, and `ogen` are `go tool` dependencies pinned by `go.mod`, not
  by Nix.
- `.github/workflows/` decides only *when* a target runs and on which runner.
  Every job body is one Taskfile target, run by the `.github/actions/task`
  composite action as `nix develop -c go tool task <target>` on Linux, or as
  plain `go tool task <target>` on macOS and Windows (ADR 26-11-02-173). Two
  jobs are exceptions, because each needs only git to decide what the rest of
  its workflow runs. The `choose` job of `E2E CLI` runs
  `scripts/e2e-changes.sh`. CI's first job, `changes`, runs
  `scripts/ci-changes.sh` on eligible pull request events. Every
  other CI job waits on `changes`. A docs-only pull request runs `docs` (`ci:docs`, the
  checks that read `docs/`) after `changes`. Other eligible runs, including
  main pushes, merge groups, and runs where `changes` fails, run the code checks.
  The Darwin jobs also require the `macos` label on pull requests. Adding any other
  label skips every job and uses a per-run concurrency group to protect
  active and pending CI. Eligible pull request runs share a group keyed by
  PR number. Main pushes and merge groups use their own refs. A newer
  run cancels the older one in its group. Job conditions report skipped checks to GitHub.
  Go's build and test cache is Depot Cache, which Depot's runners set as
  `GOCACHEPROG` for runs of the repository's own branches: a branch push and a
  same-repository pull request read and write it per object. A pull request
  from a fork (every worker's) gets none and builds cold on purpose: Depot
  withholds it from fork runs, and handing it one would take
  `pull_request_target`, running fork code with write access to the cache
  branch pushes and same-repository pull requests read. The task action logs
  which case a run is, and warns only when a run that should have the cache
  lacks it. Any run but a pull request or a branch push turns Depot Cache off
  (a tag's release, a dispatched one), since a pull request can write what it
  would read.
  The `rex` job (`ci:rex`) and the `E2E CLI` and `E2E upgrade` workflows run on
  a GitHub-hosted runner, which has no Depot Cache. Root on a Depot runner can
  write the cache other jobs trust, and all three run unpinned installers as root:
  `rex` runs rex's own, and the features of a real box run several.
  golangci-lint's analysis cache is Depot Cache too, through the
  `GOLANGCI_LINT_CACHEPROG` Depot's Linux runner sets. Nothing else is cached:
  modules come from the module proxy each run, on demand as the target loads
  packages, which measured no slower than restoring an `actions/cache` tarball
  of them. Go does not retry a download the proxy drops, so the task action
  retries a target once when the log shows a transport error on a Go module
  fetch, or the proxy answering one with a 502, 503 or 504. Any other status,
  a 404 or 410 above all, is a version that is really missing and fails.
- **Live provider runs** (ADR 26-12-08-246): `live-providers.yml` runs
  `ci:live-run:build` then `ci:live-run:run` once a day, and by hand, for
  each remote driver known to work: boxd and archil. The second runs
  `scripts/live-run.sh` against the commit's own server, with the provider
  key and the harness's Anthropic key from the `live-providers` environment,
  which only `main` can use; the keys are in that step's environment (and,
  the driver's alone, the sweep's), never the build's. A driver with no
  key, or one the server does not link, is skipped: its job stays green and
  its summary says so. The build has no key to ask, so it runs for a driver
  with none too, and fails that job if it fails. Each driver's
  report is its job's summary. Artifacts are public, so the job uploads the
  report and the run's records, named one by one: no log or terminal capture.
  A `FAIL` or `CHECK` row fails the job. A `GAP` row does not. `GAP` means
  the probe saw a fault of the provider's own that an open issue tracks, and
  the row links the issue. Today only `archil-edge-strips-port-token` can
  report one, when Archil's edge forwards the port token to the guest (#1527).
  It never runs on a pull request.

Release binaries are built on the platform they target — darwin has to be, since
`vz` is cgo against Virtualization.framework and its entitlement is applied by
`codesign` at build time (see
[`server/providers/vz/DESIGN.md`](server/providers/vz/DESIGN.md)); it needs
nothing of Nix but Go, so the macOS job sets up plain Go with
`actions/setup-go`, as Windows does. Windows has no cgo, so its binary is
cross-compiled from the Linux job. In a release, that job, `binaries-linux`,
also signs every Windows executable the release ships (the CLI, the server,
and the WSL clipboard helper) with Azure Trusted Signing through jsign, after
its link and before any digest of it is taken. Only `release.yml`'s
`binaries-linux` runs in the `windows-signing` environment and mints an OIDC
token for that identity, and the environment allows only `v*` tags, so the
identity is reached only by someone pushing a release tag. `release:verify`
checks each signature with osslsigncode against the committed code-signing
root. A release with no `AZURE_*` signing configuration ships those files
unsigned with a warning
([ADR 26-11-24-185](docs/adr/26-11-24-185-every-published-windows-executable-is-authenticode-signed-with-azure-trusted-signing-as-it-is-built.md)).
The signer's subject is checked only once `AZURE_SIGNING_SUBJECT` names it;
until then each signed file's CN is printed in a warning
([ADR 26-12-10-417](docs/adr/26-12-10-417-the-expected-windows-signer-subject-is-optional-and-warns-until-it-is-set.md)).
Who publishes a release is its configuration, not the source, so nobody
else's build carries our name: the Windows executables' CompanyName and
LegalCopyright, and winget's Publisher, come from the `RELEASE_PUBLISHER` and
`RELEASE_COPYRIGHT` repository variables, which a release and a main build
both pass to their Windows build. A build without them names nobody,
and its winget manifest says "Discobox authors". `release:verify` checks the
executables carry exactly what was set.
A main build starts itself whenever CI goes green on `main`, so it never
signs: its job has no environment and no `id-token`, the Taskfile skips
signing for a main version whatever the configuration, and `release:verify`
fails a main build whose Windows executables carry a signature
([ADR 26-12-09-275](docs/adr/26-12-09-275-only-a-release-tag-signs-windows-executables-and-main-builds-are-unsigned-on-purpose.md)).
The macOS job lints only the packages darwin
builds from other files than Linux (`scripts/lint-darwin.sh`) and type-checks
the rest; the Linux job already lints everything. Agent images are built once
for both architectures by `depot build`, falling back to emulated `docker
buildx`.

A release passes through three states, and only the first is decided by the tag
(ADR 0105). Pushing a tag publishes a GitHub **prerelease** and nothing more:
whether a build turned out to be good is not knowable at push time, so nothing
at push time claims it.

```mermaid
flowchart LR
    tag["push vX.Y.Z<br/>release.yml"] --> pre["GitHub prerelease"]
    pre --> beta["beta channel<br/>ghcr :latest<br/>brew discobox-beta"]
    pre -.->|"a human unticks<br/>“Set as a pre-release”"| stable
    stable["stable channel<br/>brew discobox<br/>winget<br/>discobox.ai installer"]
    rc["push vX.Y.Z-rc1"] --> only["that tag, and the<br/>installer's edge channel"]
    green["CI green on main<br/>main-build.yml"] --> mainb["discobox-ai/discobox-main<br/>release, marked latest there"]
    mainb --> mainc["main channel<br/>main.discobox.ai installer"]
```

- **`DOT_RELEASE`** — exactly `vMAJOR.MINOR.PATCH` — is the *beta* channel's
  rule, and the only thing the tag itself decides. A dot release moves ghcr's
  `:latest` (`dockerworker.DefaultSandboxBaseImage`, what a pool boots when nothing
  named a version) and the `discobox-beta` formula the moment it is cut. An
  explicit prerelease tag (`-alpha`, `-beta`, `-rc`) moves neither, deliberately:
  it is the lowest confidence level — a real release build, signed and pushed,
  that reaches no brew channel at all and is had by pinning the version or by
  asking the installer for its `edge` channel.
- **Stable** is a human clearing the prerelease box on a GitHub release, which
  runs `promote.yml`. That is the only thing that moves `brew install discobox`
  (winget is submitted by hand; see below), and `release:require-dot` refuses to
  promote anything that is not a dot release. It triggers on `released`,
  `edited`, and `published` and gates
  on `release.prerelease == false`, because which activity type a checkbox-only
  edit emits is not something GitHub documents plainly. There is no un-promote —
  both stable channels are recomputed from the newest blessed release, so
  backing one out means blessing a different one.
- **Main builds** (ADR 26-11-16-249) are releases of green main commits.
  `main-build.yml` runs after CI succeeds on a push to `main`, in one
  concurrency group that is never cancelled in progress, so builds coalesce:
  one runs, the newest waits, and older waiting ones are dropped. It runs the
  release targets with `RELEASE_TAG` set by `release:main-version`,
  `v<next patch>-main.<first-parent count>.g<sha7>`, a semver prerelease that
  sorts between the dot releases around it. `MAIN_BUILD` follows from that tag:
  `PUBLISH_REPO` becomes `discobox-ai/discobox-main`, a repository holding only
  main builds, each a full release marked latest there, so nothing that resolves
  the tagged channels (the installer's one page of releases, the mirror's
  aliases, GitHub's badge) ever sees one. Their server manifests name GitHub
  alone, since the mirror has no namespace for that repository. Images are
  pushed under the main tag and never move `:latest`; a stale VM pin is
  recorded in the notes rather than refused. A build is published only when it
  is newer than that repository's latest (a re-run of an old CI run is not), as
  a draft until its assets are up. `release:prune-main` deletes builds published
  more than fourteen days ago (by `published_at`: a release's `created_at` is
  its tag commit's date, discobox-main's one placeholder commit for every
  build), always keeping the newest: releases and tags with
  `MAIN_RELEASE_TOKEN` (contents on that repository alone), then ghcr versions
  whose every tag is a deleted build's with this repository's `GITHUB_TOKEN`.
  That token cannot list the organization's packages, so the images are
  addressed by name: those the build's `release.json` pins at its version,
  and `discobox-server`, which it does not pin
  (`internal/cmd/discobox-main-build`'s `unpinnedImages`). An
  image a later build no longer pushes keeps its main-build tags until deleted
  by hand.
  Untagged versions stay: the reproducible agent, pool and harness bundles
  share manifests across builds and releases. The platform bundle shares only
  its unchanged layers, since its in-box CLI layer carries each build's
  version and so moves its manifests. A main CLI whose build is gone says so
  when it stages its server or images, and how to install the newest: `brew
  upgrade discobox-main` when it runs as `discobox-main`, the install script
  otherwise. After publishing, the build tells the tap (below) and prunes;
  each runs whether or not the other failed.

The two package channels are fed in opposite directions, and the difference is
ownership.

The Homebrew tap is ours, so it **pulls**: `discobox-ai/homebrew-tap` generates
its formulae from public releases with `scripts/brew-formula.sh` — `discobox`
from the newest blessed release, the beta formula from the newest dot release —
needing no credential of ours to read them and its own `GITHUB_TOKEN` to commit.
They are separate formulae because Homebrew will not link two that install the
same file, and holding them side by side is the point; each but `discobox`
installs its command under the formula's name, and the CLI reads which one it is
off `argv[0]`. The beta formula was `discobox-dev`: `--beta` writes
`discobox-beta`, which also links a `discobox-dev` command that prints that it
is now `discobox-beta`, and `--dev` still writes the old formula until the tap's
own workflow renames it. The generator also writes `discobox-edge` (`--edge`)
and `discobox-main` (`--main`, from `discobox-ai/discobox-main`) (ADR
26-11-18-919 §1); the tap serves them once its workflow asks for them, and
resolves each channel by the installer's rules (§2) — edge being the newer by
version core of the newest blessed release and the newest prerelease, blessed
winning a tie, not the first release in the list. `brew:refresh` is one
dispatch that has the tap recompute every formula it serves, and is the only
thing that starts the tap: `release.yml` sends it for every tag,
`main-build.yml` for every main build it publishes, and `promote.yml` for every
blessing.
The tap deliberately has no cron: a backstop that covers for a broken release
step is a backstop that stops anyone noticing the step is broken. So a release
or main build that cannot reach the tap fails rather than quietly leaving `brew
install` a version behind. `brew:publish -- [--beta | --edge | --main] TAG`
remains the by-hand override for a tag the tap's own rule will not take.

winget cannot be inverted, because `microsoft/winget-pkgs` is not ours and
nothing there can pull from us. So `winget:publish` **pushes**: it opens a pull
request from a fork, which is not something `GITHUB_TOKEN` can do, and ends
there — a validation pipeline and a moderator decide the rest. It runs by hand
only: `promote.yml` has no `winget` job while the first submission waits on a
CLA signature and a moderator, because resubmitting per release re-queues the
package rather than queueing the versions. Both cross-repo steps therefore hold
a token, and both are scoped to the least each needs: the tap's may only start
a workflow already defined there, and winget's may only write public
repositories as the submitting account.

Release assets are also mirrored at `assets.discobox.ai`, a Cloudflare Worker
caching them in R2 on first request — a short, CORS-enabled, range-capable URL
for programmatic downloads. The Worker is generic
(`discobox-ai/release-asset-mirror`); the deployment, its scheduled smoke
tests, and the secrets it needs belong to `discobox-ai/infra`. It fills from
published releases and is never something a release pushes to, so it cannot
break one.

The server manifest names it first and the release URL last: staging tries each
against the single digest the manifest carries and stops at the first whose
bytes match, so the mirror takes the heaviest download we serve without a
shipped binary coming to depend on it (ADR 0106). Both formulae and the winget
manifest resolve `github.com` directly, because neither format has a fallback to
express and a winget manifest, once merged, is permanent and not ours to amend.

The mirror's aliases read the same prerelease bit the channels above do, which makes
`/{namespace}/latest/` the newest blessed release and `/{namespace}/prerelease/`
the newest unblessed one. `prerelease` is not the beta channel, which follows
the newest dot release whether or not it has been blessed, and it drifts back to an
old alpha once every newer release is blessed — so the one consumer of the
aliases, the installer's site below, never takes `prerelease` alone.

Every release also uploads `install.sh` and `install.ps1`, stamped by
`release:installers` with the tag and the SHA-256 and size of each CLI binary
beside them (ADR 0110; see [`pkg/installer/DESIGN.md`](pkg/installer/DESIGN.md)). A stamped
installer installs its own release. Asked for a version, or for a channel —
`stable`, `beta`, `edge` (the newest release of any shape), or `main` — it hands
over to that release's own installer, so a release is always installed by the
code it shipped. The `discobox-ai/site` Worker serves them: `discobox.ai` gives
curl, wget, and PowerShell the stable release's installer, read through the
mirror's `latest` alias with GitHub behind it, `edge.discobox.ai` gives
the newer of the two aliases' releases, and `main.discobox.ai` the newest main
build's. The channels' names are ADR 26-11-16-249's: `latest` is no channel's
name, only GitHub's and the mirror's alias for the newest blessed release and
ghcr's tag for the newest dot release.

Every file a release or main build uploads also carries a GitHub
build-provenance attestation, made in the `publish` job between `release:stage`
(the manifest and stamped installers) and `release:publish` (the upload), so no
asset is ever up unattested (ADR 26-11-23-787). Only that job can attest; no
job that builds a binary holds a signing identity. The attestations live with `discobox-ai/discobox` for both channels, and
the signing workflow (`release.yml` or `main-build.yml`) and the ref it ran
from (the release's tag, or `main`) tell them apart. They
are an independent check a person runs by hand with `gh attestation verify`, on
top of the stamped digests; nothing in the installers or the CLI verifies them.

Windows is the one platform whose asset is an archive rather than a bare binary.
winget resolves a portable package's command from the file name whenever it
cannot create a symlink, so `release:windows-zip` repackages the same binary as
`discobox.exe` and uploads it alongside the rest.

The control plane ships as a container image too, `discobox-server`
([`server/DESIGN.md` "Server container"](server/DESIGN.md#server-container)):
`release:images` pushes it with every release and main build, and main builds
prune it, but it is never in the `release.json` manifest a server stages for
its sandboxes, because no box runs it.

A box runs one container image, the Docker driver's sandbox base image, and
everything else is a bundle, `FROM scratch`, applied to a box
([ADR 26-10-24-953](docs/adr/26-10-24-953-every-box-is-provisioned-from-an-ordered-list-of-bundles-and-a-pool-is-a-box.md)
§2). Every sandbox container and every Docker pool's runs the base, and an
archil machine boots an earlier release's of it by digest
([`server/providers`](server/providers/DESIGN.md#sandbox-base-image)); whoever
makes the box places the agent bundle in it, and the agent applies the box's
ordered list of bundles: the platform's and a harness's for a sandbox
([`harness/DESIGN.md`](harness/DESIGN.md), ADR 26-10-16-423 §§2, 7), the pool
bundle alone for a pool:

```mermaid
flowchart TD
    base["server/providers/dockerworker/sandbox-image/<br/>discobox-sandbox-base<br/>Ubuntu resolute, Docker, systemd unit mask"]
    agent["sandbox-agent/<br/>discobox-agent<br/>bundle, FROM scratch"]
    platform["sandbox-agent/<br/>discobox-platform<br/>bundle, FROM scratch"]
    bundle["harness/&lt;type&gt;/<br/>discobox-harness-*<br/>bundle, FROM scratch"]
    poolbundle["pool-agent/<br/>discobox-pool-agent-bundle<br/>bundle, FROM scratch"]
    box["sandbox container"]
    poolbox["pool container"]

    base -->|runs| box
    base -->|runs| poolbox
    agent -.->|placed by its maker| box
    agent -.->|placed by its maker| poolbox
    platform -.->|applied by the agent| box
    bundle -.->|applied by the agent| box
    poolbundle -.->|applied by the agent| poolbox
```

`discobox-sandbox-base` is the box a Docker sandbox or pool is before its
bundles are applied (see
[providers](server/providers/DESIGN.md#sandbox-base-image)), so a pool host
pulls one image. After any partial rebuild, the
watcher derives both the complete development manifest and every image and
bundle setting in `.env` from one inspection of the full local set; the two
publications must never name different base images or bundles. Failed
build or publication work stays pending and retries without requiring another
file change, including the initial build. Docker probes and tag operations have a
30-second deadline; a build, builder setup, or build cache prune is stopped
once it has written no output for 30 minutes, so a slow build that is still
progressing finishes. A single
background presence inspection runs at a time, so a stalled daemon cannot
stop file-change intake; a failed inspection is logged and retried on the next
presence tick. Both deadlines are watcher flags. Build-mode references hash
rendered build arguments alongside watched inputs, so a metadata-rendering
change also invalidates saved layouts. The inputs themselves are discovered
again every few seconds, not only at startup, so a file added to a package an
image builds is watched without restarting the loop.

In local-build mode the watcher keeps at most 50 GB of build cache on the
Docker daemon's own builder, which builds the base image, and the same on the
builder that exports the bundles when that is a different one. The pool's own
BuildKit has the same maximum. After every build pass, a failed one included,
the watcher runs `docker buildx prune`, which evicts the least recently used
records above the limit. The prune names those builders and touches no other.
Inside a discobox, the box's `docker` command sends the base image build to the
pool's shared builder ([ADR
0044](docs/adr/0044-builds-run-on-a-pool-shared-buildkit.md)), which bounds its
own cache. BuildKit doesn't record which project made a cache record, so a
prune of the daemon's own builder can evict another project's cache. It removes
no image, container, or volume. A failed prune is logged and doesn't fail the
build pass. The prune starts after the pass publishes its images. The watcher
picks up no file change until the prune ends, as with a build.

Dockerfile verification reuses the Taskfile build recipes with test-only tags,
so checking a Dockerfile cannot move the watcher-owned `:local` tags underneath
a running development server.

Every local buildx build takes its builder from `buildx:local-builder`: the
watcher's OCI bundle exports in local-build mode (the Linux default),
`test:darwin-bundles`, `vm:build`/`vm:build-kernel`, the UX smoke run, and
the end-to-end CLI run. It
picks the host daemon's own builder when the daemon keeps images in
containerd's store, which is what lets that builder export a layout and build
for several platforms; only on the classic store does it pick the
docker-container builder it is given (`BUILDX_BUILDER`), which its caller then
prepares: `buildx:builder` for the Taskfile's builds and the watcher, a
run-scoped one of its own for each of the two test runs. Choosing only reads Docker's state, so the watcher
bounds it as a probe; preparing is builder setup. The host's own is preferred
because it runs each step through the daemon's runtime, which in a discobox
carries the proxy and its CA into the step (ADR 0020); a docker-container
builder runs steps with its own and has no way out of the box. Only the
release's emulated fallbacks, for a machine without depot, build on the
docker-container builder directly. The two images retain the host Docker
builder and their local parent image. macOS and Windows default to describing
builds for the pool and do not initialize or require host Docker; there the
server builds the images on a pool's daemon, and the bundles too, saving each
bundle as the layout it serves pools from (`server/internal/devbundles`).
`DISCOBOX_DEV_DOCKER_IMAGE_BUILD` overrides the platform's mode.

The pool VM guest — the kernel, initrd, and root filesystem a VM-backed pool
boots — is built from [`vm-image/`](vm-image/DESIGN.md) and released on its own
`vm/v*` line with its own workflow (ADR 0062 §3); the server pins its digest. It
is one image for every VM backend: `vz` boots its `linux/arm64` variant and
`libkrun` the `linux/amd64` one (ADR 0101). The libkrunfw-patched kernel libkrun
needs is the one artifact it cannot take from there, so it has a third line of
its own, `vm-kernel/v*`.

### Ubuntu

Every Linux stage this repository builds is Ubuntu 26.04 LTS, **resolute**:
the sandbox base image, the pool VM guest and the kernel it boots on vz, the
libkrun kernel's build stage, the Go builders (ADR 26-11-16-365), and the
server image's runtime stage, which installs nothing with apt. One
release, so one version of everything to maintain. Moving to the next LTS is a
change of its own, made after that release's first point release.

- **One pin.** Each Dockerfile carries the same three build arguments:
  `UBUNTU_IMAGE`, a dated `ubuntu:resolute-YYYYMMDD[.N]` by digest, and
  `UBUNTU_MIRROR_AMD64` / `UBUNTU_MIRROR_ARM64`, the mirror apt reads first.
  Every stage built on it runs the one apt setup, `scripts/ubuntu-apt/setup`,
  from a bind mount of the repository-root context (every image on the pin
  builds from that context) before its first apt step, passing it the two
  mirrors. It writes the mirror list (`/etc/apt/mirrors/ubuntu.list`, read
  through apt's `mirror+file:` method) for its architecture, covering `resolute`,
  `resolute-updates` and `resolute-security`, components `main` and
  `universe`. Every entry is plain http, since the image has no CA
  certificates until apt installs them; apt verifies every index against
  Ubuntu's archive key, whichever host served it. Ubuntu's Release files carry
  no `Valid-Until`, so a signature alone would accept any older index; the
  moving pockets (`-updates`, `-security`) are their own source with
  `Valid-Until-Max` (a week), so apt refuses one dated before that and a host
  cannot replay an old, validly signed index of them. The release pocket is
  frozen at its release date and carries no fixes, so it stays out of that.
  A Dockerfile cannot import another, so the pins are written into each one
  and `scripts/ubuntu-pin.sh` keeps them one: `go tool task check:ubuntu`
  (in `ci:check`) fails on two values, a stage built on any other base, an
  apt-get before the stage runs the setup, the list, Ubuntu's sources or
  `apt-get-retry` written outside it, another release named in a build, a
  snapshot, an expired or unsigned index allowed, an apt pin or a PPA, a
  source other than the list and the three third-party repositories
  (Docker's, GitHub CLI's, and NodeSource's, which the layer that writes it
  also removes), a setup that drops `Valid-Until-Max` or names an https
  mirror, or an `apt-get update` or `install` that does not go through
  `apt-get-retry`.
- **No snapshot.** A rebuild installs the newest packages in the release's
  pockets, so a security fix, the guest kernel's included, reaches the next
  build without a bump, and a scheduled build proves what a release would
  ship. Rebuilds are therefore not byte-for-byte reproducible: the guest
  artifact carries the package list it was built from (`packages.txt`), every
  shipped artifact is pinned by digest where it is consumed, and the build log
  shows the mirror each package came from. A bad update is held back where
  the package is installed, by naming the version that works
  (`pkg=<version>`) from whichever pocket still carries it (the release
  pocket keeps the LTS's original), with a comment naming the bug, and taken
  out once a fix lands; `check:ubuntu` refuses apt preferences so that a hold
  is never anywhere else.
- **Mirror order.** On amd64, apt tries kernel.org, OSU OSL, then Azure.
  On arm64, it tries MIT, Azure ports, then Ubuntu ports
  ([ADR 26-11-19-735](docs/adr/26-11-19-735-ubuntu-apt-tries-ordered-mirrors-for-each-architecture.md)).
  apt falls back per file. HTTP requests have a five-second inactivity
  timeout, and apt can retry a failed fetch up to five times. Build steps log
  the configured mirrors before updating indexes.
- **apt steps retry** (#1753). The setup also installs
  `/usr/local/sbin/apt-get-retry` (`scripts/ubuntu-apt/apt-get-retry`), and
  every stage's apt step past it runs `apt-get-retry update` and
  `apt-get-retry install`, never a bare `apt-get`.
  Per-file fallback misses two failures: a mirror that is down costs every
  file its timeouts and retries before apt moves on, and a mirror mid-sync
  serves an index that does not match the `InRelease` another host served.
  So each attempt reads only the mirrors that serve the release's `InRelease`
  within five seconds (all of them, should none), and puts last the mirrors
  an earlier attempt failed on, the longest ago first, so a retry reads
  `InRelease` and its indexes from another host. That record outlives one
  `apt-get-retry` call: it is kept in `/dev/shm`, which BuildKit gives each
  `RUN` its own of, so the install after an update in the same `RUN` starts
  on the mirror the update's indexes came from. The record ends with the
  `RUN` and never reaches the image, so each later `RUN` probes again from
  the list's own order, and a mirror that passes the probe and then stalls
  can cost each later update one more bounded attempt. A record on the
  image's file system would sit in its layers, and a cached layer would hand
  a later build a week-old verdict on a mirror; one in a BuildKit cache mount
  would need every apt `RUN` of every image on the pin to mount it, and
  `check:ubuntu` taught to require it. Without it, an install went back
  to a mirror that had stalled its update for 150 seconds and passed the
  five-second probe, and fetched its packages there at 20 seconds each
  (#2635). Each `apt-get` an attempt runs is bounded at 150 seconds (and
  killed 10 seconds after), up to three attempts, 10 then 20 seconds apart.
  An update runs with `--error-on=any`, since a plain one exits 0 having
  fetched no index at all. An install retries only its `--download-only`
  half, keeping what an earlier attempt fetched, then installs once from the
  cache against the list as written, so a timeout never interrupts dpkg.
  An install resolves against the last update's indexes, so an attempt that
  follows a failure other than its download timing out first runs its own
  update, from that attempt's mirrors: a mirror hours behind the one an
  earlier step installed from serves indexes that cannot resolve (#2269:
  dbus 4.1 installed from one mirror, then a stale mirror's dbus-x11 needing
  dbus 4, which apt does not downgrade to), and retrying the download alone
  repeats that failure. A download that timed out keeps its indexes: the
  sandbox base's largest download, 170 MB, has taken 85 s from a healthy
  mirror, and a slower mirror that hits the bound loses nothing, since the
  next attempt keeps what it fetched and the indexes it resolved against,
  and starts on another mirror. An update call whose attempts all fail gives
  up within 3 × (15 s of probes + 160 s) + 30 s, about nine and a quarter
  minutes; an install call, whose later attempts can each run two bounded
  `apt-get`s, within 175 s + 2 × 335 s + 30 s, about fourteen and a half;
  every attempt's mirror order and status is in the log. A step makes both
  calls, so it can take about 24 minutes before it fails.
- **Bumping the image** is `go tool task ubuntu:bump` (`TAG=` names one;
  by default the newest dated resolute image). It moves only what apt would
  otherwise upgrade on top of. Then rebuild and verify what it moves: the
  guest (`vm:build` / `vm:verify` on both architectures), the sandbox base,
  the server image (`test:server-container`), and the libkrun kernel, whose
  `vm-image/kernel/Dockerfile` the bump rewrites too.
- **Boxes keep the same sources.** The sandbox base and the guest are built
  with the mirror list and keep it, so a box's own `apt`, and every feature
  provisioned onto it, use the same ordered mirrors. They carry
  `apt-get-retry` too, but nothing in a box calls it: provisioning runs
  `apt-get` itself.
  A box on another provider's image keeps that image's sources.
- **Docker** is Docker CE from Docker's resolute suite, not Ubuntu's
  `docker.io`, in the sandbox base and in the pool VM guest, so a pool's
  daemon is the one its sandboxes run; Debian's build of Docker 28.5.2
  refused archive copies Docker's own builds accept (#1164). It has a pin of
  its own: `DOCKER_CE_VERSION` and `CONTAINERD_IO_VERSION` name the upstream
  versions, `DOCKER_APT_KEY_FINGERPRINT` the key the build holds Docker's to,
  and `check:ubuntu` fails unless every copy agrees. It moves on its own
  clock, with `go tool task docker:bump` (`VERSION=`/`CONTAINERD=`, or the
  newest Docker publishes for both architectures), so a bad Docker release
  can be held back; a move of it is a guest release.
- **Go** is upstream's release, not Ubuntu's (older than `go.mod` asks for)
  and not a `golang` image (Debian): `GO_VERSION`, `GO_SHA256_AMD64` and
  `GO_SHA256_ARM64`, one pin wherever Go is installed (the Go builders and the
  sandbox base), moved by `go tool task go:bump`. The builds, and the sandbox
  agent's `go` feature, download Go from `proxy.golang.org` as the
  `golang.org/toolchain` module zip, the source `GOTOOLCHAIN` uses, rather
  than from `go.dev/dl`, which redirects to `dl.google.com` (that host
  answered 404 to every Go tarball in December 2026). The checksums are of the
  zips. The zip names every `go.mod` under `src/` `_go.mod`, so each install
  renames them back, as `cmd/go` does. It has no `api/`, `doc/`, `misc/`, or
  `test/` directory. The builders run with
  `GOTOOLCHAIN=local`, so a `go.mod` asking for a newer Go than the pin fails
  the build rather than fetching a toolchain.
- **libkrun** boots libkrunfw's patched kernel, never Ubuntu's; only its build
  toolchain follows the pin.

## Local server discovery

`endpoint.DefaultEndpoint` is the local server's address on both ends: the
server binds it and the CLI dials it. `DISCOBOX_SERVER_ADDRESS` names it
outright; otherwise it is `XDG_RUNTIME_DIR/discobox/server.sock`, else
`$TMPDIR/discobox-<uid>/discobox/server.sock` (on macOS, launchd's private
per-user directory). Windows uses its named pipe. An environment that rewrites
`TMPDIR` pins the address instead: the repository flake's `shellHook` sets it to
what a plain shell resolves (ADR 26-11-06-567). The CLI forwards it to a server
it autolaunches. See the [server singleton design](server/DESIGN.md#single-server-per-data-directory)
for lock-holder discovery and startup handoffs (ADR 26-11-04-074).

Pool outbound routing and additional trust share the domain contract in
[`pkg/pooloutbound`](pkg/pooloutbound/DESIGN.md). The server selects one complete
configuration per pool; provider boot and provisioning deliver its resolved
value before network bootstrap (ADR 26-11-05-814).

The agent layer also places Docker and containerd's required configuration
prerequisite before boot. Its configuration entry point shares the sandbox
provisioner's selected inputs, step records and lock; it never waits on feature
completion or starts a daemon. See [sandbox provisioning](sandbox-agent/provision/DESIGN.md#daemon-configuration).

## Development executable publication

The server and CLI watchnbuild loops share `scripts/dev-build.sh`. Each pass
builds into a fresh directory under `build/`, signs the server there on macOS,
and renames completed executables into their live paths on the same filesystem.
A failed build or signature leaves the previous executables available; retries
use fresh outputs so a damaged live file's build ID cannot suppress rebuilding.
The CLI, the server and the server loop's run step (`discobox-dev-server`,
which keeps the server's output in its log) are published individually, not
as an atomic set. POSIX
publication is one rename. Windows retains a running executable at a unique
sibling backup path before installing its replacement; this leaves a brief gap
at the live path. Installation failure restores the backup. Backups that remain
locked are removed by a later build after their processes exit.
