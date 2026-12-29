# 26-12-29-527 — A pool names the collector its proxy exports to, and a span names only the host

- **Status**: Proposed
- **Date**: 2026-12-29
- **Issue**: [#2951](https://github.com/discobox-ai/discobox/issues/2951)
- **Relates to**:
  [26-11-05-814](26-11-05-814-pool-outbound-proxy-is-delivered-before-bootstrap.md),
  which put a pool's outbound proxy on the pool. These settings are stored and
  written the same way, and exports leave through that proxy;
  [26-12-14-049](26-12-14-049-a-person-signs-in-through-an-identity-provider-and-a-projects-admins-grant-their-role.md)
  §5, whose rule for addresses that a person gives the server also covers the
  collector's address;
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

**Each pool has its own telemetry settings: an OTLP/HTTP collector, the headers
to send it, and a switch each for traces and metrics. The operator and the
project's admins set them, as they set the pool's outbound proxy. The project
supplies the collector's credential and trusts whoever administers the pool with
it. The credential is sealed in the pool's row and reaches the pool in a file
that only the proxy reads. A span names the sandbox and the destination host, and
never a path or a query.**

### 1. The settings are on the pool

Pool create and pool update take an optional `telemetry` object, beside `proxy`:

| Field | Meaning | Default |
| --- | --- | --- |
| `endpoint` | The collector's base URL. The proxy adds `/v1/traces` and `/v1/metrics`. | none |
| `traces` | Export traces. | `false` |
| `metrics` | Export metrics. | `false` |
| `traceRatio` | The share of traces to keep, between 0 and 1. | 1 |
| `headers` | Headers sent to the collector, as an object of names and values. Write-only. | none |

The existing permissions for creating and updating a pool decide who can set
them. For people who sign in, that is the `project_admin` role. No provider field
and no `server.yaml` entry sets them. The server's own `OTEL_*` settings do not
reach a pool, and a pool's settings do not change what the server exports.

This example configures two pools of one provider. The first exports to one
collector, and the second exports only metrics to another. The pool update route
and `discobox admin api serve` exist today. The `telemetry` object is what this ADR
adds.

In one terminal, serve the API on a private socket:

```bash
mkdir -m 700 ~/.discobox-api
discobox admin api serve --listen "unix://$HOME/.discobox-api/api.sock"
```

In another, update the pools. `local` is the server's name, which
`GET /v1/servers` on the socket lists. `default` is the project, and `pool_east`
and `pool_west` stand for the pools' IDs:

```bash
pools=http://localhost/v1/servers/local/api/projects/default/pools
update() {
  curl --unix-socket ~/.discobox-api/api.sock -X PATCH \
    -H 'Content-Type: application/json' --data @- "$pools/$1"
}

update pool_east <<'JSON'
{"telemetry": {
  "endpoint": "https://otel.example.com",
  "traces": true, "metrics": true, "traceRatio": 0.1,
  "headers": {"Authorization": "Bearer EAST_TOKEN"}}}
JSON

update pool_west <<'JSON'
{"telemetry": {
  "endpoint": "https://metrics.example.net",
  "metrics": true,
  "headers": {"X-Api-Key": "WEST_TOKEN"}}}
JSON
```

**A write replaces the whole object, except the headers.** The rules are:

- An update without `telemetry` leaves the settings as they are.
- `"telemetry": null` removes all of them, headers included.
- A `telemetry` object without `headers` keeps the stored headers, because the
  caller cannot read them back.
- `"headers": {...}` replaces all the stored headers, and `"headers": {}` clears
  them.
- **Changing `endpoint` requires `headers` in the same write**, with new values
  or `{}`, when headers are stored. Otherwise the server answers 400. Removing
  `endpoint` counts as changing it. A stored token therefore never follows an
  edited URL.
- The endpoint and the headers are sealed together as one value. The server
  compares the endpoints while it holds a lock on the pool's row, so two writes
  at once cannot pair one's token with the other's URL.

Reading a pool returns every field except the headers' values. It lists the
headers' names. Anyone who can view the project can read this, so the
documentation tells people to put a credential in a header and never in the
endpoint's path.

The server refuses settings when:

- traces or metrics are on and there is no endpoint;
- the endpoint is not an `http` or `https` URL, or it has a user name, a query,
  or a fragment;
- there are headers and the endpoint is not `https`;
- a header's name or value is not valid in HTTP, or the header is one that HTTP
  or the exporter sets, such as `Host` or `Content-Length`;
- there are headers and the server has no encryption provider to seal them with;
- the endpoint's address is not allowed (§2).

**Each pool's settings are its own.** They are stored in the pool's row, and
nothing else holds a default for them. Changing one pool's token writes that
pool's row, reconciles that pool, and replaces the file on that pool. A project
that gets a copy of a default provider gets no telemetry settings, because a
provider has none. When the operator copies a project with its pools, the copied
pools have none either, as they have no copy of the outbound proxy today.

The settings cover the pool proxy process only. The pool agent, the BuildKit
mediator, and the bridge inside each sandbox still export nothing.

### 2. A project trusts its pool administrators with the credential

**Anyone who administers a pool can obtain the collector credential that the pool
uses.** They choose its collector, its outbound proxy, and the CA certificates it
trusts, so they can have an export sent through a proxy that reads it. This is
also true when the server's operator entered the token. The server does not try
to prevent it.

The documentation tells operators and admins to use a token that can only write
telemetry, that is limited to one project, and that they are willing to give to
everyone who administers that project's pools. A different token for each pool lets
them revoke one alone.

**Nobody else gets the credential from Discobox.** The headers are sealed at rest
in the pool's row, with the same keys as the outbound proxy's credentials. They
are never in an API response, a log line, an error, or a sandbox. Someone who
takes over a pool's machine can read the pool's copy (§3).

**A collector that a person chose may be only a public address, unless the
operator allows it.** The proxy process connects from the pool's own network, and
on a local provider that is the network of the server's machine. Without a limit,
an admin could name an internal service as the collector and have the pool send
requests to it. "A person" here is someone who signs in, as in 26-12-14-049.

- **The server records whether a person set the endpoint**, as it does for the
  outbound proxy (`PersonSetProxy` in `server/internal/model/model.go`). A write
  that leaves the endpoint unchanged leaves the record unchanged.
- **The server checks the address when a person sets it.** It refuses a host that
  is, or resolves to, an address that is not public, and a host that it cannot
  resolve, unless `providerEndpoints` lists the host. This is the check that a
  person's outbound proxy gets today (`checkPersonProxy` in
  `server/internal/resources/pools/outbound.go`).
