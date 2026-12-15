# 26-12-01-953 — A model response's tokens are recorded on its proxy audit row, and a box's totals are summed from them

- **Status**: Accepted
- **Date**: 2026-12-01
  Accepted by the owner by merging #1927, 2026-12-02.
- **Relates to**: [ADR 0071](0071-resource-accounting-is-a-pool-agent-differenced-report.md),
  whose per-sandbox report carries the totals to the server;
  [ADR 0130](0130-an-audit-record-is-read-where-it-was-written-and-names-its-attestor.md),
  whose `pool` attestor the counts keep and whose audit rows they are recorded on;
  [26-10-08-698](26-10-08-698-the-pool-audit-spool-is-bounded-by-bytes-and-truncates-before-it-deletes.md),
  whose spool budget §2 has to wait for;
  [26-10-16-424](26-10-16-424-a-terminals-status-is-what-its-program-reports-over-osc-7501.md),
  whose rule that the core holds no harness-specific code §3 keeps;
  [26-10-02-924](26-10-02-924-a-secret-may-carry-routes-and-every-request-it-is-sent-in-must-fall-on-one.md),
  whose per-route declaration §3 copies;
  [26-10-16-470](26-10-16-470-a-project-may-route-a-providers-api-through-a-gateway.md),
  whose rewrite §3 matches before;
  [ADR 0137](0137-a-terminal-can-be-read-typed-into-and-waited-on-without-attaching.md),
  whose `send` (§2) is where §6 starts a task.

## Context

On a subscription plan the plan's limit, not the machine, decides how many
boxes a person can run. Nothing in Discobox says what a box spent. Every
"usage" figure is CPU, memory or disk (ADR 0071). `discobox ls` has no such
column (`cli/internal/cli/output.go`), the console's box row has none
(`cli/internal/tui/list.go`), and nothing reads a model response's `usage` or
an `anthropic-ratelimit-*` header.

The data already passes through Discobox, and is already recorded:

- **HTTP.** The pool proxy decrypts every request a box makes to its model
  provider (`proxy/http.go`, `setupMITM`). `responseStream.finish` writes each
  exchange's audit row with its response headers, and the body is spooled to a
  file the row names (`proxy/internal/audit/audit.go`, `HTTPEvent`). A Messages
  API response carries its `usage` in the `message_start` and `message_delta`
  events of a stream, or in the body of a plain response. On a subscription
  login, the response headers carry the plan's `anthropic-ratelimit-unified-*`
  utilisation.
- **WebSocket.** Codex reaches OpenAI's Responses API over a WebSocket. The
  proxy captures each upgraded WebSocket connection as complete, decompressed
  messages with their timestamps, in `wsrecord`'s
  `discobox-websocket-messages-v1` spool (`proxy/DESIGN.md`, Upgraded Streams).
  The connection's audit row names that spool by `StreamSessionID`, and is
  written only when the connection ends. Messages are not paired into requests
  and responses, and there are no per-message SQL rows. A Responses API reply
  ends in a `response.completed` event that carries its `usage`.

Nothing parses any of it. As a running total it is also useless as it stands:
rows go after the 48h retention (`proxy.DefaultRetention`), and the spool
budget can truncate or reclaim a body's tail before that (26-10-08-698).

There is also no task between two `send`s. `send` types into a terminal and
answers a resume point for `wait` (`SandboxExecInputResult.resumeAfter`); no
record marks where one piece of work ended and the next began.

The reporter's case is a reused box re-sending a whole earlier conversation.
That shows up as cache reads, not fresh input, so a single token count would
hide it.

## Decision

**The proxy records the tokens of each model response against the request
that produced it, in its audit database: on the HTTP exchange's row, and on a
row per response message of a WebSocket connection. An extractor fills those
token columns asynchronously from what the proxy already recorded, and fills
them again when the configuration that says how to read them changes. The
recording layer knows only requests and their responses. Per-box totals are
summed from the rows into a rollup that outlives their retention, and a task
is a range of rows chosen at read time. A subscription's plan utilisation is
reported on the secret that spent it, never divided among boxes.**

### 1. The proxy records; the box reports nothing

