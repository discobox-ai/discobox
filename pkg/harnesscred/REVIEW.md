# Harness credential documents review notes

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

- Anything added to `Declaration` reaches the pool: the server sends a box's
  `credentialFiles` and `credentialSettings` in the pool API's
  `ResolvedHarnessConfig` (`pool-agent/api/openapi/pool.yaml`), whose schema
  refuses a field it does not know, in every pool agent already released.
  Either add the field to `pool.yaml` and keep it from pools that predate it,
  or declare it outside `Declaration`, as `harness.providers` is. A field
  missed here fails every box create on the harness that declares it (#1458's
  first draft did, for `signIn`).

- A reader of a credential document works on whole entries (see
  `DESIGN.md`). A change that writes, removes or repairs a single leaf of a
  login can leave a login mixed from two accounts.
