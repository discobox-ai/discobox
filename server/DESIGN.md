# Server Module Design

The server module is the Discobox control plane implementation. It owns HTTP
composition, single-database persistence, API-facing business logic,
and level-triggered reconciliation. Stable contracts and generated API types
come from the root module. Provider contracts and implementations live in this
module so providers can depend on server-owned persistence and manager contracts.

## Module Role

```mermaid
flowchart LR
    clients[CLI / API clients] -->|Server REST API| http[internal/server]
    http --> handlers[internal/handlers]
    handlers --> api[internal/services]
    http --> database[internal/database]
    http -. passes GORM handles .-> store[internal/store]
    http --> service[internal/service]
    http --> irohd[internal/irohd]
    http --> sshd[internal/sshd]
    service -. assembles .-> api
    service --> resources["internal/resources/{resource}"]
    service --> store
    service --> reconcile[internal/reconcile]
    service --> providers[providers]
    resources --> reconcile
    resources --> store
    resources --> sandbox[internal/sandbox]
    providers -. implements .-> sandbox
```

Keep the server as the control plane:

- Persist desired state before external runtime side effects.
- Persist an intent change and its reconcile dirty mark in the same
  transaction.
- Reconcile level-triggered from the latest persisted state; newer intent
  re-marks the resource rather than cancelling in-flight work.
- Treat provider packages as runtime adapters, not as a place for server policy.

## API Boundary

The Server REST API contract is owned by the root module at
`api/openapi/server.yaml`. Server handlers should implement that contract instead
of deriving the contract from Go route registration.

Every API route is under `/api`
([ADR 26-12-18-589](../docs/adr/26-12-18-589-every-server-api-route-is-under-one-api-prefix.md)),
and `server.yaml` writes the prefix in each path. After the prefix, the path
says who answers it
([ADR 26-11-18-571](../docs/adr/26-11-18-571-a-server-routes-path-says-who-answers-it-and-nothing-is-under-api.md)):

| Path | Answered by |
| --- | --- |
| `/api/projects`, `/api/server`, `/api/peers`, `/api/providers`, `/api/ssh`, `/api/whoami`, `/api/oidc-*` | the server |
| `/api/projects/{projectId}/sandboxes/{sandboxId}/agent/…` | the sandbox's agent, forwarded |
| `…/sandboxes/{sandboxId}/http/{port}/…` and `git-*` | those protocols, forwarded |
| `/api/rex/{projectId}/…` | the project's Rex endpoint |
| `/api/pool-agent/{poolId}/…` | the pool agents' channel |

The process's routes stay at the root: `/healthz`, `/docs`, `/openapi.yaml`,
and `/shutdown`. A new route goes under `/api`. The agents' own listeners keep
their existing wire paths.

`apiRoutes` rewrites the old paths to their canonical ones before
authentication, authorization, and dispatch. Two frozen tables in
[`pkg/serverroutes`](../pkg/serverroutes) list them: `RootPaths`, the API as it
was served without the prefix, and `LegacyPaths`, the paths from before 571.
The CLI reads the same tables to send an older server the form it serves, and
sends every other route as published. A path is rewritten once, and a
path under `/api`, `/projects`, or `/rex` that is no route and no alias is
`404` before authentication.
Startup uses the same rewrite when selecting the error format. Aliases stay out
of the published contract.

Composition:

- `internal/server.NewRouter`, `NewApp`, and `NewOpenAPIRouter`
  compose chi routers around the generated OpenAPI server scaffold.
- `internal/handlers` adapts generated operations to API-facing services and
  constructs the generated OpenAPI server.
- `internal/services` owns service interfaces and aliases generated server DTOs for
  server packages.

New endpoints should prefer the contract-first generated path. Keep streaming
transports hand-wired unless the generator can own them behavior-compatibly.

The project sandbox list serves a `view`
([ADR 26-12-07-683](../docs/adr/26-12-07-683-sandbox-listings-offer-an-agent-status-summary.md)).
`full`, the default, is the single-sandbox conversion of every row.
A listing converts each pool and each harness config once, however many of its
sandboxes name it (`services.SandboxesToAPI`). The rows share the converted
value, so no code may change a row's pool or harness config in place.
`summary` converts the same rows, then the handler replaces each row's
`runtime.agentStatus` and its timestamp with `runtime.agentSummary`
(`pkg/agentsummary.Derive`), a fixed field set. The server still derives display names and
states from the stored report; the view changes only what is served.

