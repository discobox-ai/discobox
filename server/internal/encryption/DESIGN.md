# Stored value encryption

[Field](encryption.go) identifies a value by scope, purpose and resource ID.
The project or server scope selects the envelope data key. Purpose and ID
bind the value to its location. Moving bytes to another field or project
requires opening and sealing under the destination identity.

Create a scope's first key with `Ensure` outside a transaction that might
roll back. Otherwise a cached key can survive the loss of its database row.
A nil keyring stores plaintext and cannot open sealed values.

[Provider setup](providers.go) chooses the active wrapping provider.
Previous providers and retired keys support reading old values during
rotation. Keep legacy local keys available until older ciphertext has been
converted. Close the keyring to stop credential maintenance.

A new sealed column needs a field constructor and registration with the
[store](../store/encryption.go) for startup conversion and verification.
The pool token issuer, SSH host and iroh identity own their separate
`server_state` checks. Cover all three during offline migration.
