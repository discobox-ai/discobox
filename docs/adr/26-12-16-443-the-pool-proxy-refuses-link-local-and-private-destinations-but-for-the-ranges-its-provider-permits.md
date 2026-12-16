# 26-12-16-443 — The pool proxy refuses link-local and private destinations, but for the ranges its provider permits

- **Status**: Proposed. Extends
  [26-10-29-160](26-10-29-160-a-sandbox-reaches-its-pools-build-registry-at-a-host-its-pool-proxy-answers.md)
  §3, the refusal of the pool's own loopback, which stands.
- **Date**: 2026-12-16
- **Issue**: #2573
- **Relates to**:
  - [26-10-01-032](26-10-01-032-a-sandboxs-egress-is-denied-when-any-of-its-levels-says-so.md),
    the per-sandbox allow list.
  - [26-10-16-470](26-10-16-470-a-project-may-route-a-providers-api-through-a-gateway.md),
    gateways.
  - [0149](0149-a-host-certificate-is-trusted-for-one-sandbox-when-a-person-pins-it.md),
    host trusts.
  - [26-11-11-080](26-11-11-080-each-disco-vm-driver-is-a-provider-type-of-its-own-name-configured-by-its-own-fields.md)
    §9, the pool engine's calls to its driver through the proxy.
  - [26-11-24-077](26-11-24-077-disco-vm-holds-a-pool-discobox-asks-for-its-host-and-members-and-the-driver-fences-them.md)
    (Proposed), "a member reaches no other member".
  - [26-12-01-178](26-12-01-178-a-sandbox-reaches-no-peer-each-docker-sandbox-gets-a-network-shared-only-with-its-pool-and-the-pools-proxy-refuses-its-sandboxes.md)
    §6, which had the proxy refuse every address on a network the pool shares
    with its sandboxes. 077 superseded 178 before it was built and does not
    restate that rule. §1 takes it over. Whether sandboxes reach each other
    directly stays with 077.
  - #2568, SOCKS UDP. Its datagrams go through the same dialer, so §1 applies
    to them.

## Context

The pool proxy dials every upstream of a sandbox's request through
`destinationDialer` (`proxy/dial.go`). It refuses an address that is loopback
or unspecified, after name resolution, and dials every other one. A sandbox can
therefore ask the proxy for a cloud metadata service, for the pool container's
addresses on its other interfaces, or for a host on a network the pool is on.

The allow list does not close this. A sandbox with no allow list is
unrestricted. One whose list holds `*` cannot name an IP literal, but it can
use any name that resolves to one. A name the list allows may resolve to a
private address too.

Three facts about the code shape the decision:

- `http.Transport` keeps one connection pool for every client. The dialer runs
  only when a connection is opened, so a connection opened for one sandbox
  carries the next sandbox's request to the same host and port.
- Every provider instance carries a `PoolPolicy`
  (`server/providers/poolruntime/policy.go`), which the server delivers to the
  pool as environment variables. The agent's unit reads them. The proxy's unit
  reads only `/etc/discobox/proxy.env`, and the agent writes no policy variable
  there.
- Some flows discobox itself sets up use this dialer and may reach a private
  address: a project's gateway, a host a person approved a certificate for,
  and a machine pool engine's calls to its driver's service.

Flows that do not use it are unaffected. The pool hosts, the gate, and the
control plane's resolver have transports of their own. A sandbox reaches its
pool, and the pool reaches its sandboxes, without going through the dialer.
A sandbox connects to its own subnets, nested Docker's included, from its local
forwarder.

## Decision

### 1. What the proxy refuses

The proxy judges the address it is about to connect to, after resolution. It
reads an IPv4-mapped address and an address in NAT64's well-known prefix
(`64:ff9b::/96`) as the IPv4 address inside it, and ignores an IPv6 zone.

**Refused unless the pool permits it:**

