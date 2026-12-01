# proxyagent review notes

- A field removed from a persisted on-disk policy document needs a read-side
  conversion, since the file outlives the binary that wrote it. SecretsFile is
  read by the next pool agent before anything rewrites it: when a route's `useId`
  went (ADR 26-10-27-880), decoding the old file into the new `secretroute.Route`
  silently dropped it and turned a route a judge read into an allow on every
  running sandbox. `readSecretsDoc` reads such a route as blocked
  (`persistedRoute`). Convert to what the old file's writer enforced, never to
  anything wider, and toward refusing where the old meaning is unclear; test
  the conversion with a file of the old shape.
- A field whose shape changes in SecretsFile bumps `secretsDocVersion`, and
  `readSecretsDoc` reads each version as its writer meant it. When sentinel
  routes became route lists, "no routes" turned from "held to none" into "sent
  nowhere": without a version an old file's unrouted sentinel would have read
  as refused on every running sandbox until the control plane pushed again,
  and a new file's could not be told from it. An old file's reads as `*`, as
  it was enforced (ADR 26-10-27-939). When route lists became grants (version
  4, ADR 26-11-03-329), a version 3 sentinel's lists became one grant with no
  expiry: what they meant, never a grant that lapses or allows more.
- Grants are decided apart (`secretroute.DecideGrants`), never merged into
  one list: a union would let one binding's blocked route cut into another
  grant, or its broad route outrank another's block. A grant's expiry is
  read by this pool's clock at every request, so an addition stops at its
  time even when the delivery that removes it is late.
- A route of an older SecretsFile the new shape cannot say is converted to
  something that refuses at least what it refused, never dropped if it was
  blocked. A blocked route is a carve-out: dropped, or replaced by a block less
  specific than the open route it was carved from (a host-wide block loses to
  an open route with a path), it allows what it refused. Test the conversion
  with a request the old block refused under a more specific open route.
- A field added to a route in SecretsFile is read past by an older agent's
  `json.Unmarshal`, at the same `secretsDocVersion`, and a version bump does
  not help, since a reader takes any version from its own up as its own. If
  dropping the field widens the route (a body block read away leaves an open
  route for the headers), keep such routes outside the lists an older agent
  reads (`bodyRoutes`), so it holds the lists without them, never wider.
  Each new kind of such route gets a key of its own (`websocketRoutes`): one
  moved into a key an older agent already reads is read there without the
  field, as wide as if it had stayed in the lists.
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
