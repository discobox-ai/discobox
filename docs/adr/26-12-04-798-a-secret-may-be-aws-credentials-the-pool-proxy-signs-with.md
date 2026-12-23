# 26-12-04-798 — A secret may be AWS credentials the pool proxy signs with

- **Status**: Proposed. Would narrow:
  - [26-10-27-840](26-10-27-840-a-binding-may-hand-over-the-raw-value-held-in-memory-and-watched-for-at-the-proxy.md)
    §1's "every type may be raw": an `aws` secret is never raw.
  - [26-11-12-957](26-11-12-957-the-exchange-secret-type-is-removed-and-a-stored-one-becomes-a-token-sent-nowhere.md)
    §1's "the server makes no exchange": the server mints STS sessions, in
    code, at an endpoint it builds (§4).
  - [26-10-27-880](26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md)
    §2's "the narrowest wins": an `aws` binding's companions win over a
    narrower binding at their variable (§2). And §4's "No other check runs":
    a re-signed request is also held to its host's scope (§7) and refused for
    the actions §7.1 names.
  - [26-11-11-539](26-11-11-539-a-replaced-secret-value-reaches-the-proxy-cache-and-a-rejection-report-names-the-value-it-refused.md)
    §3, which supersedes 0059's retry in part;
    [0132](0132-a-credential-rejected-after-its-retry-is-recorded-against-its-secret.md)
    §1; and
    [26-12-01-379](26-12-01-379-a-harness-declares-the-statuses-that-refuse-its-login-and-the-proxy-reports-them.md)
    §2: a re-signed request is neither retried nor reported (§6).
- **Date**: 2026-12-04
- **Relates to**:
  - [0031](0031-agent-credentials-are-a-portable-protocol-with-ephemeral-sentinels.md),
    sentinels and the resolver.
  - [26-10-08-452](26-10-08-452-a-secret-may-be-a-key-the-server-exchanges-for-a-short-lived-token.md)
    (superseded), which deferred "exchanges that need signing: … AWS SigV4.
    A recipe is a templated request, and these need code".
  - [0011](0011-oauth-secrets-refresh-server-side-on-resolve.md) and
    [26-10-14-482](26-10-14-482-a-sentinel-the-control-plane-could-not-resolve-is-never-sent.md):
    renewal on resolve, and an unresolved credential never sent.
  - [26-10-16-470](26-10-16-470-a-project-may-route-a-providers-api-through-a-gateway.md),
    gateways, which run after the swap (§6 here).
  - [26-12-08-417](26-12-08-417-several-servers-share-one-postgresql-database-and-lease-what-only-one-may-do.md),
    several servers on one database. §4's sessions are held against it.

## Context

Checked against `main` at `62645be0d`.

A sentinel works because the credential travels. The sandbox sends
`Authorization: Bearer <sentinel>`. The pool proxy finds the sentinel in the
client's exact set, authorizes the request against its routes, resolves the
value, and writes it over the sentinel (`Swapper.Match`, `Swapper.Apply`,
`proxy/internal/secrets/secrets.go`). The sandbox never holds the credential.

AWS Signature Version 4 does not send its secret. The SDK derives a signing
key from the secret access key. It then sends an HMAC over a canonical form of
the request: the method, path and query, the headers named in
`SignedHeaders`, and a SHA-256 of the body.

```
Authorization: AWS4-HMAC-SHA256
  Credential=ASIA…/20261204/us-east-1/iam/aws4_request,
  SignedHeaders=content-type;host;x-amz-date;x-amz-security-token,
  Signature=<hex HMAC>
X-Amz-Date: 20261204T153000Z
X-Amz-Security-Token: <session token>
```

A sandbox holding a sentinel signs with the sentinel, and nothing the proxy
writes afterwards makes that signature valid. So today the only way to give a
box AWS access is a raw binding (26-10-27-840). The real access key ID,
secret and session token then sit in the sandbox, and the proxy watches for
them on the way out. The key ID and session token travel, so the watch
catches them off their routes. The secret never travels, so the watch catches
only a naive leak of it. 26-10-27-840 §4 says the watch is no boundary.

What it is wanted for:

