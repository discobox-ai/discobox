# Sandbox Config Design

`sandboxconfig` assembles a sandbox's effective runtime configuration from
three attribute-owned layers, per
`docs/adr/0012-sandbox-config-is-three-attribute-owned-layers.md`. It is a
hand-written root-module library, not OpenAPI-generated: `sandbox.json` is an
internal contract between pool-agent and sandbox-agent, not a REST schema.

## Layers

Pool-agent assembles the `Document` (`buildSandboxDocument` in
`pool-agent/sandboxruntime`) from the pool create request, which carries the
control plane's resolved harness config.

- `RuntimeLayer`: control-plane/pool-agent-owned identity (`SandboxID`,
  `Provider` — which also carries the public keys the sandbox trusts and, as
  `Pool`, where its pool serves it), sandbox-agent daemon settings
  (`AgentRuntime`), sources (the primary one's `WorkingDirectory`, below),
  model/prompt/user/git, the create-time `Skills` (content, installed by the
  sandbox on its first launch; `Skills.Validate` is the one rule the server,
  the CLI and the sandbox all hold — a name is one directory, a file stays in
  its skill, every name and path writable on every sandbox platform, at most
  `MaxSkillsBytes` of content and paths in `MaxSkillFiles` files, each
  `SKILL.md` counted; ADR
  26-10-09-395; `_provenance` leaves them out, so the bootstrap carries them
  once), the create-time `SkillsSources` (each a skills source's checkout and a
  directory in it, in the order a later one wins in; `ValidateSkillsDirectory`
  is the rule the CLI, the server, the pool and the sandbox hold; ADR
  26-10-14-294; a skills source's target may be home-relative,
  `~/.discobox/skill-sources/<name>`, which `ValidateSourceDirectory` allows
  on a skills source alone and the sandbox agent expands once, as it reads the
  bootstrap or a runtime-config document, with `ExpandHome` against its
  user's home; `sandboxpath.HomeRelative` is the form, ADR 26-11-01-692;
  `ValidateSkillsRepository` is what a project's skills source
  may name, held by the server on add and by every client before Git runs on
  one, ADR 26-10-14-894), the create-time `Features` (the repository's
  features as its client read them from `.discobox/settings.json`, which the
  box's provisioning turns off, or on, by name; ADR 26-10-16-423 §4), the
  create-time
  `Description`, `Tags` and `MetaName` (only a seed for the
  sandbox's meta file, ADR 0136, ADR 26-11-16-207), and per-sandbox env/files. `Env`
  includes pool-agent's proxy-trust env, and `ProxyEnvs` names those keys for
  sandbox-agent's runc wrapper. `Files` is the harness config's saved-file
  overlay. Each `Source` carries its ownership (`UID`/`GID`, absent when the
  pool cannot know them), the `BaseCommit`/`UpstreamRef` the agent's diff stat
  measures from, `AwaitsDelivery` (see Readiness), and how the sandbox agent
  checks it out when it clones it (ADR 0126 §4): `RefName`/`RefType`,
  `UpstreamURL` and its `DefaultBranch` (what the remote's HEAD names, for
  `origin/HEAD`), `PoolRemote`, and a dirty `Workspace` snapshot. `PoolRemote`
  names the remote the checkout reaches its pool under, for a source delivered
  into the pool's cache
  ([ADR 26-10-10-545](../../docs/adr/26-10-10-545-git-reaches-a-pool-only-from-a-client-and-is-cached-there-per-remote.md) §6):
  `discobox`, with `origin` the source's own remote, `UpstreamURL`. Absent is
  a source delivered before that, whose `origin` is the pool and whose
  `UpstreamURL` is a remote named `upstream`. `UpstreamRef` is the pool's copy
  of the source's branch either way — `refs/remotes/discobox/<branch>` or
  `refs/remotes/origin/<branch>` — which a client's push moves. `RemoteURLSource`
  marks a source named by its remote URL rather than delivered from a client's
  directory, whose submodules no client delivered: the agent reports each as
  `remote_source` instead of looking for it in the cache (absent from an older
  pool, which reads as a local source). `SourceMaterializedMarker`
  is the file inside a checkout's `.git` that says it has been materialized
  once; the sandbox agent, which materializes every source, reads it first and
  writes it last (a pool wrote an empty one, before the sandbox cloned its own). `Git` is authorship,
  never run identity — a separate field precisely because `User` is shared with
  `exec create`, where a committer has no meaning
  ([ADR 0042](../../docs/adr/0042-git-authorship-identity-is-a-first-class-sandbox-property.md));
  `GitIdentity.Configured` is the one "was any given" test.
  `User` (an alias of `sandboxuser.User`) records the
  request verbatim — every field optional, names unresolved, a wholly empty
  `User` meaning the image's own account (which sandbox create never records
  on Linux: it records its default account there, ADR 26-11-19-859) — because only the sandbox can resolve
  it ([ADR 0025](../../docs/adr/0025-the-sandbox-user-is-one-contract-resolved-inside-the-sandbox.md)). Its `Image` is the
  resolved image identity the pool host launched, not the mutable reference it
  was asked for; `Effective` drops it, so it survives only in `_provenance` as
  the record of what a sandbox actually ran (ADR 0016).
- `ImageLayer`: the harness contract (ID, name, description, run/relaunch/config
  commands) and defaults (files, volumes, env, additional groups, secret
  declarations) snapshotted from the registered image's OCI manifest labels —
  its own `harness.ImageLabel` merged over every layer it inherited from the
  images it was built `FROM` (ADR 0086 §2). The control plane snapshots it at
  harness registration and re-snapshots it when a re-inspection finds the
  digest moved — on every server start for built-in harnesses, on an explicit
  refresh for registered ones — because a stable tag is rebuilt in place, so
  registration is not a one-time read (ADR 0016).
- `ProjectLayer`: the resolved source repository's contribution (the
  project-layer keys of the primary source's [settings](#repository-settings)),
  read by pool-agent at the commit it clones. Optional — nil when the project supplies nothing. A source
  the client delivers by push is empty at that moment, so pool-agent reads it
  again when the push lands and rebuilds the container if it differs from the
  project layer recorded in `_provenance`
  ([ADR 0055](../../docs/adr/0055-a-delivered-source-settles-before-its-sandbox-runs.md)).

Each layer type lists only the attributes that layer may set. Where two
layers legitimately contribute to the same named attribute (e.g.
`RunCommand`, image-owned but project-overridable), both layers declare that
field independently — there is no shared domain object embedded in more than
one layer.

## Repository settings

A repository's settings are one file, `.discobox/settings.json` (`Settings`,
[ADR 26-10-16-423](../../docs/adr/26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md)
§11): `sources`, `features`, and the `ProjectLayer` fields, embedded. Each
reader takes only its own keys — the client `sources` and `features` before
the box exists, the pool the project layer out of the materialized clone,
through the sandbox agent, which answers it the project layer alone — so one
fetch of a remote primary source reads all of it, and a key one reader owns
never changes what another decides. `features` rides the create request into
the runtime layer and `sandbox.json` (`Config.Features`), single-writer, where
the box's provisioning turns each one off, or on for one that is off until
asked for.

- `ReadSettings` is the one place the file is found, for every reader: it
  takes a read function (the client's disk, a commit on a remote, an
  `os.Root` in the sandbox) and the legacy file that reader's keys used to
  live in.
- **Legacy.** `sources.json` and `project.json` live in users' repositories
  and cannot be migrated: without `settings.json` each reader reads its old
  file, and `LegacyWarning` names every old file there. A repository holding
  `settings.json` beside either is refused (`ErrSettingsConflict`), never
  merged.
- `RepositorySettings.Settings` is the one decode, for every reader. A key
  `Settings` does not define is read past, never refused — every client and
  agent version a repository's people run reads the same file, and a key a
  newer one added must not stop an older one — and the client warns about it
  (`UnknownKeys`), so a misspelling is seen. The schema stays closed, for the
  editor. Refusing a `sources.json` moved into place without its `sources`
  wrapper is the client's, which reads sources — see
  [`cli/internal/sandboxcreate`](../../cli/internal/sandboxcreate/DESIGN.md).
- `Feature` is `true`, `false` or an object (`enabled`, absent meaning on), so
  a feature's settings can be added without a schema change.
- `settings.schema.json` at the repository root is generated from `Settings`
  by `configfile` (`gensettingsschema`) and named by its raw GitHub URL
  (`SettingsSchemaID`), as `server.yaml`'s and `client.yaml`'s are.

## Static and dynamic

`sandbox.json` is the sandbox's **static** half, its bootstrap: placed before
the agent exists and never rewritten, it holds identity, public keys to trust
(`ControlPlanePublicKeyName`, `PoolPublicKeyName`), where the pool is
(`PoolEndpoints`: its private name, and `Address`, discobox's own answer for
that name where the sandbox's runtime gives it none), whether the agent serves
its API over TLS (`AgentRuntime.TLS`, as the private name `AgentServerName`),
and the create-time config — and no private key, secret or idle timeout. Everything that can change while the sandbox exists is its
**dynamic** half, the `RuntimeConfig` below. Where the sandbox listens for its
pool (`SandboxEgressListenAddress` and its siblings) is neither: it is the
sandbox's own, a constant here so the pool can make the two settings that must
agree with it — the proxy env and the DNS server a runtime hands the sandbox.
See [ADR 26-10-08-127](../../docs/adr/26-10-08-127-a-sandboxs-bootstrap-is-static-and-the-intake-carries-the-rest.md).

## `Effective`

`Effective(Document) (Config, Provenance)` is the one merge function, and
pool-agent is its only runtime caller: it runs whenever pool-agent writes a
sandbox's container — at creation, on a spec change such as an image upgrade,
and on the rebuild a delivered source's project layer forces. Merge rules by
field category:

- **Single-writer**: copy straight from the one layer whose type has the
  field. The image's harness fields land in the nested `Config.Harness`.
- **Override-grant** (`RunCommand`, `RelaunchCommand`): image's value,
  replaced wholesale by the project's if non-empty.
- **Overlay-by-key** (`Files`): image and runtime entries merge by `path`
  (later entry wins); `ProjectLayer.FilesAdd` appends new paths only, never
  overriding an existing one.
- **Additive-default** (`Env`): image fills only the keys runtime did not
  set.

`Config` is the flat shape sandbox-agent decodes from `sandbox.json` in the
read-only config volume at `SandboxConfigDir` (`/etc/discobox`) — no further
merging happens at boot. sandbox-agent reads
`apiVersion` `discobox.ai/sandbox/v1` (`APIVersion`) and
`discobox.dev/sandbox/v1` (`LegacyAPIVersion`), the namespace it was first
written in (`ReadAPIVersions`). The writer is the pool, not `Effective`: a
sandbox keeps its pinned agent until it is upgraded (ADR 0114), so a pool
agent writes for agents older than itself. The agent bundle declares what its
agent reads in the `AgentReadsLabel` image label; `AgentReads` reads it (no
label: `LegacyAPIVersion` alone) and `WriteAPIVersion` picks the newest of
`ReadAPIVersions` it lists, refusing an agent that lists none, and the pool
passes that to `Effective` ([ADR
26-11-24-519](../../docs/adr/26-11-24-519-an-agent-bundle-declares-the-sandbox-json-versions-it-reads-and-the-pool-writes-one-it-reads.md)).
Both values stay read until a `v2`, whose arrival the same label announces.
`Provenance` carries the raw per-layer inputs for the diagnostic `_provenance`
sibling key; no runtime component in the sandbox decodes it (pool-agent reads
back its project layer to detect a change) and its shape may change freely.

`Config.SandboxGroups` is the one answer for the sandbox user's supplementary
groups: a request `User.AdditionalGroups` replaces the image's
`AdditionalGroups` entirely, and naming none inherits them (ADR 0025 §2). Boot
and the exec defaults both read it.

`Config.WorkingRoot` is the one answer for the directory a sandbox works in:
the manifest's, or its platform's default (`sandboxpath.Paths.WorkingRoot`:
`/workspace` on Linux and macOS, `C:\workspace` on Windows) when it names none.
Pool-agent writes the field and places sources under the same default; boot
creates that directory and gives it to the sandbox user; sandbox-agent starts
execs there when the sandbox has no primary source; the CLI derives the source
destinations it asks for from it.

An exec that names no directory starts at the primary source's
`WorkingDirectory`, else its `Target`, else the working root (ADR
26-10-15-664 §3). `WorkingDirectory` is the directory the create named inside
the source, `run DIR/SUB` or `run SOURCE//PATH`. Only the primary source has
one, and absent means `Target`. Pool-agent writes it only when the request's
`destination.workingDirectory` is a clean absolute path strictly inside
`Target` (`sourceStartDirectory`), and sandbox-agent takes it as written, as it
takes `Target`, since both come from its pool. What it changes is where execs
start, not what the repository declares. Services, tools and
`.discobox/skills` are read from `Target` (`execs.Manager.SourceRoot`). A start
directory the checkout does not hold falls back to `Target`. Two of them
disagreeing means a sandbox working in a directory boot never chowned, or beside
a checkout it cannot see — and the CLI is the one server-side defaults cannot
correct, since the destination it names is explicit in the create request.

## Local subnets token

`LocalSubnetsToken` (`%LOCAL_SUBNETS%`) is an opaque placeholder pool-agent
writes into env values that must name the sandbox's own networks — in practice
`NO_PROXY`/`no_proxy`. Pool-agent decides *where* local subnets belong;
sandbox-agent decides *what* they are and substitutes them with
`ResolveLocalSubnetsToken` wherever that env is consumed (execs, `proxyenv`,
the `runcca` runc wrapper).

## Readiness

`Source.AwaitsDelivery` marks a source whose content is not in place when the
container is created — one a client delivers, which may not have landed yet.
The file `SourcesReadyFileName` (`ready`, seen in the sandbox as
`SourcesReadyPath`, `/etc/discobox/ready`) is the signal that every source is
materialized *and* the bootstrap beside it is final; the sandbox agent writes
it when an applied runtime-config document grants readiness (`SourcesDelivered`).
The sandbox holds its first harness launch and the start of repository-declared
services on it, so nothing runs against an empty workspace, a configuration
about to be replaced, or before its secrets and proxy credential have arrived.

The signal is deliberately not the per-source materialized marker the sandbox
could read for itself: that marker is written when a checkout completes, which
is before pool-agent has re-read the project layer and decided whether the
container must be rebuilt to honor it. Only pool-agent can say the sandbox has
settled. A sandbox a pool delivers to (`Provider.AwaitsRuntimeConfig`, a pool
key named) waits for its first document whatever its sources are; one with no
pool key and no source awaiting delivery (`Config.AwaitsSourceDelivery` false)
waits on nothing.
See [ADR 0055](../../docs/adr/0055-a-delivered-source-settles-before-its-sandbox-runs.md).

## Secrets

Secret values (resolved sentinels) are excluded from `Document` entirely —
see `docs/adr/0012-sandbox-config-is-three-attribute-owned-layers.md` §3.
They travel in the runtime-config document's `SecretEnv` (sentinels only), which
the sandbox agent writes to `/run/discobox/secrets/secrets.json`. Beside it,
`SecretMetadata` says per variable what its credential was recorded to be
(scopes and plan, never the credential; ADR 26-12-03-730), written to
`SecretMetadataFile` before `secrets.json`. The pool sends it only to a sandbox
whose status advertised `secretMetadata`. An entry's `SignIn` names the
sign-in a variable holds, with its provider, type, claims and the variables
it displaces (ADR 26-12-15-359 §3). The pool sends it only to a sandbox whose
status or health advertised `signIns`, or whose recorded document already
carried a sign-in; a health probe that got no answer leaves what the status
said. `DisplacedVariables` is what the box keeps out of a
process's environment: only what a sign-in displaces, since a CLI such as
Copilot reads the sign-in from its own variable. `Withheld` says whether the
box keeps a variable's entries out of an installed credential document and
out of what the box's restore loop repairs. The box withholds a sign-in's
variable, a variable the sign-in displaces, and a numbered form of either.
`harnesscred.NumberedAccount` decides what counts as a numbered form, and the
server's `HarnessConfig.SignInCovers` uses the same function. Only the
harness's secret declarations ride the image layer (`ImageLayer.Secrets`), and
the sandbox reads them for `Delivery` alone: a file-delivered secret must not
also be exported as an env var.

A raw binding's value ([ADR 26-10-27-840](../../docs/adr/26-10-27-840-a-binding-may-hand-over-the-raw-value-held-in-memory-and-watched-for-at-the-proxy.md))
is in neither: it rides no document. `rawsecrets.go` is its contract between
pool and sandbox. The sandbox agent reads `RawSecretsRoute` from its pool's
credentials endpoint over its own mTLS link, and keeps each value at
`RawSecretPath` under `RawSecretsDir` on its own `/run`.
`RawDeliveryEnv`/`RawDeliveryFile` say whether the variable holds the value
or that path.

`RuntimeEnvVar` names the variables no credential is delivered in, because
the discobox's own processes run on them (#1545): `PATH`, `HOME`, `SHELL`,
`USER`, `LANG` and the like, `LD_*` and `DYLD_*`, every proxy and CA-bundle
variable the pool sets, the discobox's own address, endpoints and
`DISCOBOX_USER_*`, and the Windows counterparts, in any case. The server
refuses a binding, an ask or a harness secret in one, and does not deliver one
stored before. Tests in `pool-agent/proxyagent` and `sandbox-agent/boot` hold
what the pool sets and what sudo keeps to it.

## Runtime config

`RuntimeConfig` (`runtimeconfig.go`) is the pool's whole view of a *running*
sandbox, delivered as one revisioned document to the sandbox agent's
`PUT .../runtime-config` and read back with `GET`
([ADR 0126](../../docs/adr/0126-a-sandbox-does-not-share-a-host-or-a-filesystem-with-its-pool.md)
§3). It is what replaces staging files into a sandbox's volumes after create;
`sandbox.json` and its layers above remain the create-time placement.

- **Contents.** `Agent` — the sandbox-agent settings the pool may change
  (`idleTimeout`, applied to the running agent when delivered; `tls`, the
  renewed keypair the agent serves its API over TLS with, `AgentTLS`, sent only
  to an agent its bootstrap told to serve TLS (`AgentRuntime.TLS`), its key
  delivered and never read back, and placed beside the bootstrap in
  `AgentTLSDirName` before the agent starts, ADR 26-10-29-481 §3). What is
  private is taken out by `WithoutPrivateKeys`, which the pool's record and the
  sandbox's kept and answered documents all go through. `SecretEnv` —
  env name to sentinel, never a resolved value (the Secrets rule above is
  unchanged). `Proxy` — the CAs and the sandbox's client keypair (the key is
  delivered, never read back): the credential only; and, through an edge,
  `Edge` (`RuntimeEdge`): the address the sandbox dials in place of the
  edge's name and the pool listener's credential, both renewed in a newer
  document (ADR 26-11-16-619 §§2–3). Its token, like an origin token, is kept
  with the document: it reaches the pool's listener alone and expires.
  Where the pool is comes from the bootstrap and where the sandbox listens is
  its own, so the document carries no bridge; the sandbox renders its bridge
  configs from the three. `Sources` — per source, its in-sandbox `Target`
  (required with an origin), `OriginURL`, `OriginToken` (the pool's
  `origin:fetch` sandbox token, when the origin takes one), pinned `Commit` and
  `Delivered`. The agent clones each from its origin
  ([`sandbox-agent/sourceconverge`](../../sandbox-agent/DESIGN.md)); how it is
  checked out stays in `sandbox.json`'s `Source` of the same slug.
- **Whole, not incremental** (ADR 0017): absent means the sandbox no longer has
  it. One revision names one document: newer applies, older is ignored, the same
  revision with different content is a conflict (`SameDocument`).
- **Readiness** is `SourcesDelivered`: every source `Delivered`, vacuously true
  with none. The pool sets `Delivered` only once it has settled the spec on that
  source, so it means what the readiness file always meant (ADR 0055).
- **`Validate` is the whole refusal.** Everything a delivery can be wrong about —
  revision, durations, env names, PEM CAs, a keypair that does not load, the
  namespace, a source target that is neither a clean absolute path by the sandbox's own platform's rules (`sandboxpath`, which the caller passes: the agent passes its own, ADR 0145 §6) nor home-relative (`sandboxpath.HomeRelative`, a skills source's, ADR 26-11-01-692), an
  origin with no target, a token that is not one line — is checked before
  anything is written, so a refused document changes nothing.
- **Who may deliver one.** `RuntimeConfigScope`, signed by the pool with the key
  the bootstrap names under `PoolPublicKeyName`; no wildcard grants it.
- The wire schema is `SandboxRuntimeConfig` in `api/openapi/server.yaml`; the
  sandbox agent converts the generated type to this one through JSON, and its
  round-trip test fails when the two drift. The agent's apply side is
  [`sandbox-agent/intake`](../../sandbox-agent/DESIGN.md).


## Credential document ownership

The image layer owns the harness's credential declaration,
`ImageLayer.Declaration`, which holds the bundle's `credentialFiles` and
`credentialSettings`. No other layer may set the declaration. The effective
configuration carries it in an explicit harness field, `Harness.Declaration`.
`Harness.Declaration` does not depend on the diagnostic provenance.

A document an earlier release wrote still holds that release's save-back
definition in `ImageLayer.SaveBack` and its capture baseline in
`RuntimeLayer.CaptureBaseline`. Both are carried as the raw JSON they were
written as, never read, and rendered into `Harness.SaveBack` and
`Harness.CaptureBaseline` where that release rendered them, first in their
layers. The baseline's `projectFiles` is rewritten from the project layer, as
that release did. So a stored document renders the same `sandbox.json` bytes it
rendered before the upgrade (ADR 26-12-18-506 §6). A machine pool compares that
file's digest with the one it recorded, and restarts a box whose digest moved,
onto a file its older agent would misread. `testdata` holds such a document and
the file the earlier release's own code rendered from it. This release's agent
reads its credential declaration from `Harness.SaveBack` only when the file
declares none of its own (`Harness.CredentialDeclaration`). Nothing this
release builds sets either field.

## Pool DNS ownership

`PoolEndpoints.DNSSystemResolver` is the pool's request to make its DNS stub
the system resolver. Machine pools set it for direct and edge hops; Docker
pools leave it false and supply DNS through their runtime. It requires `DNS`.
The intake carries it to the egress bridge file; the stub owns takeover and
restoration, as described in [sandbox-agent](../../sandbox-agent/DESIGN.md#machine-system-dns).

## Managed skills

Followed identifiers belong to their snapshots. Direct adds cannot use a
followed identifier, and following cannot take over an identifier used by
direct skills. Sync replaces the entries supplied by the followed identifier.

A managed skills snapshot carries a control-plane revision and complete
skill contents. It uses the create-time size and path validation. The
control plane also keeps provenance by name and source associations.
Digests include the skill text, file content, paths and executable bits,
independent of file order. Following associates an opaque publisher-chosen
source ID with the latest publication. A sync checks the revision the
publisher read before retrieving the source and replaces that source's
contribution, including removals.
