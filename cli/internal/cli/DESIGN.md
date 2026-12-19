
## Harness changes

`admin harness changes SANDBOX` previews the immutable candidate the sandbox captured.
Only the server's validated portable settings and credential identities reach
this command. Each changed file prints as `add`, `update`, `remove` or `reset`
(a removal that falls back to the harness's own file) and its unified diff
hunks from the preview's `previous` to its `file` — what the server says a
save replaces and leaves — so a reviewer reads what changes, not the whole
result; the console's review card draws the same hunks (`harnessChangeDiff`).
A side that is JSON is re-indented as the exporters write it (`diffText`)
before the comparison: `previous` is stored as it shipped, often on one line,
and `file` is exporter output, so byte for byte every line would differ.
Past `harnessDiffLines` the file is shown replaced whole, so a box cannot make
the comparison cost the client unbounded memory.
`admin harness save SANDBOX CANDIDATE` commits that exact candidate;
repeating it retries acknowledgment. `admin harness reconsider` requires explicit
`--keep-file` and `--replace-credential` selections before creating a new
candidate against current revisions. `admin harness discard` leaves local files alone.
The console reads a candidate ID from agent status and checks its current
server preview each time a listing reads the box before offering a save: on
every listing with no event stream, and with one, for the boxes the beat read
(the focus, the boxes an event marked, every box on the minute's whole
listing), the rest keeping their last answer while their candidate is the same
(ADR 26-12-03-793 §5). Empty settings diffs
with no credential changes suppress the band and first-time explainer;
pending credential handoffs remain visible. The checks run concurrently with
a bounded deadline and concurrency; failed or mismatched previews offer
nothing until a later successful check. Stopped boxes are never woken for the
offer. Nothing is discarded or permanently dismissed by this check, so a
shared edit can make the same candidate relevant again. `H` opens its review
card with explicit save and discard actions. CLI previews print the commands for
the exact displayed candidate and identify diagnostic-only candidates as having
no saveable changes. Save-back is the only way a harness's settings and
logins reach its config (ADR 26-11-02-152).

Harness update requests carry the revision read before editing. The editor keeps
that revision while open and does not reload it at save time; a concurrent
save-back or configuration edit returns a conflict instead of replacing a newer
file bucket. The ordinary update command reads config and egress together once.

Harness save-back overwrites the candidate's saved paths and captured credentials
using current locked rows, even after a concurrent edit or renewal (ADR
26-11-04-538). The CLI and console submit the displayed candidate once, without
a force flag or second overwrite confirmation. Identity, manifest and candidate
validation still apply; unrelated fields and personal overrides remain intact.

## WebSocket audit recordings

The existing HTTP audit stream action renders `discobox-websocket-messages-v1`
through `pkg/wsrecord`: timestamp, sent/received direction, type and decoded
payload, with binary and control payloads in hex. Text is escaped for the
terminal; application JSON is kept in its original layout to bound expansion.
The console caps rendered output like other body recordings. A terminal's
`admin audit http --body … --part stream` renders the same messages; piped
output preserves the binary artifact for saving. Legacy raw upgrade spools
remain readable as recorded bytes. Capture diagnostics and partial final
records are displayed explicitly.

## Credential policy files

`secret bind` and `admin binding create/update` accept repeatable `--policy FILE`
flags. Each following `--policy-arg NAME=VALUE` belongs to the preceding file.
The client resolves files through `pkg/credentialpolicy` before mutation,
then submits one union of concrete routes. `--route` and `--clear-route` cannot
be combined with policies. Updating a binding reapplies a snapshot explicitly;
there is no live file reference. `run --bind` uses the same resolver through
`internal/sandboxcreate` (ADR 26-10-30-584).

## Credential requests

A request has a use part, a delegate part, or both (ADR 26-11-02-022).
`secret request get` shows each part, its routes, and its roles
(`requestrole`): name, description marked as the discobox's words, arguments,
and beside each what its routes grant. The list table keeps one compact PARTS
column and shows the decision maker and optional denial message. It escapes
line breaks and tabs in the message so each request stays on one row.

`secret request approve` reads the request first, since which parts it has
decides what the answer must say. An answer names a decision for every part
(`approvalBody`): a request with one part is approved by the command; one with
both needs `--use approve|deny` and `--delegate approve|deny` and is refused,
naming the missing flag, before anything is sent. `--route` narrows the use
part and `--delegate-route` the delegate part; `--for` applies to every part
approved; `--raw` is the use part's alone. The answer is reported part by
part, a part approved with routes other than its roles resolved to saying the
roles no longer describe it. `deny` denies the whole request.

A person approving a part answers with a secret, which the server requires:
`--secret`'s, else the project secret whose name is exactly the request's
`name` (`requestedSecretID`). No such secret, several, or none named is
refused before anything is sent, saying to pass `--secret`. `get` previews a
pending request with the same secret, and previews none where approve would
refuse. A discobox approving names none: the server answers with the secret
it was delegated.

What a part replaces (ADR 26-11-02-022 §5) is `pkg/bindingplan`'s rule, the
one the server applies, read over the asking discobox's own sandbox-level
bindings of the secret that answers it (`requestReplacements`): `get` shows
it for a pending request, and `approve` reads it before sending and says it
after, part by part — the binding kept, the ones that go, one that loses its
use or is split, a new one made.

A use part may be granted as an addition beside what the discobox holds
instead (ADR 26-11-03-329 §4): `get` says how it asks to be granted, and on a
pending request what applies in its variable now (`requestUseGrants`, from
the resolved bound secrets), grant by grant with its lifetime, the routes
asked that none of them names — compared as `secretroute.Format` writes them,
and said to be — and what each way would do, naming any grant a replacement
would cut short, shadow or remove (`writeUseGrants`). `approve --use-as
add|replace` chooses the way, sent only when given so the server grants it as
the request asked; it is refused on a use part denied or absent.

A variable the discobox's own binding of another secret holds is rebound
only when the person names that binding (ADR 26-11-19-927): `approve
--replaces`, and `admin binding create --replaces` for the direct path. The
rebind is read before anything is sent (`readRebind`, `secret_rebind.go`) and
said as rows of its own: both secrets and their routes, what the replaced
binding loses and keeps by `bindingplan.Rebind`, a value it handed over, and
the sentinel by `bindingplan.KeepsSentinel`. The variable is rebound to the
secret that answers the request, the one named by the request unless
`--secret` names another. `get --replaces` and
`admin binding create --replaces --dry-run` say it and send nothing; the
grants rows name a held binding of another secret as rebound only with
`--replaces`. Nothing fills `--replaces` in on the person's behalf.

## Adoption

`adopt DISCOBOX --reason` files a sandbox-role adoption request and polls its
answer until approved, denied or the caller stops waiting. Stopping the command
leaves the request pending in the person's inbox. Help names the API-access
prerequisite and how a person answers. `release DISCOBOX` gives a child back.
Both resolve by the same selection as other top-level sandbox commands.
`ls --parent ID` filters by parent; `--parent me` reads this box's static config.
Tables show PARENT; JSON preserves the creator beside it.

`exec` narrates preparation while command creation waits, using the same
provisioning watcher as attach. Canceling ends the request and the watcher;
the status row is cleared before terminal output begins.

## Provisioning log

`provision DISCOBOX` (`provision.go`) reads the sandbox agent's provisioning
log stream (`.../agent/provision/logs`, server-sent events: a `status`, then
`line`s) with raw HTTP and `pkg/sse`, since the generated client buffers the
body ([ADR 26-11-25-752](../../../docs/adr/26-11-25-752-a-box-serves-its-provisioning-log-per-item-or-combined-and-a-client-waiting-on-it-tails-it.md) §7).
It lists the items, and prints lines when asked for (`-f`, `--item`, `--tail`,
`--run`), escaped (`sandboxcreate.ProvisionLogText`). A discobox that cannot
serve it (not running, or older) lists what it last posted and says why. A
follow ends only when its reader stops: the agent pings a quiet one, so a
stream that ends, or reads nothing for `sse.QuietAfter` (`idleReader`, its
clock stopped while a line is handled, so a pager not scrolled is not
quiet), was cut, and is an error (`-f` exits non-zero). Unlike `events` it
does not reconnect: the log has no cursor to resume from.

The provisioning watcher of `run`, `attach`, `exec` and the console
(`watchProvisioning`) follows the same stream once the record shows a wait
on provisioning, and on a terminal draws `sandboxcreate.ProvisionWait`'s rows
under its line (`statusLine.setDetail`, as many as the terminal's height
allows): the items readiness waits for and the last lines of those running.
Each row is cut to the terminal's cells as it is drawn, and a terminal of
unknown width gets no rows: a row that wraps cannot be erased. A blocking
item's failure is printed with its last lines, in lines that stay. Readiness
fails at once while the follow polls, so `exec` and `attach` join the watch
before clearing the line, and on an error tell each failed blocking item the
follow had not (`tellProvisionFailure`, reading that item's tail) ahead of
the error. Off a terminal the line alone is written, as before.

## Serving the API to a local program

`admin api serve` (`api_serve.go`, ADR 26-11-17-264) puts every server's API
behind one local socket for a program that speaks HTTP. `apiHandler` reads the
registry on every request (`serverSet`: the primary as a command run now would
choose it, then the registered servers), and keeps one `App` per address
(`appFor`), so each server's client, and over iroh its connection, outlives the
request. The unregistered primary uses its address label, or `_primary` when
that label collides with a registered name (`unregisteredPrimaryName`).
`--server` resolves that name too, against the primary a command run without
`--server` reaches, so a program can pass back the name an `api serve` started
without `--server` gave it. `admin remote ls` can ask a server for its offered
name. The proxy streams the upstream response with the caller's
`Authorization` dropped. The socket lives in a private directory and uses mode
0600 on Unix or a private ACL on Windows. A per-path file lock serializes
socket recovery and ownership. The TCP option binds to loopback and checks the
request's host and browser origin.

## Public command reference

`WriteReference` walks the same Cobra tree as the CLI, initializes help and
completion, and exports visible commands, aliases, local and inherited flags
without executing callbacks. `internal/cmd/discobox-docs` fixes the executable name and
removes DISCOBOX environment overrides before constructing the tree. The
reference constructs it without user tool discovery and renders the config
directory symbolically. Terminal help is fenced as text, preserving scripts
and line breaks. It emits sorted commands and flags without timestamps. Runtime provider flags remain
owned by the connected server catalog and are explicitly scoped out in the
manual; the export includes the static create/update flags and explains how
to obtain matching provider help. `docs:check` compares bytes without writing.

## Lifecycle request progress

Ordinary and administrative start, and typed repair, observe HTTP 102 request
progress with `requestprogress.Observe`. The server's rebuild and pool-wait phases are shown
on the status line while the JSON response is pending; non-interactive status
goes to stderr, preserving JSON stdout, one line per phase however often the
server repeats it. Inside a sandbox the pool's gate does not relay progress,
so there the call waits silently. The console passes its operation
narration sink through `CredentialUI.Report`, sharing the busy status lifetime.

Harness create and update accept `--extends` as a parent slug or ID, resolving it
to the API's parent ID. A source update retains account data; `--bundle` detaches
a variant. List/get expose the relationship, and get exposes effective bundle
and manifest digests. Console adapters carry the parent into harness selectors
without borrowing the parent's account state.

The Harnesses screen's Create variant action uses `CreateHarnessVariant` on the
data source, calling the same generated create API with `extends`, name and
slug on the selected server/project. It never copies parent account state.

Approval has independent `--use-scope` and `--delegate-scope` choices: routes
(default), hosts, anywhere. Scope on an absent/denied part and wider scope with
route overrides are refused before submission. Request history distinguishes
the original routes from approved scope and immutable consent route lists.

## Sandbox credential grants

Sandbox calls through `api.discobox.internal` use the target-addressed binding
endpoint and render its receipt. Approval skips replacement previews and binding
GETs on this endpoint and renders each committed part's receipt instead. A
person's connection retains full previews and inspection (ADR 26-11-04-389).
Sandbox mutation output also names each part's approved scope beside its receipt,
without fetching child bindings.

## API access requests

`api-access request --reason` files the calling sandbox's request and waits for
a person's answer without sandbox discovery (which is refused before consent).
Cancellation leaves the request pending. `api-access ls/get` read current and
historical decisions; `approve/deny` answer them as a person. The console uses
the same resources through its approval inbox. Approval enables the existing
setting until a person turns it off in Settings.

## Denying with a message

Every deny command (`secret request deny`, `trust request deny`, `api-access
deny`) takes `-m/--message` or `--message-file FILE` (`-` for stdin), one or
the other (`denyMessageFlags`): the person's words to the box that asked, sent
as the deny route's optional body, and no body without one
([ADR 26-12-04-993](../../../docs/adr/26-12-04-993-a-denial-carries-the-persons-message-to-the-box-that-asked.md)).
A server from before denial messages ignores the body and denies all the
same, so a deny that sent one reads the request back
(`checkDenyMessageKept`): the command warns, and the console says so in
place of the usual report, when the message was not kept. `get` shows a
denial's message beside who decided. A box waiting with
`api-access request` or `adopt` exits with the message in its error
(`deniedError`), escaped as a box's text is.

## Server startup warnings

The local-server launch health handshake carries `health.Status.Warnings`
through readiness. The CLI prints each distinct warning once above its startup
progress line, escaping server text. `--quiet` suppresses startup narration.
Connecting to an already-ready server does not replay its first-start warnings.
A server whose wait for its pools ran out warns how many are still upgrading
(ADR 26-11-14-624 §3); a launch that sees it prints it like any other.

## Pool outbound status

`admin server status` also reads each accessible pool's redacted outbound
configuration, desired/applied revisions and observations by server/guest/pool
context. A missing context is untested. Endpoint/CA details describe pool
routing independently of the server connection diagnosis.

Autolaunch forwards pool proxy configuration, including explicit empty values,
and standard server proxy/trust variables. Pool resolution still selects direct
unless explicitly configured or bootstrapped; inherited server routing is not
a pool override. Pool and inherited CA file paths, and each inherited CA directory, are made
absolute before starting the unit.

Attach and command preparation narration includes blocking feature/step reports
during blocking preparation. The watcher adds elapsed waiting time every ten
seconds; the terminal spinner remains a liveness cue, not proof of installer
activity or an ETA. The original attach waits independently of these reads.

## Harness selection for inline runs

An inline `run` with no explicit harness checks the project's default before
creating the box. When the project already has a default harness and no pool was
specified, placement also uses that response. After a picker, placement reads
the default pool again in case it changed while the picker was open. If the project needs a default, the picker runs on stderr
before the detached command prints the box on stdout. Selecting an agent sets
the project default. Selecting Shell uses it for that box only. A run a
program drives with `--machine` is asked the same question as a `harness`
event, with or without `--from-json`, and the answer does the same. Otherwise,
without terminal input and stderr, or with `--from-json`, a missing default
stops the run before creation and points to the one-box override and project
default commands. A
sandbox creating another can receive a 403 for the project read. Its create
request leaves default resolution and any missing-default error to the server.

When the project read succeeds and neither `--pool` nor a default places the
box, both `run` and the console stop before creation. They list pools only
to tell the user whether to choose one or ask an admin to create one. A
refused listing leaves that choice open. The command prints the full steps.
The open console uses the placement error to fit the remedy on its message
row and points to the Pool row in run options when there is a choice.

## Disk per box

`ls`'s DISK column, the console's `disk` cell and `admin box resources` all
read one figure: `runtime.resources.storage.totalBytes`, the pool agent's last
sweep of what the box alone holds (ADR 26-11-14-896 §1). Shared cache and
images stay pool figures (ADR 0071 §5). Unmeasured is `-` (`ls`) or `·`
(console), never `0B`; a stopped box keeps its figure.

## Model tokens per box

`ls`'s TOKENS and TASK columns, the console's `tokens` cell and banner read
one object: `Sandbox.usage` (`SandboxModelUsage`, decoded as the generated
type), the server's sum of what each pool's proxy counted (ADR 26-12-01-953
§§5–7). A figure is every token processed — fresh
input, cache reads and writes, output — in decimal units, followed in `ls`
by the share that were cache reads: `41.2M (93% cached)` (`formatTokens`).
TASK is since the box's latest send. Nothing counted is `-` (`ls`) or `·`
(console), never `0`. `-o json` carries `usage` whole. They are tokens, not
money.

`secret ls`'s and `secret get`'s PLAN USAGE are the plan
windows the newest response that spent the secret reported, with their age
(`secretPlanColumn`): the account's, never divided among boxes.
`admin audit http`'s TOKENS column and `audit get`'s `tokens` and
`responses` fields show each record's own tokens, or its state while it has
none (`pending`, `none`, `unavailable`, or `connection` for a WebSocket
connection's own row, whose responses are listed under it).
