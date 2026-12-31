# Pool proxy

[The pool agent](../pool-agent/proxyagent) runs the proxy, issues client
material and publishes per-client policy through `ApplyConfig`. This
package owns traffic handling, certificate preparation, credential
substitution, response caching and audit storage. Keep control-plane
dependencies behind the injected resolver. The [bridge](bridge) runs in
sandboxes and build forwarders without linking the pool's storage stack.

## Identity and transport

The bridge carries HTTP proxy or SOCKS traffic over an authenticated
connection to the pool. An edge WebSocket tunnel still carries the pool's
mTLS inside it. The verified client certificate identifies the tenant.
Keep that identity with the connection through CONNECT, HTTP/2 streams,
SOCKS negotiation and audit. A remote address can be reused. Refuse an
empty identity before looking up policy.

[Certificate preparation](certs.go) separates pool transport trust, the CA
used for HTTPS interception and the CA signing SSH host certificates.
[Bridge material](bridge/material.go) can change between handshakes.
Keep the last valid pair during partial delivery and refuse an expired
one. Client renewal does not provide CA rollover. [MITM leaves](leaf.go)
are cached per client and host because reuse across clients would reveal
prior visits.

### Machine sandbox resolver

The [provider resolver](bridge/resolver.go) lets the bridge reach the pool
without depending on the sandbox DNS stub it helps support. A missing
record leaves system DNS in charge. A broken record fails the dial to
avoid recursion. An explicit transport address still needs the original
name for TLS verification.

## Destination policy

[egress](egress) and [gateway](gateway) are also used by the control plane.
An absent allowlist entry leaves an identified client unrestricted by
that list. A present empty list permits no destinations. [Dial checks](dial.go)
apply separately, including when delegating a name to an upstream proxy.
Only the configured next hop can use its own exemption. A public-only
exception cannot lift the pool's link-local or metadata block.

An intercepted CONNECT binds inner requests to the tunnel host. For HTTP/1
origin-form requests the tunnel also supplies the port. Absolute URLs and
HTTP/2 authorities can specify a port. [Passthrough](passthrough.go)
splices the tunnel instead. It can record handshake observations and
connection outcomes but cannot inspect requests, swap credentials or
apply an origin certificate pin inside.

For a [gateway](gateways.go), policy, credential authorization and audit
start with the original request. Rewrite only the outbound copy. Record
the forwarded destination separately, redact touched headers and select
[trust](trust.go) for the endpoint actually dialed. Pinned transports are
client-specific because connection pools reuse earlier handshakes. A pin
changes certificate verification alone.

### Hop-by-hop headers

Strip connection-specific headers and the fields named by `Connection`
before policy and forwarding. Preserve `TE: trailers` for gRPC and
normalize a valid HTTP/1 application upgrade. The two HTTP legs can
negotiate different versions. An HTTP/1 header sent through unchanged
can break a strict HTTP/2 upstream.

### SSH termination

[SOCKS](socks.go) admits CONNECT. A terminated [SSH session](ssh.go)
presents a pool-signed host certificate to the sandbox and checks the
remote's host key against the [pool record](ssh_known_hosts.go). Spending
a bound SSH key also requires the sandbox's SOCKS proof for this connection
and authorization for the dialed host and port. Nested containers can
share the bridge's mTLS identity. Only explicitly supported session
channels and requests are relayed.

## Sentinel secret swapping

[The swapper](internal/secrets) recognizes the configured sentinels for
a client. Authorization evaluates this request against the applicable
[secret routes](../pkg/secretroute). Resolution supplies a value for a
destination and can be cached. Authorize before resolution and again on
a credential retry. Keep the swapper across policy updates so an unchanged
grant can survive a resolver outage. Removing a grant must also invalidate
late answers and displaced values.

A route refusal blocks the request. Where resolution returns denial or
pending approval, ordinary header substitution can leave the placeholder
in place. A transient failure that outlasts the retry window instead
returns a retryable 503. Sending the placeholder in that case could turn
an outage into an apparent bad login.

Retry an eligible rejection at most once with a different authorized
credential and a fully replayable body. Only attribute a refusal to a
credential that reached the destination. A gateway can remove it.
Harness rules can identify additional refusal statuses beyond 401.

[Body inspection](routebody.go) is lazy and bounded. Preserve the bytes
read for subsequent forwarding. Reading an unknown-length body in advance
can deadlock a bidirectional stream. [Inspected WebSocket messages](wsinspect.go)
need a decision on the entire message before forwarding.

[Raw bindings](rawwatch.go) give the sandbox a real value. Watching for it
can catch accidental misuse but cannot prevent arbitrary transformations.
Use the configured watch set even when a lookup is still pending. Keep
observed values out of audit and shared cache entries.

## Response cache

The [registry cache](internal/cache/cache.go) is shared across a pool.
The pool's content-addressed policy supports reuse across mirrors without
an age limit. A mutable tag cannot provide that guarantee. Gateway responses
are excluded because the rewrite can change under the original URL.

A digest covers body bytes alone. A hit synthesizes status, length and
digest. It can also retain a validated Docker, OCI or octet-stream media
type without parameters. Other origin headers are discarded. A hit checks
the recorded length without hashing the entire body again.

## Persistence

The [recorder](internal/audit/audit.go) queues metadata for a SQLite
writer. Bodies and streams live on disk. For HTTP and SOCKS a client
can claim a slot only while it holds fewer slots than are free.
A client holding four in an otherwise idle eight-slot queue can lose
its fifth event while another client can still enqueue. DNS has a
separate queue and per-client rate budget. Dropped counts distinguish
an incomplete trail from a quiet client.

Follow each trail by row ID. Event timestamps can precede publication
by a variable queue delay. The [control API](control.go) serves artifacts
through their owning rows. With [control authentication](control_auth.go)
enabled, reads require `audit:read` and a sandbox token narrows the read.
Deleting one client's audit requires `audit:purge` with that client's
sandbox ID. Neither scope implies the other.

[Usage extraction](internal/usage) runs off the request path. A WebSocket
connection can carry many model responses. Count the responses individually.
Update a record and the change to its rollup in one transaction so replay
can correct counts without duplicating them.

## Retention

[Age sweeps](internal/audit/retention.go) reclaim rows and files separately
to reach orphaned spools. Expiration is asynchronous. The
[sweep interval](config.go) is half the window clamped to one minute
through one hour. Short windows, busy writers and handover can leave
expired data present longer. The [spool budget](internal/audit/budget.go)
can reclaim closed files earlier, preferring to trim large recordings
before removing whole files. Keep modification times stable across cuts.
A retained row can have a reclaimed body.

Archiving leaves the trail available. Explicit purge removes the client's
audit and usage rollups, including work that would otherwise arrive late.
Ordinary expiration preserves rollups.

## Handover

During a [drain](server.go), old and new processes can write the same
database and cache directory. The successor waits for `SweepGate` before
retiring schema columns, repeating handover purges, starting shared
maintenance and reconciling the cache index with the previous writer's
last changes. A process-local lock cannot coordinate those writers.
