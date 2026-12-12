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
  (`RequestPaths`). Reading only the literal path let `/public/..%5Cadmin`
  carry a credential out of `/public/**` (#1537, #1608). A new
  normalization becomes another of `pathSteps`, with a case in
  `TestRequestPathsResolveDotSegments` and a refused request in
  `TestDecideHoldsUpstreamNormalizationsToAnOpenPath`.
- Take the steps in every order, to a fixed point; never in one fixed
  order. One step makes what another reads (a second decoding turns
  `%2500` into a NUL), and one moves where another cuts: with decodings
  before rewrites, a `;` parameter dropped before `%5C` became a `/` was
  never read, and `/public/a%3B%5Cb/..%5C..%5Cadmin` left `/public/**`.
- Resolving dot segments is a step like the others, and each base reading
  is read both as sent and resolved. Resolving them only at the end missed
  a proxy in front that resolves them before the upstream reads `\` or
  `%2F`: `/public/a%5Cb/../..%5Cadmin` left `/public/**`.
- When a step models a conversion, read everything it maps that can move
  a path, for every variant of it (each code page, each continuation-bit
  check), not only the characters that look like they matter. A character
  that finishes an escape (`％２ｆ`, `%²f`) or becomes a space (`.. ` is
  `..`) moves a path as surely as a separator. Read a look-alike only where
  it can move the path: read everywhere, `é` as `e` would refuse a route
  naming `/docs/café`. A half-read family was the finding most often
  repeated in review.
- Take best-fit mappings from Microsoft's published tables
  (`go tool task generate:bestfit` writes `bestfit.go`), never from a
  hand-picked list: a hand-picked list missed `´` (`/` under cp1253) and
  `٪`. Add a character the tables leave out to `bestFitObserved`, with
  where it was seen, if it becomes a separator, dot, `;`, `%` or space; one
  that becomes a hex digit or `u` is read by `escapeASCII`, its
  compatibility decomposition.
- When `bestFitASCII` relies on something about the tables, make
  `discobox-bestfit` refuse a table without it. Its two readings are each a
  real code page's only because the generator splits the code pages that
  disagree into two consistent groups (`orderChoices`); sorted by value,
  one code page could take the first choice of one character and the
  second of another, and neither reading would be its.
- Match a segment's other trailing dots and spaces exactly; never read
  them away. A reading that dropped them held every route to it, so a
  route naming `zones/example.org./**` refused every request under it.
- Bound what a sandbox-written path costs per decision, in its length
  (`pathLimit`) and its readings' bytes (`readingBytes`): every ambiguity
  adds readings, and the proxy decides once for each sentinel and each
  WebSocket message. `TestRequestPathsAreBounded` pins both.