- **Agents testing against real AWS.** `ekristen/aws-nuke` has integration
  tests that create and remove real resources. A verify box should run them
  against a sandbox account without holding a key it could take elsewhere.
- **S3-compatible storage**, such as Cloudflare R2, MinIO, Backblaze B2, GCS
  XML with HMAC keys, and DigitalOcean Spaces. These sign with SigV4 and a
  static key pair. A release step that uploads to R2 is the common case.
- **Attribution.** With a session per box, CloudTrail can answer "which box
  deleted this".

SigV4 lends itself to re-signing because the signing key is not the secret.
It is a chain of HMACs, each step narrowing it:

```
kDate    = HMAC("AWS4" + secret, "20261204")
kRegion  = HMAC(kDate, "us-east-1")
kService = HMAC(kRegion, "iam")
kSigning = HMAC(kService, "aws4_request")
```

`kSigning` signs requests for one service, in one region, on one UTC day. It
cannot be turned back into the secret, or into a key for another day, region
or service.

## Decision

### 1. A secret type, `aws`, whose secret never leaves the server

An `aws` secret's sealed value holds, under `SecretValue.AWS`:

- `accessKeyId` and `secretAccessKey`: the source credential.
- `mode`: `assume-role` or `static`.
- With `assume-role`, the role and how to assume it:
  - `roleArn`.
  - Optional `externalId`.
  - Optional `sessionPolicy`, an inline policy that can only narrow the role.
  - Optional `durationSeconds`, from 900 to 3600, defaulting to 3600.
  - `stsRegion`, defaulting to `us-east-1`.
- With `static`, nothing else. This is for S3-compatible providers, which
  have no STS, and for a person who chooses a long-lived IAM user key. §3
  says how far such a key reaches.

No resolve answer carries `secretAccessKey`, or the secret of a session the
server mints. A pool receives only §3's derived key.

`assume-role` is the default. A project's own AWS account should use it:
sessions expire, per-box attribution needs a session (§4), and the source key
needs only `sts:AssumeRole`, `sts:TagSession` and `sts:SetSourceIdentity` on
one role.

`stsRegion` must be a region of a supported partition, checked on create and
update. The partition decides the STS host, which is built in code:

- `aws`: `https://sts.<region>.amazonaws.com/`
- `aws-us-gov` (`us-gov-*`): the same suffix.
- `aws-cn` (`cn-*`): `https://sts.<region>.amazonaws.com.cn/`

Any other partition is refused, and the error names it. That covers the ISO
partitions and the European Sovereign Cloud (`eusc-*`). No part of a URL the
server sends to is written by a person.

The mode is fixed at create, because the access key ID sentinel's prefix
records it (§2) and boxes already hold sentinels of that shape. A new value
in the other mode is refused; signing the other way needs a different secret.
The value checks refuse `allowRaw` and a `format` on an `aws` secret, and
`checkRawBinding` refuses a raw binding of one.

**Create and value replace are checked by minting.** For `assume-role`, the
server mints one session when the secret is created and when its value is
replaced. That session has no box, so `RoleSessionName` and `SourceIdentity`
are the secret's ID, `discobox-project` is the project's ID, and
`discobox-box` is empty. It lasts 900 seconds and is thrown away. If STS
answers with a denial (§4), the write is refused with STS's code. If STS
gives no answer, the write goes through with a warning. A `static` key is not
checked, because an S3-compatible store has no call that checks a key alone.

### 2. The sandbox holds sentinels shaped like AWS credentials

A box bound to an `aws` secret receives up to three sentinels:

- An access key ID: `ASIA{base32:16}` for `assume-role`, `AKIA{base32:16}`
  for `static`.
- A secret access key: 40 base64 characters.
- With `assume-role`, a session token.

SDKs check only their shape.

Only the access key ID sentinel is minted and stored, one row per variable
like any sentinel. The other two are derived from it (`pkg/sigv4`), both by
the control plane that delivers them and by the proxy that checks a signature
with them. Sentinels are not secret, so deriving them reveals nothing.

**The binding's type reaches the proxy.** `pkg/secretformat` already mints
`AKIA{base32:16}` sentinels for a `token` secret that holds a key ID. Such a
sentinel is still swapped as it is today. The pool's configuration marks
each `aws` sentinel as `sigv4`, beside the sentinel itself, and only a marked
sentinel is re-signed.

