# Harness capture protocol

This package owns the versioned harness export, immutable candidate, redacted
preview, and acknowledged handoff contracts (ADR 26-10-26-573). It has no IO.
Definitions originate in registered bundle metadata.

It also owns the route a harness bundle declares (`Route`, a
`secretroute.Route`): for a secret the image declares (`harness.Secret.Routes`)
and for the secret a save-back provider writes alike. A bundle built before
routes named host patterns declares `{host, path}`; that shape reads through
`secretroute.FromLegacy` (h and `*.h`, p and below) until the bundle is
rebuilt. One with a judge's `use` or a `blocked` is refused, since routes only
allow (ADR 26-12-08-015). A legacy route
`FromLegacy` cannot convert is refused, so the bundle does not load — failing
closed its own way — where the server's stored routes and the pool's old file,
which must still be read, go through `secretroute.FromLegacyList`. A sandbox export cannot
extend the provider set, refresh endpoint, settings exclusions, or credential paths.

Validate before accepting a candidate or exposing its files as a preview.
`FileChange.Previous` is the control plane's, set on a preview from its stored
config; a candidate carrying one is invalid. So is
`CredentialPreview.BindingTTLSeconds`, how long a save keeps the login bound:
the control plane drops what a sandbox sends and sets it on a pending preview.
Credential objects and exporter output are private; never log them. Public
candidate IDs are random, never hashes of credential material. Delivery baselines
and reconsideration revisions describe their respective snapshots. Save applies
the chosen patch to current rows without comparing those revisions (ADR
26-11-04-538); delivery baselines still identify what the sandbox received.

Settings preserve arbitrary structured preferences but reject manifest-declared
credential and local paths. The exporter applies those same exclusions before
returning files; server validation is independent of the sandbox. Exclusions
match object path segments (`*` one, `**` any depth). Legacy scalar-allowlist
definitions require a metadata refresh rather than silently dropping protection.
Credential documents permit only registered metadata leaves and exact JSON
secret references (`{"$secret":"ENV_NAME"}`). Only declared credential files
resolve those objects; ordinary settings are literal, including template-like
strings. Missing or unregistered bindings fail without writing empty tokens. Provider OAuth metadata
is authoritative; captured metadata cannot redirect a refresh request.

Literal settings and explicit credential references follow [ADR 26-10-30-457](../../docs/adr/26-10-30-457-harness-settings-are-literal-and-credentials-use-json-bindings.md).

Provider `typeRoutes` selects registered policy for the delivered credential
type; otherwise `routes` applies. `manualRoutes` explains an explicit refusal
to automatically capture an endpoint-specific credential. These are trusted
manifest metadata, never supplied by a candidate.

A provider has no sign-in here: a client signs in from the harness's
`harness.providers` (`harness.Provider`, see [harness](../../harness/DESIGN.md#providers)),
which the pool is never sent. A save-back `signIn` an older bundle declares is
not decoded.

`InstallableCredential` is the credential document a box installs: it leaves
out each entry for a variable that has no sentinel or that a sign-in holds or
displaces, and returns nothing when no entry is left. `MergeCredential` writes
what is left over the file already there, key by key at the top level, so the
entry a sign-in's launcher wrote stays.

A credential entry is one login in a credential document.
`WithoutCredentialEntries` removes every whole entry that references a given
variable and keeps every other field. An entry is the subtree up to the first
`*` in the field pattern that matches the reference, such as one of omp's
`credentials` or one provider's object in pi's `auth.json`. When no pattern
with a `*` matches, the entry is the reference's top-level key, such as
Codex's `tokens` or a lone `primaryApiKey`. Removing one field of a login
would leave a broken login, or a login mixed from two accounts. Sign-out runs
`WithoutCredentialEntries` on a config's saved documents (ADR 26-12-15-359
§2).
