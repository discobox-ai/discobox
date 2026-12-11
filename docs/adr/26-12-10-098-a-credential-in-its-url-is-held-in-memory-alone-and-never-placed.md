# 26-12-10-098 — A credential in its URL is held in memory alone, and never placed

- **Status**: Accepted with #2342 (narrows
  [26-11-16-619](26-11-16-619-a-pool-on-a-driver-with-no-networks-fences-each-sandbox-at-the-providers-edge-and-starts-systemd-in-the-guest.md)
  §2: its credential "sent in the header the driver names" is sent there, or
  not at all where the token is in the URL; the rest of §2 stands)
- **Date**: 2026-12-10
- **Issue**: [#2331](https://github.com/discobox-ai/discobox/issues/2331)
- **Relates to**:
  - disco-vm ADR 26-12-04-945: an empty `Credential.Header` means the token
    is part of every URL it came with.
  - [26-12-01-339](26-12-01-339-a-pool-probes-its-edge-with-its-sandboxes-credential-and-a-refusal-is-renewed-and-shown.md):
    the sandboxes' credential's probe and renewal, unchanged.
  - disco-vm ADR 26-12-01-532: a pool's host and members, each member's
    `Reach` given by the driver, which discobox has not yet taken.

## Context

disco-vm ADR 26-12-04-945 lets a driver give a URL credential: an empty
`Header`, the token in the URL itself (Daytona's signed preview URLs,
`https://{port}-{token}.{domain}`, an hour long). discobox refuses one
everywhere, as of `45c7c00cb`:

- **The server's own** (`server/providers/discovm/pooledge.go`):
  `heldCredential` checks the header's name, so the pool machine's URL is
  refused; and `edgeCredential.RoundTrip` sets a header with no name.
- **The pool agent's, for its sandboxes' machines**
  (`pool-agent/sandboxruntime`, `urlDialer`): the same check.
- **The sandboxes' shared one**: placed beside the bootstrap
  (`bundle.SandboxEdgeCredentialFile`), handed to each sandbox in
  `proxy.edge` (`RuntimeEdge`), sent by the bridge. The file and the
  document carry `header`, `token` and `expires`: no URL, since a sandbox
  tunnels to the fixed pool URL its bootstrap names.

A URL credential's URL is the secret, and it changes with every token. Two
of these holders keep a credential only in memory, from the URL the driver
gave with it. The others keep or hand on a URL that is not the credential's:
the pool's bootstrap holds its `IngressURL` and `PoolURL` (in the placement's
fingerprint, read once at start, and compared to tell an edge), and the
sandboxes derive from `PoolURL` their tunnel's URL and their fence's one
allowed host. A token in that URL would be written to the machine's disk,
restart the pool at each renewal, and leave every sandbox's fence allowing a
host that is gone within the hour.

No driver discobox links gives one yet. Daytona, the first that will
(discobox-ai/vm#313), is not linked, and its pool path waits on disco-vm's
members (26-12-01-532, #2163), whose `Reach` hands each member its own URL,
address and credential from the driver. That is where a sandbox's side of
a URL credential belongs.

## Decision

1. **A credential is checked as disco-vm checks it.** One check,
   `sandboxconfig.ValidateEdgeCredential(header, token, urls...)`, which
   every holder already calls: a header credential as before; with no
   header, a token that every URL it came with holds, and at least one URL
   to hold it. Its errors hold neither the token nor a URL. Called with no
   URL, as for a credential read from a file or a document, a URL credential
   is refused: those carry none. It is discobox's own, not disco-vm's
   `Credential.Check`: the sandbox side is in the root module, which does
   not import disco-vm, and the disco-vm discobox pins predates
   26-12-04-945 (below, Alternatives).

2. **A holder in memory sends no header, and keeps the URL to itself.** The
   server's client to its pool's agent, and the pool agent's to its
   sandboxes' machines, take a URL credential:
   - its requests go to the URL as the driver gave it (host, path prefix and
     query), with nothing added;
   - the server hands its callers a stand-in origin for the machine
     (`https://pool-machine.invalid`) in place of the URL, and its
     client's transport alone puts the URL in (`wire.ToEdgeURL`), so an
     error (`net/url`'s includes the URL) or a log line names the stand-in,
     never the token;
   - an error the transport or the dial returns has the URL's host, and the
     token wherever else it is, replaced in its text (`wire.HideEdgeURL`):
     `net` and `net/http` build errors that name the host they dialed (a
     failed lookup, a certificate for another name), and a signed URL's
     host holds the token; the error underneath stays in its chain;
   - a 401 or a 403 the agent did not mark, or the URL's host no longer
     resolving, is the edge refusing it: a signed URL's edge answers
     either, and a revoked token in a hostname names no host (26-12-04-945
     §4);
   - it is renewed as a header credential is: at half its life, on a
     refusal, and on repair.

3. **A URL credential is never placed.** Where the server would place one
   (the pool's bootstrap's `IngressURL` and `PoolURL`, the sandboxes'
   credential file), it refuses the placement, naming why, and keeps no
   part of the URL. A pool on such a driver fails closed at placement, as it
   would today, but with an error that says what is missing rather than an
   invalid header name.

4. **Deferred: a URL credential for the pool's sandboxes.** Revisit when
   discobox takes disco-vm's members (26-12-01-532): there each member's
   `Reach` carries its URL with its credential, so the sandbox's tunnel URL,
   its fence and its credential come from the driver together, and are
   renewed together.

## Alternatives rejected

- **A URL field in the sandboxes' credential file and `RuntimeEdge`**, the
  bridge tunnelling to it in place of the bootstrap's pool URL. It is the
  triage's suggestion and would carry the credential, but not the rest: the
  fence's allowed host is fixed at a sandbox machine's create, the agent
  resolves and probes the bootstrap's host, and the bootstrap's `PoolURL`
  itself would hold a token. Each needs a URL that changes per token; done
  now, against the fixed pool URL that `Reach` replaces, it would be built
  twice.
- **Allowing the provider's whole preview domain** (`*.{domain}`) in the
  sandboxes' fence so any signed URL's host passes. It lets a sandbox reach
  every preview URL of the provider, anyone's, held back only by tokens it
  does not have.
- **Redacting the token from errors and logs where they are written**, in
  place of a stand-in origin. Every caller of the lease, and every
  `url.Error`, would have to be found and kept clean; the stand-in leaves
  the URL in one transport, and a missed log line has nothing to leak.
- **A field for where the token goes**, as disco-vm rejected: an empty
  header already says it.
- **Moving the disco-vm pin past 26-12-04-945 and calling its
  `Credential.Check`.** The pin (`7fddeed`, Dec 3) is behind thirteen
  disco-vm ADRs, among them exec with no terminal (26-12-03-648) and
  `Endpoint` renamed `Reach` (26-12-01-532), each a change of its own for
  discobox (#2163 lists them). This issue needs only the meaning of an empty
  header, which is a field's value the pinned `Credential` already
  carries; and the root module's holders (the runtime document, the bridge)
  could not call `Check` anyway. When the pin moves past it, the server's
  and pool agent's holders may call `Check` beside this one; the two agree
  by construction.

## Consequences

- An archil pool is unchanged: every header credential is checked, sent and
  renewed as before.
- A driver that gives a URL credential is reachable by the server and the
  pool agent once linked, but its pools are refused at placement until
  discobox takes `Reach` (Decision 4). The refusal names the credential in
  the URL.
- The server's lease base URL for such a pool is the stand-in: what it
  shows for the pool's agent names no provider host.
