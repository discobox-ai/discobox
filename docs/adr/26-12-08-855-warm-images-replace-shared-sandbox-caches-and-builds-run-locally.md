# 26-12-08-855 — Warm images replace shared sandbox caches and builds run locally

- **Status**: Proposed
- **Date**: 2026-12-08

## Context

Docker pools bind the pool's cache directory at `/.discobox/cache` in
[`sandboxruntime/runtime.go`](../../pool-agent/sandboxruntime/runtime.go).
Declared cache paths use that root, including the shared Nix store and the
per-UID caches defined by ADRs
[0075](0075-the-nix-store-is-a-pool-shared-cache-seeded-on-first-use.md) and
[0094](0094-the-pool-cache-is-partitioned-by-the-sandbox-users-uid.md).
[`snapshotdocker.go`](../../pool-agent/sandboxruntime/snapshotdocker.go)
already commits a provisioned container without the sandbox's volume
mounts. Its snapshot is keyed by provisioning plan. It has no
repository-specific dependencies.

Both Docker and machine pools prepare a shared BuildKit builder in
[`pool-agent/agent.go`](../../pool-agent/agent.go).
[`sandbox-agent/dockercache`](../../sandbox-agent/dockercache/dockercache.go)
rewrites eligible Docker builds to target that builder, then brings the
result back through the pool registry. When the builder configuration is
absent, the shim passes the command through to local Docker. The shared
builder saves repeat work even for repositories with no warm script, and
its registry bridges the gap between the remote builder and the sandbox's
local image store. Work to retire both is tracked in #2177.

## Decision

### Docker pools use the repository warm-image contract

Extend the contract in
[26-11-23-564](26-11-23-564-a-machine-pool-warms-its-repositorys-default-branch-into-an-image-its-boxes-start-from.md)
to Docker pools. Keep the same
repository opt-in, authorized default-branch source, plan and account
matching, isolated preparation without workload credentials, refresh,
reclaim, and cold fallback. Use the Docker runtime's provisioned snapshot
as the parent, run preparation in an isolated container without sandbox
volume binds, and publish a committed Docker image only after preparation
and sealing succeed. The published record names the immutable image ID.
A create can keep using a valid published image during refresh. A missing,
failed, ineligible or opted-out warm image falls back to a provisioning
snapshot or the base without waiting for a warm build. A bad warm image
falls back independently of its parent.

Warm preparation can retain dependency caches and preloaded Docker
images that every eligible consumer of the image is authorized to use.
Publication excludes the checkout, source credentials and per-box identity.
An opt-in script and its output are trusted within the same source
authorization boundary as the machine warm image. No warm job receives
live registry credentials or seeds a shared cache from a running sandbox.

### Declared cache paths have private backing in Docker sandboxes

Keep the cache declaration contract. Back declared Docker cache paths
with per-sandbox storage that survives stop, start and container
replacement for the same sandbox, and is disposable on cache clear or
sandbox deletion. A fresh cache path takes its seed from the selected
image before wiring can hide that content. An existing path retains its
contents across restart and reapply. An interrupted seed must be
retryable, with completion published only after the seed is complete.
Apply the bundle data-directory audit in #2176 to both warm and cold
images, including nested declarations such as Nix profiles and GC roots.
Durable data and source mounts keep their existing ownership and
lifecycle.

The cold path uses the provisioned tools and seed material and builds or
fetches missing dependencies on demand. This covers missing scripts,
opt-out, no source, unsupported warm configurations and warm failures.
Cold sandboxes can reuse their own cache across builds. Automatic reuse
of one sandbox's newly written cache by a different cold sandbox ends
with the shared bind. For authorized warm creates, repeat work is
avoided by seeding each box from the published image. Before the Docker
bind goes away, representative workloads must show that warmed paths
are usable and avoid the expected downloads or rebuilds, and that the
cold and opt-out paths can provision and build with their supported
credentials. Include Nix initialization and cache clearing in that
evidence.

