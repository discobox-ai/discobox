# Authorization review

- Avoid authorization by exclusion. Allowlist the fields a sandbox may
  update so a newly added field stays out of reach by default.
- Add every new project route to `PersonRoutes`. Check method, escaped path,
  trailing slash and `default` rewriting through the middleware. Resource
  access must match the ID the router ultimately dispatches.
- Update `poolRuntimeActions` with the exact action and suffix shape. Run
  `TestEveryPoolRouteInTheContractIsAllowlisted`. Preserve carrier connection
  tagging through listener wrappers. Exercise the real hub with
  `TestAPoolsControlPlaneStreamReachesOnlyThatPoolsRoutes`.
- Require exact sandbox ID and recorded creator for workload access. Keep
  issuer and trust decisions on current reads even when signing keys are
  cached. Exercise [JWKS parsing](oidc_keys_test.go) with real key documents.
- Keep project data and provider errors out of public health output.
  Apply failure-text and private-field redaction to events as well as DTOs.
- Separate a person's own choices from internal updates made on their request
  with `model.AsServerWork`. Check expiry, role downgrade and issuer removal
  on [open requests](person_holds_test.go).
