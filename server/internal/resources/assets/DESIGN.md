# Pool bundle assets

The server supplies OCI manifests and blobs to authenticated pools.
[Scope](scope.go) comes from the release and the pool project's harness
and sandbox pins. A sandbox can still require an older digest after the
harness moves. Keep release digests already handed out during this run so a
moving tag cannot interrupt an in-progress fetch.

A name identifies a pinned manifest only when unambiguous. A blob is in
scope through a reachable manifest. Cache presence does not authorize a
read. An unresolved release reference can make scope incomplete, so a
lookup failure can be temporary.

[Sources](sources.go) distinguish release content, which can use local
development layouts and the server's registry credentials, from references
supplied by projects. Preserve the provenance of a person-supplied
reference when applying endpoint restrictions.

The blob store is recoverable. Digest failures invalidate damaged content
and [pruning](prune.go) removes unused files. Future fetches must work
after either event without a restart.
