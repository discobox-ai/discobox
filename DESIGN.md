# Discobox architecture

## System Pattern

The [server](server/DESIGN.md) owns desired state. It writes an accepted
change and a dirty mark in one transaction. A [reconciler](server/internal/reconcile/DESIGN.md)
claims the resource and reads its latest state. Several writes may collapse
into a single reconciliation. Work that must survive a restart needs a
durable representation in that state.

A pool binds to a provider instance. Its host can be replaced while its
identity survives. [Providers](server/providers/DESIGN.md) implement the host
lifecycle. The [pool agent](pool-agent/DESIGN.md) runs sandbox operations and
reports observed power state. Treat free disk and memory readings as telemetry.
The pool signals when it cannot accept placements. A signal from an untrusted
sandbox may delay work only for that sandbox.

For the reasoning behind past choices, use `go tool task adr:index` to find
the relevant [decision records](docs/adr/README.md). Check their status.

## High-Level System Design

```mermaid
flowchart LR
    cli["CLI and API clients"] --> server["Server"]
    server -->|"host lifecycle"| provider["Provider"]
    server -->|"pool API via provider"| pool["Pool agent"]
    pool -->|"sandbox API"| agent["Sandbox agent"]
    agent -->|"local bridge"| proxy["Pool proxy"]
    proxy --> upstream["Upstream services"]
```

[Authentication](server/internal/auth/DESIGN.md) distinguishes the operator,
people with project roles and external workloads. An identity used to call the
server is separate from a credential granted for use inside a sandbox.
[Access](access/DESIGN.md) requests grants. The sandbox agent delivers them.
The [proxy](proxy/DESIGN.md) identifies a sandbox by its client certificate
and applies its egress policy.

## API Contracts

| Surface | Edit here | Generated transport |
| --- | --- | --- |
| Control plane | [Server spec](api/openapi/server.yaml) | [api/gen](api/gen) |
| Pool operations | [Pool spec](pool-agent/api/openapi/pool.yaml) | [pool-agent/api/gen](pool-agent/api/gen) |
| Sandbox agent | Shared operations marked `x-sandbox-agent` in the server spec and [agent-only operations](api/openapi/sandbox-agent-only.yaml) | [api/sandboxgen](api/sandboxgen) |

Run `go tool task generate` after contract changes. The [root generators](generate.go)
derive `sandbox.yaml`, including the mapping from public to in-sandbox paths.
[Server model aliases](api/model/DESIGN.md) and [pool model aliases](pool-agent/api/model/DESIGN.md)
belong to different APIs.

The sandbox agent needs its [bootstrap file](pkg/sandboxconfig/DESIGN.md)
before it can serve HTTP. The [default path](sandbox-agent/config/config.go)
is `/etc/discobox/sandbox.json`. Subsequent runtime
configuration crosses the agent API. Keep `SandboxRuntimeConfig` in the
[agent-only spec](api/openapi/sandbox-agent-only.yaml) compatible with the
hand-written [RuntimeConfig](pkg/sandboxconfig/runtimeconfig.go). Check the
[agent round-trip tests](sandbox-agent/server/runtime_config_test.go).

## Module Boundaries

[go.work](go.work) joins independently built modules. The [CLI](cli/DESIGN.md)
uses the public API and starts a separate server executable when needed.
[Termpane](termpane/DESIGN.md) supplies terminal rendering independently of
Discobox. The server owns persistence and provider interfaces. It imports
the pool agent's boot and API contracts. Neither agent needs server internals.

