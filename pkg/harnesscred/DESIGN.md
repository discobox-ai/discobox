# Harness credential documents

This package owns a harness's credential documents. A credential document is
a file the bundle declares in `harness.credentialFiles` and
`harness.credentialSettings` (`Declaration`). A box resolves each
`{"$secret":"ENV_NAME"}` leaf in such a file to the sentinel the box was
delivered for that variable. The package does no IO. The declaration comes
from the bundle's registered metadata and reaches a box in the pool's
`ResolvedHarnessConfig`. Nothing reads a harness's files out of a box (ADR
26-12-18-506).

A credential document may hold only registered metadata leaves and exact JSON
secret references. Secret references resolve only in a declared credential
file. Ordinary settings are literal, even a string that looks like a template.
A missing or unregistered binding fails, and nothing writes an empty token in
its place.
[ADR 26-10-30-457](../../docs/adr/26-10-30-457-harness-settings-are-literal-and-credentials-use-json-bindings.md)
decides that settings are literal and that credentials use explicit
references. A credential document holds sentinels, never a credential's value.
A credential document is still never logged.

A harness declares its providers and their sign-ins in `harness.providers`
(`harness.Provider`, see [harness](../../harness/DESIGN.md#providers)). The
pool is never sent `harness.providers`.

`InstallableCredential` returns the credential document a box installs. It
leaves out each entry for a variable that has no sentinel, and each entry for
a variable that a sign-in holds or displaces. It returns nothing when no entry
is left. `Restore` writes the remaining entries into the file already in the
box, so the entry that a sign-in's launcher wrote stays.

A credential entry is one login in a credential document. Each document has a
schema, its `credentialSettings` entry, whose field patterns name the
document's leaves, with `*` standing for any one path segment. An entry is the
subtree up to the first `*` in the field pattern that matches the reference,
such as one of omp's `credentials` or one provider's object in pi's
`auth.json`. When no pattern with a `*` matches, the entry is the reference's
top-level key, such as Codex's `tokens` or a lone `primaryApiKey`. Removing or
repairing one field of a login would leave a broken login, or a login mixed
from two accounts. So every reader of a credential document works on whole
entries:

- `WithoutCredentialEntries` removes every whole entry that references a
  given variable and keeps every other field.
- `CredentialEntries` lists a document's entries, each with its reference
  leaves and the variable each leaf names. `Restore` repairs an entry by
  this list.
- `Restore` returns what a credential document should hold in place of what a
  box holds, given what it is delivered: keep, write, or remove. The sandbox
  agent's install and restore loop both use it (ADR 26-12-23-117 §1). An entry
  that is an element of a list is written with its whole list.
- A `Declaration` also names the bundle's `credentialRestoreCommand`, and each
  setting's `competing` and `derived` fields. A command needs a credential file beside it,
  because a layer's declaration replaces the one beneath it only when it names
  a credential document.
