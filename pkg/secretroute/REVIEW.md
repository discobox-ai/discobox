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
- Keep `parseAllocates` measuring the least of several runs, each after a
  collection and an unmeasured warm-up parse. Keep the allocation tests
  and their subtests serial, and make every test in this package stop
  the goroutines it starts. `parseAllocates` reads the whole process's
  `TotalAlloc`. Anything else that allocates during the measurement counts
  toward the parse and now and then fails its budget: a parallel test, a
  goroutine left running, a `sync.Pool` refilled after the collection
  (#1772), or a thread the runtime starts when `ReadMemStats` restarts the
  world (#2423).
- Hold a request to every way an upstream may read its path
  (`RequestPaths`). Each base reading (decoded, `%2F` kept, `;` parameters
  cut) is read again through every combination of the steps that decode
  (`pathDecodings`: a second decoding, overlong UTF-8, `\` as a separator)
  and then the steps that drop text (`pathRewrites`: `;` parameters, a NUL
  cut, a segment of dots and spaces as Windows reads it). Reading only the literal path let
  `/public/..%5Cadmin` carry a credential out of `/public/**` (#1537,
  #1608). A new normalization becomes another step of its kind, with a case
  in `TestRequestPathsResolveDotSegments` and a refused request
  in `TestDecideRequiresEveryPathReading`.
- Run every text-dropping step after every decoding step, in every
  combination. A second decoding turns `%253B` into `;` and `%2500` into a
  NUL; a cut first hides what follows it.
- Match a segment's other trailing dots and spaces exactly; never read
  them away. A reading that dropped them held every route to it, so a
  route naming `zones/example.org./**` refused every request under it.
  Only a segment of dots and spaces alone is read (`dotSegmentsTrimmed`),
  since it changes how dot segments resolve.
- Bound what a sandbox-written path costs, and read it once per decision.
  The proxy's intercepted HTTPS reader has no head limit, so past
  `pathLimit` (16 KiB of escaped path) a request has no readings and
  carries no credential. `matcher.paths` holds the readings for every
  grant, list and use of one call, `decide` splits one reading at a time,
  `RequestPaths` dedups through sets, and each step returns its input
  unchanged without allocating when it has nothing to read. `BodyPlaces`
  and `WebSocketCandidate` match the decoded path alone, since `Decide`
  holds what they find to every reading. `TestRequestPathsAreBounded`
  pins the limit and the count.
