# Resource services

## Boundaries

Each service owns one area of API behavior. Handlers depend on
`internal/services` contracts. [The handler import test](../handlers/boundary_test.go)
rejects direct imports of resource packages. [Service composition](../service/DESIGN.md)
wires dependencies and registers jobs. Runtime calls go through
`internal/sandbox`, keeping concrete drivers out of resource policy.

## Where to change behavior

- [Sandboxes](sandboxes/DESIGN.md) and [pools](pools/DESIGN.md) own lifecycle
  intent, observations and reconciliation. The
  [provider service](providers/DESIGN.md) owns provider instances and
  startup configuration.
- The [project service](projects/DESIGN.md) owns membership and defaults.
  [OIDC](oidc/DESIGN.md) owns issuer setup. Peer and SSH key deletion trigger
  rechecks of existing connections.
- The [harness configuration service](harnessconfigs/DESIGN.md) owns sign-in and customization.
  The [asset service](assets/DESIGN.md) supplies pinned bundles.
  The [secret service](secrets/DESIGN.md) owns grants, approval and expiry.
- Gateway edits mark affected sandbox proxy policies transactionally.
  Only configuration-managed gateways may reference server environment
  values. Resolve them for the requesting pool and current project gateway.
- The [job service](jobs/DESIGN.md) exposes project-scoped pending work.

## Lifecycle transactions

Commit desired state and its [dirty mark](../reconcile/DESIGN.md) together.
Capture the accepted result inside that transaction. A worker can complete
deletion before a post-commit read. When a generation guard loses to newer
intent, settle the obsolete run and let the newer mark drive convergence.

## Not-Found Mapping

Use `apperrors.NotFound` to preserve `store.ErrNotFound` as the cause.
In-process callers need `errors.Is` to recognize a resource already removed,
even when the API maps the same error to HTTP 404.
