# 26-12-03-730 — A bound credential carries its scopes and plan into the sandbox beside its sentinel

- **Status**: Accepted
- **Date**: 2026-12-03
- **Issue**: #1587

Accepted by the owner on #1587, 2026-12-03 ("Do both in this PR"; "if ADR is
needed include it in the PR as approved").

## Context

Claude Code reads its subscription login from `~/.claude/.credentials.json`.
`CLAUDE_CODE_OAUTH_TOKEN` is `delivery: file` (`harness.SecretDeliveryFile`),
so its variable is never exported, and until now only a credential document
in the harness config wrote that file. A `token` secret bound to the harness
by hand (a `claude setup-token` token) had no document, so Claude Code found
no login and answered `Not logged in`.

The claude-code launcher's `init` already installs the API key's sentinel into
`.claude.json` from the agent's sentinel context. The same can write the OAuth
file. But Claude Code accepts a file-read OAuth token for inference only when
the file names its `scopes`. A file with no scopes is `Not logged in`
(observed with Claude Code 2.1.334 and 2.1.335). And a token's scopes are a
property of that credential: a setup token has exactly `user:inference`, and
a `/login` blob bound by hand may carry `user:profile` too, which Remote
Control needs.

A secret already records `scopes` and `subscriptionType` in its sealed value
(`model.SecretValue`, captured at `/login` or given to `secret create
--scope/--subscription-type`). None of it reached a sandbox: the sandbox gets
only a flat variable → sentinel map (`/run/discobox/secrets/secrets.json`).

## Decision

1. **The control plane sends each bound variable's scopes and plan beside its
   sentinel.** Delivering a sandbox's secrets (create, and every sentinel push)
   also sends `secretMetadata`: variable → `{scopes, subscriptionType}`, read
   from the bound secret's value. A variable whose secret records neither is
   absent. Raw bindings are never included. Neither field is a credential
   (`model.SecretOAuth`).
2. **The pool carries it in the runtime-config document**, as
   `RuntimeConfig.SecretMetadata`, only to a sandbox whose status advertised
   `secretMetadata`, because an older agent refuses a whole document over a
   field it does not know. It is the same gate as `rawSecrets`
   (ADR 26-10-27-840). The pool keeps what it was sent in its own per-sandbox
   record, so the field arrives in the next revision once the sandbox
   advertises it.
3. **The sandbox agent writes it beside `secrets.json`** as
   `/run/discobox/secrets/metadata.json` (root, 0600), and publishes it to the
   harness user in the sentinel context (`harness-sentinels.json`) as
   `metadata`, next to `sentinels`.
4. **Claude Code's `init` writes the OAuth file from it.** When
   `CLAUDE_CODE_OAUTH_TOKEN` has a sentinel and `.claude/.credentials.json` is
   absent, holds a known old alias, or is the file `init` itself last wrote,
   unchanged since, `init` writes `credentialsFile()` with the sentinel as
   `accessToken`, the binding's recorded `scopes` (or `["user:inference"]`, a
   setup token's fixed scope, when none are recorded), and its
   `subscriptionType` when recorded. A delivered document, or a newer local
   login, is kept.

## Rejected

- **Always `user:inference`, nothing delivered.** It logs a setup token in,
  but it understates a `/login` token bound by hand, which then cannot use
  Remote Control. The owner asked for the credential to supply its own
  scopes.
- **Carry the metadata inside `secrets.json`.** That file is a flat variable →
  sentinel map that several readers parse as such: the agent's exec
  environment, the credentials broker and the capture manager. Changing its
  shape changes all of them for a field only the launcher reads.
- **Put it in the static `sandbox.json`.** A secret's value, and so its
  scopes, changes on rotation or a new login without the sandbox's static
  config changing. That is the same reason the secret environment is
  delivered separately (ADR 0012 §3).
- **Have the server render a credential document into the harness files for a
  bare binding.** Then the agent's installer and restore loop (ADR 0059) would
  own it. But a binding is not part of the harness config. The owner chose to
  keep the launcher's `init` as the writer, as it already is for the API key.

## Consequences

- A freshly created sandbox's first launch may run before its status has been
  polled, and so before `secretMetadata` arrives. That launch gets
  `user:inference`, and a later one re-renders `init`'s own unchanged file
  with what was recorded.
- `init`'s file is not a delivered document, so the agent's restore loop
  (ADR 0059) does not repair it after a 401. `init` re-renders it on the next
  launch only when it is still the file `init` wrote.
- `.config/discobox/claude-code-credentials.sha256` records the digest of
  the file `init` last wrote. It holds no credential.
- `init` cannot see whether the installer skipped a declared document, for
  example while capture is failed. If it did, or if a document is bound later
  under an unchanged sentinel, `init`'s file stays in its place. The installer
  skips a file that exists, and the restore loop sees the sentinel already
  present. A document bound later under a new sentinel replaces it only if
  the agent's restore loop rewrites the file, which no longer holds that
  sentinel, before the next launch. If the launch comes first, `init` writes
  its own file under the new sentinel, and the document stays shadowed.
