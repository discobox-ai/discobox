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

A provider's `signIn` is the public half of its grant: how a client outside
any box starts the login (`SignIn`, ADR 26-11-19-641 §2), as one of three
fixed protocols (`pkce-paste`, `device-code`, `codex-device-code`). It is
independent of `oauth`, which is renewal: a token provider may declare
sign-in alone, and one declaring both must name the same client ID and token
URL. Sign-in confers nothing on the server (no refresh, capture or route), and
`Validate` checks format only: bounded text, the fields its flow uses and no
others, and absolute HTTPS URLs without user information or a fragment
(`ValidatePublicURL`). Approving a destination is the client's trust policy,
never the bundle's.
A box and its pool are sent the definition `ForBox`: no provider's sign-in
and no OAuth client secret. The pool API has no field for either. Nothing in
a box signs in from sign-in, and only the control plane renews a login, so
only it spends a client secret. That is not confidentiality: the secret is
bundle metadata, public in the image and in every box that provisions it.
