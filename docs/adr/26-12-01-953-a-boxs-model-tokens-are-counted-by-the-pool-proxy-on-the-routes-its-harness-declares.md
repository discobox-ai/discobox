# 26-12-01-953 — A box's model tokens are counted by the pool proxy, on the routes its harness declares

- **Status**: Proposed
- **Date**: 2026-12-01
- **Relates to**: [ADR 0071](0071-resource-accounting-is-a-pool-agent-differenced-report.md),
  whose per-sandbox report carries the counts to the server;
  [ADR 0130](0130-an-audit-record-is-read-where-it-was-written-and-names-its-attestor.md),
  whose `pool` attestor the counts keep;
  [26-10-16-424](26-10-16-424-a-terminals-status-is-what-its-program-reports-over-osc-7501.md),
  whose rule that the core holds no harness-specific code §2 keeps;
  [26-10-02-924](26-10-02-924-a-secret-may-carry-routes-and-every-request-it-is-sent-in-must-fall-on-one.md),
  whose per-route declaration §2 copies;
  [26-10-16-470](26-10-16-470-a-project-may-route-a-providers-api-through-a-gateway.md),
  whose rewrite §2 matches before;
  [ADR 0137](0137-a-terminal-can-be-read-typed-into-and-waited-on-without-attaching.md),
  whose `send` (§2) is where §4 marks a task.

## Context

On a subscription plan the plan's limit, not the machine, decides how many
boxes a person can run. Nothing in Discobox says what a box spent. Every
"usage" figure is CPU, memory or disk (ADR 0071). `discobox ls` has no such
column (`cli/internal/cli/output.go`), the console's box row has none
(`cli/internal/tui/list.go`), and nothing reads a model response's `usage` or
an `anthropic-ratelimit-*` header.

The data already passes through Discobox. The pool proxy decrypts every
request a box makes to its model provider (`proxy/http.go`, `setupMITM`), and
`responseStream.finish` writes each exchange's response headers to its audit
row and spools its body (`proxy/internal/audit/audit.go`, `HTTPEvent`). So a
Messages API response's `usage` (in the `message_start` and `message_delta`
events of a stream, or the body of a plain response) and, on a subscription
login, the `anthropic-ratelimit-unified-*` utilisation headers are recorded per
box. But nothing parses them, and as a running total they are useless: rows go
after the 48h retention (`proxy.DefaultRetention`), and bodies may be truncated
earlier by the spool budget (26-10-08-698).

There is also no task between two `send`s. `send` types into a terminal and
answers a resume point for `wait` (`SandboxExecInputResult.resumeAfter`); no
record marks where one piece of work ended and the next began.

The reporter's case is a reused box re-sending a whole earlier conversation.
That shows up as cache reads, not fresh input, so a single token count would
hide it.

## Decision

**The pool proxy counts the model tokens each box spends, by parsing the
responses on the routes the box's harness declares to carry a known usage
format. It keeps a cumulative counter per box that outlives the audit's
retention, and a mark at the box's last `send`. The pool agent reports both in
the resource report it already sends, and the server keeps the totals. A
subscription's plan utilisation is reported on the secret that spent it, never
divided among boxes.**

### 1. The proxy counts; the box reports nothing

The counts come from the pool proxy, from what crossed the wire. A box cannot
forge them, they are attested `pool` in ADR 0130's terms, and no harness has to
change to produce them.

The counts are what the provider said it charged, read from its responses.
They are an accounting, not a limit: a box that sends its model traffic
somewhere no usage format is declared for (a host of its own, a tunnel) is not
counted. Nothing here enforces anything.

### 2. A harness declares which routes carry which usage format

The proxy knows a few **usage formats**, each a provider's wire format, not a
harness's:

| Format | Request | Read from |
|---|---|---|
| `anthropic-messages` | `POST` to a Messages API path | `message_start.message.usage` and the last `message_delta.usage` of a stream; `usage` of a JSON body |

The first release has only `anthropic-messages`. An OpenAI format (Responses
API, Chat Completions) is added the same way when a harness declares it; see
Deferred.

A harness manifest says where a format applies, as it says where a secret may
be sent (26-10-02-924): `harness.usage` is a list of `{hosts, paths, format}`.
Claude Code declares `anthropic-messages` on `api.anthropic.com` `/v1/messages`;
opencode and omp declare the same beside their other providers. The routes
reach the proxy in the per-sandbox policy push that carries its egress and
gateways, and the proxy parses a response only when its request matches one.

