# The Docker driver's sandbox base image (ADR 26-10-16-423 §10): the box a
# sandbox container is, before the platform is provisioned onto it. It is the
# Docker driver's equivalent of a provider's own image (exe.dev's exeuntu,
# boxd's), and holds what those have in common rather than what either alone
# has. A browser, Nix, brew and the coding agents are features the platform
# provisions, and stay out of here so the platform cannot come to depend on
# them unnoticed. Node is the one exception (ADR 26-11-19-780): every harness
# but shell needs it on a box's first run, so it is built in below, and the
# node feature still checks for it and installs it where an image lacks it.
# Apt packages features declare are another matter: some are preinstalled
# below, only to spare a first box the wait, and the features still declare
# them (ADR 26-12-02-547). It is Ubuntu 26.04 LTS (resolute), the one Linux
# this repository builds on (see "Ubuntu" in the root DESIGN.md), and the
# features provision onto any Debian-family image.
#
# A Docker pool's container runs it too, provisioned from the pool bundle (ADR
# 26-10-24-953 §2), so a pool host pulls one image for itself and its
# sandboxes. An archil machine boots a release's copy of it as a VM guest
# (discovm.DefaultOCIBase, ADR 26-11-16-619 §4): keep systemd, dbus and
# nftables (named below, not left to docker-ce's dependency on it), and see
# server/providers/REVIEW.md before masking a unit.

# The repository's one Ubuntu pin: resolute's image by digest, and the mirror
# apt reads first on each architecture. `go tool task ubuntu:bump` moves the
# image, here and in every other Dockerfile.
ARG UBUNTU_IMAGE=public.ecr.aws/docker/library/ubuntu:resolute-20261105.1@sha256:d66b366dac61b575bee2aef07e9c26e8070096fbe84a3d4d3eb0da069b5d76db
ARG UBUNTU_MIRROR_AMD64=http://mirrors.edge.kernel.org/ubuntu
ARG UBUNTU_MIRROR_ARM64=http://mirrors.mit.edu/ubuntu-ports

FROM ${UBUNTU_IMAGE}
ARG UBUNTU_MIRROR_AMD64
ARG UBUNTU_MIRROR_ARM64

ENV container=docker
ENV DEBIAN_FRONTEND=noninteractive

# Marks the image as Discobox's to reclaim once no container uses it. Every
# child inherits it through the image config, which is also how it survives a
# pull. See harness.ReclaimLabel and ADR 0040.
LABEL io.discobox.reclaimable.v1=true

# kvm first, at 992, before any package allocates system GIDs: a sandbox is
# privileged and sees the host's /dev/kvm with the host's numeric owner, so a
# sandbox user's kvm membership grants it only where the two agree, and which
# GID package installs leave kvm at moves with what they install.
RUN groupadd --system --gid 992 kvm

