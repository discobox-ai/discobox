# Server Review Notes

- The `github.com/Code-Hex/vz/v3` replace in `go.mod` is at or past the one
  disco-vm's own `go.mod` names, never behind it. Check it after any rebase
  that touched `go.mod`. Why: disco-vm's vz driver uses fork-only API
  (`WithMacGuestProvisioning`), so an older pin only fails CI's `darwin` job,
  which Linux cannot typecheck locally. A rebase taking main's side of
  `go.mod` already put the older pin back once.
- Retiring a `server.yaml` key keeps a `Retired*` field for it in
  `internal/config.Config`, with its `yaml` tag and no `env` tag, beside its
  `retiredKeys` entry, and a test that loads a file setting it. Why:
  `configfile.Decode` refuses unknown keys (`KnownFields(true)`), so deleting the
  field makes a file that still sets the key stop the server before the
  retired-key warning can run — `overlayDir` was retired that way once.
- Removing a field a response schema in `api/openapi/server.yaml` lists as
  `required` breaks every client generated before it on every route that
  returns the schema, not only the route the field was about: ogen decodes a
  missing required field as an error. Say so where the removal is decided (an
  ADR's Consequences, a `!` commit). `configured` on the harness config was
  removed with configure, and the first draft claimed only configure's own
  routes broke.
- Removing an optional field from a response schema under
  `additionalProperties: false` breaks a client generated after it against
  every server that still sends it: ogen refuses an unexpected field, and the
  CLI explains only a newer server's. Keep the property, `deprecated` and
  free-form, until no supported server sends it. Save-back's `signIn` was
  first removed outright, which broke `harness ls` against v0.21.0-rc servers.
- A new field in a response schema with `additionalProperties: false` breaks
  every client generated before the field existed. The break hits every route
  that returns the schema. The ogen client rejects the unexpected field and
  reports only that the server is newer. Send a new field only when it carries
  information the older fields do not. For example, the server sends
  `SecretRejection.harnessConfigIds` only for a secret that several configs
  own. Why: in the review of the save-back removal, a first draft sent the
  field on every rejection of a harness-owned secret, and an older console
  then showed an empty rejection list.
- `ListSandboxesBody`, `Sandbox`, `SandboxRuntime`, `SandboxAgentSummary`, and
  `HarnessConfig` have no `additionalProperties: false`, but the CLIs released before the `compact`
  listing parameter still reject a field they do not know in those types (ADR
  27-01-01-612 §4). Send a field added to one of them only in a listing with
  `compact=true`, until those CLIs are no longer supported. Keep it out of every
  other response that has the type, such as the GET of one sandbox.
- A test that drives a streaming handler without a server (a recorder over
  `io.Pipe`, as under `testing/synctest`) gives back what the server did: the
  recorder hands bytes to the reader on `Flush`, and when the handler returns
  it hands over what is still pending and closes the pipe's writer, and the
  request keeps a deadline. Why: without those, a handler that stops flushing
  still passes, a response written and never flushed (an error before the
  stream starts) reads as empty, and one that ends early or never reaches the
  expected line deadlocks or spins on the fake clock instead of printing what
  it read (`TestSandboxEventsStreamsServerSentEvents` lost all of it when it
  moved into a bubble).

- A shutdown request and an incumbent health probe have independent chances to
  answer. Observe valid starting/503 health before waiting on a slow shutdown,
  and bound discovery across all endpoints. A shared deadline once let a hung
  shutdown hide a reachable starting server and misreport it as unreachable.
- Singleton refusal reaches the launching CLI through its per-launch error
  record, including systemd launches that have no child process handle. A
  useful log tail alone still left those launches reporting `never answered`.
- A holder marks itself `stopping` on every accepted shutdown, so any bound on
  the stopping wait is also a bound on the handoff drain unless it is applied
  only with no handoff known. The first version of the marker cut every
  handoff's five minutes to one.
- Read the holder's `stopping` record on every pass of the lock wait, never
  latch it: the lock can change hands between passes, and a latched marker
  stopped the waiter probing a healthy new holder, then called it stuck.

- Validate a WebSocket handshake and Origin before executing query-supplied
  commands. Rejecting an upgrade after opening the provider is too late: an
  ordinary or cross-origin request can already have run a command on the host.
- A route that serves `pkg/execstream/client.Session` with a `Console` and no
  terminal must deliver `frame.Signal`: in cooked mode a client's Ctrl-C
  reaches the remote only as that frame, and dropping it leaves `journalctl -f`
  unstoppable and the client's interrupt escape unable to fire, since any
  output counts as an answer. Its stdin writes run apart from its frame reads
  (`pumpPoolConsole`), and a failed one drops later input rather than ending
  the reads: otherwise a write that blocks behind a command not reading its
  stdin, or fails, leaves Signal frames and the client's departure unread, and
  a quiet command runs on as root on the host. Reads wait only once the
  bounded stdin queue is full: dropping input there would cut a large piped
  stdin short. That wait must still end on the command ending and on the
  request's context ending (`ctx.Done`, closing the console): a revoked peer's
  streams are canceled through the context, and a quiet command with nothing
  reading its frames would otherwise keep running as root.
- A pool console terminal (`relayPoolConsoleTerminal`) reads its client apart
  from its writes to the helper, never waiting on one, and closes the console
  on the client leaving, the request's context ending, the helper's output
  ending and its input bound being passed (closing is also what releases a
  write held on it). Its first cut read the client only on the goroutine
  writing to the helper, so a helper not reading its stdin hid the client
  leaving and left a root shell running: the third time a console's stdin
  path held up its reads, after the pipe pump's stdin write and its full input
  queue (whose wait, above, is deliberate and bounded by the context and the
  command's end instead). The helper, for its part, queues typed input apart
  from reading frames, so the bound is reached only by a transport that stopped
  taking writes, never by a program that paused. Neither end ever drops typed
  input to keep reading: a paste into a root shell that silently loses its
  middle runs a different script. Past a bound the console ends, and says why
  where it can (the helper, which owns the frames).
- A pool console terminal's frames belong to the agent's helper and the
  client: the route relays them unread, and must never write a frame of its
  own once the helper has written anything, which would land inside the
  helper's stream. Its one frame is the error for a helper that never ran.
  Nothing may run the helper under a shell that prints (a login shell's
  profile): those bytes would precede the first frame.
- A generated route never sets a status or aborts the connection itself once
  its body has begun. Its body's read returns the error, and
  `problemErrorHandler` handles it. `problemErrorHandler` never writes a
  status for a response that has begun. It returns for a client that went
  away, and aborts for a body that failed to read. Why: a second status is
  dropped and logged as a superfluous `WriteHeader` with otelhttp's wrapper
  as the caller, and an abort for a client that went away skips otelhttp's
  request metrics.
- Pool console output errors must fail commands and close both output readers;
  treating a broken driver attach as EOF can hang waiting for a process whose
  output was truncated, or report its later successful status.
- A proxy shared by routes with different contracts answers its own failures
  in the contract of the route it serves, never one shape for all: the
  sandbox-agent API decodes `{"error": …}`, while git and a box's ports show
  plain text. The first fix for a bare 502 gave the git and port routes, here
  and in the pool agent, the agent API's JSON and its "may be restarting".
- A retry that waits out a hop to a pool keys on what only the hop says: a
  connection that failed, or a 5xx not in the API's JSON error shape. A bare
  status cannot tell a front's 502 from the pool agent's or sandbox agent's
  own, which are answers to hand on at once; the first cut of the attach
  retry held those for 30 seconds, and retried a token that could not be
  minted, which is no connection's failure.
- A listener bound to loopback is still reachable from a sandbox, so one that
  serves anything secret needs its own credential as well. Why: Docker
  Desktop forwards `host.docker.internal` to the host's `127.0.0.1`, and the
  pool proxy refuses only destinations that resolve to loopback, so a Docker
  Desktop pool's sandbox reaches the host's loopback ports through it
  (a Docker provider's `controlPlaneUrl` through `host.docker.internal`, which `controlPlaneURLUsesHostGateway` maps, relies on the same forwarding). The pprof listener's first
  draft trusted loopback alone, which handed a sandbox the server's command
  line, every goroutine's stack, and profiles and traces long enough to stall
  it.
- A provider factory or `Initialize` that reads a field of the instance row
  (`model.SandboxProviderInstance`) adds it to `sandbox.buildKey`, the
  provider cache's key. Why: the cache keeps a provider across any write that
  leaves the key unchanged, so a field read but not keyed is served stale
  after an update; the key left out `Name` and `Disabled` on purpose so a
  rename or a disable does not rebuild the provider and power its pools' VMs
  off (#1556).
- A test that lowers a package-level deadline to make one fake stall end
  lowers it for everything that deadline bounds, the work meant to succeed
  included: a store lookup, a healthy peer's read. Set it to seconds a loaded
  runner meets, never milliseconds, and give the stalling fake its own much
  longer cap that ends in an error, so a missing deadline fails on that error
  rather than at the test binary's timeout. Keep the test's elapsed check
  measured against the raised deadline, not loosened to the fake's cap, or a
  read held well past its deadline still passes. Why: 50ms on
  `auditPoolReadTimeout` also cut off the healthy pool's SQLite lookup on a
  Windows runner (#2050), the same mistake the root `REVIEW.md` records for
  the watcher's `dockerCommandTimeout`.
- A test registers a GORM callback before anything can query the database
  concurrently, so before `NewApp` starts the background services. Why: registering rewrites
  the callback list a running query reads, a data race `test:race` reports, and
  two tests of one change did it (#2651).
- A startup read that decides a first-writer-wins create of a `server_state`
  row (the SSH host key's) reads through a handle that sees every committed
  write (`database.DB.CurrentRead`, or the write handle), not the app store's
  read pool. Why: on Postgres with a read DSN that pool is a replica that may
  lag, so a server that lost the create reads back nothing and fails to start
  instead of using the winner's key. The host key's load had this right, then
  lost it when it moved into `NewApp`.
- The iroh endpoint key (`internal/irohd/endpointkey.go`) and the SSH host
  key (`internal/sshd/hostkey.go`) are kept by one recipe: a sealed
  `server_state` row, first writer wins, an old key file imported and then
  removed, a leftover file that cannot be removed logged rather than fatal.
  Check a change to either's import, re-seal or create path against the
  other. Why: ADRs 26-11-24-664 and 26-12-01-961 decided them alike, and a
  fix to the iroh key's import once landed without the host key's.
- A handler that hijacks its connection, or serves it on a context detached
  from its request's (`context.WithoutCancel`), still ends the connection when
  its request's context ends: `httputil.ReverseProxy` does for an upgrade,
  `websocket.NetConn(r.Context(), …)` does, and the SSH connect route closes
  its websocket with `context.AfterFunc`. Why: revoking an enrolled peer ends
  what it holds open by canceling its requests' contexts
  (`auth.HoldIrohPeerRequests`), and a hijacked connection that ignores that
  stays open to a peer that is no longer authorized.
- Something that outlives its connection and acts for a caller (a Rex
  endpoint client, which a reconnect resumes) carries the caller's principal
  into its own context, and is resumed only by a credential with the same
  scopes. Why: a context detached from the request has no principal, and the
  sandbox service refuses it a lease ("user access required"); and a resume
  that took a narrower credential's word would hand it the box connections
  the wider one opened. It also asks the project authorization again
  (`auth.ProjectAuthorizer.Member`) before each box list and dial, before a
  request on a connection it already holds once its last answer is stale,
  and on an interval, and stops at the credential's `Principal.Expires`.
  Why: the sandbox service checks a user principal's scopes, never their
  membership, so a caller removed from the project would otherwise keep
  reaching it, including boxes made after the removal.
- Something that hands a held object to a new connection (a Rex endpoint
  client a reconnect takes over) checks the object did not end once the
  connection is installed, and its end closes whatever connection it holds
  then. Why: the object can end (revoked, its grace run out) between being
  found and being given the connection, and a connection given to an ended
  object answers nothing and is never closed by the re-check.
- Something that ends a connection with a close frame its peer acts on (a
  Rex endpoint client's box connection, whose close ends the client and its
  streams in the box's rex, and the client's own, whose policy violation it
  does not resume from) sends the frame before cancelling any context the
  connection was dialed under or a read or write on it runs under, or dials,
  reads and writes it under no context that end cancels. Why:
  coder/websocket closes the connection when a read's or write's context is
  cancelled, and `rexproject.SandboxBoxes.Dial`'s connection rides a sandbox
  lease and pool tunnel taken under the dial's context, so cancelling first
  races the frame, and the peer sees a drop instead (rexproject's `end`
  cancelled its client first, then its `revoke` did for the client's own
  connection, and its box connections were still dialed under the client's
  context, which a fake dial in a test did not show).
- A path that deletes one of a project's SSH keys by itself calls the
  `SSHKeyRevoked` hook (`sshd.Grants.Recheck`) after the delete commits, as
  the SSH keys service's `DeleteSSHKey` does. Deleting a whole project does
  not: its keys go with it, and the connections they admitted end on the next
  15-second re-check (ADR 26-12-10-628 §3). Why: the connections a deleted key
  admitted end at once only on that hook; a path that skips it leaves them to
  the interval.
- `sshd.Grants` and `irohd.Admission` run one recipe: a set of what is held
  open, an enforcer started on the first hold and stopped when nothing is
  held, a one-slot re-check channel, a 15-second interval, a 10-second check
  timeout, a check that cannot answer ending nothing, and the managed layer
  read through the current-read store. A project's Rex endpoint
  (`rexproject.Endpoint.enforce`) runs it too, without the channel, as
  nothing in the server removes a member alone. Check a change to one's loop
  or store against the others. Why: ADRs 26-12-10-585 and 26-12-10-628 decided
  them alike, and the peer re-check once moved to the current-read store
  after the fact (e622cc89f).
- A document the server stores whole and serves under a typed schema
  (`Sandbox.usage`, from `sandbox_model_usage_totals`) is decoded into its current
  Go type and encoded again as it is served (`servedModelUsage`), and one that
  cannot be decoded is served as absent. Why: the API conversion decodes every
  field through the generated type, so a stored row missing a field a later
  schema requires would fail the listing that carries it, the failure the
  open `resources` objects are kept open against.
- A field added to a model served through `services.Convert` (a harness
  config, a secret) with a JSON name is added to its schema in
  `api/openapi/server.yaml` in the same change, or tagged `json:"-"`. Why:
  the conversion decodes through the generated type. A strict type, such as a
  secret's, rejects a field that its schema does not name, and the route answers
  500. The harness config's field `imageUsageRoutes` did that to every harness
  listing, when its type was still strict. `HarnessConfig` now drops the field
  with no error, and `TestEveryServedHarnessConfigFieldIsInTheSchema` fails
  instead. A new harness config field must also stay out of every response
  without `compact=true`, as the note on those five types above says.
- A server log line never carries a credential, a token, a request header, a
  DSN's password or a URL's query string. Log a URL's path, a DSN through
  `redactDSN`, and an ID rather than a secret's value. Why: with
  `OTEL_LOGS_EXPORTER=otlp` and `logOutput` `otlp` or `both`, the default,
  every `log` and `slog` record, `log.Printf` included, leaves the host for a
  collector whose readers are not the server's operators. A sweep of the log
  lines when log export landed found none that broke this.
- An OpenTelemetry gauge callback never returns an error. It reports the error
  with `otel.Handle` and returns nil. Why: the SDK's periodic reader exports no
  metrics at all when a callback returns an error. A stalled database would
  then also hide the HTTP metrics and the database latency that shows the
  stall. A test of this needs a periodic reader, because a manual reader
  returns the metrics beside the error.
- A logger of its own is built on `log.Writer()`, as iroh's is, unless it is
  meant to stay off the collector. Why: one built on `os.Stdout` or
  `os.Stderr` gets past both log export and `logOutput`. The SQL logger does
  that on purpose, and `server/DESIGN.md` says so; a new one should not do it
  by accident.
- Before you delete a middleware with its feature, read every route that it
  matches, not only the one it is named for. Why: `inventory_report_limit.go`
  also held the body limits of the skills and source reset routes, which a
  discobox may call. Deleting it with the inventory would have let one send a
  body without end into the server's memory. Those limits are now in
  `limitRequestBodies`, with a test of both routers.
- A time a sandbox names that the API serves is checked against the date-time's
  four digits of year, not only against now. The sandbox names it in its status
  or the date of a file, the server stores it, and the generated client
  refuses a year outside 0 to 9999, which fails every read of the listing that
  carries it, for the whole project. `sandboxWakeToAPI` reports no wake for such
  a time, and sums that could overflow (a saturated `Sub` plus a second) are
  divisions instead. Why: the wake's `inSeconds` first went negative for a
  wake in the year 2400, and then `at` was found to break the same way for
  `9999-12-31T23:59:59-05:00`, which is year 10000 in UTC.