This keeps 26-10-16-424's rule. The proxy holds code for a provider's format,
which several harnesses share, and no table of any one harness. The match is
on the request as the box sent it, before a gateway rewrites it (26-10-16-470):
a gateway in front of the provider passes its responses through, so the format
still holds.

Parsing rides the stream the proxy already reads. It scans the event lines and
the small JSON objects it needs, with a bound on line length, and never buffers
a body. A response it cannot parse (an error, a cut-off stream, a body in a
shape it does not know) counts the request with no tokens and records why. It
never fails the exchange.

### 3. What is counted, and how it is split

Per box and per model, as cumulative counters:

- `requests`
- `inputTokens`: fresh input
- `cacheReadTokens`
- `cacheWriteTokens`
- `outputTokens`

Cache reads and writes stay separate from fresh input everywhere they are
shown. That split is what tells a box re-sending its conversation apart from
one doing new work, and the provider prices them differently.

Each HTTP audit row also gains the counts of its own exchange. That way
`discobox admin audit http` shows what each request cost, which is what the
reporter looked for there first.

### 4. A task is the work since the box's last `send`

There is no task entity, and this does not add one. A **task** is everything a
box spent since its latest `send`:

- The pool agent relays every `send` to the box. As it does, it reads the box's
  cumulative counters from the proxy over the loopback control API (ADR 0130
  §4) and keeps them, with the time, as the box's **task mark** in its
  per-sandbox records.
- The report (§5) carries the cumulative counters and the mark. *Since the last
  send* is their difference, so a task needs no other state.

Only the latest mark is kept. The cost of earlier tasks is not kept anywhere.
That answers "what did the task I just gave it cost" and "is this box worth
reusing", but not a history; see Deferred.

Input typed by an attached person is not a `send` and moves no mark. A box
driven only by hand has one task, from its creation.

### 5. Kept on the pool, reported like disk, totalled on the server

- **On the pool**, the proxy keeps the counters in its audit database, in a
  table of their own that the age sweep does not touch. The rows are small,
  one per box and model. They go when the box's trail is purged
  (`sandboxruntime.AuditPurger`), as its exchanges do. Each box's counters carry
  a counter ID that the proxy generates when it creates the box's first row.
  So a counter that starts again (a pool rebuilt, its database lost) is a new
  series, never a decrease. This is the same reason ADR 0071 §3 keys processes
  by `startTicks`.
- **To the server**, the pool agent adds the counters and the task mark to each
  sandbox's `SandboxResourceConsumption`, under `models`. They are copied from
  the proxy, not differenced: a token count needs no shared window. The data
  reaches the server at the report's cadence, which is the DISK column's
  freshness. No event is published, as ADR 0071 says of the whole report.
- **On the server**, a new table keeps the latest counters each pool reported,
  per box, counter ID and model. A box's total is the sum over its counter
  IDs. This survives the things a single latest report would not: a box moved
  to another pool (ADR 0123), and a pool that loses its counters. Its rows go
  with the box's row. The total is still there after the audit retention has
  gone, which is the point.
- **The API**: `Sandbox` gains `usage`, an open object like
  `runtime.resources` (agent-written telemetry must not fail a read). It holds
  the totals per model and summed, the task (its start and its counts), and the
  time of the last report. `SandboxEventData` does not change.

### 6. `ls` and the console show the box's tokens

- `discobox ls` gains `TOKENS` and `TASK` columns. Each holds the tokens
  processed (fresh input, cache read, cache write and output, summed), compact
  as the DISK column is, followed by the cache reads' share, as in
  `41.2M (93% cached)`. A column shows `-` when no count was ever reported.
  `-o json` carries `usage` whole.
- The console's box row shows the box's total in the same form. The focused
  box shows the split for the box and for its task. How it is laid out follows
  `assets/brand/LANGUAGE.md`.

The figures are tokens, not money. Prices change, differ by plan and contract,
and on a subscription are not paid per token at all.

### 7. Plan utilisation is the account's, shown on its secret

