# Credential routes

A binding supplies a [grant](grant.go). For a request to carry a credential,
one live grant must authorize it in full. Within that grant, the secret,
binding and parent restrictions all apply. Two grants cannot supply different
parts of the same permission. Keep an explicit refusal distinct from an
omitted restriction that inherits. A required empty list denies access.

## Request matching

[Decide](decide.go) needs a matching route in each list for every reading
of the path and every use of the credential. A host check alone cannot
authorize substitution. Method constraints cover the request line and
supported overrides, including body parameters. An unreadable body that
could contain an override cannot establish a method match.

Different upstreams decode separators, escapes and path parameters in
different orders. `RequestPaths` explores those rewrites until no new
reading appears, with bounds on the input and total reading bytes. An
ambiguous reading disqualifies path-scoped routes, including [Git](git.go)
even when its paths otherwise cover everything. `PathMayMatch` deliberately
counts uncertain matches for metering. Never use it to release a credential.

## Credential placement

Headers and query parameters share the default placement. A JSON string
or form field carrying the sentinel requires an explicit body place.
[WebSocket](websocket.go) places refer to pointers in the original message.
Check conditions before replacing any sentinel. [SSH](ssh.go) uses its own
host and port decision.

## Route containment

[ProveContained](contain.go) checks delegation at write time. The secret
limits both sides, so a parent that inherits the secret adds no restriction.
After checking for equivalent normalized lists, the proof requires each
open grant route to fit inside one parent route within a comparison budget.
[PlacesAllowed](places.go) rules out some impossible grants by checking
overlap. Neither replaces the runtime intersection, which still applies the
actual request to the current restrictions.
