# Run identity

[Sandboxuser](../../pkg/sandboxuser/DESIGN.md) owns layer precedence and the
field vocabulary. This package completes an identity against the guest's
account database. Keep process launch, shell selection and environment
construction on that same result.

On Linux, ask `Resolve` for the fields the caller needs. Boot can require
only IDs while creating an account. A launch that also sets HOME and USER
needs the full identity. An unresolved required field is an error. In
particular, never infer a primary GID from a UID or let an unrelated image
account supply defaults for a conflicting identity. Numeric groups take
precedence over names. Resolve supplementary groups at launch.

macOS and Windows run execs as the agent's one account. Refuse requests to
switch accounts or set POSIX identity fields. On macOS the agent can drop
privileges after boot. Look up the current UID again rather than relying
on a cached root identity. Boot's account-management commands need to see
their own writes through NSS and serve a different purpose from exec
resolution.

Use `FixedDatabase` with `t.Cleanup` for deterministic account tests,
including unequal UID and GID. `FixedEffectiveIDs` covers an image user
without a passwd entry. Keep the fixtures independent of the testing
package so importing runuser adds no test flags to binaries.
