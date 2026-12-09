# syntax=docker/dockerfile:1
# Control plane only: remote providers, no Docker daemon or hypervisor devices.
ARG UBUNTU_IMAGE=public.ecr.aws/docker/library/ubuntu:resolute-20261105.1@sha256:d66b366dac61b575bee2aef07e9c26e8070096fbe84a3d4d3eb0da069b5d76db
ARG UBUNTU_MIRROR_AMD64=http://mirrors.edge.kernel.org/ubuntu
ARG UBUNTU_MIRROR_ARM64=http://mirrors.mit.edu/ubuntu-ports
ARG GO_VERSION=1.27.3
ARG GO_SHA256_AMD64=65efbc80fdc1fa2cd2631cad5b481777a68e8725f34e89f50fc6ac714e379b40
ARG GO_SHA256_ARM64=a06e99309dbcbdca1a8ccd2282c3ee146e55930886e26b4f1193269587165f49


FROM --platform=$BUILDPLATFORM ${UBUNTU_IMAGE} AS go
ARG UBUNTU_MIRROR_AMD64
ARG UBUNTU_MIRROR_ARM64
ARG GO_VERSION
ARG GO_SHA256_AMD64
ARG GO_SHA256_ARM64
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
    && apt-get-retry install -y --no-install-recommends ca-certificates curl \
    && apt-get clean \
    && rm -rf /var/lib/apt/lists/*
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
# The pinned Go is the Go that builds: a go.mod that asks for a newer one
# fails here, rather than fetching a toolchain nothing pins. Moving it is
# `go tool task go:bump`.
ENV PATH=/usr/local/go/bin:${PATH} GOPATH=/go GOTOOLCHAIN=local

FROM go AS build
ARG TARGETOS TARGETARCH
ARG DISCOBOX_VERSION
ARG DISCOBOX_REGISTRY=ghcr.io/discobox-ai
WORKDIR /src
COPY go.mod go.sum go.work go.work.sum Taskfile.yml ./
COPY api ./api
COPY pkg ./pkg
COPY internal ./internal
COPY harness ./harness
COPY proxy ./proxy
COPY access ./access
COPY cli ./cli
COPY pool-agent ./pool-agent
COPY sandbox-agent ./sandbox-agent
COPY server ./server
COPY termpane ./termpane
RUN --mount=type=cache,target=/go/pkg/mod,sharing=locked \
    --mount=type=cache,target=/root/.cache/go-build,sharing=locked \
    RELEASE_TAG=$DISCOBOX_VERSION go tool task release:server TARGET_OS=$TARGETOS TARGET_ARCH=$TARGETARCH REGISTRY=$DISCOBOX_REGISTRY \
    && cp build/release/bin/discobox-server-$TARGETOS-$TARGETARCH /out-server \
    && cp /etc/ssl/certs/ca-certificates.crt /out-ca-certificates.crt

FROM ${UBUNTU_IMAGE} AS runtime
# No apt here. The server needs only glibc, which the base image has, and CA
# certificates, whose bundle is the same file on every architecture and is
# copied from the builder. The health check is the server's own; it passes
# while the server upgrades its pools, which can outlast the start period.
# The bundle comes out of the build step beside the binary, not from the go
# stage directly: on Docker's own BuildKit (the docker driver) a COPY from the
# cached --platform=$BUILDPLATFORM go stage fails its checksum with "not found".
COPY --from=build /out-ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
RUN groupadd --gid 10001 discobox \
    && useradd --uid 10001 --gid 10001 --home-dir /home/discobox --create-home discobox \
    && mkdir -p /var/lib/discobox /var/cache/discobox /run/discobox \
    && chown discobox:discobox /var/lib/discobox /var/cache/discobox /run/discobox
COPY --from=build /out-server /usr/local/bin/discobox-server
COPY server/container/server.yaml /etc/discobox/server.yaml
ENV DISCOBOX_CONFIG_FILE=/etc/discobox/server.yaml
USER 10001:10001
WORKDIR /home/discobox
EXPOSE 18081/udp
HEALTHCHECK --interval=10s --timeout=5s --start-period=120s --retries=3 \
    CMD ["/usr/local/bin/discobox-server", "health"]
ENTRYPOINT ["/usr/local/bin/discobox-server"]
