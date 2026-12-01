# 26-12-01-178 — A sandbox reaches no peer: each Docker sandbox gets a network shared only with its pool, and the pool's proxy refuses its sandboxes

- **Status**: Proposed
- **Date**: 2026-12-01
- **Issue**: #1840
- **Relates to**:
  - [26-11-11-963](26-11-11-963-one-vm-provider-type-every-pool-runs-a-linux-pool-agent-in-a-machine-its-driver-makes.md)
    §5 (a machine pool isolates each sandbox "on a network it shares only
    with its pool machine", or gives it no network device) and §6 (a pool
    machine's network is fenced first). §2 below applies the same rule to
    Docker pools.
  - [26-11-16-619](26-11-16-619-a-pool-on-a-driver-with-no-networks-fences-each-sandbox-at-the-providers-edge-and-starts-systemd-in-the-guest.md)
    §1.1 ("No peer network") and
    [26-11-28-634](26-11-28-634-an-edge-fenced-sandbox-also-reaches-its-providers-mount-hosts-while-its-data-disk-is-mounted.md)
    §1 (archil's mount hosts). Both stand.
  - [26-11-24-077](26-11-24-077-disco-vm-holds-a-pool-discobox-asks-for-its-host-and-members-and-the-driver-fences-them.md)
    (Proposed) §2.2 and §2.4 ("A member reaches its host and nothing else",
    "A member reaches no other member") for disco-vm pools. §1 below states
    the same rule for every pool.
  - [26-10-15-760](26-10-15-760-nested-docker-containers-resolve-through-the-sandboxs-stub.md)
    and [0148](0148-a-sandbox-resolves-names-through-its-pool-over-mtls.md):
    the DNS stub's `DROP` on `eth+`, written because "a neighbor could
    route". It stays as a second guard.
  - [26-10-29-160](26-10-29-160-a-sandbox-reaches-its-pools-build-registry-at-a-host-its-pool-proxy-answers.md)
    §3 (the proxy refuses its own loopback). §4 below extends that refusal.

## Context

A Docker pool puts every sandbox on one bridge, and nothing stops traffic
between them. "Docker pool" here means every backend of
`dockerworker.Engine`: local Docker, WSL (`wslc`), libkrun, vz, DigitalOcean
and exec. libkrun and vz run their sandboxes as containers of the pool VM's
daemon, through the same engine.

- `ensureSandboxNetwork` (`server/providers/dockerworker/engine.go:1490`)
  creates one network per pool, `discobox-sbnet-<pool>`. It is an
  `Internal` bridge with Docker's default `enable_icc`, which is on.
- The pool's container joins it under the alias `discobox-pool-proxy`
  (`engine.go:1213`).
- `boxConfig` (`pool-agent/sandboxruntime/runtime.go:943`) attaches every
  sandbox container to that network and nothing else. A snapshot build's
  container is described by the same function, so builds are on it too.
- The pool reaches a sandbox at its address on that network
  (`containerDialer`, `runtime.go:2866`). That covers the sandbox agent's
  port and every port the box forwards.
- `NO_PROXY` names `%LOCAL_SUBNETS%` (`pool-agent/proxyagent/proxyagent.go:798`),
  so traffic to a neighbouring box skips the egress proxy, its policy and
  its audit.
- The proxy's `destinationDialer` (`proxy/dial.go`) refuses only its own
  loopback and unspecified addresses. A sandbox can therefore also ask the
  proxy to connect to a neighbour, or to the pool container's own address
  on the bridge. The report saw both paths work.

What that exposes:

- Any service a box binds to `0.0.0.0` is reachable from every other box on
  the pool. That includes a dev server, a database or a debug endpoint,
  often unauthenticated on the assumption that only its box can reach it.
- Every box is root in a privileged container, so it can also act at L2 on
  that segment: ARP for the pool's address, or answer for a neighbour's.
- A pool belongs to one project, but several people can share it
  (`cli/REVIEW.md` already counts the shared cache volume as a channel to
  "another person's box").

Machine pools already hold the line the Docker pools miss. On boxd, a
sandbox is isolated on the pool's network, and boxd peers an isolated
machine only with machines that are not (963 §5). On archil, a sandbox has
no network, and its egress is fenced to the pool's host (619 §1). No ADR or
`DESIGN.md` says whether boxes on a Docker pool may reach each other. The
shared bridge has no decision behind it; it is how the first Docker pool
was built.

The owner decided on 2026-12-01 (#1840):

> Sandboxes should have no peer to peer networking. The egress of a sandbox
> should be lock to the pool proxy only and then the proxy decides from there
> what is allowed out. This means that sandboxes should not be able to
> communicate with peers or really anything on a L2/L3 perspective except
> talking to the pool proxy.

## Decision

### 1. The rule, for every pool

A sandbox reaches its pool and nothing else, at L2 or L3, on every pool
type:

1. **No peer.** A sandbox shares no network segment with another sandbox,
   of its pool or any other. No address of another sandbox is routable
   from it.
2. **Its pool's endpoint alone.** The only address it reaches is its
   pool's: the endpoint its bridges dial as `discobox-pool-proxy`, or the
   pool's URL through an edge. Everything else it reaches goes through the
   pool's proxy, and the proxy decides (§4).
3. **Held outside the sandbox.** Each of these is held where the sandbox's
   root cannot loosen it: by the daemon, the host or the pool's own
   network namespace, never by rules inside the sandbox.
4. **The pool reaches the sandbox.** The pool may dial any port of its own
   sandboxes, as today, for the agent and for forwarded ports. A sandbox
   never dials another sandbox through the pool.

How each pool type meets it:

| pool type | how it holds the rule |
| --- | --- |
| Docker (local, WSL, libkrun, vz, DigitalOcean, exec) | a network per sandbox, shared only with the pool's container (§§2–3); **new** |
| boxd | isolated on the pool's network (963 §5); unchanged |
| archil | no network, egress fenced at the edge (619 §1, 634 §1); unchanged |
| a held driver (none reaches a pool yet) | no network device and one peer forward (963 §5); unchanged |

634's mount hosts are archil's storage path for the sandbox's own disk. They
are not a peer and are not changed by this ADR.

### 2. A Docker sandbox gets a network of its own

Each sandbox container, and each snapshot build container, is attached to
one network of its own and nothing else. The network is shared with the
pool's container alone.

- **Who makes it.** The pool agent, which already creates the container
  through the daemon's socket, creates the network before the container,
  in `sandboxruntime`. It connects the pool's own container to it under
  the alias `discobox-pool-proxy`, so the name a sandbox's bridges dial
  resolves on every network, to the pool's address there.
- **What it is.** An `Internal` bridge, labelled with the pool and the
  sandbox, IPv4 only as today, with an explicit subnet: the smallest that
  holds the pool's address, the sandbox's and whatever address the daemon
  keeps for itself.
- **Explicit subnets, never Docker's default pools.** The daemon's default
  address pools hold about thirty networks, so a pool past thirty boxes
  would fail to create one. The subnets are carved from a range discobox
  names. The daemon refuses a subnet that overlaps one it already has, and
  that refusal is what moves allocation on, so pools that share a daemon
  (local Docker) never need to coordinate.
- **Its life is the sandbox's.** Deleting the sandbox removes its network.
  Removing the pool removes every network labelled with the pool, as
  `removeSandboxNetwork` does today for the shared one.
- **What stays.** The pool still dials a sandbox at its address
  (`containerDialer`), which is now the address on the sandbox's own
  network. The DNS stub's `DROP` on `eth+` stays, and so does `NO_PROXY`'s
  subnet token, which now names only networks the sandbox itself has.
- **The daemon's host is not a peer either.** An internal bridge gives the
  host an address on it, the network's gateway. A sandbox must not reach
  the host there (§1.2). The network is made so that the host holds no
  address on it, or answers nothing there, and that is checked when the
  network is created.

### 3. The pool's container is fenced on its sandbox side

The pool's container now sits on every sandbox's network, so it is the one
place two sandboxes meet. Before the pool creates its first sandbox, its
network namespace holds two rules, loaded and read back:

- **It forwards nothing between its interfaces.** A sandbox that routes to
  another sandbox's subnet through the pool's address gets nothing back.
  That is held by a rule, not by trusting `ip_forward`, since what the
  pool runs (BuildKit's networking among it) may turn forwarding on.
- **It admits from a sandbox network only the ports a sandbox's endpoints
  name.** Those are the proxy, credentials, DNS, the build mediator and the
  other endpoints of `PoolEndpoints`. The pool agent's own API and any
  other listener in the pool's container are not reachable from a sandbox.

This is 963 §6's "fenced first" for the Docker pool's container. It is
carried by the pool's provisioning (`poolruntime.ProvisionBox`), as that step
is on a pool machine.

### 4. The pool's proxy refuses its own sandboxes

The proxy refuses a connection whose resolved address is on any network the
pool shares with its sandboxes, as it refuses its own loopback (160 §3):

- It decides on the address it dials, after resolution, in
  `destinationDialer`, so a name that resolves to a sandbox is refused as
  surely as the literal.
- It is not a policy setting. No allow-list lets a sandbox reach a peer
  through its proxy.
- The refusal also covers the pool's own address on those networks, so the
  proxy is never a way around §3.

On a Docker pool, those networks are the range of §2. On boxd, they are
the pool's network, as the pool machine sees it on its own interface. On
archil, no sandbox has an address a proxy could dial.

### 5. Pools that exist converge in place

Durable pools are upgraded, never recreated. When a pool agent with this
change starts, it converges each of its sandboxes. For each sandbox container
still on the shared `discobox-sbnet-<pool>`:

1. create its own network and connect the pool's container;
2. connect the sandbox to it;
3. disconnect the sandbox from the shared network.

Docker connects and disconnects a running container, so no box is stopped.
Its open connections to the pool drop and its bridges redial. The shared
network is removed once nothing but the pool's container is on it. The pool
container's fence (§3) is loaded before step 1.

### 6. What this does not change

- **Channels above the network.** Pool services that sandboxes share keep
  their own rules and designs. That covers the shared `~/.cache` volume,
  the build cache through the mediator and the pool's registry. This ADR
  is about L2 and L3.
- **A box reaching another box on purpose.** It goes through the control
  plane's API and its permissions, as a parent reaching its children does
  today. Nothing in discobox depends on boxes reaching each other directly.
- **Privileged sandboxes.** A sandbox that escapes its container is outside
  any network rule here; that is #1781's question.

## Alternatives rejected

- **A pool is one trust domain; document it and keep the shared bridge.**
  The owner ruled it out. It would also leave Docker pools below boxd and
  archil, and against 963 §5's rule for every other pool.
- **Keep the shared bridge, turn `enable_icc` off, and allow only the
  pool's address.**
  - With ICC off, Docker also cuts every sandbox off from the pool's
    container. Allowing the pool back needs rules in the daemon host's
    firewall. That host is the user's own machine on local Docker, which
    discobox does not own.
  - It filters only IP. The segment stays shared at L2, so a privileged
    sandbox can still ARP for the pool's address and take its neighbours'
    traffic. mTLS keeps that from reading anything, but it is still a peer
    at L2, which the owner's rule excludes.
  - ICC off between containers on a bridge works only where bridged traffic
    passes iptables (`br_netfilter`), which not every backend's kernel
    guarantees.
- **No network at all (`--network none`), reaching the pool through a Unix
  socket on a shared mount.** This is the held driver's form (963 §5), and
  as isolating. But every path between pool and sandbox would move off TCP:
  the agent's dial, every forwarded port, the proxy, DNS, credentials, the
  mediator, the registry and Git. Docker's embedded resolver would go too.
  §2 gives the same guarantee and keeps the direct path the pool already
  speaks. Revisit if a backend cannot make a network per sandbox.
- **Fencing in the sandbox** (its own nftables). Its root can flush them
  (§1.3).
- **Docker's default address pools for the networks.** They run out at
  about thirty networks per daemon (§2).

## Deferred

- **A policy that lets one box reach a named peer directly** (a database box
  serving a team's other boxes, say). Nothing asks for it, and the API path
  covers coordination. Revisit when a feature needs a direct path. It would
  be a grant the proxy enforces, never a shared network.

## Open, for implementation

- **The range the subnets come from.** It must be one that a user's LAN or
  VPN is unlikely to hold, since an internal bridge still puts a route on
  the daemon's host. Whether it is configurable on the provider is open,
  and so is the prefix length: §2's rule, at the daemon's own reservation.
- **How the host holds no address on a sandbox's network** (§2), and on
  which daemons that is possible. Confirm on each backend whether a sandbox
  can reach the host at today's gateway address. If a backend's daemon
  cannot drop the gateway, that backend states how it closes it instead.
- **The pool container's rules** (§3): nftables in its namespace, as on a
  pool machine. Where the endpoint port list is read from, so a new
  endpoint cannot be added without its port.
- **How the boxd proxy learns its pool network's prefix** (§4): from its
  own interface, or from what disco-vm reports.
- **Whether migration (§5) needs anything from the sandbox's side**,
  beyond its bridges redialling: a sandbox's `%LOCAL_SUBNETS%` is
  substituted when its env is written and names the old subnet until then.

## Consequences

- **Code:**
  - `ensureSandboxNetwork` and `removeSandboxNetwork` stop making one
    network per pool. The engine no longer connects the pool's container
    to a network at create.
  - `sandboxruntime` makes, connects and removes one network per sandbox
    and per build, and converges old sandboxes at start (§5).
  - The pool's provisioning loads and reads back the fence of §3.
  - `proxy`'s `destinationDialer` refuses its sandboxes' networks (§4).
- **Docs:**
  - `server/providers/DESIGN.md` and `pool-agent/DESIGN.md` state the rule
    of §1 and the network per sandbox. Their "every sandbox of a pool
    shares one internal bridge" goes.
  - `sandbox-agent/DESIGN.md` and `sandbox-agent/REVIEW.md` reword the DNS
    stub's reason: the `DROP` guards against the pool's container, no
    longer against a neighbour.
  - `proxy/DESIGN.md` names the new refusal.
- **Cost:** one bridge per sandbox on the daemon's host, and one interface
  per sandbox in the pool's container. A daemon with hundreds of boxes
  holds hundreds of bridges.
- **Tests:** a Bats test that two boxes on one Docker pool cannot reach
  each other, directly or through the proxy, and cannot reach the pool
  agent's API, while each still reaches its pool and its egress.