- **The exporter checks again each time it connects**, against the address it is
  connecting to. A name that resolved to a public address when it was saved and
  to a private one later is refused.
- **An operator's endpoint may be private.** An operator who runs a collector on
  a private network sets the endpoint on the pool. Listing the collector in
  `providerEndpoints` instead would also let the discoboxes of signed-in people
  on that server's local pools reach it.

**Some addresses are refused whoever set the endpoint:**

- the pool's own loopback;
- link-local addresses and the clouds' metadata addresses, even when
  `providerEndpoints` lists them;
- the pool's outbound proxy itself, named as the collector.

When the exporter connects directly, the first two also cover a name that
resolves to one of those addresses. Through an outbound proxy, they cover an
address written in the endpoint, and `localhost`. The proxy already treats
sandboxes' requests to loopback and link-local addresses in this way
(`proxy/dial.go`).

**The exporter does not follow redirects.** A public collector could otherwise
send it, with its headers, to another address. A redirect is a failed export.

**Exports leave through the pool's outbound proxy, whoever set it.** Setting,
changing, or removing the outbound proxy does not turn telemetry off. The
`noProxy` list applies to the collector as to any other host. These rules protect
the network that the outbound proxy is reached from:

- **The server checks the outbound proxy's address when a person sets it**, as it
  does today.
- **The exporter checks the address again each time it connects to a proxy that a
  person set.** The rule is the one for a person's collector.
- **On a `libkrun` or `vz` pool, the relay makes that check instead.** There, the
  pool connects to a relay, and the relay on the server's machine connects to the
  outbound proxy. The relay checks nothing today (`UpstreamDialer` in
  `pkg/pooloutbound/relay.go`), so this ADR adds the check. It covers every
  connection through the relay, because the relay cannot tell an export from a
  sandbox's request. The driver tells the relay whether a person set the proxy
  when it starts the relay for that proxy.
- **The pool's proxy then accepts the relay's address**, which is a private one,
  for exports and for sandboxes' requests. Today it appears to refuse that address
  for sandboxes' requests when a person set the proxy (`CheckUpstream` in
  `proxy/dial.go`), which would block them all. The relay's check has to be in
  place before the pool's proxy accepts the address.
