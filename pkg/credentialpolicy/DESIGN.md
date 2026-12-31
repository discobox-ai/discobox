# Credential policies

The CLI resolves files for a binding a person writes. The server resolves
documents carried by a sandbox's approval request. Both produce a snapshot
of concrete [routes](../secretroute/DESIGN.md). Editing a file later cannot
change an existing grant.

[References](policy.go) attaches each argument to the preceding file.
Independently expanded policies contribute alternatives to one allow list.
Restrictions imposed by the secret and parent delegation remain separate.

Only path placeholders expand. Arguments supply literal segment text so a
value cannot introduce another path, wildcard or expression. Reject empty
route lists because a binding with no routes could inherit broader access.
The [editor schema](../../cli/credential-policy.schema.json) cannot check
the final expanded paths.
