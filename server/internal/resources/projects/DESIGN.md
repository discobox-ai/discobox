# Projects

A project is the membership and ownership boundary for pools, sandboxes
and configuration. Its ID is stable. A display name is unique per owner.
The operator's `default` alias tracks the default flag and requires
membership in the selected project. [Moving it](service.go) also reapplies
configuration-managed providers and gateways in the same transaction.

[Membership changes](members.go) preserve an administrator and the
operator's default-project membership under the project lock. Changes affect
existing access and pool destinations, so recheck held requests and mark
sandbox policies.

## Creation and copy

Create resolves and authorizes a [copy plan](copy.go) before inserting the
project. The creator becomes an administrator. Every project gets built-ins.
People can copy harnesses and bound secrets from projects they administer.
Their provider copies come from operator-selected defaults. Failures copying
those defaults are reported as warnings without disclosing endpoint details.

An operator can also copy providers and pools. Create providers before pools
and remap dependencies, including parent harnesses before variants. A disabled
provider cannot receive new pools. Pool creation schedules external work, so
it runs last and failures can leave a partially populated project.

Re-seal copied secrets under new IDs, sharing one copy among dependent
bindings. Exclude client sign-ins. Duplicating a rotating refresh token
would make each copy invalidate the other.
