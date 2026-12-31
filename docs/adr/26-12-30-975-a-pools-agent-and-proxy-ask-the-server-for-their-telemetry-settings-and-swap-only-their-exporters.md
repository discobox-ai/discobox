# 26-12-30-975 — A pool's agent and proxy ask the server for their telemetry settings, and swap only their exporters

- **Status**: Accepted
- **Date**: 2026-12-30
- Accepted by merging #2972, 2026-12-31
- **Issue**: [#2951](https://github.com/discobox-ai/discobox/issues/2951)
- **Relates to**:
  [0149](0149-a-host-certificate-is-trusted-for-one-sandbox-when-a-person-pins-it.md),
  whose host trusts the proxy already reads from the server the same way.
  [26-12-14-049](26-12-14-049-a-person-signs-in-through-an-identity-provider-and-a-projects-admins-grant-their-role.md)
  §6, which limits some pools to public addresses.
  [26-11-26-536](26-11-26-536-a-disco-vm-pool-hands-over-to-its-new-agent-and-the-old-one-drains.md),
  under which two agents and two proxies of one pool can run at once.

## Context

A project admin needs to send traces and metrics from a pool's agent and proxy
to a collector of the project's choosing. #2951 decides who owns the settings,
who is trusted with the collector's credential, and what exported data must
leave out. This ADR decides what the issue leaves open: how the settings reach
two running processes, and how each applies them without closing a connection.

This is what `main` does at `c400b48ac`:

- Neither process installs an exporter. The proxy creates spans and defines no
  metrics. The agent's generated API handlers create a span for each request,
  count requests and errors, and measure duration.
- The agent's Docker client also creates spans, through OpenTelemetry's global
  provider. Installing a global provider in the agent would export every call
  to Docker.
- The generated handlers record the full text of an error on the span.
- A change to the pool's bootstrap restarts the agent and the proxy. A change
  to its outbound proxy can require a restart of the pool. Telemetry cannot use
  either path.
- The proxy asks the server for the pool's host trusts every 30 seconds
  (`pool-agent/proxyagent/trusts.go`). The agent also calls the server. Both
  authenticate as the pool, and this works for every kind of pool.
- The OpenTelemetry SDK fixes a tracer provider's sampler and a meter
  provider's readers when it creates the provider.

## Decision

### 1. The settings are a `telemetry` object on the pool

Pool create and update accept `telemetry`, beside `proxy`, with the same
permissions. One object configures both processes, and each switch applies to
both. For example, `PATCH /api/projects/{projectId}/pools/{poolId}`:

```json
{
  "telemetry": {
    "endpoint": "https://otlp.example.com",
    "headers": {"Authorization": "Bearer <token>"},
    "traces": true,
    "metrics": true,
    "samplingRatio": 0.1
  }
}
```

- `endpoint` is an OTLP/HTTP base URL. The exporters add `/v1/traces` and
  `/v1/metrics`. A URL that contains a user name or password is refused.
- `traces` and `metrics` default to `false`. Turning either on requires an
  endpoint. `samplingRatio` defaults to 1 and applies to traces only.
- An update replaces the whole object, except for stored headers. If the update
  omits `headers` and keeps the same endpoint, the stored headers stay.
  `"headers": {}` clears them. `"telemetry": null` removes everything.
- An update that changes the endpoint while headers are stored must include
  `headers`. The server refuses it otherwise, for the operator too.
- Headers require an `https` endpoint.
- The server seals the object in the pool's row, as it does `proxy`. It refuses
  headers when it has no encryption provider. Reads return the names of the
  headers and never their values.
- Copying a project does not copy `telemetry`.

### 2. Each process asks for the settings every 30 seconds

A new route under `/api/pool-agent/{poolId}/` returns the pool's telemetry
settings with the header values. Only that pool's own credential can read it.
The agent and the proxy each call the route when they start and every 30
seconds after that.

- **Each process keeps the settings in memory only.** No file on the pool holds
  the headers, and the BuildKit mediator does not receive them.
- **A failed request changes nothing.** The process keeps the last settings it
  received. A process that has received none exports nothing, and it serves
  requests without waiting for an answer.
- **A process that is being replaced keeps asking until it exits.** It can serve
  open connections for up to 30 minutes, and a cleared token must reach it too.
- **The settings stay out of the bootstrap, the outbound revision, and the
  sandbox policy.** Saving them therefore restarts nothing. It also cannot
  close the connections that the proxy closes when a policy changes which
  addresses it may reach.

### 3. The providers last as long as the process, and only the exporters change

Each process creates one tracer provider and one meter provider when it starts,
even when telemetry is off. Each provider exports through a small wrapper that
holds the current exporter. New settings replace the exporter inside the wrapper
and the ratio that the sampler reads.

- **When a signal is off**, its wrapper discards what it is given. With traces
  off, the sampler also records no new spans.
- **Counters continue across a change.** Rotating a token does not reset them.
- **Data still queued when the endpoint changes goes to the new endpoint.**
  Data still queued when a signal is turned off is discarded.
- **Each request is sampled on its own.** Every request through the proxy starts
  its own trace, and cache and audit work for the request belongs to that trace.
  Intercepted HTTPS requests already work this way. Plain HTTP requests are
  children of their connection's span today, so one decision would cover every
  request on a connection that can stay open for days. Each agent API request
  already starts its own trace.
- **Queues are bounded, and a full queue drops telemetry.** A request or an
  audit write never waits for a collector. Replacing an exporter and stopping
  the process each allow at most 5 seconds for a final send.

The setup code moves out of `server/internal/server` into a package that the
server, the agent, and the proxy use. The agent and the proxy do not read
`OTEL_*` variables. Their service names are `discobox-pool-agent` and
`discobox-pool-proxy`. Both name the pool by its ID, so that one collector can
serve several pools. Each process has its own `service.instance.id`, because an
old and a new process can export at the same time.

### 4. Only chosen instrumentation exports, and only listed attributes leave

- **Neither process installs a global provider.** The agent passes its providers
  to the generated API server, and the proxy process passes its providers to the
  proxy. A library that uses the global provider, such as the Docker client,
  exports nothing.
- **The shared exporter wrapper removes every attribute that is not on a fixed
  list.** It also removes span events and status descriptions, which is where the
  generated handlers and the proxy put error text. A span still says that it
  failed. The list names the route's pattern, never the requested path. A new
  attribute stays out of the export until someone adds it to the list.

### 5. Exports follow the pool's network rules

Both processes use one HTTP client implementation for exports.

- Exports use the pool's outbound proxy and its CA certificates.
- Exports may reach only what that pool's sandboxes may reach. Where
  26-12-14-049 §6 limits a pool to public addresses and the operator's allowed
  hosts, the collector has the same limit. The server sends this rule with the
  settings. Loopback, link-local, and cloud metadata addresses are always
  refused.
- Addresses are checked when the exporter connects. Through an outbound proxy,
  that proxy resolves the name, so the same limits as for sandbox traffic
  apply.
- The exporter does not follow redirects. Go's HTTP client would resend a
  custom header, such as an API key, to the redirect's host.

## Alternatives rejected

- **The server writes a file on the pool, and both processes watch it.** Sandbox
  policy reaches the proxy through a watched file, but the pool agent writes
  that file from requests about sandboxes. A file for the pool would need a new
  request to the agent, a retry when the pool is unreachable, and cleanup when
  the settings are removed. It would also leave the credential on the pool's
  disk. Its one advantage is that a process could export after a restart while
  the server is down.
- **The server pushes each change to the agent.** Changes would arrive sooner
  than 30 seconds. Each process would still have to ask when it starts, so this
  adds a second path.
- **The agent asks once and passes the settings to the proxy.** It saves one
  small request every 30 seconds. It needs a new local interface that carries
  the credential, and the proxy would depend on an agent that restarts
  separately.
- **The agent exports through the pool proxy.** The proxy already applies the
  network rules. The agent's exports would then appear in the audit and in the
  proxy's own telemetry.
- **Adding the settings to the host trusts response.** It saves one small
  request every 30 seconds. That response is also fetched when a sandbox lists
  its trusts, which has no reason to load a credential.
- **Environment variables.** A process reads them only when it starts. The
  BuildKit mediator also reads the proxy's file, `proxy.env`.
- **New providers for each change.** A span that was open during the change
  would end on a provider that is already shut down, and would be lost. Every
  counter would restart at zero.

## Consequences

- A change takes effect within about 30 seconds on a pool that can reach the
  server. A revoked token can be used until then.
- If a process restarts while the server is unreachable, it exports nothing
  until the server answers.
- A trace of a proxied request does not include its connection's span.
- Both processes count metrics in memory even when metrics are off.
- Agent telemetry covers the generated API handlers only. The agent's other
  routes, such as Git, audit reads, and terminals, create no spans today, and
  #2951 asks for no new ones.
- A pool that runs an older agent bundle accepts the settings and exports
  nothing, because its processes never ask for them.
- An export failure is logged on the pool, and only the operator can read a
  pool's logs. A project admin sees that data is missing at the collector.

## Deferred

- **Showing export status on the pool.** Revisit if project admins cannot
  diagnose a failing collector without the operator.
- **An outbound proxy that a project admin sets on a `libkrun` or `vz` pool.** It
  appears to be refused today for all traffic, with or without telemetry.
  [#2971](https://github.com/discobox-ai/discobox/issues/2971) covers it. Exports
  through such a proxy need that fix.

## Left to implementation

- The route's name, the CLI flags, and how the CLI reads header values without
  putting them on the command line.
- The metrics' names, the export interval, and the list of attributes (§4),
  within what #2951 allows.