A subscription's 5-hour and weekly windows belong to the account, which every
box on that login shares. When a response carries
`anthropic-ratelimit-unified-*` headers, the proxy keeps the latest values per
secret it swapped into the request (the `SwappedSecretIDs` it already
records), stamped with the time it saw them. The pool agent reports them with
the resource report. The server keeps the newest observation per secret across
its pools.

They are shown where the account is:

- `discobox secret ls` gains a `PLAN` column: each window's utilisation and
  reset time, for a secret that has reported one, with its age.
- The console shows the plan windows of the focused box's login beside its
  tokens.

A box's share of a window is never shown. How tokens map to utilisation is the
provider's and is not published, so any share would be a guess presented as a
measurement. The box's own tokens beside the account's utilisation is what can
be stated.

## Alternatives rejected

- **The harness reports usage (a Stop hook summing `message.usage` from the
  transcript).** Each harness would need its own hook and transcript parser,
  which is the per-harness code 26-10-16-424 removed. OSC 7501 has no field to
  carry it (`pkg/programstatus.Status`). And a hook row can be forged by the
  box (ADR 0130 §2), so a figure that decides which boxes are worth running
  would rest on the box's own word.
- **The proxy parses every known provider host, with no declaration.** This is
  simpler, but the proxy would then keep its own list of which hosts are which
  provider. That list duplicates what each harness already declares for its
  secrets and egress, and drifts from it. A provider host a harness reaches
  through a path of its own would also need to be added in the proxy.
- **Read usage from the audit rows after the fact.** The rows are gone after
  48h, and bodies can be truncated or reclaimed sooner (26-10-08-698), so a
  total read from them silently loses whatever was swept. Parsing inline costs
  a scan of a stream the proxy is already reading.
- **A task is an OSC 7501 working→idle turn.** A turn is the program's unit,
  not the person's. One instruction is often many turns (a review loop, a
  permission prompt answered). A program that reports nothing has no turns.
  And the report is the box's own. A `send` is what the issue names, and its
  relay already passes through the pool agent.
- **A task entity on the server, with a row per `send` and its cost.** This
  would keep a history. But it is a new resource with its own retention and
  API, and §4's mark already answers what was asked. See Deferred.
- **Keep the running total only on the pool and report it.** A box moved to
  another pool, or a pool rebuilt, would show its total starting again. The
  server is the one party that outlives both.
- **Show a box's estimated share of the plan window.** See §7. It cannot be
  computed honestly.
- **Show cost in dollars.** See §6.

## Deferred

- **OpenAI formats.** Codex reaches `chatgpt.com` and `api.openai.com` over the
  Responses API, partly over WebSocket (26-11-06-442). Chat Completions streams
  carry `usage` only when the client asks for it. Revisit when a harness's
  owner wants its tokens shown. Add each as a format in §2's table, declared by
  that harness's manifest. A format read from an upgraded stream needs the
  inspected-WebSocket path, not the response stream.
- **Task history.** Keep each task's counts (between consecutive marks) when
  someone needs to compare tasks within one box. It would be a list on the box,
  bounded like the exec log, not a new top-level resource.
- **Project and pool totals.** Summing `usage` across a project's boxes is a
  client's sum today. Revisit when a project needs a total that includes
  deleted boxes, which this does not keep.

## Open for implementation

- The exact `anthropic-ratelimit-unified-*` header names and which windows they
  carry, read from a real subscription response, not taken from documentation.
- Whether the proxy's response stream is already decoded when the parser sees
  it, or whether a compressed response needs decoding for the parse alone.
- The `harness.usage` field's exact JSON shape, and whether it reuses the
  secret route type.
- The console's layout for the split and the plan windows.

## Consequences

- Each box's model tokens are visible per box and per task, attested by the
  pool, with no change to any harness's program.
- The proxy reads response bodies on declared routes, which it did not do
  before, so a bug in the parser is on the hot path. §2 bounds it: the parser
  never buffers and never fails an exchange.
- A harness that declares no usage route shows no tokens, not zero.
- A box counts tokens only from the release that ships this. A box's earlier
  spend is not reconstructed from the audit trail.
- The resource report grows by one small object per box and per model it used.
- The server gains a table that grows with boxes × models × counter series and
  is removed with each box.
- A secret's plan utilisation is as fresh as the last response that carried it.
  A login no box has used lately shows an old figure with its age, never a
  current-looking one.