An `aws` binding is delivered in a variable ending in `ACCESS_KEY_ID`. Its
companions are delivered beside it, with the same prefix:

- `AWS_ACCESS_KEY_ID` brings `AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN`.
- `R2_ACCESS_KEY_ID` brings `R2_SECRET_ACCESS_KEY` and `R2_SESSION_TOKEN`.

With `static`, the session token's variable is still the binding's companion,
but nothing is set in it. That way a project binding at `AWS_SESSION_TOKEN`
cannot give a `static` box a token that every request would then be refused
for (§5 step 4).

A binding at any other variable is refused. Region is not a secret, and stays
the box's own configuration.

The companions belong to the `aws` binding, not to bindings of their own:

- **No other binding sits at a companion's variable on the same target.** A
  binding there next to an `aws` binding is refused, whichever is written
  first.
- **Across levels, the companions win.** Take a project binding at
  `R2_SECRET_ACCESS_KEY` and a box's `aws` binding at `R2_ACCESS_KEY_ID`. The
  `aws` binding delivers its companion, and the project's binding is not
  delivered at that variable. This narrows 26-10-27-880 §2. Under that rule
  the project's sentinel would be delivered there, and signing would fail at
  the proxy with no reason given.
- **The credentials protocol shows them.** `agentcreds.Credential` gains
  `Companions`, the variables delivered beside `EnvVar`. The list and
  environment-read calls return them with the credential, and the environment
  read sets them all. A request names only the key ID's variable.

The proxy treats each sentinel by its role:

- **The access key ID sentinel** identifies the binding. It appears in the
  `Credential=` of `Authorization`, or in a presigned query's
  `X-Amz-Credential`.
- **The session token sentinel** is replaced with the real token while
  re-signing (§5). It is never swapped on its own.
- **The secret access key sentinel** never belongs in a request. One that
  appears is refused and audited as blocked
  (`sigv4: secret key sentinel sent`).

**An older pool agent is sent none of this.** An agent declares that it takes
`aws` sentinels and their scoped resolves (`Pool.SigV4`, as
`SentinelGenerations` declares generations). A pool whose agent does not
declare it is sent no `aws` binding. A box on such a pool starts without the
binding, with a warning naming the variable.

### 3. The pool is handed a derived signing key, never a secret

A resolve for an `aws` sentinel names a scope: the date, region and service
the box signed for. `ResolveRequest` gains `Scope`. The server answers with:

- the real access key ID,
- the session token (`assume-role` only),
- `kSigning` for that scope,
- an expiry: the earliest of the session's expiry, the end of the scope's UTC
  day, and the binding's expiry.

`ResolveResult` gains `SigV4` for this, and `Value` stays empty. The answer
goes through `ResolveSandboxSecret`, the same door as a swap's value: the
binding is read through `resolution`, handed out through `handOut`, and the
host is checked against the sentinel's grants. The proxy caches the grant by
`(client, sentinel, host, scope)`. The host stays in the key so that a grant
for one host is never served for another.

**The server bounds the scope, not the pool.** A compromised pool could ask
for any scope, and the proxy's checks are no fence against the pool that runs
them. So the server refuses a scope that does not fit the resolve:

- **Date**: the server's own UTC day. Within 15 minutes of midnight, the day
  on the other side is accepted too. No other date is answered.
- **Region and service**: the ones the resolve's host serves, by §7's rule.
  For a host that is not AWS's, the service must be `s3`, and any region is
  accepted.
- **With `static`, no credential service.** A scope for `sts`, `iam`,
  `lakeformation` or `s3express`, or for an `s3-control` host, is refused
  whatever the routes allow. With those, a pool's key for one service could
  mint keys for every service (§7.1). A `static` key is for storage. A box
  that needs IAM or STS takes `assume-role`.

The host also comes from the pool, but like any resolve's host it must fall
on the binding's routes. So a compromised pool gets, at most, a key for a
host a route already names, for that host's region and service, for today. A
route of `*.amazonaws.com` is a person allowing every service and region, and
it narrows nothing.

A key for one day can also sign presigned URLs, which stay valid for up to 7
days from their date. A pool holding a `static` key's `kSigning` can
therefore make URLs that work for a week, for that host's service and region.
With `assume-role`, a URL stops working when its session expires, within an
hour.

