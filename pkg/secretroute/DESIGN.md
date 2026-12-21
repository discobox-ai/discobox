# Deciding a list

A required list grants a request when at least one route covers each reading
of the path and each credential placement (ADR 26-12-12-118). The readings
(`RequestPaths`) are the ways upstreams read an ASCII path: decoded or with
an encoded `/` kept, `;` parameters removed at a `;` as sent or not, and each
of those through a second decoding, IIS `%u` escapes and `;` parameters
removed, in every order until no step makes a new reading. What upstreams do
beyond that differs too much to read, so a path that holds any of it in any
reading, before dot segments are resolved, is ambiguous (`pathAmbiguity`),
and a route that names a path does not match it: a byte outside ASCII
(best fit under each code page, overlong UTF-8 under each decoder), a
control byte, `\` or any other byte a path carries only escaped (`?`, `#`,
space), a `(`, a letter and a `(` (an ASP.NET cookieless token), a segment
of dots, spaces and `+` alone (`.`, `..`, `...`, `.. `), an empty segment
but a trailing `/`, or a URL that does not parse. A route
that names no path, or only `/**`, allows every reading, so it matches them
(`pathUnbounded`). A literal segment compares exactly, case and trailing
dots and spaces included, and a trailing `/` is kept: only `**`, or a
pattern that ends in `/`, matches it. `normalizePath` keeps a pattern's
trailing `/` and refuses a literal segment `pathAmbiguity` would find
ambiguous, or one holding an escape (`%` then a hex digit or `u`; `escapeLike`), so the parser accepts no route
the matcher could never match. An encoded `/` is the exception the parser gives up: one reading keeps `%2F`, so a
literal `%2F` beside a route naming the decoded path could grant one GitLab-style project; it is refused, and such a
path is named with `**`.
So a route never reaches a path its writer did not name, and one naming
`example.org.` still matches it. A path whose escaped form is longer than
`pathLimit` (16 KiB), or whose readings come to more than `readingBytes`
(256 KiB), has no readings and carries no credential under any route: the
sandbox writes it, and every reading costs its length.
Specificity selects refusal diagnostics. `HostAllowed` checks whether each list covers a host. `PathMayMatch` is the lenient reading for a meter (`pkg/modelusage`), which must not miss a request: any reading that could be a pattern's path with case, `;` parameters, trailing dots and `/` ignored, or an ambiguous or unreadable path, counts. It never decides a credential.

A constrained route requires every effective method, GraphQL operation and
root field, or MCP call to be known and covered. Method-scoped POST routes
refuse unreadable or multipart bodies that may carry a method override.

A stored empty host set (`{"hosts":[]}`, typed as `[]`) matches nowhere.
It preserves a required refusal in a nonempty binding list through older
storage readers, which interpret a missing list as inheritance. The pool
receives that refusal as an empty required list. Persisted lists carrying a
true retired marker or judge reference convert as a whole.

# Route containment

`ProveContained` is the bounded write-time proof for sandbox handoffs
(ADR 26-11-04-389). Runtime intersection remains mandatory. Each grant
route must fit a single parent route, using host, method, path, protocol
and placement containment. A route with an empty host set contributes no
authority. A limit equal to the secret needs no additional proof.

The prover normalizes, sorts and deduplicates before comparing lists.
Input route, byte and pattern limits and the weighted comparison budget
bound the proof. Omitted binding limits inherit the secret.

# WebSocket message places

A `websocket` block (ADR 26-11-06-442) grants places in the client's JSON text
messages on the connection a route's request upgrades: an exact RFC 6901
pointer, and optional top-level conditions compared as exact scalars. `Request.Message` carries a parsed message and `At` its pointers.
A route grants a message placement through a matching WebSocket block.

`ParseMessage` reads one strict JSON object (`ParseDocument` any value, which
the proxy reads body places in too): no duplicate members, no
unpaired surrogates, depth 64, with numbers kept as exact decimals
(`canonicalNumber`), so `2` and `2.0` are one value and no float rounding
joins two. Conditions are stored in that canonical spelling, which makes
`Format` and containment comparisons byte equality. It builds no tree.
It reads twice: once to refuse and to count the strings and pointer
steps, then again to record them, into slices of that size, with the
root object's scalars. A string keeps one shared step and builds its
pointer only when asked (`MessageString.At`). So reading costs what it
keeps, not a node per value, a pointer per string, or room for strings a
document turns out not to hold. The typed form is
`ws=` and a JSON array, cut out of the text as one JSON value before the
rest is split into words.

