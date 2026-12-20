# 26-12-04-798 — A secret may be AWS credentials the pool proxy signs with

- **Status**: Proposed (would narrow
  [26-10-27-840](26-10-27-840-a-binding-may-hand-over-the-raw-value-held-in-memory-and-watched-for-at-the-proxy.md)
  §1's "every type may be raw": an `aws` secret is never raw; would narrow
  [26-11-12-957](26-11-12-957-the-exchange-secret-type-is-removed-and-a-stored-one-becomes-a-token-sent-nowhere.md)
  §1's "the server makes no exchange": the server mints STS sessions, in code,
  to an endpoint it builds (§4); and would narrow
  [26-11-11-539](26-11-11-539-a-replaced-secret-value-reaches-the-proxy-cache-and-a-rejection-report-names-the-value-it-refused.md)
  §3, which supersedes 0059's retry in part: a re-signed request is neither
  retried nor reported (§6))
- **Date**: 2026-12-04
- **Relates to**:
  - [0031](0031-agent-credentials-are-a-portable-protocol-with-ephemeral-sentinels.md),
    sentinels and the resolver.
  - [26-10-27-880](26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md)
    §4, routes, authorized before anything is resolved.
  - [26-10-27-840](26-10-27-840-a-binding-may-hand-over-the-raw-value-held-in-memory-and-watched-for-at-the-proxy.md),
    the raw binding, today's only way to give a box AWS credentials. Its §4
    says the watch "is a guard against mistakes and naive exfiltration, not a
    boundary".
  - [26-10-08-452](26-10-08-452-a-secret-may-be-a-key-the-server-exchanges-for-a-short-lived-token.md)
    (superseded), which deferred "exchanges that need signing: … AWS SigV4.
    A recipe is a templated request, and these need code".
  - [26-11-12-957](26-11-12-957-the-exchange-secret-type-is-removed-and-a-stored-one-becomes-a-token-sent-nowhere.md),
    why renewal is code per provider and never a person-written recipe.
  - [0011](0011-oauth-secrets-refresh-server-side-on-resolve.md),
    [0059](0059-a-rejected-swapped-credential-is-retried-once.md) as
    superseded in part by
    [26-11-11-539](26-11-11-539-a-replaced-secret-value-reaches-the-proxy-cache-and-a-rejection-report-names-the-value-it-refused.md),
    [26-10-14-482](26-10-14-482-a-sentinel-the-control-plane-could-not-resolve-is-never-sent.md),
    renewal on resolve, the one retry, and an unresolved credential never sent.
  - [26-10-16-470](26-10-16-470-a-project-may-route-a-providers-api-through-a-gateway.md),
    gateways, which run after the swap (§6 here).
  - [26-12-08-417](26-12-08-417-several-servers-share-one-postgresql-database-and-lease-what-only-one-may-do.md),
    several servers on one database, which §4's sessions are held against.

## Context

Checked against `main` at `62645be0d`.

A sentinel works because the credential travels. The sandbox sends
`Authorization: Bearer <sentinel>`, and the pool proxy finds the sentinel in
the client's exact set, authorizes the request against its routes, resolves the
value and writes it over the sentinel (`Swapper.Match`, `Swapper.Apply`,
`proxy/internal/secrets/secrets.go`). The sandbox never holds the credential.

AWS Signature Version 4 does not send its secret. The SDK in the sandbox
derives a signing key from the secret access key, then sends an HMAC over a
canonical form of the request: method, path, query, the headers it lists in
`SignedHeaders`, and a SHA-256 of the body:

```
Authorization: AWS4-HMAC-SHA256
  Credential=ASIA…/20261204/us-east-1/iam/aws4_request,
  SignedHeaders=content-type;host;x-amz-date;x-amz-security-token,
  Signature=<hex HMAC>
X-Amz-Date: 20261204T153000Z
X-Amz-Security-Token: <session token>
```

A sandbox holding a sentinel signs with the sentinel. Nothing the proxy writes
afterwards makes that signature valid. So the only way to hand a box AWS today
is 840's raw binding. The real access key ID, secret and session token sit in
the sandbox, and the proxy watches for them on the way out. The access key ID
and session token travel, so watching does catch them off their routes. The
secret never travels, so watching catches only a naive leak of it. 840 says
plainly that this is no boundary: a box holding the value can encode it, keep
it, or send it where the proxy cannot read.

What it is wanted for:

- **Agents testing against real AWS.** `ekristen/aws-nuke` has 7
  `//go:build integration` tests that create and remove real resources (IAM
  user, S3 bucket, KMS key, ECS, EFS, Lambda). A verify box should run some of
  them against a sandbox account without ever holding a key it could take
  elsewhere.
