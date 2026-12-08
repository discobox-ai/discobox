# 26-12-04-798 — A secret may be AWS credentials the pool proxy signs with

- **Status**: Proposed (would narrow
  [26-10-27-840](26-10-27-840-a-binding-may-hand-over-the-raw-value-held-in-memory-and-watched-for-at-the-proxy.md)
  §Context's "a program that signs with it … AWS secret keys" to the cases §8
  leaves to it. It would follow
  26-12-01-109
  (proposed) in renewing by code, dispatched by type)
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
  - 26-12-01-109
    (proposed), the same shape for GitHub: the server holds a key that signs,
    and only what it mints leaves.
  - [0011](0011-oauth-secrets-refresh-server-side-on-resolve.md),
    [0059](0059-a-rejected-swapped-credential-is-retried-once.md),
    [26-10-14-482](26-10-14-482-a-sentinel-the-control-plane-could-not-resolve-is-never-sent.md),
    renewal on resolve, the one retry, and an unresolved credential never sent.
  - [26-10-16-470](26-10-16-470-a-project-may-route-a-providers-api-through-a-gateway.md),
    gateways, which run after the swap (§6 here).

## Context

Checked against `main` at `d67c897`.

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
  no STS, and for a person who chooses a long-lived IAM user key (see §9).

The server never puts `secretAccessKey`, or the secret of a session it mints,
into a resolve answer. What reaches a pool is §3's derived key.

`static` is offered and not the default. A project's own AWS account should use
`assume-role`: sessions expire, per-box attribution and tags need a session
(§4), and the source key needs only `sts:AssumeRole` on one role.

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
CLI, and need no change to `agentcreds.Credential`.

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

A resolve for an `aws` sentinel names a scope: the date, region and service
from the request's credential scope. `ResolveRequest` gains `Scope`. The server
answers with:

- the real access key ID,
- the session token (`assume-role` only),
- `kSigning` for that scope,
- an expiry: the session's expiry, or for `static` the end of the scope's UTC
  day, whichever comes first.

`ResolveResult` gains a `SigV4` field for this. `Value` stays empty. The resolve
handler's single path today (`Value.Token`, `server/internal/handlers/secrets.go`)
gains a branch for the type. The proxy caches by `(client, sentinel, scope)`.

What a compromised pool learns is a key for one service, one region and one
day, plus a session token that is useless without a signing key, and only for
the scopes its boxes asked for. For `static` that is the most that can be done
with a long-lived key short of not holding it. For `assume-role` it is less
than the session's full secret, which would sign for every service and region
the role allows.

### 4. Sessions are minted per box, and carry the box

`assume-role` sessions are minted per box, not per secret or per binding (a
binding on a harness config or the project covers many boxes). This departs
from 109 §5, where one installation token is shared by every box. AWS gives a
per-box session something a GitHub token cannot carry:

- `RoleSessionName` is the box's name, cut to AWS's 64 characters. CloudTrail
  shows it on every call.
- `SourceIdentity` is the box's ID. AWS keeps it through role chaining, and the
  box cannot change it.
- Session tags: `discobox-box` and `discobox-project`. Tags a binding names
  are deferred. A role's policy can require
  `aws:RequestTag/discobox-box` to equal `${aws:PrincipalTag/discobox-box}` on
  create, and `aws:ResourceTag/discobox-box` to equal it on delete. A box can
  then delete only what it made.

The server signs `sts:AssumeRole` itself, in code, to the STS endpoint of
`stsRegion` (`sts.<region>.amazonaws.com`). No person writes the URL, so 957's
fences are met as 109 §4 meets them: a fixed endpoint, no redirects
(`tokenHTTPClient`), and the request built by code.

