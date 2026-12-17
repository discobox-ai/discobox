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
- **A sign-in's destination is read only from the config's snapshot, at the moment it is stored.** The token URL, client ID, encoding and routes are sealed into the secret by `SignInHarnessConfig` from `HarnessConfig.Providers`; nothing in the request names one, and no later writer replaces them: a re-snapshot only narrows its routes (`syncConfiguredSecretRoutes`). Why: the refresh token goes wherever the stored token URL says, for as long as the sign-in lasts (ADR 26-12-15-359 §6). A field added to `HarnessSignInBody` that names a destination, or a refresh that rewrites one, breaks the first security invariant of #2408.
- **A writer that binds a credential on a config, or deletes or copies a config's secrets, decides what it does with a sign-in.** Save-back refuses a variable one covers (`SignInCovers`), reset and delete sign out, and a project copy leaves sign-ins behind. Why: a sign-in is never in `ConfiguredSecretIDs`, so a path that only walks that list skips it, and one that rebinds a variable replaces it silently.
- **Every path that ends a sign-in removes the saved credential entries that reference its variable.** Sign-out, the sign-out of another sign-in of the same group, and reset all go through `signOutTx`; a project copy, which leaves the sign-in behind, strips them in `copyHarnessConfig`. Why: a document that references a variable nothing binds fails the harness install in every new box (`harnesscapture` resolve: "credential binding has no sentinel"); a group sign-out that skipped the removal did exactly that (#2408 review).
- **A sign-in is judged at every variable it is delivered at on its config, never at one picked from its bindings.** `signInVariables` returns each, and its provider's only when none delivers it. Why: picking the first binding (ordered by variable) let save-back replace a sign-in bound at a second variable, and sign-out strip entries for the wrong one (#2600 merge score); always adding the provider's variable after a rename refused save-back at, and stripped entries for, a variable a person's own binding held.
