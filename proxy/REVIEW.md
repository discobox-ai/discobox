# Proxy Review Notes

- Every answer the proxy writes itself to an HTTP request goes through
  `proxyAnswer` (JSON `message`; text/plain to a git advertisement), or
  `refusalResponse` when the request was refused and never sent (which adds
  git's RPC form), never a body of its own: `gh` and other API clients show
  a text body as nothing, and git shows neither. The raw-secret refusal was
  missed once when the sentinel one was converted (#1746), and every other
  answer stayed plain text until #1770. An answered refusal records the
  status its response carries, never a constant: a git RPC's refusal is a
  200. Only a 403 and the audit bound's 507 become git's 200: a refusal whose status is part of a
  contract (the unresolved credential's 503 and `Retry-After`, the untrusted
  upstream's 502 and `X-Discobox-Untrusted-Host`) keeps it for git too, or a
  client that reads the status misreads the answer. An answer to a request
  that may have gone out (an upstream that failed) uses `proxyAnswer`, so
  its exchange row never reads 200.
- A refusal that runs after `swapSecrets` (the raw watch's judgement of a
  streamed body runs when the transport reads it) records and authorizes the
  headers as the sandbox sent them, never `req.Header`, which then holds real
  values the audit redacts by header name only. This is for `recordRefusal` and
  `Authorize`, which carry no redaction list; rows that record `req.Header` on
  purpose set `RedactRequestHeaders` from `meta.swappedHeaders`. A streamed
  refusal is answered 403 by `roundTrip` and leaves the one row the judge
  recorded, never a second 502 row.
- A SOCKS row keeps the client's own text since the pool terminates SSH
  (the user it logs in as, the command it runs, a reason that repeats
  either), so a new text field on `SOCKSEvent` goes through `redactSOCKS`
  with the rest. Why: a box holding a raw binding can put the value in its
  SSH user or command, and the row is on the pool's disk; the first version
  of termination redacted only the command (#2158).
- An SSH audit row says what happened to a key: `ssh-auth` for a key the
  remote was offered, never for one x/crypto never reached (it stops at the
  first accepted) or one resolved before a host key that was then refused.
  Why: `discobox-access audit --socks --blocked` reads a row as a key the
  remote rejected (#2158).
- An audit schema change stays writable by the previous release's proxy:
  add a column nullable or with a default, and drop a column only through
  `retiredColumns`, never in a migration of its own. Why: both proxies of a
  pool's handover write one database for up to the drain bound (ADR
  26-11-26-536 §3), and the old one's inserts name every column its schema
  has.
- Anything that adds to the `wg` that `Drain` and `Close` wait on does so
  while something already counts in it: the accept loop holds a count for as
  long as it runs. Why: a connection accepted just before a drain closed the
  listener was added after `Drain`'s `Wait` began at zero, which
  `sync.WaitGroup` forbids.
- Do not put payload blobs in SQLite. Keep cache assets and captured HTTP
  request/response bodies in disk files, and store only audit/cache/spool
  metadata in the database.
- The proxied request path must never synchronously wait on SQLite audit writes.
  New audit data must go through the bounded async recorder or an equivalent
  non-blocking spool.
- A new kind of audit row is charged to its client: add its table to
  `countedModels`, and write, change, and delete its rows inside
  `Recorder.settle`. Its room is either reserved before its traffic goes out, or
  it has a share of the bound. A row of traffic that went out is never dropped
  for the bound. Why: without a charge one sandbox can fill the disk every
  sandbox of its pool shares, and a row dropped after its request went out lets
  a sandbox choose what goes unrecorded (ADR 26-12-21-741).
- A new way to answer a request from anywhere but policy calls `admit` first,
  sets `Admission: meta.admission` on every event of the exchange, and releases
  it when the exchange ends (`TestEveryEndingGivesItsRoomBack`). Why: a
  reservation that is never released takes room from the sandbox until the proxy
  restarts.
- New text on an audit row that a client or an origin can choose is cut to a
  fixed length in `shapeHTTP`, and added at its longest to `largestHTTP`. Why: a
  row larger than its reservation passes the bound.
- A new SSH operation that reaches the remote calls `sshTerminator.admit` before
  it is sent, and releases the admission once its row is recorded. Never copy
  the connect's admission to it, and never record it as allowed with none. Why:
  a row marked allowed is written without a check, so a sandbox could run
  commands on one connection until the disk is full
  (`TestSSHPastTheAuditLimitSendsNothing`).
- The remote is sent the SSH user name before any key is resolved or offered, in
  the "none" request x/crypto always makes first. The `ssh-session` row that
  keeps it whole is admitted and recorded before that request. Never leave the
  name to the keys' rows. Why: a sandbox with no usable key had its user name cut
  on a refused row, or not recorded, after the remote had received all of it.
- Nothing on the recorder's writer goroutine writes a notice (`writeNotice`).
  Why: it queues a row, and can wait for a `Close` that waits for the writer.
- A client's HTTP or SOCKS event goes on the shared queue only through
  `enqueue`, which holds one of the client's budgeted slots for it, and a
  client-chosen size it carries (headers, today) is bounded before it is
  queued: a request that would still go out is refused, and only a request
  that went nowhere, or a response, is cut. Why: on one unbudgeted queue, one
  sandbox's flood of cheap refused requests dropped every other sandbox's
  rows, and its large headers grew each row and queued event without bound
  (#2567).
- A size limit on what a row keeps of a request's content never lets the
  sandbox choose which part goes unrecorded while the request still goes
  out: a request past it is refused, not recorded in part. Why: cutting a
  sent request's headers to the smallest let padding keep the one header the
  sandbox wanted hidden out of the row (#2567). The queue budget gives no
  such guarantee: a sandbox that floods its own share still sends its next
  request, whose row is dropped and counted against it. The issue accepted
  that, and a change that relies on every sent request being recorded must
  not assume otherwise.
- A limit on recorded text is sized for the text after every change made to it,
  such as lowercasing or escaping, not for its size on the wire. Why:
  lowercasing makes three bytes of each byte that is not UTF-8, so a legal DNS
  name of 217 bytes became 594, and a 512-byte limit cut off the domain it was
  sent to.
- A query that runs in every write transaction is checked with
  `EXPLAIN QUERY PLAN` to seek by row ID or an index. Why: with `GROUP BY
  client_id` and only a lower limit on `id`, SQLite scanned a whole index under
  the write lock, and each commit slowed as the trail grew.
- A total kept in memory over rows that two proxies write is summed again when
  the handover ends. Why: a proxy sees the rows the other one adds, but not
  those it deletes or changes.
- A size limit on recorded headers is measured after every redaction the row
  applies. Why: measured on raw values, a long credential header, which the
  row keeps as `[REDACTED]`, was the first left out, and the row lost that it
  was sent at all.
- Audit rows and their spool files must stay reclaimable together. A new spool
  kind must be swept by `Recorder.Sweep`, and anything that holds one open past
  the retention window must be tracked open so the sweep skips it.
- A new spool kind counts toward the spool budget (`Recorder.EnforceBudget`),
  reports its writes to the running total, and defines a truncation point that
  leaves it readable, as `streamCut` does for streams.
- A budget pass must never change a spool file's modification time, delete a
  row, or touch an open spool. The age sweep pairs files with rows by mtime.
- Never parse a model response on the request path. A usage format reads the
  recording (`internal/usage`, run by the audit extractor), so back-population
  can read it again. A spool waiting to be read is held from the budget pass
  (`HoldForUsage`) only until `UsageHoldDeadline`, so the budget's bound holds.
- Change a record's tokens only in the transaction that moves the client's
  rollup by the same difference (`rollUp`), as a `usageWrite` the recorder's
  writer applies, and move it by what the record holds in that transaction,
  never by what was read before it: a purge, or another proxy on the database,
  may have changed or removed the record since. The age sweep must never touch
  `usage_rollups` or `usage_series`; only a purge takes them.
- Read what one transaction writes together in one transaction, on the read
  pool (`r.pools.Read`), as `Usage` does. Why: separate statements can fall
  either side of the writer's commit (a count reported without its series),
  and a transaction on `r.db`, the write pool, begins IMMEDIATE and takes the
  write lock a draining proxy beside this one waits for.
- A record that is not one model response never takes a state `counted()`
  accepts. A WebSocket connection's own row was first marked `recorded`, so a
  route's removal took one request per connection off the rollup and the task
  counted each connection as a request; it is `connection` now.
- A record the age sweep may have taken is never recorded again: a message
  older than the retention is skipped as the recording is read, and again in
  the writer's transaction before its row is created (the sweep does not go
  through the writer, so it can take the row between the two). Its row's
  tokens are still in the rollup, and recording it again counts them twice.
- Anything that passes over the audit database or spool trees every proxy on
  them shares (the sweeper, `Recorder.Reclaim`, the budget pass, the usage
  extractor) stops at `Drain` and starts behind `Config.SweepGate`,
  and anything it holds in memory that the next proxy needs is derived from the
  database instead (`pendingUsageBodies`). Two proxies run on one database during a handover.
- The sweeper's loop runs again on every `OverBudget` wake, which a sandbox can
  cause by uploading. Work added to it must be cheap when there is nothing to
  do, and must not retry something that holds the audit writer off. Missed once:
  a failed `VACUUM` would have run again on each wake (`Recorder.Reclaim`).
- Do not spool a response body the cache stores or serves. The cache entry is
  the record (`BodyFormatCache`), and reading it must not touch the cache's LRU.
- Reclaim one client's audit data only through `Recorder.PurgeClient`, which a
  purge of its sandbox calls. Retention and the spool budget are all that
  remove anything else; an archive or a reap keeps the trail. A purge goes
  through the recorder's writer and closes the client's open spools first: a
  second path that deletes rows or spools races the writer and the budget's
  running total. Closing a spool does not end its exchange: the exchange's row
  is written when it ends, which after a purge can be hours later, so the
  writer drops a purged client's rows and the spools they name
  (`dropPurged`). A new event kind a client's exchange writes goes through it.
  A purge during a handover is run again once the draining proxy has exited
  (`FinishHandover`), never by telling the draining proxy: it is usually the
  older release, which knows of no purge record.
- `Recorder.insert` is the one place a queued audit row is written, and
  `writeRows` the one place that decides how rows are committed: a batch per
  transaction, the whole batch again when the lock or the commit fails, a row
  at a time only when a row is refused. An operation that must not share a
  transaction with rows (a purge, a handover's end, the usage extractor's
  `usageWrite`, which writes `websocket_responses` and the rollup in its own
  transaction through `applyUsage`) is a barrier `run` handles after
  committing what queued before it. Why: one commit per row let the queue
  outgrow its writer on a slow disk (#2263), and a busy lock answered a row at
  a time waits the busy timeout once per row.
- A test that needs the recorder's queue to fill waits until the writer is
  blocked on the held write connection (`stallWriter` in `purge_test.go`),
  never only holds it (`holdWriter`). Why: holding the connection does not
  stop `run` taking queued events into its batch; it blocks only once it
  finds the queue empty, which under `-race` came after most of a test's
  events and left the queue short of full (#2311).
- A test that waits for a client's audit rows sizes `QueueSize` so that half of
  it holds every event the client sends. Why: the client's budget is half the
  queue, and a slow writer drops the rest, so the test reads rows short
  (#2583).
- Something a new row starts (its usage read) is started only once the row is
  committed (`offerUsage` after `writeRows`' commit). Why: a batch that never
  commits never writes the row, and the extractor would read for a row that is
  not there. It reads through the same one-connection write pool as the
  writer, so a read started earlier would only wait for the batch anyway.
- State that an operation on the recorder's writer reads (the handover flag,
  `purged`) is changed, once the proxy serves, only on the writer, by a
  request queued like a purge, never from another goroutine. Why: a purge under way read the handover as
  over when `FinishHandover` cleared it from the sweeper, and was never run
  again.
- A delete of more than a handful of rows (a purge, the age sweep) goes
  through `deleteBatches`, selecting by an index or the primary key, never
  one statement for all of them or a filter on an unindexed column. Why: the
  write lock is held for the statement's whole run, a scan included, and the
  other proxy of a handover waited on it for close to an hour (#2314).
- An audit row's `created_at` stays stamped when its event is recorded: an
  HTTP or SOCKS exchange's end, a DNS lookup's start (before its upstream
  attempts: about 15s at most with a fallback to TCP), never the start of a long exchange. Why: the age
  sweep finds the cutoff by a binary search on the primary key
  (`createdBefore`), which holds only while one writer's `created_at` follows
  its write order. A row stamped earlier sits above the boundary and outlives
  the window. Two writers already break it during a handover, by as much as
  the draining proxy's queue lags (85 minutes in #2314); that is the accepted
  cost, not a margin for more.
- Nothing `Recorder.Close` waits on is unbounded: queued rows, and the
  upgraded streams' spools still being written, get `closeFlushBound` in all,
  and a purge stops with `closing`. A new wait in `Close` joins that bound.
  The one wait before it, `StopUsage`, cancels the extractor and waits for
  its current job to notice: its database reads and writes take the
  extractor's context and a recording's frames check it, but one response
  body is parsed whole, so the wait is up to one body's read. Keep it that
  short: a job may not wait on anything else. Why: a drained proxy
  wrote its queue for 85 minutes on a slow disk, holding the write lock in
  turns with the proxy that took over, and never exited (#2314).
- Everything the retention sweeper runs takes its context, which a drain
  ends: a pass under way stops too. Why: a draining proxy's pass held the
  lock against the proxy taking over and kept the old one from exiting.
- A queued purge runs on `context.WithoutCancel` and the writer never checks
  its caller's context: behind a slow writer the caller times out first, and a
  purge skipped for that is skipped again on every retry, so a box never leaves
  `deleting` (#2250). `Recorder.purged` holds only purges the writer finished,
  because a client in it is what confirms a retry without waiting. That retry
  must not block on the writer's queue either (a full queue behind one stuck
  write is the same livelock): it is offered to the queue without waiting, and
  a spool it cannot take is the age sweep's. `FinishHandover` waits for its
  re-runs instead: a client it runs again is one the writer remembers, and
  only the re-run removes what the draining proxy wrote. Only the recorder's
  `Close` stops a purge, so a proxy closing after its drain exits; one it gave
  up fails unremembered, and the retry reaches the proxy that took over.
- Do not replay anything from a cache entry that its digest does not cover. A
  hit's status and headers are built by `cache.RestoreResponse`, never copied
  from what the origin that filled the entry sent: that origin may be one a
  sandbox controls, and the entry answers every sandbox in the pool.
- Do not sweep the response cache by age. Its entries are content-addressed and
  bounded by the LRU byte ceiling; anything that puts a file in the cache
  directory must be describable by the index, or it leaks past that ceiling.
- Treat a response cache entry and its `.meta` sidecar as shared by every store
  of their key. Several stores of one key can run at once, in one proxy or in
  the two proxies of a handover. A store must replace the size already counted
  for the key, not add to it. A store that fails must not delete the sidecar,
  because another store may have published an entry, and the next start deletes
  an entry that has no sidecar. The cache lock covers one process only, so it
  orders nothing between the two proxies of a handover.
- Do not delete a staged file, a sidecar whose entry this proxy has not indexed,
  an entry with no usable sidecar, or an entry that cannot be opened from the
  response cache at a start while another proxy may write the directory. Each
  may be part of that proxy's store in progress. Delete them at a start with no
  `Config.SweepGate`, or in `FinishHandover`, which runs after the gate opens and
  skips the files this process is writing (`Cache.staged`). Eviction down to the
  ceiling still runs at every start, and deletes an indexed entry with its
  sidecar. That costs one fetch again, as a hit on an entry that is not whole
  does below.
- Do delete a response cache entry whose body is not the recorded length at a
  start, even while another proxy writes the directory, and leave its sidecar.
  The entry is under its final name, so no store is writing it. Keeping such
  entries until the draining proxy exits would hold two full caches on disk
  during an upgrade.
- A hit on an entry that is not whole deletes the entry and its sidecar, during
  a handover too. If the draining proxy is about to publish an entry of the same
  key, that entry is left without a sidecar. `FinishHandover` deletes it, and
  the next request fetches it again. That costs one fetch, so the hit does not
  need to know whether a handover is under way.
- Do not serve a response cache entry without comparing its body to the length
  its header line records (`openEntry`). A hit sends the digest of the full body
  and does not hash the file, so a file that a hard stop cut short would reach
  the client as a complete `200`.
- Do not remove or change a field in a response cache entry's header line
  without reading how released versions use it (`git show
  <tag>:proxy/internal/cache/cache.go`). An older release reads new entries
  after a rollback and while it drains. Leaving out `StatusCode` made v0.20.0
  answer every hit with status 0.
- Apply any limit on reading a response cache entry when the entry is stored
  too. A stored response is not spooled, so an entry that no read can open
  leaves its audit row with no body, and a sandbox's own origin picks the
  `Content-Type` in the header line.
- Handle a failure of `fsdurable.File.Commit` in a response cache store as one
  that can come after the rename. The directory sync is the last step, so the
  entry can be in place while `Commit` returns an error. Count that entry, or its
  file is on disk with nothing counting it.
- Sync a response cache entry's data before taking the cache lock. Every lookup
  takes that lock, so syncing a large layer under it holds up every hit.
- Every dial to a client's destination goes through `destinationDialer`
  (`httpProxy.destinations`), never a `net.Dialer` of its own: it is what keeps
  a sandbox off the pool's own loopback (ADR 26-10-29-160 §3). It also blocks
  link-local and cloud metadata addresses (`publicaddr.LinkLocalOrMetadata`).
  A transport for
  client traffic is a clone of the proxy's `Tr`, which carries it.
- Do not add a way to lift the block on link-local and cloud metadata
  addresses. `AllowLoopbackDestinations` does not lift it. A `PublicOnly`
  pool's `Allowed` list does not lift it. No pool setting or environment
  variable may lift it. `pool-agent/destfence` blocks the same addresses for
  the image builder and Git fetches, from the same list. Why: the sponsor of
  #2573 decided the block is not configurable. An operator's list that named
  a metadata address would hand the pool's cloud credentials to every
  sandbox. Other private ranges are not blocked by default. Only `PublicOnly`
  blocks them.
- `destinationDialer` records each connection it makes with the rule it was
  made under, and `closeStale` closes every one made under an earlier rule,
  busy ones too, when the rule narrows. Closing the idle pool alone leaves an
  HTTP/2 connection with an open stream in the transport, which later requests
  reuse with no dial and so no check of the address. A wrapper over a dialed
  connection has `CloseWrite` only if the connection has it
  (`halfClosableConn`), since the relays decide what to wait for by it.
- The lookup `refuseNamed` caches (`resolveNamed`) keeps an answer and "no such
  host" only. A failure the caller can cause (a cancelled request, a timeout
  against a name server it controls) passes the check for the request it ended,
  so keeping it would pass the name for as long as it is kept.
- A limit on destinations applies to what goes to an upstream proxy too, which
  never passes `destinationDialer.Control`: `refuseNamed` reads the name
  through `hostscope.Normalize` and resolves it before handing it over. A check
  of literal addresses alone let a DNS name for a private address through.
  "Does not resolve" passes only for a name the resolver can ask about: Go
  answers "no such host" for a malformed one that glibc resolves. Check the
  authority the upstream is told, which for plain HTTP is `req.Host`, not only
  `req.URL`.
- Preserve mTLS as the pool host proxy client identity boundary. Do not accept
  client identity from sandbox-supplied headers.
- Carry a client's identity with its connection: on the request context
  (`withClientIdentity`), in goproxy's `UserData` for a MITM'd tunnel's
  requests (`connectTunnel`), in a SOCKS connection's own rule. Never key it
  by network address, which another connection can report too (#2415), and
  refuse a request, CONNECT or SOCKS connect with an empty client ID: the
  filter reads a client it does not list as unrestricted.
- Anything in a sandbox that reaches a pool service dials through
  `bridge.Dialer`, never a `tls.Dial` over `"tcp"` of its own: the URL's scheme
  picks the transport (`wire`), and a sandbox in a host-VM pool has no network
  to dial TCP over (ADR 0144 §4). The transport changes; the mTLS on top never
  does.
- Behind an edge, identity still comes only from the client certificate inside
  the tunnel. Never authenticate a sandbox by a header on the upgrade request,
  signed or set by the edge (ADR 26-10-23-719): the edge reads and can replay
  anything outside the inner TLS.
- A `wstunnel` tunnel carries one stream at a time. Do not multiplex streams
  onto one; concurrent streams take concurrent tunnels, so no stream shares
  another's congestion window.
- Policy and audit behavior must remain client-scoped. Destination rules,
  gateways, upgraded-stream metadata, and audit query surfaces
  must preserve the authenticated client ID.
- Runtime policy changes go through `ApplyConfig` only; do not add an HTTP
  config API to the proxy without revisiting the design.
- The control API's one write is the purge of one client's audit. Do not add
  another without revisiting the design. Keep audit and stream retrieval scoped
  by the authenticated client/sandbox ID, and do not serve arbitrary spool paths.
- If `Control.TrustPublicKey` is configured, do not bypass PASETO auth on
  control endpoints. Tokens must use the proxy control audience; a read needs
  `audit:read`, and sandbox-scoped tokens must not read another `client_id`. A
  purge needs `audit:purge` and a `sandbox_id` that is the client purged; a
  read scope never grants it.
- Every control read answers only for `client_id` when one is given,
  counters and totals included, and a new read route joins
  `TestControlAuthSandboxTokenNarrowsEveryUnscopedRoute`. `scopeToToken` only
  rewrites the query: a handler that never reads `client_id` still answers for
  the whole pool, which is how `/audit/dropped` handed a sandbox token every
  sandbox's drop counts.
- Raw upgraded-stream payloads and normal HTTP bodies belong in disk spool
  files, not SQLite. SQLite rows should store only file metadata, byte counts,
  and drop counters.
- Do not mutate `goproxy` package-level CONNECT actions or CA state. Keep MITM
  actions on the proxy instance.
- Every `goproxy.NewProxyHttpServer`, a test's stand-in upstream included,
  sets `ConnectDial = nil`. Why: the constructor points it at `HTTPS_PROXY`,
  ignoring `NO_PROXY`. In a discobox that is the box's egress proxy, which
  need not reach an origin on the box's own addresses, so a test's CONNECT
  failed with a 502 (#2341).
- Only the hostname of a `CONNECT` binds the requests read from its MITM'd
  tunnel (`misdirected`). The port binds only an HTTP/1 origin-form request
  (`GET /path`), and only because `connectTunnel.pin` puts it back: goproxy
  builds that request's URL from its inner `Host` header
  (elazarl/goproxy#799), so without `pin` a sandbox could `CONNECT host:443`
  and reach `host:22`, or skip the upgrade to TLS. An absolute-form URL or an
  h2 `:authority` goes to the port it names. So never trust a decision made
  on the `CONNECT` port for the requests inside: re-judge it per request, and
  re-check `pin` on every goproxy bump.
- Redact credential-like headers and every header name a gateway touches.
  Never persist a gateway's header values in audit rows.
- Keep certificate preparation callable without starting the proxy listener.
- The MITM leaf cache is keyed by client and host (`leafKey`), never by host
  alone. Why: a sandbox sees the leaf's `NotBefore`, so a leaf shared by host
  would show it which hosts other sandboxes connect to.
- What is kept under a key a sandbox chooses is bounded in bytes as well as
  entries, and the key is copied (`strings.Clone`). Why: a `CONNECT` host is a
  slice of the request line, which can be as long as a request head, so a
  length check alone does not stop a short key keeping about 1 MB.
- A gateway rewrites only the copy `roundTrip` sends. Nothing before it — the
  filter, the swap, the authorizer, the cache key, the audit row, a credential
  report — may see the gateway's URL or headers: they judge and record the
  request as the sandbox sent it (ADR 26-10-16-470 §3).
- Never send a gateway's request without a header it takes from the server's
  environment, and never fall back to the original host. Unset is a 502; no
  answer is a 503.
- Anything the proxy asks the control plane for on the request path follows
  ADR 26-10-14-482's outage rules — retry within the window
  (`secrets.RetryTransient`), serve what is held, then a 503 with
  `X-Should-Retry` — or a server restart fails every such request.
- A gateway matches the host and path the way policy and the upstream read
  them: no trailing dot, unreserved escapes decoded (`/%761` is `/v1`), dot
  and empty segments resolved, the cleaned path forwarded, an encoded slash
  refused, and every reading of `;` parameters (kept, stripped, stripped from
  `%3B`) agreeing on the route. So must every reading of an empty segment,
  under each of those: merged before dot segments resolve, removed by a `..`
  as any segment is, and emptied by stripping parameters after the slashes
  were merged (`/v1//../x` is `/x` to the first and `/v1/x` to the second).
  Merging them alone sends that request around a `/v1` gateway (#2472). A route's own match and target hold no `;`
  or `%3B` at all: a match with one is under no route once they are
  stripped, and a target's `..;` steps out of its own prefix, which no check
  on the request's path can see. Matching the raw URL lets a sandbox
  step around a gateway or out of its target's prefix with the gateway's key.
- SOCKS carries CONNECT alone. The SOCKS rule refuses BIND and UDP
  ASSOCIATE for every client, before the library dispatches them: the library
  serves UDP ASSOCIATE by default, relaying datagrams the allow list and the
  audit never see (#2568). It refuses any other command code itself, before
  the rule runs, unaudited. Never resolve a SOCKS name before the rule judges it (the
  server's resolver is `socksNoLookup`): a lookup first lets a restricted
  client make the pool resolve a name it is refused, and a failed lookup
  answers before anything is audited.
- A rule keyed by a destination host (a secret route, a report scope, a pool
  host, a gateway's origin) compares both sides in `hostscope.Normalize`
  form, and its test sends every spelling of the host that reaches it
  alike: `h.`, and for a rule on an IPv4 address its mapped forms
  (`::ffff:a.b.c.d`, `::ffff:xxxx:xxxx`), which Go dials over IPv4, the
  numeric and short forms inet_aton reads (`3221225985`, `a.b`, octal,
  `0x`), which an upstream proxy's getaddrinfo resolves though Go's resolver
  refuses them, and its well-known NAT64 form (`64:ff9b::a.b.c.d`), which a
  NAT64 network routes to it; and for any host the spellings Go's transport
  maps to it before it dials (UTS 46): fullwidth digits or letters
  (`１２７.0.0.1`, `127.0.0.１`, `ＡＰＩ.h`) and U+3002 for a dot
  (`127。0。0。1`). A rule that read one as another host was stepped around:
  a gateway and a secret route's block under an open `*`, by `h.` (#1538),
  by a mapped address (#1621), by a numeric spelling (#2021), and an IP
  address admitted by `*` by a fullwidth one (#2491). A port is read as its number (`hostport.Port`): Go dials
  `h:0443` and `h:+443` as port 443, and `h:` as the scheme's default, so a
  rule keyed by a port (a gateway's origin, a trust pin, the tunnel's TLS
  upgrade) that read it as a string was stepped around by a padded one
  (#2470). The request and CONNECT handlers refuse an authority whose port
  is not written so before any policy reads it, and each rule still reads
  its own port through `hostport.Port`; a test of a port-keyed rule sends
  `:0443`. They refuse one whose host is not written in ASCII the same way
  (`authorityRefusal`), and the SOCKS rule refuses such a destination:
  `net/http` dials a mapped host directly but hands an upstream proxy the
  unmapped host's punycode, so mapping in `Normalize` alone let an entry for
  `example.com` admit `ｅxample.com` and send it on as
  `xn--xample-hy68a.com`, a name anyone can register (#2491). Test a
  host-keyed change with an upstream proxy configured, not only a direct
  dial. A zone is part of the host only on a link-scoped address
  (`fe80::/10`, link- or interface-local multicast), where it picks the link
  and so the machine; anywhere else the kernel ignores it, so `Normalize`
  drops it and a test of a rule on such an address sends it zoned too. The
  misdirected check and the passthrough's server-name check read an
  authority through `Normalize` too, so they agree with policy on every
  spelling, and so does egress `Match`; the MITM leaf's name is
  `hostscope.Host`'s (below). A hand-written reader is the bug again:
  `internalHost` alone keeps its own, and differs from `Normalize` only
  where nothing can be dialed by it. It drops any final dot, where
  `Normalize` drops only one that follows a label character, so they differ
  on `h..`, `.`, `*.` and `a*.`, names Go's resolver refuses (an upstream
  proxy is handed them as written). It compares the gate's host and a pool
  host through `Normalize`, as `IsGate` and the pool hosts' own check do: a
  gate check that only lowercased let `*` admit a fullwidth spelling of the
  gate host, which the transport maps and dials out (#2491).
- Egress `Match` uses `netip.ParseAddr` after normalization so a zoned
  literal still matches only IP and CIDR entries. Egress entries cover an
  address on every link, so the matcher compares its address bytes (#2022).
- A change to what `hostscope.Normalize` reads as an address changes both
  sides of every match, so check each rule's stored side too. Egress reads
  an address entry in one place, `entryPrefix`, which both `NewMatcher` and
  the coverage check (`entryCovers`) call: a reader that differs from the
  matcher lets a child policy reach what its creator cannot (`*` "covering"
  `2852039166`, which is 169.254.169.254). Twice a `Normalize` change left
  egress's entry side behind (#1621, #2021).
- An egress CIDR is read as written, never as the IPv4 range a NAT64 prefix
  embeds: `64:ff9b::/96` read as `0.0.0.0/0` admits the metadata address and
  private ranges, which NAT64 never routes (RFC 6052 §3.1). A single address
  entry names one address, so it is read as that address.
- Never add a refusal to `ValidateEntry` for an entry that was valid: the
  proxy validates every client's stored list on each config apply, so one
  old entry fails the pool's whole config.
- `Normalize` is for comparing. What the proxy presents or dials is the host
  as written (`hostscope.Host`): the MITM leaf names what the client asked
  for, which it verifies against, and a gateway's target is sent as
  configured. A NAT64 address is not equal to the IPv4 address `Normalize`
  reads it as, and is reachable only as written on the IPv6-only network it
  exists for (#2021).
- A 401 is evidence about a swapped credential only if the credential reached
  the upstream. A gateway that removes or sets the header it was swapped into
  makes the answer the gateway's: never retry or report it.
- Avoid importing server internals. The package lives in the root module and
  is consumed through root-module contracts: `pool-agent/proxyagent` runs the
  pool proxy, and sandbox-agent imports only `proxy/bridge`.
- Never persist a swapped secret value. Any header whose value was
  secret-swapped must be added to the audit redaction set, and a query-param
  swap must record the pre-swap URL. Real values must never reach an audit row,
  spool, or cache key.
- Sentinel detection is exact-set matching over a client's configured sentinel
  strings; do not add prefix/format heuristics that could misclassify real
  tokens. Sentinels are non-secret; the real value comes only from the injected
  `secrets.Resolver`.
- Base64 is a transport encoding, not an exception to that: a token is decoded,
  matched against the same sentinel set, and rewritten only when a sentinel
  resolved. Re-encode with the encoding the token arrived in — a value that
  comes back re-padded or in the other alphabet is a corrupted request. Never
  rewrite a token on anything weaker than a sentinel match.
- `tokenEncoding` must keep the property that the encoding it picks re-encodes
  the token it was given to itself, so passing a token through cannot reshape
  it. Its ambiguous case (a multiple of 4, no `=`, no character 62/63) is a
  documented default, not an inference; changing which way it defaults changes
  what `Authorization: Basic` receives.
- Any new place a value is scanned for a sentinel anywhere in it — a header,
  a query parameter — must go through `swapSentinels`, so the literal and
  base64 forms stay one behavior. `Apply` and `ApplyPrevious` share it
  deliberately; a second hand-written scan loop is how one of them silently
  stops covering an encoding. A body place is the one exception, on purpose:
  it swaps only a sentinel that is the whole value at a named place — the
  JSON string at a pointer (`MatchBody`), or a form field's decoded value
  (`MatchForm`) — never one inside a longer string or a base64 token, so
  each body kind has its own walk (a JSON body's is over
  `secretroute.ParseDocument`'s strings), and `Apply` swaps exactly what it found,
  through `BodyUses`, writing it back in that body's own encoding (a JSON
  string, or `url.QueryEscape`). A new body kind is a third walk of the same
  shape, never a scan for a sentinel anywhere in the body.
- Every place a sentinel is read out of JSON, a body place or a WebSocket
  message place, goes through `secretroute`'s strict reader
  (`ParseDocument`, `ParseMessage`), never a decoder of its own. A lenient
  one (`encoding/json`'s tokenizer) turns an unpaired surrogate into U+FFFD,
  so the proxy reads a document differently from an origin that rejects or
  keeps it; that was fixed once for messages and once again for bodies
  (#1455).
- The resolver is a stable construction dependency, not reloadable config. It
  must be preserved across `ApplyConfig`; only the sentinel set and swap tuning
  come from `Config.Secrets`.
- On resolver denial or pending approval, leave the sentinel in place
  (fail-closed on the secret) and send the request. On a transient resolver
  error, never send it: retry within the window, then refuse the whole request
  with a `503` (ADR 26-10-14-482 §2). A raw sentinel reaching an upstream
  because the control plane blinked is the bug that ADR fixes; no path —
  first attempt or the `401` retry — may send one for that reason. Nor may
  the retry pass the upstream's refusal through when its fresh resolve failed
  transiently: that is the same dead login by another route (ADR 26-11-17-078
  §2).
- A trust's endpoint is spelled in two places that must agree on every
  spelling, its port included: `agentcreds.TrustHost`, which the control
  plane stores a trust under and the pool agent reads it with, and
  `trustEndpoint`, which `HostTrust.Validate` and the pin lookup use. A trust
  the first keeps and the second refuses is granted by a person and then
  dropped by the pool agent with a log line (#2470).
- Keep one `Swapper` for the life of the proxy. `ApplyConfig` reconfigures it
  in place (`Swapper.Reconfigure`); building a new one empties the resolve
  cache on every trust refresh, and a control-plane outage then finds nothing
  to serve (ADR 26-10-14-482 §1). Anything cached for a `(client, sentinel)`
  that leaves the set is dropped at that publish, and a late answer for it is
  not stored.
- A sandbox sizes the `Swapper`'s cache by the hosts it names, so delete from
  `cache` or `previous` in bulk only through `prune`. A Go map keeps the room
  of its largest size, and `prune` copies a map that lost most of its entries.
  A loop that deletes before `prune` counts them hides the loss from it.
- A 401 on a *swapped* request is retried once, and only ever with a credential
  that differs from the one just rejected. Never retry the same value, never
  retry more than once, and never retry a request whose body was too large to
  hold — a retry must not become a way to duplicate or amplify upstream load.
- Never read a request body of undeclared length ahead of sending it. Over
  HTTP/2 every body is a stream, and a bidirectional gRPC call waits on the
  response before it sends more; anything that needs the body whole copies it
  as it passes, as the retry does.
- goproxy replaces the empty `Body` of an HTTP/2 request with `http.NoBody`
  only when it forwards the request itself. The request handler answers the
  gate host and the pool hosts, so the handler has to make the same
  replacement before it calls either one. Without the replacement, Go's client
  forwards the request as a chunked body with no `Content-Type`, and the
  control plane answers 400 on every route whose body is optional (#2763).
  Any other code that sends a request without returning it to goproxy, such as
  the retry after a 401, needs the same replacement (#2766 tracks the retry).
- Whatever reads a request body before it is sent — the route body
  (`routeBody`) — puts back exactly what it read in front of the rest, and is
  bounded before and after decoding. A body a protocol route cannot read
  answers false, never an empty or partial body: an open route must not match
  what nobody read.
- A rejection is reported off the request path, never on it, and never more
  than once per `(client, sentinel, host)` per cooldown. Reporting state belongs
  to the proxy, not the `Swapper`: the `Swapper` forgets a sentinel that leaves
  its client's set, and a rejection's cooldown must outlive that.
- A report names a sentinel, a client and a host. Never put a resolved value, or
  anything derived from one, into a report.
- A queue the datapath writes to and shutdown closes needs the close guard, not
  just the bounded drop: `Server.Close` stops waiting for in-flight connections
  after 30s, so an enqueue after the close is reachable and would panic the
  proxy rather than drop.
- A change to how a hijacked connection ends covers every path that takes
  one over: a plain request's upgrade, goproxy's MITM loop (every `wss://`
  connection), and a passthrough tunnel. Change it in `servedConn.Close`,
  which they all close through, and test the MITM path too: the lingering
  close for #1872 first covered only the plain upgrade its test drove.
- A hijacked connection is closed (`servedConn.Close`, which lingers) only
  once nothing else reads it, but for an upgrade relay's surviving direction,
  which writes into a stream that refuses it. Half-close mid-stream with
  `CloseWrite`, never `Close`: a passthrough tunnel's `closeWrite(client)` fell
  back to `Close` while its own copy still read the client, and the linger
  took a share of the client's bytes from the server.
- Nothing the client sends after an upgraded stream's row is written reaches
  the origin (`upgradedResponseStream.Write` refuses it). goproxy keeps the
  relay's client-to-origin direction running after the origin ends (it
  half-closes the client and waits), and the client connection lingers after
  that, so a stream that still passed writes on would send bytes the audit
  never sees.
- Which direction an upgrade relay waits on is decided by which side has
  `CloseWrite`: goproxy (elazarl/goproxy#820) half-closes the destination of
  the direction that ended cleanly (the origin ending half-closes the client)
  and waits for the other direction only if that half-close worked. The client's connections (`servedConn`, the MITM `tls.Conn`,
  `readBufferedConn`) can; the upstream's stream cannot. So adding or removing
  `CloseWrite` on a wrapper, or a goproxy bump, changes when an upgraded
  connection ends: re-check that an origin that ends first still leaves the
  relay to end on the client, and a client that ends first still ends it.
- goproxy relays any `101` whose response carries `Upgrade` and
  `Connection: upgrade`, without checking the request offered one
  (elazarl/goproxy#816). `selectedUpgradeProtocol` in the response handler is
  the only request-side check, so every response from a network peer —
  upstream, gateway, pool host, gate, the refused-credential retry — passes
  it, and an early return there (`meta.answered`, `meta.cacheHit`) carries only
  a response the proxy wrote itself. Why: an origin answering `101` to a plain
  request would otherwise get a raw stream nothing audits, spools, redacts or
  inspects. Re-check it on every goproxy bump.
- Bound everything a lingering close does with one deadline set first,
  `CloseWrite` included: a TLS connection's `CloseWrite` waits for a write in
  progress, and the relay can be stuck writing to a client that stopped
  reading.
- Whatever takes over a hijacked connection must close it when done, and
  `Server.Close` keeps the recorder open until then (`httpProxy.serveConn`
  waits for the close and the handler's return). A hijack path that never
  closes holds every shutdown for its full 30s. Closing the connection is not
  the end of recording on it, though: `Server.Close` closing a passthrough
  tunnel's client ends its directions before it writes its close row, and an
  upgrade's relay or an h2 stream records on goroutines no connection waits
  for. A row written off the serving
  goroutine is counted in `httpProxy.recording` from when its work begins.
- Only a 2xx retracts a rejection. A 3xx is frequently how an upstream says a
  session is dead.
- Only a request this proxy swapped a credential into may be reported. A 401 on
  a credential the sandbox brought itself is not evidence about a secret.
- Keep the previous-value memory out of the cache entry. `Invalidate` drops the
  entry, and the fallback exists precisely to outlive the value being dropped.
- A denial drops the displaced value too, and the 401 retry reads the
  displaced values (`ApplyPrevious`) only after its fresh resolve. Read before
  it, they still hold the value of a sentinel that resolve just found revoked,
  and the retry sends it. A unit test of the `Swapper` cannot see this order;
  the proxy-level retry test does.
- Read a body for a place only of the kind its Content-Type says it is: a
  JSON pointer in a JSON body, a form place in a body whose every
  Content-Type is `application/x-www-form-urlencoded`. A form carrying a
  sentinel is refused, never guessed at, when the upstream could read it
  otherwise than the proxy: a field a place names twice, in any case
  (frameworks keep the first or the last, and some read names without case), a `;` in a pair (some split on it), or a pair that
  does not unescape.
- Swap in a request body only at a body place, and only with the body the
  sandbox sent spooled in its place (`preSwapBody`): the spool reading the
  body that is sent would capture the credential. The response to a body
  swap is the credential's exchange, so its body is never spooled or cached
  and its header values are redacted but for framing (`bodySwapped`,
  `responseHeaders`).
- An inspected WebSocket connection sends nothing of a message before the
  whole of it is decided, and never falls back to copying: an oversized
  message, a frame it cannot read, or an unsupported extension ends the
  connection rather than streaming past the scan. Frames are read only
  through `internal/wsframe`, by enforcement and the audit capture alike;
  each owns its failure: enforcement closes, while the audit capture stops
  on what it cannot read and traffic goes on, which permission must never do.
- A message is decided again when it is sent (`Swapper.Decide`), and read
  again after any configuration change while it waited: a value resolved
  under one configuration must not go out under another, and a sentinel
  taken from the sandbox stays one its messages are refused for.
- A refusal reason never names what the sandbox sent but a pointer and why:
  a pointer through a member name holding the sentinel would carry it, so a
  member-name refusal names the parent. Anything the sandbox wrote goes into
  a reason through `secretroute.Safe`, never a lookalike: a second copy cut
  bytes instead of runes and escaped nothing (made twice now).
- Never hold `Swapper.publish` (`Swapper.Decide`) across network I/O. Every
  `Reconfigure` for the whole pool waits on it, and an origin that stops
  reading would hold every sandbox's revocations behind one socket. Decide
  under it, then write — but take the connection's write lock before
  deciding and hold it until the frame is written: a decided message that
  then waits behind a ping or another message on a stalled origin can go
  out after the revocation it was decided before. This order has been wrong
  both ways once each.
- `Resolver.Authorize` answers from what the resolver holds and honours its
  context: `Swapper.Decide` calls it under the publish lock with a context
  bounded by `decideBound`. A resolver that asked the control plane there
  would make every pool configuration wait on the network.
- Every new place a credential is swapped into keeps its value out of what
  comes back: a body swap's response is not spooled (`bodySwapped`), a
  message swap's values are added to the connection's capture redactions
  before the message is sent (`StreamSession.Redact`), and an upgrade
  handshake's (`Result.Echoes`, kept on `requestMeta.echoes`) as its stream
  opens. An origin echoing the token otherwise writes it to the pool's disk.
  A new swap fills `Result.Echoes` for what it swapped. An echo form is what
  the swap wrote, not a re-encoding of the value: a query swap keeps the
  client's spelling of the bytes the sentinel and the value share
  (`spliceQueryValue`), so its echoes are the spliced value and the stretch
  it rewrote (`eachQueryValue`). Re-encodings missed a percent-encoded
  shared prefix and a Basic token's raw `/` and `=`.
- A swap place that is turned on, or made unconditional, is a new place
  under the rule above, even when its code already existed: the query swap
  sat behind an option nothing set, and turning it on found its response
  spooled and its gateway forwarding the query from before the swap. Check
  the response trail and every copy of the request made before the swap.
- The query and a URL-encoded form body are one encoding, read by one rule:
  a pair that does not unescape or holds a `;`, carrying a sentinel, is
  refused in either (`ErrQueryNotReadable`, `ErrBodyNotForm`). A sentinel
  the proxy skips goes out unjudged by any route.
- They share the reader, not the writer. A query swap rewrites only the
  stretch from the first byte it changed to the last (`spliceQueryValue`),
  never the client's encoding of the bytes around it (in a value with two
  sentinels, the bytes between them are inside the stretch): a `+` the
  client wrote is a space to a form reader and a plus to an RFC 3986 one, and
  only the client knows which it meant. What it writes is `escapeQueryValue`
  (a space as `%20`), never `url.QueryEscape`'s `+`. A form body place keeps
  `url.QueryEscape`, since only form decoders read it. #1897 got this wrong
  both ways before it got it right.
- Only a query parameter's value is swapped, so a sentinel in a name, or a
  bare `?SENTINEL`, is refused (`ErrQueryNameSentinel`). #1897 first let
  both through: a skipped place must be refused, not passed.
- A capture is redacted where a value is whole, never one read at a time: a
  WebSocket capture redacts the decoded message, a raw upgraded stream holds
  back, per direction, the longest pattern less a byte (`spoolRedaction`) and
  redacts as it writes. Why: redacting each chunk as it was read let a value
  split across two reads reach the spool in halves.
- A response that cannot carry a body (HEAD, 1xx, 204, 304; see
  `bodyAllowed`) leaves the handler with `http.NoBody` and nothing wrapped
  around it (`discardBody`). A cache hit never is one: `ShouldCache` admits
  only a `GET` and `RestoreResponse` always answers `200`, so the hit path has
  no `discardBody`. Letting a `HEAD` or a stored non-`200` reach a hit brings
  back the desync below.
  A 1xx, 204, or 304 also loses its transfer coding, since goproxy keeps an
  origin's chunked coding and writes a chunk terminator for it, and the terminator
  stays on the kept-alive connection for the client to read as the next
  response. A HEAD keeps its transfer coding: it describes the GET, and
  without it net/http closes the connection after an unsized HEAD.
- A reader wrapped around a response body returns its source's read error as
  it is, never `io.EOF` or a short clean end in its place. The sandbox's leg is
  chunked whatever the origin sent, so that error is the only thing that makes
  the proxy abort the response instead of finalizing a truncated body as whole
  (#655; see Incomplete Response Bodies in `DESIGN.md`).
- A new place the audit trail keeps request or response text — a row field, a
  spool, a span attribute — goes through the recorder's redactor
  (`Recorder.SetRedactor`), or a client's raw secret (ADR 26-10-27-840) is
  written down in it. The redactor is applied to copies; never redact the
  live request, which still has to carry the value on its routes.
- Text a client chooses outside any request is client text too: a
  passthrough tunnel's ClientHello (its SNI and ALPN) is redacted with the
  row (`redactHTTP`, the `Tunnel` fields), and so is a dial error, which
  repeats the authority. A span has no redactor, so ClientHello text never
  goes on one. The CONNECT authority is the exception every CONNECT span
  already makes (`proxy.http.connect_host`), so a dial error naming it may
  go on the span as well.
- A raw secret is judged on the request as the sandbox sent it, before the
  cache, a gateway or a swap touches it (`watchRaw`). A body is never read
  ahead past `rawBodyScanLimit` or when its length is undeclared: a stream
  whose sender waits on the response would never end.
- Whether a client has raw secrets to watch for is read from its configured
  raw sentinels (`SecretClient.Raw`), never from the values fetched so far.
  A request from a client with one whose value is not held waits for it and
  is refused if it does not come (`Swapper.AwaitRaw`); treating "nothing
  fetched" as "nothing to watch for" sends the value out unwatched whenever
  the control plane was slow or down.
- A request that carried a raw value is kept out of the response cache, both
  read and write: anything derived from the request that lands on the pool's
  disk — a cache key, an entry's metadata — can hold the value.
- A decoded WebSocket spool stops writing after its first storage failure,
  across both directions, and counts the lost capture bytes. Appending after
  a partial record makes later messages look like the missing payload.
- A message record with a complete header but a missing nonempty payload is
  truncated, not clean EOF. Normalize that `io.ReadFull` EOF so the viewer
  cannot silently omit an interrupted message.

- Strip all userinfo from private upstream proxy URLs in responses, probe results
  and tunnel audit metadata. `url.URL.Redacted` retains the username, which is
  also a credential and must never reach sandbox diagnostics.

- In `Server` and `Forwarder`, the listener, every `wg.Add` that `Close`
  waits on (an accepted connection, the retention sweeper), and the tracking
  of an accepted connection in `conns` happen under `connMu` after a check of
  `closed`, which `Close` closes under that lock. Otherwise a `Close` racing
  startup misses what started, and then a closed proxy keeps serving or its
  `wg.Wait` races an `Add` at zero. A connection tracked later from inside an
  already-counted goroutine (`Forwarder.trackConn` for the dialed side) needs
  no check: `Close` closing the local side ends that goroutine, which closes it.
- The bridge's `splice` half-closes the far side only when the client's
  direction ends at an EOF; when it ends in an error, it closes the far side
  outright. Why: the far side dialed while `Close` ran is tracked after
  `Close` closed everything, so the error from the closed local side is all
  that ends it, and a half-close there leaves a silent pool connection held
  and `Close` waiting out its bound (#2194's first cut did that).
- A test whose origin reads a refused upgrade's upstream, which the proxy
  closes at once with the origin's bytes unread (`refuseUpgrade`), accepts a
  reset there as well as an EOF, matched through `isConnReset`
  (`syscall.ECONNRESET` never matches on Windows, which reports the reset as
  `WSAECONNRESET` or `WSAECONNABORTED`), and still fails on its deadline,
  which is the proxy never closing. A client connection the proxy
  took over is different: its close lingers (`servedConn.Close`), so a client
  test never accepts a reset. Why: a close with bytes unread is a reset, which
  a plain origin reads on every OS and a TLS one reads on Windows in place of
  the close_notify sent before it (#2305, and #2636 for the abort).
- When `splice`'s far side ends first, the client is half-closed and drained,
  never closed with input unread; when the bound closes the far side under a
  blocked write, the client still gets its own short drain (`spliceDrain`).
  Why: a deadline shared by the drain and the bound expired together and reset
  a client that had finished its send while it waited (#2193's first cut).
- A test that says a reset client still got its bytes must read them before
  the reset, concurrently, never after the code under test returns: Linux
  keeps what a reset connection had received, Windows drops it, and CI runs
  these tests on Windows. A proxy test has passed only on Linux this way
  twice (#1872, #2193's first cut).
- A `splice` test holds toRemote at the bound with a far side whose `Write`
  blocks until it is closed (`stalledConn`), never by filling real buffers,
  and asserts the drain by what was read before the client's side closed
  (`countingConn`), not by a client send held over the bound. Why: a client
  send held at a zero window for `spliceLinger` reopens, now and then, into
  a dropped segment whose retransmission, backed off by the wait, comes
  after `spliceDrain`; buffers pinned small failed that way on every Linux
  CI run, and Windows ignores them (#2373). A client that already had the
  bridge's FIN cannot see the reset in its reads.
- An exemption for the proxy's own next hop (an upstream proxy, loopback) must
  not be reachable by a client naming that address as its destination
  (`refuseHop`). Why: under `PublicOnly`, naming the upstream's address
  reached it as an ordinary request. The exemption is keyed on the address string
  dialed. `refuseHop` treats only a loopback literal or `localhost` as
  loopback, and only a literal address as link-local or metadata. A client's
  own dial (`DialDestination`, SOCKS's) therefore gets no exemption at all. Why: SOCKS dials names as written (#2568), and an
  upstream set by another name that resolves to loopback was one SOCKS
  CONNECT away.
- A terminated SSH session's relay (`relayChannel`) closes a channel only
  once the answers owed on it are sent (`nearAnswers`, `farAnswers`): the two
  directions run apart, and the one carrying a remote's close can otherwise
  close the sandbox's channel while the other still carries the remote's
  answer to `exec`, which the sandbox reads as `EOF`, its command never
  started. Why: a remote that answers, writes and closes at once lost about
  one exec in 80 under `-race` before this (#2158); a single run passes, so
  stress a relay change with `-count`.
- A terminated SSH session carries only what it names (`sshSessionChannel`,
  `sshSandboxGlobals`, `sshSandboxSessionRequests`, `sshRemoteGlobals`,
  `sshRemoteSessionRequests`), in both directions and at every level
  (channel, global request, channel request), never what a refusal list
  leaves out: a channel type or request carried unread is a path from the
  box to whatever the remote reaches. Why: port forwards were carried unread
  past the pool's egress policy until a review asked; the first refusal, a
  list of forward types, missed `ssh -w`'s `tun@openssh.com` and X11; and
  channel requests stayed on a refusal list after channels moved off one
  (#2158).
- An SSH identity's handle never leaves the pool: not in the box's runtime config (keyed by binding id), not in an audit row (`ssh-auth` names `SSHHandles`' binding), and not in an error the box sees. The box reads its own rows, and a handle it holds is a sentinel an earlier release's reader may swap. Why: the handle reached the box twice, through the runtime config and then through the `ssh-auth` rows' `BindingID`, each found in review (#2158).
- **Spend a sandbox's SSH key only on a connect that presented its SOCKS
  credential, and only toward that connect's host and port.** The
  terminator dials the remote, and so resolves and offers a key, only when
  `sshSession.proven` holds, and keeps the method list to `none`. Never take a proof
  from the SSH stream itself: whatever receives the stream can relay it on a
  connect of its own, and the mTLS identity alone is held by every build
  step and nested container of the sandbox. Why: an SSH user certificate,
  scoped by the box's SSH config, was relayed three ways in review (ADR
  26-12-12-398 §5, #2458).
- **Check the SOCKS proof against the client the key is spent for, in
  `connect`, never take it from the negotiated method.** `socksProxy.proven`
  checks the password again for the connect's `event.ClientID`. Why: a
  method-only proof rests on the negotiation and the connect naming one
  client, which they once did through two lookups by remote address that a
  later connection from the same address could make disagree (#2415, #2158
  review); each connection now has its own server, bound to its identity.
- **A Unix socket the bridge serves for another user is that user's
  (`bridge.Socket.Listen`, `os.Lchown`), not only its directory.**
  `connect()` takes write permission on the socket file, and the bridge
  runs as root under umask 022, so a socket left as bound refuses the very
  user it is for. Never `chmod`/`chown` a name inside a directory that user
  owns by a call that follows links: they can swap the name for one. Tests
  run as the socket's owner and can't see either mistake: assert the owner.
  Why: the SSH personality's socket shipped root-owned in review and every
  SSH through the pool failed (#2158).
- Watch a raw value in the spellings a shell gives it, not only as stored:
  `rawForms` covers each form again without the value's trailing whitespace,
  because `"$(cat file)"` strips a file-delivered value's final newline (an
  SSH key's PEM always has one). A stored form a leak never carries is a leak
  that is neither refused nor redacted from the audit trail (#2158).
