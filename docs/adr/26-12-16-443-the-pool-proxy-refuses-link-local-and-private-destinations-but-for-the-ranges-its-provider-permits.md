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
    §9, the pool engine's calls to its driver through the proxy, and §3, which
    holds a provider's private endpoint to the server operator's list because
    any project member may write a provider. §2 follows it.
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
- multicast (`224.0.0.0/4`, `ff00::/8`) and the limited broadcast address
  (`255.255.255.255`), which a SOCKS UDP datagram could otherwise send to every
  host on a link;
- every address on a network that the proxy's network namespace is directly on:
  the whole prefix of each address of each of its interfaces, the address itself
  included, and the destination of each route that names no gateway. A default
  route, or half of one (a prefix of length 0 or 1), is not counted, because a
  tunnel installs those with no gateway and they would refuse every address;
- every address the pool dials one of its sandboxes at directly, on a path of
  their own. The pool agent publishes them to the proxy with the rest of its
  runtime policy. An edge's address is not one: other hosts share it, and the
  edge and the sandbox agent authenticate what reaches a sandbox through it.

The connected rule covers the pool container's own addresses and, on a Docker
network, every peer sandbox. It also covers what else is on the pool's networks,
such as other projects' pool containers on Docker's default bridge, and that
bridge's gateway, which is the Docker host. A permitted range is often wide, and
without this rule a pool that permits `172.16.0.0/12` to reach a service on a
company network would open all of those. A sandbox reaches its pool's services
at the pool hosts, and reaches no peer through its proxy. This says nothing
about traffic that skips the proxy. An IPv6 interface is on `fe80::/64`, so no
setting opens that part of link-local.

The sandbox rule is for a pool box with a `/32` address or a point-to-point
link, which reaches its neighbors through a route that no prefix of its own
shows. A neighbor there that is not one of the pool's sandboxes is judged by the
permitted list like any other host.

The proxy reads prefixes and routes from its own namespace, as they are when it
opens the connection, so nothing has to tell it which networks exist. A proxy
that cannot read them refuses the connection. It goes on serving the pool's DNS
and credentials.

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
- **The server's operator caps it.** Any project member may write a provider,
  and a permitted range can hold the server host's own metadata service. So a
  server setting, empty by default, lists the prefixes that providers may
  permit. A write is refused if a prefix it sets is not inside one of them.
  The server checks again when it places a pool, and leaves out a prefix the
  operator's list no longer covers.
- The pool gets it as `DISCOBOX_PROXY_PERMITTED_DESTINATIONS`. The agent writes
  it into `proxy.env`, where the proxy's unit takes its environment from.
- Saving the provider's config marks its pools for reconcile, and a removed
  range stays open until that reconcile has applied it. A Docker driver
  recreates the pool's container, and a machine pool is provisioned again in its
  running box. An unset field serializes away, so the upgrade itself changes no
  provider's configuration revision.
- The proxy takes it as `proxy.Config.PermittedDestinations`, a startup
  setting. A value the proxy cannot parse stops it from starting, as a bad
  audit setting does.

A listed range permits the address. It admits no host: the allow list still
decides what a restricted sandbox may name.

`AllowLoopbackDestinations` stays a setting for tests. It turns off the
loopback and directly-connected refusals, so an upstream served on the test host
is reachable. A test with an upstream on another private address lists it.

### 3. What is exempt

- **The upstream proxy's hop.** The exemption covers the proxy's own dial of
  its next hop. A client's destination that spells the same address is not
  exempt, over SOCKS included.
- **The pool engine** (`EngineClientID`), for the hosts its driver declares it
  sends its key to, and no others. Its calls are the pool's own, and no sandbox
  holds its certificate. It may reach a range that is not permitted, and a
  network the proxy is on, which the engine can already dial without the proxy.
  Loopback, the proxy's own addresses, multicast, and broadcast stay refused.
  **The proxy gives the engine a dialer and transports of its own on every
  path:** plain HTTP, h2c, upgrade, and pinned trust. None of its connections
  enters a pool that a sandbox's request can take from. Today it has none: its
  requests share the sandboxes' transports. The rule in `proxy/REVIEW.md` that
  every dial goes through `destinationDialer` changes to say so.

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
  them. A gateway is configured for some sandboxes, and the connection pool
  would hand its address to the others unless it had a transport of its own. A
  host trust already has one, but the person approved a certificate, not an
  address. One list is also the one place to read which private addresses
  sandboxes can reach.
- **Let any project member permit a range**, as an ordinary provider setting.
  Members can already run commands as root on pool hosts from the pool console
  (`server/DESIGN.md`, Pool Host Console). That waits on an administrative role,
  and a setting that configs come to rely on is hard to tighten afterwards.
- **Require the operator only for link-local.** Private ranges hold metadata
  services, control planes, and databases too.
- **A server setting alone, with no provider field.** The issue asks for a pool
  setting, and an operator's one list would open a range to every project.
- **Refuse only the networks shared with sandboxes.** The proxy would have to be
  told which those are, and a failure to learn them would have to stop it or
  leave peers open. Other containers on the pool's other networks would stay
  reachable.
- **Rely on the connected networks alone**, without the sandbox addresses. A
  routed peer would be open to any pool whose permitted range overlaps it.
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
- **A service on a network the pool's box is on.** No setting opens it. On a
  machine pool, that includes a service on the machine's own subnet. Revisit
  when a pool needs one, as an exception the operator grants by address.
- **A list per pool or per sandbox.** Revisit when pools of one provider, or
  sandboxes of one pool, need different lists.

## Open, for implementation

- How the proxy reads its prefixes and routes, and whether it caches them (§1).
- How each runtime has a sandbox's address published before anything in the
  sandbox can serve, and whether a runtime resolves a name to publish it (§1).
- How the upstream hop's exemption is told apart from a client's destination at
  the same address (§3).
- Whether a refused SOCKS connect's audit row says it was blocked.
- The wording of the refusal, and whether it names the resolved address to the
  sandbox. The audit row names it.
- The server setting's name, and the setting's label and console presentation.

## Consequences

- This closes the proxy's path only. A sandbox's build can still reach private
  and metadata addresses (Deferred), so the release note must not say that
  sandboxes cannot.
- A sandbox that reaches a service on a private address stops reaching it
  until the operator allows its range and the provider permits it. That includes
  a model server or a registry on a local network, and a gateway or an approved
  host on a private address. The release note says so, and the public docs name
  both settings.
- A service on the computer that runs a local Docker pool is reached by an
  address off the pool box's networks, such as the host's LAN address or Docker
  Desktop's `host.docker.internal`, never by the bridge's gateway.
- The dev-pool recipes in which a box reaches the outer box at `172.17.0.1`
  (`.agents/skills/verify-recipes/SKILL.md`) stop working where the inner proxy
  dials it. The implementing change moves them to an address of the outer box
  that is off the inner pool's networks, and has the recipe set both lists.
  `task dev` sets neither.
- A person running their own server sets a range in two places, the server's
  setting and the provider's.
- A pool whose agent bundle predates this change keeps dialing private
  addresses.
- `proxy/DESIGN.md` and `proxy/REVIEW.md` state the new rule, and
  `server/providers/DESIGN.md` the setting, in the change that implements it.