### 4. Sessions are minted per box, and carry the box

`assume-role` sessions are minted per box, not per secret or per binding. A
binding on a harness config or on the project covers many boxes.

- `RoleSessionName` and `SourceIdentity` are the box's ID. The ID is unique,
  STS takes its characters, and the box cannot change it. A box's name can
  repeat, can hold characters STS refuses, and the box can choose it. AWS
  keeps `SourceIdentity` through role chaining.
- Session tags: `discobox-box`, the box's ID, and `discobox-project`, the
  project's ID. Both are in `TransitiveTagKeys`. Tags a binding names are
  deferred.

The tags let a role's policy match what a box makes. For example, it can
require `aws:RequestTag/discobox-box` to equal
`${aws:PrincipalTag/discobox-box}` on create. This decision makes no promise
that a box can delete only what it made. A box whose role may tag resources
can put its own ID on another box's resource. A policy that relies on the tag
must also deny changing it, and each service spells tagging its own way.

**Every session's policy denies what returns credentials** (§7.1). The server
attaches a session policy to every `AssumeRole` it makes:

- With no `sessionPolicy`, it allows everything, still bounded by the role,
  and adds §7.1's deny.
- With a person's `sessionPolicy`, §7.1's deny is added to it. The result
  must fit STS's 2048-character limit. If it does not, the secret is refused
  on create and update, and the error says so.

**The server mints in code, and no person writes where it sends.** 26-11-12-957 §1
removed the `exchange` type because it sent a person's template to a URL they
wrote, from the server's own network position. Here nothing is a person's:
the URL is built from a checked region (§1), the request is an `AssumeRole`
built by code, and the client follows no redirect (`tokenHTTPClient`, as
OAuth refresh uses). This narrows 26-11-12-957 §1 to this one case.

**Sessions live in each server's memory.** They are keyed by
`(secret, value generation, box)` and never persisted. A replaced value mints
anew. Within one server, concurrent resolves for one key wait on one mint. A
session within five minutes of expiry is minted again on resolve. The mint
runs on a context detached from the resolve's (`context.WithoutCancel`), with
its own timeout, as `renew` does.

Several servers on one database (26-12-08-417) share no sessions, and mint
under no lease:

- **A lease buys nothing.** OAuth renewal takes `secret-renewal/<secret>`,
  because two refreshes can spend one refresh token. Two `AssumeRole` calls
  are two valid sessions, and neither spends anything.
- **Sharing would store the session.** Another server could read a session
  only from the database, so sharing would put a session secret there.
- **The cost is STS calls.** Each server mints its own session for a box it
  resolves for. A rolling restart mints again, one call per box.

**A denial is told apart from no answer.** STS answers a mint with a code:

- These codes are a denial: `AccessDenied`, `InvalidClientTokenId`,
  `SignatureDoesNotMatch`, `RegionDisabledException`,
  `MalformedPolicyDocument`, `PackedPolicyTooLarge`, `ValidationError`. The
  resolve is denied, and the code is logged.
- Anything else is no answer, and the pool holds the request. That includes
  throttling (`Throttling`, `ThrottlingException`, `RequestLimitExceeded`),
  a 5xx, or no response at all.

### 5. The proxy signs exactly what the sandbox signed

For a request whose credential is a `sigv4` sentinel, the proxy does the
following:

1. **Authorizes** the request against the binding's routes (26-10-27-880 §4),
   before resolving anything.
2. **Builds the canonical request** from the sandbox's own `SignedHeaders`,
   path, query and payload hash (§5.1). It **verifies the sandbox's
   signature** with the secret key sentinel.
3. **Refuses** a request whose signature does not verify (403,
   `sigv4: canonical request differs`). Either the proxy and the SDK
   canonicalize differently, or the request changed after it was signed.
   Either way, the box gets a reason, not AWS's opaque `SignatureDoesNotMatch`.
