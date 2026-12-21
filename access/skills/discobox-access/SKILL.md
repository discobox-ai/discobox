---
name: discobox-access
description: Ask a human for a credential this sandbox was not given, or for a host whose certificate is refused to be trusted, and wait for the answer. Use when a command fails with 401/403, when a CLI says it is not logged in or has no token (gh, npm, docker, curl against a private API), when a request answers 502 with an X-Discobox-Untrusted-Host header (a Kubernetes API server, an internal service with its own CA), when an outbound request fails and the program that made it does not say why, or to check which credentials you already hold and which requests they allow.
allowed-tools: Bash
---

# Asking for a credential

You are working inside a discobox — a sandbox that deliberately holds no
long-lived secrets. When a command needs a credential you do not have, you do
not have to stop and ask in chat: `discobox-access` asks a person, they answer
in their discobox window, and you carry on.

A credential you hold is already in its environment variable, for every
command you start. It is a stand-in the sandbox's egress swaps for the real
value, and only on the routes it was approved for. Use it as you would any
token: `gh pr create`, `npm publish`, `curl -H "Authorization: Bearer
$API_TOKEN" …`. Nothing here prints a secret.

## Stay with approval requests until they resolve

For credentials and host trust, use `--wait` (or `"wait": true`). If your
execution tool returns a running session or job ID, keep waiting on **that
same execution**. A tool yield is not a timeout or a completed request. In
Codex, use `write_stdin` for an `exec_command` session; if `functions.exec`
itself yields a cell ID, use `functions.wait` for that cell.

While approval is pending, provide occasional progress updates and continue
independent work when useful. Do not end your turn merely to announce that
access was requested, and do not ask the user to say "continue". After
approval, automatically resume the authorized task. Stop waiting only when the
request resolves, the command fails (exit 1), or the user cancels. A wait that
runs out (exit 3, the request still `pending`) is not an answer: wait again on
the same ID. Elapsed time is never approval.

`--wait` exits 0 only once what was granted is usable here: in its variable,
or its file, for every command you start, and taken by the egress. Between a
person's yes and that, the request reads `delivering`; it normally lasts
seconds. If it lasts past `--delivery-timeout` (default 2m), the command
prints the request `delivering` with what it waits on and exits 4: the grant
stands, so do not ask for it again. Wait again on the same ID, and tell the
user if it stays stuck.

If the running execution is lost, resume waiting on the existing request ID;
do not create a replacement request:

```bash
discobox-access wait --json request sreq_7f3a2b
discobox-access wait --json trust treq_7f3a2b
```

