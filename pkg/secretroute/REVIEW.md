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
- Exercise positive grants across encoded separators and servlet path
  parameters, and refusals across case, dot segments and trailing `/` under
  a route that names a path. Keep numeric and trailing-dot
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
  carry a credential out of `/public/**` (#1537, #1608).
- Refuse, under a route that names a path, a path an upstream may read in a
  way `RequestPaths` does not (`pathAmbiguity`, ADR 26-12-12-118); never add
  a step that models such a conversion: every model of one had a variant it
  missed. A new normalization of ASCII is another of `pathSteps`, with a
  case in `TestRequestPaths`; anything else is a refusal in `pathAmbiguity`.
  Either gets a refused request in
  `TestDecideHoldsUpstreamNormalizationsToAnOpenPath`.
- Keep `pathAmbiguity` an allowlist of bytes (`pathByte`), not a list of
  bytes known to matter: a decoded `?` or `#` was missed by a list of
  separators, and a server re-reading the decoded path as a URL ends it
  there.
- Keep `PathMayMatch` lenient: it is for a meter (`pkg/modelusage`), where
  a request missed is tokens hidden, so every narrowing of `Decide`'s path
  reading widens what a meter built on `Decide` misses. A meter built on
  `Decide` left `/V1/messages` and `/v1/../v1/messages` uncounted. Never
  use `PathMayMatch` to decide whether a credential is sent.
- Keep `normalizePath` and `pathMatches` agreeing: a pattern the parser
  accepts must be one some request can match. Stripping a pattern's
  trailing `/` made `/v1/users/` refuse the requests it was written for,
  and a literal `pathAmbiguity` refuses (`café`) matched nothing. Refuse
  such a literal in `normalizePath`, through `pathAmbiguity` itself.
- Take the steps in every order, to a fixed point; never in one fixed
  order. One step makes what another reads (a second decoding turns
  `%253B` into a `;`), and one moves where another cuts: with decodings
  before rewrites, a `;` parameter dropped before `%2F` became a `/` was
  never read.
- Check ambiguity on every reading, before dot segments are resolved: a
  dot segment or a byte outside ASCII a second decoding makes
  (`%252e%252e`, `%25C0`) is as ambiguous as one sent.
- A decoding step writes what an upstream decodes an escape to; it never
  leaves an escape it reads as text. `percentUDecoded` left a `%u`
  surrogate as ASCII, so a pair IIS decodes to U+1D41F, which NFKC folds to
  the `f` ending a `%2f`, escaped the outside-ASCII refusal. A pair
  decodes to its character, any other surrogate to U+FFFD.
- A route whose protocol block matches on the path counts as naming a path,
  whatever its `Paths` say. A Git route with no paths, or with `/**`,
  skipped the refusal of an ambiguous path, so
  `/api/v4/user%3F/info/refs?service=git-upload-pack` carried its
  credential to a forge's API. Hold such a route to the refusal.
- Match a segment's other trailing dots and spaces exactly; never read
  them away. A reading that dropped them held every route to it, so a
  route naming `zones/example.org./**` refused every request under it.
- Bound what a sandbox-written path costs per decision, in its length
  (`pathLimit`) and its readings' bytes (`readingBytes`): every ambiguity
  adds readings, and the proxy decides once for each sentinel and each
  WebSocket message. `TestRequestPathsAreBounded` pins both.
- When a route's description or error says which blocks it cannot carry,
  write "no other block" rather than listing them. A list goes stale when
  the next block lands: the Git block's descriptions in both OpenAPI
  documents listed GraphQL, MCP, body and WebSocket, and missed SSH when
  SSH routes merged beside it.