4. **Holds the request to its own date, then re-signs it.**
   - The scope's date must be the day of `X-Amz-Date`.
   - A header-signed request whose `X-Amz-Date` is more than 15 minutes from
     the proxy's clock is refused (`sigv4: request date is off by …`), as AWS
     would refuse it.
   - A presigned request past `X-Amz-Date` plus `X-Amz-Expires` is refused.
   - The proxy resolves for the request's own scope, sets
     `X-Amz-Security-Token` to the real session token, and replaces the
     signature. The date is never rewritten, so an old signed request cannot
     be signed afresh.
   - With `static`, a request carrying any session token is refused
     (`sigv4: a long-lived key sent a session token`). Removing the token
     would mean signing a request the box did not sign. With `assume-role`,
     a session token other than the delivered sentinel is refused the same
     way.

The decision rests on one invariant: **the proxy signs nothing the sandbox
did not sign**, except the real token and signature it writes. It never
changes `SignedHeaders`, and never signs a header it added.

The signing code lives in `pkg/sigv4`, which both the proxy and the server's
STS call use. It does not use `aws-sdk-go-v2`'s signer, because that signer
chooses its own `SignedHeaders`, and step 2 must reproduce the sandbox's.
S3's exception is kept: an S3 path is URI-encoded once, where every other
service encodes it twice.

#### 5.1 The payload hash

The payload hash is decided by the scope's service, never by the box's
headers alone.

- **`s3`** (S3 and S3-compatible stores):
  - `X-Amz-Content-Sha256` declares the hash. A hex SHA-256,
    `UNSIGNED-PAYLOAD` and `STREAMING-UNSIGNED-PAYLOAD-TRAILER` are accepted.
    The body streams through unread, and `Expect: 100-continue` passes on.
  - A presigned S3 request without the header is signed over
    `UNSIGNED-PAYLOAD`, as S3 defines.
  - Any other value is refused (`sigv4: payload hash not supported`).
- **Every other service**: the proxy reads the body whole and hashes it,
  whatever the headers say.
  - A `X-Amz-Content-Sha256` that does not match the hash is refused.
  - The body may be up to 16 MiB. A larger body, or one of undeclared
    length, is refused with 413.
  - The proxy answers `Expect: 100-continue` itself.
- **Signed streaming and signed event streams**
  (`STREAMING-AWS4-HMAC-SHA256-PAYLOAD`, its `-TRAILER` form, and
  `STREAMING-AWS4-HMAC-SHA256-EVENTS`) chain a signature through each chunk
  or event. They are refused (`sigv4: signed streaming not supported`), and
  deferred.

#### 5.2 Presigned requests

A request signed in its query (`X-Amz-Algorithm`, `X-Amz-Credential`,
`X-Amz-Signature`) is verified and re-signed the same way, in the query. A
presigned URL the box hands to something outside it carries the sentinel and
fails. That is intended: a real presigned URL would carry the credential's
reach out of the box. Inside the box, a presigned URL works only within its
expiry and on its own UTC day (§3).

### 6. What the proxy does around it

- **Gateways.** A gateway rewrites a request after the swap. A re-signed
  request that a gateway matches is refused
  (`sigv4: gateway would change a signed request`).
- **No retry, no report.** AWS answers a dead credential with 400 or 403 and
  an error code, not 401. A re-signed request is neither retried nor
  reported. That narrows 26-11-11-539 §3, 0132 §1 and 26-12-01-379 §2 for
  it. Sessions are minted again before they expire, and keys last only their
  scope's day. And the request the box sent cannot be rebuilt from what the
  proxy holds, so it cannot be resent.
- **No cache.** A re-signed request's response is never cached.
- **Audit.** The row records the request with the headers the proxy wrote
  redacted (`Authorization`, `X-Amz-Security-Token`), and the secret spent.
  For a presigned request it records the URL as the sandbox sent it. The
  response is never spooled, and its headers are redacted.
- **Echoes.** AWS repeats real values in its answers. S3's
  `SignatureDoesNotMatch` names the real access key ID, and its
  `CanonicalRequest` holds the real `x-amz-security-token`. So the real key
  ID and session token, raw and URL-encoded, are the request's echoes
  (`Result.Echoes`). They are redacted from everything the exchange carries
  afterwards (`proxy/REVIEW.md`).

### 7. A host fixes region and service, read from its suffix