Explicit start, repair and purge can publish request progress before their
final JSON response: `requestprogress.Middleware` attaches a phase reporter to
the generated routes, emitting HTTP 102 with `X-Discobox-Progress`, and repeats
a phase still under way every 30 seconds until it ends or the final response
begins. The heartbeat keeps a relay that bounds a call by its silence (the pool
agent's gate, for a call from inside a sandbox) from cutting a slow but live
request. The middleware hands the handler a header map of its own, so a
heartbeat never sends what the handler set for its final response. Ordinary
clients still receive the same final status/body. See the
[sandbox service](internal/resources/sandboxes/DESIGN.md#power-is-not-orchestrated)
for wait and ordering policy.

A generated route sends one status. The scaffold hands an encoder's error to
the error handler whether or not the status already went out. `handlers.NewServer`
records whether the response has begun and whether a write to the client
failed, and once the status is out the error handler sends nothing. A write
that failed means the client went away, and the handler returns. Otherwise a
streamed body failed to read, and the handler aborts the connection
(`http.ErrAbortHandler`), so the client reads a body cut off short, never a
complete one. An aborted request is missing from otelhttp's request metrics,
which it records only when the handler returns, but its trace span still ends.

### Hand-Wired Sandbox Proxies

Sandbox proxy routes are project-scoped control-plane routes and are authorized
by `ProjectAuthorizer` before the proxy handler runs. They remain hand-wired in
`internal/server` because they forward arbitrary methods, headers, path suffixes,
and query strings through a provider-supplied HTTP client lease instead of using
generated request/response DTOs.

Current proxy routes:

- `/api/projects/{projectId}/sandboxes/{sandboxId}/git-repositories/{repository}.git...`
  is exposed as `/api/projects/{projectId}/sandboxes/{sandboxId}/git-repositories/*`
  and forwards to the pool-agent git route
  `/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/git-repositories/{repository}.git...`.
  It serves the sandbox's own worktree repository, which the sandbox agent
  serves and the pool forwards to (ADR 0126 §4), so the lease for it also
  carries a sandbox-agent token of the same scope for the pool to forward.
- `/api/projects/{projectId}/sandboxes/{sandboxId}/git-origins/{slug}.git...` serves
  the origin a client delivers a source into — a different repository from the
  worktree, on its own route rather than a synthesized repository id, because
  source slugs are client-supplied and any suffix convention could collide with
  a real one (ADR 0058 §3). Where it forwards depends on the source's recorded
  delivery (`sandboxSourceCacheKey`):
  - `cache` — the pool-agent `git-cache-origins` route, with the source's cache
    key in `X-Discobox-Git-Cache` (`sourcecache`). The pool needs no
    record of the sandbox to serve it, so a delivery lands while the sandbox is
    still being provisioned
    ([ADR 26-10-10-545](../docs/adr/26-10-10-545-git-reaches-a-pool-only-from-a-client-and-is-cached-there-per-remote.md) §3).
    `POST …/{slug}.git/pin` is the one request there that is not git's own.
  - anything else — the pool-agent `git-origins` route, the bare repository a
    pool made for a sandbox created before pools cached Git.
- `/api/projects/{projectId}/sandboxes/{sandboxId}/git-caches/{slug}.git...` forwards
  to the pool-agent `git-cache-remotes` route: what the pool's cache remembers
  of a cache-delivered source's remote, fetch-only. It answers 404 for a source
  that is not cache-delivered, and no sandbox role route names it.
- All three derive scopes identically: `receive-pack` and a pin need
  `ScopeSandboxWrite`, everything else `ScopeSandboxRead`. The proxy drops any
  `X-Discobox-Git-Cache` or `X-Discobox-Git-Cache-Caller` header a client sent
  and sets its own: the key from the sandbox's record, and the caller's sandbox
  id when the principal is a sandbox, which the pool holds to what it sends and
  what its own sources hold (§7).
- `/api/projects/{projectId}/sandboxes/{sandboxId}/http/{port}/{path...}` forwards
  to the pool-agent route
  `/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/http/{port}/{path...}`.
  The pool agent owns reaching `{port}` inside the sandbox. Traffic to a port
  is an action: the server has the pool start a stopped sandbox before it
  forwards.
- `/api/projects/{projectId}/sandboxes/{sandboxId}/agent/execs...`, `.../services...`,
  `.../harness-hooks`, `.../exec-events`, `.../reprovision`, `.../provision/logs`, `.../status` and `.../watch` forward their path suffix to the pool-agent sandbox
  route, which reaches the sandbox-agent exec API. The pool agent and sandbox
  agent own serving that API; the server owns project authorization, scope
  selection, lease/token injection, and naming what each request is for
  (`registerSandboxAgentTerminalRoutes`): an action, a read, an inspect, or an observe. That is
  the one table of which route starts a stopped sandbox, waits for one still
  coming up, or may repair one; see
  [What a request is for](internal/resources/sandboxes/DESIGN.md#what-a-request-is-for).
  `wait=ready` on an exec create predates every action waiting, and is taken
  and not forwarded.
- `/api/projects/{projectId}/sandboxes/{sandboxId}/agent/tcp/attach?host=&port=`
  forwards the websocket upgrade to the sandbox-agent `/tcp/attach` endpoint,
  which dials `host:port` from inside the sandbox's network namespace and
  speaks `pkg/execstream/frame` over it (ADR 0024 §§3-4). It is that tunnel exposed
  at the HTTP edge for clients that are not speaking SSH; `internal/sshd`
  reaches the same endpoint in-process for `direct-tcpip` channels. Everything
  past the handshake is the tunnel's own framing, so the server validates the
  target, authorizes the project, and injects the lease, and owns nothing else.
- `/api/projects/{projectId}/sandboxes/{sandboxId}/agent/udp/attach?host=&port=` is
  the same handler for the sandbox-agent's datagram tunnel (ADR 0109): one
  datagram per frame, under `udp:connect`. SSH has no counterpart, so nothing
  in-process reaches it.
- `/api/projects/{projectId}/sandboxes/{sandboxId}/agent/rex/api/control` and
  `.../rex/api/data` forward the websocket upgrade to the box's Rex route
  (`registerSandboxRexRoutes`), a Rex client's connections onto the box's
  rex-server, which the sandbox agent reads
  ([ADR 26-12-08-817](../docs/adr/26-12-08-817-rex-server-runs-every-terminal-and-exec-in-a-box-and-the-sandbox-agent-keeps-its-api-over-it.md) §9).
  A Rex client takes `…/agent/rex` as its server. They are an attach's use
  and wait out a pool outage as an attach does. Like the tunnels, they are
  not in the OpenAPI document: past the handshake they are rex's protocol.
- Every one of them shares `sandboxPoolReverseProxy`: a pool it cannot reach
  is answered 502 in the route's own contract, never a bare status a generated
  client cannot decode. The sandbox-agent routes and the tunnels answer in the
  API's error shape (`{"error": …}`, `writeSandboxAgentProxyError`); git and a
  box's ports in plain text (`writePlainProxyError`), which git and a browser
  show as it is. The transport's error is only logged. An answer the pool did
  send, its own 502 included, is handed on as it is.
- An exec attach with no body first waits out a pool it cannot reach
  (`poolOutageRetry`), tried again every second for up to 30 seconds from the
  first try, inside the caller's context. What it waits out is a connection
  that could not be made or was cut, or a 502, 503 or 504 that is not in the
  API's JSON error shape: a front's (boxd's edge, an egress proxy), never the
  pool agent's or sandbox agent's own answer, which is handed on at once as
  above. Its sandbox is already usable (ADR 0039 tier 1, which polls since
  ADR 0081), so that is a hop on the way cutting every connection to the pool
  for a few seconds (#1218). The attach tries its own path rather than
  waiting for the pool's control-plane channel to reopen: it does not ride
  the channel (it is its own HTTPS connection to the agent's URL), and a pool
  that dials its control plane has no channel to wait for. No other route
  waits: the reads want an answer now, and a request with a body sends the
  client's stream once.

### Pool Host Console

`/api/projects/{projectId}/pools/{poolId}/console` is hand-wired next to the
proxies above but is not one of them: nothing is forwarded to a pool agent. The
control plane terminates the websocket itself and carries `pkg/execstream/frame`
between the client and what the provider runs on the pool host
(`server/providers/DESIGN.md#pool-host-console`): one command, whose frames it
pumps, or the agent's terminal helper, whose frames it relays unread. A command
answers on a host whose pool agent never came up — the case an operator opens
one for — and a terminal on any host where provisioning placed the agent.

That is also why it takes no pool-agent token scope: there is no pool-agent
request to scope. Authorization is `ProjectAuthorizer` alone, which today makes
any project member able to run a command as root on that project's pool hosts.
It is an administrative capability waiting on an administrative role
(docs/adr/0051).

The route accepts and validates the WebSocket handshake and Origin before
opening any provider process. Provider failures are reported as error frames.

A console with no `command`, or with `tty=true`, is a terminal (ADR
26-12-11-469): the provider runs the agent's console helper on the pool's host
(`agentlayer.ConsolePTYCommand`, `sandbox-agent/consolepty`), which makes the
pty and speaks `pkg/execstream/frame` itself, and the route copies bytes both
ways without reading them. `rows` and `cols` are checked before the upgrade.
The client is read apart from the writes to the helper, so its leaving closes
the console whatever the helper is doing; so do the request's context, the
helper's output ending, and a write to the helper failing (it never closes its
stdin, so a refused write means it is gone). The helper holds typed input in a queue of its own
(`pkg/execstream/inputqueue`), so it always reads its stdin, and never drops
any: past 8 MiB its program left unread it ends the console, saying why. Client
input waiting on the exec's transport is bounded the same way, and past it the
console is closed. A helper that wrote nothing before its output ended never ran: the route sends
an error frame from its exec's status (127: no agent placed; 2: an agent from
before the helper) or the first line of its stderr. One-off commands do not
need the agent, and are what still works on a host without it.

Otherwise the console runs the argv its repeated `command` query parameters
give, over pipes (ADR 26-12-04-307). The provider returns
`sandbox.Stream`; the handler drains stdout and stderr concurrently into
serialized frames, forwards stdin EOF and signals (with no terminal, a
client's Ctrl-C arrives as a Signal frame), and waits for the command's actual
exit status. Stdin is written on its own goroutine behind a short queue, so a
write that blocks or fails holds up no Signal frame until that queue is full;
after a failed write, later input is dropped. A client that leaves closes the
stream, which ends the command, except while that queue is full: frames are
not read again until the command takes its stdin, since dropping input would
cut a large piped stdin short, so a command that neither reads its stdin nor
prints runs on until it ends. Two things still end the session in that state:
the command's output ending, and the request's context ending (a revoked
peer's streams are canceled that way), which closes the console.

`get-http-audit` reads one exchange in full from the pool that recorded it; the
pool is in the path because a record ID is only unique within it.

The `after` parameter on `list-http-audit` is one cursor per pool, written
`poolId:http_<row>`. On `list-socks-audit` it is `poolId:socks_<row>` and on
`list-dns-audit` `poolId:dns_<row>`. Each trail refuses the others' cursors, and
the handler refuses a malformed one rather than
ignoring it:
a dropped cursor silently restarts a follow from its time bound and re-prints
what it already showed.

### Pool Snapshot Builds

`/api/projects/{projectId}/pools/{poolId}/snapshot-builds/{key}/{logs,exec}` are
hand-wired beside the console, and unlike it forwarded to the pool agent,
which alone holds a build's box on every runtime
([ADR 26-11-23-004](../docs/adr/26-11-23-004-a-snapshot-build-reports-its-progress-and-an-admin-reaches-it-through-its-pool.md)
§4). The server keeps nothing of a build: `key` is the pool's, as
`.../pools/{poolId}/snapshots` lists it ([Live Pool Reads](#live-pool-reads)).

- `logs` is a streaming GET (`feature`, `tail`, `follow`) the provider
  forwards with a `snapshot-build:read` token and the server copies through,
  flushed, closing it when the client leaves.
- `exec` accepts the client's WebSocket, then dials the pool agent's with a
  `snapshot-build:exec` token (`DialSnapshotBuildExec`) and copies frame bytes
  both ways unread. Its query is the console's: no command, or `tty=true`, is a
  terminal (`Terminal` in `ConsoleOptions`), which the pool agent makes with the
  box's own agent. A refusal is an error frame.
- An agent too old for the routes answers the router's text/plain 404, which
  becomes a 409 about the pool, not a missing build.
- Authorization is `ProjectAuthorizer`, as the console's. Neither has a
  legacy `/api` alias.

### Live Pool Reads

Three routes ask the pool agent and store nothing
([ADR 27-01-01-163](../docs/adr/27-01-01-163-a-pools-snapshots-and-a-boxs-processes-and-status-are-read-live-not-reported.md)):
`GET .../pools/{poolId}/snapshots`, `GET .../pools/{poolId}/processes` and `GET
.../sandboxes/{sandboxId}/processes`. They are ordinary OpenAPI operations.

- **The pool agent answers each one from its own records**, so none reaches a
  sandbox or starts one. Each request waits at most 10 seconds. A pool that
  cannot be reached is an error and not an empty list.
- **`Pool.liveReads` is the only signal that a pool answers.** The pool agent
  sends it on each status, and `sandboxPoolView` copies it. A client without the
  signal reads the stored report, which an older agent still fills. Do not read
  the signal from a missing field or from a failed call.
- **An agent too old for the routes** answers a plain-text 404, which becomes a
  409 that says to upgrade the pool.
- **A command line can hold a secret.** A member reads the processes of their own
  sandbox, and an admin reads any sandbox's or a whole pool's. A sandbox and a
  workload read none. The server applies the same rule to the stored copies
  (`withoutProcesses`) and to `agent/status` (`dropStatusResources`).
- **A snapshot's failure text can end with its build's output.** A caller below
  `project_member` gets the withheld text in its place, from the route and from
  the stored copy (`RedactPoolSnapshots`). A sandbox's `startedFrom.reason` can
  quote the same text, so it is withheld from the same callers, and from a
  sandbox and a workload (`redactSandbox`).

### Pool Proxy Audit Recordings

`/api/projects/{projectId}/pools/{poolId}/audit/http/{exchangeId}/{artifact}`
streams a body or upgraded stream the pool proxy recorded beside an audit row
(ADR 0130 §5). It is hand-wired beside `list-http-audit` for the transfer
routes' reason: the body is unbounded opaque bytes the generated scaffold would
buffer. The pool is in the path because a row ID is only unique on the pool
that recorded it, and `?sandboxId=` narrows the read the way the list's does.
The recording is served as an attachment with `nosniff`, since it is what some
service answered a discobox and must never render as this server's page, and a
read that fails part way aborts the connection rather than ending a truncated
body cleanly.

### Pool Host Logs

`/api/projects/{projectId}/pools/{poolId}/logs` is hand-wired for the same
reason as the console and shares its authorization story, but it is a plain
streaming `GET`: the bytes travel one way, so there is no framing and no
websocket. `?tail=` bounds it and `?follow=true` keeps it open, and each write
is flushed so a followed log arrives live rather than when the buffer fills.

Two things are the handler's own:

- The body is the host's log and nothing else. What was opened —
  a guest serial console, a Docker daemon journal — is named on
  `X-Discobox-Pool-Log-Source`, because there is no uniform pool host log
  (`server/providers/DESIGN.md#pool-host-logs`) and the bytes alone do not say
  which record they are. Errors after the first byte end the response rather
  than appending an explanation into the log.
- The client disconnecting closes the stream. That is what stops the driver —
  a `journalctl` on the pool host, a guest process over a VM's session — and a read
  of an idle followed log blocks until the next line, which may never come, so
  the handler cannot wait to notice on its next write.

### Sandbox Events

`/api/projects/{projectId}/events` is the project's sandbox state changes as
server-sent events ([ADR 26-10-29-316](../docs/adr/26-10-29-316-sandbox-state-changes-are-a-resumable-event-stream.md)).
It is documented in `server.yaml`, `stream-sandbox-events`, with the event data
as `SandboxEventData`, and hand-wired (`sandbox_events.go`) because each event
is flushed as it is read, which the generated handler's one write cannot do;
the generated handler answers 501. It is authorized as any project route is,
for a member or a sandbox principal with the project's listing capability.

The handler takes the cursor from `Last-Event-ID`, or `lastEventId` for a first
connection, and polls the stream the sandboxes service opens
([`resources/sandboxes/DESIGN.md`](internal/resources/sandboxes/DESIGN.md#state-changes-are-a-stream))
every 500ms. It sends `retry:` once, the stream's cursor as an ID-only event
whenever it stands past the last event sent (after a replay, or in a quiet
spell in place of the ping), and a `: ping` comment after 15 idle seconds. An error after the first byte ends the response, and the client
resumes from its cursor.

### Pool Guest Image

`POST /api/projects/{projectId}/pools/{poolId}/guest-image` is hand-wired beside
the console and the host log for the same reason: it goes through the provider
driver rather than the pool agent, and it streams. It rebuilds the guest image
the pool's backend boots, on that pool's own host (ADR 0062 §7); `?source=`
names a checkout to build from and `?restart=true` restarts the host onto the
result. The destination is sent as `X-Discobox-Guest-Image-Destination` before
the build starts; a failure arrives as the `X-Discobox-Guest-Image-Error`
trailer, because the status was written long before the build ends. The client
disconnecting closes the build.

### Discobox Export and Import

`GET /api/projects/{projectId}/sandboxes/{sandboxId}/export` and
`POST /api/projects/{projectId}/sandboxes/import` move a discobox between
servers (ADR 0123). They are hand-wired for the reason the git proxy is: each
body is an opaque stream of unbounded length, which the contract cannot describe
and the generated scaffold would buffer — and what is in it is a whole workspace.

Unlike the proxies above, neither is a reverse proxy. The server composes the
archive (`internal/sandboxexport`) around the tree it gets from the pool agent,
and takes it apart again on the way in, so one implementation decides what a
`.dbox` is and a client only ever moves bytes.

- Export refuses a running discobox before the first byte, because after it the
  refusal could only be a corrupt tar. The client disconnecting closes the
  stream, which is what stops the export behind it. The tree is read by the
  sandbox's own agent, in its pinned image (ADR 0129), so the server sends that
  pin with the request. A failure after the
  first byte aborts the connection (`http.ErrAbortHandler`): returning would
  have `net/http` end the chunked body cleanly, and the client would keep a short
  archive as a whole one.
- Both archives end with `SHA256SUMS` (`tarsums`, ADR 0123 §8), and each hop
  writes its own only after verifying the one it read. Import answers a `.dbox`
  whose sums are missing or wrong with 400.
- Import answers with `{sandbox, warnings}` rather than a bare sandbox: a secret
  this project has no equivalent of does not fail the import, and a client that
  only saw the sandbox would learn it is missing from inside the harness.
  `?name=`, `?pool=` and `?harness=` are the caller's overrides.

### Proxy Scopes and Authorization

Proxy handlers must request the narrow pool-agent token scopes
(`internal/auth/poolagent`) needed for the flow. The git proxy requests
`sandbox:write` for `receive-pack` and `sandbox:read` otherwise, because Git
HTTP is method- and service-specific. The sandbox HTTP port proxy requests only
`sandbox:http`; pool-agent support for this route must require that scope
rather than accepting the broader sandbox read/write scopes. The exec proxy
requests `exec:read` for reads (execs, services, harness hooks, a terminal's
screen, a terminal wait, a POST only for its body, and the provisioning log,
which is a process's output, ADR 26-11-25-752 §5) and `exec:write` for
create, delete, start, stop, restart, terminal input, and reprovision (running
the sandbox's failed provisioning again, ADR 26-11-11-560); attach requests both,
because attach streams carry input, resize, and signal frames. The files API
(stat, list, read, write, mkdir, remove, move, copy under `.../files/`, ADR
26-10-22-499) is forwarded on the same path with scopes of its own:
`files:read` for a stat, a listing and a read, which are `read` uses, and
`files:write` for the rest, which are actions. Its routes are told by the
route chi matched, so an exec named `files` is still an exec. The TCP tunnel proxy
requests only `tcp:connect`, the scope ADR 0024 §3 defines for it, and the UDP
tunnel proxy only `udp:connect` (ADR 0109).
The box's Rex route and the project's Rex endpoint request what attach does,
`exec:read` and `exec:write`: a Rex client reads and types into the box's
terminals.

### A Project's Rex Endpoint

`/api/rex/{projectId}` (`internal/rexproject`) is one Rex server to a Rex client,
whose sessions are the project's boxes: it answers what is about the project
and routes the rest to each box's Rex route
([ADR 26-12-08-817](../docs/adr/26-12-08-817-rex-server-runs-every-terminal-and-exec-in-a-box-and-the-sandbox-agent-keeps-its-api-over-it.md) §9).
See [`internal/rexproject/DESIGN.md`](internal/rexproject/DESIGN.md).

### Reads of a Sandbox That Is Not Running

Some exec-proxy reads are answered only while the sandbox runs, and never start
it ([ADR 26-12-31-025](../docs/adr/26-12-31-025-a-sandboxs-periodic-reports-live-in-tables-of-their-own.md) §6): listing execs, services or tools,
reading one exec or service, a terminal's screen, the provisioning log, and the
sandbox's status. Reprovision follows the same rule, though it acts
(ADR 26-11-11-560 §5).

The pool agent refuses them for a sandbox that is not running and marks the 409
with `X-Discobox-Sandbox-Not-Running`. The proxy
(`sandbox_agent_terminals_proxy.go`) replaces that refusal with its own 409
(`SandboxService.SandboxNotRunning`). The message says that the sandbox is not
running, that the read does not start it, and how to start it. For a sandbox
that is starting or being repaired, it says to try again. The server keeps no
copy of what these reads answer.

`GET .../agent/status` is the sandbox's whole status, as its agent computes it
now. The row's `runtime.agentStatus` is the reduced one that the pool reports
(`pkg/agentreport`), which has no ports. `only=ports` asks for the ports alone.
The proxy removes `resources` from the answer to a sandbox or a workload
(`dropStatusResources`), because it holds command lines. An answer that it cannot
decode becomes an error and is not passed on.

```mermaid
sequenceDiagram
    participant C as client
    participant S as server proxy
    participant P as pool agent
    participant A as sandbox agent
    C->>S: GET .../agent/execs
    S->>P: proxied (AcquireRunningSandboxHTTPClient)
    alt sandbox running
        P->>A: forwarded
        A-->>C: live answer
    else not running
        P-->>S: 409 + X-Discobox-Sandbox-Not-Running
        S-->>C: 409, not running
    end
```

The pool agent decides, not the row: `runtimeState` lags an action that has
just started the sandbox. The row is consulted only when the pool is not
reachable, where a sandbox recorded as stopped is refused as not running.
Every other route is proxied as before, and is what starts a stopped sandbox.

Authorization must be decidable from request attributes available before body
interpretation: authenticated principal, method, route/path parameters, query
parameters, headers, and resource ownership loaded by those attributes. Do not
require request-body fields to decide whether the caller may access the target
resource; put authorization identity in the URL or other request metadata instead.

There is no exception for a pool. Its maker records the key its box made
before its agent starts
([ADR 26-10-24-953](../docs/adr/26-10-24-953-every-box-is-provisioned-from-an-ordered-list-of-bundles-and-a-pool-is-a-box.md)
§4), so every pool-agent request carries the authenticated pool principal,
such as `/api/pool-agent/{poolId}/status`; the actions a pool principal may reach
under `/api/pool-agent/{poolId}/` are an allowlist in `internal/auth`.

Enrollment happens each time a pool's maker makes its box, at create and at
repair (`poolruntime.ProvisionBox`), not at an agent start. The box keeps its identity
key on the pool's durable storage, so a remade box prints the same key and
enrolls it again, and a restarted agent signs with it as before; the agent
never makes one.
Agent-observed sandbox state is reported at
`/api/pool-agent/{poolId}/sandbox-states` under the same pool-principal rule; the
sandbox IDs are runtime evidence, not user authorization input.

## Delivering and Re-delivering Source (`discobox push`)

The pool attempts anonymous HTTPS pulls during create (ADR 26-10-23-948).
Delivery results are recorded per source; clients push what they hold or
answer a failed pull. A user's credential may be lent for one synchronous
`POST …/sources/{slug}/pull`, never persisted or lent by a sandbox. The sandbox
can start once all sources have arrived. Details live in the
[sandboxes design](internal/resources/sandboxes/DESIGN.md).


A source's commits arrive over the `git-origins` proxy above: create's
delivery (a pin, then a push of what the pin could not create) and every later
`discobox push` (ADR 0058) write the same origin on the pool — the source's
namespace of the pool's cache of its remote
([ADR 26-10-10-545](../docs/adr/26-10-10-545-git-reaches-a-pool-only-from-a-client-and-is-cached-there-per-remote.md)),
which the sandbox fetches as its `discobox` remote, or, for a sandbox created
before that, a bare repository of its own, which it fetches as `origin`. Only
delivery at create involves the control plane's state machine —
`CompleteSandboxSourcePush`, and `awaiting_source` when the sandbox is
provisioned before that report arrives. A re-push is transport and nothing
else: no phase, no completion call, and no server-side validation of what was
pushed. The server never runs Git: it stays a byte proxy, as it is for the
worktree route.

- `AcquireSandboxHTTPClient` is the one way into a sandbox, and takes what the
  request is for. For every use it checks that the sandbox exists and is not
  being deleted and that its pool has current ready health (`Pool.IsReady`).
  For an action it also waits for a sandbox that is not usable yet, has the
  pool start it, and repairs it once if it failed and has no container
  (ADR 26-10-12-711). Power state never refuses a request: the pool agent
  starts a stopped sandbox, in the process that can see its container.
- **Every token a sandbox client lease carries names its caller** ([ADR 26-12-21-903](../docs/adr/26-12-21-903-an-exec-records-its-caller-from-a-claim-the-server-signs.md)).
  `AcquireSandboxHTTPClient` takes it from the principal it authorized
  (`auth.Principal.ExecCaller`). `AcquireSandboxHTTPClientForServer` names the
  server, with the use's `Trigger` as the reason. The provider's
  `AcquireHTTPClient` requires it, and the token manager signs it.

## Configuration

`releaseManifest` (`DISCOBOX_RELEASE_MANIFEST`) selects a complete runtime image
set independently of the server binary version. It takes precedence over image
settings, disables development image sync, and supplies harness seeding and
provider image pins from the same inventory. Startup stages those images before
service initialization and exposes the download phase through startup health.
See [release manifests](../pkg/releasemanifest/DESIGN.md).

`config.Load` resolves three layers in order: literal defaults from struct
tags, then the configuration file, then the environment. The environment wins
(ADR 0096).

```mermaid
flowchart LR
    defaults["defaults (struct tags)"] --> file["server.yaml"]
    file --> env["environment"]
    env --> computed["computed defaults for what nothing set"]
    computed --> validate["validate"]
```

The file is `<XDG config home>/discobox/server.yaml`, or whatever
`DISCOBOX_CONFIG_FILE` names; an empty value reads none. Its path comes from
the environment and cannot come from the file, because `configDir` is itself a
setting. A missing file at the default path is not an error — the environment
alone configures a server completely — but a file `DISCOBOX_CONFIG_FILE` names
that does not exist is. `discobox admin server --config-file` sets that
variable for the server it runs; the server itself takes no flags.

Startup logs which file was read. When there is none at the path looked in, the
server rewrites `server.example.yaml` beside it (unchanged content is left
alone), so the reference an operator finds always matches the server running.
Nothing is written beside a file that exists, and a reference that cannot be
written is logged, not fatal.

`config.Config`'s struct tags are the source of truth. `yaml` is the key, `env`
the overriding variable, `default` the literal default, `doc` the
description and `example` a sample value (YAML, `-` for deliberately none); a
field tagged `yaml:"-"` is derived rather than configured. A setting with no
literal default and no boolean type must carry an example, and every example
must decode as its setting's type.
The walk over them — decode, environment overlay, reference and schema — is the
root module's [`configfile`](../pkg/configfile), shared with the CLI's
`client.yaml`. `internal/config/genschema` emits two artifacts from the same
walk the loader binds, so a setting cannot be loadable and undocumented: `server/config.schema.json`
for an editor, and `server/server.example.yaml`, the commented reference listing
every setting at the value it has when nothing sets it. `task verify` fails when
either is stale.

The reference renders "unset" as a bare key rather than an empty value, because
`archiveRetention: ""` is not a duration and `dataDir: ""` would claim the
operator chose the empty string. A key with nothing after it is YAML null, which
the loader reads as saying nothing — so the whole file can be uncommented and
still configure exactly the server that no file configures, which is what a test
asserts.

Decoding is strict: a key nothing defines fails startup naming the key and the
file. That is the capability the environment cannot offer, and the reason the
file exists at all.

A retired key is read for one release and refused from the next (ADR
26-10-16-423 §10, as amended). It keeps a field, so a file that sets it still
loads; `Load` adds one entry per retired key the file sets to
`Config.Warnings`, which startup logs beside the file it read.
`defaultSandboxImage` and `defaultSandboxImageDigest` are retired and mean
nothing: no harness is an image and no sandbox runs one of its own, so they
have no environment variable either. `discobotPublicKey` is retired too: its
value is never parsed, and it does not count as a way in for `authRequired`
(ADR 26-12-29-690 §3).

Presence is read from the YAML node rather than from the resulting values,
because a field set to its zero value and a field left out mean different
things — `archiveRetention: 0s` is a window that purges on sight, and no key at
all means the package default stands.

`projects` is the one setting that is resource state rather than process
configuration: the gateways (ADR 26-10-17-271) and the providers (ADR
26-12-21-261) the server keeps on a project, keyed by `default` or a project
ID. No environment variable sets it.
`Config.GatewayRoutes` validates the gateways with `proxy/gateway` at load, so a
gateway the API would refuse stops the server, and hands the `default` entry
over apart from the ones named by ID. At load, the config package checks only
the shape of a provider entry. `Config.ConfiguredProviders` reads each
provider secret from its file or its `DISCOBOX_PROVIDER_SECRET_*` variable
once, in `server.Run`, and a secret that cannot be read stops the server. The
config package never decodes a secret's value into an error message. The
gateways service and the providers service apply these entries (see
[resources](internal/resources/DESIGN.md)).

Four OpenTelemetry variables are read by hand rather than bound:
`OTEL_METRICS_EXPORTER`, `OTEL_TRACES_EXPORTER` and `OTEL_LOGS_EXPORTER` name
an exporter, and `OTEL_METRIC_EXPORT_INTERVAL` counts milliseconds, all fixed
by that specification. The file spells them as booleans and a duration.
`logOutput` (`DISCOBOX_LOG_OUTPUT`) is bound like any other setting: `console`,
`otlp` or `both`, default `both`. It only narrows what `otelLogsEnabled` turns
on. With log export off the console is the one output there is, and `otlp` is
refused at load, since the server would log nowhere.

Settings the server holds on a provider's behalf travel as
`dockerworker.ServerDefaults` and `FactoryOptions`, not as environment reads
inside the provider. The one variable that stays a variable is
`DISCOBOX_IMAGE_RETENTION` **on a pool agent container**: that is a wire
between two processes, and the pool agent is a separate binary with its own
contract.

## Listen Endpoints

The server binds local IPC — `unix://` or `npipe://` — and nothing else unless
`DISCOBOX_SERVER_LISTEN` names more. A TCP listener is a machine-wide surface
(and on Windows a firewall prompt) that is opted into, never implied; `PORT`
only supplies the default port for an HTTP endpoint that was asked for.

`DISCOBOX_SERVER_LISTEN` is a comma-separated list, and local IPC is added to
whatever it names unless it names one itself, so a server is never left with
no endpoint the CLI can reach. Each scheme's bare form means the address this
machine derives rather than one the operator chooses: `unix://` and `npipe://`
are the default socket and pipe, and `iroh://` is the server's own identity,
the key kept sealed in its database. `unix://,iroh://` therefore reads as "where I always listen, plus
iroh".

An iroh endpoint is logged once, as `discobox://` and this server's peer ID
(ADR 0097). That is the whole address: no query string, no direct addresses,
and nothing that names the transport. `iroh://<peer-id>` names the same server
for anyone debugging the transport, and both are accepted wherever an endpoint
is.

Direct addresses are not part of the address. Discovery resolves a peer ID on
its own. For a peer that cannot use discovery, the startup log prints a second
line beside the address — `without discovery, dial …`, the same address with
this host's direct sockets attached as `?addr=` parameters (`irohFallbackURL`,
ADR 0097 §3) — which `Parse` accepts.

Whether reaching an endpoint is enough is one setting for the whole server,
never derived from a transport. Unset (the default, single-user mode), every
listener answers a request with no credential as the default user. Set,
`authRequired` (`DISCOBOX_AUTH_REQUIRED`), every listener — local IPC, HTTP,
iroh — answers only a proven identity: an enrolled iroh peer (the CLI over
iroh, rechecked per request), an OIDC bearer from a workload or person, and
the pool and sandbox callers' own credentials (ADR 26-10-07-005; [auth](internal/auth/DESIGN.md)).
Startup requires a trusted workload issuer or an iroh endpoint in `listen`. A people issuer needs `authRequired` and an iroh endpoint,
because the operator then connects over iroh
([auth](internal/auth/DESIGN.md#people)). A starting
server cannot then ask the one it replaces to shut down (`/shutdown` is the
default user's), so that one must be stopped first.

### The Server's Own Peer ID

`GET /api/server/peer` serves this server's peer ID, resolved when the iroh endpoint was
configured (ADR 0098), and beside it `irohListener`: what the listener is doing
right now (see Transport Logging and Reach). It is the same shape as `GET /api/ssh`
— a server telling a client who it is, over the transport that client already
has — and it exists because the alternative was grepping the startup log line.

Every server has one, whatever it listens on (ADR 0117). The key is a
`server_state` row, `iroh_endpoint_key`, whose private half is sealed in the
keyring's `server` scope beside the pool-agent issuer key (ADR 26-11-24-664),
so it is backed up and moved with the database, not the data directory.
`configureIroh` loads or creates it on every start, once the database and
keyring are open, binding nothing; a key file an earlier release left in the
data directory is imported once, keeping the peer ID, and removed. A file
that cannot be removed (a read-only mount) is logged as an error on every start
and does not stop the server: the row is the identity, and the file is checked
against it each time. Only the
iroh endpoint — the native library, the UDP socket, the relay, admission — is
set up when a listen endpoint names one, and it binds then, after every other
listener: the others bind before the database opens and answer with the
startup status, and so does the iroh endpoint from when it binds. So a server reached over a socket or
http still has an identity a client can record, and adding `iroh://` later
keeps it. Over those transports the ID is the server's word rather than
something the connection proved (ADR 0117 §3). `serverPeer` refuses to report
the zero ID, which renders as a well-formed address that reaches nothing.

The key is created once. Concurrent starts use the first committed row,
so they share the same identity.

Unlike `GET /api/ssh` it is **authenticated**. `/api/ssh` is public because
`ssh-config` reads it before any credential exists; nothing needs a peer ID
before authentication, and a public path is a decision to defend forever. It is
listed in `authenticatedAllowedPaths` for the same reason `/api/peers` is: the
resource is server-scoped, so no narrower authorizer applies.

The startup log line remains the only way in for the case ADR 0052 §6
described and this route cannot serve: a client whose *only* transport is the
iroh endpoint it is trying to find.

### The Server's Name

`GET /api/server` serves `name`: the `name` setting (`DISCOBOX_SERVER_NAME`),
which defaults to this machine's hostname (ADR 0116 §2). It is what a client
offers when it registers this server, and nothing else reads it — it need not
be unique, and a client may register the server under a name of its own.

It is a setting rather than something the API can change, so there is one
place that decides it. It is not part of `GET /api/server/peer`, because a server that
does not listen for peers still has a name. Authenticated, and listed in
`authenticatedAllowedPaths`, for `/api/server/peer`'s reason. An unnamed server — no
setting and no readable hostname — omits the field, and a client names it after
its address, as it does a server that predates the route.

### Transport Logging and Reach

An iroh connection fails in layers and reports only the top one, so
`iroh.logLevel` (`DISCOBOX_IROH_LOG`: off, error, warn, info, debug, trace)
turns on the transport's own account of itself — bind, listen, accept, refuse —
and sets iroh's internal tracing to the same level. One setting for both,
because two knobs for one question is one too many, and both write to this
server's log, which for an autolaunched server is the file
`discobox admin server logs` prints. The client has the same knob as
`discobox --iroh-log`, and `discobox admin server status` asks the same
question from the other end (see [cli](../cli/DESIGN.md)).

Separately and always, a server that listens on iroh watches whether its
listener has a relay (`irohd.ListenerWatch`). A peer ID is resolved through a
relay, so a server without one is reachable only from networks that can route
to its sockets directly — a working deployment, and a completely different one
from what its address implies. The watch polls every 15 seconds in the
background, logs the first reading at startup and every change after it (lost
its relay, back on one and after how long), and serves the latest reading on
`GET /api/server/peer` as `irohListener` — so an operator who reaches the server by any
transport can ask about the one that is broken. It is a report and not a step;
nothing waits on it.

### The Port Survives a Restart

The iroh endpoint asks for the UDP ports it had last time. `irohd` keeps the
bound sockets in `<data dir>/iroh_sockets` and offers them back through
`IrohConfig.PreferredBindAddrs`; the endpoint reports what it actually bound
through `IrohConfig.Bound`.

The port is the one part of this server's address a peer ID does not carry and
discovery does not publish, so a client learns it only by connecting, and
remembers it (see [cli](../cli/DESIGN.md#a-client-remembers-where-a-server-answered)).
A fresh port on every start throws that memory away at the moment every client
is reconnecting, which sends all of them back through the relay at once.

- It is a **preference, not configuration**. iroh has no "this port or any":
  a socket given a port gets it or fails the whole bind. So the endpoint binds
  again when it has to, ending on the ordinary bind with fresh ports, and a
  port taken while the server was down costs the old port, never the listener.
- It remembers ports, not which sockets exist. The remembered sockets replace
  iroh's default set rather than adjusting it, so the endpoint first binds
  every family the default asks for — a remembered port where it has one, a
  fresh one where it does not — then the remembered set as recorded, then the
  ordinary bind: up to three attempts, each milliseconds. A start where IPv6
  failed once therefore does not pin the server to IPv4, and a host with no
  IPv6 at all pays for one failed attempt on every start.
- The file is all or nothing, so a torn one offers no ports rather than half.
- Losing a remembered port is logged, because that restart is the one every
  client pays for. Gaining a socket the last start could not bind is not.

A fixed, operator-chosen port is a different feature, and it replaces this
one. `iroh.bindAddrs` (`DISCOBOX_IROH_BIND_ADDRS`) names the UDP sockets the
endpoint binds, for a server reached on a port somebody else fixed: a
container runtime publishes one UDP port, and neither a fresh port nor a
remembered one is it. Set, the server passes those sockets as
`IrohConfig.BindAddrs` and offers no preference, because a preferred socket is
tried first and the remembered port would win; a socket that cannot be bound
fails startup instead of falling back. It is a setting rather than part of the
`iroh://` endpoint because an address names an identity, not a socket. Each
address is checked when the configuration loads (a port, an unspecified or
unicast IP, no zone, no IPv6 link-local), since iroh takes it as a string and
would bind something else or nothing. The bound sockets are still remembered,
so a start after the setting is removed prefers the configured port; a
remembered port the start did not offer is not logged as lost.

## Peer Admission

Which peers may connect is two layers, and `internal/irohd` owns both (ADR
0095). `Admission.Authorize` is the accept-time hook, consulted before any HTTP
exists. A peer ID is written one way everywhere — the address, this file, the
API, the database — so two of them can be compared by eye (ADR 0097 §5):

The identity it is consulted about is the one the peer *claims*, which is not
always the one it dialed from. A client on the `discobox/http/1+cert` ALPN
presents a certificate binding its ephemeral endpoint to an enrolled identity,
and `endpoint` verifies that binding before the policy sees anything (ADR 0104).
So the allowlist below still admits an identity, never an endpoint, and it is
asked exactly once — about the enrolled issuer for a certificate-bearing peer,
and about the endpoint itself for every client that dials the plain ALPN.

```mermaid
flowchart TD
    accept[iroh accept: peer ID proven] --> alpn{"certificate ALPN?"}
    alpn -- no --> file
    alpn -- yes --> cert["read certificate; verify signature,<br/>subject == this endpoint, not expired"]
    cert -- bad --> refuse
    cert -- good --> file
    file{"claimed ID in &lt;data dir&gt;/authorized_ids?"}
    file -- yes --> admit[admit]
    file -- no --> row{"enrolled in peers?"}
    row -- yes --> admit
    row -- no --> refuse["refuse; the reason is the QUIC close"]
```

The file is the operator's way back into a server whose API is what they are
trying to reach, and is deliberately unreachable from that API. The table is
the managed layer, served by `/api/peers` and `discobox admin peer`. Both are
read per connection, so enrolling takes effect on the next dial without a
restart. They are read again per request, by `auth.IrohPeerAuthenticator`,
so revoking also refuses an established connection's next request. What a
peer already holds open ends too (ADR 26-12-10-585): `auth.HoldIrohPeerRequests` registers each
request authenticated as a peer with the gate (`Admission.Hold`), which
re-checks every peer holding one when a peer is revoked through the API
(`Admission.Recheck`) and every 15 seconds otherwise (a line removed from
`authorized_ids`), and cancels a refused peer's requests. An event stream
ends with its request; so do an attach, tunnel or SSH connection, whose
handlers close the hijacked connection when their request ends. A re-check
that cannot answer (an unreadable store) ends nothing. The re-check runs only
while some peer holds a request open.

The gate is built with its store (ADR 26-12-23-131). `configureIroh` runs once
the database is open and migrated, before `NewApp` builds the services
(ADR 26-11-24-664 §3), and is handed the store the identity is read through,
so an enrolled peer is admitted from the moment the endpoint binds. Like a
peer in `authorized_ids`, it then reads the startup handler's 503 until
`NewApp` returns. That store is on the current-read handle rather than the app
store's read pool: a replica there could lag behind a revocation and leave the
re-check it asks for finding the peer still enrolled.

Enrollment is authorized for any authenticated principal, on every listener the
router serves; see [auth](internal/auth/DESIGN.md) for what that costs and why
it is accepted.

Every accept outcome is logged by `endpoint`'s admission hook, because that is
the one place all of them pass through: a server whose log records only
refusals cannot answer "did that client get in at all". Refusals are at `warn`,
admits at `info`, and both are silent unless `iroh.logLevel` turns them on.
The policy itself logs, always, only what it alone knows: an allowlist or
enrollment table it cannot read, and a peer refused for not being enrolled.

A line in `authorized_ids` that does not parse is skipped and **logged** with
its file and line number, once at startup rather than per connection. The
tolerance is `authorized_keys(5)`'s, so one typo does not refuse every other
peer; the logging is what stops a file written before peer IDs replaced hex
from silently costing an operator their break-glass access (ADR 0097 §6).

Nothing in the system requires HTTP. Pool backends reach the control plane over
whatever transport their guest can dial — see
[providers](providers/DESIGN.md#control-plane-reachability) — and the CLI dials
the local socket directly, bridging it to a loopback HTTP address only for the
git subprocesses that cannot speak anything else (see [cli](../cli/DESIGN.md)).
`cfg.Listen` reaches providers only as the socket the default libkrun pool is
seeded with. A backend whose transport only dials inward, and a Docker or
remote pool with no `controlPlaneUrl` ([ADR 26-10-30-875](../docs/adr/26-10-30-875-a-remote-pool-reaches-its-control-plane-over-a-channel-the-server-opens.md),
[ADR 26-12-02-625](../docs/adr/26-12-02-625-a-docker-pool-reaches-its-control-plane-over-the-channel-and-binds-only-state-from-the-host.md)),
has the server open connections into the guest instead;
`internal/transport/carrierhub` serves the same router over them as one more
listener. Every connection on it is a pool's (`carrierhub.Conn`), and the
auth chain holds each request on it to that pool's routes.

`task dev` opts into no other API transport. It binds the local socket every
other server binds, plus `iroh://` (unless `DISCOBOX_DEV_IROH=0`), which every build
carries (ADR 0067), so `discobox`
reaches a development server with no `--server` and the dev loop runs exactly
the transports users get. A tool that needs a URL asks for one in
`DISCOBOX_SERVER_LISTEN` — from the
environment, not from the env file, which godotenv loads and which does not
replace a variable already set. Its one TCP listener is the token-guarded
loopback pprof listener ([Runtime Observability](#runtime-observability)),
which serves no API.

`endpoint.LoadServerEnvFile` reads `.discobox-server.env`, or the file
`DISCOBOX_ENV_FILE` names, before `config.Load` reads the environment. The name
is deliberately not `.env`: a server that loads whatever `.env` sits in the
directory it was started from silently reconfigures a hand-built binary from an
unrelated project's file. Development still wants `.env` — the image watcher
writes development image tags there — so the dev loop asks for it by name
(`.wnb.yaml`, and the `run`/`debug` tasks) instead of the server guessing.

The SSH control-plane ingress (ADR 0024) binds **no listener of its own**. It is
served on the router, at `GET /api/ssh/connect`, so it is reachable wherever the API
is and there is no second endpoint to configure, publish, or firewall (ADR
0057). `GET /api/ssh` serves the host key clients pin, kept sealed in the database
(ADR 26-12-01-961), and nothing else: there is no
address to discover and no way to turn SSH off. See
[`internal/sshd/DESIGN.md`](internal/sshd/DESIGN.md).

## Startup and Readiness

Listeners bind before initialization, not after it. Opening the database,
migrating it, building the services and seeding the built-in harness configs are
all slow at least once; binding first means a client sees a server that is
still coming up rather than a refused connection it cannot tell from one that
died on startup.

The iroh endpoint is the exception: it answers as the server's identity, which
is kept sealed in the database, so it binds once the database has opened and
migrated and the encryption provider has connected, and before the services are
built (ADR 26-11-24-664 §3). Until then a starting server answers nothing over
iroh, release image staging included; from then it is served by the same
startup handler as every other listener.

`startupHandler` occupies the listeners from the moment they bind. `/healthz` answers `503` with a `health.Status` naming the step in progress.
API requests answer `503` with a safe startup-phase explanation in their
contracted error format: legacy JSON or problem JSON. The legacy route set is
derived lazily from the embedded OpenAPI contract; other paths use problem
JSON. All startup responses disable caching. Each step is logged, so a
foreground run and a polling client say the same thing.
When initialization finishes, the real router is swapped in behind the same
handler: nothing rebinds and no connection is dropped.

The **platform prerequisite** is checked before any of this — before the
singleton lock, before anything binds — because it reads the environment and
nothing else. The platform's own pool backend is the default on the host it
belongs to, so a Windows machine without WSL Containers can run no pool at all
(`providers.EnsurePlatformPrerequisites`, a no-op elsewhere), and it is a
startup failure rather than something each sandbox create discovers, because the
platform's own error for a component that is not installed names neither the
component nor the one command that installs it. Running it this early is what
keeps a wrong answer cheap: a refusal after the singleton lock would have
already asked the incumbent server to shut down, costing the user a working
server rather than only the one that will not start. A server that exits here
has not bound its listeners, so the CLI reports it from the launch log
(`endpoint.EnsureRunning`) rather than from a phase. A server with
`installDefaultProvider` off skips it: it is meant to drive remote providers,
and a pool of the platform's provider that it already has, or is given later,
meets a missing component at its first create instead.

A server that seeded **no harness** does not hand over at all. Seeding tolerates
an image it cannot inspect, because the harnesses that did seed still run;
seeding none of them leaves a project where every sandbox create refuses
(ADR 0048), so startup seeds once more and then fails naming what was wrong
with each bundle (`harnessconfigs.EnsureHarnessAvailable`) rather than
becoming ready and answering every request with the same error. Any harness
config satisfies it, so a server whose bundles are briefly unreachable still
starts on a project that seeded on an earlier boot, and one whose bundles
were unreachable only for the first pass starts on the second.

Handing over is not yet being ready. There are three states
(`health.StatusStarting`, `health.StatusUpgradingPools`, `health.StatusReady`):

| State | API | `/healthz` | Meaning |
| --- | --- | --- | --- |
| `starting` | `503` with a contract-compatible error | `503` | no router yet: the database is being opened or migrated, the services built, or the built-in harnesses checked; `phase` names the step |
| `upgrading_pools` | every route serves | `503` | a pool registered before this start has not yet been brought onto this server's agent; `poolsUpgrading` counts them |
| `ready` | every route serves | `200` | the router is serving and every such pool is upgraded — or `health.PoolUpgradeWait` (5m) ran out, and `poolsUpgrading` and a warning count those still upgrading until none is; a pool held back while its last handover drains (`sandbox.ErrPoolSlotDraining`) gets a warning of its own, apart from one stuck |

`/healthz` answers anyone, before authentication. It counts every pool, and
names only those with an error, beside that error in `poolErrors` (at most
`health.MaxPoolErrors`, by name), while it counts them (ADR 26-12-02-231);
the log names each pool and what it waits on.

`startupHandler` answers every route itself until handover, and `/healthz`
after it, from `pools.UpgradeWatch` (ADR 26-11-14-624; see
[pools](internal/resources/pools/DESIGN.md)). The router's own `/healthz`
(`RegisterHealthRoutes`) answers `ready` unconditionally and is reached only
by a router built without the startup handler, in tests. Nothing else that runs
after handover — image staging included (ADR 0069) — holds readiness back.

`health` in the root module owns the payload, because the CLI that polls it is
in another module. `Status.Waiting()` is what a client waits out;
`Status.Settled()` — ready, no pool still upgrading — is what a test waits for
after starting or upgrading a server.

## Staging a Pool's Images

A Docker pool's container runs the sandbox base image, the one image every
sandbox runs (ADR 26-10-24-953 §2), so bringing the pool up stages it: the
engine loads it from the local image cache when it is staged there
(`loading_pool_image`), and pulls it otherwise. There is no background prepull
resource or staging condition, and placement requires an active pool, so a
pool admits no work before its box is made. See
[pools](internal/resources/pools/DESIGN.md).

## Single Server Per Data Directory

One server runs against a data directory at a time, enforced by an exclusive
advisory lock on `<data dir>/server.lock` taken before the database is opened.
The lock is scoped to the data directory, not the listen endpoint, because the
database is what two servers corrupt each other over — duplicates reconcile the
same pools against each other and thrash their runtimes. An endpoint-scoped lock
would miss a second server started with a different `DISCOBOX_SERVER_LISTEN`.

Binding proves nothing about who else is running: `endpoint.Listen` unlinks a
unix socket path before binding, so the second server rebinds the path and both
keep serving — the incumbent keeps a listener on an orphaned inode, and because
`/shutdown` is addressed by path, nothing can ever ask it to leave again.
`listenWithReclaim` still retries every bind on `EADDRINUSE`, but only a TCP
bind reports it, so for the default unix-only listen set the lock is the only
guard.

A starting server requests shutdown only on its selected endpoints and waits
for the kernel lock. Accepted shutdowns and a CLI-observed automatic upgrade
handoff preserve the five-minute drain allowance, including older holders with
no metadata. A valid starting health response (HTTP 503 included) preserves the
readiness allowance. Otherwise a three-second discovery grace yields an
unreachable-holder error rather than an indefinite wait (ADR 26-11-04-074).
The CLI passes its observed upgrade handoff in `DISCOBOX_SERVER_HANDOFF`, scoped
to the endpoint it shut down. A holder whose own record says it is stopping
(below) is waited for too, with no handoff known, up to
`singletonStoppingAllowance`: its 10s drain, 30s service shutdown, the
providers' close that follows with no deadline (a libkrun VM stop alone can
take a minute), and a margin. Past it the holder is reported as stuck. A known
handoff keeps its five minutes (`health.LockWait`) even when the holder also
says it is stopping, as it does on every accepted shutdown. A holder with no
marker that cannot be reached keeps the three-second grace, started again
when a holder stops saying it is stopping while the lock is still held (a new
holder not bound yet, or a release between removing the record and
unlocking). This is wait policy, never lock authority.

Singleton refusal is atomically written to the launcher's private per-launch
error record, so a systemd-owned child can report its diagnostic directly too.
Each pass of a wait is written the same way to the launcher's wait record
(`endpoint.StartupWaitFileEnv`), which is how the CLI tells a server that cannot
listen yet from one that never came up (see the CLI's
[autolaunch](../cli/DESIGN.md)). The launcher creates both before the launch and
removes them when startup completes or fails; the server never recreates one
that is gone.

The holder atomically publishes its PID and listen endpoints in private
`server-holder.json` beside the lock, removing it before normal unlock. `Run`
republishes it with `stopping` before anything closes its listeners (a
`/shutdown`, a signal, serve failing), because from then until the lock is
released (seconds, while a libkrun pool VM powers off) the holder can be
neither reached nor asked to leave. The record is advisory: missing, malformed
and stale records cannot block a free lock or authorize shutdown. `stopping`
is read on every pass of a wait, and counts only while the lock names a
running holder (`filelock.ReadHolder`) and that is the record's PID, so a
record left by a holder killed mid-shutdown is not evidence. `Run` takes the
lock first and releases it last, after listener and database cleanup. The kernel releases it on process death, including `SIGKILL`.

## Several Servers on One Database

Two or three servers may share one PostgreSQL database (ADR 26-12-08-417).
Each keeps its own data directory, so the singleton above holds per server
and nothing changes on SQLite, where one server runs alone. The servers are
peers: each serves the whole API and reconciles, and the work only one of them
may do is coordinated in the database
([cluster](internal/cluster/DESIGN.md)).

| What | How the servers share it |
| --- | --- |
| Schema upgrade, default data, startup sweeps | `cluster.LockStartup`: a PostgreSQL advisory lock held from the upgrade until the services have started, so starts run one at a time. |
| Reconciles | The engine's claim leases; `SingleNode` only on SQLite. |
| A server's identity | `server-id` in its data directory: a restart is the same member, never its own peer. |
| A pool's control-plane channel | Dialed by the holder of `pool-channel/<pool>` (`providers/poolruntime`). |
| An OAuth secret's renewal | Under `secret-renewal/<secret>`, behind the per-process singleflight (`resources/secrets`). |
| Pool health and the upgrade watch | Reset and watched only by a server that starts with no other member live (`service.Start`). |

Each server opens at most 25 connections to the database, and keeps them open
between bursts of queries. With a read DSN, it opens at most 25 more to the
database that DSN names. A default PostgreSQL accepts 97 connections from
ordinary users, so three servers fit when none of them has a read DSN on the
same PostgreSQL server. More connections than that need a higher
`max_connections`. `gormdb` sets the limits, and its `DESIGN.md` in
`discobox-ai/x` gives the reasons.

Not shared yet, and so outside what several servers support: iroh (one
identity, #2232), local-VM providers (#2237), and a project's Rex endpoint,
whose clients and tickets are one server's (#2487). A peer revoked through a server
that does not run iroh is re-checked only on the iroh server's 15-second
pass, not at once (ADR 26-12-10-585 §2: `PeerRevoked` reaches this process's
gate only).

The servers share one iroh identity, so at most one of them may listen on
iroh. `go tool task dev:ha` (`internal/cmd/discobox-dev-ha` at the repository
root) runs the servers behind the local socket and restarts them one at a
time. Its first server also listens on iroh, unless `DISCOBOX_DEV_IROH=0`.

A deployment with iroh on one of its servers has these limits (#2232):

- Iroh clients are cut off while that server restarts.
- A box gets `DISCOBOX_ADDRESS` only when the iroh server builds its
  container. A box that another server builds has no address
  ([sandboxes](internal/resources/sandboxes/DESIGN.md)).
- `GET /api/server/peer` reports `irohListener` only when the iroh server
  answers it.
- The other servers refuse to start when the database holds a people OIDC
  issuer, and when `authRequired` is set with no workload OIDC issuer
  (`checkTrustWithoutIroh`), because each server checks only its own `listen`.
  Such a deployment can't have a people issuer, and needs a workload issuer
  before it sets `authRequired`.

A rolling upgrade holds between releases that both lease. The first upgrade
onto the release that brought leases, and a rollback from it, stop every
server first: a server from before it takes no lease, so a new one beside it
would think it started alone (ADR 26-12-08-417 §7). A server stopping on
purpose drains once it stops serving, handing its pools' channels over as
its services stop rather than after.

Upgrading onto the release that moved the API under `/api`, or rolling back
from it, also stops every server first. The pool agents and sandbox monitors of
that release call `/api/pool-agent/…` and `/api/projects/…`, which an older
server answers with `404`. A new server replaces pool agents as it reconciles
its pools, so with an older server beside it those calls fail: status reports,
credential resolution, asset fetches, and sandbox starts.
After a rollback, a box that runs the new sandbox agent still calls
`/api/projects/…`, and its box monitor fails against the older server.

A pool agent's state report may carry a `powerOperations` list, which the
server takes one release before any agent sends it (ADR 26-12-12-853 §5):
a server from before that release refuses the whole batch that carries the
list, and that pool's reports stop until its agent is replaced. So a rolling
upgrade, or a rollback, across the release that first sends it passes
through the release that first takes it, never past it in one step.
SSH identities (ADR 26-12-12-398, Consequences) hold for a server of the
release before as far as starting: the migration keeps the retired
by-variable index names over their successors' condition
(`database/ssh_identity_slots.go`), so its AutoMigrate leaves them. It does
not read an `ssh` route, though, so an `ssh-key` secret is made only once
every server runs the release that brought them, and deleted before a
rollback past it.

The release that gives a sandbox's reports their own tables
([ADR 26-12-31-025](../docs/adr/26-12-31-025-a-sandboxs-periodic-reports-live-in-tables-of-their-own.md)
§5) takes a rolling upgrade: no sandbox's reports move until the last older
server has stopped. An older server that returns after the reports have moved,
or a rollback one server at a time, works with these costs:

- The older server serves a sandbox without its agent status and resources
  until the sandbox's next report. A stopped sandbox sends no report, so it
  has neither until it runs again.
- An event that the older server records can lack the program's state, the
  window title, or the last out-of-memory kill. The first pass after the older
  server stops corrects the event.
- The older server may accept a state report that is older than one that a new
  server accepted. The next complete report, within 60 seconds, corrects it.
- `sandbox_inventories` is dropped once no older server is live. An older
  server creates the table again when it starts. One that returns without
  starting, because its lease had lapsed, cannot store an inventory or delete a
  sandbox until it is restarted.
- The older server shows no ports for a sandbox whose pool agent is already the
  new one, because the pool no longer reports them.

A CLI from before this release lists and forwards no ports from a server of this
release. `discobox proxy --port` still works.

A pool agent from before this release does not forward the status read, and a
server of this release drops the ports that it reports. The CLI and the console
show no ports for its sandboxes until the pool agent is upgraded.

## Why the Server Stopped

A server that stops on purpose exits 0, and its teardown logs only `context
canceled`, so each way it can be stopped logs one `shutting down: …` line
before anything stops:

- **A signal**, logged by `ShutdownOnSignal`, which builds the context
  `cmd/discobox-server` hands to `Run`; `Run` itself only drains on that
  context, so a caller of `Run` that cancels it some other way logs its own
  cause. It logs SIGINT or SIGTERM before canceling (and makes it the
  context's cause). On Windows, where Go folds Ctrl+C and Ctrl+Break into one
  and a console close, logoff and system shutdown into the other, a console
  control handler of its own, registered after Go's and so called before it,
  records which event it was and passes it on.
- **`POST /shutdown`**, logged by its route in `Run`. The caller says why in
  `X-Discobox-Shutdown-Reason` (`endpoint.ShutdownReasonHeader`):
  `admin server shutdown`, a CLI replacing an older server, or a server
  taking over (its version, PID, what it needs, and any
  `DISCOBOX_SERVER_HANDOFF`). The route logs that reason, quoted, with the
  listener it came in on (`BaseContext`) and the peer as its transport knows
  it: an iroh ID, a pool's stream, a unix socket's or named pipe's client PID
  (`endpoint.PeerPID`), or the TCP address. A caller with no reason is an
  older client, and logged as one.
- **A listener failing**, logged by `serveAll` as it happens, ahead of the
  services' teardown, as well as returned.

## Runtime Observability

`internal/server` owns optional process-level OpenTelemetry metrics, trace and
log startup as part of HTTP server composition. When metrics are enabled (`otelMetricsEnabled`,
or `OTEL_METRICS_EXPORTER=otlp`), startup initializes the global meter provider
and exports metrics through OTLP/HTTP every `otelMetricExportInterval`, using
the standard OpenTelemetry exporter environment variables for the destination.
The interval defaults to 60s, the OpenTelemetry default. The dev server's
service script, `.discobox/services/10-discobox-api.sh`, sets 1s. The exported
resource carries the SDK's attributes, `service.name` `discobox-server` and the
build's `service.version`. `OTEL_SERVICE_NAME` and `OTEL_RESOURCE_ATTRIBUTES`
override those and add others, such as `deployment.environment`. A malformed
`OTEL_RESOURCE_ATTRIBUTES` entry is logged and skipped, and startup goes on.
When traces are enabled (`otelTracesEnabled`, or `OTEL_TRACES_EXPORTER=otlp`),
startup installs a global tracer provider that batches spans to OTLP/HTTP under
the same resource, and the W3C trace-context propagator, so an incoming
`traceparent` continues its trace. Baggage is not propagated. The SDK reads
`OTEL_TRACES_SAMPLER` and `OTEL_TRACES_SAMPLER_ARG` itself. Startup sets both
before it builds the router, because otelhttp and the generated ogen server take
the global providers when they are built. The ogen operation span then nests
under otelhttp's request span. otelhttp's server span records `url.path` but
not the query string. Of the request headers it records only `User-Agent`, and
`X-Forwarded-For` as `client.address` when a client sends it, so
`Authorization` stays out of spans. On exit the
server flushes metrics and spans for at most `telemetryShutdownTimeout` (5s),
so an unreachable collector, which the exporters would retry for a minute,
does not hold the exit.
When logs are enabled (`otelLogsEnabled`, or `OTEL_LOGS_EXPORTER=otlp`),
startup installs a global logger provider that batches records to OTLP/HTTP
under the same resource, and makes the default `slog` logger write where
`logOutput` says (`telemetry_logs.go`). `log.Printf` gets a writer of its own
that sends each line to the same outputs, rather than the bridge
`slog.SetDefault` installs, which drops the log package's time flags. The log
package keeps its prefix and flags, and the writer passes each line to the
console as written, so console lines read as they do with export off: a
`log.Printf` line as before, an `slog` record as slog's default handler writes
it, and a logger of its own built on `log.Writer()`, such as iroh's, with its
own time and no second one. The exported copy of a `log.Printf` line has the
log package's header taken off; another logger's line is exported whole.
Records below Info are dropped on both outputs, as slog's default handler
drops them. A record logged with a context carries the trace and span IDs of
the span in it, so one logged inside a traced request is correlated with that
request. A `log.Printf` record has no context and carries neither.
OpenTelemetry's own errors, a failed export among them, go to the console
whatever `logOutput` says, never to the collector that may be what is
failing. Stopping puts the console back before the final flush, so a server
that logs to OTLP alone still prints what it logs after that. With log export
off, nothing is installed and logging is untouched.
Two writers stay on the console whatever `logOutput` says, and are never
exported: the database's SQL logger (`internal/database/sqllog.go`), which
writes slow and failed statements to standard output in gorm's coloured,
multi-line format, and anything printed straight to standard error. They are
local diagnostics, not records a collector can parse.
`both` writes every record twice, once to the console and once to the
collector. A log agent that also collects the console, a container's standard
error or `server.log`, then stores each record twice. Collect one of them:
`logOutput: otlp`, or leave the console out of the agent. `otlp` leaves
`server.log`, and `discobox admin server logs` with it, with what is printed
before telemetry starts and after it stops, OpenTelemetry's own errors, and
the two writers above.
All HTTP traffic is wrapped with OpenTelemetry HTTP instrumentation, which
records into whatever meter and tracer providers are installed. Local development
services may provide an OTLP receiver/dashboard, but telemetry must remain
optional so normal server startup does not require an observability backend.
The server's own metrics are listed under [Server metrics](#server-metrics).

Go's pprof endpoints are opt-in through `pprofListen`
(`DISCOBOX_PPROF_LISTEN`): a loopback `host:port`, validated at load, with
wildcard and other addresses refused, and `off` or empty opening nothing. The
listener is [`pkg/pprofserve`](../pkg/pprofserve), which a pool's agent, proxy
and BuildKit mediator start by the same rules
([`pool-agent/DESIGN.md#runtime-observability`](../pool-agent/DESIGN.md#runtime-observability)). `Run`
binds it after the singleton lock, on its own `http.Server` and mux, never on
the API router or `listenAll`, so no API transport reaches it. Loopback is not
enough on its own: Docker Desktop forwards `host.docker.internal` to the host's
`127.0.0.1`, where a sandbox's request through its pool proxy lands. So every
request also needs the token `Run` writes on each start to `pprofTokenFile`
(default `<stateDir>/pprof.token`; 0600, removed on stop) as its basic-auth
password. A bind failure fails startup. `task dev` serves it at
`127.0.0.1:18060` with the token in `.tmp/pprof.token`, and `task dev:pprof`
fetches a profile with curl, the token on stdin rather than in an argument any
local user can read, and opens it in `go tool pprof`. `task dev:ha` gives each
server its own port and token: server-N serves pprof at port `18060 + N - 1`,
with the token in `.tmp/dev-ha/server-N/state/pprof.token`, and
`task dev:pprof SERVER=N` profiles it. `discobox-dev-ha`'s `-pprof-port` moves
the first port, and `-pprof-port 0` turns pprof off. `task dev:pprof SERVER=N`
expects the default port. Outside the dev loop,
set `pprofListen` in `server.yaml`: the environment variable does not reach a
server the CLI launches as a systemd user unit, which takes only the variables
the CLI forwards.

A pool's processes are profiled through the server instead
([ADR 26-11-24-418](../docs/adr/26-11-24-418-a-pool-serves-pprof-on-its-loopback-and-an-admin-fetches-it-through-its-agent.md)).
`/api/projects/{projectId}/pools/{poolId}/pprof/{process}/{profile}?seconds=N` is
hand-wired beside the pool's console and logs, and is a person's as they are.
The pool service refuses it on a pool with `profiling` off. Otherwise it asks
the pool's runtime, which mints a `pool:pprof` token, a scope nothing else
carries, and streams the agent's relay of the profile back. Nothing is kept.
The body is an attachment with `nosniff`, and a read that fails part way aborts
the connection. `discobox admin pool pprof` writes it to a file, and
`task dev:pool-pprof` opens it. The dev loop seeds its default pool with
`profiling` on (`defaultPoolProfiling`). The
[`dev:released-images` task](../pkg/releasemanifest/DESIGN.md#development)
defaults it off for compatibility with older pool agents.

A server's output is kept in `<stateDir>/server.log` (`endpoint.ServerLogPath`),
which `discobox admin server logs` reads back. Its size is checked when a launch
opens it: past 8 MiB it is rotated once to `server.log.1`, so one long-running
process can take it past the limit until its next start. The CLI writes it for a
server it autolaunches; the dev loop writes it too: `.wnb.yaml` starts the
server through `discobox-dev-server` (`internal/cmd`), which copies the output
to the terminal and the log and exits with the server's status. It loads the env
file the server loads before resolving the path, so a `DISCOBOX_STATE_DIR` set
in `.env` moves the log too. Each start appends a `=== discobox server launch`
banner, with the pid and commit under `task dev`, and the dev loop closes each
run with a `=== discobox server exit` line, so a dev server's history survives
scrollback and hot-reload restarts. The path is printed on every start.

### Server metrics

The server exports these metrics beside the HTTP and API ones. They are
recorded only when metrics are enabled.

| Metric | Type and unit | Labels | What it measures |
| --- | --- | --- | --- |
| `discobox.sandbox.provision.duration` | histogram, `s` | `outcome`: `ready`, `failed` | Time from a sandbox's creation until it is first ready, or until its first create fails for good. |
| `discobox.reconcile.failures` | counter, `{failure}` | `kind`: the reconciled resource type. `error.type`: see below. | Reconcile attempts that failed. |
| `discobox.sandbox.count` | gauge, `{sandbox}` | `state`, `runtime_state` | Sandboxes in the database. |
| `discobox.pool.available.cpu` | gauge, `{vcpu}` | `status`: `schedulable`, `unavailable`, `stale` | vCPUs of the pools' hosts. |
| `discobox.pool.available.memory` | gauge, `By` | `status` | Available memory the pools last reported. |
| `discobox.pool.available.storage` | gauge, `By` | `status` | Available storage the pools last reported. |
| `discobox.db.operation.duration` | histogram, `s` | `operation`: `create`, `query`, `update`, `delete`, `row`, `raw`, `begin`, `commit`. `outcome`: `ok`, `error`, `canceled`. | Time a database operation took, including its wait for a connection. |

No label carries a resource ID, SQL, a query parameter, or an error message.

**Provisioning.** Each sandbox is counted at most once, however many times its
create is retried. The time includes the wait for the client to deliver the
sandbox's source (`awaiting_source`). If the source does not arrive in time, the
sandbox is counted as `failed`. After the first `ready` or `failed`, a repair,
an upgrade, or a rebuild is not counted. A sandbox that is deleted or archived
before its first create ends is not counted either.

**Reconcile failures.** A run that asks to run again later is not a failure. A
failure that the reconciler records on the resource and does not retry is
counted. A harness change that is rejected because the sandbox is still running
is not counted, since the user has to stop the sandbox first. A run that is cut
short because the server is stopping is not counted. A repair, a purge, or a
harness change runs inside its request. If the client disconnects and that ends
the run early, the run is not counted. The engine then runs the reconcile again,
and counts that run if it fails. A failure that was already recorded on the
sandbox when the client disconnected is counted. `error.type` is one of these:

- For any resource type: `claim_lost`, `panic`, `superseded`, `timeout`,
  `canceled`, and `other`. `claim_lost` means that this server lost its claim on
  the resource. Either another server took the claim, or this server could not
  renew it in time, for example because the database was slow.
- For types that call a sandbox provider: `image_unavailable`, `root_lost`,
  `pool_agent_unsupported`, `pool_operation_stalled`, `pool_host_filesystem`,
  `pool_config_apply`, `pool_unreachable`, `provider_unreachable`, and
  `no_capacity` (`sandbox.ReconcileErrorType`).

**Sandboxes.** `state` is what the server has done with the sandbox.
`runtime_state` is what the sandbox's pool last reported, and is `unobserved`
if the pool has reported nothing. A running sandbox has `state` `ready` and
`runtime_state` `running`. A sandbox that is still being provisioned has
`state` `pending` or `awaiting_source`. The
[sandboxes design](internal/resources/sandboxes/DESIGN.md#two-state-fields-one-writer-each)
defines every value.

**Pool capacity.** Each value is a sum over every pool that has reported and is
not revoked:

- `schedulable`: a new sandbox can be placed on the pool.
- `stale`: the pool's last report is more than 90 seconds old. A server that
  starts while no other server is running also makes every earlier report
  stale, until each pool reports again.
- `unavailable`: the report is current, but the pool can't take a new sandbox.
  A pool whose disk is full is one example.

Read the capacity gauges with these limits in mind:

- CPU is the host's total. It does not fall as sandboxes use it.
- Several Docker pools on one host each report the whole host, so the sum
  counts that host once per pool.
- A sum can hide a full pool behind an empty one.
- Some pools run each sandbox as its own machine, and report no CPU or memory.
  The CPU and memory gauges are missing until some pool reports a value.
- A pool that has never held a sandbox has not measured its disk yet. Its
  storage is left out of the sum. If every pool with a given `status` is
  unmeasured, the storage gauge has no value for that `status`.

**Database operations.** Finding no row counts as `ok`. `canceled` means the
caller went away. A passed deadline counts as `error`. A write outside an
explicit transaction gets one of its own, so its time includes that
transaction's `begin` and `commit`, which are also recorded separately. Don't
add the operations together. `row` ends when the query returns, before its rows
are read.

**Several servers on one database.** Each server records its own durations and
failures, so add the histograms and the counter across servers. The gauges
describe the whole database, so every server exports the same values. Take the
maximum across servers for each label set first, and then sum over the labels.
In PromQL, for running sandboxes:

```promql
sum(max by (state, runtime_state) (
  discobox_sandbox_count{state="ready", runtime_state="running"}
))
```

The server does not set `service.instance.id`. Give each server its own through
`OTEL_RESOURCE_ATTRIBUTES`, or the collector can't tell their series apart.

Each component creates its instruments when it is constructed, from the global
meter provider, so telemetry starts before the database and the services. The
gauges read the database at each export, for at most 5 seconds per read
(`telemetry_gauges.go`). A read that fails is logged, and its gauges are missing
from that export. The other metrics are still exported.

## Intent and Reconcile Flow

```mermaid
sequenceDiagram
    participant Client
    participant Router as internal/server
    participant API as internal/handlers
    participant Service as resource service
    participant Store as internal/store
    participant Engine as internal/reconcile
    participant Reconciler as resource reconciler
    participant Provider as providers

    Client->>Router: REST request
    Router->>API: decoded operation
    API->>Service: business command
    Service->>Store: transaction: intent + generation bump + dirty mark
    Store-->>Service: committed intent
    Engine->>Store: claim dirty row (lease)
    Engine->>Reconciler: Reconcile(id)
    Reconciler->>Store: load latest desired + observed state
    Reconciler->>Provider: runtime action
    Reconciler->>Store: observed state
    Engine->>Store: delete dirty row unless re-marked
```

API handlers stay thin: decode generated OpenAPI DTOs, call services, and encode
responses. Resource services own API validation and intent writes — the
generation bump and the dirty mark (`MarkDirtyTx`) in one transaction. Each
resource package registers a reconciler with the engine and owns its generation
checks and runtime progress. `internal/reconcile` owns the engine: the dirty
set, lease-based claiming, failure backoff, and the periodic scan backstop (see
[`internal/reconcile/DESIGN.md`](internal/reconcile/DESIGN.md)).
`internal/resources/jobs` serves the jobs API as a read and force view over that
dirty set; there is no job queue.

## Sandbox Pinning

A sandbox pins what it applies (ADR 26-10-16-423 §7): its harness config's
bundle, `Bundle`/`BundleDigest`, and the platform the release's reference
resolves to, `PlatformBundle`/`PlatformBundleDigest`, each by digest, and the
manifest its container is built with, `HarnessManifestDigest`: the
config's `ManifestDigest`, of the bundle's labels composed on the platform's
layer, which a platform-layer edit moves and no bundle digest does. No
sandbox pins an image of its own: every container is its provider's sandbox
base image with its bundles applied (§10). The pins are written at create from
the harness config's snapshot and changed only by a re-pin, so a rebuilt tag
never moves a running sandbox, and they are what the pool lets the box fetch
(`resources/assets`, `pool-agent`).

- **Desired side moves on its own.** `harnessconfigs.SeedBuiltIns` re-inspects
  every built-in bundle on each server start and refreshes `BundleDigest` and
  `ManifestDigest` whenever the reference, the digest or the composed manifest
  changed. `RefreshHarnessConfigImage`
  is the same operation for user-registered bundles, which have no automatic
  trigger. Both reach sandboxes through `applyResolvedPins` (below).
- **Availability is derived, never stored.** `services.SandboxUpgrade` compares
  the sandbox's pins to its preloaded harness config on every read and projects
  `runtime.upgrade`, against the platform last resolved. Nothing caches it,
  so no write path can forget to invalidate it.
- **Upgrading is a re-pin and nothing else.** `UpgradeSandbox` writes the
  harness config's current pins and the current platform as intent. That
  changes the spec fingerprint, so the ordinary reconcile carries it to the
  pool agent, which replaces the container that no longer matches —
  restarting it if it was running and leaving it stopped if it was not (ADR
  0021) — or, for a moved platform alone, restarts it into the new one. There
  is no upgrade operation and no upgrade counter.
- **Automatic upgrades for stopped sandboxes are deferred.** A harness or
  release digest change flags healthy stopped sandboxes without scheduling
  reconciliation. An explicit start records the current re-pin and waits for
  it before sending the start. A pool-managed wake can use its delivered
  pins, and its next observed stop makes the upgrade check due. Settled failures
  still retry on a digest change (ADR 0121). See
  [sandbox upgrades](internal/resources/sandboxes/DESIGN.md#automatic-bundle-upgrades).
- **A sandbox from before bundles is pinned to them regardless.** It carries
  the runnable harness image it ran and no platform pin, and no release
  builds that image any more, so `PinUndeliveredSandboxes` — on every start,
  each time a release bundle moves, and every ten minutes — pins every such
  sandbox that is settled
  with no container running onto the current platform and agent and its
  config's bundle whatever the project's policy: a stopped or failed one as
  intent, an archived one in place. A sandbox pinned to a platform and to no
  agent — one pinned before the agent was a bundle of its own (ADR
  26-10-24-953 §2) — is pinned to the release's agent in place, running or
  not, and to the release's platform with it, in the columns it was pinned
  in: an agent provisions the platform it ships with, and an older
  platform's optional features would block the new agent's start (ADR
  26-10-24-953 §1, as amended). It is the one pin that moves with no
  upgrade asked for, and it rebuilds nothing: such a sandbox's fingerprint is
  the delivered one, which leaves out the platform and the agent, and its
  pool places both at the next start. A running one keeps its container, which its pool
  keeps while its spec does not move, and reports its upgrade until it stops,
  is upgraded or repaired.
- **Nothing to move to opts a sandbox out.** A missing harness config, one
  with no bundle — registered before bundles — or a development bundle no pool
  has built yet.
- **Enforcement is on the pool host, not here.** The control plane sends the
  pins; `pool-agent/sandboxruntime` builds the container from the sandbox base
  image and places the agent it is pinned to, and the box fetches only what
  its pins name. Whether the base image can be obtained at all is knowable only
  there, so the server never gates on it and surfaces the agent's failure
  instead (ADR 0021 §5).

## Observation vs Intent

An observation never becomes intent. The pool agent reports what its containers
are doing on its own channel (`/api/pool-agent/{poolId}/sandbox-states`), and the
control plane records it as observed state: no desired state, no generation, no
operation. A generation versions the spec, and nothing the runtime saw changes
what was asked for.

Provisioning progress arrives on the same channel in its own array and lands on
`runtime.provisionProgress`. It marks nothing dirty, because work in flight is
not drift, and an attach waiting on the sandbox reads it as the sign that a long
provision is still moving (ADR 0039, ADR 0081).

The stored blob is the client-facing shape, not the agent-facing one: the two
are separate schemas because they are separate contracts, and the client-facing
one forbids additional properties. Both carry the same phase vocabulary, pinned
to each other by a test — the pull and the clone cross as struct conversions that stop
compiling if the shapes diverge, but ogen enums are string-typed and a phase
would cross a widening gap in silence.

The one case that looks like an exception is a container that is gone. It is
still an observation — the reconciler learns about it through a dirty mark, and
its idempotent ensure rebuilds the container from the spec already recorded.
What it does not do is invent intent to justify acting.

This is why the ordering guard matters: reports carry the agent's boot ID and a
per-boot sequence, so a delayed delta cannot overwrite a newer complete sync.

See ADR 0017 §§9–10.

## Resource Accounting

Pool agents report what their pool and each sandbox on it consume, on their own
channel (`/api/pool-agent/{poolId}/resources`, ADR 0071). It is a third observation
channel alongside sandbox states and sandbox-agent status, and like both it is
telemetry: no generation and no desired state. The pool agent sends it every
thirty seconds.

The report splits across two rows rather than being stored whole. The pool's own
totals and its disk land on `pools.resources`; each sandbox's entry lands on that
sandbox's row in `sandbox_resource_reports`, so a client reading one sandbox does not have to
fetch its pool to find out what it is using. Storing the per-sandbox array in
both places would duplicate the bulk of the payload and leave two copies free to
disagree the moment one write succeeded and the other did not.

An entry's model tokens (`models`) are not stored with it: they are a running
total per proxy series rather than a sample, so they land in their own rows and
are served summed as `Sandbox.usage`, and their plan windows land on the
secrets that spent them (see the
[pools design](internal/resources/pools/DESIGN.md)).

A resource report writes only `sandbox_resource_reports`. It neither writes nor
locks the `sandboxes` row.

Rates in the report are comparable within one pool and only within one pool: one
agent differences all of its own sandboxes over one tick, while another pool's
agent ticks on its own schedule.

`pools.resources` measures the pool's own *services* — the agent, BuildKit, the
registry, the proxy — from the pool container's cgroup. It does not include the
sandboxes, which run under a nested runtime with their own cgroups, so a pool's
load is the services plus the per-sandbox figures rather than the services being
a remainder of some larger total (ADR 0071 §6).

Both blobs are stored as open objects and validated only where they are read.
They are written by whatever agent version a pool happens to be running, and a
strictly-typed column made one stale row fail every pool listing with a 500 —
over telemetry nothing schedules on. A reader decodes into the documented shape
and treats a decode failure as "not reported", which the next report heals.

## Package Map

| Package/path | Ownership |
| --- | --- |
| `cmd/discobox-server` | Server binary entrypoint. |
| `container` | The server image's `server.yaml` and its compose deployment (`compose.yaml`, `compose.adc.yaml`); the image itself is `server/Dockerfile`. |
| `internal/containertest` | Opt-in smoke test of the shipped server image, run by `task test:server-container` and skipped by ordinary `go test`. |
| `cmd/discobox-secret-dump` | Operator-only development tool that decrypts one stored secret through the server's own config and store logic. |
| `internal/server` | HTTP startup, singleton lock, listener binding and startup status, chi router composition, auth middleware wiring, generated route mounting, hand-wired stream transport registration, and application component wiring. |
| `internal/auth` | Request authentication, authorization, and principal context helpers. |
| `internal/auth/poolagent` | Control-plane signed requests to pool agents, and the pool-agent token scopes proxies request. |
| `internal/services` | Service interfaces and generated server DTO aliases used across server packages. |
| `internal/handlers` | Generated OpenAPI handler adapter methods split by resource; transport DTO conversion only. |
| `internal/service` | Root API service aggregation, default data initialization, service startup, and reconciler registration. |
| `internal/reconcile` | Level-triggered reconcile engine: dirty set, lease-based claiming, failure backoff, periodic scan. |
| `internal/cluster` | This server among those sharing the database: its member lease, the leases of duties only one server may do, and the startup lock. |
| `internal/resources/jobs` | Jobs API: a read and force view over the reconcile engine's dirty set. |
| `internal/resources/harnessconfigs` | Harness config definition, project-scoped harness config API behavior, built-in seeding, sign-in and reset, and moving what harness save-back saved into each config's own files ([ADR 26-12-18-506](../docs/adr/26-12-18-506-save-back-is-removed-and-what-it-saved-stays-with-its-config.md)). |
| `internal/resources/projects` | Project create, update, delete, set-default, and copying configuration into a new project. |
| `internal/resources/sandboxes` | Sandbox API service behavior, intent writes, the sandbox reconciler, agent observation ingest, and sandbox provider catalog helpers. |
| `internal/resources/pools` | Pool resource API, the pool-agent surface (status, observation and resource reports), the pool and pool-image reconcilers, and the trusted control plane provider drivers call. |
| `internal/resources/providers` | Provider-instance API service behavior (backend identity only) and startup reconciliation. |
| `internal/resources/secrets` | Secret CRUD, bindings (the authorization, with their history and expiry sweep), requests answered with bindings, static delegation (ADR 26-10-27-880), sentinel resolution for the proxy, and the agent credentials broker (ADR 0031). |
| [`internal/resources/oidc`](internal/resources/oidc/DESIGN.md) | Trusted workload and people issuers, and workload project mapping rules. |
| `internal/resources/peers` | Enrolled iroh peers (ADR 0095): the managed half of peer admission. |
| `internal/resources/skillssources` | A project's skills repositories, which the creating client copies into every create; the server validates and keeps the list and never adds it to a create itself (ADR 26-10-14-894). |
| `internal/resources/sshkeys` | Project-scoped SSH keys authorizing SSH to a project's sandboxes (ADR 0024 §5). |
| `internal/resources/gateways` | A project's gateways, which every discobox of the project is routed through by its pool's proxy, and the server environment values their headers take (ADR 26-10-16-470). |
| `internal/harnessdefs` | Seed data for the built-in harness bundles and the dev bundle env overrides. |
| `internal/devbundles` | A development server's bundles (ADR 26-10-16-423 §13): the watcher's exported OCI layouts, and in build-mode the bundles a pool's daemon builds, saved as layouts here. Harness seeding reads their labels and the asset API serves their blobs from them; a saved one re-seeds the built-ins and resolves the platform again. |
| `internal/database` | Database config, connection setup, and migrations. |
| `internal/store` | Persistence methods and resource transactions. |
| `internal/encryption` | The keyring that seals stored secrets with each project's own data key, wrapped by the configured provider (ADR 26-11-02-902), and the fields it seals. |
| `internal/hostmemory` | The server's own machine's memory: its total, which sizes a local pool VM, and whether it is critically short, each OS by its own measure, held as a warning until a minute after the last critical reading (ADR 26-12-02-595). |
| `internal/registryauth` | The keychain for the server's direct registry reads: Docker's credentials, degraded to anonymous when the credential store cannot be read, so a broken helper cannot stop a public image from being pulled. |
| `internal/config` | Server configuration loading: defaults, `server.yaml`, environment. |
| `internal/config/genschema` | Generates `config.schema.json` and `server.example.yaml` from `config.Config`'s struct tags. |
| `internal/irohd` | Server side of the iroh endpoint: peer admission (`authorized_ids` plus enrolled peers), the endpoint key, remembered UDP sockets, and the listener watch. |
| `internal/transport` | `HTTPClientLease`, the provider-supplied client a proxied request rides. |
| `internal/transport/carrierhub` | Serves the API over connections the server opened into a pool guest — backends whose transport only dials inward, and the control-plane channel of a Docker or remote pool with no `controlPlaneUrl` — each tagged with its pool. |
| `internal/apperrors` | Server-owned sentinel and HTTP status errors used by handlers, services, store, and provider adapters. |
| `internal/model` | Server-owned persistence models and migration model list. |
| `internal/sandbox` | Go-level sandbox provider interfaces, provider manager, and shared provider contract types. |
| `internal/metrictest` | Test helper that installs an in-memory meter provider and reads back the metrics a test recorded. |
| `internal/sandboxexport` | What a `.dbox` is: the export manifest, and composing and splitting the archive around a pool agent's durable tree (ADR 0123). Server-owned, because the server is the only thing that reads or writes the format. |
| `internal/sshd` | SSH control-plane ingress (ADR 0024, ADR 0057): the `GET /api/ssh/connect` route, session-channel↔exec mapping, direct-tcpip tunnel, host key and authorized-keys handling. |
| `internal/rexproject` | A project's Rex endpoint (`/api/rex/{projectId}`, ADR 26-12-08-817 §9): the project's boxes as one Rex server's sessions, routed to each box's Rex route. |
| `internal/sandboxagentclient` | Pool-agent target-URL builder and lease auth transport shared by the hand-wired HTTP proxies and `internal/sshd`. |
| `providers` | Docker, VM, cloud, and pool-backed sandbox provider implementations. |

## Dependency Rules

- Server code may depend on the root module for public contracts, generated API
  code, and cross-module sentinel errors.
- Server/provider composition may import provider implementations to register
  concrete providers; deeper packages should depend on provider interfaces.
- Provider implementations under `providers` may import `server/internal`
  packages because they are part of this module.
- Pool-agent, sandbox-agent code, CLI code, and root clients must not import
  server internals.
- Cross-module types and errors must live in public root packages or the owning
  public module package, not under `server/internal`.
- Keep GORM access behind `internal/store`; services and reconcilers should not
  query database handles directly.

## Deeper Design Docs

| Package | Design notes |
| --- | --- |
| `internal/auth` | [`internal/auth/DESIGN.md`](internal/auth/DESIGN.md) |
| `internal/auth/poolagent` | [`internal/auth/poolagent/DESIGN.md`](internal/auth/poolagent/DESIGN.md) |
| `internal/cluster` | [`internal/cluster/DESIGN.md`](internal/cluster/DESIGN.md) |
| `internal/database` | [`internal/database/DESIGN.md`](internal/database/DESIGN.md) |
| `internal/model` | [`internal/model/DESIGN.md`](internal/model/DESIGN.md) |
| `internal/reconcile` | [`internal/reconcile/DESIGN.md`](internal/reconcile/DESIGN.md) |
| `internal/resources` | [`internal/resources/DESIGN.md`](internal/resources/DESIGN.md) |
| `internal/resources/harnessconfigs` | [`internal/resources/harnessconfigs/DESIGN.md`](internal/resources/harnessconfigs/DESIGN.md) |
| `internal/resources/jobs` | [`internal/resources/jobs/DESIGN.md`](internal/resources/jobs/DESIGN.md) |
| `internal/resources/pools` | [`internal/resources/pools/DESIGN.md`](internal/resources/pools/DESIGN.md) |
| `internal/resources/providers` | [`internal/resources/providers/DESIGN.md`](internal/resources/providers/DESIGN.md) |
| `internal/resources/projects` | [`internal/resources/projects/DESIGN.md`](internal/resources/projects/DESIGN.md) |
| `internal/resources/sandboxes` | [`internal/resources/sandboxes/DESIGN.md`](internal/resources/sandboxes/DESIGN.md) |
| `internal/resources/secrets` | [`internal/resources/secrets/DESIGN.md`](internal/resources/secrets/DESIGN.md) |
| `internal/rexproject` | [`internal/rexproject/DESIGN.md`](internal/rexproject/DESIGN.md) |
| `internal/service` | [`internal/service/DESIGN.md`](internal/service/DESIGN.md) |
| `internal/store` | [`internal/store/DESIGN.md`](internal/store/DESIGN.md) |
| `internal/sshd` | [`internal/sshd/DESIGN.md`](internal/sshd/DESIGN.md) |
| `providers` | [`providers/DESIGN.md`](providers/DESIGN.md) |
| `providers/discovm` | [`providers/discovm/DESIGN.md`](providers/discovm/DESIGN.md) |
| `providers/libkrun` | [`providers/libkrun/DESIGN.md`](providers/libkrun/DESIGN.md) |
| `providers/vz` | [`providers/vz/DESIGN.md`](providers/vz/DESIGN.md) |

Add lower-level `DESIGN.md` files next to packages when a package gains its own
architecture rules. Keep this module-level doc focused on server boundaries and
cross-package flow.

## Offline uninstall teardown

`discobox-server teardown --dry-run` loads the normal server configuration
and reads the local SQLite database in a read-only transaction. The inventory
identifies Docker pools by their project, pool, provider and daemon. It also
identifies local VM and remote pools. Planning takes no server lock and
contacts no Docker daemon.

When applying the confirmed inventory from stdin, `teardown` takes the same
data-directory lock as the server without asking an incumbent to stop. It
refuses an inventory that has changed and calls the Docker provider's
[pool removal path](providers/DESIGN.md#pool-runtime-lifecycle). It serves no
requests, runs no migrations or reconcilers, and changes no database rows.
It reports a daemon that cannot be reached separately from cleanup failures.
The CLI owns the subsequent file deletion.
See [ADR 26-12-02-918](../docs/adr/26-12-02-918-uninstall-has-the-staged-server-remove-its-pools-on-a-shared-docker-daemon.md).

## Offline database migration

`discobox-server migrate-database [--replace]`, which
`discobox admin server migrate-database` runs, copies the configured SQLite
database into the PostgreSQL database `DISCOBOX_MIGRATE_DATABASE_TO` names
and prints each table's row counts and the settings that switch the server
over. It loads the normal configuration, takes the data-directory lock
without asking an incumbent to stop, and holds it to the end, so it refuses
a running server and no server starts while it copies. The copy itself is
`database.MoveToPostgres`
([database design](internal/database/DESIGN.md#moving-to-postgresql)); the
check it runs before committing opens every sealed value with the configured
provider: the store's sealed columns (`store.CheckSealed`) and the server's
private keys, each by its owner (`irohd.CheckEndpointKey`,
`sshd.CheckHostKey`, `poolagent.Manager.CheckIssuerKey`), none of which
writes. It serves nothing and writes nothing to the
SQLite file, which stays as the rollback. See
[ADR 26-12-09-704](../docs/adr/26-12-09-704-a-sqlite-server-moves-to-postgresql-by-a-one-time-offline-copy-in-one-transaction.md).

## First-start provider warnings

Default-provider seeding reports a fallback through `AppOptions.StartupWarning`.
The running server keeps it in `pkg/health.Status.Warnings` both while starting
and when ready. These are process-local first-start warnings, not repeated on
a restart of an already seeded database. The only other warning there is the
count of pools still upgrading once the wait for them ran out, which leaves
when none is (ADR 26-11-14-624 §3). The CLI receives them through the
normal launch health probe; no server log parsing is involved.

## Pool outbound configuration

`pools.proxy` configures pool egress independently of the server's own proxy
and trust environment. Its five `DISCOBOX_POOLS_PROXY_*` variables treat an
explicitly empty value as an override (`envEmpty:"set"` in the configuration
contract). Pool-ID overrides select whole objects; API intent takes precedence.
Only initial default-pool creation in a recognized enclosing Discobox can seed
an explicit logical-forwarder override. Removing it never redetects nesting.

## Server container

`server/Dockerfile` packages the Linux control plane for amd64 and arm64 using
`release:server`, the same linker flags, runtime pins and embedded guest relay
as the downloadable server. The runtime is the repository's Ubuntu pin, for the
glibc iroh's embedded library loads, with no packages installed: the CA bundle
is copied from the build stage. It runs as UID/GID 10001. Its health check is
`discobox-server health`, because the image has no HTTP client. It reads the
configuration and asks `/healthz` on the first listener that is not iroh (the
internal Unix socket). It passes on `ready` and `upgrading_pools`, and fails on
`starting` or anything that is not a Discobox health document: a pool upgrade
lasts up to `health.PoolUpgradeWait` after every new image, beyond any start
period, and a runtime that restarts an unhealthy task would restart it. The binary is PID 1 and
receives SIGTERM directly.

`container/server.yaml` selects authenticated iroh, a fixed UDP bind, PostgreSQL,
GCP KMS, and `installDefaultProvider: false`, which skips the platform prerequisites
([Startup and Readiness](#startup-and-readiness)) and the default provider and
pool ([`internal/service`](internal/service/DESIGN.md)). It is not a driver allowlist;
remote providers are configured normally. Do not enable local drivers in this
image: it has no Docker socket or hypervisor.

`container/compose.yaml` publishes only UDP and requires external PostgreSQL,
GCP KMS and a read-only bootstrap peer file. Data and cache are writable volumes;
runtime sockets use tmpfs. The database and KMS key own durable identity; the
allowlist is operator-owned. Run one active server per database: the image
listens only on iroh, and iroh is one server at most until #2232 (see
"Several Servers on One Database").

Releases and main builds publish and prune the image (root
[DESIGN.md "Build, Check, and Release"](../DESIGN.md#build-check-and-release)).
The provider-neutral `test:server-container` exercises the real image with disposable PostgreSQL,
encryption and direct UDP. `test:server-container:kms` uses an explicitly
supplied dedicated database and KMS key.
