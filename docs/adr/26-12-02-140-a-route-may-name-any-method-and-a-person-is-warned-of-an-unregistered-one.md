# 26-12-02-140 — A route may name any method, and a person is warned of an unregistered one

- **Status**: Accepted
- **Date**: 2026-12-02
- Accepted by the owner by merging #1950, 2026-12-02
- **Issue**: [#1869](https://github.com/discobox-ai/discobox/issues/1869)
- **Relates to**: [26-10-02-924](26-10-02-924-a-secret-may-carry-routes-and-every-request-it-is-sent-in-must-fall-on-one.md)
  (routes), [26-11-23-665](26-11-23-665-a-request-needs-an-open-route-and-no-blocked-route.md)
  (how a method route matches).

## Context

`discobox secret create --route 'GETX example.com'` stores a route with
method `GETX`. No real request uses that method, so the route never matches
and the secret is never sent, with nothing to say why (#1869). Typing a URL,
`--route 'https://example.com/x'`, is refused with
`route path "//example.com/x" has an empty segment`.

At `cb96c124d`:

- `normalizeMethod` (`pkg/secretroute/secretroute.go`) takes any upper-case
  token of letters, digits, `-` and `_`. It runs inside `Normalize`, the one
  reading of a route. The control plane writes routes through it
  (`model.NormalizeRoutes`, `server/internal/model/model.go`), and the pool
  proxy reads stored routes back through it (`heldList`,
  `pool-agent/proxyagent/secrets.go`). So do the harness image and capture
  validators (`server/internal/resources/harnessconfigs/image.go`,
  `pkg/harnesscapture/capture.go`) and credential policies
  (`pkg/credentialpolicy/policy.go`).
- `knownMethods` (the seven common methods) is used only by `Parse`, to tell
  someone who typed a method where a host belongs, or typed a method in lower
  case, what they did.
- `parseWords` splits the first word at its first `/`, so
  `https://example.com/x` becomes hosts `https:` and path `//example.com/x`.
  The path is checked first and fails on the empty segment. A route with a
  scheme has always been refused; only the message is wrong.
- Typed routes are parsed by `Parse` in the CLI (`cli/internal/cli/secret.go`
  `routeFlagValues`, `cli/internal/sandboxcreate/bindings.go`), the console
  (`cli/internal/tui/secrets.go`, `cli/internal/tui/credential_request_steps.go`),
  and the server for an agent's credential request
  (`server/internal/resources/secrets/agentcredentials.go` `requestedRoutes`).
  `discobox-access` (`access/commands.go`) sends a request's routes as text
  and parses none itself. The server API has no warnings channel.

The method is an extensible token (RFC 9110 §9.1), and some real APIs take a
credential on one that isn't registered. Fastly's purge API takes `Fastly-Key`
on a `PURGE` request, and Varnish uses `PURGE` and `BAN`. A route scoped to
such a method matches today, and nothing tells a typo apart from one of these.

Refusing a method outside a fixed list also has a cost for routes already
stored. When `heldList` meets a blocked route that doesn't normalize, it makes
the whole list refuse every request. So under a stricter `Normalize`, a stored
`DELET example.com=blocked` would shut the secret off entirely once the pool
upgraded, unless a database upgrade rewrote it first.

The owner decided (on #1869, 2026-12-02): don't refuse a method because it
isn't a standard one; a warning is acceptable.

## Decision

### 1. Any method token stays a valid route method

`normalizeMethod` and `Normalize` keep their rule: any upper-case token of
letters, digits, `-` and `_`. No reader of a stored route changes, no stored
route changes meaning, and no database upgrade step is needed. Matching is
unchanged.

### 2. `secretroute` knows the registered methods and says which a route names outside them

The package holds the IANA HTTP Method Registry's method names as a list,
leaving out `*` (reserved, not a method). It is copied by hand and updated by
an ordinary change when the registry gains a method. One exported function
returns the methods a route names that are not on the list, in order. It
reports and does not refuse, so nothing calls it on the path that decides a
request.

### 3. Where a person writes or approves a route, they are warned

Each client that reads a route a person typed, or shows a route for a person
to approve, names any unregistered method beside it, and goes on:

- **CLI**: every `--route` flag (secret create, update and bind, and
  `discobox run`'s bindings) prints a `warning:` line to stderr for each route
  that names one. The warning names the method and says the route matches only
  requests that use it, for example
  `warning: route "GETX example.com": GETX is not a registered HTTP method; the route matches only requests that use it`.
  The command still succeeds.
- **Console**: the secret card and the route editor of a credential request
  show the same note under the route without refusing it, and the approval card
  shows it beside a route an agent asked for. That covers routes an agent sends
  through `discobox-access`: the agent isn't warned, but the person who has to
  approve the route is.

The server, and a direct API write, warn nothing (see Alternatives).

### 4. A URL typed as a route is refused as a URL

`Parse` checks the route's host word for `://` before splitting it. If it
holds one, `Parse` refuses it with a message saying a route takes a host and
path, not a URL, and shows the route the URL meant: the scheme removed, and the
query and fragment dropped (`example.com/x` for `https://example.com/x`).
`normalizeHost` says the same for a host holding `://` written through the API.
Both were refused before, so this changes only the error text.

### 5. The host-position and case hints keep the seven common methods

`knownMethods` stays the seven common methods. It is what `Parse` reads a
lone word as when telling someone that a method is not a host. Many registered
methods are also plausible single-label host names (`search`, `update`,
`merge`, `copy`, `link`, `lock`, `report`), so `--route search` must keep
reading as host `search`.

## Alternatives rejected

- **Refuse methods outside the IANA registry in `Normalize`** (the triage's
  recommendation). Refuses `PURGE` and `BAN`, which real APIs take credentials
  on and which work today. Also needs an upgrade step for stored routes,
  because `heldList` turns a list holding an unreadable blocked route into one
  that refuses everything. The owner declined it.
- **The registry plus a hand-kept list of unregistered methods in use**
  (`PURGE`, `BAN`). Still refuses the next one nobody listed, and needs the
  same upgrade step. The owner declined it.
- **Only the seven common methods.** Also refuses WebDAV and CalDAV
  (`PROPFIND`, `REPORT`, `MKCOL`) and `QUERY`.
- **Refuse when written, accept when read.** Two readings of a route, which the
  package exists to prevent, and still refuses `PURGE`.
- **Warnings returned by the server API**, so a direct API caller and an agent
  using `discobox-access` would see them too. That needs a warnings field on
  every route-writing response and a client for each to show it. That is a new
  API convention for one advisory note, and the person approving an agent's
  route already sees it (§3).
- **Warn only for "near-miss" methods** (an edit distance from a registered
  one). Guesses at what a typo is; `GETX` and `POSTT` are caught by the plain
  list anyway, and a method far from any registered one is no more likely to be
  meant.

## Open for implementation

- The exact warning and refusal wording, and how the console lays out the note.
- Whether `discobox-access` should also warn locally. It cannot import
  `secretroute` (ADR 0031), so it would need its own copy of the list, checked
  against the package like `routeSyntax` is. Left out unless that check is
  cheap.

## Consequences

- A route naming `GETX` is still stored, and still never matches, but the
  person who typed it or approved it is told why.
- `PURGE` and `BAN` routes keep working, with a warning each time one is typed.
- Stored routes, the pool proxy and route matching are untouched. There is no
  upgrade step, and no version skew between the server and pools.
- A URL typed as a route gets an error that says what to type instead.
- `pkg/secretroute/DESIGN.md` gains a line on the registered-methods list and
  that it is advice only.
