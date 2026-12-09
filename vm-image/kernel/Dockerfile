# The libkrun guest kernel, released on its own line as `discobox-vm-kernel`.
#
# It is the one artifact a backend may not take from the shared guest image
# (../Dockerfile). libkrun boots a kernel directly through libkrunfw's patched
# virtio-mmio and PVH entry paths, so a distribution kernel does not boot under
# it at all — which is why this build exists and why nothing else in the project
# compiles Linux.
#
# It is separate from the guest image rather than a stage of it because the two
# have nothing to do with each other's inputs: this moves when libkrunfw or the
# upstream kernel does, the guest moves when Ubuntu or Docker does, and folding
# them together would make every guest rebuild compile a kernel and every kernel
# bump republish a userland.
#
# The final stage carries the ELF vmlinux the launcher hands to
# krun_set_kernel, plus the config it was built with, so what booted can be read
# back off the artifact.

# The build runs on the repository's one Ubuntu pin, resolute like every other
# Linux stage (see "Ubuntu" in the root DESIGN.md). Only the toolchain is
# Ubuntu's: the kernel it builds is libkrunfw's, whatever Ubuntu ships.
ARG UBUNTU_IMAGE=public.ecr.aws/docker/library/ubuntu:resolute-20261105.1@sha256:d66b366dac61b575bee2aef07e9c26e8070096fbe84a3d4d3eb0da069b5d76db
ARG UBUNTU_MIRROR_AMD64=http://mirrors.edge.kernel.org/ubuntu
ARG UBUNTU_MIRROR_ARM64=http://mirrors.mit.edu/ubuntu-ports

FROM ${UBUNTU_IMAGE} AS build
ARG UBUNTU_MIRROR_AMD64
ARG UBUNTU_MIRROR_ARM64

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
RUN cat /etc/apt/mirrors/ubuntu.list \
    && apt-get-retry update \
    && apt-get-retry install -y --no-install-recommends \
        bc \
        binutils \
        bison \
        build-essential \
        ca-certificates \
        cpio \
        flex \
        libelf-dev \
        libssl-dev \
        patch \
        python3 \
        python3-pyelftools \
        xz-utils \
    && rm -rf /var/lib/apt/lists/*

ADD --checksum=sha256:94d99000c1431cdea9c586a410ca5ddb5c90db70640c80d4a8ec0e019613efd1 \
    https://github.com/containers/libkrunfw/archive/ec4b297964877d83432f9ccda6dad8ff6e9de3e4.tar.gz \
    /tmp/libkrunfw.tar.gz
ADD --checksum=sha256:0ff2ab9e169f9f1948557471fbb450d3018f8c5b77caf288e1a3982582597969 \
    https://cdn.kernel.org/pub/linux/kernel/v6.x/linux-6.12.91.tar.xz \
    /tmp/linux-6.12.91.tar.xz

WORKDIR /src
RUN tar -xzf /tmp/libkrunfw.tar.gz --strip-components=1 \
    && mkdir -p tarballs \
    && ln -s /tmp/linux-6.12.91.tar.xz tarballs/linux-6.12.91.tar.xz \
    && make linux-6.12.91

# Discobox's own patches, on top of libkrunfw's. libkrun has no power-off
# device and ends the VM only on a CPU reset, so without the first a guest's
# poweroff halts it and the VM runs on until the host kills it (#1319).
COPY vm-image/kernel/patches /tmp/discobox-patches
RUN for p in /tmp/discobox-patches/*.patch; do \
        patch -d linux-6.12.91 -p1 --forward --no-backup-if-mismatch < "$p" || exit 1; \
    done

COPY --chmod=0755 vm-image/kernel/configure-kernel /usr/local/bin/configure-discobox-kernel
RUN configure-discobox-kernel linux-6.12.91 \
    && make -C linux-6.12.91 \
        -j"$(nproc)" \
        KBUILD_BUILD_TIMESTAMP="Mon Jun 1 14:28:39 UTC 2026" \
        KBUILD_BUILD_USER=root \
        KBUILD_BUILD_HOST=discobox \
        vmlinux

FROM scratch
COPY --from=build /src/linux-6.12.91/vmlinux /vmlinux
COPY --from=build /src/linux-6.12.91/.config /kernel.config