Minted sessions are held in the server's memory, keyed by `(secret, value
generation, box)`, and are not sealed into the secret's row. A restart
re-mints, and a replaced value mints anew. Two server replicas may each mint,
and two sessions are two valid sessions. A session within five minutes of its
expiry is minted again on resolve; it is not OAuth's renewal, and does not go
through `ensureFresh`.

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
4. **Resolves** the scope's key (§3), sets `X-Amz-Security-Token` to the real
   session token (or removes it for `static`), sets `X-Amz-Date` to the proxy's
   own clock, and replaces `Credential=` and `Signature=` in `Authorization`.
   The same `SignedHeaders` are signed. A sandbox whose clock is off is
   corrected, not refused.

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
  the payload hash, as the service will check it. That is a hex hash,
  `UNSIGNED-PAYLOAD`, or `STREAMING-UNSIGNED-PAYLOAD-TRAILER` (the default for
  current SDKs' S3 uploads over HTTPS). The body streams through unread, and
  `Expect: 100-continue` is passed on as it is today.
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
  re-signed request is neither retried nor reported: sessions are minted again
  before they expire, and keys are held no longer than their scope's day.
  Mapping `ExpiredToken`, `ExpiredTokenException` and `InvalidClientTokenId` to
  a forced renewal and one resend is deferred until one is seen in use.
- **Cache.** A re-signed request's response is never cached: its key would
  outlive a session, and AWS answers vary with who asked.
- **Audit.** The row records the request with the headers the proxy wrote
  redacted (`Authorization`, `X-Amz-Date`, `X-Amz-Security-Token`), the secret
  it spent, and for a presigned request the URL as the sandbox sent it. Its
  response is an exchange: never cached, its headers redacted. Recording the
  scope and `RoleSessionName` in the row, to join it with CloudTrail, is
  deferred; the trace span carries the scope.

### 7. Routes are hosts and paths, and IAM is the action boundary

Routes are unchanged. A host-level route reaches a service and region:
`iam.amazonaws.com`, `s3.us-east-1.amazonaws.com`,
`*.s3.us-east-1.amazonaws.com` for virtual-hosted buckets, or
`<account>.r2.cloudflarestorage.com`. The proxy also refuses a request to an
`amazonaws.com` host whose region label is not the credential scope's
(`sigv4: scope does not match host`), so a key is asked for only for the region
the request goes to. The service is not matched to the host: a signing name
often differs from its endpoint's label (`ses` at `email.…`, `execute-api` at
an API's own host), and a key for one service signs nothing another accepts.

Which actions a box may call stays IAM's decision: the role, the session
policy, and the SCPs on the account. Matching on the AWS operation in a route
(`aws=iam:CreateUser`) is §8's.

### 8. Not decided here

Each needs an ADR of its own:

- **Operation-level routes** (`aws=SERVICE:ACTION`), as `graphql=` and `mcp=`
  match what a body does. The operation is spelled four ways, by protocol: the
  `Action=` of a query or form body (IAM, STS, EC2, SQS), `X-Amz-Target`
  (JSON: DynamoDB, KMS, ECS), a REST method and path (S3, Lambda), and
  `/service/S/operation/O` (Smithy RPC v2 CBOR). Worth it once boxes are given
  roles broader than their tasks. Until then IAM decides.
- **Signed streaming payloads** (§5.1). Revisit when a tool the pipeline needs
  sends them over HTTPS, or a provider requires them.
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
  `allowRaw`, as today. An `aws` secret is never raw: `guardAllowRaw` refuses
  it.

## Other signatures and exchanges, and where each belongs

There are two mechanisms here, and they solve different problems:

- **Re-signing at the proxy**: a request is signed per request with a key, so
  there is nothing to swap. The proxy has to sign.
- **Minting at the server**: a key that signs is traded for a short-lived
  bearer token, and from then on the existing sentinel swap carries it. 109 is
  this for GitHub. §4's AssumeRole is this for AWS.

Minting is cheaper wherever a provider offers it, because the proxy then needs
nothing new. Re-signing is only for providers whose every request is signed.

| Scheme | Mechanism | Who uses it | Verdict |
|---|---|---|---|
| AWS SigV4, S3-compatible SigV4 | Re-sign | AWS, R2, MinIO, B2, GCS XML (HMAC), Spaces | **This ADR.** |
| AWS STS AssumeRole | Mint | AWS | **This ADR** (§4), as the session source. |
| AWS SigV4a | Re-sign | S3 MRAP, global endpoints | Deferred (§8). |
| **OIDC issuer / workload identity federation** | Mint, with no stored key | AWS `AssumeRoleWithWebIdentity`, GCP Workload Identity Federation, Azure federated credentials, Vault JWT auth | **Recommended next.** The server signs a short JWT per box (claims: box, project, persona), and the cloud trusts discobox's issuer. Nothing long-lived is stored at all, and a cloud's trust policy can name the box's claims. The cost: the issuer's discovery document and JWKS must be fetchable over public HTTPS by the cloud provider. A server on a tailnet can publish them to static hosting (a bucket) and keep its signing key private. That deployment question is most of the ADR. It becomes §1's third `mode`, `web-identity`. |
| GCP service account key | Mint (RS256 JWT assertion → `oauth2.googleapis.com/token`, `jwt-bearer` grant → 1 h access token) | GCP APIs | **Recommended**, unless the OIDC issuer comes first and replaces it. It is 109's shape almost exactly: sign a JWT, trade it, and swap the bearer. Shares 109's JWT code. |
| OAuth 2.0 client credentials (`client_secret`, or `private_key_jwt` per RFC 7523) | Mint | Entra ID (Azure ARM, Graph, Storage), Auth0, Okta, Salesforce, Zoom S2S, most SaaS machine-to-machine | **Recommended**, as a grant of the existing `oauth` type rather than a new type. It is renewed by running the grant again, since there is no refresh token. The token URL is person-written, as `oauth`'s already is, so it keeps the fences `oauth` has. One ADR covers a long list of providers. |
| Azure Storage Shared Key | Re-sign (HMAC-SHA256 over canonicalized headers) | Azure Blob, Queue, Table | **No.** Azure's own advice is Entra ID bearer tokens, which the client-credentials row covers. |
| Azure SAS token | Swap (a query parameter) | Azure Storage | **Should work today** as a query sentinel. The `sig` parameter is the secret, and 880's query swap writes it. Untested. |
| GitHub App installation | Mint | GitHub | 109. |
| Signed-JWT bearer (minted locally, sent as the bearer) | Mint | App Store Connect (ES256, ≤ 20 min), Google Play, some self-signed Google API JWTs | Later, per provider, on 109's JWT code. Not a generic recipe: 957's reason stands. |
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
  handling the secret path has, and the pool proxy would have to trust it, as
  109 says of a sidecar minter. It also needs a box whose tools send unsigned
  requests.
- **Re-signing without verifying the sandbox's signature.** It is simpler,
  but the proxy would then sign whatever canonical form it arrived at. A
  canonicalization bug would sign something other than what the box meant, or
  fail at AWS with nothing in the audit to say why. Verification costs one
  extra HMAC chain over a key that is not secret.
- **Handing the pool the session's secret** rather than §3's derived key. It is
  simpler for the cache, since there is no scope. But a pool, which runs
  sandboxes, would hold a key for every region and service the role allows.
- **One session per secret**, as 109 §5. It is fewer mints, but it loses
  per-box CloudTrail attribution and per-box ABAC, which are most of why a
  session is worth having.
- **The `credential_process` hook**, asking the pool for credentials from
  inside the box. It still hands the sandbox a real secret.

## Consequences

- `aws` is a new value in every secret `type` enum. As with 109, an older CLI
  fails on a listing that contains one, and CLI and server release together.
- The control plane calls STS, and the proxy holds per-scope signing keys and
  session tokens in its cache. Neither holds anything that signs beyond one
  service, region and day.
- A role used with `assume-role` must trust the source key's principal, and
  allow `sts:TagSession` and `sts:SetSourceIdentity`. Without them, minting is
  refused (`refresh-failed`, naming STS's error). The CLI's create check (as
  109 §3) mints once and says which permission is missing.
- Every non-S3 AWS request costs the proxy a body hash and up to 16 MiB of
  spool. S3 traffic with a declared hash streams as before.
- The proxy now verifies a cryptographic signature. A canonicalization
  disagreement with an SDK fails closed, with a reason, and the AWS test suite
  is a required test.
- 840's raw path for AWS keys becomes the exception. `docs` for AWS in
  discobox should lead with `aws` secrets.

## Implementation

Touch points, as built:

| Area | File | Change |
|---|---|---|
| SigV4 | new `pkg/sigv4` | Parse, canonicalize, verify and re-sign (header and query forms), tested against AWS's published SigV4 suite. The scope's key derivation. The derived secret key and session token sentinels, and the variables a binding delivers (`DeliveredEnv`). |
| Model | `server/internal/model/model.go` | `SecretTypeAWS`. `SecretValue.AWS`, sealed. A read summary (`Secret.AWS`: mode, role ARN, access key ID's last four, which options are set). `SigV4Grant` on a resolution. |
| Secret | new `server/internal/resources/secrets/aws.go`, `service.go`, `bindings.go` | Value checks by mode. The sentinel format set from the mode (`ASIA`/`AKIA`) at create, with no `format` or `allowRaw`. `CheckAWSBinding`, run with `checkRawBinding`. AssumeRole signed in code, with sessions held in memory per secret, value generation and box. The scoped resolve. |
| Resolve | `server/internal/handlers/secrets.go`, `services/api.go` | The pool's resolve carries the scope. An `aws` sentinel answers `SigV4Grant`, never a value. |
| Delivery | `server/internal/resources/sandboxes/secrets.go`, `sentinels.go`, `transfer.go`, `store/sandbox_secrets.go` | The companion variables beside the key ID's, by the secret's type (`Store.SecretTypes`), in a send and a harness environment. An archive's import holds an `aws` binding to its variable. |
| Pool agent | `pool-agent/proxyagent/secrets.go` | Sends the scope, reads the grant. |
| Proxy resolve | `proxy/internal/secrets/secrets.go`, `sigv4.go`, `proxy/resolver.go` | `Scope` on the request, `SigV4` on the result. Grants cached per client, sentinel and scope. |
| Proxy flow | new `proxy/sigv4.go`, `proxy/http.go` | Re-signing in place of the swap for a request whose signature names a key ID sentinel. The body hash spool (`sigv4BodyLimit`). The secret key sentinel tripwire. Refusals for a gateway, a scope/host mismatch, a session token misfit and signed streaming. |
| API | `api/openapi/server.yaml` | Enum, value and summary fields. Regenerated. |
| CLI | `cli/internal/cli/secret.go`, `output.go` | `--type aws --mode assume-role\|static --access-key-id --secret-access-key-file [--role-arn --external-id --session-policy-file --session-duration --sts-region]`, and the summary on `secret get`. |
| Docs | `proxy/DESIGN.md`, `secrets/DESIGN.md`, the CLI reference | Re-signing, and an `aws` secret's shape, delivery, resolve and minting. |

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
