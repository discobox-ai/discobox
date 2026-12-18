# 26-12-18-589 — Every server API route is under one `/api` prefix

- **Status**: Proposed (supersedes [26-11-18-571](26-11-18-571-a-server-routes-path-says-who-answers-it-and-nothing-is-under-api.md)
  §1's "nothing is under `/api`" and its root for the server's own routes,
  §2's "Becomes" column, and its rejected alternative "Put everything under
  `/api`". 571's segment meanings, §§3 to 6, and its reasons for them stand.)
- **Date**: 2026-12-18
- **Issue**: [#2620](https://github.com/discobox-ai/discobox/issues/2620)
- **Relates to**: #1353 and #1375 (the CLI's move to 571's paths, PR #2609,
  held for this ADR);
  [ADR 26-11-23-004](26-11-23-004-a-snapshot-build-reports-its-progress-and-an-admin-reaches-it-through-its-pool.md)
  and [ADR 26-11-24-418](26-11-24-418-a-pool-serves-pprof-on-its-loopback-and-an-admin-fetches-it-through-its-agent.md),
  which place pool routes by 571 §1.

## Context

ADR 571 gave each server path one meaning by its first segments. The root
(`/projects/…`, `/server…`, `/peers…`, `/providers…`, `/ssh`, `/whoami`,
`/oidc-*`) is the server's own. `agent/` under a sandbox is forwarded to its
agent, `http/` and `git-*` under a sandbox are forwarded protocols, and
`/pool-agent/…` is the pool agents' channel. It put nothing under `/api`, and
rejected putting everything there.

It has shipped. Release candidates `v0.21.0-rc.1` and `rc.2` serve 571's
paths. The server answers the old paths as aliases, from a frozen table
(`server/internal/server/legacy_server_routes.go`), and answers `404` to any
other path under `/api/`. Pool agents call `/pool-agent/{poolId}/…`
(`pool-agent/http.go`). The CLI has not moved yet: #2609, which moves it, is
held for this ADR.

Checked at `16864284b`, the server's paths are:

| Paths | Count | Where |
| --- | --- | --- |
| `server.yaml` operations' paths under `/projects` | 118 | generated router, mounted at `/` (`server/internal/server/router.go`) |
| `server.yaml` paths under `/pool-agent` | 24 | the same |
| `server.yaml` paths under `/server`, `/peers`, `/providers`, `/ssh`, `/whoami`, `/oidc-issuers`, `/oidc-rules` | 11 | the same |
| `…/sandboxes/{s}/http/{port}`, `…/git-repositories/*`, `…/git-origins/*`, `…/git-caches/*` | 5 | hand-wired (`sandbox_http_proxy.go`, `sandbox_git_proxy.go`) |
| `/healthz`, `/docs`, `/openapi.yaml`, `/shutdown` | 4 | the process |

The owner wants one prefix that every API route shares, so that a path's
first segment routes it (2026-12-18): "i just want a common prefix for
routing. maybe we add back /api but remove /api from the admin api serve
command". With API routes at the root beside the process's routes, a proxy
or an ingress in front of the server has to list the API's first segments,
and a new top-level resource adds another.

571 rejected `/api` for four reasons. Each depended on `/api` replacing the
segments that say who answers, or on the bridge's URL shape:

- "`/api` would mean 'the API' and nothing narrower." That is now the
  purpose: `/api` is a routing prefix, and it carries no meaning beyond it.
- "A path would still not say who answers it." It does when 571's segments
  stay after the prefix: `/api/projects/{p}/sandboxes/{s}/agent/…` says the
  same as `/projects/{p}/sandboxes/{s}/agent/…`.
- "Every program that mounts the server under its own `/api` gets
  `/api/api`." The one such program in the repository is `discobox admin
  api serve`. §4 maps its `api` segment to the server's prefix instead.
- "110 operations would move instead of 72." Now 571's 72 have moved, and
  every API route moves once more. The aliases make that mechanical, and it
  happens once.

## Decision

**Every route of the server's API is under `/api`. After the prefix, a path
follows 571 §1: the segment after `{sandboxId}` decides who answers, and
`/api/pool-agent/…` is the pool agents' channel. The process's own routes
stay at the root. The root paths 571 made canonical answer as aliases.**

### 1. The scheme

| Prefix | Means | Who calls it |
| --- | --- | --- |
| `/api/projects/…`, `/api/server…`, `/api/peers…`, `/api/providers…`, `/api/ssh`, `/api/whoami`, `/api/oidc-*` | answered by the server, streaming or not | a client, or a sandbox in its role |
| `/api/projects/{p}/sandboxes/{s}/agent/…` | forwarded to that sandbox's agent | a client, or a sandbox in its role |
| `/api/projects/{p}/sandboxes/{s}/http/{port}/…` | forwarded to that port in the sandbox, as HTTP | a browser, any HTTP client |
| `/api/projects/{p}/sandboxes/{s}/git-repositories/…`, `git-origins/…`, `git-caches/…` | forwarded as git smart HTTP | git |
| `/api/pool-agent/{poolId}/…` | the pool agents' channel to the control plane | a pool agent, never a client |
| `/healthz`, `/docs`, `/openapi.yaml`, `/shutdown` | the process, not the API | operations |

Every path 571 placed, and every one the ADRs since placed by 571 §1
(26-11-23-004's snapshot build routes and 26-11-24-418's pprof route among
them), takes `/api` in front and changes nothing else. A route added later
goes under `/api`. Nothing new goes at the root unless it is the process's,
as `/healthz` is.

`server.yaml` publishes the API at `/api`. Whether that is written once, as
the document's server URL, or in each path is **open for implementation**.
Either way a generated client's requests carry the prefix, and the
published document and the router agree on it.

### 2. Aliases

The server keeps answering every path it answers today, and each one is
rewritten to its `/api` form before authentication and authorization run,
as 571 §6 does:

- **571's root paths** (`/projects/…`, `/server/peer`, `/pool-agent/…`, the
  five forwards, and the rest of the root API) answer as aliases of the same
  path under `/api`.
- **The pre-571 paths** in the frozen table keep answering. Each now
  rewrites to its `/api` form: `/api/projects/{p}/sandboxes/{s}/execs`
  becomes `/api/projects/{p}/sandboxes/{s}/agent/execs`, `/api/pools/{pool}/…`
  becomes `/api/pool-agent/{pool}/…`, `/peer` becomes `/api/server/peer`.
  Some of them are already canonical and need no rewrite:
  `/api/projects/{p}/events`, `…/pools/{pool}/{console,logs,guest-image}`,
  `…/pools/{pool}/audit/http/…`, `…/sandboxes/{s}/export`,
  `…/sandboxes/import`, and `…/sandboxes/{s}/harness-config-changes…`.
- **No canonical path collides with a pre-571 alias.** Under a sandbox, the
  pre-571 forwarded segments are `execs`, `exec-events`, `files`,
  `services`, `tools`, `harness-hooks`, `reprovision`, `tcp` and `udp`. None
  of them is a segment the server answers there today. While those aliases
  last, the server does not give a route of its own any of those names.
- **A path under `/api` that is neither canonical nor in the frozen table
  stays `404`**, as now. In particular, the 14 sandbox-agent-only operations
  stay unserved, so `/api/projects/{p}/sandboxes/{s}/meta` is the server's
  meta only.

How the root aliases are matched, by a table as the legacy paths are or by
prefixing any root path that the canonical router serves under `/api`, is
**open for implementation**. Either way, no alias may reach a route that
`server.yaml` does not publish, and the process's routes are not aliased.

### 3. Who moves when

571 §6's order holds, with `/api` as the new canonical form:

- **The server** serves `/api/…` and the aliases from one release.
- **The pool agent** moves to `/api/pool-agent/…` in that release, since a
  pool agent is never newer than its server. Its gate
  (`pool-agent/proxyagent`) recognizes `/api/projects/{p}/sandboxes/{s}/agent/{files,execs}/…`
  as streams in that release too, alongside the forms it knows today.
- **The CLI, the console and the in-box CLI** move to `/api/…` no earlier
  than the release after. A CLI can meet an older registered server, and
  the in-box CLI reaches the server through its pool's gate. Because the gate
  moved a release earlier, an in-box CLI never sends a path its gate does
  not know.
- **Aliases are removed** under 571 §6's rule: no sooner than the release
  after every in-repository caller has moved, and at least one release
  after the server first served `/api`. The root aliases and the pre-571
  aliases may go in the same release or separately. The removal is its own
  change, named in that release's notes.

The CLI change in #2609 is not merged first: it would move every client to
root paths that this ADR makes aliases. Reworked after the server change has
shipped, it moves the clients straight to `/api/…` and keeps its pool gate
change.

### 4. The local API bridge keeps its URLs

`discobox admin api serve` serves `/v1/servers/NAME/api/PATH`. Today it
forwards that to `/PATH` on the server (`cli/internal/cli/api_serve.go`).
Its `api` segment becomes the server's `/api`: it forwards
`/v1/servers/NAME/api/PATH` to `/api/PATH` on a server that serves `/api`.
A program using the bridge keeps its URLs, and
`/v1/servers/NAME/api/projects/PROJECT/events` reaches
`/api/projects/PROJECT/events`. Nothing reads `/api/api`.

A registered server may be older than the CLI and serve only 571's root
paths. Against one, the bridge forwards `/v1/servers/NAME/api/PATH` to
`/PATH`, as now. How the bridge tells the two apart, from the server's
version or by asking it, is **open for implementation**.

### 5. Clients take the prefix from the API, not from the server's address

A server's address stays its origin: `--server https://box.example.com`,
`DISCOBOX_SERVER`, a registered remote, and `https://api.discobox.internal`
in a sandbox. A client adds `/api` when it calls the API. A server reached
under a base path of its own, behind a proxy, keeps that base path, and the
API is at `<base>/api`.

### 6. What this does not change

- 571's segment meanings after the prefix, its §3 (the sandbox agent's API
  is its own document), §4 (authorization follows the canonical path), and
  §5 (no version prefix).
