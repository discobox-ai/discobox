# Credential routes

- Require a positive route in every required list for every reading of a
  request path and each credential placement. Evaluate each live grant as
  a whole and preserve its expiry.
- Require all effective methods, including supported overrides. An
  unreadable body that may carry an override cannot satisfy a method
  constraint. Check every GraphQL operation and root field and every MCP
  call under a protocol-scoped route.
- Require explicit body and WebSocket placements. Keep header and body or
  message authorization distinct when matching and proving containment.
- Reject retired markers at ingress. In stored policy, any active block or
  retired judge makes its required list refuse all requests. Keep lists
  and the distinction between an explicit refusal and binding inheritance.
- Keep request-derived diagnostics bounded and terminal-safe. Audit retains
  refusal outcomes and historic explanations.

- Preserve the containment budgets for route count, formatted bytes,
  patterns and weighted pair comparisons. An identical normalized list
  can skip pair comparisons. Keep method and path breadth derived from
  actual matching, including `AnyPath` and `HostWide`.
- Compare the original WebSocket message conditions before swapping any
  sentinel. Keep JSON scalars exact and avoid allocating each pointer
  until a place is compared.
- Exercise positive grants across case-folded paths, encoded separators,
  dot segments, and servlet path parameters. Keep numeric and trailing-dot
  host normalization consistent between route checks and proxy dialing.
- Verify that legacy lists with only allow routes preserve their host and
  path coverage. A blocked or judged route must narrow its entire list.