The counts come from the pool proxy, from what crossed the wire. A box cannot
forge them, they are attested `pool` in ADR 0130's terms, and no harness has to
change to produce them.

The counts are what the provider said it charged, read from its responses.
They are an accounting, not a limit: a box that sends its model traffic
somewhere no usage format is declared for (a host of its own, a tunnel) is not
counted. Nothing here enforces anything.

### 2. Tokens are columns of the request's record, filled asynchronously

The unit recorded is one model response, kept with the request that produced
it.

- **An HTTP exchange** gains token columns on its `http_exchanges` row.
- **A WebSocket connection** has many responses on one row. Each response
  message that carries usage gets a row in a new table, keyed by the
  connection's `StreamSessionID` and the message's position in its recording,
  with its timestamp, model and response ID. That is how it is associated with
  the connection's row, which may not exist yet while the connection is open.

Each record carries the same token columns (§4), plus:

- `usage_state`: `pending`, `recorded`, `none` (the response carried no usage,
  such as an error), or `unavailable` (its recording was reclaimed before it
  was read)
- `usage_format`, and the extractor version that filled it
- the reason, when it could not parse

The request path never parses. A **usage extractor** in the proxy reads what
the recorder already wrote, off the request path, through one parser per
format, from two feeds:

- **As traffic arrives.** An HTTP row whose request matches a declared route
  (§3) is written `pending`, and the extractor reads its response body spool
  once the row is in. For a WebSocket connection on a declared route, the
  stream worker, which already decodes each message, hands every received
  message to the extractor. A connection open for hours therefore records its
  responses as they come, not when it ends.
- **Back-population.** When the declared routes for a box change (a new policy
  push), or a proxy starts with a newer extractor version, the extractor
  re-reads every row in retention whose recorded format or version is not what
  the current configuration gives. It reads the same spool files the first
  pass read. A row whose recording is gone keeps the values it had, and if it
  had none it becomes `unavailable`.

The extractor is bounded like the stream worker. It has its own queue, and an
overflow leaves a row `pending` for the next back-population pass, never a
stalled exchange.

Reading the recording, not the wire, is what makes back-population possible.
But a recording can lose its tail to the spool budget, and that is where a
streamed reply's final `message_delta` usage is. So the budget pass
(26-10-08-698 §3) treats the spool of a `pending` row as it treats an open
spool, and leaves it alone. The extractor's queue bounds how many there are.
A row that falls out of the queue stays `pending`, and its file then becomes
reclaimable once it is older than the extractor's deadline, so the budget's
bound still holds.

Each row's tokens are shown in `discobox admin audit http` and `get`, and
WebSocket responses in the connection's record. That is where the reporter
looked first for what each request cost.

### 3. A harness declares which routes carry which usage format

The extractor knows a few **usage formats**. Each is a provider's wire format,
not a harness's:

| Format | Carried on | Read from |
|---|---|---|
| `anthropic-messages` | HTTP `POST` to a Messages API path, streamed or not | `message_start.message.usage` and the last `message_delta.usage` of a stream; `usage` of a JSON body |
| `openai-responses` | HTTP `POST` to a Responses API path, streamed or not; and a WebSocket on such a path, one response per `response.create` | the `response.completed` event's `response.usage` (and `response.incomplete`'s, for a cut-off reply); `usage` of a JSON body |

OpenAI Chat Completions streams carry `usage` only when the client asks for
it. It is left out until a harness declares it (Deferred).

A harness manifest says where a format applies, as it says where a secret may
be sent (26-10-02-924): `harness.usage` is a list of `{hosts, paths, format}`.
Claude Code declares `anthropic-messages` on `api.anthropic.com`
`/v1/messages`. Codex declares `openai-responses` on its Responses API paths
on `api.openai.com` and `chatgpt.com`. opencode and omp declare each provider
they reach. The routes reach the proxy in the per-sandbox policy push that
carries its egress and gateways. They are the configuration whose change §2
back-populates from.

This keeps 26-10-16-424's rule. The proxy holds code for a provider's format,
which several harnesses share, and no table of any one harness. The match is
on the request as the box sent it, before a gateway rewrites it (26-10-16-470):
a gateway in front of a provider passes its responses through, so the format
still holds.

