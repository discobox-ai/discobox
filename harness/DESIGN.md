# Harness bundles

A bundle supplies the coding program, launch behavior, hook definitions
and settings for a sandbox. A built-in [driver](driver.go) gives the
registry a seed definition. The operational contract comes from the
`io.discobox.image.v1` image label. Registration can read it without
pulling filesystem layers. Keep per-vendor logic beside the bundle so a
different release can supply its own behavior.

## Image contract

Compose the [manifest layers](imagelayer.go) with the platform. Keep
presentation fields with the harness they describe. Carrying the base
harness's branding into a different harness ID misidentifies what a user
is launching. The [shell](shell/DESIGN.md) bundle provides a login
shell without installing a coding agent.

The runtime types the launcher command into a login shell, so failure can
leave the user a working prompt. The initial message travels via
`DISCOBOX_PROMPT_FILE`. A relaunch may follow a stop before the first
message reached the program. Resume only an eligible session, otherwise
preserve the initial prompt. Check the vendor's store and resume filters
together. For a harness that reports its own resume command, rex can skip
the launcher, so place repeatable pre-launch work in the declared
preparation step.

## Hooks and memory

Keep the installed CLI, hook schema and publisher integration compatible.
Managed settings keep hooks active across user edits where supported.
Extension-based integrations have different discovery and disable rules.
Preserve the original event name and use [canonical mapping](hookevent.go)
for consumers waiting on the same concept across harnesses.

Source data at `/.discobox/data-per-source/primary` can outlive one
sandbox. Harnesses that use it for memory partition by UID and harness.
Keep accounts, settings, sessions and unrelated databases local.

## Providers

[Providers](provider.go) describe supported credentials, destinations
and optional client sign-in flows. A manual route needs an explicit
choice of destination. Per-type routes can differ from a provider's
common routes. Check the [destination inventory](credential-destinations.md)
when changing them. The client obtains consent and the control plane owns
the saved login. Launch must also work signed out.

## A sign-in in the launcher

The sandbox agent publishes the active sentinel and provider metadata.
A credential document declares where a secret reference can appear so
the agent can materialize it without embedding the value. A login made
inside a sandbox stays there. A delivered login takes precedence when
its store is repaired.

The [shared sign-in engine](capture/signin.cjs) applies vendor-specific JSON
edits, removes competing fields and records ownership for sign-out.
Database-backed stores need a vendor adapter. The agent can rerun the
declared restore command, so a second pass over the same state should do
nothing. Synchronize writers with the agent's credential lock.

| Integration | Bundle-specific behavior |
| --- | --- |
| [Claude Code](claude-code/DESIGN.md) | Reported resume command and managed memory |
| [Codex](codex-cli/DESIGN.md) | System trust and memory mount |
| [Copilot](copilot/DESIGN.md) | Environment sign-in and policy hooks |
| [omp](omp/DESIGN.md) | Native credential store and proxy environment |
| [OpenCode](opencode/DESIGN.md) | Standalone server and prompt plugin |
| [pi](pi/DESIGN.md) | Extension events and Copilot exchange |
