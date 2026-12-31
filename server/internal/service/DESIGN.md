# Service composition

[New](service.go) wires resource services, provider factories and the pool
control plane. `internal/services` holds the interfaces used by handlers.
Keep resource decisions with [their owners](../resources/DESIGN.md) so HTTP,
startup and reconciliation use the same rules.

## Default Data

[InitializeDefaults](defaults.go) resolves the default project by membership
and default flag. The first boot generates its ID. It ensures the local
identity and membership, seeds built-in harnesses and applies configured
gateways after the project exists. Installation of the local provider and pool
can be disabled independently.

## Startup and shutdown

`Start` registers sandbox and pool jobs plus binding and rejection expiry.
When joining a live [cluster](../cluster/DESIGN.md), it preserves existing
pool health and skips the startup upgrade wait. When starting alone it fixes
the set of pools to watch before reconciliation starts.

Some upgrades need a keyring or provider configuration unavailable during
schema migration. Retire old secret formats and seal credentials before
resolution. Apply configured providers before workers can reconcile pools.
Startup errors after launching workers need the same cleanup as shutdown.

Service-owned loops must stop even if the start context outlives the service.
`Stop` coordinates workers, assets, secrets and provider shutdown before the
server closes the database.