A response the extractor cannot parse is recorded with why, and counts as a
request with no tokens. A record is never refused for it.

### 4. What is recorded, and how it is split

On each record:

- `model`, as the response names it
- `input_tokens`: fresh input
- `cache_read_tokens`
- `cache_write_tokens` (Anthropic's cache creation; OpenAI reports none)
- `output_tokens`
- `reasoning_tokens`, where the format reports them apart (OpenAI's
  `output_tokens_details`), already included in `output_tokens`

The formats are mapped onto one set of columns. OpenAI's `input_tokens`
includes its cached tokens, so fresh input is its `input_tokens` minus
`input_tokens_details.cached_tokens`. Anthropic's are already disjoint.

Cache reads and writes stay separate from fresh input everywhere they are
shown. That split is what tells a box re-sending its conversation apart from
one doing new work, and the provider prices them differently.

### 5. Totals outlive the rows: a rollup in the proxy, a table on the server

- **On the pool**, the proxy keeps a rollup per box and model, with request
  count and the §4 sums, in its audit database. It is updated in the same
  transaction as each record's tokens, by the difference between the record's
  new values and its old ones. A back-populated or corrected record therefore
  moves the total by exactly its change, and a record removed by the age sweep
  does not move it at all. The rollup is not swept by age. It goes when the
  box's trail is purged (`sandboxruntime.AuditPurger`), as its exchanges do.
  Each box's rollup carries a series ID that the proxy generates with its first
  row. So a rollup that starts again (a pool rebuilt, its database lost) is a
  new series, never a decrease. This is the same reason ADR 0071 §3 keys
  processes by `startTicks`.

  A correction can reach only records still in retention. A change of
  configuration does not reach a total that has outlived its rows.
- **To the server**, the pool agent adds each box's rollup to its
  `SandboxResourceConsumption`, under `models`, with the task figures of §6.
  They are copied from the proxy, not differenced: a token count needs no
  shared window. They reach the server at the report's cadence, which is the
  DISK column's freshness. No event is published, as ADR 0071 says of the
  whole report.
- **On the server**, a new table keeps the latest rollup each pool reported,
  per box, series ID and model. A box's total is the sum over its series. This
  survives a box moved to another pool (ADR 0123) and a pool that loses its
  database. Its rows go with the box's row.
- **The API**: `Sandbox` gains `usage`, an open object like
  `runtime.resources` (agent-written telemetry must not fail a read). It holds
  the totals per model and summed, the task (its start and its counts), and the
  time of the last report. `SandboxEventData` does not change.

### 6. A task is chosen at read time, from the rows

The recording layer has no task. A **task** is a range of a box's records: all
of those since its latest `send`.

- The pool agent relays every `send` to the box. As it does, it keeps the time
  in its per-sandbox records, as the box's last send.
- When it builds the report, the pool agent asks the proxy, over the loopback
  control API (ADR 0130 §4), for the box's sums over records at or after that
  time. It reports them beside the rollup.

Because the task is a query over the rows, a back-populated record corrects
the task it falls in as well as the total. It also means a task's figure
covers only records still in retention. A task running longer than 48h shows
its last 48h, and says so with the start of the range it summed.

Only the latest task is reported. A history of earlier tasks is deferred, and
because the rows carry the times it would be a query, not a new record.

Input typed by an attached person is not a `send` and starts no task. A box
driven only by hand has no task figure, only its total.

### 7. `ls` and the console show the box's tokens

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

### 8. Plan utilisation is the account's, shown on its secret

A subscription's 5-hour and weekly windows belong to the account, which every
box on that login shares. The extractor reads the `anthropic-ratelimit-unified-*`
headers from the HTTP rows it processes and keeps the latest values per secret
swapped into the request (the row's `SwappedSecretIDs`), stamped with the time
of the exchange. The pool agent reports them with the resource report. The
server keeps the newest observation per secret across its pools.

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

- **Parse inline, on the response stream, and keep only counters.** This was
  this ADR's first draft. It keeps nothing per request, so a parser fix or a
  newly declared route can never correct what was already counted. It also puts
  a parser on the request path. Reading the recording costs a second read of a
  file the proxy just wrote, and in exchange every count can be redone.
- **Keep a task, or a mark of one, in the recording layer.** The first draft
  saved a snapshot of the counters at each `send`. A snapshot cannot be
  corrected when a record in it is back-populated, while a range of rows can.
  The proxy also has no business knowing what a person meant by a task.
- **The harness reports usage (a Stop hook summing `message.usage` from the
  transcript).** Each harness would need its own hook and transcript parser,
  which is the per-harness code 26-10-16-424 removed. OSC 7501 has no field to
  carry it (`pkg/programstatus.Status`). And a hook row can be forged by the
  box (ADR 0130 §2), so a figure that decides which boxes are worth running
  would rest on the box's own word.
- **The proxy parses every known provider host, with no declaration.** This is
  simpler, but the proxy would then keep its own list of which hosts are which
  provider. That list duplicates what each harness already declares for its
  secrets and egress, and drifts from it.
- **Sum totals from the rows alone, with no rollup.** The rows go after 48h,
  so the total would fall back as they age out. The rollup is what outlives
  them, and its difference updates keep it equal to the rows' sum while they
  are there.
- **Pair WebSocket messages into request and response rows generally.** The
  proxy keeps application protocols opaque (`proxy/DESIGN.md`). Only a declared
  format knows which message ends a response, so only its extractor writes a
  row, and only for those messages.
- **Keep the running total only on the pool and report it.** A box moved to
  another pool, or a pool rebuilt, would show its total starting again. The
  server is the one party that outlives both.
- **A task is an OSC 7501 working→idle turn.** A turn is the program's unit,
  not the person's. One instruction is often many turns. A program that
  reports nothing has no turns, and the report is the box's own.
- **Show a box's estimated share of the plan window.** See §8. It cannot be
  computed honestly.
- **Show cost in dollars.** See §7.

## Deferred

- **OpenAI Chat Completions.** Its streams carry `usage` only when the client
  sets `stream_options.include_usage`. Revisit when a harness declares it. It
  would be a format in §3's table, and §2 back-populates the rows it can.
- **Task history.** The rows already carry each request's time, so earlier
  tasks are ranges between earlier sends. Keep the sends' times, not their
  sums, when someone needs to compare tasks within one box. Ranges older than
  the retention lose their rows either way.
- **Project and pool totals.** Summing `usage` across a project's boxes is a
  client's sum today. Revisit when a project needs a total that includes
  deleted boxes, which this does not keep.

## Open for implementation

- The exact `anthropic-ratelimit-unified-*` header names, and which windows
  they carry, read from a real subscription response.
- The Responses API events and `usage` fields as Codex's WebSocket traffic
  actually sends them, read from a recorded `wsrecord` spool, not taken from
  documentation. This includes how a response is cut off or replaced.
- Whether a response body spool is stored with its content encoding, and so
  whether the extractor decodes it.
- The extractor's deadline for a `pending` row (§2), against the spool budget's
  pass interval.
- The `harness.usage` field's exact JSON shape, and whether it reuses the
  secret route type.
- The console's layout for the split and the plan windows.

## Consequences

- Each model response's tokens are on its audit record, attested by the pool,
  with no change to any harness's program. A parser fix or a newly declared
  route corrects every record still in retention, and the totals with it.
- The proxy gains an extractor that reads response bodies and WebSocket
  messages on declared routes, off the request path. A bug in it costs records
  and never an exchange.
- `http_exchanges` gains token columns, and the audit database gains the
  WebSocket response table and the rollup. The schema only adds at open, as
  the proxy's does (`proxy/DESIGN.md`, Persistence). A row written before them
  has no `usage_state`, which back-population treats as never read: it is
  filled if its request matches a declared route and its spool is still
  there.
- The spool budget can now be held off by `pending` rows, for at most the
  extractor's deadline. `REVIEW.md` gains the rule.
- A harness that declares no usage route shows no tokens, not zero.
- Usage from before this ships is back-populated only as far as the retention
  and the spool reach. Older spend is not reconstructed.
- The resource report grows by one small object per box and per model it used.
- The server gains a table that grows with boxes × models × series and is
  removed with each box.
- A secret's plan utilisation is as fresh as the last response that carried it.
  A login no box has used lately shows an old figure with its age, never a
  current-looking one.
