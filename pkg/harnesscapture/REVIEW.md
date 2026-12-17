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
  sent, as `ForBox` does for a provider's sign-in and OAuth client secret.
  A field missed here fails every box create on the harness that declares
  it. This has happened twice: #1458's first draft did it for `signIn`, and
  #744's first draft for `oauth.clientSecret`.

- `oauth.clientSecret` holds only a public value, one the vendor ships in its
  distributed client, as Google does in `agy`. It is bundle metadata: it is in
  the image's labels, and the capture-metadata step installs `image.json` in
  every box, where the agent can read it. Keeping it out of the pool protocol
  (`ForBox`) keeps it from old pool agents, not from boxes. A confidential
  client secret must never be declared here.