# apt reads resolute's live pockets (resolute, -updates, -security) from the
# ordered mirror list during the build and from inside the box, including
# during feature provisioning. Every entry is plain http: the
# image has no CA certificates to check TLS with until apt installs them, and
# apt verifies every index against Ubuntu's archive key, whichever host served
# it. Ubuntu's Release files carry no Valid-Until, so the moving pockets
# (-updates, -security) get Valid-Until-Max: apt refuses one dated more than a
# week ago, so no host can replay an older, validly signed index of them, in
# the build or in a box.
RUN set -eu \
    && case "$(dpkg --print-architecture)" in \
        amd64) first=$UBUNTU_MIRROR_AMD64 second=http://ftp.osuosl.org/pub/ubuntu third=http://azure.archive.ubuntu.com/ubuntu ;; \
        arm64) first=$UBUNTU_MIRROR_ARM64 second=http://azure.ports.ubuntu.com/ubuntu-ports third=http://ports.ubuntu.com/ubuntu-ports ;; \
        *) echo "no Ubuntu mirror for $(dpkg --print-architecture)" >&2; exit 1 ;; \
    esac \
    && mkdir -p /etc/apt/mirrors \
    && printf '%s\tpriority:1\n%s\tpriority:2\n%s\tpriority:3\n' "$first" "$second" "$third" > /etc/apt/mirrors/ubuntu.list \
    && printf '%s\n' 'Types: deb' 'URIs: mirror+file:/etc/apt/mirrors/ubuntu.list' \
        'Suites: resolute' 'Components: main universe' \
        'Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg' '' \
        'Types: deb' 'URIs: mirror+file:/etc/apt/mirrors/ubuntu.list' \
        'Suites: resolute-updates resolute-security' 'Components: main universe' \
        'Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg' 'Valid-Until-Max: 604800' \
        > /etc/apt/sources.list.d/ubuntu.sources \
    && printf '%s\n' 'Acquire::Retries "5";' 'Acquire::http::Timeout "5";' > /etc/apt/apt.conf.d/80-discobox-apt \
    && printf '%s\n' \
        '#!/bin/sh' \
        '# apt-get-retry update | install ARGS: apt-get, riding out an Ubuntu mirror' \
        '# that is down or mid-sync; see "Ubuntu" in the repository root DESIGN.md.' \
        'set -u' \
        'list=${APT_RETRY_LIST:-/etc/apt/mirrors/ubuntu.list}' \
        'helper=${APT_RETRY_HELPER:-/usr/lib/apt/apt-helper}' \
        'attempts=${APT_RETRY_ATTEMPTS:-3}' \
        'limit=${APT_RETRY_LIMIT:-150}' \
        'pause=${APT_RETRY_WAIT:-10}' \
        'case "${1-}" in update | install) ;; *) echo "usage: apt-get-retry update | install ARGS..." >&2; exit 2 ;; esac' \
        'suite=$(sed -n "s/^VERSION_CODENAME=//p" /etc/os-release)' \
        'tmp=$(mktemp -d)' \
        'cp "$list" "$tmp/list"' \
        'restore() { cp "$tmp/list" "$list"; rm -rf "$tmp"; }' \
        'trap restore EXIT' \
        'trap "exit 130" INT TERM' \
        '# order N writes the list attempt N reads: the mirrors that serve InRelease' \
        '# within 5s (all of them, if none does), turned N-1 places so a retry starts' \
        '# on another mirror and reads InRelease and its indexes from that one host.' \
        'order() {' \
        '  : >"$tmp/up"' \
        '  : >"$tmp/down"' \
        '  cut -f1 "$tmp/list" | grep . | while read -r mirror; do' \
        '    if timeout 5 "$helper" -o Acquire::Retries=0 -o APT::Sandbox::User=root download-file "$mirror/dists/$suite/InRelease" "$tmp/InRelease" >/dev/null 2>&1; then' \
        '      echo "$mirror" >>"$tmp/up"' \
        '    else' \
        '      echo "$mirror" >>"$tmp/down"' \
        '    fi' \
        '    rm -f "$tmp/InRelease"' \
        '  done' \
        '  if [ -s "$tmp/up" ]; then' \
        '    while read -r mirror; do echo "apt-get-retry: $mirror did not serve $suite InRelease within 5s; attempt $1 leaves it out" >&2; done <"$tmp/down"' \
        '  else' \
        '    echo "apt-get-retry: no mirror served $suite InRelease within 5s; attempt $1 reads them all" >&2' \
        '    cut -f1 "$tmp/list" | grep . >"$tmp/up"' \
        '  fi' \
        '  skip=$((($1 - 1) % $(wc -l <"$tmp/up")))' \
        '  { tail -n +$((skip + 1)) "$tmp/up"; head -n "$skip" "$tmp/up"; } | { i=0; while read -r mirror; do i=$((i + 1)); printf "%s\tpriority:%d\n" "$mirror" "$i"; done; } >"$list"' \
        '  echo "apt-get-retry: attempt $1 of $attempts reads $(cut -f1 "$list" | paste -sd" " -)" >&2' \
        '}' \
        '# retry ARGS runs apt-get ARGS until it succeeds, at most $attempts times,' \
        '# each apt-get bounded by $limit seconds. An install whose last attempt failed' \
        '# other than by its download timing out reads the indexes again first, from' \
        '# the mirrors this attempt reads: a mirror staler than the one an earlier step' \
        '# installed from fails dependency resolution, not a fetch (dbus-x11 needing an' \
        '# older dbus than the installed). A download that timed out keeps its indexes,' \
        '# so a slow mirror never trades them for a stale one.' \
        'retry() {' \
        '  n=1' \
        '  refresh=' \
        '  while :; do' \
        '    order "$n"' \
        '    step=$1' \
        '    if [ -n "$refresh" ]; then' \
        '      step=update' \
        '      timeout --kill-after=10 "$limit" apt-get update --error-on=any && step=$1 && timeout --kill-after=10 "$limit" apt-get "$@" && return 0' \
        '    else' \
        '      timeout --kill-after=10 "$limit" apt-get "$@" && return 0' \
        '    fi' \
        '    status=$?' \
        '    why="failed with status $status"' \
        '    [ "$status" -ne 124 ] || why="took over ${limit}s"' \
        '    echo "apt-get-retry: apt-get $step $why, attempt $n of $attempts" >&2' \
        '    if [ "$1" = install ]; then refresh=1; [ "$step $status" != "install 124" ] || refresh=; fi' \
        '    [ "$n" -lt "$attempts" ] || return "$status"' \
        '    sleep $((pause * n))' \
        '    n=$((n + 1))' \
        '  done' \
        '}' \
        '# An index apt fails to fetch is only a warning to a plain update, which' \
        '# exits 0 and leaves the install to fail; --error-on=any makes it a failure.' \
        'if [ "$1" = update ]; then' \
        '  retry update --error-on=any' \
        '  exit' \
        'fi' \
        'shift' \
        'retry install --download-only "$@" || exit' \
        'restore' \
        'trap - EXIT' \
        'exec apt-get install "$@"' \
        > /usr/local/sbin/apt-get-retry \
    && chmod 0755 /usr/local/sbin/apt-get-retry \
    && echo "apt reads $first, then $second, then $third"

