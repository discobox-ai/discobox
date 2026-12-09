# 26-12-09-275 — Only a release tag signs Windows executables, and main builds are unsigned on purpose

- **Status**: Accepted
- **Date**: 2026-12-09
- Accepted with the PR that closes [#2315](https://github.com/discobox-ai/discobox/issues/2315)
- **Issue**: [#2315](https://github.com/discobox-ai/discobox/issues/2315)
- **Supersedes**: [26-11-24-185](26-11-24-185-every-published-windows-executable-is-authenticode-signed-with-azure-trusted-signing-as-it-is-built.md)
  in part: §3's "in `release.yml` and in `main-build.yml`" and its
  environment rule allowing `main`; §4's "every **main** build" among the
  channels that sign; §5's check for a main build, which now expects its
  Windows executables unsigned; the first Consequence's "and main build";
  and the rejected alternative "Sign tagged releases only". The rest of 185
  stands: the signer, the tool, where in the build a file is signed, the
  unconfigured release's warning, §5's check for a release, and §§6–7.
- **Amends**: [26-11-23-787](26-11-23-787-every-published-asset-carries-github-build-provenance-and-a-person-verifies-it-by-hand.md)'s
  implementation, which dispatched a release from `main`: a dispatched
  release now runs from its own tag (§4), so its attestations name the tag
  like a pushed one's.

## Context

ADR 26-11-24-185 signs every published Windows executable, main builds
included, so that a Windows 11 machine with Smart App Control on runs what
`--channel main` installs. To do that, `main-build.yml`'s `binaries-linux`
job runs in the `windows-signing` environment with `id-token: write`, the
same as `release.yml`'s, and that environment's deployment rule allows `v*`
tags and `main`.

A main build starts itself: `main-build.yml` runs on `workflow_run` when CI
finishes green on a push to `main`. So whatever lands on `main` reaches, with
no one choosing to, a job that can mint the Azure identity that signs as
Discobox. An environment that allows `main` is also open to any other
workflow on `main` that names it, including one a merged PR adds.

The owner, 2026-12-09: "I don't care if we sign main releases, my main concern
is just that I don't want anything that is on main to just automatically see
the signing cert. at least a tag requires someone to tag."

## Decision

### 1. Only a `v*` release tag signs

`release.yml`'s `binaries-linux` keeps the `windows-signing` environment,
`id-token: write`, `azure/login` and the `WINDOWS_SIGNING_*` configuration,
unchanged. The environment's deployment rule allows `v*` tags only. Pushing
one takes a person with the right to tag, which is the gate the identity
sits behind.

Changing the rule is repository settings, not code, and follows this change:
until `main-build.yml` stops naming the environment, removing `main` from it
fails every main build at its deployment.

### 2. A main build never signs and never asks for the identity

- `main-build.yml`'s `binaries-linux` has no `environment:`, no
  `id-token: write`, no `azure/login`, and passes no `WINDOWS_SIGNING_*`
  value to the build. Setting those variables, as repository variables or
  anywhere else, changes nothing for it.
- The Taskfile decides the same on its own, from the version: for a main
  build (`MAIN_BUILD`), `sign:windows` never asks Azure for a token, whatever
  `WINDOWS_SIGNING_*` holds, and says the file is unsigned because it is a main
  build. `release:verify` expects a main build's Windows executables unsigned
  and checks only their version resources. So a main build stays unsigned
  even run by hand, or by a workflow that passes the configuration in.
- `release:verify` turns 185 §5 round for a main build: its Windows
  executables (and the clipboard helper the Linux CLI embeds) must carry no
  signature, and one that does fails the build. A signature there means
  something handed a main build the identity this ADR keeps from it.
- A main build's unsigned notice is a notice, not 185 §4's warning: nothing
  is missing, and the warning stays the signal that a release lost its
  configuration.

### 3. Main users on Windows meet Smart App Control

An unsigned main build is refused by Smart App Control. `install.ps1` already
names that case (185 §6): when Smart App Control is on and the file is
unsigned, it removes the file and says that turning Smart App Control off
lets it run. A tagged channel is signed and needs neither. Main is the
channel for trying what has just landed, and a person on it can choose
either.

### 4. A release dispatched by hand runs from its own tag

`release.yml`'s `workflow_dispatch`, the way to run a release again, ran from
`main`: its first job refused any other ref, and every job checked out the
run's ref. Once the environment admits `v*` tags only, such a run can't
enter it, and it would build `main`'s head under an already published tag
(its `images` job needs nothing that fails first, so it would push those
images before `binaries-linux` failed).

A dispatch now runs from the tag it names (`gh workflow run release.yml
--ref vX.Y.Z -f tag=vX.Y.Z`), and its first job refuses any other ref. It
is then a pushed tag's run in every way that matters: it builds and pushes
the tag's commit, its attestations name `refs/tags/vX.Y.Z`, and the
environment admits it. It runs the tag's own `release.yml`, so a fix to the
workflow reaches a release only with a new tag, which is the gate this ADR
wants. A tag cut before this change carries the old `main`-only check, so it
can't be dispatched this way; its run's "Re-run failed jobs" is what is
left, within GitHub's retention of that run.

So the identity is reached by someone pushing a `v*` tag, or by someone who
can dispatch workflows running an existing tag's release again. The second
runs only code a tag already names, as "Re-run failed jobs" always could,
but with no time limit. A bad release is superseded, not deleted, and keeps
its tag, so it can be built, signed and published again, over its own
release's assets, by a person who chooses to. That is accepted: the owner's
line is that nothing runs where the identity is reached unless a person
chose to run it, and a dispatch is such a choice, over code a person tagged.

## Consequences

- Nothing that lands on `main` runs, by itself, where the signing identity can
  be minted. A compromise or a bad merge on `main` can't get a file signed as
  Discobox without someone pushing a `v*` tag.
- Main builds stop spending Trusted Signing's monthly quota: a release signs
  its six files and a main build none, so 185 §4's worry about a busy month of
  main builds passing the Basic tier goes away.
- A dispatched release builds the tag's commit rather than `main`'s head,
  and is verified with the tag as its source ref, like any release.
  `--source-ref refs/heads/main` is no longer an answer for a release.

## Rejected alternatives

**Keep signing main builds, and let the environment ask a reviewer.** An
environment that allows `main` with a required reviewer would keep signed
main builds and put a person in front of each one. A main build runs at most
once per build's duration, at every green push, so someone would approve
dozens a week; an approval given that often is not a check. The owner doesn't
need main builds signed.

**Sign main builds in a separate workflow that a person triggers.** It would
give main builds the same "someone chose to" gate a tag gives, but its runs
are dispatched from `main`, so the environment would have to allow `main`
again, which is the opening this ADR closes.

**Keep dispatching from `main`, or drop `workflow_dispatch`.** From `main`,
a dispatch can't enter an environment that admits only tags, and it builds
`main`'s head under the tag, so it would publish images that don't match
the release's binaries before failing. Dropping the trigger leaves a release
whose run has aged out with no way to be run again except a new tag.
Running from the tag keeps the trigger and fixes both.

**Drop only the environment from `main-build.yml` and keep the Taskfile as it
is.** Without the configuration the Taskfile already ships a build unsigned,
so the workflow change alone would do. But then a main build's signing
depends on what its caller passes, and its unsigned files carry 185 §4's
"configuration is missing" warning on every build. Deciding it from the
version makes a main build unsigned by design and says so.