| Range | What it holds |
| --- | --- |
| `169.254.0.0/16`, `fe80::/10` | link-local, including cloud metadata services |
| `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16` | RFC 1918 private |
| `fc00::/7` | IPv6 unique local, including AWS's IPv6 metadata service |
| `100.64.0.0/10` | shared address space (RFC 6598) |
| `64:ff9b:1::/48` | NAT64's local-use prefix (RFC 8215) |
| `168.63.129.16` | Azure's platform endpoint, inside a public range |

`100.64.0.0/10` is refused because Alibaba Cloud's metadata service
(`100.100.100.200`) is in it, and so are the hosts of a Tailscale network.

**Always refused, whatever the pool permits:**

- loopback and the unspecified address, as today;
- any address assigned to one of the proxy host's own interfaces;
- any other address on a network the pool shares with its sandboxes.

The last two exist because a permitted range is often wide. A pool that
permits `172.16.0.0/12` to reach a service on a company network would otherwise
open its own agent's listeners and every peer sandbox on a Docker network. A
sandbox reaches its pool's services at the pool hosts, and reaches no peer
through its proxy. This says nothing about traffic that skips the proxy.

A proxy that cannot learn which networks its pool shares with its sandboxes
does not serve. A pool that shares none says so.

Over HTTP, a name with several addresses connects to the first one that is not
refused. The SOCKS library resolves a name to one address before the dialer
sees it, so a SOCKS connect is judged on that address alone.

### 2. The pool's permitted ranges

The list is a `PoolPolicy` field of the provider instance,
`proxyPermittedDestinations`. Every provider type has it, and every pool of the
instance gets the same list.

- Its value is a comma-separated list of IPv4 and IPv6 CIDR prefixes. A bare
  address means that address alone. It is empty by default, and a dev pool gets
  no different default.
- The server validates it when the provider is written.
- The pool gets it as `DISCOBOX_PROXY_PERMITTED_DESTINATIONS`. The agent writes
  it into `proxy.env`, because the proxy's unit reads nothing else.
- Saving the provider's config marks its pools for reconcile, and a removed
  range stays open until that reconcile has applied it. A Docker driver recreates the pool's container, and a machine pool is
  provisioned again in its running box. An unset field serializes away, so the
  upgrade itself changes no provider's configuration revision.
- The proxy takes it as `proxy.Config.PermittedDestinations`, a startup
  setting. A value the proxy cannot parse stops it from starting, as a bad
  audit setting does.

A listed range permits the address. It admits no host: the allow list still
decides what a restricted sandbox may name.

`AllowLoopbackDestinations` stays a setting for tests. It turns off the
loopback and own-interface refusals, so an upstream served on the test host is
reachable. A test with an upstream on another private address lists it.

### 3. What is exempt

- **The upstream proxy's hop.** The exemption covers the proxy's own dial of
  its next hop. A client's destination that spells the same address is not
  exempt, over SOCKS included.
- **The pool engine** (`EngineClientID`). Its calls are the pool's own, its
  hosts come from the driver's declaration, and no sandbox holds its
  certificate. It may reach a range that is not permitted. It dials on a
  transport of its own, so no sandbox's request shares its connections.
  Loopback stays refused.

Nothing else is exempt:

- **A gateway's upstream** is judged like any destination. A project that
  routes to a gateway on a private address needs the provider to permit it.
- **A host trust** pins a certificate and opens no address. A trust probe of a
  refused address fails with the refusal.
- **The allow list.** An IP or CIDR entry does not permit a private address.

### 4. What a sandbox sees

A refused HTTP request is answered 403 and audited once as blocked, an upgrade
and a passthrough `CONNECT` included. Passthrough today answers a refused
loopback address with 502 and records a failed tunnel, so that changes too. A
refused SOCKS connect fails. The message names the destination and says whether
the provider's setting could permit it.

## Alternatives rejected

