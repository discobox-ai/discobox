#!/bin/bash
# Go's latest release, unpinned: it tracks its own releases, and a new one is
# taken whenever this step is applied again.
set -euo pipefail

# Keep extraction and validation away from the published toolchain. The sibling
# directory also keeps publication on the same filesystem.
stage="$(mktemp -d /usr/local/.go-install.XXXXXXXX)"
# shellcheck disable=SC2317,SC2329 # Invoked by the EXIT trap.
cleanup() {
    if [[ -e "$stage/previous" && ! -e /usr/local/go ]]; then
        mv "$stage/previous" /usr/local/go
    fi
    rm -rf "$stage"
}
trap cleanup EXIT

# The toolchain is a zip. unzip is installed here and not by a step of its own:
# a record of any install step tells the provisioner that the box's Go is ours.
if ! command -v unzip >/dev/null; then
    apt-get update
    apt-get install -y --no-install-recommends unzip
fi

arch="$(dpkg --print-architecture)"
for attempt in 1 2 3; do
    echo "Go download attempt $attempt/3"
    # A failed HTTP transfer or unzip retries the entire download.
    # Do not reuse any files from an incomplete extraction.
    rm -rf "$stage/go" "$stage/unzip" "$stage/go.zip"
    # The toolchain comes from the Go module proxy, as the module
    # golang.org/toolchain@v0.0.1-<version>.linux-<arch> (the source GOTOOLCHAIN
    # downloads from), not from go.dev/dl: that redirects to dl.google.com/go,
    # which answers 404 to boxes (#2561). The zip holds the whole GOROOT under
    # the module's path; unzip keeps the executables' modes. It names each go.mod
    # under src/ _go.mod, which the find renames back, as cmd/go does.
    if version="$(curl -fsSL --connect-timeout 30 --max-time 60 'https://go.dev/VERSION?m=text' | head -1)" &&
        [[ "$version" =~ ^go[0-9]+\.[0-9]+(\.[0-9]+)?$ ]] &&
        module="golang.org/toolchain@v0.0.1-${version}.linux-${arch}" &&
        curl -fsSL --connect-timeout 30 --speed-limit 1 --speed-time 60 "https://proxy.golang.org/golang.org/toolchain/@v/v0.0.1-${version}.linux-${arch}.zip" >"$stage/go.zip" &&
        unzip -q "$stage/go.zip" -d "$stage/unzip" &&
        mv "$stage/unzip/$module" "$stage/go" &&
        find "$stage/go/src" -name _go.mod -execdir mv {} go.mod \; &&
        "$stage/go/bin/go" version; then
        if [[ -e /usr/local/go ]]; then
            mv /usr/local/go "$stage/previous"
        fi
        mv "$stage/go" /usr/local/go
        exit 0
    fi
    echo "Go download or validation failed (attempt $attempt/3)" >&2
    if (( attempt < 3 )); then
        sleep "$attempt"
    fi
done
echo "Go installation failed after 3 attempts; retry provisioning to try again" >&2
exit 1
