# Harness credential documents

This package owns a harness's credential documents: the files a bundle
declares in `harness.credentialFiles` and `harness.credentialSettings`
(`Declaration`), whose `{"$secret":"ENV_NAME"}` leaves a box resolves to the
sentinels it was delivered. It has no IO. The declaration originates in
registered bundle metadata and reaches a box through the pool's
`ResolvedHarnessConfig`. Nothing reads a harness's files out of a box (ADR
26-12-18-506).

Credential documents permit only registered metadata leaves and exact JSON
secret references. Only declared credential files resolve those objects.
Ordinary settings are literal, including template-like strings. Missing or
unregistered bindings fail without writing empty tokens. Literal settings and
explicit credential references follow
[ADR 26-10-30-457](../../docs/adr/26-10-30-457-harness-settings-are-literal-and-credentials-use-json-bindings.md).
A credential document carries sentinels, never a credential's value, and is
still never logged.

A provider and its sign-in are the harness's `harness.providers`
(`harness.Provider`, see [harness](../../harness/DESIGN.md#providers)), which
the pool is never sent.

`InstallableCredential` is the credential document a box installs: it leaves
out each entry for a variable that has no sentinel or that a sign-in holds or
displaces, and returns nothing when no entry is left. `MergeCredential` writes
what is left over the file already there, key by key at the top level, so the
entry a sign-in's launcher wrote stays.

A credential entry is one login in a credential document. An entry is the
subtree up to the first `*` in the field pattern that matches the reference,
such as one of omp's `credentials` or one provider's object in pi's
`auth.json`. When no pattern with a `*` matches, the entry is the reference's
top-level key, such as Codex's `tokens` or a lone `primaryApiKey`. Removing
or repairing one field of a login would leave a broken login, or a login mixed
from two accounts, so every reader works on whole entries:

- `WithoutCredentialEntries` removes every whole entry that references a
  given variable and keeps every other field.
- `CredentialEntries` lists a document's entries, each with its reference
  leaves and the variable each names. The sandbox agent's restore loop
  repairs an entry by these.
- `SecretValues` lists the values at a file's `secret` leaves, wherever the
  schema's patterns put them. The restore loop reads them to tell a
  delivered sentinel from a login made in the box.
