# Shared database coordination

Servers sharing PostgreSQL serialize schema upgrades, defaults and startup
sweeps with [LockStartup](startup.go), a session advisory lock held on a
dedicated connection. Normal API traffic and reconciliation run concurrently.
SQLite has one server per database.

[Membership](cluster.go) distinguishes the stable data-directory ID from
`RunID`, which changes on restart. A restart can recover a dead member's
duties without renewing its reconcile claims. A live twin with a copied
`server-id` is a configuration conflict. `OthersLiveAtJoin` distinguishes a
whole control plane restarting from a server joining peers. Only the former
resets shared health observations.

A named lease elects one holder for work such as a pool channel or a secret
renewal. Each hold has a token so a delayed release cannot delete its
successor. The acquisition context bounds waiting. The holder must separately
watch `Lost` and release on completion. The local hold ends before database
expiry to leave time to stop.

Members advertise a compatibility level. Gate features that depend on all
servers enforcing a rule with `MembersBelow` during rolling upgrades.
[Reconcile claims](../reconcile/DESIGN.md) have their own lifecycle.
