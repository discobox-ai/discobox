# 26-12-18-589 — Every server API route is under one `/api` prefix

- **Status**: Accepted (supersedes [26-11-18-571](26-11-18-571-a-server-routes-path-says-who-answers-it-and-nothing-is-under-api.md)
  §1's "nothing is under `/api`" and its root for the server's own routes;
  §2's "Becomes" column; §4's keying of pool authorization and the
  inventory limit on `/pool-agent/{poolId}/`, now `/api/pool-agent/{poolId}/`;
  §5's closing clause, "which is the problem with `/api`"; and its rejected
  alternative "Put everything under `/api`". 571's segment meanings, §3, the
  rest of §4 and §5, §6, and its reasons for them stand.)
- **Date**: 2026-12-18
- Accepted by merging #2621, 2026-12-18
- **Issue**: [#2620](https://github.com/discobox-ai/discobox/issues/2620)
- **Relates to**: #1353 and #1375 (the CLI's move to 571's paths, PR #2609,
  held for this ADR);
  [ADR 26-11-23-004](26-11-23-004-a-snapshot-build-reports-its-progress-and-an-admin-reaches-it-through-its-pool.md)
  and [ADR 26-11-24-418](26-11-24-418-a-pool-serves-pprof-on-its-loopback-and-an-admin-fetches-it-through-its-agent.md),
  which place pool routes by 571 §1;
  [ADR 26-12-08-817](26-12-08-817-rex-server-runs-every-terminal-and-exec-in-a-box-and-the-sandbox-agent-keeps-its-api-over-it.md)
  §9, which serves the project's Rex endpoint at `/rex/{projectId}`.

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

| Paths | Where |
| --- | --- |
| `server.yaml`: 118 paths under `/projects`, 24 under `/pool-agent`, and 11 under `/server`, `/peers`, `/providers`, `/ssh`, `/whoami`, `/oidc-issuers` and `/oidc-rules` | the generated router, mounted at `/` (`server/internal/server/router.go`) |
| `…/sandboxes/{s}/agent/…`, `agent/{tcp,udp}/attach` included | hand-wired forwards under `sandboxAgentRoutePrefix` (`sandbox_agent_terminals_proxy.go`); published in `server.yaml` |
| `…/sandboxes/{s}/http/{port}`, `…/git-repositories/*`, `…/git-origins/*`, `…/git-caches/*` | hand-wired forwards (`sandbox_http_proxy.go`, `sandbox_git_proxy.go`) |
| `/projects/{p}/events`; `…/pools/{pool}/{console,logs,guest-image}`, `…/audit/http/{x}/{artifact}`, `…/pprof/{process}/{profile}`, `…/snapshot-builds/{key}/{logs,exec}`; `…/sandboxes/{s}/export`, `…/sandboxes/import` | hand-wired, answered by the server because they stream (`server/internal/server`) |
| `/ssh/connect` | hand-wired (`server/internal/sshd/connect_route.go`, `auth.SSHConnectPath`) |
| `/rex/{projectId}/api/control`, `/rex/{projectId}/api/data` | hand-wired (`server/internal/rexproject/endpoint.go`); ADR 817 §9's project endpoint. A Rex client is given the server's address plus `/rex/{projectId}` and appends Rex's own `/api/control` and `/api/data` |
| `/healthz`, `/docs`, `/openapi.yaml`, `/shutdown` | the process |

Authentication reads a project from `/projects/` and `/rex/`
(`projectPrefixes`, `server/internal/auth/middleware.go`).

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
| `/api/rex/{projectId}/…` | the project's Rex endpoint (ADR 817 §9); Rex's own `/api/control` and `/api/data` follow it unchanged | a Rex client |
| `/api/pool-agent/{poolId}/…` | the pool agents' channel to the control plane | a pool agent, never a client |
| `/healthz`, `/docs`, `/openapi.yaml`, `/shutdown` | the process, not the API | operations |

Every path in the Context's inventory but the process's four takes `/api`
in front and changes nothing else. That includes the hand-wired routes:
`/ssh/connect` becomes `/api/ssh/connect`, and the routes 26-11-23-004 and
26-11-24-418 placed by 571 §1, snapshot builds and pprof, move with the
other pool routes. `/rex/{projectId}/api/control` becomes
`/api/rex/{projectId}/api/control`: the inner `api` is Rex's protocol, not
the server's prefix. A route added later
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
  stays `404`**, as now. In particular, the 15 sandbox-agent-only operations
  (`api/openapi/sandbox-agent-only.yaml`) stay unserved, so
  `/api/projects/{p}/sandboxes/{s}/meta` is the server's meta only.

Three rules bound every alias:

- **An alias reaches exactly what its canonical form reaches, and nothing
  else.** Some canonical routes are not in `server.yaml`: the hand-wired
  routes in the Context's inventory, which released CLIs call at the root
  (`/ssh/connect` from `cli/internal/cli/ssh_proxy.go`, snapshot-build logs
  and exec, pprof). Their root paths are aliased like any other.
- **The process's routes are neither aliased nor served under `/api`.**
  `/api/healthz`, `/api/docs`, `/api/openapi.yaml` and `/api/shutdown` are
  `404`.
- **A path is rewritten at most once.** A request's path is either
  canonical, a root alias, or a pre-571 alias, and the rewrite maps it
  straight to its canonical form. A rewritten path is never matched again:
  a root `/projects/{p}/sandboxes/{s}/execs`, which is no route today, does
  not become `/api/projects/{p}/sandboxes/{s}/execs` and then
  `…/agent/execs`. It stays `404`.

How the root aliases are matched, by a table as the pre-571 paths are or by
a check against the canonical router, is **open for implementation**, within
those rules.

### 3. Who moves when

571 §6's order holds, with `/api` as the new canonical form:

