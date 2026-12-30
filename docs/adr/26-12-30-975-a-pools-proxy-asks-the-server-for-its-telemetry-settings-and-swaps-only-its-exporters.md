# 26-12-30-975 — A pool's proxy asks the server for its telemetry settings, and swaps only its exporters

- **Status**: Proposed
- **Date**: 2026-12-30
- **Issue**: [#2951](https://github.com/discobox-ai/discobox/issues/2951)
- **Relates to**:
  [0149](0149-a-host-certificate-is-trusted-for-one-sandbox-when-a-person-pins-it.md),
  whose host trusts the proxy already reads from the server the same way.
  [26-12-14-049](26-12-14-049-a-person-signs-in-through-an-identity-provider-and-a-projects-admins-grant-their-role.md)
  §6, which limits some pools to public addresses.
  [26-11-26-536](26-11-26-536-a-disco-vm-pool-hands-over-to-its-new-agent-and-the-old-one-drains.md),
  under which two proxies of one pool can run at once.

## Context

A project admin needs to send a pool proxy's traces and metrics to a collector
of the project's choosing. #2951 decides who owns the settings, who is trusted
with the collector's credential, and what exported data must leave out. This
ADR decides what the issue leaves open: how the settings reach a running proxy,
and how the proxy applies them without closing a connection.

This is what `main` does at `c400b48ac`:

- The proxy creates spans, but its process installs no exporter. It defines no
  metrics.
- A change to the pool's bootstrap restarts the agent and the proxy. A change
  to its outbound proxy can require a restart of the pool. Telemetry cannot use
  either path.
- The proxy asks the server for the pool's host trusts every 30 seconds
  (`pool-agent/proxyagent/trusts.go`). It authenticates as the pool, and it
  uses the connection over which it already fetches secret values. This works
  for every kind of pool.
- The OpenTelemetry SDK fixes a tracer provider's sampler and a meter
  provider's readers when it creates the provider.

## Decision

### 1. The settings are a `telemetry` object on the pool

Pool create and update accept `telemetry`, beside `proxy`, with the same
permissions. For example, `PATCH /api/projects/{projectId}/pools/{poolId}`:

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

### 2. The proxy asks for its settings every 30 seconds

A new route under `/api/pool-agent/{poolId}/` returns the pool's telemetry
settings with the header values. Only that pool's own credential can read it.
The proxy process calls the route when it starts and every 30 seconds after
that, on its own timer.

- **The proxy keeps the settings in memory only.** Neither the agent nor the
  BuildKit mediator receives them, and no file on the pool holds the headers.
- **A failed request changes nothing.** The proxy keeps the last settings it
  received. A proxy that has received none exports nothing, and it serves
  traffic without waiting for an answer.
- **The settings stay out of the bootstrap, the outbound revision, and the
  sandbox policy.** Saving them therefore restarts nothing. It also cannot
  close the connections that the proxy closes when a policy changes which
  addresses it may reach.

### 3. The providers last as long as the process, and only the exporters change

The proxy creates one tracer provider and one meter provider when it starts,
even when telemetry is off. Each exports through a small wrapper that holds the
current exporter. New settings replace the exporter inside the wrapper and the
ratio that the sampler reads.

- **When a signal is off**, its wrapper discards what it is given. With traces
  off, the sampler also records no spans.
- **Counters continue across a change.** Rotating a token does not reset them.
- **Data still queued when the endpoint changes goes to the new endpoint.**
  Data still queued when a signal is turned off is discarded.
- **Sampling is decided by trace ID and ratio alone.** The sampler ignores the
  parent span's decision. A connection can stay open for days, and its requests
  are children of its span. Following the parent would keep those requests out
  of the export until the client reconnected.
- **Queues are bounded, and a full queue drops telemetry.** A request or an
  audit write never waits for a collector. Replacing an exporter and stopping
  the process each allow at most 5 seconds for a final send, as the server does
  when it stops.

The setup code moves out of `server/internal/server` into a package that both
processes use. The proxy passes it the pool's settings, and does not read
`OTEL_*` variables. The service name is `discobox-pool-proxy`. Each process has
its own `service.instance.id`, because during a handover the old and new
proxies both export.

### 4. Exports follow the pool's network rules

- Exports use the pool's outbound proxy and its CA certificates.
- Exports may reach only what that pool's sandboxes may reach. Where
  26-12-14-049 §6 limits a pool to public addresses and the operator's allowed
  hosts, the collector has the same limit. The server sends this rule with the
  settings, because a pool with no sandboxes has not received it yet. Loopback,
  link-local, and cloud metadata addresses are always refused.
- Addresses are checked when the exporter connects. Through an outbound proxy,
  that proxy resolves the name, so the same limits as for sandbox traffic
  apply.
- The exporter does not follow redirects. Go's HTTP client would resend a
  custom header, such as an API key, to the redirect's host.

### 5. The settings cover the pool proxy process only

They do not cover the pool agent, the BuildKit mediator, or the bridge inside
each sandbox. The bridge runs inside the sandbox, and #2951 keeps the
collector's headers out of sandboxes.

## Alternatives rejected

- **The server writes a file on the pool, and the proxy watches it.** Sandbox
  policy reaches the proxy through a watched file, but the pool agent writes
  that file from requests about sandboxes. A file for the pool would need a new
  request to the agent, a retry when the pool is unreachable, and cleanup when
  the settings are removed. It would also leave the credential on the pool's
  disk. Its one advantage is that a proxy could export after a restart while
  the server is down.
- **The server pushes each change to the agent.** Changes would arrive sooner
  than 30 seconds. The proxy would still have to ask when it starts, so this
  adds a second path.
- **Adding the settings to the host trusts response.** It saves one small
  request every 30 seconds. That response is also fetched when a sandbox lists
  its trusts, which has no reason to load a credential.
- **Environment variables in `proxy.env`.** The proxy reads them only when it
  starts, and the BuildKit mediator reads the same file.
- **New providers for each change.** A span that was open during the change
  would end on a provider that is already shut down, and would be lost. Every
  counter would restart at zero.

## Consequences

- A change takes effect within about 30 seconds on a pool that can reach the
  server. A revoked token can be used until then.
- If the proxy restarts while the server is unreachable, it exports nothing
  until the server answers.
- After traces are turned on, requests on connections that were already open
  are exported without their connection's span.
- The proxy counts metrics in memory even when metrics are off.
- A pool that runs an older agent bundle accepts the settings and exports
  nothing, because its proxy never asks for them.
- An export failure is logged on the pool, and only the operator can read a
  pool's logs. A project admin sees that data is missing at the collector.

## Deferred

- **Showing export status on the pool.** Revisit if project admins cannot
  diagnose a failing collector without the operator.
- **An outbound proxy that a project admin sets on a `libkrun` or `vz` pool.** It
  appears to be refused today for all traffic, with or without telemetry.
  [#2971](https://github.com/discobox-ai/discobox/issues/2971) covers it. Exports
  through such a proxy need that fix.
- **Exporting from the sandbox bridge.** It needs a different trust model (§5)
  and its own issue.

## Left to implementation

- The route's name, the CLI flags, and how the CLI reads header values without
  putting them on the command line.
- The metrics' names, and the export interval.
