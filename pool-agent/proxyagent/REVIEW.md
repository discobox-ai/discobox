# proxyagent review notes

- A field removed from a persisted on-disk policy document needs a read-side
  conversion, since the file outlives the binary that wrote it. SecretsFile is
  read by the next pool agent before anything rewrites it: when a route's `useId`
  went (ADR 26-10-27-880), decoding the old file into the new `secretroute.Route`
  silently dropped it and turned a route a judge read into an allow on every
  running sandbox. `parseSecretsDoc` reads such a route as blocked
  (`persistedRoute`). Convert to what the old file's writer enforced, never to
  anything wider, and toward refusing where the old meaning is unclear; test
  the conversion with a file of the old shape.
- A field whose shape changes in SecretsFile bumps `secretsDocVersion`, and
  `parseSecretsDoc` reads each version as its writer meant it. When sentinel
  routes became route lists, "no routes" turned from "held to none" into "sent
  nowhere": without a version an old file's unrouted sentinel would have read
  as refused on every running sandbox until the control plane pushed again,
  and a new file's could not be told from it. An old file's reads as `*`, as
  it was enforced (ADR 26-10-27-939). When route lists became grants (version
  4, ADR 26-11-03-329), a version 3 sentinel's lists became one grant with no
  expiry: what they meant, never a grant that lapses or allows more.
- Read SecretsFile with `loadSecretsDoc`: parsing the
  pool's whole document for one sandbox on a polled path pinned a pool host
  (#2891). Never change what it returns, or a map or slice the document holds.
  Every caller in the process shares it. An `updateSecretsDoc` update gets
  maps of its own (`forUpdate`), and it replaces a sandbox's entry rather than
  editing it. A new map field in `secretsDoc` is added to `forUpdate`.
- Decide each grant independently and check expiry at each request.
- Read legacy blocked or judged routes as an explicit refusal of their
  entire required list, including routes stored outside the main lists.
  Preserve list boundaries through rewriting and rollback readers.
- Keep a route with a block an older reader may not know out of the lists
  that reader reads, in a key of its own (`bodyRoutes`, `websocketRoutes`,
  `gitRoutes`, `strictMethodRoutes`, `sshRoutes`). A proxy unit can run
  older than its agent until it restarts. One from before strict route
  decoding (83bdd0873, 2026-12-08) reads past an unknown field and keeps the
  route without it, which can widen it: a body block read away leaves an
  open route for the headers. One from after refuses the field, fails its
  read of the whole file, and keeps its last policy for every box, which may
  be wider than the new one. Neither reads past it safely, so never reason
  from only one of them. A version bump does not help, since a reader takes
  any version from its own up as its own. Each new kind gets its own key: a
  route moved into a key an older reader already reads is met there. The
  reason for the Git key was first written as "it would be read as a plain
  path route", true only of the oldest readers.
- A bound source pull's loopback proxy (`GitProxy`) carries a CONNECT to the
  remote's host and port only, and only from a caller holding its token. Any
  wider forward would let anything on the pool host reach any host as the
  box. Keep its token out of process arguments. The bound pull reports a 403
  to its CONNECT as blocked by the pool proxy, so only a CONNECT the pool
  proxy refused goes out as a 403. Its own refusals are a 405 for a request
  that is not a CONNECT and a 421 for another host, such as a redirect's,
  and a failure to reach the pool proxy is a 502. A 403 for any of those
  would send a person to the box's egress rules, which are not the cause.
- A bound pull waits for the proxy unit to take up the box's policy
  (`AwaitSecretsApplied`), or the pull fails for a reason the binding does
  not have. Every write of `SecretsFile` goes through `updateSecretsDoc`,
  which advances `serial`, and every policy the proxy takes up goes through
  `markSecretsApplied`, which marks every document from the proxy's first
  load, serial 0 and a missing file included. A mark written only for a
  document with a serial left a new or just-upgraded pool with none, so its
  first bound pull went out unwaited. The wait gives up after 30 seconds,
  and skips a proxy that never wrote a mark, because an older proxy unit
  runs beside a newer agent until the unit restarts. Going ahead without the
  mark is safe only while two things hold: the proxy refuses a request
  carrying a sentinel it knows that no grant allows, and a sentinel it does
  not know is worth nothing without the box's client certificate. Keep both
  so.
- Keep `pkg/requestprogress`'s heartbeat well inside `gateHTTPTimeout`. A
  call the control plane answers only once its work lands (repair, purge, a
  start's wait) is kept open through the gate by nothing but those repeated
  `102`s; a heartbeat at or above the window, or a window lowered below it,
  cuts every slow repair from inside a sandbox again (#1848). The two live in
  different modules and nothing but this note ties them.
- `gateResponseBody` returns the control plane's read error as it is, never
  `io.EOF` in its place. The sandbox's leg is chunked whatever the control
  plane sent, so that error is the only thing that makes the pool proxy abort
  the response instead of handing the sandbox a revoked or broken files read
  as a whole, shorter file (#655; Incomplete Response Bodies in
  `proxy/DESIGN.md`).
- A `credentialBroker` method returns a control-plane call's error through
  `b.forSandbox(ctx, err)`, never as it is. A call that got no answer wraps
  `errControlPlaneUnreachable` beside a cause that names the host's socket
  path, the control plane's URL and the pool's route; `forSandbox` logs it on
  the pool and tells the sandbox the bare sentence, which has no protocol code
  and so reads as unavailable to a waiting client (#33). Redact there, not in
  `controlPlaneCredentials.do`: the pool's own callers (the host trusts loop)
  need the cause in their log, and each already filters its own shutdown.
- What a 401 means for a credential is the rejection reporter's call (its retry, a harness's rejection scope, ADR 26-10-13-595), never re-derived from an audit row's status. The sandbox's audit read says only what the row records, such as that a delivered credential was carried.
