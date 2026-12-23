# Agent Credential CLI Design

`discobox-access` is the in-sandbox client of the agent credentials
protocol. It asks a human for a credential the agent was not provisioned
with, or for a host whose certificate the egress refuses to be trusted, and
reports when the answer comes. It never carries a credential's value: a
granted credential is delivered by the service — Discobox puts a sentinel in
the variable the request named, and its egress swaps it for the value on the
routes its secret and its binding allow ([ADR 26-10-27-880](../docs/adr/26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md)).
So the agent uses a granted credential by running the command that needs it;
there is nothing to wrap.

Decision records:
[ADR 0031](../docs/adr/0031-agent-credentials-are-a-portable-protocol-with-ephemeral-sentinels.md),
narrowed by ADR 26-10-27-880, which removed `run`, the judge, policies, uses,
well-known IDs and `facts`. ADR 26-11-02-022 gave a request its two parts and
policy files; it is not the protocol's redesign, which is still deferred to a
later ADR, and this is the minimal client of it until then.
Protocol: [`docs/agent-credentials-protocol.md`](../docs/agent-credentials-protocol.md).

## Why it is its own module

It is meant to leave. The protocol is portable by design, so the client of it
should be liftable into another repository without dragging a runtime along.
That constrains one thing above all: **its only Go dependency is the protocol
package, `agentcreds`**, which is standard library only. Anything that would
add a dependency — reading sandbox config, knowing a mount path, importing
sandbox-agent — belongs on the server side of the protocol, not here. The CLI
learns where it runs only from the environment variables `agentcreds` names:
`DISCOBOX_CREDENTIALS_URL` (default `http://127.0.0.1:17010`) and
`DISCOBOX_CREDENTIALS_TOKEN`.

It is a real binary rather than an `argv[0]` alias of `discobox-sandbox-agent`
for the same reason. A multi-call binary is cheaper to ship and welds the client
to the runtime that happens to serve it today.

## Interface shape

The primary consumer is an LLM agent. The operations do not have the same
shape, so they deliberately do not get the same interface.