- **S3-compatible storage** (Cloudflare R2, MinIO, Backblaze B2, Google Cloud
  Storage's XML API with HMAC keys, DigitalOcean Spaces) authenticates with the
  same SigV4 and a static key pair. A release step that uploads artifacts to R2
  is the common case.
- **Attribution.** CloudTrail records the role session that called. A session
  per box makes "which box deleted this" an AWS question with an answer.

SigV4 is designed so that re-signing can be done this way. The signing key is
not the secret itself. It is a chain of HMACs, each step narrowing it:

```
kDate    = HMAC("AWS4" + secret, "20261204")
kRegion  = HMAC(kDate, "us-east-1")
kService = HMAC(kRegion, "iam")
kSigning = HMAC(kService, "aws4_request")
```

`kSigning` signs any request for one service in one region on one UTC day, and
nothing else. It cannot be turned back into the secret, or into a key for
another day, region or service.

## Decision

### 1. A secret type, `aws`, whose secret never leaves the server

An `aws` secret's sealed value holds, under `SecretValue.AWS`:

- `accessKeyId` and `secretAccessKey`: the source credential.
- `mode`: `assume-role` or `static`.
- With `assume-role`: `roleArn`, optional `externalId`, optional
  `sessionPolicy` (an inline policy, which can only narrow the role), optional
  `durationSeconds` (900 to 3600, default 3600), and `stsRegion` (default
  `us-east-1`, used for the regional STS endpoint).
- With `static`: nothing else. This is for S3-compatible providers, which have
  no STS, and for a person who chooses a long-lived IAM user key (§3 says
  what it reaches).

The server never puts `secretAccessKey`, or the secret of a session it mints,
into a resolve answer. What reaches a pool is §3's derived key.

`static` is offered and not the default. A project's own AWS account should use
`assume-role`: sessions expire, per-box attribution and tags need a session
(§4), and the source key needs only `sts:AssumeRole`, `sts:TagSession` and
`sts:SetSourceIdentity` on one role.

`stsRegion` is checked against the AWS region grammar
(`^[a-z]{2}(-[a-z]+)+-[0-9]+$`) on create and update. The STS URL is built
from it in code (`https://sts.<region>.amazonaws.com/`), so no person writes
any part of a URL the server sends to.

The mode is fixed at create. The access key ID sentinel's prefix says it
(`ASIA` for `assume-role`, `AKIA` for `static`, §2), and boxes already hold
sentinels of that shape. A value replaced with the other mode is refused;
signing the other way is another secret. The value checks refuse `allowRaw`
and a `format` on an `aws` secret, and the binding check refuses a raw
binding of one.

### 2. The sandbox holds sentinels shaped like AWS credentials

A box bound to an `aws` secret gets three sentinels: an access key ID
(`ASIA{base32:16}` for `assume-role`, `AKIA{base32:16}` for `static`), a
secret access key (40 base64 characters), and with `assume-role` a session
token. SDKs check none of them beyond shape.

Only the access key ID sentinel is minted and stored, as every sentinel is,
one row per variable. The other two are derived from it (`pkg/sigv4`:
`SecretKeySentinel`, `SessionTokenSentinel`), by the control plane that
delivers them and by the proxy that checks a signature with them. Sentinels
are not secret, so deriving them gives nothing away, and the store and the
pool's configuration keep one sentinel per binding. The key ID's prefix says
whether a session token comes with it.

An `aws` binding is delivered in a variable ending `ACCESS_KEY_ID`, and the
other two beside it with the prefix carried over: `AWS_ACCESS_KEY_ID` brings
`AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN`, `R2_ACCESS_KEY_ID` brings
`R2_SECRET_ACCESS_KEY`. A binding in any other variable is refused. Region is
not a secret, and stays the box's own configuration. A shared credentials
file with a profile per binding is deferred: variables reach every SDK and
CLI.

The two companions are the `aws` binding's, not variables of their own:

- **No other binding stands in one.** A binding at a companion's variable
  on a target an `aws` binding is at, or an `aws` binding on a target where
  another binding holds one of its companions, is refused, whichever is
  written first. Half a credential is never useful.
- **Across levels, the companions win.** Where a box's bindings come from
  more than one level (a project's binding at `R2_SECRET_ACCESS_KEY`, a
  box's `aws` binding at `R2_ACCESS_KEY_ID`), the `aws` binding delivers its
  companions, and the other binding is not delivered at that variable. Today
  a variable a binding of its own holds would keep that binding's sentinel,
  and signing would fail at the proxy with no reason given.
- **The credentials protocol shows them.** `agentcreds.Credential` gains
  `Companions`, the variables delivered beside `EnvVar`. The list and
  environment-read calls return them with the credential, and the
  environment read sets all three. A request names the key ID's variable
  alone; its companions follow from it.

`Companions` is what the type gives, not a field a person sets. A secret that
is several values, each in a variable of its own and each swapped, is a
different thing (rejected below), and an `aws` binding does not swap its
companions.

The proxy reads a sentinel as an access key ID from where it stands in the
request, not from a group in its configuration. Each has a role:

- **The access key ID sentinel** identifies the binding. It appears in the
  `Credential=` of `Authorization`, or `X-Amz-Credential` of a presigned
  query, and the existing exact-set match finds it there.
- **The session token sentinel** is replaced by the real session token, as a
  signed header, while re-signing (§5). It is never swapped on its own.
- **The secret access key sentinel** should never appear in a request. One
  that does is refused and audited as blocked
  (`sigv4: secret key sentinel sent`). Something is misusing it, and nothing
  legitimate puts a secret access key on the wire.

### 3. The pool is handed a derived signing key, never a secret

A resolve for an `aws` sentinel names a scope: a date, region and service.
`ResolveRequest` gains `Scope`. The proxy chooses the scope's date from its
own clock (§5 step 4); region and service are the request's. The server
answers with:

- the real access key ID,
- the session token (`assume-role` only),
- `kSigning` for that scope,
- an expiry: the earliest of the session's expiry, the end of the scope's
  UTC day, and the binding's expiry.

`ResolveResult` gains a `SigV4` field for this. `Value` stays empty. The
answer comes through `ResolveSandboxSecret`, the door a swap's value takes:
the binding is read through `resolution` and handed out through `handOut`,
and the host is checked against the sentinel's grants as for any swap. The
handler only encodes the grant. The proxy caches it by
`(client, sentinel, host, scope)`. The host stays in the key because a
credential is authorized per destination, and a grant for one host is never
served for another.

**The scope is the server's to bound, not the pool's.** A compromised pool
could ask for any scope, and §7's check in the proxy is no fence against the
pool that runs it. So the server refuses a scope that does not fit the
resolve:

- **Date**: the server's own UTC day. Within 15 minutes of midnight, the day
  on the other side of it is taken too, for clock skew between pool and
  server. No other date is answered.
- **Region**: for an AWS host, the one it serves, by §7's rule. Another
  host (an S3-compatible store) names no region, and §7 leaves it free.
- **Service**: the one the resolve's host serves, by §7's rule: for an AWS
  host its service, and for any other host `s3`.

The host is the pool's word too, but it must fall on the binding's routes,
as any resolve's must. So a compromised pool gets, at most, a key for a host
a route already names, for the region and service that host serves, for
today. A route of `*.amazonaws.com` is a person allowing every service and
region; the narrowing is as wide as the routes.

What a compromised pool learns is therefore one service, one region and one
day, plus a session token that is useless without a signing key. For
`assume-role` that is less than the session's full secret, which would sign
for every service and region the role allows.

A key for a day also signs presigned URLs. A presigned URL is valid for up to
7 days from its date (`X-Amz-Expires` at most 604800), so a pool holding a
`static` key's `kSigning` for today can make URLs for that service and region
that work for a week. For `assume-role` a presigned URL stops working when
its session expires, at most an hour. This is the reach of a `static` key short
of not holding it, and part of why `assume-role` is the default.

### 4. Sessions are minted per box, and carry the box

`assume-role` sessions are minted per box, not per secret or per binding (a
binding on a harness config or the project covers many boxes). A per-box
session carries the box to AWS:

- `RoleSessionName` is the box's name, cut to AWS's 64 characters. CloudTrail
  shows it on every call. It is for people to read, and names can repeat.
- `SourceIdentity` is the box's ID. AWS keeps it through role chaining, and
  the box cannot change it.
- Session tags: `discobox-box`, the box's **ID**, and `discobox-project`,
  the project's ID. Both are in `TransitiveTagKeys`, so they carry through a
  chained `AssumeRole`, which cannot set them to other values. Tags a binding
  names are deferred.

With both, a role's policy can require `aws:RequestTag/discobox-box` to equal
`${aws:PrincipalTag/discobox-box}` on create, and `aws:ResourceTag/discobox-box`
to equal it on delete. A box can then delete only what it made. A box cannot chain into
another role (§7.1), and transitive tags are the fence behind that: a session
chained from a box's session at all still carries the box, and cannot set
the tag to another box's ID. With the name in place of the ID, two boxes
that share a name would share the tag.

**Every session's policy denies the actions that return credentials** (§7.1).
The server attaches a session policy to every `AssumeRole` it makes. With no
`sessionPolicy`, it is an allow of everything (the role still bounds it) plus
§7.1's deny. With a person's `sessionPolicy`, §7.1's deny statement is added
to it. Either way AWS, not the proxy, enforces the deny. A person's policy
with the deny added must fit STS's 2048-character limit. One that does not
fit is refused on create and update, saying so.

**The server mints in code, and no person writes where it sends.** 957 §1
removed the `exchange` type because it sent a person's template to a URL they
wrote, from the server's own network position, and needed its own fence
against that. Here nothing is a person's: the URL is built from a validated
region (§1), the request is `AssumeRole` built by code, and the client follows
no redirect (`tokenHTTPClient`, as OAuth refresh uses). It narrows 957 §1 to
this.

**Sessions live in each server's memory.** They are keyed by `(secret, value
generation, box)`, and never sealed into the secret's row or any other
persisted state. A replaced value mints anew. Within one server, concurrent
resolves of one key wait for one mint. A session within five minutes of its
expiry is minted again on resolve. It is not OAuth's renewal, and does not go
through `ensureFresh`. The mint runs on a context detached from the
resolve's (`context.WithoutCancel`), bounded by its own timeout, as `renew`
does, so a pool that drops the request does not abandon a mint half done.

Several servers on one database (26-12-08-417) do not share sessions, and
mint under no lease. This is deliberate:

- **A lease buys nothing here.** OAuth renewal takes
  `secret-renewal/<secret>` because two refreshes can spend one refresh
  token, and the loser is locked out. Two `AssumeRole` calls are two valid
  sessions with the same name and tags, and neither spends anything.
- **Sharing would mean storing the session.** A session another server could
  read would be a session secret in the database. Keeping it in memory keeps
  every persisted copy of an `aws` value down to the source key.
- **The cost is STS calls.** Each server that resolves for a box mints its
  own session for it. A rolling restart mints again for the boxes the
  restarted server serves, one call each. `AssumeRole`'s quotas are far
  above that.

A box a session cannot be minted for (the role's trust policy refuses the
tags, say: STS answers a 4xx with a code) is denied, and the refusal is
logged with STS's code. Recording it as `refresh-failed` against the secret
is deferred. Any other failure is no answer, and the pool holds the request.

### 5. The proxy signs exactly what the sandbox signed

For a request whose `Authorization` names an `aws` access key ID sentinel, the
proxy:

1. **Authorizes** it against the binding's routes, as any request is (880 §4),
   before resolving anything. The request it judges is the one the sandbox sent.
2. **Builds the canonical request** from the sandbox's own `SignedHeaders`, its
   path, its query, and the payload hash (§5.1). It **verifies the sandbox's
   signature** against it, using the secret key sentinel, which the proxy
   holds. Sentinels are not secret.
3. **Refuses** a request whose signature does not verify (403,
   `sigv4: canonical request differs`). Either the proxy canonicalizes
   differently from the SDK, or the request was changed after it was signed.
   Either way, signing it would sign something the sandbox did not mean. The
   refusal surfaces a canonicalization bug as a proxy refusal with a reason,
   rather than as AWS's opaque `SignatureDoesNotMatch`.
4. **Chooses the date, then resolves for it.** The proxy takes the date from
   its own clock: `X-Amz-Date`, and the date in the scope it resolves (§3) and
   writes into `Credential=` (or `X-Amz-Credential`). The two always agree,
   which AWS requires, so a request the box signed at 23:59:59 and the proxy
   sends at 00:00:01 is signed for the new day, and a box whose clock is off is
   corrected, not refused. It sets `X-Amz-Security-Token` to the real session
   token, and replaces `Signature=`. The same `SignedHeaders` are signed.

   For `static`, a request carrying any session token is refused
   (`sigv4: a long-lived key sent a session token`), not stripped of it. The
   header is in `SignedHeaders`, so taking it out would sign something the box
   did not. A box sends one when it holds a stale `AWS_SESSION_TOKEN` of its
   own. For `assume-role`, a session token other than the delivered sentinel is
   refused the same way.

This is the invariant the decision rests on: **the proxy signs nothing the
sandbox did not sign.** It neither widens nor reorders `SignedHeaders`, and it
signs no header it added.

Canonicalization is written here (`pkg/sigv4`, shared by the proxy and the
server's own STS signing), not taken
from `aws-sdk-go-v2`'s signer. That signer chooses its own `SignedHeaders`, and
step 2 must reproduce the sandbox's. The code is tested against AWS's published
SigV4 test suite, and against the SDK's signer for each service the
integration tests reach. S3's exception is kept: its path is URI-encoded once,
where every other service encodes twice.

#### 5.1 The payload hash

- **`X-Amz-Content-Sha256` present** (S3 and S3-compatible APIs): its value is
  the payload hash, as the service will check it. Three values are taken, and
  nothing else: a hex SHA-256, `UNSIGNED-PAYLOAD`, and
  `STREAMING-UNSIGNED-PAYLOAD-TRAILER` (the default for current SDKs' S3
  uploads over HTTPS). With these, the body streams through unread, and
  `Expect: 100-continue` is passed on as it is today. Any other value is
  refused (`sigv4: payload hash not supported`), so a form the proxy does not
  know fails at the proxy with a reason, not at AWS with
  `SignatureDoesNotMatch`.
- **Absent** (every non-S3 API): the proxy hashes the body. Read whole and
  spooled up to `sigv4BodyLimit` (16 MiB). Past that, or of undeclared length,
  the request is refused 413 (`sigv4: body too large to sign`). An
  `Expect: 100-continue` here is answered by the proxy, which needs the body
  before it can send headers upstream. Non-S3 request bodies are small. The
  exception is `lambda:UpdateFunctionCode` with an inline zip, which should go
  through S3.
- **Signed streaming** (`STREAMING-AWS4-HMAC-SHA256-PAYLOAD` and its
  `-TRAILER`): each chunk's signature chains from the one before. Re-signing
  means re-framing the `aws-chunked` body chunk by chunk. It is refused in this
  decision (`sigv4: signed streaming not supported`), and §8 says when to
  revisit. Over HTTPS, current SDKs do not choose it by default.
- **Signed event streams** (`STREAMING-AWS4-HMAC-SHA256-EVENTS`: Transcribe
  streaming, Lex, Bedrock's bidirectional streams) sign each event the same
  chained way, and are refused with the same reason. §8 defers them with
  signed streaming.

#### 5.2 Presigned requests

A request signed in its query (`X-Amz-Algorithm`, `X-Amz-Credential`,
`X-Amz-Signature`) is verified and re-signed the same way, in the query. A
presigned URL the sandbox hands to something outside it carries the sentinel
and fails. That is intended: a presigned URL is a bearer capability, and
minting a real one would hand the credential's reach out of the box.

### 6. What the proxy does around it

- **Gateways.** A gateway rewrites the request after the swap, in
  `roundTrip`. A signed host that a gateway then changes is a signature AWS
  will refuse. A re-signed request that a gateway matches is refused
  (`sigv4: gateway would change a signed request`).
- **Retry.** AWS answers a dead credential with 400 or 403 and an error code
  (`x-amzn-ErrorType`, or the code in an XML or JSON body), not 401. A
  re-signed request is neither retried nor reported, which narrows 539 §3
  for it: sessions are minted again before they expire, and keys are held no
  longer than their scope's day. Nor could it be resent as the swap's retry
  is: the request the box sent cannot be rebuilt from what the proxy holds.
  Mapping `ExpiredToken`, `ExpiredTokenException` and `InvalidClientTokenId` to
  a forced renewal and one resend is deferred until one is seen in use.
- **Cache.** A re-signed request's response is never cached: its key would
  outlive a session, and AWS answers vary with who asked.
- **Audit.** The row records the request with the headers the proxy wrote
  redacted (`Authorization`, `X-Amz-Date`, `X-Amz-Security-Token`), the secret
  it spent, and for a presigned request the URL as the sandbox sent it. Its
  response is an exchange: its body is never spooled, it is never cached, and
  its headers are redacted.
- **Echoes.** AWS repeats real values in what it answers: S3's
  `SignatureDoesNotMatch` names the real access key ID and returns a
  `CanonicalRequest` that holds the real `x-amz-security-token`. So the real
  access key ID and session token, raw and URL-encoded, are the request's
  echoes (`Result.Echoes`), as a body swap's values are, and are redacted
  from everything the exchange carries afterwards. Real values never reach
  an audit row, a spool or a cache key (`proxy/REVIEW.md`). Recording the
  scope and `RoleSessionName` in the row, to join it with CloudTrail, is
  deferred; the trace span carries the scope.

### 7. Routes are hosts and paths, and a host fixes region and service

Routes are unchanged. A host-level route reaches a service and region:
`iam.amazonaws.com`, `s3.us-east-1.amazonaws.com`,
`*.s3.us-east-1.amazonaws.com` for virtual-hosted buckets, or
`<account>.r2.cloudflarestorage.com`.

One rule, in `pkg/sigv4`, says what region and service a host serves. The
server holds a resolve's scope to it (§3), which is the boundary. The proxy
runs the same rule before resolving (`sigv4: scope does not match host`), so
a box's mistake is refused with a reason and costs no resolve.

- **An AWS host** ends in `amazonaws.com`, `amazonaws.com.cn` or `api.aws`.
  - **Region**: the first label shaped like a region
    (`^[a-z]{2}(-[a-z]+)+-[0-9]+$`), or the region in an `s3-<region>`
    label. That covers the regional, dash, dualstack, FIPS, access point and
    VPC endpoint forms (`s3.dualstack.us-west-2.amazonaws.com`,
    `x.s3-accesspoint.us-west-2.amazonaws.com`,
    `vpce-….s3.us-west-2.vpce.amazonaws.com`).
  - **A host with no region label is global**, and takes its partition's
    region: `us-east-1` under `amazonaws.com`, `cn-north-1` under
    `amazonaws.com.cn`. A short table names the global hosts AWS signs
    elsewhere (`globalaccelerator.amazonaws.com` at `us-west-2`,
    `iam.us-gov.amazonaws.com` at `us-gov-west-1`). `iam.amazonaws.com` is
    `us-east-1`. `<bucket>.s3.amazonaws.com` is `us-east-1` too: a bucket
    elsewhere answers the global endpoint with its region, and the SDK
    resends to the regional host, which is then held to that region.
  - **Service**: the label before the region, or a global host's first
    service label, after a bucket or access point prefix. A table in
    `pkg/sigv4` names where AWS's signing name differs from the label:
    `email` signs as `ses`, `bedrock-runtime` and `bedrock-agent-runtime` as
    `bedrock`, `data.iot` as `iotdata`, `s3-control` and `s3-accesspoint` as
    `s3`. A scope for any other service is refused, naming both. A service
    whose signing name differs from its label and is not in the table fails
    closed, and is added when it is first needed.
- **Any other host** is an S3-compatible store or a custom domain. Its
  region is not read (R2 signs `auto`, MinIO `us-east-1`), and its service
  must be `s3`. A custom domain for API Gateway (`execute-api`) is therefore
  refused; it is deferred with §8's other forms. A person binds an AWS key to
  AWS's own hosts. A route sending one to another host reaches `s3` at AWS in
  any region, and this decision does not narrow that.

Which actions a box may call stays IAM's decision (the role, the session
policy, and the SCPs on the account), with one exception, §7.1. Matching on
the AWS operation in a route (`aws=iam:CreateUser`) is §8's.

#### 7.1 Actions that return credentials are refused

Some actions answer with credentials: a key, a session, or a password. Any
one of them, sent with a sentinel and re-signed by the proxy, would hand the
box a real credential usable anywhere, for up to 36 hours or, for an access
key, forever. That defeats the decision, so this ADR does not leave it to
each person's policy. These are refused:

| Action | What it returns |
|---|---|
| `sts:AssumeRole` | A chained role's session. |
| `sts:GetSessionToken`, `sts:GetFederationToken` | A session, up to 36 hours (callable with a long-lived key). |
| `iam:CreateAccessKey` | A long-lived key. |
| `iam:CreateLoginProfile`, `iam:UpdateLoginProfile` | A console password. |
| `iam:CreateServiceSpecificCredential`, `iam:ResetServiceSpecificCredential` | A service password (CodeCommit, Keyspaces). |
| `s3express:CreateSession` | A directory bucket's session. |

They are refused twice, because each fence covers what the other cannot:

- **By AWS, for `assume-role`**: every session's policy denies them (§4).
  This holds however the action is spelled, and whatever the proxy fails to
  read.
- **By the proxy, for both modes** (`sigv4: action returns credentials`,
  403). For `static`, it is the only fence. The proxy reads the operation
  from the `Action=` of the query or of a form body, which §5.1 already reads
  whole for a non-S3 request; from `X-Amz-Target`; and, for
  `s3express:CreateSession`, from a request signed for `s3express` with the
  `session` query. A person who stores a `static` key should deny these in
  the key's own policy too.

What this costs: a box cannot chain into another role, or create an IAM
user's access key (an `aws-nuke` test that does needs a raw binding, 840, on
a key of its own). S3 Express directory buckets cannot be used, since their
SDKs open a session first; §8 defers them.

What it leaves: tokens that a service issues for itself, scoped to that
service, such as `ecr:GetAuthorizationToken` (a registry password, 12
hours) and `codeartifact:GetAuthorizationToken`. `docker login` to ECR needs
the first. They reach one service as far as the role allows, and IAM decides
whether a box may have them.

### 8. Not decided here

Each needs an ADR of its own:

- **Operation-level routes** (`aws=SERVICE:ACTION`), as `graphql=` and `mcp=`
  match what a body does. The operation is spelled four ways, by protocol: the
  `Action=` of a query or form body (IAM, STS, EC2, SQS), `X-Amz-Target`
  (JSON: DynamoDB, KMS, ECS), a REST method and path (S3, Lambda), and
  `/service/S/operation/O` (Smithy RPC v2 CBOR). Worth it once boxes are given
  roles broader than their tasks. Until then IAM decides.
- **Signed streaming payloads and signed event streams** (§5.1). Revisit
  when a tool the pipeline needs sends them over HTTPS, or a provider
  requires them.
- **S3 Express directory buckets** (§7.1). Their sessions are credentials the
  box would hold. Revisit with a design that mints the session at the server
  and swaps it, as §4 does for a role.
- **Hosts §7 cannot read**: a custom domain for API Gateway, or any
  `execute-api` host not under `amazonaws.com`. Revisit with a way for a
  person to declare the region and service a host signs for.
- **SigV4a** (`AWS4-ECDSA-P256-SHA256`), for S3 Multi-Region Access Points and
  global endpoints. Its key is derived from the secret alone, with no date,
  region or service. A derived key would therefore reach as far as the secret,
  and §3's narrowing does not hold. Revisit with a need, and with a design that
  keeps the key at the server.
- **A source credential that is not a stored key** (see the next section): web
  identity, with discobox as an OIDC issuer, or IAM Roles Anywhere.
- **What re-signing leaves to 840.** Raw bindings stay for what this cannot
  serve: signed streaming, SigV4a, and a protocol that is not HTTP (an RDS IAM
  auth token is a presigned SigV4 string used as a database password over the
  Postgres or MySQL wire protocol). They are a separate `token` secret with
  `allowRaw`, as today. An `aws` secret is never raw: its value checks refuse
  `allowRaw` on it, and the binding check refuses a raw binding of it (§1).

## Other signatures and exchanges, and where each belongs

There are two mechanisms here, and they solve different problems:

- **Re-signing at the proxy**: a request is signed per request with a key, so
  there is nothing to swap. The proxy has to sign.
- **Minting at the server**: a key that signs is traded for a short-lived
  bearer token, and from then on the existing sentinel swap carries it. A
  GitHub App installation token would be this for GitHub. §4's AssumeRole is
  this for AWS.

Minting is cheaper wherever a provider offers it, because the proxy then needs
nothing new. Re-signing is only for providers whose every request is signed.

| Scheme | Mechanism | Who uses it | Verdict |
|---|---|---|---|
| AWS SigV4, S3-compatible SigV4 | Re-sign | AWS, R2, MinIO, B2, GCS XML (HMAC), Spaces | **This ADR.** |
| AWS STS AssumeRole | Mint | AWS | **This ADR** (§4), as the session source. |
| AWS SigV4a | Re-sign | S3 MRAP, global endpoints | Deferred (§8). |
| **OIDC issuer / workload identity federation** | Mint, with no stored key | AWS `AssumeRoleWithWebIdentity`, GCP Workload Identity Federation, Azure federated credentials, Vault JWT auth | **Recommended next.** The server signs a short JWT per box (claims: box, project, persona), and the cloud trusts discobox's issuer. Nothing long-lived is stored at all, and a cloud's trust policy can name the box's claims. The cost: the issuer's discovery document and JWKS must be fetchable over public HTTPS by the cloud provider. A server on a tailnet can publish them to static hosting (a bucket) and keep its signing key private. That deployment question is most of the ADR. It becomes §1's third `mode`, `web-identity`. |
| GCP service account key | Mint (RS256 JWT assertion → `oauth2.googleapis.com/token`, `jwt-bearer` grant → 1 h access token) | GCP APIs | **Recommended**, unless the OIDC issuer comes first and replaces it. Sign a JWT, trade it, and swap the bearer: the shape a GitHub App installation token has, and it would share that JWT code. |
| OAuth 2.0 client credentials (`client_secret`, or `private_key_jwt` per RFC 7523) | Mint | Entra ID (Azure ARM, Graph, Storage), Auth0, Okta, Salesforce, Zoom S2S, most SaaS machine-to-machine | **Recommended**, as a grant of the existing `oauth` type rather than a new type. It is renewed by running the grant again, since there is no refresh token. The token URL is person-written, as `oauth`'s already is, so it keeps the fences `oauth` has. One ADR covers a long list of providers. |
| Azure Storage Shared Key | Re-sign (HMAC-SHA256 over canonicalized headers) | Azure Blob, Queue, Table | **No.** Azure's own advice is Entra ID bearer tokens, which the client-credentials row covers. |
| Azure SAS token | Swap (a query parameter) | Azure Storage | **Should work today** as a query sentinel. The `sig` parameter is the secret, and 880's query swap writes it. Untested. |
| GitHub App installation | Mint | GitHub | Its own ADR. |
| Signed-JWT bearer (minted locally, sent as the bearer) | Mint | App Store Connect (ES256, ≤ 20 min), Google Play, some self-signed Google API JWTs | Later, per provider, on the JWT code a GitHub App's mint would bring. Not a generic recipe: 957's reason stands. |
| OAuth 1.0a (HMAC-SHA1) | Re-sign | X API user context, a few older APIs | **No**, until something in the pipeline needs one. |
| HTTP Message Signatures (RFC 9421; draft-cavage for ActivityPub) | Re-sign | ActivityPub, a few newer APIs | **No**, for now. Revisit if a provider in use adopts it. |
| **SSH and Git commit signing** | Signing agent (not HTTP) | `git commit -S`, git over SSH | **Recommended**, separately. The key stays at the pool, and the box gets an `ssh-agent` socket that signs on request and never yields the key: the same property as this ADR, by another channel. Today a persona's signing key (`bob-ssh-signing`) is a raw secret in the box. An agent socket would also see, and could audit, every signature. |
| RDS / Aurora IAM auth | Mint (presigned SigV4 token, 15 min) | Postgres and MySQL wire protocol | Raw, via 840. The proxy does not read database protocols. |
| Vault dynamic secrets | Mint (by Vault) | Any backend Vault fronts | Out of scope. A project running Vault can point a `token` secret's refresh command at it. |

## Alternatives rejected

- **Raw bindings only (840).** They work today, and §8 keeps them for what this
  cannot serve. But the sandbox holds the secret, and 840 says the watch is not
  a boundary. For an agent running code it wrote against an AWS account, the
  credential is the boundary.
- **A pool-hosted AWS endpoint that the box sends unsigned requests to**, with
  `AWS_ENDPOINT_URL` pointed at it. SDKs refuse to send without credentials,
  each service needs its own endpoint mapping, and S3's virtual-hosted
  addressing puts the bucket in the host, which an endpoint override breaks.
  It also teaches every tool in the box something non-standard. Signing with
  sentinels needs nothing of the tools.
- **A sidecar signer** (`aws-sigv4-proxy` and the like) that the box sends
  unsigned requests to. It is outside the sealing, routes, audit and rejection
  handling the secret path has, and the pool proxy would have to trust what it
  signs. It also needs a box whose tools send unsigned requests.
- **Re-signing without verifying the sandbox's signature.** It is simpler,
  but the proxy would then sign whatever canonical form it arrived at. A
  canonicalization bug would sign something other than what the box meant, or
  fail at AWS with nothing in the audit to say why. Verification costs one
  extra HMAC chain over a key that is not secret.
- **Handing the pool the session's secret** rather than §3's derived key. It is
  simpler for the cache, since there is no scope. But a pool, which runs
  sandboxes, would hold a key for every region and service the role allows.
- **One session per secret.** It is fewer mints, but it loses per-box
  CloudTrail attribution and per-box ABAC, which are most of why a session is
  worth having.
- **A secret of several values, each a variable of its own.** It would make
  the companions (§2) a general field list: a secret type declares named
  fields, and a binding delivers each in a variable. But it does not fit
  AWS: each field there would be a sentinel swapped for its value, and an
  `aws` binding swaps none of its companions. The secret key's sentinel is
  only there to sign with, and the session token is replaced with one minted
  per box. AWS would still need its own code. It would also replace one
  binding per variable (880, 939), which rebinding (26-11-19-927) and harness
  sign-ins (26-12-15-359) build on. Revisit when a second credential needs
  several variables that are each swapped (a database user and password, an
  OAuth client ID and secret). §2's companions can then become that type's
  declared fields, and nothing a box sees changes.
- **A session lease across servers**, as OAuth renewal has (§4). Two mints
  spend nothing, so a lease would only make a resolve wait on another
  server's STS call, and sharing its result would store a session secret.
- **The `credential_process` hook**, asking the pool for credentials from
  inside the box. It still hands the sandbox a real secret.

## Consequences

- `aws` is a new value in every secret `type` enum. The API validates the enum
  on the way out as well as in, so a listing that holds one fails to
  serialize on a server or CLI that does not know it. An older CLI fails on
  such a listing, so CLI and server release together.
- **Several servers**: an older server beside a new one fails a project's
  whole secret listing once an `aws` secret exists. So upgrading onto the
  release that brings `aws`, and rolling back from it, stops every server
  first, as the move of the API under `/api` does (`server/DESIGN.md`
  "Several Servers on One Database"). A rollback with `aws` secrets stored
  leaves the older server unable to list that project's secrets until they
  are deleted.
- The control plane calls STS, and the proxy holds per-scope signing keys and
  session tokens in its cache. Neither holds anything that signs beyond one
  service, region and day.
- A role used with `assume-role` must trust the source key's principal for
  `sts:AssumeRole`, `sts:TagSession` and `sts:SetSourceIdentity`, and the
  source key's own policy must allow the same three. Without them, minting is
  refused: a denial, logged with STS's code (§4). The CLI's create check mints
  once and says which permission is missing.
- Every non-S3 AWS request costs the proxy a body hash and up to 16 MiB of
  spool. S3 traffic with a declared hash streams as before.
- The proxy now verifies a cryptographic signature. A canonicalization
  disagreement with an SDK fails closed, with a reason, and the AWS test suite
  is a required test.
- A service whose signing name differs from its host's label, and is not yet
  in §7's table, is refused until it is added.
- 840's raw path for AWS keys becomes the exception. `docs` for AWS in
  discobox should lead with `aws` secrets.

## References

- Signature Version 4 signing process, and deriving the signing key:
  https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_sigv.html
- Creating a signed request (the canonical request, step by step):
  https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_sigv-create-signed-request.html
- The SigV4 test suite: locate AWS's current published copy when writing the
  fixtures (not linked here, as its location has moved).
- S3 payload signing options (`x-amz-content-sha256`, streaming, trailers):
  https://docs.aws.amazon.com/AmazonS3/latest/API/sig-v4-header-based-auth.html
- AssumeRole (session policy, tags, source identity, session name):
  https://docs.aws.amazon.com/STS/latest/APIReference/API_AssumeRole.html
- Session tags and ABAC: https://docs.aws.amazon.com/IAM/latest/UserGuide/id_session-tags.html
- Source identity: https://docs.aws.amazon.com/IAM/latest/UserGuide/id_credentials_temp_control-access_monitor.html
- AssumeRoleWithWebIdentity: https://docs.aws.amazon.com/STS/latest/APIReference/API_AssumeRoleWithWebIdentity.html
- GCP OAuth 2.0 for server-to-server (JWT bearer grant): https://developers.google.com/identity/protocols/oauth2/service-account
- OAuth 2.0 client credentials (RFC 6749 §4.4), and JWT client assertions (RFC 7523).
- HTTP Message Signatures (RFC 9421).
