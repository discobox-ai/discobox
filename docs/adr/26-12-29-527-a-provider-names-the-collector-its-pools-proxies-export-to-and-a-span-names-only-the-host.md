# 26-12-29-527 — A provider names the collector its pools' proxies export to, and a span names only the host

- **Status**: Proposed
- **Date**: 2026-12-29
- **Issue**: [#2951](https://github.com/discobox-ai/discobox/issues/2951)
- **Relates to**:
  [26-10-31-694](26-10-31-694-a-providers-credentials-are-sealed-in-its-row-and-never-returned.md),
  whose sealed secret fields hold the collector's credential. This would narrow
  its §5, since a copy of a provider leaves the collector settings out, and its
  §3, since changing the collector's headers does not build the provider again;
  [26-11-11-080](26-11-11-080-each-disco-vm-driver-is-a-provider-type-of-its-own-name-configured-by-its-own-fields.md)
  §4. This would narrow it: a write that changes a driver's endpoint carries the
  driver's secret fields, and not the collector's headers;
  [26-12-14-049](26-12-14-049-a-person-signs-in-through-an-identity-provider-and-a-projects-admins-grant-their-role.md)
  §6. This would narrow it the same way: the copy of a default provider that a
  new project gets has no collector settings;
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
reads. A pool whose outbound proxy was set by anyone but the operator exports
nothing. A server never accepts discobot's assertions and holds collector
settings at the same time. A span names the sandbox and the destination host, and never a
path or a query.**

### 1. The settings are fields of the provider

Every provider type gets these fields, declared once for all of them and shown
beside `proxyAuditRetention`:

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

### 2. Only the operator decides where the headers go

The operator is the server's default user or an enrolled iroh peer. A credential
on a pool is safe only from people who cannot reach that pool's machine. Three
kinds of caller besides the operator use a server's API:

| Caller | What it can do to a provider or a pool |
| --- | --- |
| A person who signs in through an identity provider (ADR 26-12-14-049) | A project's admin creates and changes pools, including their outbound proxy. Writing a provider, a pool's console, its logs, and its profiles are the operator's (`PersonRoutes` in `server/internal/auth/person.go`). |
| A workload, or a sandbox | Neither can write a provider or a pool, or open a pool's console. |
| A person that discobot vouches for with a signed assertion | Everything in their project (`ProjectAuthorizer` in `server/internal/auth/authorizers.go`). They can point a provider at a service of their own, change the image its machines run, and open a root shell on a pool. |

The table assumes `authRequired`. Without it, a request with no credential is the
operator's, so anyone who can reach one of the server's listeners can read the
headers from a pool. The documentation tells operators to turn it on wherever
someone else can reach a listener.

**Discobot's assertions and collector settings exclude each other.** No rule
about one route would protect the headers from the people in the last row. They
could also have changed a pool's machine before the operator set the headers.

- **The block.** The database holds a record that blocks collector settings.
  While it is set, the server refuses a write that sets a collector field, and
  no provider has one stored.
- **An existing database starts blocked.** The upgrade that brings this feature
  sets the block, because the server cannot tell whether an earlier release
  accepted assertions. A new database starts without it.
- **Accepting assertions sets the block first.** A server with
  `discobotPublicKey` set refuses every assertion until no provider has collector
  settings stored and no pool still has the headers. It does not remove the
  settings itself. It starts, serves everyone else, and warns that the operator
  has to turn telemetry off first. It sets the block in the transaction that
  checks this, so that a write on another server cannot come between the two.
- **A pool no longer has the headers** when it has been deleted, or when its
  settings file is gone and its proxy has answered that it stopped exporting or
  was restarted after that. A reconcile that places a file checks the stored
  settings again while it holds its claim on the pool, and the check above waits
  for one that is under way.
- **An assertion is accepted only while the block is set.** The server reads the
  block from the primary database for each asserted request. If the block is
  gone, the server refuses the request, ends what earlier assertions still hold
  open, such as a console, and starts again from the check above.
- **Only the operator clears the block**, with a command. Each server says on its
  cluster lease whether it has the key set, and the command is refused while any
  running server does. The command reads the leases while it holds a lock on the
  block, and setting the block takes the same lock. It tells the operator to
  check first the providers and pools that discobot's people could have changed.
  That includes every pool on the same provider account or the same machine as
  one of theirs, since control of one can reach the others. Those pools have to
  be made again.

**Every server that shares the database must know these rules.** A server
records its level on its cluster lease (`ServerLevel` in
`server/internal/model/model.go`), and this feature adds a level. While a server
below it is running, the others refuse a write that sets a collector field.

When a server sees an older one, it sets the block, deletes any collector
settings that are stored, and removes the files. The older server may have
accepted assertions, and it does not record that. If every server is replaced by
an older one, none is left to notice. An operator who rolls back therefore has to
clear the settings first, and the documentation says so.

**`server.yaml` follows the same rules.** When an entry has collector fields that
may not be stored now, the server applies the rest of the entry, leaves those
fields out, and warns at startup. It applies them once the block is cleared and
no older server is running.

**Changing the endpoint requires the headers again.** A write that changes
`proxyOtelEndpoint` while `proxyOtelHeaders` has a sealed value must either
supply the headers again or clear them. Otherwise it gets a 400.

**A pool exports only through a route the operator chose.** A project's admin can
give a pool an outbound proxy and a CA certificate of their own. An export
through that proxy, trusting that CA, would let the proxy's owner read the
headers. So the server gives a pool the collector settings only when its
outbound proxy settings come from one of these:

- the server's configuration;
- the server itself, when it made the pool inside a discobox;
- a write to the pool by the operator.

The server already records when a signed-in person sets a pool's proxy
(`PersonSetProxy` in `server/internal/model/model.go`). Every server that lets
people sign in keeps that field up to date.

A pool that does not qualify exports nothing, even if no headers are set.
Reading the pool shows that its telemetry is off, and why.

**Export follows what the pool is running, not only what is stored.** A pool can
keep its old proxy and CA after the stored settings change. A `libkrun` or `vz`
VM keeps them until it restarts, and any pool keeps them when an apply fails.

- **The proxy exports only when two revisions match.** The settings file names
  the revision of the outbound settings it was written for. The pool's own
  outbound settings carry their revision too. The proxy exports nothing when the
  two differ or either is missing. The
  revision is the server's, from before a local VM's driver replaces the proxy's
  address with that of its relay. After that replacement, two different proxies
  can look the same.
- **When a pool stops qualifying**, the server removes the settings file and
  gets the running proxy's answer that it has stopped exporting. Only then does
  it install the new outbound proxy or CA. If the proxy cannot answer, the server
  restarts it once the file is gone. A proxy that is not running, or that is too
  old to export, needs no answer. If the file cannot be removed from a running
  pool, the server does not install the new settings, and it tries again at the
  next reconcile.
- **When a pool's container is stopped** and its outbound settings have changed,
  the server removes the settings file from the container before it starts it. A
  local VM's relay already leads to the new proxy when the VM boots, while the
  container on its disk still has the old settings, with matching revisions.
- **When a pool qualifies again**, the server places the file only after the
  pool has applied the new outbound settings and has no restart pending.

**A copy of a provider has no collector settings.** This applies to the copies
that new projects get of a default provider, and to a provider copied with its
project. Otherwise each copy would keep the old token after the operator rotated
it, and keep exporting after the operator turned export off. The operator can
set the fields on a copy, with a token of its own.

**A driver's endpoint write does not ask for the collector's headers.** Today a
write that changes a field marked `Privileged`, such as boxd's address, must carry
every secret field that the provider type declares, including one that never had
a value (`checkPrivilegedWrite` in
`server/internal/resources/providers/service.go`). A new secret field would make
all of those writes fail. The rule would instead require only the secrets that
are sent to the endpoint being changed. For a driver's endpoint, those are the
driver's secret fields, as today. This does not let anyone but the operator move
the headers, because while a server holds them only the operator can write
providers.

**The collector's endpoint is not marked `Privileged`.** The server checks a
`Privileged` endpoint against its `providerEndpoints` setting, so an operator
would have to list a collector on a private address there. That list also
decides which private addresses the discoboxes of signed-in people may reach
(`Allowed` in `server/internal/resources/sandboxes/destinations.go`). Listing
the collector would open it to them.

### 3. The credential reaches the pool in a file of its own

The server writes the settings, headers included, to one file on the pool,
owned by root with mode 0600. It is placed beside the bootstrap, as a
machine pool's provisioning key is. Only the proxy reads it.

- The headers never enter `proxy.env`, so the BuildKit mediator does not get
  them. They are not in the bootstrap, a process's environment or arguments, a
  container's labels, a log line, or an error.
- The file is not in any directory that is mounted into a sandbox.
- With both signals off, or on a pool that does not qualify under §2, the server
  places no file and removes an earlier one.
- A pool's container or machine that is made again gets the file again.

**A pool holds the credential in the clear.** Someone who takes over a pool can
read it, and the credential of any other pool that they can reach from there,
such as one on the same provider account or the same Docker host. Operators should use a token that can only write telemetry, and a
different one for each provider and each copy, so that one can be revoked alone.
The documentation says this.

**The proxy watches the file and applies a change while it runs.** A new token, a
new endpoint, or turning a signal on or off replaces or stops the exporter. It
restarts nothing, cuts no connection, and stops no sandbox. It does not wait for
a handover that is still under way, as a change to the pool agent's own settings
does.

The proxy already watches the file that lists its sandboxes' secrets
(`watchSecretsFile` in `pool-agent/proxyagent/secrets.go`), but that code ignores
a missing file and one whose modification time is not newer. This watch compares
the file's contents instead, and a missing or unreadable file stops the exporter.

The provider write asks for a reconcile of each pool at once, and that reconcile
places the file. A pool that cannot be reached keeps the old settings until it
can.

**Only the active proxy exports.** During a handover, a proxy that is waiting to
take over exports nothing. One that is told to drain sends what it has, within
the time limit in §7, and exports nothing after that.

Two things that happen on other provider writes must not happen on this one:

- **Rebuilding the provider.** When a provider's stored configuration or its
  sealed bytes change, the server closes the provider and builds it again
  (`buildKey` in `server/internal/sandbox/manager.go`). For `libkrun`, `vz`, and
  `wslc`, closing it powers off every pool's VM. Rotating a telemetry token would
  then stop every sandbox on that provider. So the collector settings are not
  part of what a provider is built from. The server resolves them for each pool
  when it reconciles the pool, as it does the pool's outbound proxy. The
  comparison has to use the opened values, because sealing the same values again
  gives different bytes.
- **Placing the pool again.** The settings stay out of the revision that makes a
  Docker pool's container again (`configRevision`), and out of the fingerprint
  that restarts a pool's agent and proxy (`PlacementFingerprint`).

A pool whose provider sets none of these fields gets no file, and no restart
beyond the upgrade's own.

### 4. A span carries only attributes on a fixed list

The audit database in the pool already records each request in full. A span is
for timing and failures, and it leaves the pool. It may carry:

- the sandbox's ID;
- the destination's host and port, the request method, and the response status,
  under the rules below;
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

**A host or a method can hold a secret too**, because the sandbox writes both.
The list checks an attribute's name, so these two values have rules of their own:

- The proxy compares the host with the raw secret values that it holds for that
  sandbox, without regard to case because host names have none. It leaves the
  host out when the host contains one of them.
- It never waits for a secret value to do this. When it lacks any of the values
  that the sandbox is configured with, it leaves the host out.
- It leaves the host out of the span of a request it refuses.
- A method outside the standard set is recorded as `_OTHER`.

These rules apply to every span that names a destination: HTTP requests,
`CONNECT`, passthrough connections, and SOCKS connections. They do not catch a
secret that a program in the sandbox encodes into a host name itself.

**Trace context does not cross the proxy.** The proxy ignores a `traceparent`
header that a sandbox sends, and adds none to the requests it forwards. A
sandbox therefore cannot choose which of its requests are traced or attach them
to another trace, and a destination learns nothing about the operator's traces.

### 5. Metrics never name a sandbox or a host

The proxy records:

- request duration, as a histogram;
- cache hits and misses;
- the length of each audit queue, the one for requests and the one for DNS;
- audit records dropped;
- audit write failures.

Their labels come from fixed sets, such as the method, the class of the status,
and the outcome. A method is recorded as it is on a span (§4). A sandbox's ID and a
destination's host are never labels, because each new value would create another
time series.

The pool engine's own polling of its provider is in neither spans nor metrics.
The audit leaves it out already, because it would outnumber the sandboxes'
requests.

### 6. Each proxy process identifies itself

Traces and metrics carry `service.name` `discobox-pool-proxy`, the version, the
project's ID, the pool's ID, and a `service.instance.id` that is new each time
the process starts. The instance ID is needed because a proxy that takes over
starts its counters at zero while the one before it may still be sending its
last ones, and a collector would otherwise mix the two.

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
  CA certificates. §2 makes sure that those are the operator's. It does not go through the pool proxy itself, so exports are
  not audited and do not create spans.

### 8. Background failures are logged whether or not traces are on

Work that belongs to no request logs its failure to the proxy's standard logger:

- the retention sweep, and the wait before it;
- the spool budget;
- dropping retired columns, and finishing a handover of the audit;
- the response cache's handover;
- audit writes;
- reading model usage out of recorded responses.

The proxy also logs dropped audit records, with how many were dropped and why.
A dropped record has no audit row, so without the log line only a counter would
show the loss.

A failure or a drop that repeats is logged when it starts, and then at most once
a minute with a count. A request's own failure is not logged, because its audit
row records it.

A log line carries the text of the background work's error, so that an operator
can act on it. It never carries a request's URL, headers, or body, or a secret
value. An error that could contain one, such as an HTTP client's, is reduced to
its type.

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
- **Refuse discobot's people the routes that reach a pool's machine**, on
  providers that hold collector headers. A server with discobot could then
  export. But the list would have to cover provider writes, the console, and
  every such route added later, and it would do nothing about a machine that
  someone changed before the headers were set.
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
- **Copy the collector settings with a provider.** New projects would export
  with no further step. Every copy would hold the operator's token, keep it after
  a rotation, and go on exporting after the operator turned export off.
- **Export past the pool's own proxy, straight to the collector.** Telemetry
  would keep working when a project's admin sets a proxy. But a pool that needs a
  proxy has no other route out, and the admin's CA would still have to be kept
  from the exporter.
- **Restart the proxy to apply a change**, as for the pool's other settings. It
  needs no watcher. It would cut connections on most pools. On a remote disco-vm
  pool, a change made while an earlier handover drains would wait for up to 30
  minutes, with the old token in use.
- **Accept that a change powers off local VMs**, as a change to
  `proxyAuditRetention` does today. It needs no new code. It would make rotating
  a leaked token cost every running sandbox, so operators would put it off.

## Consequences

- Whoever can read the collector sees which hosts each sandbox contacts, and
  when.
- An operator who wants telemetry from a project that got a copy of a provider
  sets the fields on that copy. Rotating a token is a write for each provider and
  each copy that has one.
- A project's admin can stop a pool's telemetry by setting the pool's outbound
  proxy. On a `libkrun` or `vz` pool, it starts again only after the VM restarts.
- A server that is used through discobot has no telemetry from its pools.
- An operator of an existing server has to clear the block once, with a command,
  before the first use of telemetry. A new server needs no such step.
- An operator who starts to use discobot has to turn telemetry off first, and
  should revoke the collector's token.
- Starting an older server beside newer ones deletes the collector settings. The
  operator has to clear the block and set them again. Until the newer servers
  notice the older one, which takes up to a minute, the headers are still on the
  pools.
- Connections that a draining proxy finishes are not in the telemetry. The audit
  still records them.
- A refused request has no host on its span. Its audit row has it.
- An operator who needs a request's URL reads it from the pool's audit, for as
  long as the audit keeps it.
- A pool that runs an agent bundle from before this change ignores the file and
  exports nothing. No error says so.
- Each start of a proxy begins new time series, because its instance ID is new.

## Open for the implementation

- The exact names of metrics, labels, and span attributes. They follow
  OpenTelemetry's conventions where one exists.
- The settings file's name and format, and how a provider's fields declare which
  secrets go to which endpoint (§2).
- How the server asks the proxy whether it has stopped exporting.
- How often metrics are exported. The server's default is 60 seconds.

## Deferred

- **Telemetry on a server that accepts discobot's assertions.** Revisit when
  those people are held to a role, as people who sign in are.
- **Forwarding through the server.** Revisit when an operator has pools that
  cannot reach any collector they are able to run.
- **Exporting from the sandbox's bridge.** The bridge runs inside the sandbox,
  so any credential it held would be the sandbox's to read. Revisit with a
  design that gives it none.
- **Exporting the proxy's logs.** Revisit when an operator needs them somewhere
  other than the pool's own logs.
- **Client certificates for the collector.** Revisit when an operator's
  collector accepts nothing else.
