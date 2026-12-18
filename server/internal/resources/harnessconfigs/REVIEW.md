# Harness Configs Review Notes

- **Every input a config's snapshot is composed from must move a digest a
  sandbox pins.** The snapshot is the platform layer and the harness bundle's
  labels (`resolveHarness`), and seeding's freshness check, the re-pin of
  stopped sandboxes and a container's rebuild key on `BundleDigest` and
  `ManifestDigest`. A platform-layer edit moves no bundle digest: only the
  composed manifest's digest carries it. An input that can change without
  moving either is a manifest edit that reaches no existing sandbox — the
  platform layer moved off the runnable image's digest once, and nothing
  failed. The same holds for every consumer that decides by a pin, not only
  the sandbox fingerprint: a consumer once matched on `BundleDigest` alone and
  kept a box composed on the old platform layer, the second time this mistake
  was made.
- **Tell a bundle from an image by `ReclaimLabel`, never by a manifest
  label.** A release from before bundles shipped runnable images carrying the
  manifest labels too, so a check that a bundle carries `10-platform` or
  `io.discobox.image.v1` admits one of them as a bundle. Every image built
  `FROM` `discobox-sandbox-base` inherits `ReclaimLabel`; a bundle is `FROM
  scratch` and carries none. The shared label has misled a check twice.

- Preview reads are observations: use `SandboxObserve`, never `SandboxAction`.
  The console polls them automatically, and a stale running listing can race
  a stop; an action would wake the box again.
- Compare settings without converting JSON numbers to float64. Adjacent large
  integers can collapse to one float, hiding a real change from the save offer.
- Refuse inheritance from a parent whose `FileOverrides` is nil until it has
  refreshed. Its legacy `Files` may still mix personal account files with the
  bundle baseline; copying them would leak personal state into another config.
- A writer that changes a binding on someone else's behalf (`removeStrandedBindingsTx` taking a stranded route) reads that binding with `store.LockSecretBinding` in its transaction and takes only what it means to from the row as it now stands. Why: `UpdateSecretBinding` writes every saved column, so writing back a copy listed earlier would undo a person's concurrent edit (delegate turned off, raw taken away, a shorter expiry), recorded as the harness's change (#1105 review).
- Look a hook's canonical name up by the provider the harness's wiring publishes as (`harness.ImageHooks.Provider`), never by the manifest's harness ID. Why: they differ (codex's ID is `codex`, its hooks publish as `codex-cli`), and keying by the ID stored every codex event with no canonical name. On a harness that also spells its events differently from Claude Code, that refuses `wait --until Stop` and every other canonical word it does publish (#1912 review).
- **A field added to a harness secret's declaration is carried at every copy,
  the equality in `sameSecretDeclarations` included.** A rejection rule is
  copied field by field from `harness.RejectionRule` to
  `model.HarnessSecretRejectionRule` (`rejectionScope`), compared there, and
  copied again into the resolve response, the pool agent's body and the
  proxy's rule; nothing fails when one copy drops a field. Leaving it out of
  the equality is the worst of them: a stored built-in at the same bundle
  digest is never rewritten, and keeps its old declaration for good. Add the
  field to the seed test that rewrites a built-in whose declarations moved.
- **A limit set on a saved login outlives its binding.** A limited binding
  lapses and is swept, so where a save writes, and for how long it binds, comes
  from `loginTarget`, not from what is bound. Write a login into an unbound
  secret only when nothing at all is bound to it: a person may have unbound it
  here and bound it elsewhere. Why: reading only the standing binding bound the
  login forever after a lapse, and reusing any unbound secret would have sent
  the new token to its other holders (#2539 review).
- **A rule on a person's stored value is held again where the value is delivered, not only where it is written.** A person's `EnvOverrides` are refused at a runtime variable or a declared credential's variable on write, and `EffectiveEnv` leaves such a name out at delivery. Why: the refresh that declares a credential, or the release that reserves a runtime variable, never rewrites the person's set, so a check on write alone delivers a plain value there later. Bindings learned this first (#1545, `store/effective_bindings.go`); the env layer's review found it again (#2408).
- **A write judges only the entries it adds or changes; an entry the stored set holds unchanged is accepted as it is.** `envOverridesFromAPI` skips the runtime and credential checks for a name whose stored value is the same, and `EffectiveEnv` keeps it out of every box. Why: the CLI sends a person's whole set back to change one name, so judging every entry turned a stored value that a later refresh made a credential's into a 400 on an unrelated `harness update -e` (PR #2569's merge score).
- **A sign-in's destination comes only from the config's snapshot, read when the sign-in is stored.** `SignInHarnessConfig` seals the token URL, client ID, encoding and routes into the secret from `HarnessConfig.Providers`. Nothing in the request names a destination, and no later writer replaces one. A re-snapshot only narrows the routes (`syncConfiguredSecretRoutes`). Why: the refresh token goes to the stored token URL for as long as the sign-in lasts (ADR 26-12-15-359 §6). A field added to `HarnessSignInBody` that names a destination, or a refresh that rewrites one, breaks the first security invariant of #2408.
- **A writer that binds a credential on a config, or deletes or copies a config's secrets, handles sign-ins explicitly.** Save-back refuses a variable a sign-in covers (`SignInCovers`). Reset and config deletion sign out. A project copy leaves sign-ins behind. Why: a sign-in is never in `ConfiguredSecretIDs`, so a path that walks only that list skips it, and a path that rebinds a variable replaces it without saying so.
- **Every path that ends a sign-in removes the saved credential entries that reference its variables.** Sign-out, a group sign-out and reset go through `signOutTx`. A project copy leaves the sign-in behind and removes the entries in `copyHarnessConfig`. Why: a document that references a variable nothing binds fails the harness install in every new box, with "credential binding has no sentinel" from `harnesscapture`. A group sign-out that skipped the removal caused exactly that (#2408 review).
- **A sign-in is checked at every variable its config bindings deliver it at, never at one binding picked from the list.** `signInVariables` returns each of those variables, and the provider's variable only when no binding delivers the sign-in. Why: checking only the first binding by variable name let save-back replace a sign-in bound at a second variable, and sign-out removed entries for the wrong variable (#2600 merge score). Adding the provider's variable every time was wrong too. After a rename, save-back was refused at a variable that a person's own binding held, and sign-out removed that person's entries.
- **A sign-in's claims never carry a credential.** `signInValue` refuses a claim that holds the key or a token, and `deliverableClaims` in the store drops one again before the secret metadata is written. Why: claims ride the secret metadata to the box in plain text, beside the sentinel that stands for the token, so a claim holding the token hands the box the credential the proxy keeps from it (#2408 review). A new claim, or a new path that writes metadata, keeps both checks.