Flags go before the request kind and ID. `--timeout 1h` controls the wait
(default one hour), and `--delivery-timeout 2m` how long it waits, once
granted, for delivery. A timeout stops waiting; it does not cancel the request or
deny it. A wait that runs out prints the request as `pending`, says how to
resume, and exits 3 — wait again on the same ID. A brief network or relay
failure while waiting does not end the wait; it keeps polling. A denial is final: report it rather than requesting the same access
again. A denial may come with a message from whoever denied it, printed under
the status and in `message` with `--json`: why, and what to do instead ("too
wide: ask for read-only on one repository"). Read it and act on it: a new,
different request that follows it is fine; the same request again is not. Pending notices appear on stderr, including in JSON mode; stdout holds
the result.

## 1. Check what you already have

**Run this before every request:**

```bash
discobox-access list
```

```
github (GH_TOKEN → github.com, api.github.com) [expires 2026-10-09T18:00:00Z]
npm (delegate: give it to the discoboxes you create → registry.npmjs.org) [never expires]
```

Each line is a credential, the variable it is in, and the hosts of the routes
it may be sent on. A host is exact: `github.com` is not `api.github.com`. The person approving picks the
lifetime, often a different one than you asked for; `[never expires]` means
exactly that, and `list` is the answer to whether something has lapsed.

**To learn what a credential lets you do, add `--routes`.** Don't send a
request to find out whether it is allowed. Use it when you need to know
whether a call is within your access (may I merge this pull request?), when
the egress refused a request on a host you hold a credential for, or before a
`request` that replaces what you hold, to name again the routes you want to
keep. The plain list is shorter, so use that for everything else.

```bash
discobox-access list --routes
```

```
github (GH_TOKEN → api.github.com) [expires 2026-10-09T18:00:00Z]
  a request must match a route in each of these 2 lists:
  the credential's own routes:
    api.github.com
  the routes granted here:
    GET api.github.com/repos/acme/web/**
    POST api.github.com/repos/acme/web/pulls
```

Each route is in the form `--route` takes (below). A request is sent only when
it matches a route in **every** list of a grant. Here a merge
(`PUT .../pulls/1/merge`) matches the first list and not the second, so it is
refused. A credential under several grants prints the lists of each, and one
grant that allows the request is enough. A delegation's lists limit what you
may give the discoboxes you create. `routes not reported` means this discobox
can't tell you, not that nothing is allowed. With `--json` the lists are
`routeLists`, and an absent `routeLists` means the same.

A credential you hold can still be dead. A host seen answering 401 to it in
this project, where renewing it did not help, is listed under it:

```
github (GH_TOKEN → api.github.com) [never expires]
  REFUSED by api.github.com (seen in this project, last 2026-10-09T17:58:00Z, since 2026-10-09T16:40:00Z): nothing to renew it by; if your requests there get 401 too, retrying will not help: a person has to replace it
```

It may have been seen by another discobox. If your own requests to that host
get 401 too, don't retry, re-request, or log in again in the sandbox: tell the
user which credential is refused and where, and that it needs replacing.

If a command *already works*, the credential is already in your environment —
nothing here is needed. Ask only when something actually failed for want of
one.

## 2. Ask for one

```bash
discobox-access request \
  --name github --env-var GH_TOKEN \
  --route 'github.com/acme/web.git/**,/acme/web/**' \
  --route 'GET api.github.com/repos/acme/web/**' \
  --route 'api.github.com/graphql graphql=query' \
  --route 'POST api.github.com/repos/acme/web/pulls' \
  --route 'api.github.com/graphql graphql=mutation:markPullRequestReadyForReview' \
  --justification "Fix issue #43 in acme/web as a pull request from branch fix-43 into main" \
  --ttl 4h --wait
```

- `--name` names the credential the way a person would recognise it
  (`github`, `npm`, `openai`).
- `--env-var` is the variable you want it in. Once granted, it is set for
  every command your discobox starts from then on; your harness's tool shell
  keeps the environment the harness was launched with, so take it up with
  `env` (§3).
- `--route` is each place you will send it, one route per flag, as narrow
  as the task: the person approving reads every route, and a narrow one is
  easier to say yes to. It is sent nowhere else: a request carrying it
  anywhere else is refused by the egress (§6). A route is

  ```
  [METHODS ]HOSTS[PATHS][ graphql=OPS[:FIELDS]][ mcp=TOOLS][ body=PLACES][ ws=PLACES][ ssh=auth[:PORTS]][ git=fetch,push]
  ```

  - `METHODS`: upper-case, joined by commas (`GET`, `GET,HEAD`). Left out,
    any method.
  - `HOSTS`: joined by commas. **A host is exact**: `github.com` is not
    `api.github.com`; `*.github.com` is every host beneath `github.com` (but
    not `github.com` itself), and `*` alone is any host.
  - `PATHS`: from the first `/`, several joined by `,/`
    (`github.com/acme/web.git/**,/acme/web/**`). A path is matched whole, a
    segment at a time and exactly, case included: `*` is exactly one
    segment, `**` (only last) any number, so `/repos/acme` is that one path
    and `/repos/acme/**` everything beneath it too. Ask in the case the API
    uses: `/repos/acme/**` does not allow `/Repos/ACME/...`. A trailing `/`
    counts: `/a` does not allow `/a/`, which `/a/**` does. Under a path
    other than `/**`, a request whose path, sent or decoded, holds a
    character outside ASCII, a control character, a `\`, `?`, `#`, space or
    other character a path carries only escaped, a `(`, a letter and a `(`
    (such as `(S(x))`), `//`, or a segment of dots, spaces and `+` alone
    (`.`, `..`, `...`, `.+`), or whose URL does not parse, gets no
    credential; ask for `/**`, or no path, for an API whose paths hold
    those (an object key with an accent, say). Left out, any path. A
    `:port` on a host is dropped.
  - `graphql=OPS[:FIELDS]`: the GraphQL operations allowed (`query`,
    `mutation`, `subscription`, or `*`), and optionally the root fields they
    may select — the mutation's name, such as
    `markPullRequestReadyForReview`. The document itself is read, not
    `operationName`. A mutation's arguments are not: one that takes a node
    ID acts on any repository the token can write, and `graphql=query`
    reads any it can see, so where REST can do the write (opening a PR,
    commenting), ask for the REST route under `repos/OWNER/REPO/`, which is
    held to that repository.
  - `mcp=TOOLS`: the MCP tools a `tools/call` may name (`search*` for a
    prefix, `*` for any); the protocol's own methods pass.
  - `body=PLACES`: for an API that takes its key in a JSON request body,
    the JSON pointers it goes at, joined by `,/`, such as
    `POST app.boxd.sh/api/v1/auth/token body=/api_key`. Put the variable's
    value there as the whole JSON string; it is swapped there and nowhere
    else. Send it with `Content-Type: application/json` (plain `curl -d`
    sends a form type, and a body that is not JSON is never swapped in at a
    JSON pointer), a
    `Content-Length` and no compression, or it is refused. For an API that
    takes its key as a URL-encoded form field (an OAuth token endpoint's
    `client_secret`), name the field as `form:NAME`, such as
    `POST oauth2.example.com/token body=form:client_secret`, and send the
    variable's value as that field's whole value with
    `Content-Type: application/x-www-form-urlencoded`, once, with a
    `Content-Length` and no compression. Encode it as a form value
    (`curl --data-urlencode "client_secret=$VAR"`, or `URLSearchParams`):
    a placeholder can hold `+` or `/`, and `curl -d` sends a `+` as is,
    which the form reads as a space, so nothing is swapped.
  - `ws=PLACES`: for a WebSocket service that takes its token in a message
    after the upgrade (Discord's Gateway IDENTIFY), one JSON array of
    `{"at": POINTER, "when": {MEMBER: VALUE}}`, such as
    `GET gateway.discord.gg,*.discord.gg ws=[{"at":"/d/token","when":{"op":2}},{"at":"/d/token","when":{"op":6}}]`.
    Put the variable's value as the whole JSON string at the pointer, in a
    message whose top-level members hold the conditions; it is swapped
    there and in no other message. Send each such message as one JSON
    object of at most 64 KiB; the connection is closed (1008) if the value
    appears anywhere else, and no WebSocket compression is negotiated.
  - `ssh=auth`: for an SSH key, the hosts your pool may sign in to with it
    (`git.example.com ssh=auth`), at port 22, and nothing more: no methods
    or paths. Another port is named after it, several joined by commas
    (`ssh.github.com ssh=auth:443`); the key is used at no port the route
    does not name. An
    SSH key takes only such routes, and no other credential takes one;
    `--ssh` (below) asks for them for you.
  - `git=fetch`, `git=push` or `git=fetch,push`: for Git over HTTPS. The
    route matches only Git's own requests for the repository its path
    names, without `.git`, such as `github.com/acme/web git=fetch`, and
    nothing else on the host. Git sends the variable as its password:
    `git -c credential.helper='!f() { echo username=x-access-token; echo "password=$VAR"; }; f' fetch`.
  - Routes only allow: a request is sent only where one matches it, and
    nothing takes a path back out. To keep one out (merging a pull
    request), name what to allow instead: `GET api.github.com/repos/acme/web/**`
    and `POST api.github.com/repos/acme/web/pulls`, not
    `api.github.com/repos/acme/web/**`.

  A route that does not parse is refused by the service as `invalid`, with
  the route named. `--hosts
  HOST[,HOST...]` is shorthand for one route to each exact host, any method
  and path; prefer routes.
- `--justification` is what the person reads: the task and its target, in
  one line.
- `--ttl` asks how long to keep it (`30m`, `4h`, up to `720h`). The person
  may choose otherwise. Leave it out to let them pick.
- `--policy FILE` names a credential policy file instead of `--route`s:
  a JSON file listing the routes of one role, such as "open pull requests
  in one repository". Each `--policy-arg NAME=VALUE` after it is that
  file's argument (`--policy-arg owner=acme --policy-arg repo=web`); repeat
  `--policy` for more files, each with its own arguments. The person is
  shown each file's name and description beside what its routes allow.
  `--policy` and `--route`/`--hosts` do not mix.
- `--delegate-route` and `--delegate-policy` ask to give the credential to
  the discoboxes you create, in the same request (§5). Leave out
  `--env-var` and the use flags to ask only to delegate.

A request states **the whole access you want** of each kind. Approving it
replaces what you held of that kind for that credential — wider or
narrower — routes and lifetime both.

To be given **a few more routes for a while** without touching what you
hold, add `--add` (`"add": true` in `--json`) and name only the new routes,
with the `--ttl` you need them for. Approved so, they are an addition beside
what you hold: when it lapses only those routes stop working, and the rest
keeps its own lifetime. `discobox-access list` then shows each grant on a
line of its own. The person may still grant it as a replacement, or a plain
ask as an addition. The answer says which ("granted as an addition" or
"granted as a replacement", `grantedAs` in `--json`): after a replacement,
what you held and did not ask for again is gone. `--add` is for the use part
only.

With `--json`, the same request is read from stdin, which keeps quotes and
apostrophes in your justification out of the shell's hands:

```bash
discobox-access request --json <<'EOF'
{
  "name": "github",
  "envVar": "GH_TOKEN",
  "routes": [
    "github.com/acme/web.git/**,/acme/web/**",
    "GET api.github.com/repos/acme/web/**",
    "api.github.com/graphql graphql=query",
    "POST api.github.com/repos/acme/web/pulls",
    "api.github.com/graphql graphql=mutation:markPullRequestReadyForReview"
  ],
  "justification": "Fix issue #43 in acme/web as a pull request from branch fix-43 into main",
  "grantTTLSeconds": 14400,
  "wait": true
}
EOF
```

`hosts` (the `--hosts` shorthand), `policies` (`[{"file": "roles/x.json",
"args": {"repo": "web"}}]`, in place of routes), `delegate` (`{"routes":
[...]}` or `{"policies": [...]}`, the ask to delegate) and `timeoutSeconds`
(how long `wait` waits) are the other fields. An unknown field, and a key
given twice, are refused, so a typo cannot drop your justification. A
policy file is read here and sent whole: at most 64 KiB, one JSON object,
and at most 32 files in one request.

A granted request says what you now hold, part by part, as the person chose
it — the routes and lifetime may differ from your ask, and the person may
have handed over the real value rather than the stand-in, which the answer
says (§3). The person answers the use and the delegation separately: `--wait`
exits 0 only when every part you asked for was granted and is usable here,
and 1 when any was denied, with the granted part delivered all the same.
`list` shows a credential granted and not usable yet as `PENDING DELIVERY`,
and `env` leaves it out until it is.

For an SSH remote, ask for a key for its resolved destination:

```sh
discobox-access request --ssh --name git.example.com --hosts git.example.com --wait
```

Once granted, your pool signs in to that host with the key whenever your SSH
reaches it; the key never enters your discobox, and OpenSSH and Git need
nothing set up. When SSH is refused, its message says why, and
`discobox-access audit --socks --host HOST` shows the remote's host-key check
and each key the pool offered.

## 3. Use it

Run the command that needs it. The credential is in the variable you named,
for every command started once it has reached your discobox — which follows
the approval by a few seconds, as the pool is told. If the variable is not there
yet, or a request carrying it is refused as unauthenticated, run `env` again
in a moment. A shell that was already
running — your harness's tool shell inherits the environment the harness was
launched with — takes it up first:

```bash
eval "$(discobox-access env)"
```

`env` prints an export for every credential variable and what is delivered in
it now: a placeholder your egress exchanges, never the credential itself
(`--json` for the map). A person may instead hand you a credential's real
value (`list` says `the value itself`): one in a file is printed as the file's
path. One in its variable is never printed: the variable holds it only in a
new discobox exec or terminal, never in your running harness or the commands
it runs. `env` prints `VAR_FILE` instead, the path of the file holding it, so
read it from there (`"$(cat "$VAR_FILE")"`) or give the path to a program that
takes one, rather than asking for it again. The file follows the grant by a
few seconds, as the variable does. `list` names the file's variable beside the
credential; when it names none, `env` names no file for it either: have the
person restart your harness, or bind it to you in a file instead. A request
cannot ask for that, since how a value is handed over is the person's choice;
say why in its `--justification`. Send it only where it is meant to go; a
request carrying it anywhere else is refused, and recorded.

A request the credential is not allowed to go on is refused by the egress
before it leaves, and the reason is in the response and in the audit (§6):
the routes you were approved for, and the ones the secret itself carries, are
all held to — a method, a path, a GraphQL mutation outside them is refused.
Ask again for what you need rather than working around it.

## 4. A host whose certificate is refused

A host with its own CA — a Kubernetes API server, an internal service — is
refused by this sandbox's egress. You see it as a `502` whose
`X-Discobox-Untrusted-Host` header names the host (`curl -i`, or
`kubectl -v=8`). No credential fixes that; ask for the host to be trusted:

```bash
discobox-access trust 34.70.64.109:443 \
  --justification "the user's GKE cluster; its API server uses the cluster's own CA" \
  --wait
```

- The pool connects to the host itself and shows the person the certificates
  it was given; they pin one. A host that already verifies answers `unneeded`.
- `--ca-file` offers a CA you already have from a source you trust — for GKE,
  `gcloud container clusters describe NAME --format='value(masterAuth.clusterCaCertificate)' | base64 -d`.
  It is refused unless the host's chain verifies against it.
- The trust is this sandbox's alone, for exactly that `host:port`, and it
  lapses. It makes that certificate acceptable there and nowhere else.
- Trusting a host is not authenticating to it: a token for it is still a
  credential, asked for with `request` for that host — the cluster's own
  host, since a token approved for `googleapis.com` is never sent to
  `34.70.64.109`.
- **A client that carries its own CA must trust this sandbox's instead.**
  Every HTTPS connection here ends at the egress proxy, which presents a
  certificate signed by `/etc/discobox/proxy/mitm-ca.crt`; the proxy is what
  checks the host's real certificate against the pin. kubectl trusts only the
  CA in its kubeconfig, so it fails with `x509: certificate signed by unknown
  authority` until it is pointed at the proxy's:

  ```bash
  kubectl config set-cluster "$(kubectl config view --minify -o jsonpath='{.clusters[0].name}')" \
    --certificate-authority=/etc/discobox/proxy/mitm-ca.crt --embed-certs
  ```

  This is not skipping verification — the cluster's certificate is still
  verified, by the proxy, against the pin a person approved. Never set
  `insecure-skip-tls-verify`.
- **GKE with gcloud** needs both halves for the cluster's endpoint IP (from
  `gcloud container clusters describe NAME --format='value(endpoint)'`):
  1. `trust` that IP, with `--ca-file` holding the cluster CA from the same
     `describe` (`masterAuth.clusterCaCertificate`, base64-decoded).
  2. `request` the Google access token (`--env-var CLOUDSDK_AUTH_ACCESS_TOKEN`)
     with `--route` set to that IP, not `googleapis.com`: kubectl sends it to
     the cluster.

  Then point the kubeconfig at the MITM CA (above) and run kubectl.
- An `unneeded` answer whose reason names an upstream proxy means this
  sandbox's egress goes through another proxy that checks the host itself;
  if the host is still refused, it has to be trusted where that proxy runs.
- `discobox-access trusts` lists what this sandbox trusts. `--json` reads
  `host`, `justification`, `suppliedCA`, `grantTTLSeconds`, `wait` and
  `timeoutSeconds` from stdin.

## 5. Launching other discoboxes

The `discobox` CLI is installed and already pointed at the discobox API. It
works only in a discobox a person has given API access; without it every call
is refused, and only a person can turn it on — ask the user in chat, since
`discobox-access` cannot ask for it. With it you can create discoboxes, and
start, stop, tag and read the terminals of the ones **you created**; nothing
else in the project.

**Launch workers with no credentials, and give them only what they ask for.**
A worker starts with none. When it needs one it asks with `discobox-access`,
as you do, and you approve or deny that request.

Before the first worker, ask to delegate each credential your workers will
need — `--delegate-route` or `--delegate-policy`, with the routes they will
reach — so a person approves once and you can answer your workers
afterwards. Every worker's binding is held to the delegation's routes as
well as its own, so they must cover every route a worker will ask for. If
you need the credential yourself too, ask for both in the **same request**:
the person answers the use and the delegation on one screen, separately.

```bash
discobox-access request \
  --name github \
  --delegate-route 'github.com/acme/web.git/**,/acme/web/**' \
  --delegate-route 'GET api.github.com/repos/acme/web/**' \
  --delegate-route 'api.github.com/graphql graphql=query' \
  --delegate-route 'POST api.github.com/repos/acme/web/pulls' \
  --delegate-route 'api.github.com/graphql graphql=mutation:markPullRequestReadyForReview' \
  --justification "hand GitHub to the worker discoboxes I create for issues #43 and #44 of acme/web" \
  --ttl 8h --wait
```

When the routes are already written down as credential policy files, name
the files instead, each with its own arguments, and add your own use beside
the delegation:

```bash
discobox-access request --name github --env-var GH_TOKEN \
  --policy roles/github-review.json --policy-arg owner=acme --policy-arg repo=web \
  --delegate-policy roles/github-submit.json --policy-arg owner=acme --policy-arg repo=web \
  --delegate-policy roles/github-submit.json --policy-arg owner=acme --policy-arg repo=docs \
  --justification "review PRs in acme/web, and hand GitHub to the workers I create for acme/web and acme/docs" \
  --ttl 8h --wait
```

A delegation authorizes nothing you send yourself, and your own use hands
nothing on. A request states the whole of each: approving a delegation
replaces the one you held, and every worker under it is held to its new
routes from then on. A person may already have given you one
(`discobox secret bind <secret> <this discobox> --delegate`): `discobox-access
list` shows it as a delegation. Under it you may also give a worker the
credential when you create it, `discobox run --bind <secret>:<VAR> …`, which
the server holds to your delegation as it does an approval.

### Create a worker

```bash
discobox run -d . \
  -p "Implement issue #43 in org/repo. Follow CLAUDE.md, make the tests pass, and commit locally on main. Do not push or open a pull request."
```

- **The prompt states the task and nothing else.** Do not tell the worker how
  to get credentials or which to ask for: its own skills say how, and it asks
  for what it needs when it knows.
- It is cut from SOURCE, here `.`, the directory you run it in, at its
  current commit. Only what is committed is handed over; `--include-dirty`
  carries your uncommitted work too. `--no-source` gives it nothing checked
  out; `-i ../other` brings in another source beside it.
- It runs the project's default harness, as your user, with your Git identity.
  Leave `-H` out unless the person asked for a particular harness.
- It prints the new discobox; its ID is how you read it again:
  `discobox admin box get <id>`.

### Answer what your workers ask for

```bash
discobox secret request ls -o json
discobox secret request get <request-id>
discobox secret request approve <request-id>
discobox secret request deny <request-id> [-m 'why, and what to ask for instead']
```

- **You see and answer only your own discoboxes' requests.** The listing holds
  nothing else, and the server refuses any other.
- Read each request's `justification` and routes. Approve what the worker's
  task needs and what you were delegated; deny the rest, saying why and
  what to ask for instead with `-m` (the worker reads it), or approve it
  narrower (`discobox secret request approve --help` says how).
- The server approves only under a delegate binding you hold of that secret:
  the worker's binding is made under it, held to its routes as well as its
  own, and lasts no longer than it. Pass `--secret` only when the server says
  you were delegated more than one secret that fits. If the delegation is
  removed, every binding made under it goes too.
- A request with a delegate part waits for a person, use part and all, as
  does every request when you hold no delegation that covers it.
- **The value itself only where a person allowed it.** `approve --raw env|file`
  (and `discobox secret bind <secret> <worker> --raw env|file`) hands the
  worker the value rather than a placeholder, for a program that signs with
  it or sends it where the egress cannot exchange it. The server allows it
  only when a person let the delegation you grant under pass the value on
  raw; you need not hold the value yourself, and holding it raw does not
  allow it. `discobox-access list` does not show which delegations do: try
  it, and the server refuses, naming the delegation, when yours does not.
  The secret must allow raw, and the grant must fit that delegation's routes
  and lifetime. Refused, leave it for a person. A value handed over cannot
  be taken back, so grant it only where a placeholder cannot work.

### See and talk to what your workers are doing

A worker that stops with uncommitted work is either between steps or waiting
on a question. Read its screen to tell which, and answer it:

```bash
discobox capture <discobox-id> --trim
discobox send <discobox-id> "carry on and commit when the tests pass" && discobox send-key <discobox-id> Enter
discobox wait <discobox-id> --until done --until idle --until error --until blocked
```

`wait` counts from the input you just sent, so it never misses the answer;
it returns on the worker's turn ending or its next question, and `--for 10m`
gives up (exit 124). Each acts on the worker's harness terminal; `-t
TERMINAL` names another, and `discobox admin terminal ls <discobox-id>` lists
them. A worker that has stopped is started again
with `discobox start`, and a wedged one with `discobox restart`. Stop a worker
only when you are done with it. Its workspace and uncommitted work survive
either way. Anything else — attaching, archiving, deleting — is a person's.

## 6. A request that failed without saying why

Every outbound HTTP request this sandbox makes goes through an egress proxy
that records what became of it. When it refuses one, it says why in the
response, and many programs drop that: an SDK that reports "request failed", a
build that says "could not fetch". Read the record instead:

```
discobox-access audit --blocked --since 10m
discobox-access audit --socks --blocked --since 10m
```

```
2026-10-02T12:00:01Z  403 BLOCKED  POST https://api.github.com/repos/o/r/pulls
    reason: route: this credential has no route to POST api.github.com/repos/o/r/pulls
```

| reason begins | what happened | what to do |
| --- | --- | --- |
| `route:` | the credential's routes do not allow that method, path or GraphQL/MCP call | send it where its routes allow, or ask for the route you need (§2) |
| `upstream certificate …` | the host's certificate is not trusted | ask for a trust (§4) |
| `gate:` | a call to the discobox API was refused | this discobox has no API access; tell the user (§5) |
| `host denied` | this discobox's network policy does not allow the host | nothing here changes it; tell the user |

A request the destination refused is not `BLOCKED`: a 401 or 403 for a
missing or wrong credential is recorded with that status. Leave out
`--blocked` to see those — then check what you have (§1) and ask (§2). A 401
to a request sent with one of your credentials says so on the line under it
(`sent with a delivered credential`): the credential was refused, not
missing. `list` (§1) says whether it stands refused.
`--host` narrows to one destination (any port when you name none), and
`--json` gives the same fields structured. It shows only this sandbox's
requests.

## When it fails

Failures go to stderr, with `--json` as `{"error":{"code":"...","message":"..."}}`:

| code | what it means | what to do |
| --- | --- | --- |
| `invalid` | the call was malformed | fix the flags or JSON and retry |
| `denied` | you may not do this | ask for it with `request`, or accept the answer |
| `not_found` | that request ID means nothing here | check the ID; ask again only if it is gone |
| `unavailable` | the service could not answer | retry once, then tell the user |

Exit status: `0` fine, `1` the call failed or the answer was no, `2` you
invoked it wrongly, `3` a wait ran out with the request still pending — wait
again on the same ID, `4` a wait ran out with the request granted and not yet
usable here — do not ask again; wait again on the same ID.

To see exactly what was sent and answered, put `--debug` before the command
(`discobox-access --debug request ...`): every call to the credentials service
is printed on stderr with its body and the answer's.
