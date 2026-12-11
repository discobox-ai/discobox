# 26-12-10-771 — Daytona alone is fenced at its edge with DNS open and its account's marks in the guest, and carries Authorization in a header of discobox's own

- **Status**: Accepted. Narrows
  [26-11-16-619](26-11-16-619-a-pool-on-a-driver-with-no-networks-fences-each-sandbox-at-the-providers-edge-and-starts-systemd-in-the-guest.md)
  §1 for the daytona driver alone (its implementation has shipped, so this
  narrows it for one driver and changes nothing of it for any other):
  - "How each is known": "discobox decides from what disco-vm reports,
    never from a driver's name". The daytona exception below is taken by the
    driver's registered name.
  - guarantee 2's "No resolver answers the guest". A daytona sandbox keeps
    Daytona's resolver (§1).
  - guarantee 4, "Nothing of the provider's account in the guest". A
    daytona guest keeps `DAYTONA_SANDBOX_ID` and Daytona's daemon (§1).
  - The rest of 619 §1 (guarantees 1 and 3, the allow-list naming the pool's
    host alone, as [26-11-28-634](26-11-28-634-an-edge-fenced-sandbox-also-reaches-its-providers-mount-hosts-while-its-data-disk-is-mounted.md)
    narrowed it), and every guarantee for every other driver, stand.
