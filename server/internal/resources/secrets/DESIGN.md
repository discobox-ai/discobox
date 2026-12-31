# Secrets and grants

The service owns credential storage, approval, renewal and authority to
deliver a secret. The [agent broker](agentcredentials.go) reports requests
and grants. The pool resolves actual values for a sandbox it hosts. The
[proxy](../../../../proxy/DESIGN.md) enforces static routes on traffic.

## Bindings authorize

A standing binding grants use, delegation or both to a target. A request
or its history cannot confer authority. [Effective bindings](../../store/effective_bindings.go)
combine target precedence, expiry and parent validity. Ordinary use prefers
the narrowest applicable target. A harness sign-in takes precedence at its
covered variable. Attached harness configs supply use only. SSH identities
have their own slots and are used by the pool.

A request may ask for use, delegation or both. A part can supply routes or
policy documents. Resolve documents on the server and show the actual routes
alongside untrusted descriptions. Within one grant the applicable route
lists constrain each other. An addition can supply a separate grant with
its own lifetime. Preserve those boundaries in the approval UI and delivery.

[Handoff](handoff.go) serializes with adoption, release and deletion.
A lead sandbox can grant use to a current child only within one live
delegation that covers the routes and duration. Different candidate
delegations cannot be combined to fit a request. Lock the relevant authority
before deciding and refresh the clock after waiting. Removal or expiry of
a parent also affects dependent grants.

## A discobox created with secrets

[Binding preparation](bindings.go), creation of the sandbox and its
assignments must produce an all-or-nothing result. Record binding history
and mark affected [sentinel deliveries](../sandboxes/sentinels.go) in the
same transaction as changes. A human decision and successful delivery are
separate milestones. Mark the sandbox's power work when answering a request
so a blocked sandbox can wake.

Raw delivery exposes the actual value through an environment variable or
file. It requires secret and binding permission and, for a lead, explicit
delegated authority to pass a value raw. Revoking permission must remove
standing raw access. [Host trust](hosttrusts.go) pins an endpoint for a
sandbox and grants no credential access.

## Renewal and rejection

[OAuth renewal](renew.go) coordinates concurrent calls locally and takes a
per-secret cluster lease. Re-read current state after acquiring it. A rotating
refresh may consume the previous token even when its caller disconnects.
Give the exchange and subsequent persistence independent time budgets.

[Rejections](rejections.go) distinguish a refusal requiring human action
from a transient renewal failure. A report from another sandbox is advisory
and only applies to a host the reader's grants cover. Value changes invalidate
older observations. Keep [operator-driven refresh](refresh.go) separate from
automatic OAuth renewal.