| Operation | Input | Why |
| --- | --- | --- |
| `list` | an optional `--routes` flag | The credentials the sandbox holds: name, the variable it is delivered in, the hosts of its routes, its lifetime, and whether it is a delegation (delivered nowhere; given to the discoboxes the sandbox creates). One held under several grants — its binding and the additions stacking on it ([ADR 26-11-03-329](../docs/adr/26-11-03-329-a-box-may-be-granted-routes-for-a-time-beside-its-binding-without-replacing-it.md)) — lists each grant on a line of its own, with its hosts and lifetime. A credential an upstream refuses, where renewing it did not help, lists each refusing host its grants reach under it (`REFUSED by …`) with when it was first and last refused: held is not working, and an agent otherwise finds that out by retrying (#1745). The refusal was seen in the project, possibly by another discobox, so the line is advice for when the agent's own requests there are refused too, not a verdict. `--routes` asks the service for the routes too, and prints under each grant, or delegation, every route list it is held to and whose each list is. A request must match a route in all of them, so none is shown alone. The routes are printed as the service sent them, since this module has no route parser. Lists the service did not send print as `routes not reported`, never as none: an older service ignores the question. Without the flag nothing more is asked for or printed. |
| `request` | flags (`--name`, `--env-var`, `--add`, `--route`, `--hosts`, `--policy`, `--delegate-route`, `--delegate-policy`, `--policy-arg`, `--justification`, `--ttl`, `--wait`, `--timeout`), or JSON on stdin (`--json`) | Carries free text — a justification — through a shell that reads quotes and apostrophes as syntax. A request has a use part (a variable and where it goes), a delegate part (where the discoboxes the caller creates may send it), or both, answered by a person at once ([ADR 26-11-02-022](../docs/adr/26-11-02-022-a-credential-request-names-its-policies-and-asks-to-use-and-to-delegate-at-once.md)); a part names routes or policy files, never both. `--add` asks for the use part's routes in addition to what the sandbox holds, for their own lifetime, rather than as its whole use of the credential (ADR 26-11-03-329 §4); with no use part it is refused here. Name, at least one part, a variable for the use part, and a destination for each part are required and refused here before anything is sent. A route is the typed form `[METHODS ]HOSTS[PATHS][ graphql=OPS[:FIELDS]][ mcp=TOOLS][ body=PLACES][ ws=PLACES][ ssh=auth[:PORTS]][ git=fetch,push]`, one per flag since a comma is the route's own, sent as written: the service parses them and refuses one that does not parse as `invalid`, naming it, which this client prints as it prints any refusal — it has no route parser of its own, since that would be a dependency (above). The grammar in its help is a copy of `secretroute.Syntax`, which the CLI's conventions test holds it to. A host is exact (`*.h` for the hosts beneath h), and `--hosts` is shorthand for one route to each. A policy file is read here and its document sent, never resolved: resolving needs the route parser this module does not have, and the service is the one that decides what a document means. Each `--policy-arg` belongs to the `--policy` or `--delegate-policy` before it. |
| `trust` | a host argument and flags (`--justification`, `--ca-file`, `--ttl`, `--wait`), or JSON on stdin (`--json`) | The protocol's trust verb (ADR 0149): ask for a host whose certificate the egress refuses to be trusted for this sandbox. A trust only pins a certificate for that one endpoint; what is sent there is not its question (ADR 26-10-27-880 §10). |
| `env` | nothing | The protocol's environment verb: every credential variable and what is delivered in it now, as `export` lines a POSIX shell evaluates (`eval "$(discobox-access env)"`), each value single-quoted so the shell reads none of it. A harness's tool shell inherits the environment the harness was launched with, so a credential granted mid-session reaches the agent only this way. The values are sentinels, never credentials, or for a raw file binding the path of its file in memory (ADR 26-10-27-840). A raw env binding's variable holds the value only in an exec or terminal the sandbox agent starts, so it is never printed; its file's path is, in `VAR_FILE` (`agentcreds.RawFileVar`), unless a binding delivers a variable of that name (ADR 26-12-01-794). `list` and a granted request name that variable as the service returns it on the credential (`fileVar`), never working it out themselves. |
| `trusts` | nothing | — |
| `audit` | filter flags (`--host`, `--blocked`/`--allowed`, `--since`, `--limit`) | The protocol's audit verb ([ADR 26-10-02-678](../docs/adr/26-10-02-678-a-sandbox-reads-its-own-egress-audit-through-the-access-protocol.md)): the sandbox's own outbound requests as the egress recorded them, with the reason for each refusal. It is for the failure a program swallowed; the reason says whether to `request`, `trust`, or send the credential somewhere its routes allow. A 401 to a request sent with a delivered credential says so (`credentialCarried`): the credential was refused, not missing. Whether it stands refused is `list`'s to say; the audit judges nothing. |
| `wait` | `request` or `trust`, then an existing request ID; optional `--json` and `--timeout` flags first | Resume polling without creating another request. The explicit kind keeps service-owned ID formats out of the CLI. |

There is no command that returns a value: no protocol call carries one.

`--json` means **"talk to me in JSON"** for whichever direction a command has:
structured output everywhere, plus a structured body on stdin for `request`
and `trust`. It is one flag rather than separate input and output switches
because an agent that wants structure wants it in both directions.

Rules the shape depends on:

- **Results to stdout, failures and progress to stderr, always.**
- **The JSON body replaces the flags; it does not merge with them.** Two
  sources for one field is a silent-precedence bug waiting to be reported as
  "it ignored my justification".
- **Unknown JSON fields are rejected.** A misspelled key that is silently
  dropped surfaces much later, as a human asking why the request had no
  justification. A field a request no longer carries — `uses`, `statements`,
  `id` — is refused the same way, so an agent working from an old example
  learns at once.
- **Failures carry a stable code**, so an agent branches on a token rather than
  on wording. `Code` and `Message` both come from `agentcreds` — the CLI does
  not invent its own classification, and the message never repeats the code.
- **`--debug` shows the wire.** Given before the command, it prints every call
  to the credentials service on stderr: method and URL, the JSON request body,
  the status, and the response body (`debug.go`, a round-tripper given to
  `agentcreds.WithHTTPClient`). No header is printed, so no token is. The
  lines are plain text even under `--json`.
- **Exit status is meaningful.** `0` success, `1` the call failed, `2` the
  invocation could not be parsed (bad flags, a missing name, variable or
  host, an unreadable `--json` body, a policy file that is too large, not one
  JSON object, or repeats a key), `3` a wait that ended with the request
  still pending (resume it on the same ID), `4` a wait that ended with the
  request granted and still delivering past `--delivery-timeout`
  ([ADR 26-12-04-514](../docs/adr/26-12-04-514-a-grant-is-reported-once-the-box-can-use-it.md) §4):
  a person said yes and delivery is stuck, which is neither an answer still
  to come nor approval to go on. A `--wait` that settles with any
  part *denied* exits non-zero, and so does one that runs out: the call
  completed, but the answer was no or not yet, and a shell-driven agent
  reads a zero as having what it asked for. A part that was granted is
  delivered all the same, and printed.
- **A repeated key is refused**, in a `--json` body and in a policy file,
  before decoding: `encoding/json` keeps the last, which would reduce a
  duplicated argument to its last value without a word.
- **A lifetime is asked for, never set.** `--ttl` (`grantTTLSeconds`) is the
  answer a human is shown already chosen; a fraction of a second, a negative,
  or one over thirty days is refused rather than rounded or trimmed.

## Approval waiting

`request --wait`, `trust --wait`, and `wait` keep polling until the request
settles or the wait context ends. A credential request settles as `granted`
only once what was granted is usable here; between a person's yes and that
it reads `delivering`, which is not settled, and the wait goes on through it
for at most `--delivery-timeout` (`deliveryTimeoutSeconds`, default
`agentcreds.DefaultDeliveryTimeout`, two minutes) after it first reads so.
Past that it prints the request as it stands, says on stderr what delivery
waits on and how to wait again, and exits 4. `list` shows a credential still
being delivered as `PENDING DELIVERY` with what it waits on; `env` never
prints one, since the service leaves it out. The wait commands emit a pending notice before polling,
also in JSON mode: a `progress` envelope on stderr carries the request kind,
ID, whether this process is waiting, and instructions to keep monitoring the
execution across tool yields. stdout remains a single result. A request made
without waiting emits the same notice with the exact command to resume it.
Timeouts end the local wait, not the service-owned request: a wait that runs
out answers with the request still pending on stdout, the resume command on
stderr, and exit status 3, so it is never taken for approval (0) or failure
(1). A poll that fails without saying anything about the request — it timed
out, the relay dropped it, the service answered 5xx — is polled through; only
not found, denied or invalid end a wait early (`agentcreds.waitFor`).
A resumed wait whose deadline interrupts the first poll reports the original
ID as pending, with the service status still unconfirmed. If the wait had a
separate poll failure and never read a status, it reports that failure.
Resuming a trust
request returns the status available from the service; only the original
`trust --wait` can preserve certificate-chain metadata from its creation call.

A settled request reports each part: granted or denied, and for a granted
part the credential as the approver chose it — the routes and lifetime may
differ from the ask — and, for the use, that it is in its variable for every
command started from then on. A denied request or trust prints the message it
was denied with, if any, indented under its status and as `message` in
`--json`: the answerer's words, why and what to do instead
([ADR 26-12-04-993](../docs/adr/26-12-04-993-a-denial-carries-the-persons-message-to-the-box-that-asked.md)).
The service accepts only plain text; a control character other than tab is
dropped here all the same.

The bundled skill requires the agent to keep its turn active while waiting
and resume the authorized work after approval without another user prompt.

## The skill

`skills/discobox-access/SKILL.md` is what tells an agent this CLI exists. The
image installs it to `/usr/local/share/discobox/skills`, and the sandbox agent
copies it into the harness's skill directories on the primary terminal's
first launch ([ADR 0080](../docs/adr/0080-the-image-ships-the-skills-for-what-it-installs.md)).

It lives here, in the module whose interface it documents, for one reason: it
goes stale the moment a flag changes, and the only reliable defence is that it
sits where somebody changing that flag is already looking. **Change it in the
same commit that changes the interface.** It also travels — the instructions for
driving the CLI are part of what would leave with this module, while the
Dockerfile line and the install path, which are discobox's, stay behind.


`request --ssh --hosts HOST` requests an SSH key the pool authenticates with
on the sandbox's behalf when it terminates the sandbox's SSH to HOST (ADR
26-12-12-398), at port 22. Use `--route 'HOST ssh=auth[:PORTS]'` to write
an SSH route explicitly, with the ports it opens. The server resolves the routes. `audit --socks` reads SOCKS
connection outcomes and, for SSH the pool terminated, the remote's host-key
check, each key offered, and each command run, with the same filters as the
HTTP audit.
