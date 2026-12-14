# 26-12-12-118 — A route naming a path matches only a path read one way

- **Status**: Proposed (would supersede how [26-10-02-924](26-10-02-924-a-secret-may-carry-routes-and-every-request-it-is-sent-in-must-fall-on-one.md) §3 reads a request's path: dot segments resolved, and case ignored)
- **Date**: 2026-12-12
- Decided by the owner, 2026-12-12: "security is very important we must do
  the most secure thing", and "when in doubt, take the most restrictive
  reading: refuse rather than guess". Implemented in #2379.
- **Issue**: #1608, and #2421, which this closes

## Context

ADR 26-10-02-924 §3 matches a route against the request's path "decoded
with its dot segments resolved", "without regard to case", and also with an
encoded `/` kept. #1608 found more ways upstreams read a path before routing
it: a second decoding, `\` as `/`, overlong UTF-8, a NUL cut, a segment of
dots and spaces as Windows reads it. Each was added as another reading
(`RequestPaths`), and a request had to match a route at every reading.

Five reviews of that PR in a row then found a conversion the readings did not
model, and each one carried a credential out of `/public/**`:

- dot segments resolved by a proxy in front, before the upstream reads `\`;
- Windows' best-fit conversion, then characters a hand-picked list missed;
- best fit read as one conversion of every code page at once, which no
  single code page makes (cp932 converts `¥` to `\` and keeps `／`);
- overlong UTF-8 read only as a decoder ignoring continuation bits reads it;
- dot segments left unresolved by an upstream routing on them (#2421), and a
  decoded `?` or `#` that a server re-reading the path as a URL ends it at.

Best fit differs under each code page, overlong UTF-8 under each decoder, and
the list of servers is open. A reading per variant multiplies the readings and
still leaves the next variant unread.

## Decision

A route that names a path matches only a request whose path every upstream
reads one way. A path is ambiguous when any of its readings, before dot
segments are resolved, holds:

- a byte outside ASCII;
- a control byte;
- a `\`, or any other byte a URL path carries only escaped (outside RFC 3986
  `pchar`, `/` and `%`), `?`, `#` and space among them;
- a `(`, a letter and a `(`: an ASP.NET cookieless token (`(S(x))`), which
  ASP.NET removes from a path before routing it, cookieless sessions on or
  not;
- a segment of dots, spaces and `+` alone (`.`, `..`, `...`, `.. `, `.+`),
  also before a `:` (an NTFS stream name);
- an empty segment, but a trailing `/`;

or when its URL does not parse. No route that names a path matches an
ambiguous path. A route that names none, or only `/**`, matches every path,
so every reading falls inside it and it still matches.

The readings that remain are the ones an ASCII path takes: decoded or with an
encoded `/` kept, `;` parameters removed as sent or decoded, a second
decoding, and IIS `%u` escapes, in every order.

A route's literal segment now compares exactly, case included, and a request
path's trailing `/` is kept: `/admin/**` does not allow `/Admin/x`, and
`/a` does not allow `/a/`, which `/a/**` does. A route path's trailing `/`
is kept too, so `/a/` allows `/a/` alone. ADR 26-10-02-924 ignored case
so that `/MCP` could not step around a judged `/mcp`. Routes are allow-only
since [26-12-08-015](26-12-08-015-credential-routes-are-allow-only.md), so
case-folding only widens what a route allows: an upstream that minds case
serves `/Admin` apart from `/admin`, which the route did not name.

A route path whose literal segment holds what makes a request's path
ambiguous is refused when the route is written: no request could match it.
So is one holding a `%` followed by a hex digit or `u`, a route naming the
decoded path. Every reading decodes such an escape (`%41`, `%u0041`), so no
request matches it, and a partial form such as `%users` is refused too
rather than told apart from an escape. An encoded `/` (`%2F`) is the
exception: one reading keeps it, so a literal `%2F` matches that reading,
but the decoded reading splits the segment there, and only a second route
naming the decoded path could complete it (`projects/g%2Fp/**` beside
`projects/g/p/**`, which granted one GitLab project). It is refused anyway:
two routes that must agree are a rule of which patterns an ambiguity can
leave, which this decision declines to keep, and a path holding `%2F` is
named with `**` (`projects/**`), which allows every project. A `%` followed
by anything else (`/a/100%`) stays in a decoded path and may be named.

This applies [26-12-08-015](26-12-08-015-credential-routes-are-allow-only.md)'s
"an unreadable or ambiguous attribute required by a constrained route cannot
establish a match" to the path.

## Rejected alternatives

- **Model every conversion as another reading.** It was tried for five rounds.
  Each conversion has variants (one per code page, one per decoder), merging
  them makes readings no upstream makes, and the next variant is always
  unread. It also cost a generated best-fit table and its generator.
- **Refuse only under a route with a literal after a wildcard.** Narrower,
  but every rule of which patterns an ambiguity can leave is another argument
  to get right. The rule here does not depend on the pattern beyond whether it
  names a path.
- **Keep ignoring case.** Safe under deny routes, it widens an allow route.

## Consequences

- A request whose path holds a character outside ASCII, such as an object
  key or file name with an accent or in CJK, a decoded space, a `//` some
  SDKs make when joining a base URL that ends in `/`, or `./` carries no
  credential under a route that names a path. The route must name `/**`, or
  no path, to allow it, and the credential's writer chooses that breadth.
- A request whose case differs from the route's, or that adds a trailing `/`
  to a route naming no `**`, is refused. A route naming `/a/**` allows `/a/`.
- A route stored before this with a literal segment now refused (one
  outside ASCII, say) matched only requests now refused, so it carried
  nothing it may still carry. It no longer normalizes: the server refuses
  the secret's routes until it is rewritten, and the proxy holds the list it
  belongs to as refusing every request, never as anything wider. A stored
  route never kept a trailing `/`, so none changes meaning. A legacy
  host-and-prefix route the database upgrade has yet to convert, with such
  a literal, is dropped from its list as an allow route that no longer
  converts, and a list left with none refuses every request.
- The refusal says which: "route R names a path, so does not allow one an
  upstream may read another way: the request's path holds …".
- `RequestPaths` returns the ambiguity beside the readings, and `Decide`
  applies it per route. A path over 16 KiB, or one reading too many ways, is
  refused under every route, one naming no path or `/**` included. 26-10-02-924
  bounded no path; every reading costs the path's length, and the sandbox
  writes the path.
- Revisit if a common API needs non-ASCII or `//` paths under a route narrower
  than `/**`: the alternative is a per-route opt-in naming the upstream's
  reading (a code page, a decoder), not reading every variant again.