Containment needs a WebSocket block on both sides; each child place matches a
parent pointer and repeats every parent condition. `WebSocketCandidate` tells
the proxy which upgrades to inspect, and `PlacesAllowed` refuses a grant
naming a message place no list could allow.

# Body places a grant can use

`PlacesAllowed` says whether one list can ever allow a grant's body and
message places: each place an open body route of the grant names must be named by an
open body route of the list on an overlapping host and method, since `*`
grants no body place. It answers only for what is certainly disjoint (hosts,
methods). `Decide` checks paths and protocol readouts. Callers run it against every list
the grant will be held to.

# Form places

A body place is a JSON pointer or a form place, `form:NAME` (#1577): the
field of a URL-encoded form body with that decoded name (`FormPlace`). They
share `Body.Places`, so every rule above — containment, `PlacesAllowed`,
`Decide`'s per-use split — compares them as strings and needs nothing of its
own; a pointer is `""` or starts with `/`, so the two never collide, and a
form place is never the pointer of the same name. Typed, places are joined by
commas, a new one starting at `/` or `form:`; a pointer holds no `,/` or
`,form:` and a form name no `,`, so `Format` reads back as itself. Which kind
a body is read for is the proxy's, by Content-Type.

A pointer holding `,form:` was valid before form places and is refused since,
with no upgrade step: it names a member whose name holds `,form:`, which no
API a body route was written for takes. A stored one stops normalizing and
fails closed — the control plane refuses the write that would carry it, and
the pool refuses its required list.

# Any path

`AnyPath` says whether a route's paths reach every path below the root — no
paths, or one that contains `/*/**` by the same segment-glob containment the
proof uses. It is how a summary of a grant names its breadth (the console's
credential request summary), so breadth follows matching, not spelling.

# Methods

A route method is any upper-case token (RFC 9110 §9.1), and `Normalize` keeps
any (ADR 26-12-02-140): `PURGE` and `BAN` take credentials on real APIs.
`registeredMethods` is the IANA HTTP Method Registry, copied by hand, and
`UnregisteredMethods`/`MethodWarning` say which methods a route names outside
it. That is advice for a person typing or approving a route, and nothing on
the path that decides a request reads it. `knownMethods`, the seven common
methods, is only what `Parse` reads a lone word as when telling a method from
a host: many registered methods (`search`, `copy`) are also host names.

A URL typed as a route, or written as a host, is refused as a URL, with the
route it meant: the typed text with only its host word changed. A host word
is a URL when it starts with a scheme and `://`. The host check runs before
`hostscope.Normalize`, which read `https://h` as host `https` and port `//h`:
a host written as a URL through the API used to be stored as host `https`, a
route that matched nothing. A stored route was normalized, so it holds no
`://` and reads as before. What is normalized from raw input each time it is
read, a harness image's declared routes and a box's policy documents, is now
refused where it named one.

# Git routes

A `git` block (ADR 26-12-21-520 §1), typed `git=fetch`, `git=push` or
`git=fetch,push`, makes a route match Git's smart-HTTP requests for one
repository and nothing else. A fetch is `GET <repo>/info/refs?service=git-upload-pack`
and `POST <repo>/git-upload-pack`. A push is the same pair with
`git-receive-pack`. `gitRequest` reads a request path as a repository path
and an operation: it strips the Git suffix, then one trailing `.git`, so the
route `github.com/acme/web` matches requests for both `acme/web` and
`acme/web.git`. An `info/refs` request must name exactly one `service`.

`normalizeGit` refuses a Git route that names methods or another protocol
block, and a path ending in `.git` or `/`. A Git route matches only a
credential carried in headers or the query string.

`gitContained` proves containment. A parent with a Git block contains a
child with a subset of its operations, on contained hosts and paths. A
parent with no protocol block contains a Git child when its methods include
GET and POST, and its paths cover every request path under the child's
repositories (`gitRequestPatterns`).