- The sandbox agent's own wire paths, `/api/projects/{p}/sandboxes/{s}/…` on
  the agent, and the pool agent's, `/api/project/{p}/pool/{pool}/…`. 571 §3
  deferred renaming them, and that deferral stands. They already sit under
  `/api`.

## Alternatives rejected

**Keep 571 as it is.** The API's routes stay at the root beside the
process's routes, and anything that routes by path has to list every
top-level segment the API uses. That is the problem the owner asked to
remove.

**Drop the bridge's `api` segment** (`/v1/servers/NAME/PATH`, the server's
`/api` included in PATH). It also avoids `/api/api`, but it changes every
bridge URL a program uses today, inside the bridge's `v1` namespace. The
owner chose to keep the bridge's URLs (2026-12-18).

**Put the process's routes under `/api` too.** Then the prefix would hold
everything, and routing by it would separate nothing. `/healthz` is probed by
container runtimes and load balancers at a fixed path, and `/docs` and
`/openapi.yaml` describe the API rather than being part of it.

**A versioned prefix, `/api/v1`.** 571 §5 rejected a version prefix, and its
reason holds: one server serves one contract, and nothing plans a second
version beside it. A prefix for routing does not need a version in it.

**Merge #2609 first, then move again.** Every client would move twice, from
the legacy paths to the root and then to `/api`, and the root would become
an alias one release after clients started using it. Holding #2609 makes
the client move once.

## Consequences

- Every API request's path starts with `/api/`, and every other path the
  server answers is one of the four process routes or an alias. A proxy in
  front of the server routes the API by one prefix once the root aliases are
  removed.
- For at least two releases the server answers most routes at three paths:
  `/api/…`, 571's root path, and for each route 571 moved, its pre-571 path. One
  rewrite in front of authorization keeps it one authorization decision per
  route.
- `server.yaml` publishes paths under `/api`, and the generated client and
  router follow it.
- The pool gate's stream matching moves with the server, so an in-box CLI
  never meets a gate that drops its attach upgrade. #2609 currently ships
  the CLI change and the gate change together, which leaves that gap
  against older pool gates.
- `discobox admin api serve` URLs do not change. A bridge URL's `api`
  segment is the server's `/api`, so no path doubles it.
- The ADRs placed by 571 §1 (26-11-23-004, 26-11-24-418) keep their
  decisions. Their routes gain `/api` in front with every other route.
