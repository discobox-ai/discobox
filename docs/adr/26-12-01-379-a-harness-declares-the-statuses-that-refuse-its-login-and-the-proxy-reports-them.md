# 26-12-01-379 — A harness declares the statuses that refuse its login, and the proxy reports them

- **Status**: Accepted (narrows
  [26-11-11-539](26-11-11-539-a-replaced-secret-value-reaches-the-proxy-cache-and-a-rejection-report-names-the-value-it-refused.md)
  §3: a `403` inside a declared rejection scope is retried, and reported, only
  where the harness declared it, and a rule that declares no status retries
  only a `401`; extends
  [26-10-13-595](26-10-13-595-a-harness-names-the-requests-whose-refusal-means-its-login-is-dead.md)
  §1's rule with `statuses`; narrows
  [0132](0132-a-credential-rejected-after-its-retry-is-recorded-against-its-secret.md)
  §5 and
  [26-11-02-152](26-11-02-152-a-harness-is-set-up-in-the-box-it-runs-in-and-configure-is-removed.md)'s
  "a refused harness login says to sign in again there and save": the band for
  a harness's refused login is a warning with no action, §5)
- **Date**: 2026-12-01

  Accepted by the owner by merging #1913, 2026-12-02.

- **Issue**: [#1141](https://github.com/discobox-ai/discobox/issues/1141)

## Context

ADR 26-11-11-539 §3 made the proxy retry a `403` the way it retries a `401` on
a request inside a harness's declared rejection scope, and never report it.
Anthropic refuses a revoked OAuth token on `/v1/messages` with
`403 permission_error`, and Claude Code reads that as a dead login. So a dead
Claude Code login refused with `403` on both attempts reaches the harness,
which logs itself out, and nothing outside the box says why: no report, no
renewal, no band. 26-11-11-539 names this in its consequences and split it out
to #1141.

On `main` (`51c2b62c9`):

- `retryRejectedSwap` (`proxy/http.go:1213`) sets `report` only for a `401`
  (`:1219`), retries a `403` when any sentinel on the request is declared
  (`:1220`, `requestMeta.declaredSentinels`), and on the retry reports only a
  `401` (`:1366`). Its doc comment (`:1207-1212`) says so on purpose.
- `secrets.Result.Declared` (`proxy/internal/secrets/secrets.go:568`) is the
  sentinels whose resolver named a scope that covers the request
  (`noteSentinel`, `:905`). It carries no statuses.
- The rule is `harness.RejectionRule` (`harness/driver.go:165`, validated at
  `:177`), copied into `model.HarnessSecretRejectionRule`
  (`server/internal/model/model.go:461`) by `harnessconfigs/service.go:892`,
  served in the resolve response by `handlers/secrets.go:200` as
  `SecretReportRule` (`api/openapi/server.yaml:5118`,
  `additionalProperties: false`), and decoded by the pool agent into
  `reportRuleBody` (`pool-agent/proxyagent/secrets.go:651`) with a plain
  `json.Decoder` (`:710`) that ignores fields it does not know.
- Only Claude Code declares a scope: `api.anthropic.com` `/v1/messages` on
  both its credentials (`harness/claude-code/image.json:43,64`).
- The rejection band's press for a harness's login
  (`cli/internal/tui/rejections.go:189`, `signInAgainDialog` at `:233`) opens
  a dialog telling the person to sign in again in a new discobox and save the
  harness change. The owner, on #1141 (2026-11-26): with configure mode gone,
  that action makes no sense; the band should warn, with no action, and let
  the person clear it.

## Decision

**A rejection-scope rule names the statuses besides `401` that mean its
upstream refused the credential. Inside the rule, the proxy retries and
reports those statuses exactly as it does a `401`, and retries no other.
Claude Code declares `403`. The band for a harness's refused login is a
warning the person dismisses, with no action behind it.**

### 1. A rule declares its statuses

`harness.RejectionRule` gains `statuses`, a list of HTTP status codes:

```json
"rejectionScope": [
  { "host": "api.anthropic.com", "paths": ["/v1/messages"], "statuses": [403] }
]
```

- `401` is always a refusal and is never listed: `Validate` refuses it, so a
  rule cannot read as if `401` were optional.
- Every entry is a `4xx` other than `401`, `407` and `429`. `407` is about the
  proxy, not the upstream's view of the credential; `429` is load, which
  26-11-11-539 already rejected retrying. A `5xx` is refused for the same
  reason. A duplicate is refused.
- Absent or empty means only `401`.

It travels where the rest of the rule does: `model.HarnessSecretRejectionRule`
(with the equality check in `harnessconfigs/service.go`, so a stored config
gains it when its image does), the API's `SecretReportRule` (shared by
`HarnessConfigSecret.rejectionScope` and the resolve response's
`reportScope`), the pool agent's `reportRuleBody`, and `proxy.SecretReportRule`
into `secrets.ReportRule`. A stored config without it reads as "only `401`",
which is also what the image re-read gives it, so there is no migration or
backfill (26-10-13-595 §1).

### 2. A declared status is retried and reported like a `401`

For each swapped sentinel, the statuses that refuse it on this request are
`401` plus the `statuses` of every rule in its scope that covers the request
(only `401` for a sentinel with no scope). `secrets.Result` carries that per
sentinel in place of `Declared`.

- **Retry:** the first attempt is retried when its status refuses at least one
  reportable sentinel on the request, as `retryRejectedSwap` decides for a
  `401` today.
- **Report:** a report (`rejected`, or `rejected-after-retry` on the retry)
  goes for exactly the reportable sentinels whose refusing statuses include the
  status the upstream answered. A `403` refuses a sentinel whose rule declared
  it and says nothing about another sentinel on the same request.
- **On the retry**, a status that refuses the sentinel is reported
  `rejected-after-retry`, whichever refusing status the first attempt was: a
  `403` after a `401`, and a `401` after a `403`, alike.
- Every path that reports a `401` today reports a declared status the same
  way: not retryable, retry refused by authorization, no different value to
  send, and the fresh resolve failing (ADR 26-11-17-078 §2).

Acceptance is unchanged: only a `2xx` inside the scope clears a rejection.

**A rule that declares no status no longer retries a `403`.** The retry and the
report are one set. 26-11-11-539 §3 retried a `403` for any declared scope
because no harness could say which statuses mean a refusal; now it can, and
Claude Code, the only harness with a scope, says `403`. Its behaviour keeps the
retry and gains the report; `TestHTTPProxyRetriesAForbiddenRequestTheHarnessDeclared`
becomes the case with `statuses: [403]`, and a rule without them expects a
`403` passed through untouched.

### 3. The control plane judges a declared status as a `401`

The report body is unchanged and carries no status: the harness's declaration
is what makes the refusal evidence, and once it is evidence 0132 §3 judges it
as it judges a `401` — terminal for a `token` or unrenewable `oauth`, a forced
renewal first otherwise, with 26-11-11-539 §2's per-generation memory. The row
and its reasons are unchanged.

### 4. Claude Code declares `403` on both credentials

`harness/claude-code/image.json` adds `"statuses": [403]` to the
`/v1/messages` rule of `ANTHROPIC_API_KEY` and of `CLAUDE_CODE_OAUTH_TOKEN`.
An API key refused on `/v1/messages` with `403` cannot run inference, which
strands Claude Code as a dead one does; it is a `token`, so the report is
terminal at once and spends no renewal. Other harnesses declare nothing new.

### 5. A harness's refused login is a warning, with nothing to press

The band for a refused harness login keeps its headline (`<harness> sign-in
refused`, the host, the requests waiting behind it) and loses its call chip and
its press: `signInAgainDialog` goes, and the band's leader key does nothing for
a harness's login. The person clears it with the band's dismiss button or the
dismiss key, which already holds it down on that box until a new refusal
arrives (`banner.go`, `pruneDismissed`). A refusal of any other secret keeps
its press, which opens that secret's edit dialog: replacing the value out here
is still its whole remedy.

The record behind the band is unchanged: it clears on a replaced value or an
accepted request, and expires after half an hour without a report (0132 §4).

## Alternatives rejected

- **Keep 26-11-11-539 §3 and accept the gap.** A dead Claude Code login
  refused with `403` keeps logging the harness out with nothing outside the
  box saying why, and is never renewed when its refresh token would have
  saved it. The owner chose against this on #1141.
- **Report a `403` inside any declared scope.** One hardcoded status for every
  harness that declares a scope. A scope says which requests answer for a
  login, not which statuses mean it was refused; another provider answers
  `403` for a quota or a missing entitlement on the same endpoint, and a report
  spends a renewal on that.
- **Keep retrying a `403` for a rule that declares no status.** It leaves two
  sets to reason about — what is retried and what is reported — for a case no
  harness has: the one harness with a scope declares `403`. A retry that can
  never be reported is the half of #1024 that left the gap.
- **Declare statuses per secret, or per scope, rather than per rule.** A
  credential can be sent to two hosts that refuse it with different statuses;
  the rule is the unit that names one upstream and its paths.
- **Read the response body** (`permission_error`) to tell a dead login from a
  forbidden action. The proxy does not read bodies it relays, and the wording
  is no contract (26-10-13-595, alternatives).
- **Gate `statuses` on a capability the pool declares**, as
  `sentinelGenerations` is. That gate exists because the pool agent refuses an
  unknown field in a delivery. The resolve response is decoded leniently, so
  an older pool ignores the field and keeps 26-11-11-539 §3's behaviour.
- **Only the OAuth token declares `403`.** An API key refused on inference is
  as stranded, and as a `token` its report costs no renewal.
- **A server-side clear for the band** (a `DELETE` on the rejection). While the
  login is still refused the proxy re-reports within a minute and the band
  returns; once it is not, the row expires or an accepted request clears it.
  The per-box dismissal is the clear a person needs.

## Consequences

- A dead Claude Code login refused with `403` on its retry is reported
  `rejected-after-retry`: an OAuth token is renewed when it can be, and the
  band shows when it cannot.
- A `403` that is not a dead login on `/v1/messages` (a forbidden model, an
  organisation policy) now forces a renewal of an OAuth login and draws the
  band for an API key. The band is dismissable and the row expires, and an
  accepted request clears it.
- Version skew: an older pool agent ignores `statuses` and behaves as
  26-11-11-539 §3 (retry, never report). A newer pool agent under a control
  plane that sends no `statuses` retries only `401`, so a Claude Code `403` is
  passed through unretried until the control plane is upgraded. A client
  decoding `HarnessConfigSecret` with the generated strict decoder needs the
  release that has the field, as for any field added to that schema.
- The band no longer tells a person how to replace a harness login; signing in
  again in a box and saving the change (26-11-02-152) remains the way, and the
  console's harness screens are where it is found.

## Open

- The exact words of the harness band once it has no call, and whether the
  space the chip took shows anything else, are left to implementation, within
  `assets/brand/LANGUAGE.md`.
