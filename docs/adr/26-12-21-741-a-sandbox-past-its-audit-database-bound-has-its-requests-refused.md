# 26-12-21-741 — A sandbox past its audit database bound has its requests refused

- **Status**: Proposed
- **Date**: 2026-12-21
- **Issue**: [#2571](https://github.com/discobox-ai/discobox/issues/2571)
- **Amends**: [26-10-08-698](26-10-08-698-the-pool-audit-spool-is-bounded-by-bytes-and-truncates-before-it-deletes.md)
  §2, whose last paragraph leaves the SQLite database without a bound. The
  spool budget and the rest of that ADR stand.
- **Relates to**: [0148](0148-a-sandbox-resolves-names-through-its-pool-over-mtls.md), whose
  rate limit on recorded lookups this keeps;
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
does not follow the number of requests. The write-ahead log and pages freed but
not yet returned to the filesystem are outside the bound too. #2678 covers
returning freed pages, for this store and the others.

### 2. A request is refused when its rows would not fit

Before the proxy sends a request, answers it from the response cache, or hands
it to a host the pool answers itself, it reserves room for every row the
exchange can write. The reservation counts the request's own text as it is, and
the response's at the limit a row keeps. When the rows are written, the
reservation is replaced by their charge. A request that is admitted therefore
always has room for its row, however many are in flight.

- An HTTP request that does not fit is answered 403 through
  `refusalResponse`. The message says that the sandbox has reached its audit
  limit, and that room returns as its older records expire. 403 is what a
  policy refusal answers, git shows its message, and clients do not retry it
  as they retry a 429 or 503.
- A passthrough CONNECT reserves its open and close rows together before it
  dials. One that does not fit is refused the same way.
- A SOCKS connect that does not fit is refused before it dials.
- A tunnel or upgraded stream already open keeps running. Its rows were
  reserved when it was admitted.

A client the recorder keeps nothing of (`ConfigureUnaudited`) has no bound.

### 3. Rows for traffic that did not go out are dropped, within a share

Two kinds of row have a share of the bound, a quarter each. One is dropped when
its share or the whole bound is full. Nothing is refused because of them.

- **Rows of blocked requests.** The request went nowhere, so a missing row
  hides no traffic. With no share of its own, a program retrying a denied host
  would use the whole bound and cost its sandbox all network access.
- **DNS rows.** The proxy already answers a lookup it does not record, past the
  rate limit of ADR 0148, and this keeps that rule. A lookup can carry data
  out, so this is a gap in the trail. ADR 0148 accepted it, and this does not
  widen what a sandbox can do: a sandbox can already pass the rate limit at
  will.

At least half of the bound is always left for requests that are sent.

A WebSocket response row that does not fit is dropped with its tokens, so the
rollup still equals the sum of the rows it was built from. The connection's own
row is reserved (§2), and its messages are in the stream recording.

### 4. The request line has a limit

A request whose method and URL are together longer than 16 KiB, measured as the
row keeps them, is refused 414 before it is sent. Its blocked row keeps the
first 16 KiB and is marked as cut. A sent request's URL is never cut, for the
reason #2570 refuses large headers: the sandbox would choose which part goes
unrecorded.

The other text a row holds that a client or an origin can choose, such as a TLS
server name, an error, or a model name, is cut to a fixed length. An HTTP row
then has a largest size, about 66 KB as measured above, and §2 can reserve it.

### 5. Refusals and drops are counted against the sandbox

`/audit/dropped` answers a `client_id` with its own counts, and a pool-wide
reader with the totals, as now. It gains:

- the requests refused under §2, apart from the rows dropped;
- the bytes the client's rows hold, and its bound.

Rows dropped under §3 are added to `dropped`, or to `dnsDropped` for a lookup.
No other client's counts change.

The first request refused after the client was last under its bound also writes
one blocked row that names the audit limit. A small part of the bound is kept
free for it. The trail then shows when refusals began. Later refusals only
count, and at most one such row is written between two sweeps.

### 6. The count comes from the rows

Each row stores its charge, in a column whose default is zero. A client's total
is the sum of the charges of its rows. A sweep or a purge subtracts what it
deleted. The total survives a restart because the rows do.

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
- **One bound with no shares, and lookups refused past it.** One program
  retrying a denied host, or looking names up in a loop, would take away the
  sandbox's network access.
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
- How the running total is kept and read at startup, provided the request path
  never waits on SQLite.
- The names of the settings and of the new `/audit/dropped` fields, and the
  lengths §4 cuts the other text to.

## Deferred

**A bound for the whole pool.** Revisit if a pool's audit database takes a
share of its disk that matters while every sandbox is under its own bound.

## Consequences

- One sandbox adds at most 2 GiB to the audit database, whatever it sends.
- A sandbox can lose its network access by sending too much, its model API
  included, until older rows expire. That can take up to 48 hours. An operator
  can raise the bound, and purging the sandbox removes its rows.
- An origin that returns large headers uses up the bound of the sandbox that
  calls it faster. 16 KiB of response headers is the most one response adds.
- A request line over 16 KiB, which used to go through, is refused.
- A purge has a bounded number of rows to delete, so the time it holds the
  recorder's writer is bounded too.
- When this is accepted, the `Status` line of ADR 26-10-08-698 names the part of
  §2 it amends. When it is implemented, `proxy/DESIGN.md` "Persistence" states
  the bound, and `proxy/REVIEW.md` gains a rule: a new kind of audit row is
  charged to its client, and is either reserved before its traffic goes out or
  given a share.