### Each sandbox builds with its own Docker daemon

Docker and machine sandboxes use the local Docker builder and image
store by default. The builder uses the sandbox's registry credentials
and egress path. A normal single-platform build produces a locally
usable image, including its requested tags, so a subsequent run or
build using that image as a base can resolve it locally. Explicit
builder, load, push and export choices retain their native behavior.
A repeated build reuses the sandbox's own BuildKit cache. Warmed boxes
can reuse supported seeds, including preloaded base images. Any solver
cache included in a warm image must be captured and restored in a
supported format for the local builder. Preloading an image alone
does not establish a solver cache hit. Workloads that need cache reuse
across independently created cold boxes can explicitly configure an
authorized BuildKit cache importer and exporter.

After the compatibility window below, retire the pool builder,
mediator, private build registry, and the configuration and lifecycle
wiring dedicated to them. This replaces the shared-build routing of
[0044](0044-builds-run-on-a-pool-shared-buildkit.md), the local-base
handoff of [0047](0047-local-base-images-resolve-through-a-per-sandbox-registry-namespace.md),
and their builder-specific storage and routing in
[0050](0050-pool-build-state-is-not-sandbox-visible.md) and
[26-10-29-160](26-10-29-160-a-sandbox-reaches-its-pools-build-registry-at-a-host-its-pool-proxy-answers.md).
Pool Git and asset caches are independent of sandbox cache mounts and
build output transport.

### Removal depends on compatibility evidence

The pool chooses the cache and builder mode from the sandbox's recorded
runtime contract and effective agent and bundle pins. An existing or
pinned sandbox that still needs the legacy mount or builder continues
to get it. New sandboxes use the new mode only when all required
components support it. A pool upgrade alone cannot switch a live box,
discard its mounted contents or leave an old shim pointing at a missing
service. Any conversion of an existing box must happen at a supported
lifecycle boundary and preserve its durable state. Rollback is supported
while legacy dependents remain.

Remove the Docker shared cache bind after Docker warm and cold coverage
is demonstrated. Retire the shared builder services only after local
builds work on both pool types and the supported upgrade and rollback
matrix no longer allows a box to depend on those services. Include a
running and a stopped box, a fresh create with older supported pins,
and an in-place pool upgrade. Build evidence covers cold and warm
builds, a repeat cache hit, authenticated pull and push with the
workload's own credentials, local image loading and reuse as a base,
and explicit outputs. Exercise old remote builds throughout the
compatibility window. Reclaim legacy cache and registry data only when
it is unreferenced and outside the supported rollback window.

## Alternatives considered

- **Retain writable pool caches for cold and opted-out repositories.**
  This preserves automatic sharing but keeps two cache lifecycles and
  lets writes by one sandbox affect another. Private backing and
  authorized image seeds make reuse independent of concurrent writes
  by other boxes.
- **Use provisioning snapshots alone.** They reuse bundle provisioning
  but cannot prepare the dependencies of a particular repository and
  account. Keeping them as the cold fallback preserves their broader
  reuse.
- **Keep the shared builder as the default or replace it with a new
  implicit cache service.** This retains automatic solver reuse across
  cold boxes, but still needs a pool-wide service with its own access
  controls, state and upgrade lifecycle. Local builds use the same
  image store as subsequent Docker commands and support explicit cache
  exchange where a workload needs it.

## Consequences

Warm builds and private caches consume pool storage. Cold boxes can
download or build more than they did with a populated shared cache.
Warm coverage and cold cost must be measured on Docker before deleting
its shared mount, and local builder behavior must be proven before
deleting the shared services on either pool type.

The pin boundary, exact cache seed format, and workload performance
acceptance thresholds remain open until the implementation measures
the existing paths and demonstrates the replacement. If a supported
workload still needs a shared service, removal remains deferred until
its replacement meets the compatibility gate.