The root module owns the API, [harness bundles](harness/DESIGN.md), proxy,
[development tools](internal/cmd) and shared code under [pkg](pkg).
Check [discobox-ai/x](https://github.com/discobox-ai/x) for existing libraries.
Move code there once a second repository needs it. Follow the
[local package exceptions](AGENTS.md#shared-libraries) while migrating.

### Root module package map

Group changes by the contract shared between callers. Paths below are relative to `pkg/`.

| Area | Packages |
| --- | --- |
| Agent and harness delivery | `agentlayer`, [harnesscred](pkg/harnesscred/DESIGN.md), `programresume`, `programstatus`, `agentsummary` |
| Credentials and routes | `agentcreds`, [bindingplan](pkg/bindingplan/DESIGN.md), [credentialpolicy](pkg/credentialpolicy/DESIGN.md), `secretformat`, [secretroute](pkg/secretroute/DESIGN.md), `hostscope`, `hostport` |
| Pool connectivity | `wire`, [vsock](pkg/vsock/REVIEW.md), `poolauth`, `poolassets`, `poolhealth`, [pooloutbound](pkg/pooloutbound/DESIGN.md), `publicaddr`, `runcca`, `wstunnel` |
| Server discovery and calls | [endpoint](pkg/endpoint/REVIEW.md), `controlplane`, `health`, `serverroutes`, `callbudget`, `requestprogress`, `sse` |
| Exec and streaming | `execstream` and its [resume contract](pkg/execstream/resume/DESIGN.md), `execcaller`, `rexrelay`, `wskeepalive`, [wsrecord](pkg/wsrecord/DESIGN.md) |
| Sandbox definitions | [sandboxconfig](pkg/sandboxconfig/DESIGN.md), `sandboxmeta`, `sandboxpath`, `sandboxservices`, `sandboxshell`, [sandboxuser](pkg/sandboxuser/DESIGN.md), `platform`, `provisionspec`, `declared`, `tools`, `randomname` |
| Sources and trees | `gitbackend`, `gitprogress`, [sourceref](pkg/sourceref/DESIGN.md), `sourcecache`, [copyarchive](pkg/copyarchive/DESIGN.md) for merging files, `sandboxtree` for durable restore, `tarlinks`, `tarsums` |
| Persistence and operations | `fsdurable`, `layout`, `configfile`, `migratedatabase`, `teardown`, `auditid`, `modelusage`, `pprofserve` |
| Build and distribution | `genfile`, `devimage`, [imagecache](pkg/imagecache/REVIEW.md), [installer](pkg/installer/DESIGN.md), [releasemanifest](pkg/releasemanifest/DESIGN.md), `serverstage`, `version` |

## Build, Check, and Release

[Workflows](.github/workflows) select runners and transfer artifacts.
[Taskfile.yml](Taskfile.yml) owns the steps and [flake.nix](flake.nix) pins
the development toolchain. Portable tests, [UX smoke](test/ux-smoke/README.md)
and [CLI end-to-end tests](test/e2e/README.md) exercise different boundaries.
On pull requests, [test selection](scripts/e2e-changes.sh) runs only the
commands whose test files were added or changed. Other E2E CLI runs
exercise the full suite.

A [release](.github/workflows/release.yml) stages binaries and installers
before attestation. [Promotion](.github/workflows/promote.yml) distributes a
stable release. [VM guest and kernel artifacts](vm-image/DESIGN.md) have
independent release cycles. The server pins the versions it can boot.

### Ubuntu

Linux builds share one Ubuntu base digest and per-architecture mirror choices.
[ubuntu-pin.sh](scripts/ubuntu-pin.sh) checks the copies embedded in Dockerfiles
and manages the Docker and Go pins independently. The [apt setup](scripts/ubuntu-apt)
uses live signed indexes, so the base digest alone cannot reproduce package versions.

## Local server discovery

The CLI and server share [endpoint.DefaultEndpoint](pkg/endpoint/default.go).
Environments that rewrite the temporary directory pin `DISCOBOX_SERVER_ADDRESS`
so separate shells find the same server. See [endpoint review](pkg/endpoint/REVIEW.md).

## Development executable publication

[dev-build.sh](scripts/dev-build.sh) builds in a fresh directory and publishes
each completed executable separately. A running process may still use the
previous build. Keep client and server compatible across that interval.
