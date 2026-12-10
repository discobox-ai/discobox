# 26-12-10-417 — The expected Windows signer subject is optional, and warns until it is set

- **Status**: Accepted
- **Date**: 2026-12-10
- Accepted with the PR that closes [#2358](https://github.com/discobox-ai/discobox/issues/2358)
- **Issue**: [#2358](https://github.com/discobox-ai/discobox/issues/2358)
- **Supersedes**: [26-11-24-185](26-11-24-185-every-published-windows-executable-is-authenticode-signed-with-azure-trusted-signing-as-it-is-built.md)
  in part: §5's "one signed by another subject fails the release", for a
  release with no expected subject configured, and the rule that the subject
  is one of an all-or-nothing set with the endpoint, account and profile. The
  rest of §5 stands: a signed release's Windows executables must carry a
  valid, timestamped signature, and a configured subject is still matched.

## Context

185 signs a release's Windows executables with Azure Trusted Signing and has
`release:verify` check each one's signature, timestamp and signer subject.
The subject, the Trusted Signing profile's validated name, is a repository
variable (185 §5, amended), and the build treated endpoint, account, profile
and subject as one all-or-nothing set: a partial set fails the build.

The owner created the signing configuration as repository variables named
`AZURE_CLIENT_ID`, `AZURE_TENANT_ID`, `AZURE_SUBSCRIPTION_ID`,
`AZURE_SIGNING_ENDPOINT`, `AZURE_SIGNING_ACCOUNT` and `AZURE_SIGNING_PROFILE`,
where the workflows read a `WINDOWS_SIGNING_` prefix, so every release skipped
signing. The build now reads the `AZURE_` names, a rename that decides
nothing. But there is no subject among them: the CN Trusted Signing puts on
the certificate is easiest to learn from the first file it signs.

The owner, 2026-12-10, choosing between creating the subject variable first
and letting an unset subject pass: "Optional subject".

## Decision

- Signing is configured by the endpoint, account and profile, all or none,
  as before. The subject is not part of that set.
- With a subject configured, `release:verify` checks it as 185 §5 says: a
  file signed by another subject fails the release.
- Without one, `release:verify` still requires every Windows executable of a
  signed release to carry a valid signature chained to the committed
  code-signing root, and a timestamp. It doesn't match the signer's subject:
  it prints it, for each file, in an "Unchecked Windows signer" warning on the
  run, for the owner to set as `AZURE_SIGNING_SUBJECT`.

## Consequences

- The first signed release can go out before anyone knows the exact CN, and
  says which CN to pin.
- Until `AZURE_SIGNING_SUBJECT` is set, a release signed by the right root
  under another subject (a profile swapped in the same Trusted Signing
  account) passes `release:verify` with a warning instead of failing. The
  identity that signs can sign with one profile only (185 §1), so this is a
  check on the configuration, not on who can sign.
- The warning is the release skill's cue to give the owner the CN, and it
  prints the value to set, without the `CN=` prefix the check adds.
- The downgrade is not limited to the first run: a subject that goes missing
  later (deleted, or renamed as the signing variables once were) turns a
  failed check into a warning, not a failed release.

## Revisit

Once `AZURE_SIGNING_SUBJECT` is set and a release has passed its check, the
reason for this ADR is gone: make the subject required again, part of the
all-or-nothing signing configuration, so a lost subject fails the release as
185 §5 first said. That is a superseding ADR, not an edit of this one.

## Rejected alternatives

**Keep the subject required, and have the owner create it first.** It keeps
185 §5 whole, but the first signed release then waits on a value the owner
reads off a certificate Trusted Signing hasn't issued to them yet, or fails
on a guess. The owner chose not to wait.
