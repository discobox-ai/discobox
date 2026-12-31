# Command review

- Test a changed console mutation while an older listing is in flight.
  Mark the box with `changedBox` and retain delete marks until a fresh read
  confirms absence. Give test data sources `t.Context()` so followers stop
  before another test reuses the port.
- Check both one-server and registered-server paths, including a secondary
  server returning an unfamiliar schema. A forwarded 404 can come from
  several versions of server, pool and sandbox agents.
- For [local API changes](api_serve_test.go), test hostile Host and Origin,
  escaped path segments, caller authorization and existing socket paths.
- Round-trip new project event fields through `sandboxEventData` and JSON
  output. Exercise stalled and slowly advancing streams separately.
- Check how a grant affects existing bindings, additions and delegation.
  Show resolved scope beside requester-controlled descriptions. Keep
  historical consent readable after deletion.
- Bound expanded audit output as well as input. Extend
  `TestIndentedSizeIsAnUpperBound` for layout changes, including whitespace
  after the final token. Preserve truncation and missing-pool indicators.
