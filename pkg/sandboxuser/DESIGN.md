# Sandbox process identity

The shared package can validate and merge a requested user on any host.
Only [runuser](../../sandbox-agent/runuser/DESIGN.md) inside the guest can
complete it against the image's accounts. A host lookup could assign the
guest process a different user's privileges. Request `Credential` for the
numeric IDs and group set, or `Complete` when also building the environment.

## Layer precedence

[Merge](sandboxuser.go) considers the request, manifest and image in that
order. An absent ID differs from zero, which explicitly selects root on
Linux. Validate each layer before merging so an override cannot hide a
contradictory primary group.

- Name, UID and home come from one layer. A request naming a different
  user must never inherit the previous user's home or primary group.
- A primary group may come from the identity layer or a more specific
  layer. A group-only override leaves the identity intact.
- Supplementary groups grant sandbox access independently of the account.
  The first nonempty list replaces the entire set. An empty list inherits.
  Group lookup resolves the named entries without adding memberships.

## Single-account platforms

[Account creation](account.go) applies the guest OS's ID ranges. macOS
accepts IDs at provisioning, but macOS and Windows run every process as the
provisioned account. [ValidateOneAccount](oneaccount.go) allows only that
name or no override. A caller without the account name can check the shape
only. Check the name again where the guest account is known.