- **A list for each sandbox or client.** The dialer would have to know the
  client, and one transport serves them all, so a connection opened under one
  sandbox's permission would carry another's request. A transport per distinct
  permission would fix that, but nothing yet needs two sandboxes of a pool to
  differ.
- **Let an IP or CIDR allow-list entry permit the range.** It is the list for
  each client under another name, and a sandbox with no allow list would have
  no way to permit anything.
- **A field on the pool instead of the provider.** It would need its own API,
  CLI, console, copy, and database changes. The proxy's other settings are
  provider settings, and two providers give two lists.
- **Permit every private range on existing provider instances at upgrade**, as
  [26-10-29-481](26-10-29-481-a-machine-sandbox-and-its-pool-reach-each-other-at-their-private-urls-over-tls-the-pools-ca-issues.md)
  §3 kept existing pools on plain HTTP. The pools that exist are the exposed
  ones, so the default would protect none of them.
- **Exempt gateway upstreams and trusted hosts**, since a person configured
  them. Both are configured for some sandboxes, and the connection pool would
  hand their address to the others unless each had a transport and a rule of
  its own. One list is also the one place an operator reads to see which
  private addresses sandboxes can reach.
- **Refuse only metadata addresses.** It leaves the pool's networks and the
  hosts around the pool reachable, and the list of metadata addresses differs
  by cloud.
- **Refuse every IANA special-purpose range.** Some VPN and DNS tools answer
  public names with addresses in `198.18.0.0/15`.
- **Block these ranges with the pool's firewall.** The pool's agent, builder,
  and upstream proxy need addresses a sandbox must not reach, and a firewall
  drop cannot answer the request or write its audit row.

## Deferred

- **Destinations behind an upstream proxy.** A pool with an upstream proxy
  sends names to it to resolve, and this check never sees their addresses.
  Refusing only IP literals before the hop would be passed by any name. Such a
  pool's private destinations are the upstream proxy's to refuse. A pool nested
  in a discobox is covered, because the outer pool's proxy checks them. Revisit
  if a pool with a corporate upstream proxy needs discobox to hold the line.
- **What a build reaches without the proxy.** A sandbox's build can still reach
  every address this ADR refuses, and the proxy records none of it:
  - A `RUN` step that ignores the injected proxy variables leaves over the
    builder's own network, as
    [26-10-27-767](26-10-27-767-a-machine-pool-runs-what-every-pool-runs.md)
    states. Revisit when a build step's network is held to the proxy.
  - `buildkitd` fetches `ADD <url>`, a Git context, and a `FROM` image itself,
    over the pool's own route. Revisit when its fetches go through the proxy,
    or a source policy limits them.

  Closing these changes how builds reach the network, which is a separate
  decision from what the proxy dials.
- **A list per pool or per sandbox.** Revisit when pools of one provider, or
  sandboxes of one pool, need different lists.

## Open, for implementation

- How the pool agent tells the proxy which networks the pool shares with its
  sandboxes, on each runtime (§1).
- How the upstream hop's exemption is told apart from a client's destination at
  the same address (§3).
- Whether a refused SOCKS connect's audit row says it was blocked.
- The wording of the refusal, and whether it names the resolved address to the
  sandbox. The audit row names it.
- The setting's label and console presentation.

## Consequences

- This closes the proxy's path only. A sandbox's build can still reach private
  and metadata addresses (Deferred), so the release note must not say that
  sandboxes cannot.
- A sandbox that reaches a service on a private address stops reaching it
  until the provider permits its range. That includes a model server or a
  registry on a local network, a gateway or an approved host on a private
  address, and a service on the computer that runs a local Docker pool. The
  release note says so, and the public docs name the setting.
- Anyone who can update a provider can permit a range, link-local included. It
  is an ordinary provider setting, not an operator-only one.
- A pool whose agent bundle predates this change keeps dialing private
  addresses.
- `proxy/DESIGN.md` and `proxy/REVIEW.md` state the new rule, and
  `server/providers/DESIGN.md` the setting, in the change that implements it.