- **An outbound proxy resolves the collector's name itself**, so the exporter
  cannot check the address that the proxy connects to. For an endpoint that a
  person set, the exporter refuses a name that the pool resolves to a private
  address, as `refuseNamed` in `proxy/dial.go` does for sandboxes held to public
  addresses. A name that the pool cannot resolve is the outbound proxy's to
  allow or refuse. An operator whose proxy reaches private services restricts it
  there, as 26-12-14-049 §5 says.

### 3. The credential reaches the pool in a file of its own

The server writes the settings, headers included, to one file on the pool,
owned by root with mode 0600. It is placed beside the bootstrap, as a
machine pool's provisioning key is. Only the proxy reads it. The file also says
whether the endpoint may be private (§2). Whether the outbound proxy may be
private is delivered with the outbound proxy's own settings, so that it always
describes the proxy in use.

- The headers never enter `proxy.env`, so the BuildKit mediator does not get
  them. They are not in the bootstrap, a process's environment or arguments, or a
  container's labels.
- The file is not in any directory that is mounted into a sandbox.
- With both signals off, the server places no file and removes an earlier one.
- A pool's container or machine that is made again gets the file again.

**A pool holds the credential in the clear.** Someone who takes over a pool can
read it, and the credential of any other pool that they can reach from there,
such as one on the same Docker host.

**The proxy watches the file and applies a change while it runs.** A new token, a
new endpoint, or turning a signal on or off replaces or stops the exporter. It
restarts nothing, cuts no connection, and stops no sandbox. It does not wait for
a handover that is still under way, as a change to the pool agent's own settings
does.

The proxy already watches the file that lists its sandboxes' secrets
(`watchSecretsFile` in `pool-agent/proxyagent/secrets.go`), but that code ignores
a missing file and one whose modification time is not newer. This watch compares
the file's contents instead, and a missing or unreadable file stops the exporter.

**A telemetry update does not make the pool again or restart its agent.** The
server handles it in this order:

1. The update stores the sealed settings and asks for a reconcile of that pool,
   as every pool update does.
2. The reconcile opens the settings, as it resolves the pool's outbound proxy.
3. The reconcile compares what the pool runs with what it should run. The
   telemetry settings are in neither value that it compares: the revision that
   makes a Docker pool's container again (`configRevision`), and the fingerprint
   that restarts a pool's agent and proxy (`PlacementFingerprint`). A telemetry
   update changes neither, so nothing is made again or restarted.
4. The reconcile places the file, or removes it. Placing a file in a running pool
   runs nothing there (`PlaceBoxFiles` in `server/providers/poolruntime/box.go`).

A pool that cannot be reached keeps the old settings until it can. A pool with no
telemetry settings gets no file.

An update of the outbound proxy still applies as it does today, which can restart
the proxy or wait for a VM to restart. The exporter uses the outbound proxy that
the running proxy process uses.

**Only the active proxy exports.** During a handover, a proxy that is waiting to
take over exports nothing. One that is told to drain sends what it has, within
the time limit in §7, and exports nothing after that.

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
to another trace, and a destination learns nothing about the pool's traces.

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
  CA certificates. A project's admin may have chosen both (§2). The exporter does
  not go through the pool proxy itself, so exports are not audited and do not
  create spans.
- A failed export is logged as a background failure (§8), with the kind of error
  or the response's status code. The collector's response body is never logged.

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

### 10. Three checks show that pools are independent

The implementation has a test for each, on two pools of one provider that export
to two collectors with different tokens.

| Check | Do this | Expect this |
| --- | --- | --- |
| Pools are independent | Send traffic through a sandbox on each pool. Then turn the first pool's telemetry off. | Each collector gets only its own pool's ID and token. The second pool goes on exporting, and its file is unchanged. |
| An admin's outbound proxy works with telemetry | As a `project_admin`, set `proxy` on the first pool to a proxy at an allowed address. | The first pool's exports reach its collector through that proxy, and so does a sandbox's request to its own destination. The second pool's exports do not use it. The test also runs on a `libkrun` or `vz` pool. |
| Rotating or clearing a token touches one pool | Write new `headers` to the first pool, then `{}`. | The first collector sees the new token, then none. The second collector sees the same token throughout. No proxy, agent, or sandbox on either pool restarts, and open connections stay open. |

## Alternatives rejected

- **Put the settings on the provider, with a credential only the operator can
  use.** An operator would set them once for all of a provider's pools. But a
  project's admin can change the outbound proxy and the CA of a pool, and could
  read the operator's token that way. Preventing it took a rule for each way to
  reach a pool, and turned telemetry off on every pool whose proxy an admin had
  set. It also left the admin unable to turn telemetry on.
