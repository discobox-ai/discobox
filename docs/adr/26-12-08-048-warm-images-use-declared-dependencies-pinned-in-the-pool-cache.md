# 26-12-08-048 — Warm images use declared dependencies pinned in the pool cache

- **Status**: Proposed
- **Date**: 2026-12-08
- **Amends**: [26-11-23-564](26-11-23-564-a-machine-pool-warms-its-repositorys-default-branch-into-an-image-its-boxes-start-from.md) §§2, 5–9 for warm images with declared sources.
- **Relates to**: [26-10-23-948](26-10-23-948-a-pool-pulls-a-cached-source-first-and-a-client-supplies-what-the-pull-could-not.md) (source delivery and cache trust).
- **Issue**: [discobox #2175](https://github.com/discobox-ai/discobox/issues/2175)

## Context

The warm-snapshot decision merged in
[#2178](https://github.com/discobox-ai/discobox/pull/2178) skips a primary
repository that declares other sources. A warm script for such a repository
can need its sibling checkouts at the same paths as a normal box.

The normal create resolves declarations in
[cli/internal/sandboxcreate/declared.go](../../cli/internal/sandboxcreate/declared.go).
A local sibling can replace the declared URL, an explicit include takes
precedence, and the caller can opt out. A local primary's settings can come
from its working tree. Meanwhile,
[pool-agent/gitcache/gitcache.go](../../pool-agent/gitcache/gitcache.go)
distinguishes a create's delivery namespace from the shared record of
each remote. A cached object can exist without being an eligible warm input
or being covered by this create's delivery. The current
[machine snapshot builder](../../pool-agent/sandboxruntime/machinesnapshot.go)
builds plan snapshots. This decision extends the warm layer specified in
26-11-23-564.

## Decision

### Resolve the default tip's declarations against trusted cache refs

Read declarations from the exact cached primary default-branch commit used
for warming. Use the normal declaration parser and sibling layout rules,
including legacy sources file precedence and validation. Resolve only
direct declarations. Each name maps to a canonical guest target beside the
primary, with the normal sandbox path validation. Reject duplicate or
overlapping targets, including overlap with the primary. If normal create
layout rules produce a different target, the create takes the plan image.

Resolve each normalized remote and selector in its shared remote view.
An omitted selector uses the recorded default branch. A named branch or tag
uses the corresponding recorded ref, peeled to a commit. An ambiguous short
name needs an explicit branch or tag. An exact object ID must identify a
commit reachable from the trusted remote view. Missing default-branch
information, missing refs, invalid declarations and incomplete objects make
the candidate unavailable. A sandbox namespace, a local branch or the
presence of an object in the shared store cannot supply that evidence.

The pool captures the primary and all dependency inputs as one immutable
build input. Each dependency is represented by its normalized cache key,
canonical target and commit, ordered by target. Resolve each selector
against a consistent view of that remote and retain the exact objects
through staging. Separate repositories have no common ref transaction.
The captured tuple records exactly what the build saw.

### Check the effective create and its delivery before using or building an image

The client remains responsible for resolving the actual create. The pool
compares its final source plan after precedence and path resolution with
the warm candidate or published record. For a dependency warm the complete
set of effective secondary workspace sources must match the declared
dependencies one for one by cache key, canonical target and pinned clean
Git commit. A local sibling or explicit include can match when its
effective delivery is identical. A different fork, revision or placement,
dirty overlay, non-Git delivery, extra include, or omitted dependency
(including declaration opt-out) takes the plan snapshot path. Primary
checkout revision follows 26-11-23-564. The create still materializes its
own primary commit and all its own source inputs.

Only project-member creates qualify. Before selection, require delivery
authorization for the primary commit recorded on the image and for every
recorded dependency commit, in each input's own remote and delivery scope.
Before admitting a build, apply the same test to the candidate tuple.
Use the existing authorized source-delivery boundary. A matching request
field, a shared ref, ordinary member cache reachability, or a previous
create's authorization is insufficient by itself. Public and private
dependencies use the same check. The pool neither obtains remote
credentials for the build nor retains credentials lent for ordinary
delivery. If authorization or complete delivery cannot be established at
selection time, start on the plan snapshot or base. A completed eligible
delivery may still enqueue warming behind that create.

### Keep one published image per warm key

Keep the key from 26-11-23-564 §4. Store the full dependency tuple in
the done record alongside the primary commit. The primary commit and
dependency tuple identify the build's inputs, including in failure
records. An old record with no dependency tuple cannot serve a create that
requires dependencies.

Once an authorized create matches a changed candidate dependency tuple,
request a replacement without the primary-commit-only refresh delay.
The current image can still serve a create whose clean effective
dependencies match its recorded tuple exactly, provided the current
candidate can be resolved and the declaration layout still matches by
remote and target. The existing expiry and per-create authorization checks
apply. A changed dependency revision never serves a create requesting the
new revision from an image built with the old one. A changed declaration's
remote or target makes the old image ineligible. The primary-commit-only
and same-input refresh thresholds from §6 still apply. Removing the warm
script drops the image as before.

For a warm with dependencies, builds and refreshes are admitted by eligible
creates. The periodic sweep still reclaims and expires images. A ref
update alone supplies no authorization to build the new tuple. An
in-flight build keeps its captured input even when refs move, and commits
and publishes the captured tuple as one record only after success.
The next eligible create can request a replacement. The existing per-pool
and per-key bounds still apply. Retry delay applies to failure of the same
input tuple. A changed eligible tuple can be tried without that delay.

### Clone with build-only grants and seal only after cleanup

Stage a separate build-owned namespace and short-lived fetch-only grant
for each input, including the primary. Bind each grant to the specific
build identity, remote and namespace pinned at its commit. Hold the cache
against collection until its build pins exist. Pins and grants last only
for staging and cloning, within the build deadline. Grant expiry and the
pool's sweep cover interrupted builds. Build namespaces never update the
shared remote view.

Within the fenced imaging exec, clone all inputs as the warm account into
their validated targets, verify the checked-out commits, and remove clone
credentials. The pool revokes every grant and releases every build pin
before the primary's warm script can run. The script runs once from the
primary checkout and sees its siblings in place. A clone or revocation
failure aborts the build, including when only some inputs were staged.

After the script, stop what it started and remove all input checkout trees,
Git metadata, temporary clone files and credential material. Require
successful cleanup and the normal snapshot seal before commit and
publication. On failure or cancellation, the pool revokes all grants,
releases all pins and discards the build VM, leaving the published record
in place. The existing sweep reclaims abandoned build resources after an
interruption. The warm script remains trusted with the input contents.
It can derive cached output from private source, so a later create must
pass the full authorization check even though the checkout trees are gone.

## Alternatives rejected

- **Accept a member-delivered manifest of dependency commits bound to the
  primary tip.** A manifest would supply a complete set even when the
  shared cache cannot resolve a ref, but would create a second authority
  for choosing what code runs in a shared image. Trusted cached refs plus
  the create's delivery give separate evidence for revision selection and
  authorization.
- **Reuse an image across dependency revisions.** A script can build
  outputs based on the exact sibling revision. A matching target and
  remote alone cannot establish that those outputs match the next box.
- **Include dependency revisions in the warm key.** Every moving branch
  would keep another image until reclamation. Recording inputs beside the
  stable key allows one published image and a replacement in flight.
- **Resolve private inputs by fetching during imaging.** This requires
  remote credentials in the build and bypasses the delivery boundary.

## Consequences

An unavailable or incompatible warm input costs only the cache hit. A
normal box still gets the source layout its caller selected. Quiet
repositories with declared dependencies may return to a plan snapshot on
the next create after expiry, and an active repository with differing
dependency pins can rebuild more often. Pool-local records carry the full
input identity. Reporting should distinguish a failed build from an
ineligible create without disclosing private dependency metadata beyond
the authorization for those sources.

The internal encoding of the input tuple, build grant handoff and
report fields are left to implementation. Supporting alternate dependency
layouts or multiple simultaneous revisions per key can be revisited if
measured fallback rates show a sustained cost.
