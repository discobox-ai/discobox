# 26-12-29-527 — A provider names the collector its pools' proxies export to, and a span names only the host

- **Status**: Proposed
- **Date**: 2026-12-29
- **Issue**: [#2951](https://github.com/discobox-ai/discobox/issues/2951)
- **Relates to**:
  [26-10-31-694](26-10-31-694-a-providers-credentials-are-sealed-in-its-row-and-never-returned.md),
  whose sealed secret fields hold the collector's credential;
  [26-11-11-080](26-11-11-080-each-disco-vm-driver-is-a-provider-type-of-its-own-name-configured-by-its-own-fields.md)
  §4, whose rule for endpoints that receive a provider's key is not used here,
  for the reasons in §2;
  [26-12-21-261](26-12-21-261-the-server-configuration-file-names-a-projects-providers.md),
  which lets `server.yaml` set these fields;
  [26-11-26-536](26-11-26-536-a-disco-vm-pool-hands-over-to-its-new-agent-and-the-old-one-drains.md),
  under which two proxies of one pool can run at once.

## Context

The pool proxy already creates OpenTelemetry spans for connections, requests,
cache lookups, credential swaps, and audit writes (`proxy/telemetry.go`). The
process that runs it, `RunProxy` in `pool-agent/proxyagent/proxyagent.go`,
never installs a tracer provider, so every span is discarded. The proxy defines
no metrics. Several background failures, such as a failed audit retention sweep
(`sweepAudit` in `proxy/server.go`), are reported only on a span, so nobody
sees them.

The server exports its own traces, metrics, and logs, configured by the
standard `OTEL_*` variables in its environment
(`server/internal/server/telemetry.go`). The pool proxy cannot copy that
approach, for three reasons:

- **An operator does not control the proxy's environment.** The proxy runs as a
  systemd unit inside the pool, which may be a rented machine far from the
  server. Its unit reads one environment file, `/etc/discobox/proxy.env`, which
  the pool agent writes. The BuildKit mediator's unit reads the same file.
- **A collector the server can reach may be unreachable from a pool.** A
  collector on the server's private network has no address that a pool on boxd
  can use.
- **The proxy's spans describe what sandboxes do.** Today a request span carries
  the full URL. The proxy removes only the secret values it knows
  (`traceURL` in `proxy/rawwatch.go`), so the signature of a presigned URL
  would be exported.

## Decision

**A provider's configuration names an OTLP/HTTP collector, and the proxy of each
of its pools exports traces and metrics to that collector. The credential is
sealed with the provider and reaches the pool in a file that only the proxy
reads. A span names the sandbox and the destination host, and never a path or a
query.**

### 1. The settings are fields of the provider

Every provider type gets these fields, declared once in
`poolruntime.PoolPolicy` beside `proxyAuditRetention`:

| Field | Meaning | Default |
| --- | --- | --- |
| `proxyOtelEndpoint` | The collector's base URL. The proxy adds `/v1/traces` and `/v1/metrics`. | none |
| `proxyOtelTraces` | Export traces. | `false` |
| `proxyOtelMetrics` | Export metrics. | `false` |
| `proxyOtelTraceRatio` | The share of traces to keep, between 0 and 1. | 1 |
| `proxyOtelHeaders` | Headers sent to the collector, written as `OTEL_EXPORTER_OTLP_HEADERS` is. A secret field. | none |

For example, in `server.yaml`:

```yaml
projects:
  default:
    providers:
      boxd:
        type: boxd
        config:
          driver:
            region: nyc
          proxyOtelEndpoint: https://otel.example.com
          proxyOtelTraces: true
          proxyOtelMetrics: true
          proxyOtelTraceRatio: 0.1
        secrets:
          driver.apiKey:
            valueFrom: {file: /run/secrets/boxd-api-key}
          proxyOtelHeaders:
            valueFrom: {file: /run/secrets/otel-headers}
```

The server refuses a configuration when:

- traces or metrics are on and there is no endpoint;
- the endpoint is not an `http` or `https` URL, or it has a user name, a query,
  or a fragment;
- the endpoint's host is `localhost` or a loopback address, which would be the
  pool itself;
- `proxyOtelHeaders` is set and the endpoint is not `https`.

The server's own `OTEL_*` settings do not reach a pool, and these fields do not
change what the server exports.

The settings cover the pool proxy process only. The pool agent, the BuildKit
mediator, and the bridge inside each sandbox still export nothing.

### 2. Changing the endpoint requires the headers again

A write that changes `proxyOtelEndpoint` while `proxyOtelHeaders` has a sealed
value must either supply the headers again or clear them. Otherwise it gets a
400. A person who cannot read the credential therefore cannot redirect it to
another host.

The endpoint is not marked `Privileged`, although that marking exists to protect
a key from being redirected. It would have two wrong effects here:

- The write would have to carry every secret of the provider, so changing a
  collector's address would require the boxd key.
- A collector on a private address would have to be listed in the server's
  `providerEndpoints` setting. That list also decides which private addresses
  the discoboxes of signed-in people may reach (`Allowed` in
  `server/internal/resources/sandboxes/destinations.go`), so listing the
  collector would open it to them.

### 3. The credential reaches the pool in a file of its own

The server writes the settings, headers included, to one file on the pool,
owned by root with mode 0600. It is placed beside the bootstrap, as a
machine pool's provisioning key is. Only the proxy reads it.

- The headers never enter `proxy.env`, so the BuildKit mediator does not get
  them. They are not in the bootstrap, a process's environment or arguments, a
  container's labels, a log line, or an error.
- The file is not in any directory that is mounted into a sandbox.
- With both signals off, the server places no file and removes an earlier one.

**A pool holds the credential in the clear.** Someone who takes over a pool can
read it. Operators should use a token that can only write telemetry, and a
different one for each provider, so that one can be revoked alone. The
documentation says this.

**A change restarts the pool's agent and proxy in place.** It takes effect at
the pool's next reconcile. A remote disco-vm pool hands over to a new proxy
without cutting connections. Any other pool restarts its proxy, which cuts the
connections open through it. The settings stay out of the revision that makes
the Docker engine create a pool's container again (`configRevision`), and a
pool whose provider sets none of them is not touched by the upgrade.

### 4. A span carries only attributes on a fixed list

The audit database in the pool already records each request in full. A span is
for timing and failures, and it leaves the pool. It may carry:

- the sandbox's ID;
- the destination's host and port, the request method, and the response status;
- the outcome: blocked or not, cache hit or miss, credential swapped or not;
- counts, sizes, and durations;
- an error type from a fixed set;
- the ID of the request's audit row, on the span for the audit write. That span
  is in the same trace as the request, so an operator can go from a slow request
  to its full record with `discobox admin audit get`.

A span never carries a URL, a path, a query, a header, a body, a cache key, a
certificate serial, or the text of an error. Paths are excluded because some
services put the credential there. Slack's webhook URLs and Telegram's bot URLs
are two examples, and the proxy cannot recognize them. Error text is excluded
because Go's HTTP errors contain the URL.

**The proxy enforces the list where spans are exported.** An attribute that is
not on the list is dropped, and so are span events and status descriptions.
Someone who later adds an attribute to a span has to add it to the list before
it leaves the pool.

**Trace context does not cross the proxy.** The proxy ignores a `traceparent`
header that a sandbox sends, and adds none to the requests it forwards. A
sandbox therefore cannot choose which of its requests are traced or attach them
to another trace, and a destination learns nothing about the operator's traces.

### 5. Metrics never name a sandbox or a host

The proxy records:

- request duration, as a histogram;
- cache hits and misses;
- the length of the audit queue;
- audit records dropped;
- audit write failures.

Their labels come from fixed sets, such as the method, the class of the status,
and the outcome. An unknown method is recorded as `_OTHER`. A sandbox's ID and a
destination's host are never labels, because each new value would create another
time series.

### 6. Each proxy process identifies itself

Traces and metrics carry `service.name` `discobox-pool-proxy`, the version, the
project's ID, the pool's ID, and a `service.instance.id` that is new each time
the process starts. The instance ID is needed because two proxies of one pool
run at once during a handover, and a collector would otherwise mix their
counters.

### 7. Telemetry never stops traffic

- Spans are exported in batches from a bounded queue. When the collector is
  down and the queue is full, spans are dropped. Requests and audit writes never
  wait for it.
- The final flush takes at most 5 seconds, the server's limit.
- If the proxy cannot read the settings file, it logs the error and runs without
  telemetry. A sandbox's network access depends on the proxy, so a telemetry
  mistake must not stop it.
- The exporter reaches the collector the way the pool reaches anything else:
  through the pool's configured outbound proxy, trusting the pool's configured
  CA certificates. It does not go through the pool proxy itself, so exports are
  not audited and do not create spans.

### 8. Background failures are logged whether or not traces are on

Work that belongs to no request logs its failure to the proxy's standard logger:
the retention sweep and the wait before it, the spool budget, dropping retired
columns, finishing a handover, and audit writes. A failure that repeats is
logged when it starts, and then at most once a minute with a count. A request's
own failure is not logged, because its audit row records it.

### 9. The server and the proxy share the SDK setup

The code that builds the exporters and providers moves out of
`server/internal/server` to a package under `pkg` that both modules import. It
takes its settings as arguments. The server fills them from its environment and
configuration, and the proxy fills them from its file.

## Alternatives rejected

- **Give every pool the server's own `OTEL_*` settings.** It needs no new
  setting. But it would send the server's collector credential to every rented
  machine, start exporting sandbox activity on an upgrade nobody asked for it
  in, and fail wherever the pool cannot reach the server's collector.
- **One setting for all pools in `server.yaml`, as `pools.proxy` is.** Pools of
  different providers sit on different networks and should not share a token, so
  it would need overrides for each provider anyway. The API could not change
  it. A provider already has sealed secrets, an API, and a place in
  `server.yaml`.
- **Send telemetry to the server, which forwards it to the collector.** The
  credential would never leave the server, and a pool would need no route to the
  collector. But every request of every sandbox makes several spans, and all of
  them would cross the control-plane connection that also carries a pool's
  operations. The server would have to buffer, limit, and authenticate them.
  That is a collector's job, and an operator can run one where pools reach it.
  Deferred, below.
- **Put the settings in `proxy.env` as `OTEL_*` variables.** The SDK would read
  them with no code. The mediator would get the credential too, and the
  proxy's environment would hold it for as long as it runs.
- **Export the URL without its query.** It shows which endpoint of a host is
  slow. It also exports every credential that a service puts in a path.
- **Export the host without the sandbox's ID.** It reveals less. An operator who
  sees a failing request could not find whose it was, or its audit row.
- **Remove secrets from spans where each span is created, with no list at
  export.** That is today's approach, and it missed the query, the cache key,
  the forwarded URL, and error text.

## Consequences

- Whoever can read the collector sees which hosts each sandbox contacts, and
  when. Copies of a provider made for new projects carry these settings, so the
  operator's collector receives those projects' activity too.
- An operator who needs a request's URL reads it from the pool's audit, for as
  long as the audit keeps it.
- Saving any change to a `libkrun` or `vz` provider rebuilds it, which powers
  off its pools' VMs (ADR 26-12-21-261, Context). Turning telemetry on does this
  too.
- A pool that runs an agent bundle from before this change ignores the file and
  exports nothing. No error says so.
- Each start of a proxy begins new time series, because its instance ID is new.

## Open for the implementation

- The exact names of metrics, labels, and span attributes. They follow
  OpenTelemetry's conventions where one exists.
- The settings file's name and format, and how the endpoint and headers rule in
  §2 is declared on a provider's fields.
- How often metrics are exported. The server's default is 60 seconds.

## Deferred

- **Forwarding through the server.** Revisit when an operator has pools that
  cannot reach any collector they are able to run.
- **Exporting from the sandbox's bridge.** The bridge runs inside the sandbox,
  so any credential it held would be the sandbox's to read. Revisit with a
  design that gives it none.
- **Exporting the proxy's logs.** Revisit when an operator needs them somewhere
  other than the pool's own logs.
- **Client certificates for the collector.** Revisit when an operator's
  collector accepts nothing else.
