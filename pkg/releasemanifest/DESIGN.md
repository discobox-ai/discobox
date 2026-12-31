# Release manifests

The [manifest](manifest.go) identifies the artifacts of one release.
`DISCOBOX_RELEASE_MANIFEST` selects a local file for CLI and server.
A development binary can use those artifacts while keeping its own build
identity. An explicit server binary still takes precedence over choosing
one from the release.

## Reading and staging

The CLI must be able to read older inventories, including releases that
ran harnesses as images. Successful parsing alone does not prove a manifest
can boot the current server. The server needs the bundles to compose
harnesses and the base image, agent bundle and pool bundle that
`HasPoolBox` checks.

Derive the host's staging list from `Images.References`. It includes
runtime images and the boot assets the selected backend needs. Bundles
reach pools through the server's blob path and do not belong in the pool
daemon cache. `AllReferences` includes bundles so inventory-wide operations
such as registry cleanup account for them too.

## Building and publishing

The compact server descriptor can be linked into the CLI after the server
is finalized. The CLI's own digest can only be computed after that link.
The complete release inventory therefore lives in a separate artifact.

[Merge](merge.go) validates platform results together. Every platform
needs a client and server pair, and all builds must agree on release
version, source revision, image roles and bundles. Intermediate and
development inventories can omit the final binary sets.
