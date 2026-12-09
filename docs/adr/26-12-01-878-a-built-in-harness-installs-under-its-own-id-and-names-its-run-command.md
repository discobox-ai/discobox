# 26-12-01-878 — A built-in harness installs under its own id and names its run command

- **Status**: Accepted (narrows [0086](0086-a-harness-image-extends-the-base-and-its-manifest-is-override-only.md)
  §3 for built-ins: each declares a run command naming its id, and the base's
  `discobox-harness-run` dispatches on it; amends
  [0114](0114-a-sandbox-pins-its-agent-version-from-a-pool-cached-store.md) §7:
  the store reads one `agent.conf` per installed harness)
- **Date**: 2026-12-01
  Accepted by the owner, 2026-12-01, in the session delivering #1474, as its
  direction to rework that PR ("you can include the new ADR in this PR and/or
  amend the current ADR. But please refactor as such."), with the second
  amendment of
  [26-11-06-596](26-11-06-596-built-in-harnesses-have-one-declaration-and-one-vendor-adapter.md),
  in whose implementation it lands.
- **Issue**: [#745](https://github.com/discobox-ai/discobox/issues/745)
- **Relates to**: [26-10-16-423](26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md)
  (a harness is a bundle a box applies), [26-11-02-152](26-11-02-152-a-harness-is-set-up-in-the-box-it-runs-in-and-configure-is-removed.md)

## Context

Two harnesses cannot be installed in one box. Every built-in's feature lays
three things at the same path:

- its launcher at `/usr/local/bin/discobox-harness-run`, the one command the
  terminal types for every harness (ADR 0086 §3);
- `/usr/local/libexec/discobox/agent.conf`, the one agent the version store
  pins (ADR 0114 §7);
- the shared runtime at `/usr/local/libexec/discobox/harness-runtime/`, whose
  copies two bundles of different releases would overwrite in turn.

Everything else a built-in installs is already per id (`<id>-capture`,
`<id>-image.json`, `<id>-harness.json`, `<id>-adapter.mjs`) or per vendor
(hook files, policy layers). A box running a second harness beside its first
is not supported yet, but it is coming. Its bundles must not take each other's
files when it does, and the harness contract should not have to move twice.

## Decision

### 1. A built-in installs only under its own id

Every path a built-in's feature installs is the vendor's own or carries its
id, following the `<id>-` prefix its capture command already uses:

| What | Path |
| --- | --- |
| Launcher | `/usr/local/libexec/discobox/<id>-run` |
| Shared runtime, the copy this bundle was built with | `/usr/local/libexec/discobox/<id>-runtime/` |
| Version-store configuration | `/usr/local/libexec/discobox/<id>-agent.conf` |

Paths a saved configuration or a pinned bundle names do not move: the capture
command, its label copy, and every policy, hook and home path stay where they
are (ADR 26-11-06-596 §5). A box upgraded from an earlier bundle keeps that
bundle's files, as provisioning removes nothing a feature stops installing.
A retained legacy launcher can still use those files when the box’s
snapshotted run command names it.

### 2. A built-in names its run command, and the base dispatches on the id

A built-in's label declares `runCommand: ["discobox-harness-run", "<id>"]` and
`relaunchCommand: ["discobox-harness-run", "<id>", "--resume"]`. The server
snapshots them onto the harness config as it snapshots any declared override,
and the terminal types them with the prompt supplied separately by the file
contract in ADR 26-12-01-209.

The platform's core feature owns `/usr/local/bin/discobox-harness-run`. It was
a shim that ran nothing; it becomes a dispatcher. Given an id whose
`<id>-run` is installed, it execs that launcher with the rest of its words.
Given anything else, it is the old shim: it says the box installs no harness
and leaves the user at the shell. An id is a slug, so the dispatcher refuses
any other word before it names a path.

A box's platform bundle comes from the same server release as the built-in
bundles that server seeds, so a built-in never runs on a core that predates
the dispatcher. On an in-place upgrade core replaces its own no-op or
dispatcher and preserves a launcher installed by a bundle. Existing boxes
that still snapshot the unqualified run command keep using that launcher.

### 3. The version store reads every harness's agent.conf

`discobox-agent-store` pins and refreshes every agent the box declares, in
every `<id>-agent.conf` and in the `agent.conf` an earlier or third-party
bundle installed. It reads each agent once, however many files name it.
`DISCOBOX_AGENT_CONF` still names exactly one.

### 4. Standalone third-party bundles keep their launcher

A third-party bundle may keep installing its launcher at
`/usr/local/bin/discobox-harness-run` and its agent at `agent.conf`, and its
label may keep declaring no run command: the convention of ADR 0086 §3 still
holds for it. Core preserves that launcher on an in-place upgrade. Launchers that only
accept positional prompts need to adopt ADR 26-12-01-209 to receive prompts
from the updated terminal. Such a
bundle takes the dispatcher's path, so it cannot share a
box with a built-in that relies on the dispatcher. It can adopt the same shape
whenever it likes. A third-party bundle coinstalled with a built-in must
declare its own run command and use a distinct agent executable. The agent
store deduplicates by executable, so a legacy `agent.conf` cannot override
a built-in package for the same executable.

## Alternatives rejected

- **A distinct command per harness on PATH** (`discobox-harness-run-<id>`).
  It needs no dispatcher, but it gives every harness a command of its own to
  document and complete, and leaves the base's one name to mean nothing.
- **The agent running `<id>-run` directly, untyped.** The command is typed so
  that a sandbox whose launch failed still shows what it was asked to do, as
  an editable line (ADR 0027, ADR 0086 §4). That holds only for a command a
  person can read and type.
- **A directory per harness** (`/usr/local/libexec/discobox/harnesses/<id>/`).
  It is tidier, but the capture command and its label copy are named by
  saved configurations and pinned bundles, and moving them needs a migration
  this change does not otherwise need. The `<id>-` prefix is the existing
  convention.

## Deferred

A box holding two harness configs, and the terminal choosing which to launch,
is control-plane work for when that feature is built. This record only makes
the bundles ready for it.

## Consequences

- Each built-in's label gains `runCommand` and `relaunchCommand`, a change to
  the published label that its golden test holds.
- Each built-in carries its own copy of the runtime. A box with two built-ins
  of different releases runs each with the runtime it was built with.
- Core preserves pre-existing bundle launchers at the legacy path. New
  built-in launchers use distinct paths and need no drift check for core
  overwrites.