# The image's apt packages, in stages (ADR 26-12-02-547): the image's own
# first, then two stages installed only so a first box provisions faster. Those
# hold packages features declare, which feature provisioning would otherwise
# install on the user's machine: the features still declare them, the
# provisioner skips a set the dpkg database already holds
# (sandbox-agent/provision, packagesSatisfied), and a custom base that lacks
# one installs it at boot. A test holds those stages and the features they
# name to each other, both ways (sandbox_base_image_test.go): a stage's
# comment names its features after "Preinstalled for provisioning:".
#
# apt's own cache-cleaning drop-in is removed: it fights the build caches
# children mount, and no image wants a container mutating its package state.

# The image's own: what ADR 26-10-16-423 §10 says it holds (git,
# build-essential, python3, pipx, curl, jq, ripgrep), systemd and dbus to boot
# (and nftables: an archil machine needs it, named here rather than left to
# docker-ce's dependency on it), what the Docker and gh repositories below are
# fetched and checked with, and core's packages (sudo and passwd for the
# sandbox's account, procps for the agent's resource report, sftp-server for
# `discobox cp`).
RUN set -eux \
    && cat /etc/apt/mirrors/ubuntu.list \
    && apt-get-retry update \
    && apt-get-retry install -y --no-install-recommends \
        build-essential \
        ca-certificates \
        curl \
        dbus \
        git \
        gnupg \
        iproute2 \
        iptables \
        jq \
        nftables \
        openssh-sftp-server \
        passwd \
        pipx \
        procps \
        python3 \
        ripgrep \
        sudo \
        systemd \
        systemd-sysv \
    && apt-get clean \
    && rm -rf /var/lib/apt/lists/* \
    && rm -f /etc/apt/apt.conf.d/docker-clean

# Preinstalled for provisioning: build, cli, core, direnv, python,
# shells-editors. Their packages, less what the stage above already installs
# (all of core's).
RUN set -eux \
    && cat /etc/apt/mirrors/ubuntu.list \
    && apt-get-retry update \
    && apt-get-retry install -y --no-install-recommends \
        direnv \
        expect \
        file \
        less \
        openssh-client \
        patch \
        poppler-utils \
        psmisc \
        python-is-python3 \
        python3-pip \
        python3-requests \
        python3-venv \
        screen \
        shellcheck \
        socat \
        sqlite3 \
        tmux \
        unzip \
        vim \
        xz-utils \
        zsh \
    && apt-get clean \
    && rm -rf /var/lib/apt/lists/*

# Preinstalled for provisioning: browser, desktop. The desktop's packages and
# the browser's runtime libraries (its Ubuntu list; the browser build itself is
# a download provisioning fetches). The largest stage, and the last apt one: a
# change to its list rebuilds it and the Docker, gh, Node, Go and uv layers
# after it, which rebuild in a fraction of its time, where the other order
# would rebuild it on every one of their pin bumps (ADR 26-12-02-547 §2).
RUN set -eux \
    && cat /etc/apt/mirrors/ubuntu.list \
    && apt-get-retry update \
    && apt-get-retry install -y --no-install-recommends \
        dbus-x11 \
        elementary-xfce-icon-theme \
        fonts-liberation \
        greybird-gtk-theme \
        libasound2t64 \
        libatk-bridge2.0-0t64 \
        libatk1.0-0t64 \
        libatspi2.0-0t64 \
        libcairo2 \
        libcups2t64 \
        libcurl4t64 \
        libdbus-1-3 \
        libexpat1 \
        libgbm1 \
        libglib2.0-0t64 \
        libgtk-3-0t64 \
        libnspr4 \
        libnss3 \
        libnss3-tools \
        libpango-1.0-0 \
        librsvg2-bin \
        libudev1 \
        libvulkan1 \
        libx11-6 \
        libxcb1 \
        libxcomposite1 \
        libxdamage1 \
        libxext6 \
        libxfixes3 \
        libxkbcommon0 \
        libxrandr2 \
        novnc \
        p11-kit-modules \
        python3-websockify \
        python3-xdg \
        scrot \
        thunar \
        x11-xserver-utils \
        x11vnc \
        xclip \
        xdg-utils \
        xdotool \
        xfce4-appfinder \
        xfce4-panel \
        xfce4-session \
        xfce4-settings \
        xfce4-terminal \
        xfdesktop4 \
        xfwm4 \
        xserver-xorg-core \
        xserver-xorg-video-dummy \
        xterm \
        xvfb \
    && apt-get clean \
    && rm -rf /var/lib/apt/lists/*

# Docker from Docker's own repository, with buildx and Compose v2,
# socket-activated: the daemon starts when something first connects to it.
# Kept apart from the package layers above so a Docker update does not
# invalidate them.
# A pool's container runs none of it: its daemon's socket is bound in.
#
# It is Docker's resolute suite, not Ubuntu's docker.io.
#
# The daemon is pinned, and the pool VM guest runs the same one:
# DOCKER_CE_VERSION and CONTAINERD_IO_VERSION are one pin with vm-image's,
# kept one by `go tool task check:ubuntu` and moved by `go tool task
# docker:bump`.
# A pin names the upstream version and the build takes the suite's package of
# it. buildx and Compose are the suite's newest. Docker's key is served beside
# the packages it signs, so it is held to Docker's published fingerprint.
ARG DOCKER_CE_VERSION=29.9.3-1
ARG CONTAINERD_IO_VERSION=2.4.2-4
ARG DOCKER_APT_KEY_FINGERPRINT=9DC858229FC7DD38854AE2D88D81803C0EBFCD88
RUN set -eux \
    && install -m 0755 -d /etc/apt/keyrings \
    && . /etc/os-release \
    && curl -fsSL --retry 5 --retry-all-errors https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc \
    && gnupg=$(mktemp -d) \
    && fingerprints=$(GNUPGHOME=$gnupg gpg --show-keys --with-colons /etc/apt/keyrings/docker.asc | awk -F: '$1 == "pub" { primary = 1 } $1 == "fpr" && primary { print $10; primary = 0 }') \
    && rm -rf "$gnupg" \
    && if [ "$fingerprints" != "$DOCKER_APT_KEY_FINGERPRINT" ]; then \
        echo "Docker's apt key is not $DOCKER_APT_KEY_FINGERPRINT: $fingerprints" >&2; exit 1; \
    fi \
    && chmod a+r /etc/apt/keyrings/docker.asc \
    && printf 'Types: deb\nURIs: https://download.docker.com/linux/ubuntu\nSuites: %s\nComponents: stable\nArchitectures: %s\nSigned-By: /etc/apt/keyrings/docker.asc\n' \
        "$VERSION_CODENAME" "$(dpkg --print-architecture)" \
        > /etc/apt/sources.list.d/docker.sources \
    && cat /etc/apt/mirrors/ubuntu.list \
    && apt-get-retry update \
    && ce=$(apt-cache madison docker-ce | awk -v v="5:${DOCKER_CE_VERSION}~" 'index($3, v) == 1 { print $3; exit }') \
    && containerd=$(apt-cache madison containerd.io | awk -v v="${CONTAINERD_IO_VERSION}~" 'index($3, v) == 1 { print $3; exit }') \
    && if [ -z "$ce" ] || [ -z "$containerd" ]; then \
        echo "Docker's $VERSION_CODENAME suite has no docker-ce $DOCKER_CE_VERSION or containerd.io $CONTAINERD_IO_VERSION" >&2; exit 1; \
    fi \
    && apt-get-retry install -y --no-install-recommends \
        containerd.io="$containerd" \
        docker-buildx-plugin \
        docker-ce="$ce" \
        docker-ce-cli="$ce" \
        docker-compose-plugin \
    && apt-get clean \
    && rm -rf /var/lib/apt/lists/* \
    && systemctl disable docker.service containerd.service \
    && systemctl enable docker.socket

# gh, from GitHub's own repository, which tracks its releases.
#
# GitHub's key is served beside the packages it signs, so it is held to the
# fingerprints GitHub publishes for it (cli/cli docs/install_linux.md). The
# keyring holds more than one primary key, so the pin is the whole set, sorted:
# a key missing from it, or one added to it, fails the build. 2C61...6059
# expired on 2026-09-05 and is still served; when GitHub drops it, or adds a
# key, this build fails until the pin and the cli feature's copy of the keyring
# (sandbox-agent/features/cli/githubcli-archive-keyring.asc) move with it.
ARG GH_APT_KEY_FINGERPRINTS="2C6106201985B60E6C7AC87323F3D4EA75716059 7F38BBB59D064DBCB3D84D725612B36462313325"
RUN set -eux \
    && curl -fsSL --retry 5 --retry-all-errors https://cli.github.com/packages/githubcli-archive-keyring.gpg -o /etc/apt/keyrings/githubcli-archive-keyring.gpg \
    && gnupg=$(mktemp -d) \
    && fingerprints=$(GNUPGHOME=$gnupg gpg --show-keys --with-colons /etc/apt/keyrings/githubcli-archive-keyring.gpg | awk -F: '$1 == "pub" { primary = 1 } $1 == "fpr" && primary { print $10; primary = 0 }' | sort | paste -sd ' ') \
    && rm -rf "$gnupg" \
    && if [ "$fingerprints" != "$GH_APT_KEY_FINGERPRINTS" ]; then \
        echo "GitHub CLI's apt key is not $GH_APT_KEY_FINGERPRINTS: $fingerprints (compare GitHub's published fingerprints in cli/cli docs/install_linux.md)" >&2; exit 1; \
    fi \
    && chmod go+r /etc/apt/keyrings/githubcli-archive-keyring.gpg \
    && echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/githubcli-archive-keyring.gpg] https://cli.github.com/packages stable main" > /etc/apt/sources.list.d/github-cli.list \
    && cat /etc/apt/mirrors/ubuntu.list \
    && apt-get-retry update \
    && apt-get-retry install -y --no-install-recommends gh \
    && apt-get clean \
    && rm -rf /var/lib/apt/lists/*

# Node and its npm, the node feature's NodeSource package built in (ADR
# 26-11-19-780), so a box's first run adopts it rather than installing it. The
# feature still owns everything after the package: which Node every script
# runs, the npm-global prefix, pnpm and the agent store, and on an image
# without this layer it installs the same package itself.
#
# NODE_VERSION is an exact NodeSource package from the line install-node.sh
# sets up (sandbox-agent/features/node), and at least the feature's adopt
# minimum; TestTheSandboxBaseShipsTheNodeTheFeatureWouldInstall holds both.
# Move them together. NodeSource's key is served beside the packages it
# signs, so it is held to its fingerprint, the key the feature ships its own
# copy of (nodesource-repo.gpg.key); the same test holds the two together. The
# source and key are build-time only: removed in the same layer, so a box's apt
# reads no NodeSource.
ARG NODE_VERSION=25.9.0-1nodesource1
ARG NODESOURCE_APT_KEY_FINGERPRINT=6F71F525282841EEDAF851B42F59B5F99B1BE0B4
RUN set -eux \
    && key=/etc/apt/keyrings/nodesource.asc \
    && curl -fsSL --retry 5 --retry-all-errors https://deb.nodesource.com/gpgkey/nodesource-repo.gpg.key -o "$key" \
    && gnupg=$(mktemp -d) \
    && fingerprints=$(GNUPGHOME=$gnupg gpg --show-keys --with-colons "$key" | awk -F: '$1 == "pub" { primary = 1 } $1 == "fpr" && primary { print $10; primary = 0 }') \
    && rm -rf "$gnupg" \
    && if [ "$fingerprints" != "$NODESOURCE_APT_KEY_FINGERPRINT" ]; then \
        echo "NodeSource's apt key is not $NODESOURCE_APT_KEY_FINGERPRINT: $fingerprints" >&2; exit 1; \
    fi \
    && major=${NODE_VERSION%%.*} \
    && printf 'Types: deb\nURIs: https://deb.nodesource.com/node_%s.x\nSuites: nodistro\nComponents: main\nArchitectures: %s\nSigned-By: %s\n' \
        "$major" "$(dpkg --print-architecture)" "$key" \
        > /etc/apt/sources.list.d/nodesource.sources \
    && cat /etc/apt/mirrors/ubuntu.list \
    && apt-get-retry update \
    && apt-get-retry install -y --no-install-recommends nodejs="$NODE_VERSION" \
    && rm -f /etc/apt/sources.list.d/nodesource.sources "$key" \
    && apt-get clean \
    && rm -rf /var/lib/apt/lists/* \
    && node --version \
    && npm --version

# Go and uv, each its upstream release, pinned with its checksum: Ubuntu's Go
# trails upstream, and Ubuntu packages no uv. Go is the repository's one Go
# pin, the Go its builders use, moved by `go tool task go:bump`.
# Every curl in this image retries, any error included: one 504 from a release
# host would otherwise fail the build (#871). curl's own backoff (1s doubling,
# about 30s over five retries) rides out a short outage. curl -o discards a
# failed attempt's partial file before retrying, and the checksum checks what
# it kept.
ARG GO_VERSION=1.27.3
ARG GO_SHA256_AMD64=65efbc80fdc1fa2cd2631cad5b481777a68e8725f34e89f50fc6ac714e379b40
ARG GO_SHA256_ARM64=a06e99309dbcbdca1a8ccd2282c3ee146e55930886e26b4f1193269587165f49
RUN set -eu \
    && arch="$(dpkg --print-architecture)" \
    && case "$arch" in \
        amd64) go_sha=$GO_SHA256_AMD64 ;; \
        arm64) go_sha=$GO_SHA256_ARM64 ;; \
        *) echo "no Go for $arch" >&2; exit 1 ;; \
    esac \
    && curl -fsSL --retry 5 --retry-all-errors -o /tmp/go.tar.gz "https://go.dev/dl/go${GO_VERSION}.linux-${arch}.tar.gz" \
    && echo "$go_sha  /tmp/go.tar.gz" | sha256sum -c - \
    && tar -C /usr/local -xzf /tmp/go.tar.gz \
    && rm /tmp/go.tar.gz \
    && /usr/local/go/bin/go version
ENV PATH=/usr/local/go/bin:${PATH}

ARG UV_VERSION=0.13.4
ARG UV_SHA256_AMD64=2b428396f12572d4429cf210ca234dd599a33b3af0958a4d5ed569d63e3f344f
ARG UV_SHA256_ARM64=1ae72b4718729e2ccc4f1ae2c6d1e531ca8467800e0546e9130b3886023a60ab
RUN set -eux \
    && arch="$(dpkg --print-architecture)" \
    && case "$arch" in \
        amd64) uv_arch=x86_64 uv_sha="$UV_SHA256_AMD64" ;; \
        arm64) uv_arch=aarch64 uv_sha="$UV_SHA256_ARM64" ;; \
        *) echo "unsupported architecture $arch" >&2; exit 1 ;; \
    esac \
    && tmp="$(mktemp -d)" \
    && curl -fsSL --retry 5 --retry-all-errors -o "$tmp/uv.tar.gz" "https://github.com/astral-sh/uv/releases/download/${UV_VERSION}/uv-${uv_arch}-unknown-linux-gnu.tar.gz" \
    && echo "$uv_sha  $tmp/uv.tar.gz" | sha256sum -c - \
    && tar -C /usr/local/bin --strip-components=1 -xzf "$tmp/uv.tar.gz" "uv-${uv_arch}-unknown-linux-gnu/uv" "uv-${uv_arch}-unknown-linux-gnu/uvx" \
    && rm -rf "$tmp" \
    && uv --version

# The login user, at uid 1000: passwordless sudo, in `docker`, and lingering.
# A sandbox whose account is another deletes this one at boot (ADR
# 26-10-16-423 §14). An account the distribution put there first (Ubuntu's
# `ubuntu`) gives way to it.
RUN set -eux \
    && existing="$(getent passwd 1000 | cut -d: -f1)" \
    && if [ -n "$existing" ]; then userdel --remove "$existing"; fi \
    && useradd --create-home --uid 1000 --user-group --shell /bin/bash --groups docker,sudo discobox \
    && echo 'discobox ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/discobox \
    && chmod 0440 /etc/sudoers.d/discobox \
    && mkdir -p /var/lib/systemd/linger \
    && touch /var/lib/systemd/linger/discobox

# Trim systemd down to what a container actually needs: exeuntu's masks (udev,
# getty, ssh, modules-load, remount-fs, sysusers, random-seed, apt-daily,
# unattended-upgrades) and the rest of what manages what the host owns. The
# host owns the kernel, hardware, partitions, and network namespace, so
# anything that manages those is dead weight or an outright failure at boot
# (systemd-modules-load left the pool image booting degraded). Periodic
# maintenance (apt, dpkg, fstrim, e2scrub) is masked so neither a pool nor a
# sandbox ever wakes up and mutates packages or filesystems behind the user.
#
# udev is masked, and nested Docker does not depend on it. A sandbox with its
# runtime state off the overlay root (the VOLUMEs below, without which nested
# Docker fails on overlay-on-overlay for reasons unrelated to udev) runs
# `docker run`, `docker build`, and HTTPS from inside a nested container with
# udev fully masked, reaching is-system-running=running with zero failed units.
#
# What udev would cost: systemd-udev-trigger replays a uevent for every device
# already in /sys, which in a container is the host's hardware — 786 of them
# on the machine this was measured on — and it is ordered
# Before=sysinit.target, so the sandbox agent and its primary terminal wait
# behind the whole enumeration. What it bought, measured by diffing /dev across
# a boot with and without it, was six symlink trees for host devices with no
# consumer in a container. Userspace boot went 2.08s -> 237ms.
RUN systemctl mask \
        apt-daily-upgrade.timer \
        apt-daily.timer \
        console-getty.service \
        dev-hugepages.mount \
        dpkg-db-backup.timer \
        e2scrub_all.timer \
        e2scrub_reap.service \
        fstrim.timer \
        getty.target \
        getty@.service \
        kmod-static-nodes.service \
        ldconfig.service \
        motd-news.timer \
        proc-sys-fs-binfmt_misc.mount \
        serial-getty@.service \
        ssh.service \
        ssh.socket \
        sys-fs-fuse-connections.mount \
        systemd-ask-password-console.path \
        systemd-ask-password-console.service \
        systemd-ask-password-wall.path \
        systemd-ask-password-wall.service \
        systemd-battery-check.service \
        systemd-binfmt.service \
        systemd-boot-check-no-failures.service \
        systemd-bsod.service \
        systemd-confext.service \
        systemd-firstboot.service \
        systemd-growfs-root.service \
        systemd-hibernate-clear.service \
        systemd-hibernate-resume.service \
        systemd-hibernate.service \
        systemd-hostnamed.service \
        systemd-hostnamed.socket \
        systemd-hybrid-sleep.service \
        systemd-initctl.service \
        systemd-initctl.socket \
        systemd-journald-audit.socket \
        systemd-localed.service \
        systemd-logind.service \
        systemd-machine-id-commit.service \
        systemd-modules-load.service \
        systemd-networkd-wait-online.service \
        systemd-networkd.service \
        systemd-networkd.socket \
        systemd-pcrextend.socket \
        systemd-pcrlock.socket \
        systemd-pcrmachine.service \
        systemd-pcrphase-initrd.service \
        systemd-pcrphase-sysinit.service \
        systemd-pcrphase.service \
        systemd-pstore.service \
        systemd-quotacheck-root.service \
        systemd-random-seed.service \
        systemd-remount-fs.service \
        systemd-repart.service \
        systemd-rfkill.service \
        systemd-rfkill.socket \
        systemd-soft-reboot.service \
        systemd-suspend-then-hibernate.service \
        systemd-suspend.service \
        systemd-sysext.service \
        systemd-sysext.socket \
        systemd-sysusers.service \
        systemd-timedated.service \
        systemd-tmpfiles-clean.timer \
        systemd-tpm2-setup-early.service \
        systemd-tpm2-setup.service \
        systemd-udev-settle.service \
        systemd-udev-trigger.service \
        systemd-udevd-control.socket \
        systemd-udevd-kernel.socket \
        systemd-udevd.service \
        systemd-update-utmp-runlevel.service \
        systemd-update-utmp.service \
        systemd-volatile-root.service \
        unattended-upgrades.service

# Every container is its own machine: an empty machine-id, which systemd fills
# at first boot, and no SSH host keys for a second box to share.
RUN : > /etc/machine-id \
    && rm -f /var/lib/dbus/machine-id /etc/ssh/ssh_host_*

# Each container runtime's state directory (ADR 26-11-23-993 §2). Docker and
# containerd refuse a data root on overlayfs, which a container's own root is,
# so in a container each is an anonymous volume of the hosting daemon, on its
# filesystem, and goes with the container: every path that removes one passes
# RemoveVolumes. On a machine, which boots this image as its root filesystem,
# VOLUME means nothing and they sit on the machine's root disk, as an archil
# machine needs: its data root is FUSE, which no overlay upperdir takes. None
# is a declared volume. Last, since a later RUN's change under a VOLUME is
# discarded. The list is harness.ContainerRuntimeStatePaths, which a test holds
# this line to.
RUN install -d -m 0711 /var/lib/docker /var/lib/containerd \
    && install -d -m 0700 /var/lib/etcd \
    && install -d -m 0755 /var/lib/kubelet /var/lib/rancher
VOLUME ["/var/lib/docker", "/var/lib/containerd", "/var/lib/kubelet", "/var/lib/etcd", "/var/lib/rancher"]

STOPSIGNAL SIGRTMIN+3
