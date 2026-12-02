# 26-12-01-840 — An expired OAuth token whose renewal went unanswered is not handed out

- **Status**: Accepted (narrows [0011](0011-oauth-secrets-refresh-server-side-on-resolve.md)
  §4: a failed renewal still serves a token on hand while the token is
  inside its stated expiry, but a token past it, whose renewal got no verdict,
  makes the resolve transient instead)
- **Date**: 2026-12-01
- Accepted by the owner by merging #1905, 2026-12-02
- **Issue**: [#1801](https://github.com/discobox-ai/discobox/issues/1801)
- **Relates to**: [26-10-14-482](26-10-14-482-a-sentinel-the-control-plane-could-not-resolve-is-never-sent.md)
  §2 (a transient resolve is held, then answered `503`),
  [26-11-17-078](26-11-17-078-a-control-plane-401-is-about-the-pool-and-is-transient.md)
  §2 (a `401` retry that cannot resolve answers `503`),
  [0132](0132-a-credential-rejected-after-its-retry-is-recorded-against-its-secret.md)
  §3 (only a refusal is a verdict on the credential).

## Context

An `oauth` secret is renewed on the control plane when a resolve needs it
(ADR 0011). `handOut` (`server/internal/resources/secrets/service.go`) calls
`ensureFresh` (`server/internal/resources/secrets/renew.go`). That renews a
token within `tokenRenewSkew` (5 min) of its expiry. If the renewal fails and
a token is on hand, `ensureFresh` drops the error and serves that token
(0011 §4). It does not log the failure. `TestResolveOAuthServesStaleTokenWhenRefreshFails`
pins this behaviour.

0011 §4 assumed the token on hand is a near-expired one, still good for a few
minutes. That holds for a box in steady use, which renews inside the skew
window. It does not hold for a login nobody has used for longer than the
token lives. In #1801 the Claude Code token lasts 8 hours and the boxes sat
unused for about 19. The first resolve after that finds a token hours dead,
and then:

1. The renewal fails without a verdict: a `429`, a `5xx` or a timeout.
   `refusedStatus` already says none of these is about the credential.
   `ensureFresh` serves the dead token, and the server log shows nothing.
2. `tokenResolutionExpiry` caps the resolution's expiry at the token's own,
   which has already passed. The proxy cannot cache it (`entryFor`,
   `proxy/internal/secrets/secrets.go`), so every request from every box
   holding the secret resolves again. Every resolve tries the renewal again,
   so a rate-limited endpoint is kept rate-limited by the requests waiting on
   it. Nothing backs off, and nothing reads `Retry-After`.
3. `api.anthropic.com` answers `401` for the dead token. The proxy's `401`
   retry (`retryRejectedSwap`, `proxy/http.go`) resolves again and gets the
   same token. The resolve succeeded, so 078 §2 does not apply, and the `401`
   is passed through.
4. Claude Code reads the `401` as a dead login: "Login expired · Please run
   /login". The login is fine. As soon as one renewal succeeds, every box
   works on its next request.

The person is told to sign in again, which is the one thing that does not
help. The rejection report on the `401` also forces a renewal
(`judgeRejection` → `forceRenew`), which calls the same rate-limited endpoint
once more.

The rate limit in step 1 is inferred from the timing; with no log line, the
server cannot show it. Any renewal failure without a verdict has the same
effect.

## Decision

**A resolve whose OAuth token is past its stated expiry, and whose renewal
got no verdict, is answered as transient. The pool holds the request and
answers `503`, so the expired token is never handed out. A renewal that fails
without a verdict is logged, and the secret is not renewed again until a
backoff passes.**

### 1. An expired token whose renewal got no verdict is not handed out

When `ensureFresh` cannot renew, what it does depends on the token on hand
and on how the renewal failed:

| Token on hand | Renewal | Resolve answers |
|---|---|---|
| Inside its stated expiry (the skew window) | any failure | the token, as 0011 §4 does today |
| Past its stated expiry | no verdict: unreachable, timeout, `429`, `5xx`, unparseable answer, or skipped because of §2's backoff | **transient**: an error the handler answers with `503` |
| Past its stated expiry | refused (`errRenewalRefused`, a `4xx` other than `429`) | the token, as today |
| Expiry unknown, or no refresh material | not attempted, or any failure | the token, as today |
| None | any failure | an error, as today |

"Past its stated expiry" means `AccessTokenExpiresAt` is at or before the
server's `now`. There is no grace period. The renewal was due 5 minutes
earlier, so a token reaching this row has already failed a renewal or has
not been resolved since it lapsed.

- **The `503` is an answer the pool already reads as transient.** The pool's
  resolver treats any `5xx` as transient (`pool-agent/proxyagent/secrets.go`).
  The proxy asks again for `ResolveRetry`, then answers the sandbox `503` with
  `Retry-After` and `x-should-retry: true`, and never sends the sentinel (482
  §2). On a `401` retry, the fresh resolve now fails transiently, so 078 §2
  answers `503` in place of the upstream's `401`. **Neither the API nor the
  pool changes.** The resolve operation's default error response already
  carries any status.
- **A refused renewal still hands out the token.** The refresh token is spent
  or revoked, and only signing in again fixes that. The upstream's `401` is
  then the right thing for the harness to see, and the rejection report
  records `refresh-failed` and shows the sign-in band, as 0132 says.
- **Both resolve paths get this.** `ResolveSandboxSecret` (the swap) and
  `ResolveSandboxRawSecret` both go through `handOut`. A raw value the pool
  already holds stays in place on a transient answer (078 §1).

### 2. A renewal that gets no verdict backs off, per secret

After a renewal of a secret fails without a verdict, the control plane does
not call the token endpoint for that secret again until a backoff has passed.
Until then, every renewal of that secret fails at once with the same
no-verdict error, without calling the endpoint:

- **It covers every renewal.** That includes `ensureFresh` on resolve and
  `forceRenew` on a rejection report. While the backoff runs, `forceRenew`
  settles `renewalUnavailable`, which records nothing about the credential.
- **How long it lasts.** If the answer carried `Retry-After` (seconds or an
  HTTP date), the backoff is that value. Otherwise it is exponential from a
  short floor, and resets on the next success. Either way it is capped, so an
  endpoint asking for an hour does not keep every box down for an hour. The
  floor, the cap and the growth factor are left to implementation (Open
  questions), but the cap is at most `rejectionRefreshCooldown` (10 min).
- **It is kept in memory, per process**, beside `renewals`. This follows the
  same reasoning as `renewedRecently`: a restart forgets it, and costs one
  extra renewal. A server with several processes makes at most one call per
  process per backoff.
- **A refusal is not backed off.** It is a verdict, and nothing new is
  learned by asking again. What happens after one is unchanged (0132,
  `rejectionRefreshCooldown`).
- **A successful renewal ends the backoff.** So does a person replacing the
  value. The backoff is kept per value generation, as `renewals` is, so a new
  value is renewed straight away.

### 3. A renewal that gets no verdict is logged

Each no-verdict renewal failure that starts or extends a backoff is logged at
`WARN`. The log line names the project, the secret ID, the token endpoint's
host, the status (or the transport error), the `Retry-After` value, and how
long the backoff will run. A refusal is logged the same way, without the
backoff. Renewals skipped during a backoff are not logged one by one: a
rate-limited endpoint would otherwise log once per request from every box.

## Alternatives rejected

- **Keep 0011 §4 and add only the backoff and the log.** That calls the
  endpoint less, and lets the next report be checked against the log. It does
  not change what the person sees: while the renewal is failing, every
  request still sends a dead token, gets a `401`, and Claude Code says "Login
  expired". The backoff could even make that window longer.
- **Answer transiently for any failed renewal, even inside the stated
  expiry.** A token inside its stated expiry almost always still works, and
  0011 §4's reason holds for it: the upstream decides. Holding those requests
  would turn a short endpoint outage into `503`s for boxes that would have
  worked.
- **Answer transiently after a refused renewal too.** A refusal means a
  person has to sign in. A `503` would have the harness retry for ever, and
  would hide the sign-in band that tells the person what to do. 482 §2 keeps
  denials separate from transient failures for this reason.
- **Have the proxy turn the upstream's `401` into a `503` for a token it
  knows is expired.** The proxy is not told the token's expiry, only how long
  it may hold the value. It cannot tell a `401` for an expired token from a
  `401` for a revoked one. The control plane knows both the expiry and why
  the renewal failed, and the token is not sent at all if the decision is
  made there.
- **Make the resolve wait for a renewal to succeed.** The renewal is
  rate-limited, so waiting adds to the load that keeps it rate-limited. The
  pool's resolve is bounded anyway (`ResolveRetry`, each ask bounded by it),
  so a long wait would end as the same `503`, after holding a server request
  and the box's request open.
- **Renew tokens in the background before they expire, so no resolve finds
  one dead.** 0011 rejected a background refresher: it must know which
  secrets are still in use, and it widens the window in which a rotation can
  collide with a resolve. It also does not fix this issue. A refresher that
  is rate-limited at the moment it runs leaves the token just as dead, and
  the resolve then does what it does today. Revisit if the `WARN` log in §3
  shows renewals of expired tokens failing much more often than renewals
  made inside the skew window.
- **Send the server's `Retry-After` on to the sandbox.** The proxy's `503`
  carries its own `Retry-After` (`ResolveRetry`, 5 s). Using the backoff's
  remaining time instead would let a harness wait the right amount, but the
  resolve response, the pool agent's resolver and the proxy would all have to
  carry it, and a pool and a server of different versions would have to agree
  on it. A harness that retries a `503` every few seconds costs one quick
  answer from the server's backoff (§2), not a call to the token endpoint.
  Revisit if the server's resolve load during a backoff shows up as a
  problem.

## Consequences

- Once a login's token expires while its endpoint is rate-limited or down,
  boxes using it get `503`s from their proxy, held up to `ResolveRetry` each,
  and Claude Code retries them. They never get a `401` and are never told to
  run `/login`. The first renewal after the backoff ends gets the boxes going
  again on their next request.
- If the endpoint stays down, the `503`s continue for as long as it is down.
  The harness shows an API error, not a sign-in prompt, and the server log
  shows why (§3). This ADR does not decide whether `discobox ls`, or the
  console, says that a secret's renewal is failing (Open questions).
- The token endpoint gets at most one renewal per secret, per process, per
  backoff, however many boxes are waiting. Today it gets one per request from
  every box.
- `TestResolveOAuthServesStaleTokenWhenRefreshFails` changes. Its token is a
  minute past its expiry, so that resolve now gets a transient answer. A new
  case keeps today's behaviour for a token inside the skew window, which is
  still served. The failing test posted on #1801
  (`TestResolveOAuthBacksOffAfterATransientRenewalFailure`) becomes the test
  for §2. A refused renewal of an expired token keeps its current test.
- `secrets/DESIGN.md` "OAuth" changes "A failed refresh serves the token on
  hand" when the change lands. `proxy/DESIGN.md` and `pool-agent/DESIGN.md`
  do not change.

## Open questions

Left to implementation, not decided here:

- The backoff's floor, growth factor and cap, within §2's limits (cap no more
  than `rejectionRefreshCooldown`).
- Whether a secret whose renewal is backing off is shown to a person, in
  `discobox secret` output, `ls`, or the console, and how. #1801's "Expected"
  asks for something like this. It is a separate change, because it needs a
  state on the secret that this ADR keeps in memory.