- **Give every pool the server's own `OTEL_*` settings.** It needs no new
  setting. But it would send the server's collector credential to every rented
  machine, start exporting sandbox activity on an upgrade nobody asked for it
  in, and fail wherever the pool cannot reach the server's collector.
- **Stop exporting when a project's admin sets the outbound proxy.** It would
  keep the token from that proxy. The admin is trusted with the token (§2), and a
  pool that needs a proxy to reach the internet would have no telemetry.
- **Export past the pool's outbound proxy, straight to the collector.** A pool
  that needs a proxy has no other route out.
- **Let a project's admin name any address as the collector.** A pool's sandboxes
  can already reach private addresses on some providers. On a provider that runs
  on the server's machine they cannot, and the exporter would be a way around
  that.
- **Keep the stored headers when the endpoint changes.** It saves typing the
  token again. A mistyped or changed URL would then receive a token meant for
  another service.
- **Send telemetry to the server, which forwards it to the collector.** The
  credential would never leave the server, and a pool would need no route to the
  collector. But every request of every sandbox makes several spans, and all of
  them would cross the control-plane connection that also carries a pool's
  operations. The server would have to buffer, limit, and authenticate them.
  That is a collector's job, and a project can run one where its pools reach it.
  Deferred, below.
- **Put the settings in `proxy.env` as `OTEL_*` variables.** The SDK would read
  them with no code. The mediator would get the credential too, and the
  proxy's environment would hold it for as long as it runs.
- **Export the URL without its query.** It shows which endpoint of a host is
  slow. It also exports every credential that a service puts in a path.
- **Export the host without the sandbox's ID.** It reveals less. Someone who
  sees a failing request could not find whose it was, or its audit row.
- **Remove secrets from spans where each span is created, with no list at
  export.** That is today's approach, and it missed the query, the cache key,
  the forwarded URL, and error text.
- **Restart the proxy to apply a change**, as for the pool's other settings. It
  needs no watcher. It would cut connections on most pools. On a remote disco-vm
  pool, a change made while an earlier handover drains would wait for up to 30
  minutes, with the old token in use.

## Consequences

- Whoever can read the collector sees which hosts each sandbox contacts, and
  when. A project's admin chooses that collector for every sandbox on the pool,
  including other members' sandboxes.
- A project's admin can redirect a pool's telemetry or turn it off, including
  telemetry that the operator set up. The server does not tell the operator.
- An operator with several pools configures each one, and rotates each one's token
  separately.
- An admin whose collector is on a private address needs the operator to set the
  endpoint, or to list it in `providerEndpoints`.
- An admin cannot save a collector whose name the server cannot resolve, even if
  the pool could reach it through its outbound proxy. The operator can set it, or
  list it in `providerEndpoints`.
- A pool whose outbound proxy a person set may restart once after the upgrade,
  because its outbound settings then also say that a person set the proxy (§3).
  A `libkrun` or `vz` pool gets the relay's check when its VM next starts.
- An admin cannot see why an export fails, because a pool's logs are the
  operator's to read. They see only that nothing arrives at the collector.
- Connections that a draining proxy finishes are not in the telemetry. The audit
  still records them.
- A refused request has no host on its span. Its audit row has it.
- Someone who needs a request's URL reads it from the pool's audit, for as long
  as the audit keeps it.
- A pool that runs an agent bundle from before this change ignores the file and
  exports nothing. No error says so.
- Each start of a proxy begins new time series, because its instance ID is new.

## Open for the implementation

- The exact names of metrics, labels, and span attributes. They follow
  OpenTelemetry's conventions where one exists.
- The settings file's name and format.
- How often metrics are exported. The server's default is 60 seconds.

## Deferred

- **A default for all pools in `server.yaml`**, as `pools.proxy` is for the
  outbound proxy. Revisit when an operator has too many pools to configure one at
  a time, and can give all of them one token.
- **Command-line flags for these settings.** The outbound proxy has none either.
  Revisit both together.
- **Showing a pool's export failures when the pool is read.** Revisit when admins
  cannot tell from the collector what is wrong.
- **Forwarding through the server.** Revisit when a project has pools that
  cannot reach any collector it is able to run.
- **Exporting from the sandbox's bridge.** The bridge runs inside the sandbox,
  so any credential it held would be the sandbox's to read. Revisit with a
  design that gives it none.
- **Exporting the proxy's logs.** Revisit when an operator needs them somewhere
  other than the pool's own logs.
- **Client certificates for the collector.** Revisit when a project's
  collector accepts nothing else.
