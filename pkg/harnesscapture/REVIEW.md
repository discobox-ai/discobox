# Harness Capture Review Notes

- Check a legacy recognizer (`UpgradeLegacyJSON`'s seed and suffix lists)
  against every template any supported release left in a database, not the
  newest one: what each tag's `harness/*/image.json` declared, and what its
  configure scripts and data migrations wrote into `configured_files` and
  `save_back` (Codex trust stanzas, `{{ .secrets.X }}` fields). That is why
  `legacyCodexTrust` holds suffixes no image ever shipped; never drop one.
  An unrecognized template becomes literal text in the server's migration
  (`UpgradeLegacyJSONLeniently`, ADR 26-12-08-708), so a missed shipped
  template now breaks that harness's boxes quietly instead of every start
  (#553: only the v0.19 rc Claude Code seed was listed, so every v0.18 install
  refused to start).
  `testdata/shipped-templates.json` holds the images' templates, from the tags.

- Anything added to `Definition` reaches the pool: the server converts a
  box's save-back into the pool API's type (`poolruntime.Create`), whose
  schema refuses a field it does not know, in every pool agent already
  released. Either add the field to `pool-agent/api/openapi/pool.yaml` and
  keep it from pools that predate it, or leave it out of what the pool is
  sent, as `WithoutSignIn` does for a provider's sign-in. A field missed
  here fails every box create on the harness that declares it (#1458's
  first draft did, for `signIn`).
