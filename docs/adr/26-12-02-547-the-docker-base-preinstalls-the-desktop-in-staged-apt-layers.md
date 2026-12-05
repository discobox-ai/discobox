# 26-12-02-547 — The Docker base preinstalls the desktop's packages, in staged apt layers

- **Status**: Proposed
- **Date**: 2026-12-02
- **Issue**: #740
- **Supersedes in part**
  [26-11-06-664](26-11-06-664-common-apt-packages-are-built-into-the-docker-base-before-development-binaries.md)
  (its implementation has shipped, so this supersedes rather than amends): §1's
  "Browser/desktop packages are deferred because their larger dependency
  closure taxes every pool and shell-only box; reconsider them if
  package-byte and boot-time measurements show that trade worthwhile", and §1's
  one package layer. The rest of 664 stands: the package fast path (§3), the
  pin and override (§4), and apt layers before application inputs (§2).

## Context

ADR 26-11-06-664 put the apt packages of core, build, cli, python and
shells-editors into the Docker sandbox base, in one layer, and the provisioner
skips a package set the dpkg database already holds. It deferred the desktop
and browser packages until measurements said whether they were worth their
weight in every pool container and shell-only box.

The owner then asked on #740 (2026-11-20) to include more of the debs
provisioning installs, the desktop's in particular, and to stage the
Dockerfile's `apt install`: the core the image really needs first, then the
optional packages added only so a box provisions faster.

Measured on amd64 at `fc45ff325`, before Node joined the base (ADR
26-11-19-780), building it before and after this change (Docker 29.9.3, the
same Ubuntu pin):

| | Before | After | Change |
|---|---:|---:|---:|
| Unpacked image | 2.03 GB | 3.00 GB | +0.97 GB |
| Layers, gzip -1 | 492 MB | 711 MB | +219 MB |
| Desktop and browser apt stage, unpacked | — | 735 MB | |

On the old base, a fresh container installing the desktop's packages, the
browser's Ubuntu runtime libraries and direnv (what this change preinstalls
that 664 did not) spent **152 s** in apt, on a loaded 64-core host. On the new
base a box provisions core, build, cli, python, shells-editors, direnv, browser
and desktop with no apt package work at all; the desktop serves on 6900.

## Decision

### 1. The desktop's packages and the browser's runtime libraries are preinstalled

The base installs every package the desktop and browser features declare for
Ubuntu, and direnv's. The browser build itself (Chrome for Testing, a
download) and every feature's configuration stay feature provisioning, so a
feature still declares and provisions all of it, a custom base without these
packages installs them at boot, and turning a feature off configures nothing
(it does not uninstall the packages, as 664 §1 already says of base software).

Nothing a package brings is enabled by installing it: the desktop's sockets
and units are written and enabled by the desktop feature. With
`--no-install-recommends`, `xserver-xorg-legacy` (the setuid Xorg wrapper) is
not installed. On the built image, the setuid files are those of sudo,
passwd, util-linux, dbus and openssh-client, and the enabled units are
docker.socket and the ones the image already masks: none from X, VNC or
websockify.

ADR 26-10-16-423 §10's rule stands, with ADR 26-11-19-780's exception for
Node: a browser, Nix, brew and the coding agents stay out of the base. Preinstalling a feature's declared apt packages
is a provisioning head start, not the base providing the feature.

### 2. The apt install is staged

Three apt layers, in this order, before the Docker, gh, Node, Go and uv layers:

1. **The image's own**: what 26-10-16-423 §10 lists, what boots it (systemd,
   dbus, nftables), what fetches the third-party repositories, and core's
   packages.
2. **A head start for the development tools**: the remaining packages of
   build, cli, direnv, python and shells-editors.
3. **A head start for the desktop**: the desktop's packages and the browser's
   runtime libraries. The largest layer, and the last apt one.

A head-start stage's comment names the features it serves, and a test holds
each such stage and those features to each other both ways: every package the
features declare for Ubuntu is installed, and every package in the stage is
declared by one of them. A package dropped from a feature leaves the image
with it.

The apt stages come before Docker, gh, Node, Go and uv, not after. A change to
the desktop's package list then rebuilds those layers, which take a fraction
of the desktop layer's build time and are about its size (Docker, gh, Go and
uv ~740 MB unpacked against its 735 MB). The other order would rebuild the
desktop layer on every Docker, Node, Go or uv pin bump, which since October
have moved more often than the desktop's and browser's package lists.

### 3. No opt-out is added

As in 664 §4: the default base carries these packages, and a user who wants a
smaller base sets the provider's existing `sandboxBaseImage`, whose missing
packages provisioning installs.

## Alternatives rejected

- **Keep deferring the desktop.** Every first box that shows the desktop, the
  default, pays ~150 s of apt on the user's machine, where a pool pulls the
  layer once.
- **One layer for everything.** A change to any list rebuilds all of it, and a
  pool pulling an image whose desktop list moved downloads the development
  tools again.
- **Head-start stages after Docker, gh, Node, Go and uv.** See §2: the larger,
  slower layer would rebuild more often.
- **A separate desktop image, chosen per pool.** A second image to release,
  pin, stage and reclaim, for a choice no one has asked to make.

## Consequences

- Every pool container, sandbox and archil machine booting this base carries
  the desktop's packages, ~0.97 GB more on disk per image (not per box) and
  ~219 MB more to pull, once per daemon or cache.
- Release validation repeats #740's cold and warm `discobox run --no-source -H
  claude-code` timings against the rc.4 baseline, with the image's transfer
  time in the cold result.
- arm64 builds the same lists; its sizes are measured when a release builds it.
