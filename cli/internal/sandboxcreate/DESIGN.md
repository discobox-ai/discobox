# Sandbox creation

The inline command and console pass typed options here. This package owns
request preparation, submission and source delivery. Frontends supply
questions and progress callbacks and take over for attach. Keep this package
independent of Cobra and the console.

## What the client decides

Resolve source locations on the client, where checkouts, Git credentials
and local skills are available. Keep three concepts separate.

- **Origin** identifies the creating host. The origin key also identifies
  the primary source, so a folder listing can find boxes created from it.
- **Local path** identifies what to read here, including a linked worktree's
  settings and its repository-local Git identity.
- **Destination** follows the pool's guest platform. Apply guest rules to
  paths and [account IDs](user.go). A Windows client can request a POSIX
  account on a guest that supports one. A guest without account IDs uses
  its provisioned account.

[Source resolution](source.go) serves the primary, extra and
[declared sources](declared.go). Order matters for naming, overrides and
prompts. Remote lookups can overlap only while they stay noninteractive.
Keep repository declarations subordinate to explicit client choices.
Local skills are sent as content. A skills repository participates in Git
delivery and is placed relative to the sandbox user's home.

## Capture and recovery

A dirty checkout can contribute a snapshot commit above the selected base.
The sandbox presents those changes as uncommitted work. An unborn repository
needs a base too. Copying a non-repository directory requires a separate
decision because it can include the entire directory. A create without
a primary source can still record where it originated.

A temporary directory capture must survive a lost create response or
interrupted transfer. [Pending snapshots](pending.go) keep a private bare
repository and manifest before submission. Recovery checks the endpoint,
project, host and source identity. The manifest excludes credentials.
Only confirmed completion permits cleanup of the corresponding recovery
state.

## Delivery and progress

An accepted create can still owe source delivery. [Cache delivery](cachedeliver.go)
gets the pinned content to the pool before the guest can check it out.
Recovery and remote [refresh](refresh.go) reuse the same machinery. A pool
fetch using a binding says nothing about a credential offered by this client.

Report client transfer, pool fetch and guest checkout as separate stages.
[StallClock](stall.go) measures silence so an operation showing fresh
progress can outlive its initial window. Keep structured server problems
intact for both frontends.