Routes are unchanged. A host route reaches one service and region:
`iam.amazonaws.com`, `s3.us-east-1.amazonaws.com`,
`*.s3.us-east-1.amazonaws.com` for virtual-hosted buckets, or
`<account>.r2.cloudflarestorage.com`.

One rule in `pkg/sigv4` says what a host serves. The server holds a
resolve's scope to it (§3), and that is the boundary. The proxy runs the same
rule before resolving (`sigv4: scope does not match host`), so a box's
mistake costs no resolve.

The host is first normalized with `hostscope.Normalize`, as
`proxy/REVIEW.md` requires, so a trailing dot or a case change reads the
same. The rule then reads the host from the right, so the labels to the left
(a bucket, an access point, an endpoint ID, an API ID) are never read:

1. **Partition**: the suffix must be `amazonaws.com`, `api.aws` or
   `amazonaws.com.cn`. The region must belong to that suffix's partition.
   A host with any other suffix is not AWS's.
2. A trailing `vpce` label, for a VPC endpoint, is set aside.
3. **Regional host**: the last label is a region of the partition. The
   service is the label before it:
   - `dualstack` is skipped, and the label before it is taken.
   - A `-fips` ending is dropped.
   - A table maps a host label to AWS's signing name where the two differ,
     keyed on up to two labels: `email` signs as `ses`; `bedrock-runtime` and
     `bedrock-agent-runtime` as `bedrock`; `data.iot` and `data-ats.iot` as
     `iotdata`; `runtime.sagemaker` as `sagemaker`; `s3-control` and
     `s3-accesspoint` as `s3`.
4. **Service after the region**: the last label is in a short table (`es`,
   `aoss`). That label is the service, and the label before it is the region.
5. **Legacy dash**: the last label is `s3-<region>`. The service is `s3`.
6. **Global host**: a host with no region label is taken only from a closed
   table in `pkg/sigv4`, each with the one region AWS signs it for. These are
   the services that have no regional endpoint, and the legacy global hosts
   that clients still send to by default:

   | Host | Service | Region |
   |---|---|---|
   | `iam.amazonaws.com` | `iam` | `us-east-1` |
   | `iam.us-gov.amazonaws.com` | `iam` | `us-gov-west-1` |
   | `route53.amazonaws.com` | `route53` | `us-east-1` |
   | `route53.amazonaws.com.cn` | `route53` | `cn-northwest-1` |
   | `cloudfront.amazonaws.com` | `cloudfront` | `us-east-1` |
   | `globalaccelerator.amazonaws.com` | `globalaccelerator` | `us-west-2` |
   | `waf.amazonaws.com` | `waf` | `us-east-1` |
   | `sts.amazonaws.com` | `sts` | `us-east-1` |
   | `s3.amazonaws.com`, `<bucket>.s3.amazonaws.com` | `s3` | `us-east-1` |

   Any other host under an AWS suffix with no region label is refused
   (`sigv4: host has no region`), naming the host, until it is added to the
   table. The rule never guesses a region. A bucket in another region, sent
   to `s3.amazonaws.com`, is refused by AWS, which names the bucket's region.

So `iam.us-east-1.s3.us-east-1.amazonaws.com`, on the route
`*.s3.us-east-1.amazonaws.com`, is `s3` in `us-east-1`. A bucket named
`my-logs-1` is never read as a region. A scope for any other service is
refused, naming both, and a signing name the table lacks fails closed until it
is added.

**Any other host** is an S3-compatible store. Its region is not read (R2
signs `auto`, MinIO `us-east-1`), and its service must be `s3`. A person
binds an AWS key to AWS's own hosts. A route that sends one elsewhere lets
the pool sign `s3` at AWS in any region, and this decision does not narrow
that.

Apart from §7.1, which actions a box may call is IAM's decision: the role,
the session policy, and the account's SCPs.

#### 7.1 Actions that return credentials are refused

Some actions answer with a credential: a key, a session or a password. Sent
with a sentinel and re-signed, any of them would hand the box a real
credential usable anywhere. One list in `pkg/sigv4` names them:

