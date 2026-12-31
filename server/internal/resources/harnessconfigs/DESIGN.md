# Harness configurations

A project config combines a resolved harness snapshot with user choices.
The config owns the customization. A sandbox has its own pins. Refreshing
a config can make an upgrade available without rewriting the manifest a
running sandbox was built from.

## Snapshots and variants

A [variant](extends.go) extends a standalone config in the same project.
It inherits the resolved bundle snapshot without inheriting the parent's
personal overrides. Serialize relationship edits under the project lock.
A config with dependents cannot become a variant. Publish inherited changes
alongside the parent so a reader cannot assemble a mixed snapshot.

Keep bundle files and environment separate from overrides. A nil
`FileOverrides` marks an older unsplit config. Refresh it before extending
or writing overrides. An empty set means the split already happened.
[Moving old saved data](move.go) requires revision checks and a final pass
after older servers stop writing it.

## Sign-ins from a client

[Sign-in](signin.go) takes the provider definition from the locked snapshot.
The client supplies credentials. The stored provider determines the token
destination, client settings and routes. Changing a later snapshot cannot
redirect a standing refresh token. Re-evaluate route restrictions and avoid
widening existing grants.

A sign-in replaces bindings at the variables it covers. Sign-out removes
its secret and associated bindings while leaving personal files intact.
Project copy excludes sign-ins because rotating credentials cannot safely
be renewed by independent copies.

## Whether a harness is signed in

Use `services.JudgeHarnessSignIn` for state and warnings. An unrelated
binding does not establish sign-in and a project binding can supply the
credential. Keep launch eligibility separate from this assessment.
