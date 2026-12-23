# 26-12-21-741 — A sandbox past its audit database bound has its requests refused

- **Status**: Accepted
- **Date**: 2026-12-21
  Accepted by merging #2680, 2026-12-21
- **Issue**: [#2571](https://github.com/discobox-ai/discobox/issues/2571)
- **Amends**: [26-10-08-698](26-10-08-698-the-pool-audit-spool-is-bounded-by-bytes-and-truncates-before-it-deletes.md)
  §2, whose last paragraph leaves the SQLite database without a bound. The
  spool budget and the rest of that ADR stand. Also
  [0148](0148-a-sandbox-resolves-names-through-its-pool-over-mtls.md), whose pool
  answers every lookup: past its share of the bound, a sandbox's lookups are
  refused (§3). Its rate limit on recorded lookups stands.
- **Relates to**:
  [26-11-26-536](26-11-26-536-a-disco-vm-pool-hands-over-to-its-new-agent-and-the-old-one-drains.md),
  whose handover has two proxies writing one database;
  [26-12-01-953](26-12-01-953-a-model-responses-tokens-are-recorded-on-its-proxy-audit-row-and-a-boxs-totals-are-summed-from-them.md),
  whose WebSocket response rows this counts.

## Context

ADR 26-10-08-698 §2 left the audit database outside the spool budget because
"rows are small and the age sweep removes them". Both are true of one row.
Neither limits how many rows a sandbox writes in the 48 hour window.

Today, at `471b890c6`:

- `Recorder.insert` (`proxy/internal/audit/audit.go`) writes every event the
  writer takes from its queues. Nothing counts what a client has already
  written. Only the age sweep and a purge delete rows.
- Each client has a budget in the queue (`clientState.hold`, #2570). It limits
  events waiting to be written, so a sandbox that sends no faster than the
  writer commits loses nothing and is not limited.
- Each header set in an HTTP row is limited to 16 KiB. The URL has no limit.
- `RecordDNS` keeps at most 50 lookups a second for each client. Over 48 hours
  that is 8.6 million rows.
- The usage extractor writes `websocket_responses` rows itself, without the
  queue.

The issue's triage wrote 200,000 minimal refused requests in 20.9 seconds. That
rate held for 48 hours would be about 800 GB.

These are the database bytes one row costs, indexes included, measured by
writing 2,000 to 50,000 identical rows of each kind to an empty database:

| Row | Bytes | Rows in 2 GiB |
| --- | --- | --- |
| HTTP request refused by policy, no headers | 498 | 4.3 million |
| HTTP exchange, 32 headers, about 2.5 KB of header text | 4,260 | 504,000 |
| HTTP exchange, 16 KiB in each of the URL, the forwarded URL, and both header sets | 66,199 | 32,000 |
| SOCKS connect | 287 | 7.5 million |
| DNS lookup, two answers | 374 | 5.7 million |
| WebSocket response | 425 | 5.1 million |

## Decision

### 1. Each sandbox has a byte bound on its rows in the audit database

A client's rows in `http_exchanges`, `socks_connects`, `dns_queries`, and
`websocket_responses` together may hold at most 2 GiB of the database. The
bound covers every row not yet deleted, so it holds over the retention window
plus the time until the next sweep, at most an hour.

A row is charged for its stored text, a fixed cost for its other columns and
index entries, and the space SQLite loses to page rounding. The charge is never
less than what the row adds to the file, so the sum of the charges is an upper
bound on the client's share of the file.

The rollup, series, plan observation, and handover purge tables are not
counted. They hold a few rows for each client, model, or secret, and their size
does not follow the number of requests. Rows that name no client, which are all
refusals, are counted together as one client's. The write-ahead log and pages
freed but not yet returned to the filesystem are outside the bound too. #2678
covers returning freed pages, for this store and the others.

### 2. A request is refused when its rows would not fit

Before the proxy sends a request, answers it from the response cache, or hands
it to a host the pool answers itself, it admits the request by reserving room
for every row the exchange can write. The reservation counts the request's own
text as it is, and the response's at the limit a row keeps. When the rows are
written, the reservation is replaced by their charge.

The rows of an admitted exchange always come from its reservation, however it
ends. That includes the rows the proxy marks blocked after admission: a
WebSocket ended on a refused message, an upgrade refused after the origin's
101, a streamed body refused partway, and an untrusted certificate. Some of
those exchanges sent data, and none of their rows may be dropped for the bound.

- An HTTP request that does not fit is answered 507 with
  `X-Should-Retry: false`. The message says that the sandbox has reached its
  audit limit, and that room returns as its older records expire. A git
  smart-HTTP RPC is answered in the form git shows (`gitRPCRefusal`), as a
  policy refusal is.
- A passthrough CONNECT reserves its open and close rows together before it
  dials. One that does not fit is answered 507.
- A SOCKS connect that does not fit is refused before it dials.
- A tunnel or upgraded stream already open keeps running. Its rows were
  reserved when it was admitted.

The status is not 403, because Claude Code reads a 403 on `/v1/messages` as a
dead login and logs itself out (ADR 26-12-01-379). The box would then stay
logged out after room returned. A harness can declare only a 4xx as a refused
login (`harness/driver.go`), so no declaration can make a 507 one. The
implementation must show, with the real Claude Code, that it keeps its login
through this answer.

A client the recorder keeps nothing of (`ConfigureUnaudited`) has no bound.

### 3. Three kinds of row have a share of the bound

These rows are not reserved from the whole bound. Each kind may hold only its
share, so none of them can use the room that sent requests need.

| Rows | Share | When the share, or the whole bound, is full |
| --- | --- | --- |
| Requests and SOCKS connects refused before they are admitted | 1/4 | The row is dropped. The request is refused as before. |
| DNS lookups | 1/4 | The lookup is refused. |
| WebSocket responses | 1/8 | The row is dropped with its tokens. |

At least three eighths of the bound, 768 MiB, is always left for admitted
exchanges. That is about 189,000 typical ones.

- **A request refused before it is admitted** sent nothing, so a missing row
  hides no traffic. With no share of its own, a program retrying a denied host
  would use the whole bound and cost its sandbox all network access.
- **A DNS lookup** can carry data out. If lookups were answered unrecorded once
  the share was full, a sandbox could fill it in about 8 hours at 50 a second,
  and then look up names at any rate with no record until rows expired. The pool
  therefore answers such a lookup `REFUSED` and does not send it upstream. Room
  for its row is reserved first, as in §2. This costs a sandbox less than
  refusing its requests does: the proxy resolves the names of requests sent
  through it, so those keep working (ADR 0148). A lookup past ADR 0148's rate
  limit is still answered unrecorded while the share has room, as that ADR
  decided. There the gap lasts only as long as the flood, whose recorded rows
  show it.
- **A WebSocket response row** is derived from a recording, after the traffic.
  Dropping it hides no traffic: the connection's own row is reserved (§2), and
  its messages are in the stream recording. Its tokens are dropped with it, so
  the rollup still equals the sum of the rows it was built from.

### 4. The request line has a limit

A request whose method and URL are together longer than 16 KiB, measured as the
row keeps them, is refused 414 before it is sent. Its blocked row keeps the
first 16 KiB and is marked as cut. A sent request's URL is never cut, for the
reason #2570 refuses large headers: the sandbox would choose which part goes
unrecorded. The URL a gateway forwards to is held to the same limit. The limit
applies when the bound is turned off, and not to a client the recorder keeps
nothing of.

The other text a row holds that a client or an origin can choose, such as a TLS
server name, an error, or a model name, is cut to a fixed length. An HTTP row
then has a largest size, about 66 KB as measured above, and §2 can reserve it.

### 5. Refusals and drops are counted, and an operator can see them coming

`/audit/dropped` answers a `client_id` with its own counts, and a pool-wide
reader with the totals, as now. It gains:

- the requests refused under §2 and the lookups refused under §3, apart from
  the rows dropped;
- the bytes the client's rows hold, by kind, and its bound.

A row dropped under §3 is added to `dropped`. No other client's counts change.

Nothing outside `proxy/` reads this route today, so an operator would learn of
the bound only when a box stopped working. The pool agent reads each sandbox's
bytes, bound, and refusals from it on its storage sweep, and reports them with
that sandbox's storage. `discobox admin pool resources` shows them. They are not
added to the sandbox's `totalBytes`, because the pool's own figure already
counts the database (ADR 26-11-14-896 §3).

The trail itself shows when it stops being complete. When the proxy first
refuses a request, refuses a lookup, or drops a row of one kind for the bound,
it writes one blocked HTTP row that names what is being refused or dropped. It
writes at most one for each of these between two sweeps. A small part of the
bound is kept free for these rows.

### 6. The count comes from the rows

Each row stores its charge, in a column whose default is zero. An HTTP or SOCKS
row also stores whether its exchange was admitted, because the blocked flag does
not say so (§2). The other two kinds are known by their table. A client's total,
and the total of each share, is the sum of the charges of its rows. A sweep or a
purge subtracts what it deleted. The totals survive a restart because the rows
do.

- **During a handover** each proxy counts the rows both have committed, and its
  own reservations. The two can pass the bound together by at most what the
  draining proxy has reserved for exchanges it already admitted.
- **Rows from an earlier release** have a charge of zero, whether they predate
  the upgrade or a draining proxy of that release writes them. The bound is
  exact once they have expired, one retention window after the upgrade.
- **A total kept outside the rows** is corrected from them at startup. An
  earlier release run in between deletes rows without subtracting.

### 7. The bound is a pool setting

It reaches the proxy as the retention and the spool budget do: a `PoolPolicy`
field, an environment variable on the pool container, and a `Recording` field.
An unset field serializes away, so existing pools are not recreated. Zero turns
the bound off. An unparsable or negative value is an error.

With `Recording.Retention` at zero, which only an embedder can set, the default
bound does not apply, because no row would ever expire to make room. A bound the
embedder sets explicitly does.

### 8. There is no bound for the whole pool

The database can grow to 2 GiB for each sandbox whose rows it still holds,
archived ones included. A bound shared by the pool would have to refuse one
sandbox's requests because of rows another wrote, and the issue asks that a
flood cost only the sandbox that sends it. `pool resources` already reports the
size of the database (ADR 26-11-14-896 §3).

## Alternatives rejected

- **Drop the row and send the request.** This is what the issue proposed. A
  sandbox could fill its bound with cheap requests, then send anything it liked
  for up to 48 hours with no record. The queue budget has a smaller form of
  this gap: a sandbox loses rows there only while it keeps the queue full, and
  the rows that are written show the flood.
- **Delete the sandbox's oldest rows to make room.** A sandbox could erase the
  record of what it did by sending more requests.
- **One bound with no shares.** One program retrying a denied host, or looking
  names up in a loop, would take away the sandbox's network access.
- **Drop every row marked blocked first.** The flag is also set on exchanges
  that sent data (§2). A sandbox could fill the share with denied requests, send
  data over a WebSocket, and end it with a refused message to lose its row.
- **Answer lookups unrecorded once their share is full**, with a row that says
  when that began. The row would show the gap and leave it open for up to 48
  hours.
- **Refuse with 403, 429, or 503.** A 403 can cost a harness its login (§2).
  Clients retry a 429 or 503 as an outage that ends in seconds or minutes, and a
  harness may show a 429 as its provider's rate limit.
- **A rate limit on rows, like DNS's.** To hold 48 hours to 2 GiB at the
  largest row, it would be about one request every five seconds. An ordinary
  image pull or package install exceeds that at once.
- **A count of rows.** The largest row is over 100 times the smallest. A count
  that bounds the largest would refuse ordinary use.
- **A percentage of the disk, as the spool budget has.** Passing the spool
  budget truncates recordings. Passing this bound refuses requests, so the
  point where it happens should be the same on every pool.
- **A smaller default, 1 GiB.** It holds about 250,000 typical exchanges, 1.5 a
  second for 48 hours. A box that installs packages repeatedly could reach
  that. 2 GiB holds twice as many and is 2% of a VM pool's default 100 GiB data
  disk.

## Open for implementation

- The charge formula. A test must show that it is never less than the file's
  growth, for each kind of row and at the largest row.
- How the running totals are kept and read at startup, and what happens to
  requests until they are known, provided the request path never waits on
  SQLite.
- How a reservation covers a request the proxy sends twice, and when it is
  given back for a row the queue drops.
- How the text the usage extractor adds to a row later is charged.
- The names of the settings and of the new `/audit/dropped` fields, and the
  lengths §4 cuts the other text to.

## Deferred

**A bound for the whole pool.** Revisit if a pool's audit database takes a
share of its disk that matters while every sandbox is under its own bound.

## Consequences

- One sandbox adds at most 2 GiB to the audit database, whatever it sends.
- A sandbox can lose its network access by sending too much, its model API
  included, until older rows expire. That can take up to 48 hours. The hosts the
  pool answers itself are refused too: its Git origin, bundle assets, and build
  registry.
- An operator has no quick way to free one running sandbox. Raising the bound
  raises it for every sandbox on the pool, and takes effect at the pool's next
  reconcile, which saving the setting does not start. A purge removes the rows,
  but it runs only when the sandbox is removed.
- A sandbox that fills its DNS share cannot resolve names itself until older
  rows expire. Its requests through the proxy still work.
- Requests refused after admission, such as retries against an untrusted
  certificate, use the room for sent requests.
- An origin that returns large headers uses up the bound of the sandbox that
  calls it faster. 16 KiB of response headers is the most one response adds.
- A request line over 16 KiB, which used to go through, is refused.
- A purge has a bounded number of rows to delete, so the time it holds the
  recorder's writer is bounded too.
- When this is accepted, the `Status` lines of ADRs 26-10-08-698 and 0148 name
  what it amends. When it is implemented, `proxy/DESIGN.md` "Persistence" states
  the bound, and `proxy/REVIEW.md` gains a rule: a new kind of audit row is
  charged to its client, and is either reserved before its traffic goes out or
  given a share. A row of traffic that went out is never dropped for the bound.
