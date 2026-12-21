# Go is upstream's release, on the repository's one Go pin, and the stage is
# Ubuntu, on its one Ubuntu pin (see "Ubuntu" in the root DESIGN.md): the
# LTS's Go is older than go.mod asks for, and the golang images are Debian.
# Built natively on the host platform and cross-compiled: the bundle is FROM
# scratch, so a multi-arch build runs nothing under emulation.
ARG UBUNTU_IMAGE=public.ecr.aws/docker/library/ubuntu:resolute-20261105.1@sha256:d66b366dac61b575bee2aef07e9c26e8070096fbe84a3d4d3eb0da069b5d76db
ARG UBUNTU_MIRROR_AMD64=http://mirrors.edge.kernel.org/ubuntu
ARG UBUNTU_MIRROR_ARM64=http://mirrors.mit.edu/ubuntu-ports
ARG GO_VERSION=1.27.3
ARG GO_SHA256_AMD64=af4c06478303fdd1bfb335fab86c7ccb9b12e529044a946a16a1c4bcc779f8d7
ARG GO_SHA256_ARM64=0ec0774cad42ecf4df82691146ee0b10c303ea594f163acb1737baedd5cc2835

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
    && apt-get-retry install -y --no-install-recommends ca-certificates curl unzip \
    && apt-get clean \
    && rm -rf /var/lib/apt/lists/*
# The zip names each go.mod under src/ _go.mod; the rename undoes that, as
# cmd/go does. See "Go" under "Ubuntu" in the root DESIGN.md.
RUN set -eu \
    && arch="$(dpkg --print-architecture)" \
    && case "$arch" in \
        amd64) go_sha=$GO_SHA256_AMD64 ;; \
        arm64) go_sha=$GO_SHA256_ARM64 ;; \
        *) echo "no Go for $arch" >&2; exit 1 ;; \
    esac \
    && module="golang.org/toolchain@v0.0.1-go${GO_VERSION}.linux-${arch}" \
    && curl -fsSL --retry 5 --retry-all-errors -o /tmp/go.zip "https://proxy.golang.org/golang.org/toolchain/@v/${module#*@}.zip" \
    && echo "$go_sha  /tmp/go.zip" | sha256sum -c - \
    && unzip -q /tmp/go.zip -d /tmp/go \
    && mv "/tmp/go/$module" /usr/local/go \
    && find /usr/local/go/src -name _go.mod -execdir mv {} go.mod \; \
    && rm -rf /tmp/go /tmp/go.zip \
    && /usr/local/go/bin/go version
# The pinned Go is the Go that builds: a go.mod that asks for a newer one
# fails here, rather than fetching a toolchain nothing pins. Moving it is
# `go tool task go:bump`.
ENV PATH=/usr/local/go/bin:${PATH} GOPATH=/go GOTOOLCHAIN=local

# DISCOBOX_VERSION is the release the bundle is cut from, which the release
# passes and the pool agent reports as its own (pkg/version). A build without it
# reports none.
FROM go AS build
ARG TARGETOS TARGETARCH

WORKDIR /src
COPY go.mod go.sum ./
COPY pkg/agentlayer ./pkg/agentlayer
COPY pkg/agentcreds ./pkg/agentcreds
COPY api ./api
COPY pkg/auditid ./pkg/auditid
COPY pkg/callbudget ./pkg/callbudget
COPY pkg/controlplane ./pkg/controlplane
COPY pkg/execstream ./pkg/execstream
COPY pkg/fsdurable ./pkg/fsdurable
COPY pkg/genfile ./pkg/genfile
COPY pkg/gitbackend ./pkg/gitbackend
COPY pkg/gitprogress ./pkg/gitprogress
COPY harness ./harness
COPY pkg/harnesscred ./pkg/harnesscred
COPY pkg/hostport ./pkg/hostport
COPY pkg/hostscope ./pkg/hostscope
COPY pkg/imagecache ./pkg/imagecache
COPY pkg/modelusage ./pkg/modelusage
COPY pkg/sse ./pkg/sse
COPY internal/filelock ./internal/filelock
COPY pkg/layout ./pkg/layout
COPY pkg/platform ./pkg/platform
COPY pkg/poolassets ./pkg/poolassets
COPY pkg/poolauth ./pkg/poolauth
COPY pkg/poolhealth ./pkg/poolhealth
COPY pkg/pooloutbound ./pkg/pooloutbound
COPY pkg/pprofserve ./pkg/pprofserve
COPY pkg/provisionspec ./pkg/provisionspec
COPY pkg/publicaddr ./pkg/publicaddr
COPY pkg/requestprogress ./pkg/requestprogress
COPY pkg/rexrelay ./pkg/rexrelay
COPY proxy ./proxy
COPY pkg/runcca ./pkg/runcca
COPY pkg/sandboxconfig ./pkg/sandboxconfig
COPY pkg/sandboxdiagnostic ./pkg/sandboxdiagnostic
COPY pkg/sandboxpath ./pkg/sandboxpath
COPY pkg/sandboxtree ./pkg/sandboxtree
COPY pkg/sandboxuser ./pkg/sandboxuser
COPY pkg/secretroute ./pkg/secretroute
COPY pkg/sourcecache ./pkg/sourcecache
COPY pkg/sourceref ./pkg/sourceref
COPY pkg/tarlinks ./pkg/tarlinks
COPY pkg/tarsums ./pkg/tarsums
COPY pkg/version ./pkg/version
COPY pkg/vsock ./pkg/vsock
COPY pkg/wire ./pkg/wire
COPY pkg/wskeepalive ./pkg/wskeepalive
COPY pkg/wstunnel ./pkg/wstunnel
COPY pkg/wsrecord ./pkg/wsrecord
COPY pool-agent/go.mod pool-agent/go.sum ./pool-agent/
COPY pool-agent/cmd ./pool-agent/cmd
COPY pool-agent ./pool-agent
WORKDIR /src/pool-agent
ARG DISCOBOX_VERSION=
RUN --mount=type=cache,target=/go/pkg/mod,sharing=locked \
    --mount=type=cache,target=/root/.cache/go-build,sharing=locked \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w${DISCOBOX_VERSION:+ -X github.com/discobox-ai/discobox/pkg/version.Version=$DISCOBOX_VERSION}" -o /out/discobox-pool-agent ./cmd/discobox-pool-agent \
    && CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/discobox-pool-runc ./cmd/discobox-pool-runc

# The pool bundle (ADR 26-10-24-953 §2): the features that make a box a
# pool's, which `discobox-provision apply` applies. `pool-agent` lays and
# starts the agent, which is also the pool proxy, and the proxy; `pool-builder`
# the pool-shared builder (ADR 0044). `pool-builder-units` installs the builder's
# dependency graph before an agent restart, including on an existing pool. Each COPY --link, so an edit to one feature moves its layer and
# no other. BuildKit's and the registry's are taken from their upstream
# images, so the set stays what those projects ship and test together;
# BuildKit's CNI plugins are its `buildkit-cni-*` binaries, which
# `--oci-worker-net=bridge` configures itself.
# A pool's container runs the sandbox base image, so there is no pool image:
# this is the Dockerfile's one product, and its default target.
FROM scratch AS bundle
COPY --link pool-agent/bundle/features/pool-builder-units /features/pool-builder-units
COPY --link pool-agent/bundle/features/pool-agent /features/pool-agent
COPY --link --from=build --chmod=0755 /out/discobox-pool-agent /features/pool-agent/discobox-pool-agent
COPY --link pool-agent/bundle/features/pool-builder /features/pool-builder
COPY --link --from=build --chmod=0755 /out/discobox-pool-runc /features/pool-builder/bin/discobox-pool-runc
COPY --link --from=mirror.gcr.io/moby/buildkit:v0.32.2 /usr/bin/buildkitd /usr/bin/buildctl /usr/bin/buildkit-runc /usr/bin/buildkit-cni-bridge /usr/bin/buildkit-cni-firewall /usr/bin/buildkit-cni-host-local /usr/bin/buildkit-cni-loopback /features/pool-builder/bin/
COPY --link --from=public.ecr.aws/docker/library/registry:2.8.3 /bin/registry /features/pool-builder/bin/registry
