# Proxy Design

## Package Role

`proxy` is the reusable pool-scoped network proxy component.
`pool-agent/proxyagent` runs it and uses its certificate preparation output when
launching sandboxes, but the proxy package owns certificates, traffic policy,
HTTP/SOCKS handling, SSH termination, sentinel secret swapping, disk response
caching, and audit persistence.

The component lives in the root module so pool-agent and sandbox-agent share its
configuration and certificate material contracts without depending on server
internals. It has no logger of its own: the datapath, cache, audit writer, and
retention sweep report through OpenTelemetry spans (`proxy.*`). The one
exception is reclaiming the audit database's free pages, whose conversion and
failures are also written to the standard logger.

The process that runs it, the pool's proxy unit, can also be profiled: on a
pool with profiling on it serves Go's pprof profiles on its own loopback
listener, which the pool agent relays
([`pool-agent/DESIGN.md#runtime-observability`](../pool-agent/DESIGN.md#runtime-observability)).
The proxy refuses that loopback as a sandbox's destination, as it does all of
the pool's own loopback (`errOwnLoopback`).

## Architecture

```mermaid
flowchart LR
    sandbox["Sandbox processes"] -->|"HTTP_PROXY / HTTPS_PROXY / ALL_PROXY"| local["sandbox-local bridge"]
    local -->|"mTLS client cert"| pool["pool proxy (first-byte protocol detect)"]
    pool --> mitm["HTTP/HTTPS MITM (goproxy)"]
    pool --> socks["SOCKS5"]
    socks --> sshmitm["SSH termination"]
    mitm --> cache["disk cache"]
    mitm --> audit["async audit writer"]
    mitm --> spool["body / stream spool files"]
    socks --> audit
    audit --> sqlite["gormdb SQLite"]
    mitm -->|"optional"| upstream["upstream proxy"]
```

The pool proxy requires client certificates. Client identity is the verified
mTLS certificate's CommonName (the sandbox ID; the serial when the CN is empty)
and is attached to every HTTP audit row, SOCKS connect row, gateway
decision, destination policy decision, cache event, and upgraded-stream audit
row. It travels with the connection, never by address: on the request
context, in the CONNECT's `connectTunnel` for the requests read from its
tunnel, and in a SOCKS connection's own rule. A request with no identity is
refused ([Runtime Policy](#runtime-policy)). The listener sniffs each
connection's first byte: `0x05` is served as SOCKS5, an ASCII capital letter
as HTTP, and anything else (SOCKS4 included) is
closed. Every allowed `CONNECT` is MITM'd with a per-host certificate from the
MITM CA, naming the host as `hostscope.Host` spells it (lowercase, without a
trailing dot: a client's `host.:443` gets a leaf for `host`; policy compares
`hostscope.Normalize`, which also rewrites IP literals, but the leaf keeps the
IP as the client wrote it), except one to a host the client's passthrough names, which is spliced
to the origin unread ([Passthrough](#passthrough)). The certificate is reused
for the client's later connections to the host
([Leaf certificates](#leaf-certificates)).

An authority whose port is not written as its number (`h:0443`, `h:`) is
answered `400` and audited as blocked, in a `CONNECT` and in a request's URL
or `Host`, before any policy reads it: Go dials each as a port the string
does not say, and every rule keyed by a port reads it once, as
`hostport.Port` writes it. A port with a sign (`h:+443`) in a `CONNECT` or
an absolute URL never reaches the handler: `net/http` refuses the request
line with its own `400`, and no row is written. In a plain request's `Host`
header it is refused and audited like the rest; in a tunneled request's `Host`
goproxy closes the tunnel before any handler runs, since it builds that
request's URL from the `Host`, so the client gets no `400` and no row is
written.

So is an authority whose host is not written in ASCII (`ｅxample.com`,
`１２７.0.0.1`, `example。com`): policy reads it as Go's transport maps it
for a direct dial (`hostscope.Normalize`), but `net/http` hands an upstream
proxy its plain punycode instead, another and registrable name, and a
`CONNECT` is dialed or handed on as written. A client writes an
internationalized name in its punycode form. A SOCKS destination so named is
refused by the rule too.

A request read from a tunnel is for the `CONNECT` authority's host, while
policy — the filter, the gateways, and the secret swap — judges its `Host`. So
a tunneled request whose `Host` or absolute URL names any other host is
answered `421` and audited as blocked, never sent: otherwise a credential bound
to one host could be sent to another. Only the host binds every request: an
HTTP/1 origin-form request (`GET /path`) also goes to the `CONNECT`'s port
(`connectTunnel.pin`; goproxy would take it from the inner `Host`), while an
absolute-form URL or an h2 `:authority` goes to the port it names. A tunnel
whose client skips TLS is served in plaintext; a request in it whose
destination is port 443 — its URL's port, or the tunnel's when the URL names
none — still goes upstream over TLS (span attribute
`proxy.http.tunnel_upgraded`), and every other request in a plaintext tunnel
stays plaintext. Zig's HTTP client (ziglang/zig#19878) needs this: it sends
plaintext HTTP inside an HTTPS `CONNECT`.

The sandbox-local bridge accepts localhost traffic from sandbox processes and
splices it, protocol-agnostic, onto an mTLS connection to the pool proxy
carrying the sandbox's client certificate. Its `Dialer` is how anything in a
sandbox reaches a pool service — the bridge, and the credentials relay in
`sandbox-agent/credentials` — and it has two layers:

- **Transport**, chosen by the URL's scheme through [`wire`](../pkg/wire), the same
  place every other transport in the system is chosen: `https://host:port`
  dials TCP (a Docker pool's `https://discobox-pool-proxy:17080`),
  `vsock://cid:port` an AF_VSOCK context, and `unix:///path` a socket, so a
  sandbox with no network interface at all can still reach its pool (ADR 0144
  §4). `wss://edge/tunnel/<service>` opens a [`wstunnel`](../pkg/wstunnel)
  stream through an HTTPS edge that terminates TLS, for a pool reachable only
  behind one ([ADR 26-10-23-719](../docs/adr/26-10-23-719-a-sandbox-may-reach-its-pool-through-a-websocket-tunnel-with-its-mtls-inside.md)).
  `http` is refused: nothing speaks plaintext to the pool. An https URL names
  the pool by discobox's private name; `address` in `bridge.json`, when the
  pool states one, is discobox's own answer for that name — a machine pool's
  provider host — which is dialed in its place, keeping the port, and
  resolved at each dial ([ADR 26-10-29-481](../docs/adr/26-10-29-481-a-machine-sandbox-and-its-pool-reach-each-other-at-their-private-urls-over-tls-the-pools-ca-issues.md)
  §2). It answers an https URL's name alone. Every bridge config is
  written and read as one type, `bridge.File`, whose `File.Dial` gives the
  `DialConfig` a `Dialer` is built from, so a field the intake writes reaches
  every reader.
- **mTLS**, identical on every transport. The client certificate's common name
  stays the tenant identity, so the proxy is unchanged and learns nothing about
  hypervisors or edges. The pool's certificate is verified against
  `serverName` from `bridge.json`, or the URL's host when that is empty; a
  `vsock` or `unix` URL has no host, and a `wss` URL's host is the edge's, so
  each needs `serverName`, and the pool states it in every bridge config it
  stages.

A `wss` Dialer keeps the tunnels whose streams ended cleanly and starts the
next stream on one. A tunnel carries one stream at a time — concurrent
connections take concurrent tunnels, each its own TCP connection and
congestion window — and is retired idle after 30s and reused for at most 50
minutes, inside what edges allow. A reused tunnel the edge cut while idle fails
the inner handshake, before the caller's bytes are sent, and that dial is
retried once on a new tunnel.

A tunnel through an edge that admits only a holder of its credential (a
machine pool on archil, ADR 26-11-16-619 §§2–3) reads the edge file
(`bridge.Edge`, `edgePath` in `bridge.json`) at each tunnel it opens: it
dials the file's `address` in place of the edge's name, resolving nothing,
since the sandbox's fence may close DNS, and sends the credential in the
header the file names. The TLS server name and the `Host` stay the edge's
name, which the edge routes by, so a stale address still reaches the pool.
The opening request is HTTP/1.1 alone. A renewed credential or a moved
address is the next tunnel's, with no restart; an open tunnel is not cut.

When the forwarder cannot reach the pool and the client's connection starts
with an HTTP proxy request (`CONNECT`, or absolute form), it answers `502 Bad
Gateway` with the reason, rather than a bare reset; a client that speaks
anything else (SOCKS, TLS) is closed. A tunnel that sends the edge file's credential
and receives a `401` on that opening request is refused by the edge. The
bridge's edge transport identifies that response and the 502 carries
`X-Discobox-Pool-Edge-Refused` (`bridge.EdgeRefusedHeader`, ADR 26-12-01-339
§1). A 401 to a request that sent no credential is answered unmarked.

A connection whose first request is an HTTP proxy request (`CONNECT`, or an
absolute-form `http://` request) for an IP address in one of the sandbox's own
subnets (`nestedbridge.LocalSubnets`, read per request) is connected directly,
as `NO_PROXY`'s subnet entries intend; the pool cannot reach those networks.
`NO_PROXY` alone is not enough: Node's built-in `fetch` (undici), which the
sandbox's `NODE_USE_ENV_PROXY=1` sends to the proxy, matches it only by exact
host or name suffix, never CIDR or range. Only the first request decides, and
a plain request is sent on with `Connection: close` so the client cannot reuse
it (an upgrade request keeps `Connection: upgrade` and becomes a tunnel); a client that carries requests for several hosts over one proxy connection
(Go, urllib3) honors the CIDR entries and never sends a local address here.
Names, SOCKS, and everything else are spliced to the pool unread. The pool's
build forwarder passes no subnets and decides nothing.

A splice ends the client's direction at its EOF with a half-close toward the
pool or origin (`CloseWrite`), as the pool proxy's passthrough splice does,
and with a full close when that direction ends in an error (a reset, the
bridge closing). A stream carried unread (SOCKS, a CONNECT tunnel, a direct
connection) that the client half-closes after its request still reads the
answer; a plain `http://` proxy request does not, since the pool's HTTP
server takes its client's EOF as the client gone. A client that has gone
after an EOF is found only when a write to it fails; nothing bounds the wait
for an answer.

When the pool or origin ends first (the pool proxy refusing a WebSocket
mid-stream, an origin closing), the client is half-closed in turn rather than
closed with input unread, which would reset it, and read until it ends its side
or a few seconds pass, so a client still sending finishes its send and reads
what it was sent and a clean EOF.

The bridge lives in the dependency-light `proxy/bridge` subpackage so the
`sandbox-agent` binary (and `pool-agent/buildkitagent`'s per-build forwarder)
can embed it without pulling in the full pool proxy stack (goproxy, gormdb,
cache, audit). Pool-agent wiring
(`pool-agent/proxyagent`) runs the pool host proxy as a systemd unit, prepares
certificates, stages per-sandbox client material, and publishes sentinel sets
through `ApplyConfig`.

Client identity is the tenant boundary. Rules that can expose or restrict data
must be held per client ID (the allow list's, passthrough's and gateways'
`Clients` maps, `SecretClient.ClientID`), and audit reads must support querying
by client ID so
a caller can retrieve data for a specific sandbox without scanning or mixing
unrelated sandbox traffic.

## Certificate Model

Certificate preparation is independent of running the proxy:

- MITM CA: signs per-host certificates for intercepted HTTPS.
- SSH CA (`ssh-ca`, an Ed25519 OpenSSH key, and `ssh-ca.pub`): signs the host
  certificate of every SSH session the proxy terminates
  ([SSH Termination](#ssh-termination)). It has no validity of its own and is
  never reissued. Created once with `CommitNew`, so two proxies starting
  together in a handover keep the one that landed first.
- mTLS CA: signs the pool host proxy server certificate and per-client
  certificates.
- Pool server certificate: presented by the pool host proxy listener.
- Client certificates: issued per sandbox/client identity (CN = client ID) and
  delivered in the sandbox's runtime-config document by pool-agent.
- Server certificates (`EnsureServerCertificate`): the mTLS CA signs one for a
  name the pool dials and verifies, a sandbox's agent by its private name
  (`<sandbox>.sandbox.discobox.internal`, ADR 26-10-29-481 §3), kept under `servers/<name>` and reissued within
  `RenewBefore` of expiry. `MTLSCAPath` names the CA a client verifies them
  against.
- A constrained MITM CA (`ConstrainedMITMCA`): the MITM CA restated, same
  name and key, with name constraints for given hosts, so a client trusting
  it believes the proxy's certificate for those hosts and no other. A pool's
  engine trusts it for the hosts its driver sends its key to (ADR
  26-11-11-080 §9). A pool agent's fetch of a source with a git route
  binding trusts it for the remote's host (ADR 26-12-21-520 §2). The agent
  writes only the certificate to a temporary file for Git, and removes the
  file when the fetch ends. The CA's key is never written.
- A MITM leaf for an IP address (`SignHost`) names the address in an IP SAN
  and has no common name. GnuTLS, which Git uses on Debian and Ubuntu,
  checks the common name of a leaf with no DNS SAN against the CA's DNS name
  constraints. A constrained CA for an address permits only the DNS name
  `invalid`, so a common name holding the address would make Git refuse the
  leaf.

`PrepareCertificates` creates or reuses this material — reissuing anything within
`RenewBefore` of expiry, and the server certificate when it no longer covers
`ServerHosts` — and returns `PreparedCertificates`: the `CertificateBundle` plus
per-client `ClientMaterial` (filesystem paths and proxy/CA environment values). Callers may
run it before the proxy process starts so certificates can be distributed during
sandbox setup.

### Leaf certificates

`SignHost` signs the certificate of an intercepted connection: an ECDSA P-256
key, valid for 24 hours, signed by the MITM CA. ECDSA because the proxy signs
one while the client waits, and generating an RSA-2048 key took half of a
pool host's proxy CPU (#2892).

A client that offers only RSA cipher suites fails the TLS handshake, on every
intercepted host. That is deliberate: the proxy signs no RSA certificate for
it. The failed handshake leaves no audit row.

The bundle keeps what it signed in memory and serves it again until an hour
before it expires. A new MITM CA is loaded as a new bundle, which starts with
none.

- **A certificate is kept per client and host.** One client is never served
  another's, so it can't tell from the certificate's `NotBefore`, or from how
  fast the handshake is, that another sandbox connected to the host.
- **At most 2048 are kept**, the least recently used dropped first.
- **None is kept for a host longer than 253 bytes**, the longest DNS name. A
  sandbox chooses the host string, up to the size of a request head.

### Renewal while a sandbox runs

A client certificate is renewed before it expires without restarting the
sandbox ([ADR 0126](../docs/adr/0126-a-sandbox-does-not-share-a-host-or-a-filesystem-with-its-pool.md)
§7):

- **The pool reissues** a client certificate within `RenewBefore` (30 days) of
  its expiry (365 days). Every status poll decides the sandbox's runtime-config
  document again, which calls `EnsureClientCertificate`, so a due certificate
  becomes a new revision the poll delivers
  ([pool-agent: Sandbox Runtime Config](../pool-agent/DESIGN.md#sandbox-runtime-config)).
- **The sandbox takes it without restarting.** `bridge.Material` reads the mTLS
  CA and keypair from their files on every handshake and re-parses them when
  their bytes change, so every holder of the key — the forwarders (egress,
  BuildKit, nested Docker), the credentials relay's `Dialer`, and the DNS stub —
  presents the renewed certificate from its next connection. A connection
  already open keeps the certificate it was opened with; it was valid when the
  pool verified it. The intake does not restart a bridge for material alone.
- **A half-delivered set keeps the last good one.** The intake replaces the
  certificate and key one at a time; a pair that does not load is ignored and
  tried again on the next handshake.
- **An expired certificate is never presented.** `Material.TLSConfig` refuses a
  certificate outside its validity before anything is dialed, so a sandbox the
  pool could not reach in time fails locally, saying it waits for the renewal,
  and recovers when it lands. A bridge may start on an expired certificate for
  the same reason: it serves once the renewal arrives.
- **The pool is still authenticated.** The CA that verifies the pool's server
  certificate is reloaded with the keypair, and verification is unchanged.
- **The CAs and the pool server certificate are not renewed.** A sandbox
  agent's server certificate is renewed as a client certificate is, but the
  pool's CAs and the pool proxy's server certificate are issued for ten years,
  and CA rollover is not supported:
  `PrepareCertificates` would reissue an mTLS CA inside its last 30 days, but
  nothing re-signs the server or client certificates under it, and a running
  proxy keeps the CA it started with. Sandboxes would be delivered the new CA
  and refuse the running proxy's server certificate, and a restarted proxy would
  refuse every client certificate the old CA signed. A rollover needs the old
  and new CA trusted side by side while every leaf is re-signed; it is built
  before the first CA nears that window, not here.

The build registry is reached at `registry.discobox.internal`, one of the pool
hosts below, which forwards it as the sandbox the client certificate names to
a front that admits only that sandbox's namespace (ADR 26-10-29-160). That is
0126 §7's authenticated pull and deletion; the registry itself listens on the
pool's loopback, which this proxy refuses as a destination.

## Persistence

Audit persistence uses `gormdb` with SQLite by default. The proxy package owns
schema migration and repository behavior. `gormdb` owns pool construction and
SQLite pragmas.

The HTTP request path must not block on audit database writes. Audit calls
enqueue bounded events to a background writer (`Recording.QueueSize`, shared by
HTTP and SOCKS rows). Each client has a budget in that queue: it may take a
slot only while it holds fewer than are free (`clientState.hold`). Alone a
client can fill half the queue, k clients flooding it a share of 1/(k+1) each,
and a client holding none always finds a slot, so one sandbox's flood drops its
own events and not its neighbours' (#2567). The budget has no rate: nothing is
dropped while the queue has room, so a busy sandbox's burst (an image pull) is
kept. Past its budget, or with the queue full, the recorder drops the event and
counts it instead of stalling network traffic.

DNS rows are recorded through `Server.RecordDNS` by the pool's sandbox DNS
server, which runs in the same process and has no recorder of its own (ADR
0148). They share the database's client identity, retention and write-ordered
cursor (`dns_<row>`), but not the queue: lookups have one of their own, the
single writer takes from it only when the HTTP and SOCKS queue is empty, and
each sandbox has a budget for it, a rate limit of 50 lookups a second with
bursts of 500 (`dnsAuditRate`, `dnsAuditBurst`). A lookup past either is
dropped and counted apart (`dnsDropped` beside `dropped` on `/audit/dropped`).
Every drop counts against its client as well as the pool, an HTTP or SOCKS
event over its client's queue budget included, so `/audit/dropped` answers a
`client_id` with that client's own counts and a pool-wide reader with the
totals; a client's counts and budgets go with its purge.

An HTTP row keeps each header set, the request's and the response's, up to
`Recording.MaxHeaderBytes` (16 KiB by default), measured as the row keeps it:
each value counts its name and its text JSON-escaped, as the row stores them,
and 32 bytes more, as HTTP/2 counts a header field, so empty values are not
free and a capped set holds no more than the limit says.
`RecordHTTP` redacts the event's headers whole before it is queued, by the
client's redactor and by name (`redactHeaderNames`: a sensitive header, or one
a secret was swapped into, is one `[REDACTED]`), so a credential header costs
what one `[REDACTED]` value does, whatever it held, and the queue holds no
value the row will not.

A request is held to the limit before it is sent: one whose headers are past
it is refused 431 (`RequestHeadersFit`) and recorded, blocked. A row that cut a
sent request's headers would leave out what the sandbox chose, by padding with
small headers, while the request still went out; so the recorder cuts a
request's headers only on a blocked row. A response's headers past the limit
are cut: the smallest values are kept whole, the rest left out, and the row
marks that set truncated (`RequestHeadersTruncated`,
`ResponseHeadersTruncated`). A request's method and URL are held to 16 KiB
together in the same way (`RequestLineFits`), and so is the URL a gateway
forwards to. A longer one is refused 414, whether or not the client bound below
is on, and its blocked row keeps the first 16 KiB (`RequestLineTruncated`). A sandbox can control an origin, so the proxy's
transport also reads at most `http.DefaultMaxHeaderBytes` (1 MB) of a
response's headers, over HTTP/1.1 and HTTP/2 alike, and fails the exchange past
it.

### Client bound

One client's rows may hold at most `Recording.MaxClientBytes` of the database
([ADR 26-12-21-741](../docs/adr/26-12-21-741-a-sandbox-past-its-audit-database-bound-has-its-requests-refused.md)).
The default is 2 GiB. Zero is no bound. With `Retention` zero the default does
not apply, because no row would expire to make room. The bound covers
`http_exchanges`, `socks_connects`, `dns_queries`, and `web_socket_responses`.
There is no bound on the pool's total.

```mermaid
flowchart TD
    req["request, SOCKS connect,<br/>or DNS lookup"] --> policy{"policy allows it?"}
    policy -->|no| blocked["refuse it, record a blocked row<br/>while the refused share has room"]
    policy -->|yes| admit{"do the largest rows it can<br/>leave fit the bound?"}
    admit -->|no| full["refuse it, count it,<br/>write one notice row"]
    admit -->|yes| send["reserve the room and send it"]
    send --> row["record its rows, charge each,<br/>release what is left"]
```

- **A request that would not fit is not sent.** `httpProxy.admit` reserves room
  for the largest rows the exchange can leave, as the last step before the
  request goes out, a cache hit is answered, the gate is asked, or a pool host
  is called. Without room the answer is 507 with `X-Should-Retry: false`. A git
  RPC gets git's own form. A passthrough `CONNECT` reserves its open and close
  rows before it dials. A SOCKS connect is refused before it dials. A DNS
  lookup is answered REFUSED (`Server.AdmitDNS`).
- **Each SSH operation reserves its own row** (`sshTerminator.admit`), because
  one connection carries any number of commands. Without room a command is
  answered as failed and not sent, a key is not offered, and a host key check or
  a sign-in fails, which ends the session. A key exchange the remote starts later checks
  the host key again, so it can end an open session.
- **A row of traffic that went out is never dropped for the bound.** Its event
  carries the `Admission`, and its row takes its room from it. A row larger than
  its reservation goes past the bound.
- **Shares.** Refused requests may hold a quarter of the bound, DNS lookups a
  quarter, and WebSocket model responses an eighth. A lookup past its share is
  not sent. A refused request's row, or a WebSocket response and its tokens,
  past its share is dropped and counted in `dropped`.
- **What a row is charged.** `footprintOf` computes what the row adds to the
  SQLite file from the file format and the row's GORM schema, so a new column or
  index is charged without a change here. The charge is stored on the row
  (`Charge`), with whether its exchange was admitted (`Admitted`). A row that
  the usage extractor rewrites later is charged the most it can become. A row
  from an earlier release has a charge of zero until it expires.
- **The ledger.** Each client's total is in memory (`ledger`), so the request
  path never waits on SQLite. Every transaction that adds, changes, or deletes
  counted rows runs through `Recorder.settle`. It first counts the rows another
  proxy committed during a handover, and applies its own change after the
  commit. At start the totals are summed from the rows in the background, and
  requests are admitted against what has been counted so far. The totals are
  summed again when a handover ends (`Recorder.recount`), because the other
  proxy's deletes and changed charges were not seen.
- **Text is cut to a fixed length**, except the URL of a request that was sent
  and the SSH command or user name a remote was sent. Those are reserved and
  recorded whole.
  The host, reasons, errors, TLS names, DNS answers, and model names each have a
  limit (`rows.go`). An HTTP row then has a largest size, about 87 KB with the
  default header limit.
- **What shows it.** `/audit/dropped` answers with the requests and lookups
  refused, the bytes held by kind, and the bound (`AuditStanding`). The pool
  agent reports them for each sandbox. The trail holds one blocked row with no
  method and no URL for each kind of refusal or drop, at most once between two
  sweeps (`writeNotice`).

### Writing the queue

The writer commits what is queued in batches (up to `writeBatchMax` rows, one
transaction each, in queue order), not a row at a time, so a burst costs one
wait for the database's write lock and one commit. On a pool whose disk or
other writer makes each commit slow, per-row commits let the queue grow until
it dropped rows (#2263). A purge, a handover's end, or the usage extractor's
change (`usageWrite`) is a barrier: what queued before it is committed
first. A batch that could not take the write lock or
commit, another proxy holding it past the busy timeout, is tried again whole a
bounded number of times, never a row at a time. A row the database refuses
inside the transaction sends the batch back a row at a time, so that row loses
only itself. A row never written is counted as dropped. Each commit is a
`proxy.audit.commit` span carrying its row count.

Two processes write one pool's database while a pool hands over to a new
proxy (ADR 26-11-26-536 §3; [Draining](#draining)): SQLite's write lock and
`gormdb`'s busy timeout keep their writes in turn, each process the single
writer of its own queue. A proxy's schema only adds at open. The columns it
retires it drops before it serves when it writes the database alone, and
otherwise once no draining proxy writes with an older schema
(`DropRetiredColumns`, behind `Config.SweepGate`, which the pool
proxy sets only when another proxy is active or draining as it starts), since that
one's inserts would fail on a column gone. The drop then rewrites the table
while this proxy serves, once per release that retires a column, and writes
past the queue meanwhile are dropped and counted.

A client in `Recording.UnauditedClients` is recorded not at all: no HTTP,
SOCKS or DNS row, and no body or stream spool file (`RecordHTTP` and
`RecordSOCKS` check the list themselves, DNS rows and spools through
`Recorder.records`). The
client ID is the identity of the certificate the proxy issued, never anything
in the request, so no other client can claim the exemption. A pool lists its
own engine (`pool-engine`): its polls of its driver's service, every machine
every few seconds, would otherwise outnumber all sandbox traffic and hold the
database's single writer behind them.

`Server.Close` closes every client connection, then waits (at most 30s in all)
for each connection's serving goroutine to return and for every body stream
still to record its row, and only then closes the recorder, so a request in
flight at shutdown is recorded, not dropped. The recorder then writes out its
queue, and waits for upgraded streams' spools still being written, for at most
`closeFlushBound` (30s) in all; a batch under way past that is interrupted,
what is left of the queue is counted as dropped, a spool is left as far as it
was written (as after a crash), and `Close`'s error reports both, which the
pool agent logs. A proxy closing after its drain shares the
write lock with the one that took over, and on a slow disk writing a full
queue held it, in turns with the successor, for hours (#2314). A connection goproxy hijacks is
served after net/http lets go of it: a MITM'd `CONNECT` on goproxy's own
goroutine, which closes the connection when its last request is done; a
passthrough tunnel in the handler, which writes its close row once both its
directions have ended (`Server.Close` closing the client ends them) and closes
the connection after. So `httpProxy.serveConn` returns only once the handler has returned
and the connection is closed (a plain request's upgrade goproxy closes once
its relay ends, through the same lingering `Close`). A row written when its body stream finishes (a
response body, an upgraded stream) is counted from the stream's creation to its
`finish` (the `httpProxy.recording` counter), since that can end on a goroutine no
connection waits for: the relay's other direction, or an h2 stream's handler.
An h2 stream's row that is written before its body (a refusal) is not counted,
so one Close lands on mid-refusal can still be dropped. A request still waiting
on its upstream holds `Close` until it ends or the 30s pass, as one not
hijacked always has.

Every close of a hijacked connection lingers, as net/http's closes of its own
do (`servedConn.Close`): half-close (a TLS close_notify, a TCP FIN), read and
discard what the client still sends until it ends its side or `upgradeLinger`
passes, then close. Whatever took the connection over (a relayed upgrade, the
MITM loop, a passthrough tunnel) can be done with it while the client is still
sending: a WebSocket message refused from its header has the rest on its way.
A socket closed with input unread is reset, and Windows then drops what the
client had received and not yet read, the close frame included. What the
linger reads is discarded, and nothing the client sends meanwhile reaches an
origin unrecorded: an upgraded stream refuses it once its row is written
(`upgradedResponseStream.Write`). A passthrough tunnel half-closes the client
mid-tunnel through `servedConn.CloseWrite`, never `Close`, so it lingers only
once both its directions have ended.

Normal HTTP request and response bodies are streamed to disk spool files. SQLite
stores only relative spool paths, byte counts, format names, metadata, redacted
headers, cache state, policy decisions, authenticated client identity, and the
secrets the request spent. Large
response assets remain in the disk cache, not SQLite.

A response the cache stores or serves is not spooled. Its row's body format is
`BodyFormatCache`, and its existing `cache_key` is the reference: a body read
resolves it through `Cache.OpenBody`, which leaves the entry's LRU position and
hit counters alone. Spooling it as well would write a second copy of every
registry blob, and another copy on every hit
([ADR 26-10-08-698](../docs/adr/26-10-08-698-the-pool-audit-spool-is-bounded-by-bytes-and-truncates-before-it-deletes.md)
§1). A miss whose store aborts keeps no body, and its row says why in
`response_body_error`.

## Retention

Audit rows, recorded bodies, and upgraded-stream captures are kept for
`Recording.Retention` and then reclaimed. Zero opts out, for an embedder that
manages the database itself; every Discobox pool sets a window, because it is
the only thing that removes rows of a sandbox that is not purged — `DefaultRetention` (48h) unless the pool
container's `DISCOBOX_PROXY_AUDIT_RETENTION` overrides it. Files are also held to
a byte budget, below.

Archiving a sandbox, or a reaper removing one, does **not** reclaim its audit
trail. What a sandbox sent is the question the trail exists to answer, and it
is most often asked after that sandbox is gone, so age and the
[spool budget](#spool-budget) are what reclaim it. A purge is the one
exception: it is the owner's word that the sandbox's data should go, and the
pool agent's delete takes the trail through the control API's purge
([ADR 26-11-14-896](../docs/adr/26-11-14-896-pool-storage-accounts-for-the-whole-disk-and-a-purge-takes-a-boxs-recordings.md)
§5).

One pass deletes rows by their creation timestamp and spool files by their
modification time, against the one cutoff. Pairing them that way is exact
rather than approximate, for one writer's rows (a handover's two writers are
below): a spool file is written across the life of the
exchange it belongs to and that exchange's row is written when it ends, so a
file last modified before the cutoff can only belong to a row that is also
before it. Sweeping files on their own terms — rather than only the ones a
deleted row names — is what reaches the set no row can: spools whose event was
dropped because the audit queue was full, which is the recorder's designed
behavior under burst, and spools left by a crash mid-write. Rows go first, so a
failure part-way leaves unreachable files that the next pass reclaims rather
than rows pointing at files that are gone.

Rows go in bounded batches (one transaction per batch, `deleteBatchPause`
between them), sized by time: the first is `deleteBatchFirst` rows, each next
one is sized to `deleteBatchTarget` by how long the one before held the lock,
not counting its wait for it, and none is over `writeBatchMax`, as a purge's do, so
neither holds the database's write lock for much longer than a second at a
time. The other proxy of a handover waits for that lock, for up to its busy
timeout, and a pass on a large table held it for close to an hour (#2314).
Which rows a pass takes is found by the primary key: a row's `created_at` is
when its event was recorded (an HTTP or SOCKS exchange's end, a DNS lookup's
start), so one writer's rows follow the write order, and a binary search finds
the first row created at or after the cutoff; the rows below it go, those
still inside the window excepted. No index on the HTTP and SOCKS tables leads
with `created_at` (HTTP's `(client_id, created_at)` serves a client's reads),
so a filter on it alone scans the whole table, under the lock in
a delete, even when nothing has expired.

After each age sweep, and once where none is configured, the sweeper gives the
database file back the pages that deletes freed (`Recorder.Reclaim`, `gormdb`'s
`Pools.Reclaim`, ADR 26-12-21-349 §4). It frees them in passes of at most
4 MiB, and the writer writes between passes. The first call on a file from
before that release runs one `VACUUM`, which holds the write connection until
it ends. The proxy serves meanwhile. Audit reads and purges wait, and events
past the queue are dropped and counted. That call comes after the gate opens,
the retired columns are dropped, the handover's purges are run again, and the
first sweep and budget pass end. No other proxy then writes the database, and
the copy holds the fewest rows. A drain or a close stops a reclaim between
passes, or a `VACUUM` early in its run. Later in its run, a `VACUUM` goes on
until its copy ends. A failure is recorded on a span
(`proxy.audit.reclaim`) and logged. A failed conversion waits for the next
proxy: tried again after each sweep on a full disk, it would hold the writer
off, and drop every sandbox's rows, each time.

Two writers break that order: during a handover the draining proxy writes rows
stamped as long ago as its queue lags (85 minutes in #2314) among the new
proxy's current ones. Such a row outlives the window by up to that lag, until a
pass's boundary passes the rows around it, and the pairing above is exact only
for one writer: the row's spool file, swept by its own modification time, can
go first, and a read of the row finds its spool gone, as after the
[spool budget](#spool-budget) reclaims one.

A spool still being written is the one file that reasoning does not cover: an
upgraded stream can sit open and idle past the cutoff, and it has no row until
it closes. The recorder tracks those open and the sweep skips them.

`SweepInterval` derives the pass cadence from the window rather than taking a
second setting: half the window, clamped to [1m, 1h], which bounds how far past
its retention a row survives at 1.5x. The first pass runs at startup, so a proxy
that was down longer than its window reclaims on the way up.

The response cache is not swept. See [Response Cache](#response-cache): its
entries are keyed by content digest and bounded by a byte ceiling, so age says
nothing about what belongs in it.

### Spool budget

Age bounds how long a byte is kept, not how many there are. The body and stream
trees together are also held to a byte budget
([ADR 26-10-08-698](../docs/adr/26-10-08-698-the-pool-audit-spool-is-bounded-by-bytes-and-truncates-before-it-deletes.md)).
The budget is the lesser of `Recording.MaxSpoolBytes` and
`Recording.MaxSpoolPercent` of the filesystem holding the trees: 100 GiB and
5% by default. A zero term drops out of the minimum, and with both zero the
trees have no budget. The filesystem is sized on every pass, so a resized disk
moves the budget with it.

```mermaid
flowchart TD
    over{"spool over budget?"} -->|no| done["done"]
    over -->|yes| tail{"a closed file larger<br/>than the head?"}
    tail -->|yes| cut["truncate the largest to its head,<br/>write a .truncated marker,<br/>restore its mtime"]
    cut --> low{"under 90% of budget?"}
    tail -->|no| del["delete the oldest file<br/>and its marker"]
    del --> low
    low -->|no| tail
    low -->|yes| done
```

- **Tails first, largest first.** Every large file's tail goes before any whole
  file does, so one large body never costs a small one its existence. Only
  when no file has a tail left are whole files deleted, oldest first.
- **What is kept.** A truncated file keeps `Recording.BodyHeadBytes` (64 KiB). A
  stream is cut at the last whole frame that fits and never inside its header,
  so it still parses and loses only its trailing frames and summary.
- **What the age sweep relies on.** A truncated file keeps its modification
  time, so the sweep still pairs it with its row. An open spool is never cut
  or deleted, and when the pass decides what to reclaim it counts only as its
  head: its tail is cut by the first pass after it closes. Otherwise one upload
  still being written would have the pass delete every closed file to make room
  for it.
- **The marker.** `<file>.truncated` holds the size before the cut. It lives in
  the tree, not in a column, because the pass works from the trees and has no
  index from a spool path back to its row. It has the same mtime as its file,
  so the age sweep takes both together.
- **Rows outlive their files.** The budget never deletes a row; the age sweep
  does. The rows have a [bound of their own](#client-bound), which refuses
  requests and deletes nothing.
- **When a pass runs.** Each spool write adds to a running total. Crossing the
  budget the last pass resolved wakes the sweeper through `OverBudget`, without
  blocking the write. Passes woken this way are spaced at least
  `budgetPassSpacing` (10s) apart, because a long upload keeps the total over
  budget on every write. A pass also runs on every retention tick, and each
  pass corrects the total from its own walk. The age sweep and the budget pass share
  one goroutine, so they never race over a file.
- **A response waiting to be counted.** A response body on a declared usage
  route is held from the pass, as an open spool is, until the usage
  extractor reads it or `UsageHoldDeadline` (10m) passes
  ([Model Usage](#model-usage)): its stream's last event carries the tokens,
  and that tail is what the pass cuts first. The hold is in memory until the
  body's row is written, and from then it is the row still `pending`, read
  from the database at the start of each pass (`pendingUsageBodies`), so a
  proxy that took over from a draining one holds that one's bodies too.

A reader is told what it is reading. A cut file is served with
`X-Discobox-Audit-Truncated: <original size>`, which the pool agent and the
server relay. A file a row names that is gone, or a cache entry the cache has
evicted or deleted, answers `410 Gone` rather than 404, because the artifact was recorded
and has since been reclaimed.

## Model Usage

The proxy counts the tokens of each model response a sandbox's harness
declared a usage format for, from what it recorded, never on the request path
([ADR 26-12-01-953](../docs/adr/26-12-01-953-a-model-responses-tokens-are-recorded-on-its-proxy-audit-row-and-a-boxs-totals-are-summed-from-them.md)).
`Config.Usage` maps each client to its routes (`pkg/modelusage.Route`: hosts,
paths and a format), which the pool agent publishes beside the client's other
policy. `internal/usage` holds one parser per format; `internal/audit`'s
extractor runs them.

```mermaid
flowchart LR
    finish["response finishes<br/>(responseStream.finish)"] -->|"row written pending,<br/>spool held"| queue["extractor queue"]
    ws["WebSocket message<br/>(stream worker)"] -->|"may carry usage"| queue
    queue --> read["read the spool / message<br/>(internal/usage)"]
    read -->|usageWrite| tx["the writer, one transaction:<br/>record's tokens + rollup by the difference"]
    routes["routes change /<br/>newer extractor"] -->|back-populate| read
    tick["1m tick"] -->|"rows still pending"| read
```

- **The record.** An HTTP exchange's row carries `usage_*` columns: a state
  (`pending`, `recorded`, `none`, `unavailable`), the format and extractor
  version that filled it, the model, the response ID and the five counts.
  `recorded` and `none` are what count, as a request. A WebSocket
  connection's own row is no response: once its recording is read it is
  `connection`, which nothing counts. Each message that ends a model response
  gets a `websocket_responses` row, keyed by the connection's
  `StreamSessionID` and the message's position in its recording, written as
  the message is observed. Reading the recording again skips messages older
  than the retention (`ConfigureRetention`): the sweep may have taken their
  rows, whose tokens the rollup keeps.
- **One writer.** The extractor reads and parses on its own goroutine and
  writes nothing there. Each change is a `usageWrite` the recorder's writer
  applies in one transaction, re-reading what it changes by, so the writer
  stays the only thing in this process that writes the audit database, and a
  purge queued before a change drops it as it drops a row (`dropPurged`). A
  new row's read is queued only once the row is committed (its batch's
  commit, or its own insert when a batch goes a row at a time): before that
  the extractor cannot see it, and a batch that never commits never writes
  it.
- **The rollup.** `usage_rollups` holds each client's running total per model,
  moved in the transaction that changes a record by exactly the change. The
  age sweep never touches it, so it outlives the rows; a purge takes it.
  `usage_series` names it, so a rollup that starts again is a new series,
  never a decrease.
- **Back-population.** When a client's routes change, or a proxy with a newer
  `UsageExtractorVersion` starts, every record in retention whose format or
  version is not what the routes now give is read again from its spool. A
  record whose spool is gone keeps what it had, or becomes `unavailable`.
- **Plans.** A response's `anthropic-ratelimit-unified-*` headers are kept per
  secret it spent and client (`plan_observations`), newest first, swept with
  the rows. A utilization that is no finite, non-negative fraction is no
  reading and is skipped, and windows that cannot be kept are dropped rather
  than the response's tokens they share a write with.
- **Reads.** `GET /usage` on the control API answers a client's series, totals
  per model, plan windows, and with `task_since` the sums of its records from
  where the task begins within retention: that time, or the retention's edge
  once it has passed it, so a record the sweep has yet to reach is not counted
  under a start that leaves it out. The sums read by a (client, created_at)
  index on each table, so they cost what the task recorded, not what the
  client has in retention. A read's queries share one transaction on the
  read pool, a WAL snapshot that takes no lock, so it never reports a count
  without the series the writer created with it, or a purged series beside a
  new rollup, and never holds the writer up. The
  index is built once, by AutoMigrate at the first open of a database written
  before it, over every retained row (measured at about 0.7s a million rows
  of `http_exchanges` on tmpfs; more on a slow disk). A proxy draining beside
  it waits on that build for its writes, and those past its queue are dropped
  and counted, as under any burst. That is accepted, once, as the dropping of
  a retired column is, against a scan of the client's whole retention every
  report from then on.
- **Failures.** A usage read that fails is recorded on a span
  (`proxy.audit.usage.read`) and the row stays pending for the next pass; a
  response that cannot be parsed is marked read, `none`, with the reason.
- **Start and stop.** The extractor passes over the records and trees every
  proxy on the database shares, so it starts behind `Config.SweepGate`
  with the sweeper (`StartUsage`), and stops at `Drain` (`StopUsage`).
  It starts once the handover's purges have been run again
  (`finishHandover`), so its first pass, which reads every row still
  pending, finds none of a client they removed. A re-run that fails does not
  hold it back: what it counts of that client meanwhile goes with the usage
  tables when the purge is tried again on a later sweep pass.

## Draining

A pool's proxy gives way to a new one beside it without cutting what it
carries (ADR 26-11-26-536 §3; the pool's side is
[pool-agent](../pool-agent/DESIGN.md#handing-over)). `Serve` takes a listener
bound for it, a socket systemd holds that both proxies serve. `StopAccepting`
first stops keeping plain connections alive (`SetKeepAlivesEnabled(false)`,
which closes an idle one at once, and one in a response after it), then
closes this proxy's listener, so a client's next request reaches the new
proxy. `Drain` then serves what it accepted to its end, until its context
ends: a hijacked connection, a CONNECT tunnel (MITM'd or passed through) or
an upgraded stream, runs until it ends. The retention sweeper and the usage
extractor stop at once, a sweep pass under way included (it stops between
batches, or interrupts one), since the new proxy sweeps and reads the same
database, trees and records; the new proxy's first pass of each waits on
`Config.SweepGate` until the draining one has exited, since a budget
pass would cut a stream spool it is still writing, and two extractors would
read the same records. What the draining one's writer still writes pending,
the new extractor's first pass reads. The new proxy's response cache waits on the
same gate to read its directory again ([Response Cache](#response-cache)). `Close` afterwards cuts what is
left and flushes the audit, for a bounded time (above).

## Upgraded Streams

An HTTP/1.1 request can offer one or more application protocols, including
on POST. The proxy relays only an HTTP/1.1 101 with `Connection: Upgrade`,
one explicitly selected protocol the client offered, and a bidirectional
upstream stream. It closes an invalid switch and records a blocked 502.
Ordinary responses follow the HTTP path. Upgrade requests and their
fallback responses bypass the cache. The client’s protocol offer stays fixed
through credential substitution. Accepted upgrades record the authenticated
client, protocol, byte counts, and capture file. The audit redacts handshake
credential echoes from response headers and captured stream data. Generic upgrades retain raw chunks in
`discobox-upgrade-stream-v1`. WebSocket upgrades instead capture complete sent
and received messages in [`wsrecord`](../pkg/wsrecord/DESIGN.md)'s
`discobox-websocket-messages-v1` format: text, binary, ping, pong and close,
with observation timestamps. The existing stream artifact route serves either
format; the console renders WebSocket messages from that artifact.

Capture observes RFC 6455 version 13 on the HTTP/1.1 upgrade path, including
masking, fragmentation, and interleaved control frames. It reads frame headers
through `internal/wsframe`, the proxy's one frame reader, which enforcement
(below) uses too; what a frame that does not read means is each caller's. Negotiated RFC 7692
`permessage-deflate` is decoded per direction, including context takeover.
Application protocols remain opaque: messages are not paired into requests
and responses.

The bounded asynchronous stream worker decodes before applying the client's
redactor, so masked, compressed and fragmented values are redacted as whole
messages. Wire bytes are forwarded unchanged, except on a connection whose
messages are inspected for credentials (below). Each wire frame, assembled
compressed message and expanded message is bounded to 16 MiB; a WebSocket
connection's queued wire bytes are bounded to 8 MiB as well as the existing
queue count.
Unknown extensions, invalid frames, excessive message sizes or lost queue bytes
produce capture diagnostics, never a forwarding failure. A direction stops
parsing after an error; loss in the shared queue stops further capture of both
directions because neither framing nor compression state can be trusted.

Decoded spools live in the existing stream tree and use the same open-file
tracking, retention, byte budget and client-scoped retrieval. Budget truncation
keeps whole records. The connection audit row is still finalized when the
connection ends; this change adds no live message index or per-message SQL rows.

The 101 handshake response must reach the client **as one write**, not one per
header fragment. A WebSocket client parses that response itself, before any
framing exists to reassemble it, so whatever read boundaries the proxy creates
are the ones it sees — and writing a header field at a time onto a TLS
connection puts each fragment in its own TLS record (`http.Header.Write` writes
a field as four: name, `": "`, value, `"\r\n"`). Strict clients count that:
tungstenite (Rust) rejects a handshake arriving in more than 64 reads averaging
under 128 bytes as a slow-loris attempt ("Attack attempt detected"), which
roughly 17 response headers is enough to trigger, and any CDN-fronted endpoint
sends that many. `goproxy` buffers the response head on its MITM path for this
reason as of v1.8.5 (elazarl/goproxy#787); `TestHTTPProxyMITMUpgradeHandshakeIsNotFragmented` pins the property
from the client's side so a regression surfaces here rather than as a harness
silently downgrading its transport.

The bytes a client sends in the same write as its upgrade request are the other
property this path has to hold. `net/http` parses the request with a buffered
reader, so that payload is already off the wire when the handler runs, and a
relay that takes the connection from `Hijack` and reads the raw connection
loses those bytes, hanging both ends. `goproxy` forwards the parser's buffer on
the plain HTTP path this proxy uses and on the MITM path (as of v1.9.2,
elazarl/goproxy#805); `TestHTTPProxyUpgradeEarlyClientBytes` sends a request
and a payload in one write and pins the property against a regression
upstream. It relays any HTTP/1.1 protocol switch, not only WebSocket, as of
v1.9.5 (elazarl/goproxy#816), and ends the relay as `httputil.ReverseProxy`
does (elazarl/goproxy#820): when one direction ends cleanly it half-closes the
other side's write and waits for that direction too, if that side can
half-close. The client's side can (a TLS `close_notify`); the upstream's
(the 101 body, wrapped in `upgradedResponseStream`) cannot. So a client that
ends first ends the relay at once, while an origin that ends first leaves the
client a `close_notify` and the relay running until the client sends (refused:
the stream's row is written) or closes, as a passthrough tunnel's half-close
does.

A frame in a legacy raw stream spool is therefore not a payload boundary either: a write
can be recorded as two chunks when part of it came from the parser's buffer and
the rest from the wire. Anything asserting on a raw spool reassembles the direction
first.

## Hop-by-hop Headers

A request's hop-by-hop headers describe the sandbox's connection to the proxy,
not the request, so the request handler drops them before anything judges,
rewrites, audits or forwards it (`dropHopByHopHeaders`; RFC 9110 §7.6.1):
`Connection` and every header it names, `Keep-Alive`, `Proxy-Connection`,
`Proxy-Authenticate`, `Proxy-Authorization`, `TE`, `Trailer`,
`Transfer-Encoding` and `Upgrade` — `httputil.ReverseProxy`'s list. Two
survive: `TE: trailers` when the client's `TE` asks for trailers, which gRPC
needs, and the normalized `Connection: Upgrade` and `Upgrade` fields of
a valid HTTP/1.1 application upgrade. HTTP version negotiation, including
h2c via Upgrade, is excluded. A client's `Connection: close` outlives its
header in `req.Close`, so `roundTrip` clears it on the outbound copy to keep
the upstream connection eligible for reuse.

HTTP/2 is why this is not cosmetic. An HTTP/1.1 request can go out over
HTTP/2 (below), where `TE` may only be `trailers` (RFC 9113 §8.2.2) and any
other connection-specific header is malformed: a strict origin ends the whole
connection with `GOAWAY PROTOCOL_ERROR`. libwww-perl sends
`TE: deflate,gzip;q=0.3` on every request, so `extrepo` — and the
`mise` feature's `extrepo enable mise` — failed behind the proxy until
these were dropped. `TestHTTPProxyDropsHopByHopHeadersBeforeAnHTTP2Upstream`
pins it.

## Incomplete Response Bodies

A response body that fails part way — an origin that drops the connection, the
control plane revoking a gate call mid-download — reaches the sandbox as an
**incomplete transfer**, never as the clean end of a shorter body. The sandbox
often cannot tell otherwise: the proxy wraps every body it records, so `goproxy`
drops `Content-Length` and the sandbox's leg is chunked (or h2 with no length)
whatever the origin sent. The sandbox gets the response head and every byte that
did arrive, then the HTTP/1.1 connection closes without the last chunk, or the
HTTP/2 stream is reset (`INTERNAL_ERROR`) rather than ended — what
`httputil.ReverseProxy` does. Stock `goproxy` finalized the message on the plain
HTTP and HTTP/2 MITM paths; the fork the root `go.mod` points at aborts it there
(the HTTP/1.1 MITM path already did). So a reader wrapped around a response body
on the way must return a read error as it is, never end the body with `io.EOF`
in its place: this package's `responseStream` and the pool agent's
`gateResponseBody` do. `TestHTTPProxyGateUpstreamBodyFailureIsAnIncompleteTransfer` pins it on
all three paths, chunked and with a known length.

## HTTP/2 and gRPC

HTTP/2 is end to end and still MITM'd. The sandbox's leg offers `h2` over ALPN
with the MITM certificate, and takes cleartext h2c by its preface inside a
plaintext tunnel; `goproxy` serves either with an embedded `http2.Server`
whose streams each run through the same request and response handlers as an
HTTP/1.1 request — policy, the secret swap, audit, and spooling see no
difference. The origin's leg is the proxy's transport with
`ForceAttemptHTTP2`, which negotiates `h2` over TLS (pinned-trust transports
are clones of it). An h2c request for an `http://` origin goes out on a
prior-knowledge h2c transport, since an h2c-only origin, insecure gRPC's, has
no HTTP/1.1 to fall back to; it cannot go through an upstream proxy, which
would receive the h2c itself, and is answered `502` saying so, recorded as an
upstream failure rather than a refusal.

gRPC needs three things from that path, each pinned by `TestGRPCThroughMITM`:
response trailers forwarded after the body (`grpc-status`), `te: trailers`
kept on the request, and full-duplex bodies — nothing on the request path may
read a streamed body ahead of sending it (see the retry under
[Sentinel Secret Swapping](#sentinel-secret-swapping)).

Application upgrades use HTTP/1.1 on both legs. The upstream uses an
HTTP/1.1-only clone of the selected transport, preserving destination dialing,
upstream proxy settings, and certificate verification, including pins. HTTP/2
and HTTP/3 establishment and extended CONNECT use separate protocol mechanisms.

## Sentinel Secret Swapping

Sandboxes are provisioned with **sentinels** — convincing fake credentials
(shaped like real provider keys, e.g. `sk-ant-oat01-…`) injected as environment
variables — instead of real secrets. The proxy detects sentinels in outbound
requests and substitutes the real value, resolved on demand and authorized per
destination host. The real credential never exists inside the sandbox and is
never persisted by the proxy.

```mermaid
flowchart LR
    req["outbound request\nAuthorization: Bearer <sentinel>"] --> scan["match against client's sentinel set"]
    scan -->|no match| fwd["forward unchanged"]
    scan -->|match| authorize["Resolver.Authorize(request as sent, sentinels)"]
    authorize -->|deny / error| refuse["refused by the proxy (refusalResponse), audited once as blocked"]
    authorize -->|allow| resolve["Resolver.Resolve(clientID, sentinel, host)\n(cache first)"]
    resolve -->|approved| swap["substitute real value + redact from audit"]
    resolve -->|denied / pending| leave["leave sentinel in place → upstream 401"]
    resolve -->|error| retry["ask again, within ResolveRetrySeconds"]
    retry -->|approved| swap
    retry -->|still failing| unavailable["refused by the proxy (503, Retry-After), audited once as blocked"]
    swap --> fwd
    leave --> fwd
```

Key properties:

- **Detection is exact-set matching, not prefix scanning.** The proxy is pushed
  a per-client set of sentinel strings via `ApplyConfig` (`Config.Secrets`). It
  never parses sentinel structure, so a sentinel can byte-for-byte mimic any
  provider key format. Sentinels are non-secret and carry no embedded identifier.
- **The proxy stays server-agnostic.** It owns detection, substitution, TTL
  caching, and audit redaction. The real value comes from an injected
  `SecretResolver` passed to `NewServer` (implemented by pool-agent, which calls
  the server). A nil resolver disables swapping; the resolver is a construction
  dependency preserved across `ApplyConfig`.
- **Host authorization happens at resolve time.** The sentinel carries no host;
  each distinct destination triggers an on-demand resolution the server maps to a
  secret request that is approved or denied per `(secretID, host)`. Exfiltration
  of a sentinel to another host simply fails to resolve.
- **A denial is sent; an outage is not.** On denial or pending approval the
  sentinel is left in place and the request is sent: the upstream receives the
  placeholder and rejects it, which is the right answer for a credential that
  is not granted. A resolve that fails for any other reason — the control
  plane unreachable, a `408`/`425`/`429`/`5xx` from it, or a `401`, which is
  only ever about the pool's own assertion (one that expired across a host
  sleep, say), never the sandbox's credential
  ([ADR 26-11-17-078](../docs/adr/26-11-17-078-a-control-plane-401-is-about-the-pool-and-is-transient.md)) — is asked again,
  with backoff, for `ResolveRetrySeconds` (5 s by default), which outlasts a
  control-plane restart. Each ask is bounded by the window as well, but never
  given less than a second, so a control plane that hangs holds the request no
  longer than one that refuses. If it still fails
  the request is never sent: the proxy answers `503` with `Retry-After` and
  `x-should-retry: true`, and audits it once as blocked
  (`credential unavailable: <error>`). A client reads a `401` as a dead login
  and a `503` as an outage
  ([ADR 26-10-14-482](../docs/adr/26-10-14-482-a-sentinel-the-control-plane-could-not-resolve-is-never-sent.md)).
  The window is per request, and one unresolved sentinel refuses the whole
  request, whatever else in it resolved. The real value is never leaked
  either way.
- **A request carrying sentinels is authorized before any of them is resolved**
  (`Resolver.Authorize`, `Swapper.Match`). Resolution decides whether a
  credential may go to a host and is cached; authorization decides whether
  *this* request may carry it — in the pool agent, whether it falls on its
  secrets' routes (ADR 26-10-02-924) — so it runs per request, and it runs
  first, because a refused request must not decrypt a credential and a value
  already in the cache must not carry a request its routes refuse. What it is
  shown is the request as the sandbox sent it, nothing yet substituted:
  sentinels and never credentials. A request it does not allow, or cannot
  answer for, is refused by the proxy (`refusalResponse`: a 403, or git's own
  form to git), never sent, and audited once as blocked (`route: <reason>`). `Match` reports every sentinel the request
  carries, which is a superset of what `Apply` substitutes — an unresolvable
  one is authorized and then left in place or refused — so nothing is
  substituted without having been authorized, which is the direction that
  matters. The two share one definition of the surface they walk
  (`eachValue`) but walk it twice, so a request carrying a sentinel pays the
  base64 scan over its header values twice; for a harness that is every call
  to its model API, and it is the price of not resolving a credential before
  something agreed to the request.
- **A route may read the body** (`AuthorizeRequest.Body`, `routeBody`): a
  route's GraphQL or MCP block matches what the body does, and a route's
  methods match every method the request names, on a POST a `_method` in a
  form, JSON or Content-Type-less body included (ADR 26-10-27-880 §4). The
  authorizer is handed a function, not bytes, and the body is read only when
  it is called — when a candidate route has a protocol block, or has methods
  and the request is a POST whose body may carry a `_method` — and at most
  once. The request's headers are handed over too, for the method overrides
  they carry. It reads up to `routeBodyLimit` (1 MiB; the audit spools
  a body whole and has no limit to share), decodes gzip or deflate, and puts
  what it read back in front of the rest, so the request is sent, and the
  retry buffer and the audit spool that wrap the body after it record, the
  body exactly as the sandbox sent it. A body it cannot read — past the limit
  before or after decoding, in another or a stacked encoding, of undeclared
  length, or on a request that upgrades its connection — answers false. What
  a route makes of a body it cannot read is the engine's to say, not the
  proxy's: see `pkg/secretroute/REVIEW.md` ("unreadable, never unparsable").
  A body of undeclared length is never read ahead, for the reason the retry
  gives (a stream whose sender waits on the response), so a chunked or
  HTTP/2 body without a `Content-Length` always answers false. The `401`
  retry is authorized over the body it resends, from its buffer.
- A request to a host the client trusts by a
  pin is authorized like any other: the pin decides which certificate is
  believed, and nothing about what is sent (ADR 26-10-27-880 §10).
- **The gate host never reaches the internet** (`Secrets.GateHost`,
  `Resolver.Gate`; [ADR 0140](../docs/adr/0140-a-discobox-reaches-the-discobox-api-through-its-pool-with-a-fixed-role.md) §2).
  A CONNECT to it is intercepted whatever the allowlist says, and a request for
  it is handed to the resolver's `Gate` before the allowlist and before any
  swap. The resolver admits it — answering it from the upstream behind the
  gate — or refuses it with a `GateRefusal`, which the proxy answers with a
  403 whose body is `blocked by proxy: <reason>`, and audits once as blocked
  (`gate: <reason>`): refused, never sent. A gate that fails after letting a
  call in — the control plane unreachable, or gone quiet after the request went
  out — is not a refusal: it is answered 502 and recorded as an ordinary
  exchange, since the call may have been acted on. Every other host is sent
  the placeholder when a credential does not resolve; this one fails closed.
- **The pool's own hosts never reach the internet either** (`Config.PoolHosts`,
  `poolhosts.go`): its Git origins
  ([ADR 26-10-08-561](../docs/adr/26-10-08-561-a-sandbox-reaches-its-origins-at-a-host-its-pool-proxy-answers.md)),
  its bundle assets
  ([ADR 26-10-16-423](../docs/adr/26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md) §13)
  and its build registry
  ([ADR 26-10-29-160](../docs/adr/26-10-29-160-a-sandbox-reaches-its-pools-build-registry-at-a-host-its-pool-proxy-answers.md)).
  A CONNECT to one is intercepted whatever the allowlist says, like the gate
  host's, and a request for it is forwarded — its path and query, and nothing
  else of where it was sent — to that host's `Upstream`, with
  `PoolClientHeader` set to the client the certificate names, replacing
  whatever the sandbox sent under that name. Its own `Authorization` goes with
  it: that is the token an origin listener decides on. A `ReadOnly` host
  (assets) refuses anything but GET and HEAD with a 405 before the upstream
  sees it. No swap, no cache — neither looked up nor stored
  (`requestMeta.poolHost`): the content is already on the pool's disk — and
  no gateway; the response is audited on the ordinary response path, and an
  unreachable upstream is a 502. A request body is never spooled. An
  `UnspooledBodies` host (the registry) spools no response body either: its
  layers would spend the audit's byte budget (ADR 26-10-08-698) on build
  output, so its exchanges are rows without bodies. An `Upstream`
  is a [`wire`](../pkg/wire) URL: the pool points origins at a loopback listener
  of its agent's, which also takes the pool's sandbox token, and assets at a
  Unix socket. This proxy sends a sandbox's ordinary egress from the same
  network namespace, so a loopback port is kept from a sandbox sending a
  `PoolClientHeader` of its own only by the loopback refusal below; a listener
  that decides on that header alone belongs on a socket, which no egress can
  name.
- **No sandbox reaches the pool's own loopback, a link-local address, or a
  cloud metadata address through the proxy** (`destinationDialer`,
  `dial.go`).
  [ADR 26-10-29-160](../docs/adr/26-10-29-160-a-sandbox-reaches-its-pools-build-registry-at-a-host-its-pool-proxy-answers.md) §3
  decides the loopback block, and #2573 decides the link-local and metadata
  block.
  The proxy shares the pool's network namespace with services that listen on
  its loopback for the pool alone — the build registry, which the pool hosts
  front. Every upstream a client's request is dialed to — HTTP, a MITM'd or
  passthrough `CONNECT`, SOCKS, and the pinned and h2c transports, which are
  clones of the proxy's own — is refused when the address the dialer actually
  connects to, after resolution, is loopback or unspecified in either family
  (IPv4-mapped included), so a name that resolves there is refused as surely
  as the literal.

  The dialer blocks link-local addresses (`169.254.0.0/16`, `fe80::/10`) the
  same way. It also blocks three cloud metadata addresses outside those
  ranges: AWS's `fd00:ec2::254`, Google Cloud's `fd20:ce::254`, and Alibaba
  Cloud's `100.100.100.200`. The block covers these addresses written
  IPv4-mapped or in the well-known NAT64 prefix. `publicaddr.LinkLocalOrMetadata`
  holds the list, and the dialer's error is `errLinkLocalOrMetadata`. A cloud
  machine's metadata service is at `169.254.169.254`. Other private ranges stay reachable,
  because a pool's own networks are on them. Nothing in a pool's
  configuration turns off the loopback block or the link-local and metadata
  block.

  The proxy answers a blocked HTTP request with a 403 and audits it once as
  blocked (`refuseDestination`). A blocked SOCKS connect fails.

  Behind an upstream proxy, `refuseNamed` blocks a link-local or metadata IP
  literal, in any spelling, before it hands the request on. It does this on
  every pool. It does not resolve hostnames for this check, because the
  upstream proxy resolves names on its own network. The upstream proxy's
  operator blocks link-local addresses there.

  The image builder and Git fetches don't go through the proxy.
  `pool-agent/destfence` blocks the same addresses for them on every pool
  that can load its nftables rules. See "Destinations past the proxy" in
  `pool-agent/DESIGN.md`.

  The upstream proxy's own hop is exempt: in a pool
  nested in a sandbox it is that sandbox's forwarder on loopback, and what
  goes through it is resolved there. A client naming the hop's address is
  refused it (`refuseHop`). SOCKS goes through the upstream only by
  `connectUpstream`, which alone dials the hop; a SOCKS connect that goes
  direct dials with no exemption at all (`DialDestination`), so an upstream
  set by a name that resolves to loopback is refused on the address
  connected to. The pool hosts and the gate dial their
  own upstreams on transports of their own. `Config.AllowLoopbackDestinations`
  turns off the loopback block for tests whose upstreams are on loopback, and
  a pool never sets it. The link-local and metadata block stays on when
  `AllowLoopbackDestinations` is set.
- **A pool held to public addresses** (`Config.Destinations`, ADR
  26-12-14-049 §6) is refused the others by the same dialer, on the address
  connected to, but for what the server's operator lists. An upstream proxy
  resolves the names it is handed; see
  [Public destinations only](#public-destinations-only).
- **A client whose swaps are exchanges** (`SecretClient.Exchanges`: a pool's
  own engine calling its driver's service, ADR 26-11-11-080 §9) has the
  answer to every request a value was swapped into treated as a body swap's
  is: its response body is never spooled or cached, and every response
  header value but the framing ones is redacted. Its request is recorded as
  it was sent, with the sentinel. A driver can trade its key there for a
  credential of its own (an Archil process URL's token), which the audit,
  readable by any project member, must never hold.
- **A request the proxy refuses is its own answer** (`requestMeta.answered`):
  it is audited once, as blocked, and the response path neither records it
  again nor reads it as the upstream's word on a credential.
- **Every answer the proxy writes itself is JSON** (`proxyAnswer`): its
  body is `{"message": "<text>"}`, the field API clients such as `gh` print
  an error from. The sandbox's caller is almost always one, and it shows a
  plain-text body as nothing. That is every route refusal, whether the
  request carries a sentinel (`refuseRoute`) or a raw secret (`watchRaw`),
  and every other answer: a host the policy denies (naming the host and
  why), the gate, a pool host, a gateway, the loopback refusal, an
  untrusted upstream certificate, the 503 of an unresolved credential, an
  upstream that did not answer, a misdirected tunnel request, a bad request
  and an upgrade that cannot be inspected (`refuseUpgrade`). Status and
  headers are the caller's (`Retry-After`, `UntrustedHostHeader`,
  `UpstreamProxyHeader`). A refused CONNECT's body is out of reach: the
  client does not show it.
- **Git gets git's own form**: git shows no JSON body, and no body at all of
  a failed RPC, so a git smart-HTTP step is answered in the one form its git
  prints. The advertisement (`GET .../info/refs?service=`) gets a text/plain
  body with the answer's status, printed as `remote: <message>`. A 403 or the
  [client bound](#client-bound)'s 507 to a request the proxy refused and never
  sent (`refusalResponse`, `gitRPCRefusal`): `git-upload-pack`'s RPC gets a 200 holding an `ERR`
  pkt-line, which git dies on as `remote error: <message>`, and
  `git-receive-pack`'s a 200 holding a side-band error (band 3), printed as
  `remote: <message>`. The audit row keeps the status the sandbox received,
  so a refused RPC's is 200, blocked. Any other status keeps itself to git's
  RPC too, answered in JSON: it is part of what the answer says (the
  unresolved credential's 503 with `Retry-After`, the untrusted upstream's
  502 with `UntrustedHostHeader`), and an answer to a request that may have
  gone out (an upstream, gate or pool host that failed, an upgrade refused
  after its 101) must never read as a 200 in its exchange row.
- **Scope is headers and query parameter values, always**, plus the **body
  places** a route names (below), the surface a route without `body=` allows
  (`secretroute`); the rest of a body is never scanned or swapped. `Match`
  and `Apply` walk the one surface (`eachValue`), so a sentinel in the query
  is judged by the routes as one in a header is, and refused off them. The
  query is read pair by pair as a form body is: a pair that does not
  unescape or holds a `;` is not read, and one of those carrying a sentinel
  is refused (`ErrQueryNotReadable`), never guessed at. Only a value is
  swapped, so a sentinel in a parameter's name or a bare `?SENTINEL` is
  refused too (`ErrQueryNameSentinel`). A query swap rewrites one stretch
  of a value, from the first byte the swap changed to the last
  (`spliceQueryValue`), written with a space as `%20` (never `+`, which form
  and RFC 3986 decoders read apart), and keeps every other byte of the query
  as the client sent it, a `+` beside a sentinel included; only in a value
  holding two sentinels are the bytes between them rewritten too; a gateway forwards the query as swapped
  (`appliedGateway.outbound`). Its audit row records the pre-swap URL, and
  its response is the credential's exchange (`meta.exchange`), as a body
  swap's is, because an upstream repeats its URL in a `Location`, a `Link`
  or a body. A request whose query was swapped is not retried on a `401`
  with the previous value (`ApplyPrevious` is headers only): that retry is
  for a credential rotated moments ago, and a query key is rarely one.
- **A body place is where a route says a credential goes in a JSON or
  URL-encoded form body** (`secretroute.Body`, `internal/secrets/body.go`;
  #1012, #1577, ADR 26-11-11-080 §9), for an API that takes its key in the
  body, such as boxd's token
  exchange (`POST …/auth/token`, `{"api_key": …}`), which the pool agent's
  own client sends through its pool's proxy (ADR 26-11-11-080 §9):
  - The resolver names the places a client's routes give a request
    (`Resolver.BodyPlaces`, judged on method, host and path alone), and the
    body is read only when there are some of the kind its Content-Type says
    it is — JSON pointers for a JSON body, form places (`form:NAME`,
    `secretroute.FormPlace`) for a body whose every Content-Type is
    `application/x-www-form-urlencoded` — through `routeBody`, the same
    bounded, once-only read the authorizer uses. Nearly every request names
    none and is never read for this; an upload, a stream, an upgrade, an
    untyped body, or a body of the kind no place names is sent unread, with
    nothing in it swapped.
  - A sentinel counts only written literally as the whole JSON string at one
    of those places (`MatchBody`), or as the whole decoded value of a form
    field one names (`MatchForm`); one inside a longer string, in a member or
    field name, or anywhere else is sent as written. A body holding none of
    the client's sentinels (in a form, written as is or percent-encoded) is
    not judged. A JSON body holding one is read through the strict reader
    WebSocket message places use (`secretroute.ParseDocument`), so a body and
    a message resolve pointers, escapes and duplicate members alike.
  - Each `(sentinel, place)` found is authorized beside the header sentinels
    (`AuthorizeRequest.Places`, `secretroute.Request.At`) before anything is
    resolved, and one grant must allow every use of a sentinel.
  - Refused (`refusalResponse`) and audited once as blocked, never sent: a JSON body
    the places cannot be read in (past `routeBodyLimit`, of undeclared length, in
    an encoding not decoded), one holding a sentinel that the strict reader
    refuses (`ErrBodyNotJSON`: not JSON, a member named twice, an unpaired
    surrogate escape, or a number past its exponent bound), a form holding a sentinel
    with a pair that does not unescape or holds a `;`, or naming a field a
    place names twice, in any case (`ErrBodyNotForm`), and one with a sentinel at a
    place under a `Content-Encoding`, which is decoded to read and not
    encoded again.
  - `Apply` writes each resolved value over its string's bytes as a JSON
    string, or over a form field's value percent-encoded
    (`url.QueryEscape`), and leaves the rest of the body byte for byte; a denial leaves the
    sentinel as in a header. Such a request is not retried on a 401
    (`retryable`), since the retry rebuilds from headers alone.
  - **The audit never holds the credential or what it buys**: the request
    body is spooled as the client sent it (`preSwapBody`), and the response
    body of the exchange is never spooled or cached (`requestMeta.exchange`), since it
    is what the key was exchanged for, and every response header value but
    those of `framingHeaders` is redacted (`responseHeaders`), since a header
    may carry what came back under any name.
- **A WebSocket message place is where a route says a credential goes in a
  client's message** (`secretroute.WebSocket`, `wsinspect.go`,
  `internal/secrets/message.go`, `internal/wsframe`; ADR 26-11-06-442), such
  as a gateway's IDENTIFY at `/d/token` in messages with `op` 2:
  - The resolver says whether some open WebSocket route of the client's live
    grants covers an upgrade (`Resolver.InspectsMessages`, on method, host
    and path alone). The proxy removes the extension offer and requires an
    inspectable version-13 WebSocket handshake before relaying the switch.
    An opaque protocol or a WebSocket handshake that cannot be inspected
    receives a 502 and is recorded as blocked. Streams outside applicable
    inspection routes are copied byte for byte.
  - On an inspected connection the client's frames are parsed by the
    enforcing side itself (through `internal/wsframe`), never by the
    fail-open audit capture: masked,
    RSV-free, ordered frames, reassembled into complete messages before any
    of a message is sent. A message is bounded to 64 KiB payload, 80 KiB of
    frames and 1024 frames, and so is everything held at once; past that the
    connection closes 1009, and a full queue stops reading the client.
    Control frames are forwarded at once, serialized with message writes; a
    close goes in order after the messages before it.
  - `MatchMessage` takes a sentinel only as the whole of a string value in a
    text message that is one strictly read JSON object
    (`secretroute.ParseMessage`). Anywhere else — inside a longer string, in
    a member name, base64-encoded, in a binary or non-JSON message, in a
    control frame, or a sentinel the connection recognized and the sandbox no
    longer holds — closes the connection 1008 with nothing of the message sent.
  - Each `(sentinel, pointer)` is authorized with the message
    (`AuthorizeRequest.Message`) against current routes before any value is
    read; a refusal closes 1008. Resolution shares one `ResolveRetry` window
    per message: a denial leaves the sentinel and sends; a transient failure
    past the window closes 1011. A changed value is sent as one text frame
    with a fresh mask; an unchanged message keeps its frames.
  - **A connection freezes no grant.** The message is authorized again just
    before it is written, inside `Swapper.Decide`, which no `Reconfigure`
    overlaps and which does no network I/O; the write follows it. A
    configuration installed while it was resolved has it read and decided
    again. A lapsed binding or a removed sentinel stops it there.
  - Ending a connection sends a close frame to the origin and, at the next
    server frame boundary (`wsframe.Tracker`), to the client, and records the
    connection's one row as blocked with its reason (`route:` or
    `credential unavailable:`). The capture keeps what the client sent, with
    its placeholders; `UpgradeC2SSentBytes` is what reached the origin, and
    both reach the server's audit detail. Server messages are not
    rewritten: an origin that echoes the credential hands it to the sandbox,
    as an HTTP response would. The capture is kept clean of it: every value
    swapped in is added to the connection's redactions before it is sent
    (`StreamSession.Redact`).
- **A sentinel is also matched through base64.** Git's HTTP transport sends a
  credential as `Authorization: Basic base64(user:password)`, so a sentinel
  traveling that way is invisible to a literal scan and the upstream is handed
  the placeholder. Every value is therefore scanned twice: as itself, and
  through each base64 token in it — decoded, scanned as text, and re-encoded in
  the alphabet and padding it arrived in, but only when a sentinel was found
  *and* resolved. Because the substitution is over the decoded text, the
  username half, the password half, both halves, and a token that is nothing
  but an encoded sentinel are all the same case, and the proxy learns no
  structure inside the decoded bytes. Decoding is strict and a token that does
  not decode, or holds no sentinel, is passed through byte-for-byte.
- **The token's encoding is read off it where it is observable, defaulted where
  it is not.** The alphabet is visible only in a token that uses character 62/63
  (`+` `/` vs `-` `_`), and the padding only in one that carries `=` or has a
  length that cannot be padded. A token with neither tell is ambiguous, and
  resolves to standard-with-padding — what `Authorization: Basic` is defined to
  carry, and what the Git case lands in. Either way the chosen encoding
  re-encodes the original token to itself, so a token passed through is never
  reshaped; the default is only visible on a token that was rewritten, when the
  real credential needs padding or a 62/63 character the sentinel did not.
- **One cache for the life of the proxy.** The `Swapper` is built once, with
  the resolver, and `ApplyConfig` reconfigures it in place
  (`Swapper.Reconfigure`). The pool agent publishes on every trust refresh and
  sentinel-file write (an agent-credential mint is one), so a cache rebuilt
  per publish would rarely hold anything for an outage to be served from.
  What a publish drops is exactly what left: every cached value, cached
  denial, and displaced value for a `(client, sentinel)` no longer in the set.
  That sentinel stops resolving at that publish, and a resolve still in flight
  for it does not store its answer. Entries kept keep the bounds they were
  cached with; new tuning applies to what resolves next.
- **A replaced value is dropped, not spent.** A secret's value can be
  replaced behind a sentinel that stays (a saved login, an update), so a
  publish carries each sentinel's value generation (`SecretClient.Generations`)
  as the control plane last delivered it, and every resolved value records the
  generation it was handed out with. A cached value, or a displaced one, of
  another generation is dropped by the publish, and an answer of one arriving
  after it is used once and not cached; the next request resolves the new
  value instead of first sending the one it replaced (#1022). A sentinel
  published with no generation, from a control plane that predates them, keeps
  what it holds.
- **Caching.** Resolved values are cached per `(clientID, sentinel, host)` until
  the grant expiry (capped by `PositiveTTLSeconds`, 300s by default); a result
  with no `ExpiresAt` is cached for `PositiveTTLSeconds`, and used once and not
  cached only when that is 0, which means no cap; denials are cached briefly
  (`NegativeTTLSeconds`, 10s by default); transient resolver errors are not
  cached. A resolver may shorten that bound by returning an earlier `ExpiresAt`
  — which is how a renewing token's own expiry is honored.
- **Expired entries are deleted.** A sandbox chooses the hosts it sends a
  sentinel to, and each host is one entry. While the `Swapper` holds any, it
  deletes what has expired once a minute, and at every publish. A denial goes
  as soon as it expires. A value stays `previousValueGrace` longer, so the
  value resolved in that time still has it as the displaced one for the `401`
  retry. A value resolved later may have none. A
  displaced value goes when its grace ends.
- **Stale-while-revalidate.** Past `RefreshIntervalSeconds` (30s by default) a
  cached value keeps serving while one deduplicated background refresh runs: a
  new value replaces it, a denial replaces it with a cached denial, and a
  transient failure keeps it until its hard expiry, so a control-plane outage
  does not stop a running sandbox's credentials early.
- **A rejected credential is retried once, with a different one.** A swapped
  request that comes back `401` is not the sandbox's error — it holds a
  sentinel, and everything behind it belongs to the control plane — so the proxy
  re-sends it rather than passing the rejection down. It tries a freshly
  resolved value first (the cache was stale across a rotation), then the value
  the last rotation displaced, still within `previousValueGrace` (the proxy
  moved onto a credential the upstream has not started honouring yet). A
  denial is a revocation, not a rotation: it keeps nothing as the displaced
  value and drops the one an earlier rotation left. The displaced values are
  read after the fresh resolve, so a sentinel that resolve finds denied has
  none, and the retry never sends a revoked value. If neither differs from
  what was rejected there is nothing new to send, and the 401 is passed
  through, unless the fresh resolve failed transiently: then
  nothing says the refused value is the credential, and the sandbox gets the
  outage `503` above, audited blocked, with the upstream's refusal audited as
  the exchange it was and still reported
  ([ADR 26-11-17-078](../docs/adr/26-11-17-078-a-control-plane-401-is-about-the-pool-and-is-transient.md) §2). Only header swaps with a body small enough to hold
  (8 MiB) are retryable; see [ADR 0059](../docs/adr/0059-a-rejected-swapped-credential-is-retried-once.md).
  A body of declared length is held before the request goes out. One of
  undeclared length (chunked, or any HTTP/2 stream) is copied as it is sent
  instead, never read ahead: a bidirectional gRPC stream sends more only after
  it hears back, so reading it to the end first would deadlock. It is
  retryable only if all of it had been sent when the 401 arrived.
  A status a harness declared on the rule covering the request
  (`ReportRule.Statuses`, carried per sentinel as `Result.Refusing`) is retried
  and reported exactly as a 401 is, for the sentinels whose rule declared it,
  and whichever refusing status either attempt got: Claude Code declares `403`,
  which Anthropic answers a revoked login with. Any other status, a `403` no
  rule declared included, is passed through unretried and unreported, since
  elsewhere it is what the credential may not do, and a report spends a renewal
  ([ADR 26-12-01-379](../docs/adr/26-12-01-379-a-harness-declares-the-statuses-that-refuse-its-login-and-the-proxy-reports-them.md)).
  The retry is a credential the first attempt did not carry, so it is
  authorized before it is sent, over `Match` of the request about to go — not
  over what the first attempt managed to resolve, since a sentinel that was
  denied resolves on the retry. A fresh resolve that left any sentinel
  unresolved transiently is not sent as the retry, and the displaced values are
  sent only when they cover every sentinel the first attempt swapped: either
  would put a sentinel on the wire as itself. A refusal there is the third outcome
  beside the two above: nothing is re-sent, the upstream's own refusal (its 401,
  or a status the harness declared) is what the sandbox gets, and the refusal is
  recorded as a blocked row carrying that same status, because the proxy sent no
  refusal of its own for it.
- **A credential the retry could not save is reported back.** The response path
  is the only place that learns a credential has stopped working, so it tells
  the resolver: `rejected` when there was nothing different to send, and
  `rejected-after-retry` when the other value was refused too. A retry that
  *worked* reports nothing — that is the rotation the retry exists for. A
  swapped request the upstream accepted reports `accepted` only when a rejection
  was reported for that sentinel before it, which is how a credential fixed
  anywhere retracts what was said about it. The report names the sentinel, the
  client, the host and the value's generation — after a retry, the retried
  value's — never the value, so the control plane does not judge the value it
  stores now by a refusal of one it has since replaced (#1022).

  Only a 2xx is an acceptance: a redirect to a sign-in page is how many
  upstreams say a session is *not* good, and taking it as success would retract
  a rejection using the upstream's own way of saying the credential is dead.

  It runs off the request path, through `credentialReporter` — a bounded queue
  that drops rather than blocks and refuses to enqueue once closed, and one
  report per `(client, sentinel, host)` per minute, because a harness that
  believes it is logged out retries hard and every retry is the same fact. What
  it remembers having reported ages out after `reportMemory`, so the set is
  bounded by what has been refused lately rather than by everything ever
  refused, and the case this exists for is a credential that stays refused. The reporter lives on the proxy
  rather than on the `Swapper`: it is state about the response path, and the
  `Swapper` forgets a sentinel that leaves its client's set.
  See [ADR 0132](../docs/adr/0132-a-credential-rejected-after-its-retry-is-recorded-against-its-secret.md).
- **Only a request that answers for a credential reports on it.** A resolver
  may hand back a `ReportScope` with a value — hosts, and path prefixes on a
  segment boundary — and a request outside it reports nothing for that
  sentinel, a refusal or an acceptance (`Result.Reportable`,
  `requestMeta.reportSentinels`). One login goes to many endpoints, and one
  that refuses it for what it may do, polled beside one that accepts it, would
  otherwise report it dead and alive in turn. No scope is every request. The
  scope rides the cache entry, since it is asked of every request, and is
  read once, at the first swap: a retry goes to the same URL. The retry
  itself is not scoped: a rotation shows at any endpoint. See [ADR 26-10-13-595](../docs/adr/26-10-13-595-a-harness-names-the-requests-whose-refusal-means-its-login-is-dead.md).

Audit redaction covers every header whose value was swapped, in addition to
the headers a gateway touches and credential-like header names.

A swap also says the forms its values may come back in
(`secrets.Result.Echoes`: each value, its JSON-string inside and raw-watch
encodings, and any base64 token re-encoded around one). A query swap adds
what it wrote, the spliced value and the stretch it rewrote: the splice keeps
the client's spelling of the bytes the sentinel and the value share, so no
re-encoding of the value matches what the upstream was sent. An upgrade's
connection carries no audit row per message, only its capture, so the
handshake's echoes, a 401 retry's included, are added to the connection's
capture redactions as its stream opens, before it carries anything
(`StreamSession.Redact`); a message swap's are added before that message is
sent. The connection's redaction list holds each form once, however many
messages swap it, so the list grows with the distinct forms and not with the
messages. An origin that repeats the handshake's credential in a message (an
echo, a "connected as …" frame) reaches the sandbox unchanged and the capture
without it.

## Raw Secrets

A raw binding hands the sandbox the value itself rather than a sentinel
([ADR 26-10-27-840](../docs/adr/26-10-27-840-a-binding-may-hand-over-the-raw-value-held-in-memory-and-watched-for-at-the-proxy.md)).
The proxy cannot swap what the sandbox already holds, so it holds the value
too, in memory only (`secrets.rawWatch`), and watches the sandbox's requests
for it. It is a guard against mistakes, not a boundary.

```mermaid
flowchart LR
    cfg["SecretClient.Raw (raw binding sentinels)"] --> watch["rawWatch: ResolveRaw per sentinel, in memory"]
    watch -->|"Server.RawSecrets"| hand["handed to the sandbox (proxyagent)"]
    req["request as the sandbox sent it"] --> scan["RawSet.Find: URL, headers, body"]
    watch --> scan
    scan -->|"found"| authorize["Resolver.Authorize(the binding's sentinel)"]
    authorize -->|"deny"| refuse["refused (refusalResponse), audited as raw: <binding>"]
    authorize -->|"allow"| spend["forwarded, SwappedSecretIDs += secret"]
    watch -->|"Recorder.SetRedactor"| redact["audit rows, body and stream spools redacted"]
```

- **A raw binding has a sentinel the sandbox never sees.** It is the handle
  the value is resolved by (`Resolver.ResolveRaw`, no host) and the key its
  routes are held under, so the route check is the one every sentinel gets
  (`Resolver.Authorize`). `SecretClient.Raw` carries them; they are never
  swapped.
- **The value is resolved ahead of use** on every `ApplyConfig` that brings a
  new one, refreshed like a sentinel's (soft at `RefreshInterval`, hard at the
  binding's or token's lapse), and served through an outage until it lapses.
  A denial drops it from what is handed over.
- **It fails closed** (`Swapper.AwaitRaw`). What a client's requests are
  watched for is its configured raw sentinels, not the values that happened
  to be fetched: a request from a client with a configured one this proxy
  holds no value for is held, asked about through `ResolveRetrySeconds` as an
  unresolved sentinel is, and refused 503 with `Retry-After` if no answer
  comes. A denial is an answer (nothing to watch for), remembered for
  `NegativeTTLSeconds` so a client whose binding is gone is not asked about on
  every request, and taken as its answer by any resolve that looked before it
  was asked (the background one an `ApplyConfig` starts, running late) — but
  not by one that looked while it was in flight, which asks again.
- **A value the sandbox may still hold is still watched for.** One displaced
  by a rotation, denied, or whose sentinel left is retired and watched for
  `rawRetiredGrace` (a day): a process started with it keeps it. One whose
  binding is gone has no routes, so it is refused everywhere.
- **What is looked for**: the value itself, its base64 in both alphabets with
  and without padding, its query and path percent-encodings, and, in the URL
  and headers, any base64 token whose decoded text holds it (`Authorization:
  Basic`). Each form is looked for again without the value's trailing
  whitespace (`rawCore`), and a decoded token is searched for that core: a
  shell's `"$(cat file)"` sends a file-delivered value, an SSH key among it,
  without its final newline. A value whose core is shorter than
  `secrets.RawMinLength` (8) is neither watched for nor redacted: it would
  match ordinary text.
- **Where**: the request as the sandbox sent it, before the cache may answer
  it or a gateway forward it (`watchRaw`). A body of declared length up to
  `rawBodyScanLimit` (1 MiB) is read whole and judged before any of it is
  sent; a larger or streamed one is watched as it is sent (`rawBodyWatch`),
  with the bytes a value could straddle carried between reads, and a read
  that would complete a refused value fails instead, cutting the request off
  before the upstream has it whole. Responses are not scanned; upgraded
  streams are not scanned either, only redacted.
- **A refusal names the binding** (`raw: <binding id>: <reason>`), like a
  sentinel's `route:` refusal. A request on its routes records the bindings
  it carried in `RawBindingIDs` (ADR 26-10-27-840 §5) and their secrets in
  `SwappedSecretIDs` beside the swapped ones, so a read of what spent a
  secret finds raw spends without knowing about them.
- **A request that carried a raw value is never cached**, read or written:
  the cache's key and entry metadata are on the pool's disk.
- **The audit trail never keeps a value.** `audit.Recorder.SetRedactor` is
  given each client's `RawSet`: every row's URL, forwarded URL, reason, cache
  key and headers are redacted when recorded (copies; the live request is
  untouched), and every body spool is redacted as it is written, holding back
  the bytes a value could straddle until the next write or close. A generic
  raw stream spool holds back the same way, per direction: up to the longest
  pattern less a byte of each direction waits for that direction's next chunk
  or the close. WebSocket spools are redacted after assembling and
  decompressing each message. Span attributes that carry request text —
  `url.full`, `proxy.gateway.forwarded_url`, `proxy.cache.key` — are redacted
  too.
- **What it does not catch**: another encoding, a value split, hashed or
  encrypted, a connection the proxy does not read, a value kept for later.
  The ADR accepts that; the binding records that a person did.
- **Retired values do not survive a restart.** Values are never written
  anywhere, so a proxy unit that restarts — a pool agent restart or upgrade —
  fetches each binding's current value again and has lost every retired one:
  a value a rotation displaced, or whose binding went, before the restart is
  no longer watched for, though a process in the sandbox may still hold it.

## Response Cache

The cache is pool-wide. It makes upstream image pulls cheap across a pool,
covering both base-image pulls by the pool-shared builder
(`pool-agent/DESIGN.md`) and a plain `docker pull` in a sandbox, which no build
cache ever sees — see
[ADR 0044](../docs/adr/0044-builds-run-on-a-pool-shared-buildkit.md) §12.

Admission has two arms, and as wired by `pool-agent/proxyagent` both are
restricted to URLs that name their own content:

- **Content-aware**: any registry `GET` whose path contains `sha256:` and
  whose `Accept` names a Docker or OCI media type. This covers blobs and
  digest-addressed manifests alike.
- **Patterns**: the two blob spellings a pull actually sees — the v2 API's
  `/v2/<name>/blobs/sha256:<hex>` and the storage layout's
  `/blobs/sha256/<ab>/<hex>/data`, which is what a redirect to a CDN serves.

The single rule underneath is that **there is no TTL**, so nothing mutable may
be admitted. A digest names its content, so a stored entry can never be stale,
whether it is a blob or a manifest. A *tag* manifest is the opposite — the same
URL answers differently tomorrow — and it carries no `sha256:`, which is exactly
why it falls through both arms. A pull of `busybox:1.36` shows the split
directly: `/manifests/1.36` is refused and `/manifests/sha256:...` is stored.

Sharing across a pool is sound for the same reason: a digest names content
rather than an entitlement, and a pool already shares one set of pull
credentials. Cache events still carry the requesting client's identity for
audit.

Entries are keyed by digest rather than by full URL, so the same content fetched
through different registry mirrors or paths hits once; a URL with no digest keys
on host and path, never the query. Only a `200` without a `Content-Encoding`
or `Cache-Control: no-store` is stored — with content-aware on, one that also
looks like registry content — and a body whose SHA-256 differs from the digest
its URL names is discarded. A partial response is never stored: a `206` body is
a fragment, and storing it under a key that claims to be the whole object would
serve truncated content to the next reader.

**The digest vouches for the body and nothing else.** Any sandbox whose allow
list admits an origin it controls can fill a digest's entry with the right bytes
and whatever status and headers it likes, and the entry then answers the whole
pool. So the origin chooses none of a hit's shape: a hit is always `200`, with
`Content-Length` from the stored body, `Docker-Content-Digest` from the digest
in the request's path, and the stored `Content-Type` only when it is a Docker or
OCI media type or `application/octet-stream`, without its parameters. That
media type is the one header the filling origin still picks, and only among a
registry's. Nothing else is written to disk, so an honest origin's `Set-Cookie`
is not replayed to the next sandbox either.

**An entry cut short on disk is never served.** A hit does not hash the body
again, so the cache relies on the file holding every byte that was verified when
it was stored. Two rules protect that:

- `Commit` syncs the entry and its sidecar through `pkg/fsdurable`. A hard stop
  of the pool's host after `Commit` cannot lose their data. The sync runs before
  the client that filled the entry receives the end of its response, so that
  client waits for it. `Commit` syncs the entry's data before it takes the cache
  lock, because a large layer synced under the lock would hold up every lookup.
- The header line at the start of an entry records the length of the body.
  Startup, a hit, and an audit read each compare that length with the file. If
  they differ, startup and a hit delete the entry, and the next request fetches
  the content from the origin.

The proxy writes the header line before it knows the length of the body, then
overwrites the line at commit. The line is padded so that its length does not
change. The length is not in the sidecar because all stores of one key share one
sidecar.

An entry written by a release that did not record the length is deleted at
startup. The first start after an upgrade from such a release therefore empties
the cache. Hashing each old entry against its digest could save the whole ones,
but it would read up to the full size of the cache at startup, or hold back the
first byte of a hit until the whole layer was read. The proxy fetches the content
again instead.

Older releases read the entries that this one writes. That happens after a
rollback, and while an older proxy drains during an upgrade. Releases up to
v0.21.0-rc.2 answer a hit with the status in the header line, so the line always
records `200`, although this release does not read it.

If the proxy cannot open or read an entry's file during a hit, for example
because it has no file descriptors left, the entry stays in the cache and the
request goes to the origin. A proxy that starts alone deletes an entry that it
cannot open or read.

The cache is bounded by an LRU byte ceiling (`Cache.MaxSizeBytes`, 20 GiB by
default) rather than by time, which only holds while every file on disk is
described by the index. Three kinds of file
outlive a crash and are not: a staged file whose writer is gone, an entry
whose `.meta` sidecar was never written, and a sidecar whose entry was never
renamed into place. The middle one is the dangerous one — the index is keyed by
the cache key that only the sidecar holds, and the entry's filename is a hash of
that key, so such an entry can never be found, counted against the ceiling, or
evicted. `Commit` therefore writes the sidecar *before* renaming the entry into
place, which turns that leak into a stray sidecar of a few dozen bytes, and
`loadIndex` reclaims all three at startup. A proxy that starts alone has nothing
in flight, so it deletes every incomplete entry. It also deletes an entry when
the key in its sidecar does not hash to the entry's filename, because no lookup
can find that entry. Startup also evicts down to the ceiling, so a
ceiling lowered between runs is honored without waiting for a store that may
never come.

Several requests can miss on one key at once, and each then stores an entry of
its own. The entry that commits last replaces the earlier one on disk, and the
index counts its size in place of the earlier one's. `Commit` renames the file
and records its size under one lock, so within one proxy process the recorded
size is that of the file whose rename came last. The stores of one key also
share its sidecar, so a store that fails leaves the sidecar in place. The next
start deletes the sidecar if it has no entry. `Commit` can also fail after the
rename, when the directory cannot be synced. The entry is then in place and
whole, so the cache counts it.

While a pool hands over from one proxy to the next ([Draining](#draining)), both
proxies use the same cache directory, and each has its own lock and index. The
new proxy reads the directory twice:

- **At startup.** The new proxy indexes the complete entries. It deletes an
  entry whose body is not the recorded length, or that records no length, but
  keeps that entry's sidecar. An entry under its final name is no longer being
  written, and deleting it at once keeps an upgrade from holding two full caches
  on disk. The new proxy also evicts down to the ceiling, as any start does.
  It deletes nothing else yet. A staged file, a sidecar, an entry whose sidecar
  is missing or holds another key, and an entry it cannot open may each belong
  to a store the draining proxy has not finished.
- **After the draining proxy has exited.** `Config.SweepGate` opens, and
  `FinishHandover` reads the directory again. It counts the entries the draining
  proxy stored, forgets the ones the draining proxy evicted, and deletes the
  incomplete ones the draining proxy left. A draining proxy of a release that
  records no length leaves entries that the second read deletes, sidecars
  included. The next request for one of them goes to the origin, and an audit
  read of one answers `410 Gone`. The new proxy keeps a list of the
  files it is writing itself, and does not delete them.

Until the second read, the new proxy can't serve an entry the draining proxy
stored after the first read, or return that entry as an audit body. The
directory can also exceed the ceiling until then. The draining proxy exits
within `handover.DrainBound` (30 minutes).

The directory can also be emptied underneath a running proxy: the pool agent
does it when it clears a pool's caches. An indexed entry whose file is gone is
a miss, and `Get` forgets it together with the bytes it was counted for, so the
ceiling does not go on evicting live entries to make room for deleted ones.

## Runtime Policy

Destination policy (`Allowlist`) is per client
([ADR 26-10-01-032](../docs/adr/26-10-01-032-a-sandboxs-egress-is-denied-when-any-of-its-levels-says-so.md)):
it holds the allow list of each *restricted* client, keyed by client ID. A
client absent from it is unrestricted; one present reaches only its entries,
so a present client with no entries reaches nothing. What a sandbox's entry
is — the merge of its project, pool, harness, and own levels — is decided by
the control plane; the proxy only enforces it. HTTP requests and `CONNECT`s it
denies are answered `403` with a body naming the host (`deniedHostResponse`),
so a client sees why rather than a closed connection; the `CONNECT`'s
connection then closes. Denied SOCKS connects are refused. All are audited as
`host denied`. A request, `CONNECT` or SOCKS connect with an empty client ID
never reaches the filter, which would read it as unrestricted: it is refused
(`403` over HTTP, `unidentifiedClientResponse`) and audited as `client
unidentified`.

[`egress`](egress) is the policy's shared vocabulary: an entry is a domain
pattern (matched by `egress`'s own domain rule, so `github.com` is that host
alone and `*.github.com` every name beneath it), an IP, or a CIDR — never a
port. An IP literal is matched against IP and CIDR entries only, never a
domain, so a client that resolves names itself is held to the IPs it was
allowed. A zoned IPv6 literal (`fe80::1%eth0`) is an IP literal, matched with
its zone dropped: no entry names a link, so an IP entry covers its address on
every link. Both a destination and an address entry are read as
`hostscope.Normalize` reads a host: a numeric IPv4 spelling (`16909060`,
`1.2.772`), a NAT64 address (`64:ff9b::102:304`), or a spelling Go's
transport maps to the address before it dials (`１２７.0.0.1`, `127。0。0。1`,
which the proxy refuses at its entry anyway) is the IPv4 address, so `*`,
which names hosts, does not admit one. A CIDR is read as written, so an
IPv6 CIDR (`64:ff9b::/96`, `::/0`) admits no NAT64 destination: read as the
IPv4 range it embeds, it would admit what NAT64 never routes (RFC 6052 keeps
non-global IPv4 out of the prefix). It also owns the merge rule and the coverage check the control plane
refuses a wider child with, so validation, merging, and enforcement cannot
read an entry three ways.

Runtime policy changes only through `ApplyConfig`, which hot-swaps the allowlist,
the passthrough hosts ([Passthrough](#passthrough)), the gateways ([Gateways](#gateways)), the sentinel set with its swap tuning — installed in the running
`Swapper`, so its cache survives — and the host trusts
([Host Trust](#host-trust)), and each client's usage routes
([Model Usage](#model-usage)), whose change reads that client's records
again. Pool-agent calls it directly to publish
sentinel sets and trusts. The proxy does not expose an HTTP configuration API; listener,
certificate, audit database, recording, cache, control, and upstream settings
remain startup-only.

Header audit redaction covers both credential-like header names and every header
name a gateway touches. This keeps a gateway's key out of the trail even when
its header name does not look sensitive.

## Passthrough

A client's passthrough hosts (`Config.Passthrough`, per client ID, in
`egress`'s vocabulary) are those whose `CONNECT` is spliced to the origin
unread instead of intercepted
([ADR 26-10-31-819](../docs/adr/26-10-31-819-an-egress-policy-may-pass-a-hosts-connect-through-unread.md)).
The control plane decides them; the filter holds them beside the allow list
(`PassthroughForClient`).

- **Order at `CONNECT`.** The gate host and the pool hosts are intercepted
  first; the allow list refuses next; a passthrough match is spliced; anything
  else is MITM'd. Passthrough never admits a host, never applies to the gate
  or a pool host however it is spelled (`internalHost`: a trailing dot, case),
  and plain `http://` requests are untouched by it. A SOCKS connect to a
  passthrough host is spliced unread whatever it carries: its SSH is not
  terminated ([SSH Termination](#ssh-termination)).
- **The splice** (`passthrough.go`) takes the connection through goproxy's
  `ConnectHijack`. It dials as any tunnel is dialed (`dialTunnel`) — through
  an upstream proxy when one is configured, honoring its exemptions,
  otherwise the destination dialer
  that blocks the pool's own loopback, link-local addresses, and cloud
  metadata addresses — answers `200` (or `502` when the dial
  fails), and copies bytes each way, half-closing where the connection can.
  goproxy's constructor points `ConnectDial` at `HTTPS_PROXY` on its own,
  ignoring `NO_PROXY`; `newHTTPProxy` clears it so the upstream is this
  proxy's decision alone ([Upstream Egress](#upstream-egress)).
- **Nothing inside is read**: no sentinel swap, no raw-value watch, no `421`,
  no plaintext-to-TLS upgrade, no cache, no spool, no host-trust pin. The
  client verifies the origin itself.
- **The ClientHello is peeked, not consumed.** Before the client's bytes are
  sent on, up to `helloPeekWait` (5s) of its first flight is read through a
  `crypto/tls` server over a connection that records reads and drops writes,
  so the client is never answered; the recorded bytes go to the origin first.
  The origin's bytes flow to the client from the start, so a server that
  speaks first is not held up.
- **Audit is two rows per tunnel**, `audit.HTTPExchange.Tunnel` sharing a
  `tun_` ID: an `open` row once the dial and peek are done (entry, dialed
  address, upstream proxy, TLS, SNI, ALPN, offered versions, and an SNI that
  names another host as a mismatch, which is recorded and not refused), and a
  `close` row when it ends (bytes each way, duration, which side ended first,
  error). A row is never updated, because followers read forward by `after_id`.
  A failed dial is one `failed` row with a `502`. The ClientHello's text and a
  dial error are redacted with the row (`redactHTTP`), like any client text.
  The span is `proxy.http.passthrough`, and carries none of that text.

## Gateways

A gateway routes a provider's API through another origin
([ADR 26-10-16-470](../docs/adr/26-10-16-470-a-project-may-route-a-providers-api-through-a-gateway.md)):
a request beneath its match — an origin and a path prefix, matched on whole
segments, the longest winning — is sent to its target, the matched prefix
replaced by the target's path and the rest of the path and the query kept,
with request headers removed, then set, then added. [`gateway`](gateway) is the
vocabulary the control plane validates with, the pool agent records, and the
proxy applies, as [`egress`](egress) is for the allow list. `Config.Gateways`
holds each client's routes, keyed by client ID.

```mermaid
flowchart LR
    req["request as the sandbox sent it"] --> policy["filter, tunnel Host check,\nsentinel authorization and swap"]
    policy --> match{"a gateway matches?"}
    match -->|no| send["roundTrip: sent as is"]
    match -->|yes| values["header values from the\nserver's environment\n(resolver, kept 5 min)"]
    values -->|unset: 502 / no answer: 503| refuse["refused, audited as blocked"]
    values --> copy["roundTrip: a copy, rewritten\nto the target"]
```

- **Policy judges the request as the sandbox sent it.** The filter, the
  tunnel's `Host` check, sentinel authorization and routes, and the swap all
  see the original; the gateway is applied last, in `roundTrip`, to the copy
  it sends. So the credential a sentinel stands for, authorized for the
  provider, goes to the gateway, and a target is never filtered. The 401
  retry goes through `roundTrip` too.
- **The request stays as sent.** Its audit row's `URL` and `Host` are the
  original; `AppliedRuleID` is the gateway's name, `AppliedPattern` its match,
  `ForwardedURL` where it went, and `AppliedHeaders` the headers it touched,
  which are redacted. A credential report names the original host, which is
  the one the credential was granted for.
- **Pins are the target's.** `meta.trust` is looked up for the forwarded
  endpoint, since that is where the handshake goes.
- **Never cached.** A gateway's response is the gateway's, which the project
  can change; a key made from the request as sent would outlive it.
- **Matched as policy and the upstream read the request.** The host without a
  trailing dot, the path with unreserved escapes decoded and dot and empty
  segments resolved, and the cleaned
  path is what is forwarded: a sandbox can neither spell its way around a
  gateway nor `..` its way out of the target's prefix. A path under a
  gateway's origin with an encoded slash or a backslash is refused `400`,
  since a server may read it as another path after the match. So is one
  whose `;` parameters (or `%3B`), stripped before dot segments resolve as a
  servlet container strips them, put it under another route or none
  (`/v1/..;/x`, `/v1;/x`), or leave a segment in the forwarded path that
  such a server reads as a dot segment (`/v1/..;/v1/x`). Refused too is a
  path whose route depends on when the upstream merges slashes, since a `..`
  removes an empty segment it has not merged yet (`/v1//../x` is `/v1/x` to
  an upstream that resolves dot segments first). A match or target with `;`
  parameters is refused when written.
- **A credential the gateway withholds is not judged by the answer.** When
  the gateway removes or sets a header a credential was swapped into, the
  upstream never saw the credential: a 401 is not retried and nothing is
  reported for it.
- **Validated where written.** The control plane validates a route; the proxy
  skips one it cannot apply (`gateway.NewTable`) rather than refusing the whole
  `ApplyConfig`, which carries every client's policy.
- They replace the header rewrite rules the proxy once had, which nothing in
  Discobox ever configured.
- **A header from the server's environment** is asked of the control plane
  through `SecretResolver.ResolveGatewayHeaders` the first time a request
  needs it, per client, gateway, and variable, and fresh for five minutes.
  A stale value is asked for again with the swap's outage rules
  ([ADR 26-10-14-482](../docs/adr/26-10-14-482-a-sentinel-the-control-plane-could-not-resolve-is-never-sent.md)):
  `secrets.RetryTransient` within `ResolveRetrySeconds`, then the stale value
  is served. A variable the server does not set refuses the request `502`, as
  does any such header on a proxy with no resolver;
  no answer with nothing held is a `503` with `Retry-After` and
  `X-Should-Retry`. Either is audited blocked with a reason starting
  `gateway:`. It is never sent without its header, nor to the original host.

## Reading the Proxy's Audit

A swapped request records which secrets it spent
([ADR 26-10-01-240](../docs/adr/26-10-01-240-a-swapped-request-records-the-secrets-it-spent.md)).
The control plane's resolve answer names the secret a value is, and
`ResolveResult.SecretID` rides through the cache, the value kept for the
rotated-credential retry, and `Result` onto `HTTPExchange.SwappedSecretIDs`.
A refused request names no secret: nothing was resolved, so nothing was spent.
The column holds IDs and never a sentinel: this trail is retained to be read
afterwards, and an ID authorizes nothing and only names. A proxy that writes
a database an earlier proxy wrote drops the `swapped_use_ids` column it may
hold (`DropRetiredColumns`; the approved uses it named went with the credential
judge, ADR 26-10-27-880): before it serves, or, taking over from one still
draining, once that one has exited (below).

The control API (`ControlHandler`, served by `ListenAndServeControl` only when
`Control.ListenAddress` is set) reads the audit, and has one write: a purge of
one client's audit (below). It lists HTTP and SOCKS audit rows
(`GET /audit/http`, `/audit/socks`, filtered by `client_id`, `host`, `since`
and `until` (RFC 3339, both inclusive, compared in UTC because rows are written
in UTC), `order`, `limit` (100 by default, up to 1000), and `blocked` and
`after_id` on HTTP rows with an `http_` cursor and on SOCKS rows with a `socks_`
one; SOCKS rows are also read by exact `id`, and refuse the status filters),
returns one HTTP row with every field
(`GET /audit/http/{id}`),
and DNS rows (`GET /audit/dns`, by `client_id`, `name`, `since`, `until`, `order`,
`limit`, and a `dns_` `after_id` or exact `id`, refusing every exchange-only filter and an
`http_` cursor),
reports the dropped-event counters, the requests and lookups refused, the bytes
the rows hold by kind, and the [client bound](#client-bound) (`/audit/dropped`,
`AuditStanding`, a client's own or the pool's totals), answers a client's model tokens (`GET /usage`, `client_id`
required, with `task_since` for a task's sums; [Model Usage](#model-usage)),
and serves
body and upgraded-stream spool files only through the owning HTTP audit row
(`/audit/http/{id}/{request-body|response-body|stream}`), never by path; every
read is narrowed to `client_id` when one is given. When `Control.TrustPublicKey` is configured, every control
request must use a PASETO v4.public bearer token for audience
`discobox-proxy-control` with `audit:read` scope, matching `Control.ProjectID`
and `PoolID` when set (claims `project_id` and `pool_id`). A token carrying `sandbox_id` *narrows* every read to
that sandbox rather than being compared against a `client_id` the caller was
trusted to send — a comparison only rejects a mismatch, so a request that simply
omitted the parameter would read every sandbox's rows and spooled bodies. A
contradictory `client_id` is still refused, so asking for another sandbox is a
403 rather than a silent read of your own. The proxy stores only the public verification key;
`CreateControlToken` signs with the private key its caller holds.

`DELETE /audit/clients/{client}` purges one client's audit
([ADR 26-11-14-896](../docs/adr/26-11-14-896-pool-storage-accounts-for-the-whole-disk-and-a-purge-takes-a-boxs-recordings.md)
§5): its HTTP, SOCKS and DNS rows and its body and stream spools
(`Recorder.PurgeClient`), answering what it removed. It takes `audit:purge`, a
scope of its own, and a token whose `sandbox_id` is the client in the path; a
read token cannot delete, and a purge token cannot read. The purge runs on the
recorder's one writer, behind every event queued before it (the DNS queue
drained first), so no row queued before it lands after it, and the writer stays
the only thing that touches the database and the spools' running total. The
client's open spools are closed before it is queued, rows go before files, and
a client with nothing recorded purges to nothing, so a repeated purge succeeds.
A purge once queued runs whether or not its caller still waits: behind a slow
writer the pool agent's request can time out first, and its retry would queue
behind the same backlog and time out the same way, so a box would never leave
`deleting`; and it runs on none of the caller's deadline, which would cut every
retry short the same way. It deletes in bounded batches, as the age sweep
does ([Retention](#retention)), so the other proxy of a handover writes between
them. This proxy's own writer does not: the purge is on it, and holds it for
its batches, at what a deleted row costs on that storage (69-150ms on
#2314's), and their pauses, about 0.4s for each thousand rows where batches
are full, during which events past the queue are dropped and counted. Only the recorder's close stops one: a proxy closing after its drain
gives up the purge under way and those still queued, which fail and are not
remembered, and their caller's retry reaches the proxy that took over. The
batches a purge committed before it stopped stay deleted, and the retry takes
the rest. A purge of a
client the writer remembers purging (below) is answered at once, empty,
waiting neither its turn nor for room in the queue, which is what lets that
retry confirm it. It is offered to the queue without waiting, to take any spool
whose row was dropped from a full queue; on a full queue that spool is the age
sweep's, as every dropped event's is.
The response cache is not touched. A purge leaves the pages it freed in the
database file, and the next age sweep gives them back
([Retention](#retention)).

Closing a spool does not end its exchange, and an exchange's row is written
when it ends: after a purge a sandbox's network is gone, so an upgraded stream
of its ends only when the upstream closes or a write times out, hours later.
So the writer also remembers each purge that succeeded, in memory, for
`purgedClientMemory` (a day), and drops that client's HTTP, SOCKS and DNS rows
that arrive meanwhile, removing any spool one names (`dropPurged`). A purge
that failed is not remembered, so its retry still finds the rows it left. A
proxy restart forgets every purge, which costs nothing: the exchanges it would
have caught end with the old process, whose queue is written, or past
`closeFlushBound` dropped, before it exits (`Recorder.Close`). A row that arrives after a day is written, and the age
sweep takes it once the rows written around it expire
([Retention](#retention)).

A purge holds across a handover too. While a pool hands over, the control API
is served only by the new proxy, so a purge reaches only it, and the draining
one still writes the purged client's rows and spools as the exchanges it
carries end. The draining proxy is not told: it is usually the release being
replaced, which knows of no purge record. Instead a proxy started with a
`SweepGate` begins a handover (`Recorder.BeginHandover`), and each purge it
runs meanwhile is recorded in `audit_handover_purges`, a table, so a restart
before the draining proxy exits keeps it. Once the gate opens the draining
proxy has exited, and `Recorder.FinishHandover` runs every recorded purge
again; a purge outside a handover removes its record. A proxy started with no
gate finishes at once, so it runs again what an earlier run recorded and never
finished. The handover ends on the recorder's writer, behind every purge
queued before it, so each of those is recorded before the records are listed
and each after it is final. Each re-run is waited for, though the writer
remembers its client: only the re-run removes what the draining proxy wrote.
A re-run that fails stays recorded, and is tried again on each sweep pass;
with neither a retention window nor a spool budget there are no passes, and
it is tried again only at the next start.

`ControlClient` is the other half of the control API, in this package so the
paths, parameters, token and response shape have one owner. It signs a fresh
token per call: `audit:read` for every read, and `audit:purge` naming the
sandbox for `PurgeClient` alone. A sandbox-scoped read carries the sandbox twice, in the token
and as `client_id`: an authenticated proxy narrows by the token (and the two
agree), and a proxy serving the control API without authentication, which
ignores the token, is still narrowed by the query. It also reads recorded
bodies and upgraded streams (`OpenHTTPArtifact`), scoped the same way, and
passes `order=asc` for a follower reading forward from a `since` bound and
`until` for a reader paging back newest first;
`min_status` and `max_status` filter HTTP rows only, and the SOCKS route refuses
them. `ListSOCKS` reads SOCKS and SSH rows scoped and ordered the same way. `Usage` reads a sandbox's tokens and its task since a
time, and `GetHTTP` returns one row whole, with the model responses a
WebSocket connection's row carried.

A row's ID is written `http_<row>` (a SOCKS row's `socks_<row>`, a DNS row's
`dns_<row>`) wherever it leaves
this package ([`auditid`](../pkg/auditid)): `audit.HTTPExchange.ID` is an integer in the database
and in Go, and the prefixed string in JSON and on every path and parameter that
names a record. The integer is what the write order and the cursor need; the
prefix is what makes an ID say which trail it came from, beside the `cvd_` and
`evt_` IDs of the trails that generate their own.

`after_id` is what a follower should actually read by. The row id is the write
order, which is the order rows become readable, while `created_at` is the order
they happened: the recorder stamps an exchange when it ends and writes it from a
queue, so a slow write lands behind a faster one. A reader paging by time has to
re-read a window on every poll to catch those and can still miss one; reading
after an id needs neither, and orders by the primary key. It takes precedence
over `since`, `until` and `order`. A Discobox pool proxy
serves the control API on loopback only, trusting a key the pool agent holds,
and the pool agent is its only reader and its only writer, purging a sandbox's
audit as it deletes the sandbox
([`pool-agent/DESIGN.md`](../pool-agent/DESIGN.md#reading-the-proxys-audit)).

`ClientHTTPAudit` is the one read that is not the control API: the process
that runs the proxy reads one client's HTTP rows in process, for a caller it
has already identified — the pool's credentials endpoint, by the certificate a
sandbox reached it over
([ADR 26-10-02-678](../docs/adr/26-10-02-678-a-sandbox-reads-its-own-egress-audit-through-the-access-protocol.md)).
It refuses an empty client rather than reading the pool-wide trail, which stays
behind the control API's token.

SOCKS5 is a TCP tunnel (username/password or no-auth method, `CONNECT`
only). It is authenticated by the same mTLS listener and records connect
attempts, destination, allow/deny, and client identity. A connect's SSH is
terminated ([SSH Termination](#ssh-termination)); anything else it carries
is spliced unread. Each connection is served by a `socks5.Server` of its
own, whose rule, credential check and connect handler are bound to the
connection's client identity. The rule (`socksRule`) refuses BIND and UDP
ASSOCIATE for every client and audits them as `command not supported`,
since a UDP ASSOCIATE would relay datagrams to destinations neither the
allow list nor the audit sees (the library would serve it by default). The
library refuses any other command code itself, before the rule runs and
with nothing dialed, so that refusal leaves no row. The library's resolver
does no lookup (`socksNoLookup`), so the rule judges a CONNECT's name as
written before anything resolves it: a client cannot make the pool look up
a name its allow list refuses, and every request leaves its audit row, a
lookup that fails included (a dial that fails adds a refused `connect` row
under the allowed one's `ConnectionID`). SOCKS dials (`dialSOCKS`) through
the upstream proxy when one is configured for the destination, as a
passthrough tunnel does, and otherwise through `DialDestination`, which
resolves an allowed name, refuses an address of the pool's own, as for
HTTP, and gives the upstream proxy's address no exemption.
`ClientSOCKSAudit` reads one client's SOCKS rows in process, as
`ClientHTTPAudit` does its HTTP rows.

## SSH Termination

The proxy terminates SSH on a SOCKS connect as it terminates TLS on a
`CONNECT` ([ADR 26-12-12-398](../docs/adr/26-12-12-398-a-box-reaches-ssh-remotes-through-its-pools-socks-proxy-which-terminates-ssh.md)
§5). The sandbox's SSH reaches it through `discobox-ssh-proxy`
([sandbox-agent](../sandbox-agent/DESIGN.md)).

```mermaid
sequenceDiagram
    participant B as sandbox ssh
    participant P as pool proxy
    participant R as remote
    B->>P: SOCKS username/password: the client's SOCKS credential (mTLS client)
    B->>P: SOCKS CONNECT host:port
    P->>R: dial (upstream egress)
    P-->>B: SOCKS success
    B->>P: SSH identification (sniffed)
    P-->>B: host certificate for host, signed by the SSH CA
    B->>P: none as user (the connect is the proof)
    P->>R: key exchange, host key checked against the pool's record
    P->>R: publickey as user, with the client's keys for host:port
    R-->>P: accepted
    P-->>B: userauth success
    B->>P: session channels and requests
    P->>R: relayed, forwards refused
```

- **What is terminated** (`sniffSSH`). After the dial and the SOCKS answer,
  the first bytes each end sends are read: SSH when the client opens with
  `SSH-`, or the server does while the client is silent (the server's word
  is enough: a client that waits for the server's identification is never
  answered otherwise). Anything else, and a connect to a passthrough host,
  is spliced (`splice`), what was read handed back first.
- **To the sandbox** (`sshTerminator.serve`), the proxy is an SSH server whose
  host key is a certificate the SSH CA signs per connection: one principal,
  the dialed name lowercased, valid for ten minutes after five of skew. The
  key it certifies is generated per process. The sandbox signs in with
  `none` (`NoClientAuthCallback`), the one method offered: what proves it
  is the SOCKS connect the session rides (`sshSession.proven`), which
  presented the client's SOCKS credential (`SOCKSCredential`, an HMAC of
  the client ID under the bundle's `socks-credential.key`, checked by
  `socksCredentials` against the client the connection's mTLS names, and
  again by `socksProxy.proven` against the client the connect is served
  as, the one a key would be spent for). The
  SOCKS server takes username/password before no authentication, so a
  client that offers a credential is held to it, and refuses a wrong one at
  the connect. The mTLS identity alone is what a build step or nested
  container reaching the SOCKS listener through the sandbox's bridges holds
  too, and what a relay of the sandbox's own SSH stream opens its connect
  with; the credential is a file only the sandbox's user reads, which
  `discobox-ssh-proxy` alone sends, and only over the egress bridge's Unix
  socket (`bridge.Socket`, in a directory only that user enters), never
  across the loopback a host-network nested container shares and could
  capture it on; so nothing in the sandbox's SSH config decides whether a
  key is spent. A session on a connect that proved
  nothing is refused with a banner saying so and an `ssh-session` refusal
  row, before the remote is signed in to or a key resolved. The
  authentication is accepted once the remote has accepted the pool's,
  toward the host and port the connect named; until then it waits, and
  when the remote refuses, it fails with a `BannerError` whose banner says
  why and how to ask for a key.
- **To the remote** (`sshTerminator.dialUpstream`), the proxy is the client, as the user
  the sandbox named. The host key is checked against the pool's record
  (`sshKnownHosts`, `Config.SSHKnownHostsPath`): recorded on first use per
  `host:port`, refused when it differs after, and the remote asked only for
  key types the record holds, or certificates of them. A host certificate
  is recorded and checked by the key it certifies, as OpenSSH's accept-new,
  so a reissued one matches.
  The file is OpenSSH known_hosts, appended a line at a time and read again
  on each connect before a key is matched against memory's refusal or
  recorded, so the draining and the new proxy of a handover share it, and a
  line an operator removes for a remote whose key changed takes effect on the
  next connect, with no restart; each line is synced (and the directory, when the file is new)
  before the key is trusted. It is appended rather than staged through
  `pkg/fsdurable`, as a rewrite by one proxy would drop the other's line.
  Empty keeps it in memory.
- **Keys** (`sshSwapperKeys`). The client's SSH handles (`SecretClient.SSHHandles`)
  are each authorized for the host and port as an SSH use
  (`AuthorizeRequest.SSH`/`Port`, the binding's `ssh` routes, which open
  only the ports they name, 22 when none) and resolved through the swap
  cache, keyed by port too (`Swapper.SSHValue`), only once the host key has been checked
  (`ssh.PublicKeysCallback`), then offered in turn. A key the routes refuse
  is not offered. One the remote accepted is the one it asked a signature
  of.
- **Relay.** What is carried is named, and everything else refused: a
  `session` channel the sandbox opens is opened on the remote with the same
  data; its data and extended data are carried, and of its requests those
  each side's list names: the sandbox's `sshSandboxSessionRequests` (a
  terminal, environment, shell, command or subsystem, and what steers it)
  and the remote's `sshRemoteSessionRequests` (exit status or signal, end
  of writes, keepalive, flow control). A direction's
  EOF is sent once both its data and extended data are done, and its close
  once its requests have been too, so an exit status that follows the last
  data arrives. A channel is closed only once every answer owed on it is
  sent: the other direction may still be carrying the answer to a request
  the close follows. Of the sandbox's global requests only
  `sshSandboxGlobals` (keepalive, no-more-sessions) are carried, and of the
  remote's only `sshRemoteGlobals` (keepalive; never
  `hostkeys-00@openssh.com`). Refused: every other
  channel type the sandbox opens (`direct-tcpip`,
  `direct-streamlocal@openssh.com`, `tun@openssh.com`), every channel the
  remote opens (`auth-agent@openssh.com`, `forwarded-*`, `x11`), every
  other request of a session's (`auth-agent-req@openssh.com` and `x11-req`
  among them), and every other global request (`tcpip-forward`,
  `streamlocal-forward@openssh.com` among the sandbox's). The sandbox's
  refusals are recorded; the remote's are only answered.
  A forward would carry the sandbox's traffic past the pool's egress policy
  to whatever the remote reaches (`ssh -L`, `-D`, `-w`, `ProxyJump`), or the
  remote's into the sandbox (`ssh -R`, `-X`).
- **Audit.** Every row of a connection shares its `ConnectionID`, and none is
  updated: `connect`; `ssh-session`, allowed, when the remote's host key passed
  and the proxy starts to sign in (`Detail` the user, which SSH sends before any
  key), or refused, when the proxy can't take the
  session up (its host certificate can't be made, or its connect presented
  no SOCKS credential); a `connect` refused for a credential that is not
  the client's; `ssh-host-key` (fingerprint, `Detail` recorded, matched
  or refused); `ssh-auth` per key offered, accepted or not (binding,
  secret, `Detail` the user), and, only when none could be offered, per key
  the routes or resolution refused; `ssh-exec` and `ssh-subsystem`
  (`Detail` the command), a request whose command can't be read refused;
  `ssh-agent-forwarding` and `ssh-port-forwarding` (`Detail` the host and
  port or socket path it named, the channel type of another kind, or
  `x11`), refused; `ssh-request` (`Detail` its type), refused, for any
  other request of the sandbox's the relay does not carry. The recorder redacts the client's raw
  values from every text a SOCKS row keeps (`redactSOCKS`). A host key check, a
  sign-in, a key, and a command are each admitted against the [client bound](#client-bound)
  before they go to the remote.

## Host Trust

Upstream TLS is verified against the system roots, so a host whose chain ends in
a private CA — a Kubernetes API server, an internal service — is one no client
can reach until a person pins a certificate for it
([ADR 0149](../docs/adr/0149-a-host-certificate-is-trusted-for-one-sandbox-when-a-person-pins-it.md)).
`Config.Trusts` carries the pins in force, each a `HostTrust` for exactly one
client and one `host:port`. A pin changes only what the proxy accepts
upstream: the sandbox talks only to the proxy and its trust store holds the
MITM CA already. A client that carries its own CA — kubectl's kubeconfig — is
pointed at the MITM CA instead, which moves that client's check of the host to
the proxy rather than removing it.

```mermaid
flowchart LR
    req["MITM'd request"] --> lookup{"client holds a pin\nfor host:port?"}
    lookup -->|yes| pinned["the trust's own transport\n(verifies the pin)"]
    lookup -->|no| default["proxy transport\n(system roots)"]
    pinned --> refused{"certificate\nrefused?"}
    default --> refused
    refused -->|no| upstream["upstream"]
    refused -->|yes| bad["502 + X-Discobox-Untrusted-Host,\naudited as blocked"]
```

- **A pin is verified, never a switch.** A `ca` pin builds a root set of
  exactly that CA and verifies as usual, name included — an IP endpoint needs
  an IP SAN. A `leaf-spki` pin, for a chain with no CA in it, matches the
  leaf's public key exactly and its validity window, and nothing else.
- **Every request goes through `roundTrip`** (goproxy's per-request
  `RoundTripper`), which picks the pin's transport or the proxy's own. A
  certificate refused either way is answered here as a `502` naming the
  endpoint in `X-Discobox-Untrusted-Host` and the remedy in the body, and
  audited once as blocked (`upstream certificate not trusted: …`, or, under a
  pin, `upstream certificate does not match the pin this sandbox trusts it
  by: …`), instead of goproxy's own answer: on the MITM path the connection
  dropped, which the sandbox saw as an empty reply, and on the plain path a
  bare 500.
- **An upstream that never answers is a `502` too.** The host unreachable, or
  it — or an upstream proxy in between — closing the connection, used to drop
  the client's connection on the MITM path, which a sandbox saw as an empty
  reply, and answer a bare 500 on the plain path. `roundTrip`
  answers it with a `502` saying what failed and, behind an upstream proxy,
  naming it in `X-Discobox-Upstream-Proxy`: a pool nested in a discobox is
  refused by its outer proxy, and the remedy is there. It is recorded by the
  response path as an exchange the upstream failed, not as a refusal — the
  request may have gone out — as the gate's failures are.
- **A pinned transport is per `(client, trust)`.** `http.Transport` pools
  connections by host, so a connection verified under one client's pin must
  never serve another client's request for the same host. `buildTrustTable`
  clones the proxy's transport — so a pin leaves through the same upstream
  proxy and exemptions — per trust, keeps a trust's transport across
  `ApplyConfig` while its pin is unchanged, and closes the idle connections of
  one that is gone.
- **A pin decides which certificate is believed, and nothing else**
  (ADR 26-10-27-880 §10). A request to a trusted host is put to the
  authorizer only when it carries a sentinel, as any request is
  ([Sentinel Secret Swapping](#sentinel-secret-swapping)).
- **`ProbeTLS`** connects to a host the way a client's traffic would, completes
  a handshake with verification off, and returns the chain and whether it
  verifies against the system roots, and which upstream proxy it went through
  (`Via`): behind one that intercepts TLS the chain is that proxy's, not the
  host's. It sends no request, and refuses a host the allowlist denies that
  client (`ErrProbeHostDenied`). The pool agent is
  its caller: the chain a person pins from is the one this proxy meets.

## Public destinations only

The policy of a sandbox may limit where the proxy connects for it
(`egress.Destinations`, [ADR 26-12-14-049](../docs/adr/26-12-14-049-a-person-signs-in-through-an-identity-provider-and-a-projects-admins-grant-their-role.md) §6).
With `PublicOnly`, the proxy refuses any destination that resolves to an address
that is not public (`pkg/publicaddr`), unless `Allowed` names its host and
port. An `Allowed` entry never unblocks a link-local or cloud metadata
address. Every pool blocks those addresses. The check runs on the resolved address at dial time, as the loopback
refusal does, so a DNS name that resolves to a private address is refused too.
Through the pool's own upstream proxy, the upstream resolves the name again, so
this proxy refuses what it can read before handing it over: an address that is
not public in every spelling `hostscope.Normalize` folds, `localhost`, no host,
a name not written as a host name, and a name with a non-public answer where the
pool resolves it. For plain HTTP it reads the `Host` header too, which is what
the upstream is told. A name the pool cannot resolve, or the upstream resolves
differently, is the upstream's to decide. `CheckUpstream` also
holds the upstream proxy's own address to the rule, for one a person set. Applying a new policy closes idle
connections, so a connection made under the old rule is not reused.

What leaves a pool without the proxy is held to the same rule by the pool
(`pool-agent/destfence`).

## Upstream Egress

Managed pools set `Config.Outbound` from their committed runtime document,
including resolved direct routing. This value never falls back to process
environment. HTTP and HTTPS origins select separate upstreams; inspected,
pinned and passthrough CONNECT paths share standard NO_PROXY semantics.
`pool-agent/proxyagent` reads this document when the proxy starts.

Standalone callers may set `Config.UpstreamProxy` for one shared upstream,
with `UpstreamNoProxy` for bypasses, or use independent inherited schemes:
uppercase before lowercase, an unset HTTPS falling back to HTTP (one set to
the empty string counts as set), and ALL_PROXY, used only when it is an
`http://` URL, as HTTP's last fallback. A recognized enclosing forwarder is translated
back to its host-reachable endpoint because this consumer runs on the host.
Both `Transport.Proxy` and the scheme-aware `ConnectDial` route through the
selected upstream or the destination dialer. Behind an upstream, SOCKS5
connects (`dialSOCKS`) take the same route as passthrough CONNECT
(`httpProxy.dialUpstream`, after `refuseNamed`), retaining the requested
name for the upstream and recording dial refusals in the SOCKS audit, so a
terminated SSH session leaves through the upstream too. Going direct, a
tunnel dials after `refuseHop` and SOCKS through `DialDestination`.
Upstream credentials stay private; diagnostics and tunnel metadata omit all
URL userinfo.

## Machine sandbox resolver

A `bridge.Dialer` reads `/var/lib/discobox/provider-resolver.json` at each
TCP connection to a name, for both direct HTTPS and a WSS edge that no edge
file gives an `address`; a `vsock` or `unix` URL, an IP literal and an edge
file's `address` never read it. When present, it resolves
the transport host directly against that record's nameservers with Go's resolver,
then verifies TLS using the original name. Absence retains normal system DNS;
an unreadable or invalid record fails the dial instead of recursing into the
stub. This also lets sibling bridges reach the pool while the stub is down.
The record contract lives in `bridge`; its lifecycle belongs to
[`dnsstub`](../sandbox-agent/DESIGN.md#machine-system-dns).
