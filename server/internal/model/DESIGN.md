# Persistent domain models

[AllModels](model.go) lists persisted GORM types. Some types are views.
For example, [jobs](../resources/jobs/DESIGN.md) derive from pending
reconciliation and have no history table. The [database](../database/DESIGN.md)
owns upgrades and the [store](../store/DESIGN.md) owns query and write rules.

## Lifecycle

[Pools and sandboxes](lifecycle.go) track the requested generation and the
generation last acted on. Desired state describes existence. A sandbox may
also be archived, retaining data without a runtime. Deletion intent remains
until cleanup completes. Final removal frees unique names.

The reconciler's state and the pool's runtime observation answer different
questions. A [power operation](sandbox_power_operation.go) reports progress
or a stall. It cannot establish a successful power transition. Keep pool
health, scheduling eligibility and lifecycle separate.

## Runtime identity

`SandboxManifest.Fingerprint` and `DeliveredFingerprint` cover different
inputs. A startup-delivered bundle can change without rebuilding a container.
A composed manifest change can require a rebuild. Stable serialization,
including the legacy harness mode position, keeps existing labels meaningful
across server upgrades. Secret assignments have their own delivery path.

## Durable representation

Use [RawJSON](rawjson.go) for opaque JSON text. PostgreSQL can return a
string where SQLite returns bytes. Distinguish a secret's value generation
from edits to its metadata and from re-encryption. Model SSH identities with
their own slot so a synthetic environment name cannot leak into public data.