- **The server** serves `/api/…` and the aliases from one release.
- **The pool agent** moves to `/api/pool-agent/…` in that release, since a
  pool agent is never newer than its server. Its gate
  (`pool-agent/proxyagent`) recognizes `/api/projects/{p}/sandboxes/{s}/agent/{files,execs}/…`
  as streams in that release too, alongside the forms it knows today.
- **The sandbox agent** moves in that release too. Its monitor calls the
  server through its pool's gate, at `/projects/{p}/secret-requests` and
  `/api/projects/{p}/events` (`sandbox-agent/monitors/discoboxbox/client.go`).
  The agent bundle a box runs is served by the box's own server and is never
  newer than it, so it can move with the server. A box keeps the bundle it
  is pinned to until it is upgraded, and its calls reach the root aliases
  until then.
- **The CLI, the console and the in-box CLI** move to `/api/…` no earlier
  than the release after. A CLI can meet an older registered server, and
  the in-box CLI reaches the server through its pool's gate. Because the gate
  moved a release earlier, an in-box CLI never sends a path its gate does
  not know.
- **The pre-571 aliases are removed** under 571 §6's rule: no sooner than
  the release after every in-repository caller has moved, and at least one
  release after the server first served `/api`. The removal is its own
  change, named in that release's notes.
- **Removing the root aliases is deferred** (see Deferred).

The CLI change in #2609 is not merged first: it would move every client to
root paths that this ADR makes aliases. Reworked after the server change has
shipped, it moves the clients straight to `/api/…` and keeps its pool gate
change.

### 4. The local API bridge keeps its URLs

`discobox admin api serve` serves `/v1/servers/NAME/api/PATH`. Today it
forwards that to `/PATH` on the server (`cli/internal/cli/api_serve.go`).
On a server that serves `/api`, it forwards by what PATH is:

| PATH | Forwarded to | Why |
| --- | --- | --- |
| an API path, `projects/…`, `server/peer`, `rex/…` | `/api/PATH` | the bridge's `api` segment is the server's prefix |
| `healthz`, `docs…`, `openapi.yaml`, `shutdown` | `/PATH` | the process's routes, which the bridge reaches today and which are not under `/api` |
| `api/…`, written against a pre-571 server, such as `api/projects/{p}/sandboxes/{s}/execs` | `/api/…`, with the one leading `api` taken as the prefix | it reaches the pre-571 alias, or the canonical route, as it does today. No canonical path starts `/api/api/` |

So every bridge URL that works today keeps working against a new server,
and `/v1/servers/NAME/api/projects/PROJECT/events` reaches
`/api/projects/PROJECT/events`. Nothing reaches `/api/api`.

A registered server may be older than the CLI and serve only 571's root
paths. Against one, the bridge forwards `/v1/servers/NAME/api/PATH` to
`/PATH`, as now. How the bridge tells the two apart, from the server's
version or by asking it, is **open for implementation**. An older server
answers `404` to an unknown path under `/api/`, so a probe can tell.

### 5. Clients take the prefix from the API, not from the server's address

A server's address stays its origin: `--server https://box.example.com`,
`DISCOBOX_SERVER`, a registered remote, and `https://api.discobox.internal`
in a sandbox. A client adds `/api` when it calls the API. A server reached
under a base path of its own, behind a proxy, keeps that base path, and the
API is at `<base>/api`.

### 6. What this does not change

- 571's segment meanings after the prefix, its §3 (the sandbox agent's API
  is its own document), §4's rule that authorization follows the canonical
  path, and §5's decision against a version prefix.
- The sandbox agent's own wire paths, `/api/projects/{p}/sandboxes/{s}/…` on
  the agent, and the pool agent's, `/api/project/{p}/pool/{pool}/…`. 571 §3
  deferred renaming them, and that deferral stands.

One of them now coincides with a server path. The sandbox agent serves
`PATCH /api/projects/{p}/sandboxes/{s}/meta`, its meta file
(`sandbox-agent-only.yaml`), and the server's canonical path for its own
record of the box is the same string. 571's Context named the near-identical
pair a problem because the server published both and authorization could not
tell them apart. Neither holds now. The two are served on different hosts:
the server's on the control plane, the agent's on the box's network, where
only the pool agent calls it. The server does not publish or forward the
agent's meta: it is not under `agent/`, and §2 keeps it `404` at the server.
A role rule for `sandboxes/*/meta` matches only the server's record.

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

- Every canonical API path starts with `/api/`. Every other path the server
  answers is one of the four process routes or an alias. A proxy can route
  the clients that have moved by the prefix alone. It routes every client
  that way only once the root aliases are removed, which is deferred.
- The server answers most routes at two paths, `/api/…` and 571's root path,
  and the routes 571 moved at a third, their pre-571 path, until those
  aliases go. One rewrite in front of authorization keeps it one
  authorization decision per route.
- Authorization's prefixes move: `projectPrefixes` reads `/api/projects/`
  and `/api/rex/`, and pool authorization and the inventory limit key on
  `/api/pool-agent/{poolId}/`.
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

## Deferred

**Removing the root aliases.** 571 §6's rule would allow it a release after
every in-repository caller has moved, but at this scale it breaks more than
571's moves did. Every root path is an alias here, so removing them would
leave:

- every CLI older than its move to `/api` without nearly every operation,
  against any newer server it is registered with;
- every box not yet upgraded off a bundle that calls root paths, its in-box
  CLI and its monitor, without the API;
- every `http/{port}` URL a person saved, and every Rex client configured
  with `/rex/{projectId}`, pointing at nothing.

The prefix does its job for every client that has moved while the aliases
stay. Take this up when an operator needs the root free of the API, or when
the aliases cost something real in the router or in authorization. The
change that removes them says how each of the three groups above is handled.
