# Agent Credentials Protocol v1

A small HTTP protocol an agent inside a sandbox uses to **ask a human** for a
credential it was not provisioned with, and to learn when it has it. Two
operations: `list` and `request` (with its poll), and
[environment](#environment--what-is-in-my-variables-now), which a process
started before a binding reads to take it up. A second verb,
[trust](#trust--ask-for-a-host-to-be-trusted), asks for a host whose
certificate the sandbox's egress refuses to be trusted for it. A third,
[audit](#audit--what-became-of-my-requests), reads back what the egress did
with the sandbox's own requests.

The protocol knows nothing about Discobox and never carries a value. It is the
contract between the in-sandbox CLI (`discobox-access`) and whatever serves it,
so the same CLI works against Discobox's sandbox-agent and against any other
implementation.

Decision records:
[ADR 0031](adr/0031-agent-credentials-are-a-portable-protocol-with-ephemeral-sentinels.md),
and [ADR 26-10-27-880](adr/26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md),
which removed the judge, policies, uses and the `get` operation.

## Transport

- HTTP/1.1, JSON request and response bodies, all routes under `/v1`.
- The client is configured with a **base URL** (`DISCOBOX_CREDENTIALS_URL`,
  defaulting to `http://127.0.0.1:17010`) and an optional **bearer token**
  (`DISCOBOX_CREDENTIALS_TOKEN`). When a token is configured it is sent as
  `Authorization: Bearer <token>` on every request. Implementations reachable
  only over a trusted local transport — Discobox serves the protocol on sandbox
  loopback — may require no token. Discobox sets `DISCOBOX_CREDENTIALS_URL` to
  that default in every exec's environment unless the exec already names one,
  and sets no token.

### Errors

A failure is the HTTP status plus a body carrying a **stable code** and a
message:

```json
{ "code": "denied", "error": "this request is not this sandbox's own" }
```

| Code | Status | What the caller should do |
| --- | --- | --- |
| `invalid` | 400 | The call was malformed. Fix it and retry. |
| `denied` | 403 | You may not do this. Ask for it with `request`. |
| `not_found` | 404 | The id means nothing to this server. |
| `unavailable` | 5xx | The server could not answer. Retry; the same call may succeed. |

The body's `code` wins over the status line. A client reading an error with no
`code` classifies it by status: 400 or 409 is `invalid`, 401 or 403 `denied`,
404 `not_found`, anything else `unavailable`.

The code exists so a caller — an agent, above all — can branch on a token
rather than on the wording of a sentence. The set is deliberately coarse: an id
that is unknown, revoked, or expired all report `denied`, because saying which
would tell an untrusted caller more about the state of an approval than it needs
to know, and the remedy is the same for all three.

The message never repeats the code. They are two halves of one answer.

## A granted credential arrives in its variable

The protocol hands out nothing. An implementation delivers a granted
credential itself, in the variable the request named. Discobox puts a
*sentinel* there — a byte-shaped lookalike of the credential — in the
environment of every command started from then on; its egress proxy swaps it
for the real value on the routes its secret and its binding allow, and
refuses a request on any other. A process already running when the binding
lands does not see it: it reads what is delivered now with `environment`.

A grant is reported as `granted` only once it is delivered: the
implementation answers `delivering` from a person's yes until a process the
caller starts can use it
([ADR 26-12-04-514](adr/26-12-04-514-a-grant-is-reported-once-the-box-can-use-it.md)).
In Discobox that is once the pool's egress proxy holds the binding, at the
revision the control plane named, on the sentinel in the variable (or the raw
sentinel for it), and the sandbox hands that variable, or a raw value it has
fetched, to the processes it starts. A process already running is past
delivery's reach either way, and takes the credential up with `environment`.

## `environment` — what is in my variables now?

```
GET /v1/credentials/environment
200 {"variables": {"GH_TOKEN": "ghp_…"}}
```

Every variable a credential is delivered in, and what is delivered there now.
It is for a process that started before a binding — a harness's tool shell
inherits the environment the harness was launched with, never a later one —
to take the credential up: `eval "$(discobox-access env)"`. It never carries a
value; in Discobox each one is the credential's sentinel, which only that
sandbox's egress exchanges. A credential whose value was handed over in a
file is its variable and the file's path. One handed over in its variable is
never its variable, which a process started before it arrived cannot have;
it is `VAR_FILE` and the path of the file holding the value, unless a
credential is delivered in a variable of that name, which keeps it.

## `list` — what am I allowed to use?

```
GET /v1/credentials
```

```json
{
  "credentials": [
    {
      "name": "github",
      "envVar": "GITHUB_TOKEN",
      "hosts": ["api.github.com"],
      "purpose": "use",
      "expiresAt": "2026-08-12T18:00:00Z"
    }
  ]
}
```

`list` never returns values. `envVar` is where the credential is delivered,
`hosts` the hosts of the routes it may be sent on, and `expiresAt` when the approval lapses; absent,
it does not expire on its own. A credential with `purpose` `delegate` is one
the caller may give the sandboxes it creates, and is not delivered to the
caller itself, so it has no `envVar`. `raw` (`env` or `file`) says the
approver handed over the value itself in `envVar`, or the path of a file
holding it, rather than a placeholder; no request asks for that, it is the
approver's choice
([ADR 26-10-27-840](adr/26-10-27-840-a-binding-may-hand-over-the-raw-value-held-in-memory-and-watched-for-at-the-proxy.md)).
In Discobox that approver is a person, or the sandbox that leads the caller,
only under a delegation a person let pass the value on raw
([ADR 26-12-09-907](adr/26-12-09-907-a-lead-hands-a-value-on-raw-only-under-a-delegation-that-passes-it-on-raw.md)).
For `raw` `env`, `fileVar` is the variable the environment read names the
value's file in, for a process started before it arrived; absent, that read
names none for it. A granted request's credential carries it too.

A credential in a variable may be held under several grants: the binding that
delivers it and each addition stacking on it, granted with its own lifetime,
finite or without expiry
([ADR 26-11-03-329](adr/26-11-03-329-a-box-may-be-granted-routes-for-a-time-beside-its-binding-without-replacing-it.md)).
`grants` lists them, each with its `hosts`, `expiresAt` and, for an addition,
`adds`; a request is sent when some grant allows it, so when an addition lapses
only its hosts go. `hosts` and `expiresAt` beside them are their union and the
latest of them.

```json
{
  "name": "github",
  "envVar": "GITHUB_TOKEN",
  "hosts": ["api.github.com", "uploads.github.com"],
  "purpose": "use",
  "grants": [
    { "hosts": ["api.github.com"] },
    { "hosts": ["uploads.github.com"], "adds": true, "expiresAt": "2026-08-12T18:00:00Z" }
  ]
}
```

A credential an upstream is refusing lists each host refusing it, of those
it may be sent to, in `rejections`, while something has seen it refused
lately: the `host`, a
`reason` saying why trying again will not help (`unrefreshable`: nothing to
renew it by; `refresh-failed`: renewing it was refused;
`rejected-after-refresh`: the renewed value was refused too; an implementation
may name another), and `firstRejectedAt` and `lastRejectedAt`. Absent, nothing
is known to refuse it. Holding a credential is not the same as it working;
this is how a caller tells the two apart without retrying. A rejection may
have been seen by another caller holding the same credential, so it is a
reason to stop retrying once the caller's own requests there are refused too,
not a verdict on its own.

```json
{
  "name": "github",
  "envVar": "GITHUB_TOKEN",
  "hosts": ["api.github.com"],
  "rejections": [
    { "host": "api.github.com", "reason": "unrefreshable",
      "firstRejectedAt": "2026-08-12T16:40:00Z", "lastRejectedAt": "2026-08-12T17:58:00Z" }
  ]
}
```

### `?routes=true`: the routes of each grant

```
GET /v1/credentials?routes=true
```

`hosts` does not say which methods and paths a grant allows. `routes=true`
adds `routeLists` to each entry of `grants`, and to a `delegate` credential,
which has no `grants`. Without it the answer has no `routeLists`, because
routes can be many times the size of the rest of the list.

```json
{
  "name": "github",
  "envVar": "GITHUB_TOKEN",
  "hosts": ["api.github.com"],
  "purpose": "use",
  "grants": [
    {
      "hosts": ["api.github.com"],
      "routeLists": [
        { "source": "secret", "routes": ["api.github.com"] },
        { "source": "binding", "routes": ["GET api.github.com/repos/acme/web/**"] }
      ]
    }
  ]
}
```

A request sent under a grant must match a route in **every** one of its lists.
Showing one list alone would claim access that another list refuses. A list
whose `routes` is empty allows nothing. Each route is in the typed form that
`request` takes (below). `source` says whose list it is:

| `source` | The list |
| --- | --- |
| `secret` | The credential's own routes, for everyone who holds it. |
| `secret-constraint` | A further limit the credential itself keeps. |
| `binding` | What the caller was granted. |
| `parent` | The delegation the grant was handed on under. |

An implementation may name another source. The lists of a `delegate`
credential limit what the caller may give the sandboxes it creates. They allow
the caller nothing itself.

An absent `routeLists` means the routes were not reported. It never means there
are none. A server that predates `routes` ignores it, and a server leaves out
all the lists of a grant that do not fit in its answer. The answer covers only
the caller's own credentials, as `list` always does.

## `request` — ask for something new

```
POST /v1/credentials/requests
```

```json
{
  "name": "github",
  "envVar": "GITHUB_TOKEN",
  "routes": [
    "GET api.github.com/repos/discobox-ai/discobox/**",
    "api.github.com/graphql graphql=query"
  ],
  "delegate": {
    "routes": ["GET api.github.com/repos/discobox-ai/discobox/**"]
  },
  "justification": "The task asks me to read the PR's checks, and to hand that to the workers I create.",
  "grantTTLSeconds": 14400
}
```

```json
{ "requestId": "req_1a2b…", "status": "pending",
  "use": { "status": "pending" }, "delegate": { "status": "pending" } }
```

A request has a **use part**, a **delegate part**, or both
([ADR 26-11-02-022](adr/26-11-02-022-a-credential-request-names-its-policies-and-asks-to-use-and-to-delegate-at-once.md)
§1). The use part is `envVar` with `hosts`, `routes` or `policies`: where the
caller will send the credential, delivered in that variable. `delegate` is
the delegate part, with its own `routes` or `policies`: where the sandboxes
the caller creates may be given it. A delegation names no variable; it is
delivered to nothing in the caller, and lets the caller send nothing itself.
Each part's lists are independent, and a person answers the two separately
in one answer.

A use part is the caller's whole use of the credential: approved, it replaces
what the caller holds in the variable, routes and lifetime both. `"add": true`
asks for its routes in addition instead, for their own lifetime: approved so,
they are an addition beside what the caller holds, which is left as it was,
and only they go when they lapse
([ADR 26-11-03-329](adr/26-11-03-329-a-box-may-be-granted-routes-for-a-time-beside-its-binding-without-replacing-it.md)).
The person answering may grant either way, and a granted use part says which
in its status, `grantedAs` (`add` or `replace`): after a replacement, what the
caller held and did not ask for again is gone. `add` without a use part is
`invalid`, and a delegate part is always a replacement.

`name` is the credential asked for and `envVar` the variable it is wanted in.
`hosts` and `routes` are where it will be sent; a part names at least one of
either, and may name both. A host is shorthand for a route to that exact host
and no host beneath it — `*.github.com` asks for the names beneath
`github.com`, and `*` alone for any host
([ADR 26-10-27-939](adr/26-10-27-939-a-route-may-name-any-host.md)). Several
destinations are for a credential one tool sends to more than one site —
Copilot CLI sends one GitHub token to `api.github.com` and to
`githubcopilot.com`
([ADR 26-10-02-393](adr/26-10-02-393-a-credential-request-and-its-grant-may-name-several-hosts.md)).

A route narrows a destination to what the agent will do there, in one typed
string
([ADR 26-10-27-880](adr/26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md) §4):

```
[METHODS ]HOSTS[PATHS][ graphql=OPS[:FIELDS]][ mcp=TOOLS][ body=PLACES][ ws=PLACES][ ssh=auth[:PORTS]][ git=fetch,push]
```

- `METHODS`, optional: upper-case methods joined by commas (`GET`,
  `GET,HEAD`). Absent is any method.
- `HOSTS`: comma-separated host patterns as above, up to the first `/`.
- `PATHS`, optional: from the first `/`; several are joined by `,` followed
  by `/` (`api.github.com/a/**,/b`). Each is matched against the whole
  request path, segment by segment: `*` is exactly one segment, `**` (only as
  the last) zero or more, anything else literal, compared exactly, case and
  trailing dots and spaces included, so `/repos/acme/**` does not allow
  `/Repos/ACME/...` and `/admin/**` does not allow `/admin./x`. A trailing
  `/` counts too: `/a` does not allow `/a/`, which `/a/**` and `/a/` do, and
  `/a/` allows only `/a/`. Absent is any
  path. A `:port` in a host is dropped, so a host is every port of it.
  A request is held to every way upstreams read an ASCII path: decoded or
  not, with `;` parameters dropped, and decoded again until nothing changes, in every order. A path
  an upstream may read in other ways carries no credential under a route
  with `git=`, or under any other route that names a path but `/**`: one
  holding,
  sent or decoded, a character outside ASCII, a control character, a `\`, a
  `?`, `#`, space or other character a path carries only escaped, a `(`, a
  letter and a `(` (an ASP.NET cookieless token such as `(S(x))`, removed
  before routing), an empty segment (`//`), or a segment of dots, spaces and
  `+` alone (`.`, `..`, `...`, `.+`), or whose URL does not parse. A route path is
  refused when one of its literal segments holds any of these, since no
  request could match it, or an escape. Every reading decodes an escape
  such as `%41` or `%u0041`, so no request matches a literal holding one.
  An encoded `/` (`%2F`) is kept by one reading and decoded into a separator
  by another, and a request must match at both, so a literal `%2F` could
  match only beside a second route naming the decoded path. It is refused
  too: a path segment holding one, such as a GitLab project `g%2Fp` in
  `/api/v4/projects/g%2Fp/issues`, is named with `**`
  (`/api/v4/projects/**`), which allows every project. One
  whose path is longer than **16 KiB**, or reads too many ways, carries no
  credential under any route.
- `graphql=OPS[:FIELDS]`: the GraphQL operation types allowed (`query`,
  `mutation`, `subscription`, comma-separated), and optionally the root fields
  every operation may select, each optionally ending in `*`. The document is
  parsed; `operationName` is never read.
- `mcp=TOOLS`: the MCP tools a `tools/call` may name, each optionally ending
  in `*`; the protocol's own methods (`initialize`, `ping`, `tools/list`,
  notifications) pass.
- `body=PLACES`: places in a request body, joined by commas, for an API that
  takes its credential in the body: JSON pointers into a JSON body
  (`body=/api_key`), or `form:NAME` for a field of a URL-encoded form body
  (`body=form:client_secret`, as an OAuth token endpoint takes it). The
  credential is sent there, as the whole JSON string or the whole field
  value at one of them, and nowhere else: a route with `body=` allows it at
  no header, and a route without one allows it at no body place. A JSON
  pointer is read only in a body sent with a JSON Content-Type, and a form
  field only in one sent as `application/x-www-form-urlencoded`; any other
  body is sent as it is. A body that cannot be read for them (too large,
  chunked, compressed, not valid JSON, or a form naming the field twice or
  holding a pair that does not decode or a `;`) is refused.
- `ws=PLACES`: places in the JSON text messages a client sends on the
  WebSocket connection the route's request upgrades, for a service that
  takes its credential in a message (Discord's Gateway IDENTIFY and
  RESUME): one JSON array of `{"at": POINTER, "when": {MEMBER: VALUE}}`,
  read as one JSON value whatever whitespace it holds, such as
  `ws=[{"at":"/d/token","when":{"op":2}}]`. The credential is sent as the
  whole JSON string at a pointer, in a message whose top-level members hold
  every condition (scalars compared exactly; a missing member is not
  null), and nowhere else: a route with `ws=` allows it in no header or
  body, and a route without one, `*` included, in no message. A message
  holding the credential anywhere else, or past 64 KiB, is not sent and the
  connection is closed.
- `ssh=auth[:PORTS]`: an SSH key's route. The pool signs in with the key,
  for the sandbox, to the route's hosts at the ports it names, joined by
  commas (`ssh.github.com ssh=auth:443`), or port 22 alone when it names
  none. The key is used at no other port. A route with `ssh=` names hosts
  and nothing else, and an SSH key takes only such routes.
- `git=fetch`, `git=push` or `git=fetch,push`: the route matches only Git's
  smart-HTTP requests for the repositories its paths name, written without
  `.git`. `github.com/acme/web git=fetch` matches a clone or fetch of
  `https://github.com/acme/web` and of `https://github.com/acme/web.git`.
  It matches nothing else on `github.com`, so the repository's web pages,
  its archive downloads and the API stay closed. A route with no paths
  matches any repository on its hosts. A route with `git=` names no methods
  and no other block, and its credential goes in the headers, as Git sends a
  password. With no paths or `/**` it still refuses a path an upstream may
  read another way, as above.

Each required route list must positively cover every reading of the request
and every place that carries the credential. A method-scoped route requires
the effective methods, including applicable overrides, to be known. For
example, a PR reader can use `GET api.github.com/repos/acme/web/pulls/**`.
A role that creates PRs can add `POST api.github.com/repos/acme/web/pulls`,
and keep merge authority in a separate credential.

Old policies with blocked routes must be rewritten before submission.
Saved lists that contained a block now grant no destinations. An owner can
replace an editable policy with reviewed routes. If a historical constraint
keeps a credential unavailable, enroll a replacement credential.

`policies` names credential policy files in place of routes and hosts
([ADR 26-10-30-584](adr/26-10-30-584-a-credential-policy-file-supplies-a-bindings-routes.md)),
on either part but never beside routes on the same one:

```json
{ "file": "roles/github-submit.json", "args": { "owner": "acme", "repo": "web" },
  "document": { "version": 1, "description": "Open pull requests in one repository", "routes": [ … ] } }
```

`file` is how the caller named it, and `document` the file's JSON object as
read; a client reads the file and sends the document. The implementation
validates and resolves it with `args` (§3 of ADR 584), and refuses the whole
request as `invalid`, naming the file, if it does not resolve. A person is
shown each file's name and description beside what its routes allow; the name
and description grant nothing. A document is at most **64 KiB**, a part
resolves to at most **512** routes, everything a request resolves to is at most **256 KiB** of
routes (an argument is one path segment of at most 256 bytes, but a template
may repeat it), and the body is at most **1 MiB**.

`name` and a part are required, a destination for each part, and `envVar`
for the use part — the delegate part names none; an ask without them is
`invalid`. A field the protocol does not know is `invalid` too, naming it:
`purpose`, which a request carried before it had parts, is refused rather
than dropped. A body that still
names a destination as `host`, as a client that predates `hosts` sends, is
`invalid` rather than read without it; an empty `host` is no destination.
`justification` is shown to the person answering; nothing evaluates it.

`grantTTLSeconds` is optional: how long the agent asks the approval to last. It
is a suggestion, not a term — Discobox shows it to the approver as the answer
already chosen, and they may choose any other. Absent or `0` asks for nothing in
particular, so forever cannot be asked for. An ask runs from 1 second to
**2592000 (thirty days)**; outside that range it is `invalid`. The ceiling is
part of the contract, because an ask is only worth anything if it can be shown
to a human as an answer: a ten-year ask is one keystroke from a credential
that outlives the work.

Only a person answers a request with a delegate part, use part and all.

A request states the whole access the caller wants of each kind: in Discobox
an approved part replaces the caller's own binding of that kind for that
credential, wider or narrower, and never adds to it.

A request cannot ask to replace another credential. When the variable it names
already holds a different credential in the caller, only a person approving it
may move the variable to the credential they choose, naming the binding they
replace. The variable keeps its placeholder unless the two credentials'
placeholders have different shapes, so a process holding it switches over
without restarting. A discobox answering for one it leads never does this.

A second ask from the same caller for the same `name`, `envVar` (or none),
lifetime and parts, each part resolving to the same routes (in any order),
while one is still pending returns that pending request rather than a new
one. A policy's name, description and arguments, like the justification, do
not make an ask different.

Approval is human-latency, so `request` is **asynchronous**: it answers
`202 Accepted` immediately and the client polls.

```
GET /v1/credentials/requests/{requestId}
```

```json
{ "requestId": "req_1a2b…", "status": "granted",
  "use": { "status": "granted",
    "credential": { "name": "github", "envVar": "GITHUB_TOKEN", "hosts": ["api.github.com"], "expiresAt": "2026-08-12T18:00:00Z" } },
  "delegate": { "status": "denied" } }
```

`status` is one of `pending`, `delivering`, `granted`, `denied`: `pending`
until a person answers, then `granted` when any part was and `denied` when
none was, and `delivering` in place of `granted` while a granted part is not
yet usable where the caller runs. `delivering` is not settled
(`RequestStatus.Settled`), so a client waiting for an answer waits through
it; the CLI waits at most `DefaultDeliveryTimeout` (two minutes) after the
grant, then reports the request delivering and exits 4. A delivering part's
`credential` carries `"delivery": "pending"` and `awaiting`, a sentence
saying what it waits on; `list` marks a credential the same way. A
delegate part delivers nothing to the caller, so it is never delivering.
`use` and `delegate` report each part the request has, with the same
statuses; a client exits successfully only when every part asked for was
granted (`RequestStatus.Complete`), since a part denied leaves the caller
without what it asked for, though a part granted is delivered. A part's
`credential` is present once granted, as `list` reports it — the hosts and lifetime the approver chose,
which need not be the ones asked for, and `raw` when the approver chose to
hand over the value itself rather than a placeholder. In Discobox a request may also be
answered by the sandbox that created the caller, when it holds a delegate
binding of that credential; the protocol is the same either way. Discobox
reports an approval whose binding has since been removed as `denied`, and a
request id that is not the calling sandbox's own as `not_found`.

A denied request may carry `message`: what whoever denied it said with the
denial, in plain text — why, and what to do instead. It is absent when they
said nothing, and on a status that is not `denied`:

```json
{ "requestId": "req_1a2b…", "status": "denied",
  "message": "too wide: ask for read-only on discobox-ai/vm only",
  "use": { "status": "denied" } }
```

Blocking is the client's job (`--wait` on the CLI), built on this poll. There is
no long-poll and no synchronous request primitive.

## `trust` — ask for a host to be trusted

An implementation's egress verifies every host it connects to. A host whose
certificate chains to a private CA — a Kubernetes API server, an internal
service — is refused, and there is no credential that fixes that. The trust
verb asks a human to pin one certificate from the chain the implementation
observed, for the caller's sandbox alone. Decision record:
[ADR 0149](adr/0149-a-host-certificate-is-trusted-for-one-sandbox-when-a-person-pins-it.md).

```
POST /v1/trusts/requests
```

```json
{
  "host": "34.70.64.109:443",
  "justification": "The user's GKE cluster; its API server uses the cluster's own CA.",
  "suppliedCA": "-----BEGIN CERTIFICATE-----…",
  "grantTTLSeconds": 14400
}
```

`host` is `host:port`, `:443` when no port is named; a trust covers exactly that
endpoint and nothing beneath it. A trust says which certificate to accept there
and nothing about what may be sent: a credential sent to a trusted host is held
to its own binding and routes like any other
([ADR 26-10-27-880](adr/26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md) §10).
`justification` is shown to the person answering. `suppliedCA` is
optional: a CA the caller already has from a source it trusts. It is refused as
`invalid` unless the chain the implementation observes verifies against it.
`grantTTLSeconds` is read as a credential request's is.

The implementation connects to the host itself and answers with what it was
shown. A chain that already verifies needs no one, and settles at once:

```json
{ "requestId": "", "status": "unneeded", "host": "34.70.64.109:443", "reason": "…", "observedChain": [ … ] }
```

Otherwise the ask is recorded — `202`, `pending` — and polled as a credential
request is:

```
GET /v1/trusts/requests/{requestId}
```

```json
{ "requestId": "treq_…", "status": "granted", "host": "34.70.64.109:443",
  "pin": { "kind": "ca", "sha256": "…" } }
```

`status` is `pending`, `granted`, `denied`, or `unneeded`. A denied trust
request may carry `message`, as a denied credential request does. Each certificate in
`observedChain` carries `subject`, `issuer`, `dnsNames`, `ips`, `notBefore`,
`notAfter`, `sha256` (of the DER, what a `ca` pin names), `spkiSha256` (of the
public key, what a `leaf-spki` pin names), `isCA`, `selfSigned`, and `pem`.

```
GET /v1/trusts
```

```json
{ "trusts": [ { "host": "34.70.64.109:443", "pin": { "kind": "ca", "sha256": "…" },
                "expiresAt": "2026-09-25T00:00:00Z" } ] }
```

A trust hands nothing to a process. It changes what the
implementation's egress accepts, for every process in the sandbox.
A client that carries its own CA rather than the sandbox's trust store still
has to be pointed at whatever the egress presents; in Discobox that is the
MITM CA at `/etc/discobox/proxy/mitm-ca.crt`.

In Discobox the pool's proxy unit probes the host through the proxy's own
upstream path, so the chain a person is shown is the one the proxy will meet,
and a poll that reads `granted` has already put the pin in the proxy. A host
the proxy refuses answers `502` with `X-Discobox-Untrusted-Host: <host:port>`,
which is how an agent learns to ask.

## `audit` — what became of my requests

An implementation's egress refuses some requests — a host it does not trust,
a credential sent somewhere its routes do not allow — and says why in the
response. A
program that does not pass that on leaves the agent with a failure and no
reason. The audit verb reads the reason back. Decision record:
[ADR 26-10-02-678](adr/26-10-02-678-a-sandbox-reads-its-own-egress-audit-through-the-access-protocol.md).

```
GET /v1/audit/http?host=api.github.com&blocked=true&since=2026-10-02T12:00:00Z&limit=20
```

```json
{ "exchanges": [ { "id": "http_812", "createdAt": "2026-10-02T12:00:01Z",
  "method": "POST", "url": "https://api.github.com/repos/o/r/pulls",
  "host": "api.github.com", "status": 403, "blocked": true,
  "blockedReason": "route: …", "durationMs": 41 } ] }
```

Newest first. Every parameter is optional: `host` keeps one destination (a
host named without a port at any port, so `api.github.com` also finds the
refused `CONNECT` to `api.github.com:443`),
`blocked` (`true`/`false`) the refused or the let-through, `since` (RFC 3339)
a window, and `limit` is 20 when absent and at most 200 — more is read as 200.
An implementation may return fewer than the limit, the newest, to keep the
response within 1 MiB; a narrower read reaches the rest.
A value that does not parse is `invalid`. `blocked` means the implementation
refused the request rather than the destination, and `blockedReason` says why.
A refusal by the
destination itself, a 401 for a missing or wrong credential, is an ordinary
exchange with that status, not a blocked one. `credentialCarried` is true when
the request was sent with a credential the implementation delivered, so a 401
there was answered to the credential, not to its absence; it is not a verdict
on the credential, and `list` says which stand refused. An exchange is a
summary: no
headers and no bodies, and a value swapped into a URL is recorded as the
placeholder the caller sent. A service that predates the verb answers 404, which a client reads
as the verb missing, not as an empty record.

The read is the caller's own: the transport names whose exchanges these are,
and no parameter can name another caller. An implementation that keeps no
egress record answers an empty list.

In Discobox the pool's proxy unit answers it from its own audit trail, keyed
by the sandbox ID the client certificate carries, for the trail's retention
window.

`GET /v1/audit/socks` takes the same query parameters and returns `events`
in newest-first order. An event gives the destination host and port and
whether it was allowed, its `operation`, and a `connectionId` shared by the
events of one connection. `connect` is the connect itself. On a connection
whose SSH the implementation terminated, `ssh-session` is its sign-in to the
remote (`detail`: the user), or a session it could not take up (refused, with
why), `ssh-host-key` is its check of the
remote's host key (`detail`: `recorded`, `matched` or `refused`, with the
fingerprint), `ssh-auth` is one SSH key offered to the remote (`detail`: the
user, with the binding ID and, when refused, why), `ssh-exec` and
`ssh-subsystem` are a command a session ran (`detail`: the command),
`ssh-agent-forwarding` is a refused request to forward an agent, and
`ssh-port-forwarding` is a refused forward, local, dynamic, remote, tunnel or
X11 (`detail`: the host and port or socket path it named, the channel type
of another kind, or `x11`), and `ssh-request` is a refused request of any
other kind, which the implementation does not carry (`detail`: its type). The
transport scopes this read to the caller's sandbox.

A use request may set `sshIdentity: true` and name hosts or SSH routes.
The granted credential is an SSH key the implementation authenticates with
itself, when it terminates the caller's SSH to one of those hosts; nothing
is delivered to the caller. Its status identifies it with `sshIdentity`.

## The client shape that fits it best

The reference client is `discobox-access`. Its primary consumer is an LLM
agent. **Asking takes JSON**, because the ask carries free text through a shell
that reads quotes and apostrophes as syntax:

```
discobox-access request --json <<'JSON'
{
  "name": "github",
  "envVar": "GITHUB_TOKEN",
  "routes": ["GET api.github.com/repos/discobox-ai/discobox/**"],
  "justification": "the user's task asks me to read the repository's issues",
  "wait": true
}
JSON
```

`--json` means "talk to me in JSON" in whichever direction a command has:
structured output everywhere, and a structured body on stdin for `request`.
Results go to stdout and failures to stderr, always.

## Implementing the server side

An implementation owns the decisions the protocol does not make (and, for
the trust verb, what its egress verifies and how a pin reaches it):

1. **Who may call it.** The protocol carries no identity beyond the optional
   bearer token; the transport decides whose credentials these are.
2. **How a request reaches a human.** The protocol only says a request has an
   id and a status that eventually settles.
3. **How a granted credential is delivered.** The protocol never carries one.

In Discobox: sandbox-agent serves the protocol on sandbox loopback
(`127.0.0.1:17010`) and relays each call to the pool over the sandbox's mTLS
client certificate, whose common name is the sandbox ID and is the identity.
The pool's proxy unit (`pool-agent/proxyagent`, on `:17083`) answers it by
calling the control plane, where bindings and cleartext live; an approved
request becomes a binding on the asking sandbox, and a sentinel in the
variable asked for. See
[`pool-agent/DESIGN.md`](../pool-agent/DESIGN.md) and
[`sandbox-agent/DESIGN.md`](../sandbox-agent/DESIGN.md).

### Upgrading existing installations

Before starting the migrated control plane, stop the credential-serving
proxy on every pool with existing credential holders. Keep delivery
stopped until each pool is running the upgraded agent and proxy and the
agent has rewritten its local policy snapshot. Confirm migration before
restoring traffic, including on pools whose lists already used only allow
routes. The new method matching applies to those lists too. The migrated
control plane sends every credential holder its grants again once; to a pool
whose agent has not declared the new method matching it sends them with POST
taken out of every route that names its methods. A running older proxy can
authorize cached credentials locally until that delivery reaches it.

A pool rolls back onto the migrated database and its own snapshot. Keep the
updated control plane when rolling back a pool, so it sends only constraints
that the older matcher can enforce; it sends the rolled-back agent its grants
again once the agent reports its older declarations. Rolling the control plane
itself back onto the migrated database is not supported: an older control plane
sends a converted refusal as a route naming no host, which the pool agent's API
of every release refuses (a route there names at least one host), so the whole
delivery to each box holding one fails and its credentials stop updating:
revocations and rotations of its other bindings never arrive. To go back to an older
control plane, roll the pools back to that release's agents before or together
with it, then restore the pre-migration backup. The restored data holds
`blocked` routes, which this release's pool agent refuses, so a pool still on
this release's agent rejects the whole delivery to each box holding one.
The restore discards every binding, approval and audit row written since the
upgrade. After it, restart every box: nothing else resends the grants, because
the older control plane has no scan of sentinel delivery and the older agents
keep the snapshot this release wrote, in which a list that held a block refuses
and a list stripped of POST stays stripped. A box that comes up marks its
sentinel delivery again. Restoring a pre-migration backup under this release is
a different case: keep credential delivery stopped until its policies have been
converted again.