| Action | What it returns |
|---|---|
| Every `sts:` action that needs a permission (`AssumeRole`, `AssumeRoot`, `GetSessionToken`, `GetFederationToken`, `GetWebIdentityToken`, …) | A session or token. `GetCallerIdentity` needs no permission, and still works. |
| `iam:CreateAccessKey` | A long-lived key. |
| `iam:CreateLoginProfile`, `iam:UpdateLoginProfile` | A console password. |
| `iam:CreateServiceSpecificCredential`, `iam:ResetServiceSpecificCredential` | A service password. |
| `s3:GetDataAccess` | An S3 Access Grants session. |
| `s3express:CreateSession` | A directory bucket's session. |
| `lakeformation:GetTemporaryGlueTableCredentials`, `lakeformation:GetTemporaryGluePartitionCredentials` | A data location's session. |

The fences, by mode:

- **`assume-role`, by AWS.** The session policy denies the whole list (§4),
  with `sts:*` for STS. AWS enforces it however the action is spelled.
- **`static`, by the server.** §3 refuses a scope for any service the list
  touches, so neither the box nor the pool can sign these.
- **Both modes, by the proxy** (`sigv4: action returns credentials`, 403).
  This is defence in depth, a reason the box can read. It is decided by the
  scope's service, not by the box's headers:
  - For `sts`, only `GetCallerIdentity`, `GetAccessKeyInfo` and
    `DecodeAuthorizationMessage` pass.
  - For `iam` and `lakeformation`, the listed actions are refused.
  - For an `s3-control` host, the Access Grants `dataaccess` path is refused.
  - For `s3express`, the `session` query is refused.
  - The proxy reads the action from the query, or from a form body (read
    whole, §5.1), or from `X-Amz-Target`. In these services, a request whose
    action appears more than once, or cannot be read, is refused.

The list is code. A change to it is a reviewed change to `pkg/sigv4`, with no
ADR. An action it lacks is a risk that remains, held only by the role's own
policy.

The cost: a box cannot chain into another role, create an IAM access key, or
use S3 Express or Access Grants. An `aws-nuke` test that creates access keys
needs a raw binding (26-10-27-840) on a key of its own.

Tokens that a service issues for itself are left alone, such as
`ecr:GetAuthorizationToken` (12 hours, which `docker login` needs) and
`codeartifact:GetAuthorizationToken`. Each reaches only its own service, and
IAM decides whether a box may have one.

## Alternatives rejected

- **Raw bindings only (26-10-27-840).** The sandbox holds the secret, and
  that ADR says the watch is no boundary. For an agent running code it wrote
  against an AWS account, the credential is the boundary.
- **A pool-hosted endpoint the box sends unsigned requests to**, set through
  `AWS_ENDPOINT_URL`. SDKs refuse to send without credentials, each service
  needs a mapping, and S3's virtual-hosted buckets break under an endpoint
  override.
- **A sidecar signer** (`aws-sigv4-proxy` and the like). It sits outside the
  sealing, routes, audit and rejection handling the secret path has, and the
  pool proxy would have to trust whatever it signs.
- **Re-signing without verifying the sandbox's signature.** A
  canonicalization bug would then sign something other than what the box
  meant. Verifying costs one HMAC chain over a key that is not secret.
- **Rewriting `X-Amz-Date` to the proxy's clock.** It would change what a
  presigned URL means, since its expiry would never run out, and it would
  sign an old request afresh. AWS's own 15-minute window already decides
  skew.
- **Handing the pool the session's secret** instead of §3's derived key. It
  would make caching simpler, but a pool, which runs sandboxes, would then
  hold a key for every region and service the role allows.
- **One session per secret.** It means fewer mints, but loses per-box
  CloudTrail attribution and per-box tags.
- **The box's name as `RoleSessionName`.** It is easier for people to read,
  but a box chooses its name, names repeat, and STS refuses some of them.
- **A secret of several values, each in a variable of its own.** It would
  make the companions (§2) a general list of fields. But an `aws` binding
  swaps none of its companions, so AWS would still need code of its own. It
  would also replace the rule of one binding per variable (26-10-27-880,
  26-10-27-939), which rebinding (26-11-19-927) and harness sign-ins
  (26-12-15-359) build on.
- **A session lease across servers.** Two mints spend nothing, so a lease
  would only make a resolve wait on another server's STS call.
- **The `credential_process` hook.** It still hands the sandbox a real
  secret.

## Consequences

