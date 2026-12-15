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
RUN --mount=type=bind,source=scripts/ubuntu-apt,target=/tmp/ubuntu-apt \
    sh /tmp/ubuntu-apt/setup "$UBUNTU_MIRROR_AMD64" "$UBUNTU_MIRROR_ARM64"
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