- **Date**: 2026-12-10
- Accepted by the owner on the Dec 8, 2026 call, which accepted both
  workarounds below as #2353 carries them, and in writing on 2026-12-10
  ("take over 2353, accept the points he mentions that I accepted on the
  dec 8 call"), recorded on
  [#2362](https://github.com/discobox-ai/discobox/issues/2362#issuecomment-7632418695);
  recorded here with #2381, the PR that closes #2362.
- **Issue**: #2362 (taking over #2353); part of #2331.
- **Relates to**:
  - disco-vm ADR 26-12-01-532 (a pool has one host and its members, and the
    driver holds the boundary between them) and discobox
    [26-11-24-077](26-11-24-077-disco-vm-holds-a-pool-discobox-asks-for-its-host-and-members-and-the-driver-fences-them.md)
    and
    [26-12-07-232](26-12-07-232-discobox-drives-disco-vm-through-an-interface-of-its-own-and-sees-nothing-of-how-a-pool-is-isolated-or-authenticated.md)
    (both Proposed): the supported route that ends this exception.
  - disco-vm ADR 26-12-03-271 (a Daytona VM is a v2 Linux sandbox running
    systemd, as archil does) and its `docs/drivers/daytona.md`.
  - [26-10-29-481](26-10-29-481-a-machine-sandbox-and-its-pool-reach-each-other-at-their-private-urls-over-tls-the-pools-ca-issues.md)
    §3's edge row: the agent behind an edge checks the pool's token.

## Context

disco-vm's daytona driver (discobox-ai/vm#288) passes disco-vm's
conformance suite on Daytona. What it reports, at the pin `05bd4c1`:

- **No networks**, an egress allow-list (`EgressAllow`) and a credentialed
  pool URL (Daytona's private preview URL, which answers only a token in
  `X-Daytona-Preview-Token`).
- **No close-dns.** Daytona's resolver answers an allowed name, and Daytona
  connects to nothing by name for the guest, so a fence that closes DNS
  would cut its allowed names off too. A name not allowed went unresolved
  (Dec 5, 2026).
- **`BareNever`.** The guest holds `DAYTONA_SANDBOX_ID` and Daytona's
  daemon (its toolbox), and nothing was checked that it holds no
  credential, so the driver claims nothing.

So 619 §1's rule refuses it: it is neither stripped nor DNS-closed.

Daytona's preview proxy also drops a request's `Authorization` header,
whatever its scheme, before the guest sees it, and passes other headers on
(checked by #2353's author, Dec 7, 2026). Every discobox token a pool agent
or a sandbox agent reads is a bearer in `Authorization`, so through that
edge none arrives.

The owner accepted both on the Dec 8, 2026 call, as workarounds until pools
reach their host only through members and `Reach`, so that discobox runs on
Daytona now (#2331's signed-URL work and the daily live run wait on it).

## Decision

### 1. The daytona driver, by name, carries a pool at its edge without close-dns and without Bare

`sandboxruntime.PoolFencing` takes a driver registered as `daytona` at its
provider's edge when it reports no networks, an egress allow-list and a
credentialed URL, and returns a fence that leaves DNS open. Its sandboxes'
allow-list still names the pool's host alone. The machine is not asked to
strip anything, as it can't.

- **One rule.** `PoolFencing` returns the whole fence, its way and whether
  it closes DNS. The pool agent's hop and the machine runtime read it, and
  decide nothing about DNS of their own. The capability rule decides first:
  the name is asked only where it refuses, so a daytona that one day
  reports close-dns and a Bare guest is held to them.
- **By name, and only this name.** Any other driver with the same
  capabilities, archil before its fence closed DNS included, is still
  refused. A driver joins this exception only by an ADR that supersedes
  this one.
- **What it costs.** A daytona sandbox's root can read the sandbox's
  Daytona ID and talk to Daytona's daemon in its guest, and can resolve
  names through Daytona's resolver. Its connections still go only to the
  pool's host (Daytona's egress filter).

### 2. Through daytona's edge, Authorization is carried in `X-Discobox-Authorization`

A client that reaches a pool agent or a sandbox agent through daytona's
edge (the server's edge client, the pool agent's transport to a sandbox's
agent) also sends its `Authorization` in `X-Discobox-Authorization`
(`pkg/edgeauth`). It does so only for the driver named `daytona`, and only
to the endpoint's own scheme and host.

- **Restored at the front, then removed.** The pool agent's `Front`, and the
  sandbox agent first of its router's middleware, restore `Authorization`
  from the header when none arrived, and remove the header in every case
  before any route runs. An `Authorization` that arrived wins. So nothing behind the
  front, the sandbox proxy included, sees or forwards the copy.
- **Never an edge credential.** `sandboxconfig.ValidateEdgeCredential`
  refuses the header's name, and the pool proxy's audit redacts any header
  named `*-authorization`.

## Alternatives rejected

- **Wait for the supported route** (disco-vm 532's members and `Reach`,
  discobox 077 and 232, all Proposed or unbuilt for daytona). Correct, but
  daytona would carry no pool until then, and #2331 and the live run wait
  on it. The owner chose the workaround now.
- **Decide from a capability disco-vm reports** (say, an "edge fence with DNS
  open" flag) instead of the driver's name. Any driver that reports it would
  get the same exception without an ADR of its own. The exception is the
  owner's for one provider whose guest was looked at; a name keeps it there.
- **Close DNS on daytona anyway.** Daytona connects only to names it
  resolves for the guest, so its allowed host would be unreachable and the
  pool would carry nothing.
- **Carry the token in Daytona's own preview-token header, or in the URL.**
  The preview token is Daytona's edge credential, consumed by its edge.
  A token in the URL is logged wherever a URL is. A header of discobox's
  own, restored and removed at the front, keeps every agent reading one
  `Authorization` as today.
- **Send the copy on every driver.** It would put the control plane's token
  in a second header through edges that never needed it.

## Deferred: when this is removed

Remove §1 and §2 together, by superseding this ADR, once either holds:

- pools reach their host only through members and `Reach` (disco-vm 532,
  discobox 077 or its successor), so no sandbox's fence is decided in
  discobox; or
- disco-vm's daytona driver reports close-dns and a Bare guest, and
  Daytona's edge passes `Authorization` on.

## Open, to check on Daytona

None of these changes the code unless it finds something the owner's
acceptance didn't cover:

- Whether Daytona's edge removes `X-Daytona-Preview-Token` before the guest.
  A guest that reads it holds its own URL's credential.
- That the edge passes `X-Discobox-Authorization` through (#2353's author
  saw it on Dec 7, 2026).
- What Daytona's resolver does with a name that isn't allowed: whether the
  query leaves Daytona, which would be a DNS channel out.
- Per #2353's author, Daytona's egress filter terminates TLS with a CA every
  sandbox trusts, so Daytona can read a daytona sandbox's TLS traffic.
- What Daytona's filter admits a connection to the pool's host by. A
  sandbox's bridges dial the address the pool resolved its host to, as on
  every edge (`proxy.edge`), not the name; a daytona box reached its pool so
  in #2353's live run (Dec 10, 2026).

## Consequences

- **pool-agent:** `PoolFencing` returns a `Fence`; the hop's egress and the
  machine runtime's check read its `CloseDNS`. `Front` restores and removes
  the carried header.
- **server:** the edge client carries `Authorization` for daytona.
- **sandbox-agent:** restores and removes the carried header, first of its
  router's middleware.
- **Docs:** the edge fence's design and review notes name daytona as the one
  exception, citing this ADR.