- `aws` is a new value in every secret `type` enum. The API validates the
  enum on output too, so an older CLI or server fails on a listing that holds
  one. CLI and server release together.
- **Several servers**: an older server next to a new one fails a project's
  whole secret listing once an `aws` secret exists. So upgrading onto the
  release that brings `aws`, or rolling back from it, means stopping every
  server first (`server/DESIGN.md` "Several Servers on One Database"). After
  a rollback, the older server cannot list that project's secrets until its
  `aws` secrets are deleted.
- The control plane holds the source key and calls STS. The pool holds only
  per-scope signing keys and session tokens, none of which signs beyond one
  service, region and day.
- An `assume-role` role must trust the source key's principal for
  `sts:AssumeRole`, `sts:TagSession` and `sts:SetSourceIdentity`, and the
  source key's own policy must allow the same three. Create says which is
  missing (§1).
- Every non-S3 AWS request costs the proxy a body hash and up to 16 MiB of
  spool. S3 traffic with a declared hash streams as before.
- The proxy now verifies a signature. When it canonicalizes differently from
  an SDK, it fails closed, with a reason. AWS's published SigV4 test suite
  becomes a required test.
- A service whose signing name is missing from §7's table, or a global host
  missing from its global table, is refused until it is added.
- Raw bindings (26-10-27-840) stay for what this cannot serve: signed
  streaming, SigV4a, S3 Express, and protocols that are not HTTP. One example
  is an RDS IAM auth token, which is sent as a database password. These are a
  `token` secret with `allowRaw`, as today. An `aws` secret is never raw.

## Deferred

- **Operation-level routes** (`aws=SERVICE:ACTION`), as `graphql=` and `mcp=`
  match what a body does. Revisit once boxes are given roles broader than
  their tasks.
- **Signed streaming payloads and signed event streams** (§5.1). Revisit when
  a tool the pipeline needs sends them over HTTPS, or a service accepts
  nothing else.
- **S3 Express directory buckets and S3 Access Grants** (§7.1). Revisit with
  a design that mints the session at the server and swaps it, as §4 does for
  a role.
- **Hosts §7 cannot read**, such as an API Gateway custom domain or a Lambda
  function URL (`on.aws`). Revisit with a way for a person to declare the
  region and service a host signs for.
- **Partitions §1 refuses** (ISO, European Sovereign Cloud). Revisit when a
  project needs one, with its STS host and suffix.
- **SigV4a** (`AWS4-ECDSA-P256-SHA256`), for S3 Multi-Region Access Points.
  Its key is derived from the secret alone, with no date, region or service,
  so §3's narrowing would not hold. Revisit with a need, and with a design
  that keeps the key at the server.
- **A source credential that is not a stored key**, such as web identity with
  discobox as an OIDC issuer, or IAM Roles Anywhere. Revisit with an ADR of
  its own. It would be §1's third `mode`.
- **A shared credentials file**, with a profile per binding. Revisit when a
  tool the pipeline needs reads only the file.
- **Tags a binding names**, beside §4's two. Revisit when a role's policy
  needs a tag discobox does not set.
- **Recording a mint denial against the secret** as `refresh-failed`, rather
  than only in the log. Revisit when people need to see a refusing role in
  the secret's status.
- **A forced renewal and one resend** on `ExpiredToken`,
  `ExpiredTokenException` or `InvalidClientTokenId`. Revisit when one is
  seen in use.
- **The scope and session name in the audit row**, for joining it with
  CloudTrail. The trace span carries the scope. Revisit when someone needs to
  make that join.

## References

- Signature Version 4, and deriving the signing key:
  https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_sigv.html
- Creating a signed request:
  https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_sigv-create-signed-request.html
- S3 payload signing (`x-amz-content-sha256`, streaming, trailers):
  https://docs.aws.amazon.com/AmazonS3/latest/API/sig-v4-header-based-auth.html
- AssumeRole (session policy, tags, source identity, session name):
  https://docs.aws.amazon.com/STS/latest/APIReference/API_AssumeRole.html
- Session tags: https://docs.aws.amazon.com/IAM/latest/UserGuide/id_session-tags.html
- Source identity: https://docs.aws.amazon.com/IAM/latest/UserGuide/id_credentials_temp_control-access_monitor.html
