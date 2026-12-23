# Secrets Design

This package owns credentials: their storage, the bindings that authorize
them, the requests that ask a person for one, and how a sandbox comes to hold
one. It also owns host trust ([below](#host-trust)), the other thing an agent
asks a person for.

Cleartext leaves the control plane through two doors, both called by a pool
agent's proxy for one of its own sandboxes: `ResolveSandboxSecret`, for one
sentinel and one destination host that some grant it is held to allows, held
by the pool until the latest such grant lapses, and `ResolveSandboxRawSecret`, for one raw
binding's handle and no host ([below](#a-raw-binding-hands-over-the-value)). An
approved answer names the secret beside its value, which the proxy records on
the request it swaps the value into
([ADR 26-10-01-240](../../../../docs/adr/26-10-01-240-a-swapped-request-records-the-secrets-it-spent.md)).
Every other surface here deals in sentinels, bindings and requests. A third
door is not here: a pool's own engine is handed its provider's key in place
of a sentinel by the pools service (`ResolveDriverKey`,
[pools](../pools/DESIGN.md)), since the key is the provider's, not a secret
of this service's.

Nothing here judges. What a credential may do is static: the route lists its
binding holds it to, which the pool checks on every request
([ADR 26-10-27-880](../../../../docs/adr/26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md)).

## Bindings authorize

A `SecretBinding` is the whole of the permission (ADR 26-10-27-880 §1): a
secret, a target (a sandbox, a harness config or the project), what it is for
— `use` in a variable, `delegate`, or both — its routes, an expiry, and the
parent it was handed on under. One that exists and has not lapsed authorizes;
nothing else does.

```mermaid
flowchart LR
    person["person"] -->|"binding CRUD"| binding[(secret_bindings)]
    approve["ApproveSecretRequest"] --> binding
    create["PrepareSandboxBindings"] --> binding
    signin["harness sign-in"] --> binding
    binding -->|"every change, same tx"| events[(secret_binding_events)]
    binding -->|"MarkBindingHoldersDirtyTx"| sentinels["sandboxSentinels reconcile"]
    sentinels -->|"materialize + push route lists"| pool["pool proxy"]
    sweep["BindingExpiryReconciler"] -->|"lapsed: expired event"| binding
```

- **What applies is resolved, not stacked** (`store.ResolveBindings`): per
  variable, unless a harness config's sign-in applies there (next point), the
  use binding on the narrowest of four levels that has one —
  the sandbox, its harness config, the harness configs attached to it to run a
  second harness ([ADR 26-10-27-172](../../../../docs/adr/26-10-27-172-a-harness-config-attached-to-a-discobox-binds-it-for-use.md)),
  then the project — and every live delegate binding on any level but an
  attached harness config's, which binds for use only (`BindingTarget.UseOnly`,
  `store.Covers`). A binding that has lapsed, or whose parent has gone or
  lapsed, is not there. `ListBoundSecrets` is that view, with each binding's
  route lists and the earlier of its and its parent's expiry.
- **A sign-in wins at its variable** (ADR 26-12-15-359 §3,
  `EffectiveBindings.SignIns`). A sign-in bound to a harness config the
  sandbox runs on, or has attached, is the use at its variable, over a
  narrower binding of the sandbox or a wider one of the project. The bindings
  it beats stand in `Unapplied` with the config's slug in their reason. Per
  `oneOfGroup` one sign-in applies: the first config, in target order, that
  binds the group decides it. A sign-in also displaces the other variables of
  its group and the numbered forms of its variable and theirs
  (`AppliedSignIn.Displaces`). Those are still delivered, and the sandbox's
  agent withholds them, so an agent from before sign-ins sees today's set.
  A raw binding at a displaced variable is the exception: a raw value is a
  file the sandbox user can read, so a send leaves it out (`sandboxes`).
  A write of the sandbox's own bindings is judged against
  `ResolveSandboxBindingsBeneathSignIns`, the resolution with every sign-in
  signed out, since a sign-in refuses none of them.
- **An addition stacks; nothing else does** ([ADR 26-11-03-329](../../../../docs/adr/26-11-03-329-a-box-may-be-granted-routes-for-a-time-beside-its-binding-without-replacing-it.md)).
  `SecretBinding.Adds` is a use on a sandbox, by sentinel, with or without expiry,
  that applies beside the plain binding delivering its variable at whatever
  level, and of the same secret only (`EffectiveBinding.Additions`); with no
  plain binding there, the addition that lapses last delivers the variable
  and the others stack on it. One beside a variable another secret delivers,
  or one whose binding hands over the value itself, which nothing stacks on,
  does not apply but stands (`EffectiveBindings.Unapplied`, listed with why).
  So does a use, plain or added, in a variable the discobox runs on, stored
  before such a variable was refused: it is never delivered, and a sentinel
  row still held for one resolves nothing (`standingBinding`). Upgrading
  marks the sentinel delivery of every present discobox holding such a row
  (`database.markRuntimeEnvHolders`), so the row goes without a restart. A
  delegation it carries still applies.
  A sentinel is then held to a grant for each, any one of which may allow a
  request (`store.SentinelGrants`, `secretroute.DecideGrants`): one binding's
  a grant's routes apply only to that grant, and an addition lapsing takes only
  its own routes away.
- **Every change is recorded** in `secret_binding_events`, in the transaction
  that makes it: created, updated, deleted, expired, rebound, with who did it
  and why — a request ID, the parent whose removal took it, the target or
  secret whose delete took it, or `upgrade`. Cascades and expiry are the
  system's. A rebind's replaced use-only binding is the one delete with no
  event of its own: the rebound event names it
  ([below](#a-person-rebinds-a-variable-to-another-secret)).
- **Every change reaches the discoboxes it covers.** A write marks
  `sandboxSentinels` for each in the same transaction
  (`SecretHolders.MarkBindingHoldersDirtyTx`); the sandbox service
  materializes and pushes ([`sandboxes/DESIGN.md`](../sandboxes/DESIGN.md)).
- **Private bindings.** General binding CRUD and events remain person-only.
  A lead may create use through the target-addressed sandbox binding
  endpoint, under one live delegation — the value itself only under one a
  person let pass it on raw ([below](#a-raw-binding-hands-over-the-value)); it cannot
  inspect or take over other bindings (ADR 26-11-04-389).
- **Shaped for what it does** (`ShapeUse`, then `checkBindingShape`):
  `ShapeUse` is the one owner of what a use delivers in, and every writer —
  create, update, a create's bindings, an approval, an import — calls it. A
  use of an SSH key by sentinel is an **SSH identity** (`SSHIdentity`, ADR
  26-12-12-398 §4): no variable (`EnvName` empty; one named is not kept), never
  raw, refused for a key with a passphrase. Every other use names a variable
  matching `services.EnvVarNamePattern` and not one the discobox runs on
  (`services.RefuseRuntimeEnvVar` over `sandboxconfig.RuntimeEnvVar`: `PATH`,
  `HOME`, `LD_*`, the proxy variables and the like, #1545; a discobox's ask,
  an inline create secret, an import and a harness's declared secret hold
  it too). A raw-file SSH key is delivered in the variable named — the
  person's, or the request's — and, when none was (an SSH identity request
  names none, so approving one raw), in `SSH_KEY_<SECRET ID>`, upper-cased.
  A delegation alone names none, and an
  addition is a use alone, on a sandbox, by sentinel, with or without expiry, however
  it is written; an SSH identity may be one. A use fills a **slot**
  (`model.UseSlot`): its variable, or an SSH identity's key. One plain use
  binding per target and slot, any number of additions beside it, one
  delegate binding per target and secret — unique indexes
  (`idx_secret_binding_variable`, `idx_secret_binding_ssh_identity`,
  `idx_secret_binding_delegate`), a 409 on collision. Everything that keys
  uses — the narrowest per slot (`store.EffectiveBindings.UseFor`), additions,
  assignment rows, a create's duplicates — keys them by slot, so two SSH keys
  on one discobox never collide, and an SSH identity is never rebound
  (`replaces` names nothing in its slot: 400). An update may change what it is
  for (`UpdateSecretBinding`): use off takes the variable away; delegate off
  removes everything handed on under it, each recorded and its holders
  marked; delegate on is refused for a binding handed on itself, since no
  chain grows from a discobox; a binding left for neither is refused.
- **A body place no other list names is refused when written**
  (`checkSecretPlaces`, #1097): a binding route naming a body or message place that
  its secret's routes, a route constraint or its parent never name on its
  hosts and methods is one the proxy refuses on every use, so every door that
  writes routes (create, update, a create's bindings, approval by a person or
  a discobox) answers 400 naming the list that refused it — for the secret's
  own routes, that the secret needs a route naming the place. A discobox's
  handoff checks the secret read under its locks (`fitDelegation`); its parent
  is covered by `ProveContained`.
- **A route edit that strands a standing binding is refused** (#1105): an
  `UpdateSecret` whose new routes allow nowhere a body or message place a live binding
  names, where the old routes allowed it, answers 409 naming each binding and
  place (`refuseStrandingBindingsTx`, over `store.StrandedPlaceBindings`),
  so the person editing is told rather than left with grants the proxy
  refuses. The edit reads the secret locked (`store.LockSecret`) and its
  bindings after writing it, in one transaction, so a discobox's handoff and a
  harness writer, which lock or write that row, are serialized with it, and
  so is a person's binding write (create, update, a create's bindings,
  approval), which checks its body places against the secret read `FOR
  SHARE`, after its target, in its own transaction
  (`store.ShareBindingSecret`, #1171): whichever commits second sees the
  other. A binding already stranded before the edit, or
  held to routes that sent the credential nowhere, does not block it. The
  harness writers, which add route constraints with nobody to read a refusal,
  take the stranded routes from such bindings instead, removing one left with
  no open route ([harnessconfigs](../harnessconfigs/DESIGN.md)).
- **A binding lives as long as its target and its parent.** Deleting a sandbox,
  harness config or secret deletes the bindings on it, and what was handed on
  under them (`store.DeleteSecretBindingsForTargetTx`); `CreateSecretBinding`
  reads the target `FOR SHARE` against the delete's `FOR UPDATE`. Deleting a
  binding deletes its children (`DeleteSecretBinding` answers every ID).
- **Expiry is swept, not polled.** `BindingExpiryReconciler`
  (`secretBindingExpiry`, one row) removes lapsed bindings and their children
  with `expired` events, marks their holders, and arms itself with
  `RequeueAt` for the next. Every binding written with an expiry marks it at
  that time, by whichever path writes it: the store arms it with the
  binding's event, in the same transaction (`recordBindingEventTx`), so no
  writer can skip it. A lapsed binding authorizes nothing before the sweep
  either: every read checks `Live`.
- **A child's lists include its parent's**, so a change to a binding marks the
  holders of its children too (`UpdateSecretBinding`).

## A raw binding hands over the value

A binding may hand the discobox the value itself rather than a sentinel
([ADR 26-10-27-840](../../../../docs/adr/26-10-27-840-a-binding-may-hand-over-the-raw-value-held-in-memory-and-watched-for-at-the-proxy.md)),
for a program that signs with it or sends it where a swap cannot reach.
`SecretBinding.Raw` is the delivery: `env` (the value in the variable) or
`file` (the path of a file under `/run/discobox/raw-secrets` holding it).

- **Both opt in** (`checkRawBinding`, on every binding write: CRUD, approval,
  create): the secret allows it (`Secret.AllowRaw`), and the binding is a
  use. Clearing `AllowRaw` deletes the raw
  bindings that stand (`deleteRawBindingsTx`), each recorded and its holders
  marked. Both read the secret locked in their own transaction — the clear
  `FOR UPDATE`, a person's binding write `FOR SHARE`
  (`store.ShareBindingSecret`) — so a raw binding written beside the clear is
  either deleted by it or refused.
- **A person, or a lead under a delegation passing it on raw, and nothing
  asks.** No request asks for raw, and a discobox never allows raw on a
  secret (`guardAllowRaw`). A person approving may grant the value itself
  (the use part's `raw`, held to `checkRawBinding`). A lead may too, on every
  handoff door, only under a delegation that `PassesOnRaw`: delegate with
  `SecretBinding.DelegateRaw`, which only a person sets, on a secret that
  allows raw (`checkRawBinding`). It is apart from the delegation's own
  `Raw`, so a lead passes the value on without holding it
  (`checkRawParent` in `fitDelegation`, a 403 naming the delegation
  otherwise)
  ([ADR 26-12-09-907](../../../../docs/adr/26-12-09-907-a-lead-hands-a-value-on-raw-only-under-a-delegation-that-passes-it-on-raw.md)).
  A raw child stands only while its parent passes the value on raw:
  `resolveBindings` and `ResolveSandboxRawSecret` drop one whose parent no
  longer does, and turning the parent's `DelegateRaw` off deletes its raw
  children (`dropRawChildrenTx`, from `UpdateSecretBinding`); clearing
  `AllowRaw` turns every `DelegateRaw` of the secret off, keeping the
  delegation. What the parent delivers to the lead itself has no part in
  it. An approval renews or
  removes a standing raw binding only when it grants the value again, and a
  sentinel approval that would replace one is a 409 (`checkReplaced`). A raw binding on a harness config or the
  project reaches the discoboxes a discobox created there too, which ADR
  26-10-27-840 §2 accepts.
- **The handle is a sentinel the sandbox never sees.** A raw binding
  materializes as a `SandboxSecret` row with `Raw` set, whose sentinel the
  pool is sent as a raw secret rather than a sentinel or a variable
  ([`sandboxes/DESIGN.md`](../sandboxes/DESIGN.md)). `ResolveSandboxSecret`
  refuses it, so it is never swapped.
- **`ResolveSandboxRawSecret`** answers only for a raw row of a standing raw
  binding of a secret still allowing raw — one handed on, under a parent
  still passing the value on raw — renewed as a swap is
  (`resolution` and `handOut`, which both doors share), with the binding's
  ID. The first answer at each secret revision records the binding's
  `delivered` event (`store.RecordRawDelivery`, cause the discobox), which
  reads the row and the binding again, the row locked: one no longer raw is
  denied rather than handed out. A row repointed starts its count again.

A value is handed over only as the creators allow
([ADR 26-12-14-049](../../../../docs/adr/26-12-14-049-a-person-signs-in-through-an-identity-provider-and-a-projects-admins-grant-their-role.md) §3).
`Store.CreatorMayResolve` refuses to resolve any secret for a sandbox whose
creator is a person below `project_member`. `Store.MayHoldRawValue` refuses a
raw value to a sandbox whose creator, or the creator of a sandbox leading it,
is a person below `project_admin`. Both are asked at each handover, refreshes
included, so a role change counts from the next one. A secret whose token URL a
person set records `PersonSet`, and its renewal dials through
`sandbox.EndpointPolicy`.

## Requests are the inbox

A `SecretRequest` is only a question an agent asked through the agent
credentials protocol (ADR 0031): a credential name, a lifetime, a
justification, and one or two parts (ADR 26-11-02-022 §1) — a **use part**,
delivered in the variable the request names, and a **delegate part**, which
names none. No other species exists: a sentinel exists only because a binding
does, so the proxy never asks. Refresh requests are their own record
([below](#a-token-may-expire-and-suggest-its-renewal)).

- **A part's routes** are inline — one to each exact host it named, and each
  typed route, read by `secretroute.Parse` (`requestedRoutes`) — or named by
  policy documents, never both. Documents are resolved here and nowhere else
  (`requestedPart`, `requestedPolicy` through
  `credentialpolicy.ResolveDocument`, §2): the part's routes are their union,
  and each policy is kept beside them as the approver is shown it — the file's
  base name, its description, its arguments, a digest of the document, the
  arguments no route path uses, and the routes it resolved to. The documents
  are not kept. A box sent them, so `agentcreds.MaxPolicyBytes`,
  `MaxPartRoutes` and `MaxRequestRouteBytes` are boundaries, each a 400
  naming what broke it. The route byte budget is spent as each document
  resolves. The request body bounds the policy input (ADR 26-11-18-245).
- **A use part may ask to add** (`SecretRequestPart.Add`, ADR 26-11-03-329
  §4): its routes in addition to what the discobox holds, for their own
  lifetime, rather than as its whole use. A delegate part never does, and an
  ask to add with no use part is a 400.
- **An ask is deduplicated** per sandbox, name, variable (or none), lifetime,
  whether it asks to add, and set of parts, with the same routes in each in any order
  (`store.FindPendingAgentCredentialRequests`); policies and the
  justification are left out, since they change nothing approval grants.
- **The lifetime asked for** is bounded at `agentcreds.MaxGrantTTLSeconds` —
  thirty days — and an ask outside `1..max` is a 400: an ask becomes the
  answer a human is shown already chosen.

Answering one (`ApproveSecretRequest`, `DenySecretRequest`) decides every
part the request has, and no other (`partDecision`, §4): an answer that
leaves one out is a 400, so a delegation is never granted by omission. Deny
denies them all. A denied part changes nothing. An approved part makes a
binding on the discobox that asked (`approvalWrite.binding`) with the routes
the approver named, else the part's under default routes scope (wider scopes
are defined below), and a lifetime the approver named, else
`defaultApprovalTTL` (the ask, else `agentcreds.DefaultGrantTTL`, fitted
within the secret's limit); the value itself is the use part's alone. The
request is `approved` when any part was, `denied` when none was, and records
each part's outcome and binding. Every binding, its events, the holders' marks
and the decision are one transaction (`commitApproval`).

A denial may carry a message, the answerer's words to the box that asked
([ADR 26-12-04-993](../../../../docs/adr/26-12-04-993-a-denial-carries-the-persons-message-to-the-box-that-asked.md)):
the deny route's optional body. It is checked as plain text
(`services.DenialMessage`: at most 4096 bytes, no control character but
newline and tab, refused rather than stripped), stored on the request beside
`DecidedBy`, and reported with a `denied` status on the protocol's poll, never
with another. A trust request's denial carries one the same way, and records
`DecidedBy`/`DecidedAt` on approve and deny alike; the sandbox service's
adoption and API access requests store theirs (`sandboxes`). A request the
system closes carries none.

Approval scope (ADR 26-11-04-616) is per approved part: `routes` (default) keeps
the ask or explicit route edits, `hosts` extracts only open requested host
patterns and drops method/path/protocol restrictions, `anywhere` writes an
empty binding restriction. Secret, secret-constraint and parent route lists
remain independent live ceilings. Wider scopes refuse route edits; denied
parts refuse any scope. `commitApproval` stores the scope and an immutable
`SecretRequestGrant` consent record in the same transaction, including source
IDs, routes, credential revision, parent, expiry, delivery and mode.


An approved use part is granted **as an addition** when the answer says
`add`, or names no way and the request asked to add (`partApproval.adds`,
ADR 26-11-03-329 §4); the request records it (`ApprovedAs`). The addition is
stored beside what stands and touches none of it (`addBinding`), so a base
held for good, inherited from a harness config or project, or handed on
under another discobox's delegation keeps its routes and lifetime; it is
refused (409) where the variable is delivered by another secret, since it
would never apply there, or by a binding that hands over the value itself,
since it would widen where that value goes on a sentinel ask. An addition
of the value itself is a 400. An explicit zero lifetime grants an addition without expiry, subject
to the secret maximum and parent delegation bounds (ADR 26-11-04-270).
Omitting the lifetime retains the requested-or-default finite lifetime.
A delegate part is always a replacement.

Otherwise an approved part **replaces** the discobox's own bindings of its kind for the
secret (`replaceBindings`, §5); a request states the whole access of that
kind, never an addition. Harness config and project bindings are not touched.
Which binding becomes what is `pkg/bindingplan`'s rule, the one the CLI and
the console show before a person approves. The use part is applied first and
the delegate part to what it leaves (`bindingplan.Answer`): over a binding
that both uses and delegates, approving both takes its use into one new use
binding and then updates the delegation left in place, with no split.

- **Use:** the plain use-only binding in the asked variable — else the oldest —
  is updated in place, and the other use-only ones are deleted with their
  sentinels, every addition of the secret among them: a replacement is the
  discobox's whole use of it. A binding that also delegates loses only its use side and is
  never deleted, so its delegation and its children stay. With no use-only
  binding left, the approval's is made, and takes over the variable — so the
  sentinel, which follows the variable when it is materialized — of a binding
  it split.
- **Delegate:** the delegate binding — one at most per discobox and secret,
  which `idx_secret_binding_delegate` enforces — is updated in place and keeps
  its ID, so its children stay and are held to its new routes. A binding that also uses
  stays the delegation, and its use side splits off to a new binding in its
  variable with the routes and lifetime it had.
- **Refusals** (`checkReplaced`) run over every binding the replacement would
  update, split or delete, before anything is written: one under another
  parent is not taken over; one holding the value itself is renewed or
  removed only by a grant of the value again
  ([above](#a-raw-binding-hands-over-the-value)), and one that also delegates
  is not split. A variable the discobox holds with another secret is a 409
  naming the binding, unless a person's answer names it in `replaces`
  ([below](#a-person-rebinds-a-variable-to-another-secret)); a discobox's
  answer never rebinds.

## A person rebinds a variable to another secret

A person may move one of a discobox's variables from secret A to secret B in
one write ([ADR 26-11-19-927](../../../../docs/adr/26-11-19-927-a-person-may-rebind-a-boxs-variable-to-another-secret-and-the-sentinel-stays.md)),
directly (`CreateSecretBinding` with `replaces`) or approving a request (the
use part's `replaces`, granted as a replacement). Both go through `rebind`
(`rebind.go`), in the write's transaction, before B's binding is written.

- **The binding replaced is named, and must still be the one.** `replaces`
  names the discobox's own binding of A delivering the variable, as the
  store resolves it (`EffectiveBindings.UseFor`, what a preview reads), by
  its whole ID, read again locked. One that no longer delivers it, one of B itself, or none
  named where A holds the variable, is a 409 naming the binding there now.
  A person's direct create without `replaces` is refused the same way.
- **What each path takes over** (§3): directly, any of the discobox's own
  bindings — one under a delegation, a raw one; the new binding is the
  person's, parentless. By approval, no binding the rebind touches — the one
  named or an addition it deletes — that is under a delegation or raw
  (`bindingplan.ApprovalRefusal`), each a 409 saying to rebind it directly. A discobox answering (a lead)
  never names one (403) and is refused over another secret as before.
- **What A keeps** (`bindingplan.Rebind`, each step's fate applied as
  `replaceBindings` applies its own): a binding that also delegates is split
  — its ID, routes, lifetime and children stay as the delegation; one that
  only uses is deleted with no event of its own (`store.DeleteReboundBinding`). A's additions in the variable go; A's other variables
  are untouched. On approval, B's own use bindings are then replaced as any
  approval replaces them.
- **One event.** B's create or update is recorded as `rebound`, carrying the
  replaced binding as it stood (`BindingChange.Replaced`); it is indexed by
  the replaced binding and secret, so it is in A's history too.
- **The sentinel stays**: the variable's row is repointed when materialized,
  and re-minted only when B's sentinel format differs
  (`bindingplan.KeepsSentinel`, which the previews ask too). The value generation
  names its secret (`Secret.ValueGeneration`), so the pool drops A's cached
  value and a late report about A is not judged against B.

Archiving or deleting a sandbox closes its open requests as denied, each part
with it, and an archived or deleting sandbox files none: the agent waiting on
the answer is gone. A discobox sees and answers only the
requests filed by a discobox it leads: the sandbox role decides that for one
request by its ID, and `ListSecretRequests` filters the listing with
`store.OwnedBy`
([ADR 26-09-30-782](../../../../docs/adr/26-09-30-782-a-discobox-answers-its-own-discoboxes-requests-within-what-it-may-delegate.md) §2).
It answers — approves or denies — only a request with no delegate part
(`errDiscoboxAnswersDelegation`): one that has one is a person's, both parts
included, so one answer is never split between two answerers.

## Delegation

A delegate binding lets a discobox it covers hand the secret, for use, to the
discoboxes it leads (ADR 26-10-27-880 §3). It authorizes nothing its holder
sends.

- **Only a person makes one**, and only a person answers a request with a
  delegate part.
- **One whole delegation must fit.** Create, direct bind and approve all use
  `fitDelegation` in the write transaction. Candidates are live delegations of
  the same secret covering the caller, ordered by latest expiry then ID.
  Explicit routes must pass `secretroute.ProveContained` under the secret;
  omitted routes inherit the selected parent's effective limits. Explicit
  lifetimes fit both ceilings; defaults are capped. Candidates are alternatives,
  never a union. Refusals identify the failing candidate's route proof or
  lifetime check; no fitting candidate reports missing live authority.
  Further delegation remains person-only; raw delivery is a lead's only
  under a delegation passing it on raw ([above](#a-raw-binding-hands-over-the-value)).
- **Authority is current at commit.** The project lock precedes sandbox locks,
  serializing with adoption, release and purge. `lockHandoff` rechecks the
  holder's API flag and desired-deleted state, immediate parent relationship
  and target eligibility;
  secret and delegation rows are locked while checking routes and lifetime.
  A rejected create or answer rolls back every binding, event and dirty mark.
- **Decisions return receipts.** The new endpoint returns `SecretGrantReceipt`;
  approved parts carry theirs on the request. The binding and request persist
  the immutable actor, delegation, effective lists and expiry snapshot, added
  by nullable columns through `AutoMigrate`. Existing history stays intact.
  No receipt contains credential material. Sandbox clients do not read child
  bindings before or after mutation; person clients keep replacement previews.
- **A child goes with its parent**, by delete or expiry, and is not live
  without it.

## A discobox created with secrets

A create may give the new discobox bindings (`CreateSandboxBody.bindings`):
`PrepareSandboxBindings` checks and builds them, and the sandbox create stores
them in the transaction that stores the discobox
(`StoreSandboxBindingsTx`), then materializes its sentinels, so a create that
cannot make them all creates nothing. Inline secrets (`config.secrets`, a
value) are the sandbox service's: an anonymous secret routed to the exact host
given, else `*` (ADR 26-10-27-939 §2), and a use binding of it.

## The agent credentials broker

`agentcredentials.go` is the control-plane half of the agent credentials
protocol. A pool agent calls it for one of its own sandboxes, and every entry
point re-derives the sandbox from the calling pool. Nothing here returns a
value.

- **`ListSandboxCredentials`** — the sandbox's effective use bindings, each in
  its variable, with the host patterns the open routes of the narrowest list
  it is held to name (`secretroute.OpenRouteHosts`) and its expiry, and its live delegate bindings with no variable.
  A use lists each grant its sentinel is held to — its binding's, then each
  addition's — with its own hosts and expiry; its hosts and expiry are their
  union and the latest of them, which a reader from before grants takes.
  Each grant names its binding and revision (`model.SecretBinding.Revision`),
  which the pool looks for in what its proxy holds before it lists the
  credential as delivered (ADR 26-12-04-514 §2) — the revision only to a pool
  that takes grant marks (`Pool.SentinelGrantMarks`), since any other holds
  its grants unmarked and would never find it.
  Asked for `routes`, it adds to each grant, and to each delegation, every
  list `store.SourcedRouteLists` builds, with its source and each route in
  typed form. `routeReport` spends at most half of
  `agentcreds.MaxResponseBytes` on them, because the pool agent and the
  sandbox read no more than that limit. A grant whose lists do not fit
  reports none of them: part of them would claim more than the egress allows.
  The sources are the names an approval's `SecretRequestGrant` stores
  (`agentcreds.RouteSourceSecret` and its siblings). The two differ on an
  empty list. The approval keeps an empty `binding` or `parent` list, which
  restricts nothing. A listing leaves that list out, and an empty list in it
  allows nothing.
- **`CreateSandboxCredentialRequest`** — records the ask and returns at once.
- **`GetSandboxCredentialRequest`** — a sandbox's own request and, for each
  part approved, the binding it made while it stands. The handler reports each
  part (`agentCredentialRequestStatus`): `services.AgentCredentialPartStatus`
  reports an approved part whose binding has gone as `denied`, and
  `AgentCredentialRequestStatus` is `granted` when any part is. A granted use
  part names its binding and revision, to a pool that takes grant marks as
  for the list, and the pool answers the sandbox
  `delivering` until its proxy holds that grant (ADR 26-12-04-514 §2): what
  is answered here is a person's yes, not delivery.
- **`ListSecretRefreshEvents`** — the refresh trail (ADR 26-09-25-122 §6): each
  refresh request as its `asked` event and, once closed, its `answered` or
  `dismissed` event.

## Host trust

`hosttrusts.go` is the control-plane half of
[ADR 0149](../../../../docs/adr/0149-a-host-certificate-is-trusted-for-one-sandbox-when-a-person-pins-it.md):
an agent's ask, relayed by its pool, to trust a host whose certificate the
pool's egress refuses. It sits here because it is the broker's act — an ask
and a person's approval — about a different thing, and it reuses the broker's
pool-ownership check. A trust pins one certificate for one endpoint and
decides nothing about what is sent there (ADR 26-10-27-880 §10). It is its own
resource all the same: `HostTrustRequest` and `HostTrust` are their own
tables, served through `services.HostTrustService`, and nothing in a
credential path reads them.

- **The chain is the pool's.** `CreateSandboxTrustRequest` records the chain
  the pool observed and a CA the agent supplied, which the pool has already
  checked the chain verifies against. The sandbox's word about the host is
  never stored.
- **A pin names something the request offers.** `ApproveTrustRequest` refuses
  a `ca` pin that is not a CA in the chain or the supplied one, and a
  `leaf-spki` pin that is not the leaf's key; with none named it takes
  `DefaultTrustPin` — the supplied CA, then a self-signed CA in the chain,
  then the leaf's key. The trust carries the pinned CA's PEM for the proxy.
- **Only a person approves one**: a sandbox principal is refused, since a pin
  decides who the sandbox's credentials for that host are handed to.
- **A trust is one sandbox's and always lapses.** Its routes are under the
  sandbox, it is deleted with the sandbox (`deleteSandboxHostTrustsTx`), and
  its lifetime runs from an hour by default to thirty days at most. An
  archived or deleting sandbox asks for none, and its open asks close as
  denied when it is archived, as its credential requests do.
- **`ListPoolHostTrusts`** is what a pool's proxy enforces: the live trusts of
  every sandbox on it. A revoked or lapsed trust leaves it, and a poll of the
  request that minted it answers `denied`, as a removed binding does.

The window's inbox is `GET /api/projects/{projectId}/approval-requests`, a read
model in the handlers over this resource's `ListSecretRequests` and
`ListTrustRequests`: one call per server per beat, each item answered on its
own resource's routes.

## Credential types

A secret is a **token**, **oauth** credential, or **ssh-key**.

`token` is one opaque string, not named after an HTTP scheme: the proxy swaps
the value into whatever header the sandbox put it in — `x-api-key`,
`PRIVATE-TOKEN`, `Authorization` — so a name like `bearer` would state a
requirement nothing enforces. `oauth` is a token that rotates, and the
distinction is load-bearing: `ensureFresh` refreshes a near-expired access
token on resolve and the resolution's expiry is capped by the token's own
(ADR 0011). Both swap identically, because the current token of each lives in
the same field. The server never trades a stored key for a token itself (see
[A retired exchange secret](#a-retired-exchange-secret)).

An SSH credential stores an encrypted OpenSSH private key and its public
key; the key is stored ending in the newline its PEM armor ends in
(`canonicalSSHKey`), which a key pasted as `"$(cat key)"` loses and OpenSSH
needs to load a raw-file delivery of it. An SSH identity fills a slot of its own key (`model.UseSlot`), outside
the environment variable namespace, on its binding and its assignment row
(`ssh_identity` on both). Its private key resolves only for SSH
authentication under a standing binding and an SSH route, to the pool's
proxy, which authenticates with it when it terminates the sandbox's SSH (ADR
26-12-12-398 §5). An explicitly approved raw-file binding delivers the key to
a file, for a key the pool can't use (one with a passphrase) or a session it
doesn't terminate. A secret's routes fit its kind (`checkSecretRouteKinds`,
on create and update): an SSH key's are SSH routes (`ssh=auth`, at the ports
they name, 22 when none: ADR 26-12-12-398 §5), and no other
secret's is one, as every binding's are (`checkSecretPlaces`); a route naming
no host, the refusal a retired blocked route became, fits either. A key stored with an HTTP route is one no binding could use.

`migrateSecretTypes` (in `internal/database`'s
`DB.Migrate`, at every startup) handles the retired types: it renames
`bearer` rows to `token` and deletes `git` and `ssh` ones with the requests,
bindings and sentinels standing on them. The API validates the enum on the way
out as well as in, so one row left behind would fail to serialize and take the
whole secret listing with it.

## What the API says about a credential

The value goes in and never comes back. `SecretValue` is a request shape only:
the token, and for an OAuth credential the refresh token, token URL, client id,
client secret, scopes, subscription type and access-token expiry. That is enough to register
one by hand — a credential captured somewhere else, or rotated outside a
harness — rather than only through a harness's sign-in.

What comes back is `Secret.oauth`: where it renews, whose client it is, what the
grant may do, which plan it belongs to, when the access token goes stale, and
whether it can renew itself at all. Never the access token, never the refresh
token. It is read out of the encrypted value on the way past, because that is
where the metadata was captured with the tokens; a value that cannot be
decrypted leaves the summary empty rather than failing the read.

`oauth` means *renews itself*. Creating one without a refresh token and a token
URL is refused: what has been handed over is a token that will expire and stay
expired, and the type would promise a refresh nothing can perform.

`account` and `plan` say whose login a credential is and its tier, for a
person telling credentials apart
([ADR 26-11-19-219](../../../../docs/adr/26-11-19-219-a-person-can-keep-a-login-in-discobox.md) §3).
Only a person this server signed in (`auth.DirectUser`) reads or sets them:
the service withholds them from everyone else, as it does `refreshCommand`
from a discobox, and refuses them in anyone else's create or update. An
update that omits one keeps it, and an explicit null clears it. A new
credential is not labeled with the old one's account: an update's value or a
harness sign-in that replaces the value (`store.SecretValueReplaced`)
clears both unless the update names them, and one handing back the value
already stored clears nothing. A refresh renews the login it answers for, so
it keeps them, as OAuth renewal does.

`planUsage` is the newest plan windows a model response that spent the
secret reported (`store.SecretPlan`), served on a get and a list. It is
served only when that response came after the current value was written
(`describePlanUsage`, against `ValueWrittenAt`): windows reported before a
value was replaced may be another account's, and a pool's proxy sends its
newest observation again on every report, so the stale row is passed over on
read rather than deleted. OAuth renewal in place keeps the write time and the
windows; any write the store stamps, an answered refresh included, hides them
until the next response reports.

A `token` secret with an empty (or blank) value is refused at create and at
update: the value is what the proxy swaps in for the sentinel, and with none
the resolve stays pending, so every use would send the sentinel itself. Rows
already holding an empty token (a retired exchange) are left as they are.

A refresh is the client's to authenticate, as the code exchange was (RFC 6749
§6). A public client (PKCE, no secret) refreshes with its client id alone; a
confidential one also needs its client secret, which whoever ran the sign-in
hands over with the tokens (ADR 26-10-07-005 §4: discobot signs in, discobox
refreshes). It is sealed with the rest of the value, sent as `client_secret`
in the refresh body when present, carried through every rotation, and never
returned. The server runs no authorization flow of its own.

## A token may expire, and suggest its renewal

A `token` may carry a lifetime (`TTL`) and a refresh command
([ADR 26-09-25-122](../../../../docs/adr/26-09-25-122-a-token-may-expire-and-suggest-the-command-that-renews-it.md)).
Delivery and renewal are separate loops, and `refresh.go` owns both halves here.

```mermaid
flowchart LR
    proxy["pool proxy"] -->|resolve| resolve["ResolveSandboxSecret"]
    resolve -->|"value on hand, always"| proxy
    resolve -->|"stale, or within refreshAhead"| ask["refresh request (inbox)"]
    reject["rejection report"] -->|"MarkSecretValueStale"| ask
    ask --> client["a person's client"]
    client -->|"RefreshSecret: new value"| store["store.UpdateSecret"]
    store -->|"closes every open refresh request"| ask
```

- **Delivery never waits.** Resolve serves the stored value, capping the
  resolution at the value's stale time (`Secret.StaleTime`: an expiry the value
  carried, else `ValueUpdatedAt + TTL`). A stale value is still served, for
  `staleResolutionTTL`, because a lifetime is an estimate and the upstream is the
  authority.
- **Renewal is asked for, not performed.** A resolve of a value stale or within
  `refreshAhead` of it opens one refresh request per secret, naming the
  discobox that last needed it. The command is advice to the client that
  answers: nothing on this side runs it, and nothing checks a value came from it.
- **Any value write answers it.** `store.UpdateSecret` stamps `ValueUpdatedAt`
  on a replaced value unless the writer stamped it already, and closes every
  open refresh request (`via: update`), on a replaced value or a restamped one
  (below). `RefreshSecret` closes them first with
  the client's own account of the value (`SecretRefreshAnswer`), and when it
  names a request, the first answer wins: one already answered is a 409 and
  writes nothing.
- **A refusal of a renewable token is not a rejection.** `Secret.Renewable`
  tokens skip `judgeRejection`: the value is marked stale and a refresh request
  opened (`renewableRejection`), except within `rejectionAfterRenewal` of a
  stamp, when the report may be about the value just replaced. A restamp of
  the same value opens that window too: a person has just vouched for it, and
  a refusal still coming after the window asks again, so a token that is
  refused and comes back unchanged is asked for at most once a window.
- **A command's value lasts 5m unless named otherwise**
  (`model.DefaultRefreshTTL`).
- **Refresh requests are their own record** (`SecretRefreshRequest`):
  pending, answered or dismissed, listed in the inbox as their own kind, with
  their service methods in `refresh.go`. A discobox is shown none
  (`ListSecretRefreshRequests`). One open per
  secret, held by a partial unique index (`idx_secret_refresh_open`), so two
  resolves racing past the find cannot both open one; the loser's create
  conflict is "already open".
- **The value's fields have their own writer.** `store.UpdateSecret` leaves
  `value_updated_at` and `value_expires_at` out of a write that keeps the value,
  so a rename read before a rejection cannot put back what the rejection
  marked; `MarkSecretValueStale` refuses, in its `WHERE`, a value written within
  `rejectionAfterRenewal`. The exception is a **restamp**: a writer that
  stamped the value (`ValueWritten`) past the stored stamp has the stamp
  written though the bytes are the same, and its lifetime restarts. A refresh
  command such as `gh auth token` hands back one token for as long as its login
  lasts, and its answer must leave the value fresh. A copy read earlier carries
  an older stamp, so it is not a restamp. A restamp answers open refresh
  requests but keeps recorded rejections: the same bytes are still the
  credential refused.
- **A refresh command and a chosen format hold no hidden character.** A write
  holding one (`pkg/visibletext`), a line break included, is a 400
  (`normalizeRefreshCommand`, `secretformat.ParseChosen`). A person reads
  the command before running it, and a control sequence could hide part of it.
  Only writes are checked, so one stored earlier keeps working, and clients
  still escape what they print.
- **A discobox never reads a refresh command.** The sandbox role lists
  secrets for names (ADR 0140 §4); a command a person wrote can name a vault
  path or carry a credential, so it is withheld from a sandbox principal
  (`withholdRenewalFromSandbox`), and the inbox shows a discobox no refresh
  request.
- **Only a person renews.** A discobox may neither dismiss
  (`DismissSecretRefreshRequest`) nor answer a refresh request.

## A secret's routes say where it may go

`Secret.Routes` names the [allow routes](../../../../pkg/secretroute/DESIGN.md)
for the credential. A binding may narrow its routes, and a delegated child
also inherits its parent's constraint. An explicit empty host set keeps a
stored binding's refusal distinct from inheritance.

- **Route lists, every one of which must allow, in a grant any one of which
  may.** A binding's lists are the secret's, the binding's when it has any,
  and the parent's when it has any (`store.RouteLists`); with its expiry they
  are one grant, and a sentinel is held to its binding's grant and one for
  each addition stacking on it (`store.SentinelGrants`, ADR 26-11-03-329 §3).
  The pool runs `secretroute.DecideGrants` over them on every swap, by its own
  clock; `ResolveSandboxSecret` hands a value out only for a host some live
  grant allows in every list (`secretroute.GrantsAllowingHost`), from a binding that stands
  (`standingBinding`: present, a use of the sentinel's secret, on a level
  covering the sandbox, live, under a live parent), and caps the pool's hold
  on it by the latest of those grants.
- **`model.NormalizeRoutes` normalizes and dedupes** every route written —
  a secret's, a binding's, a request's or an approval's, a harness's declared
  ones, an inline secret's — through `secretroute.Normalize`, and
  `Secret.ReplaceRoutes` reports whether anything moved. The API's route
  types convert in one place (`services.SecretRoutesToModel`,
  `SecretRoutesFromModel`); `model.SecretRoute` is `secretroute.Route`, so the
  lists the pool is sent and resolve checks are the stored ones.
- **A change reaches running discoboxes level-triggered.** `UpdateSecret`
  marks every discobox holding the secret in the same transaction
  (`MarkSecretHoldersDirtyTx`), and so does `DeleteSecret`.

## A secret's binding limit is a ceiling

`Secret.MaxBindingTTL` is the longest a binding of that credential may live,
and the lifetime a person's binding takes when nobody names one. An approval
that names no lifetime is fitted within it rather than given it.
`guardBindingTTL` enforces it wherever a binding is made — a person's, an
approval, a create — and refuses forever under a limit.

**Zero is "no limit"**, not an unset field; the column carries no GORM
`default`, and the service owns the hour a creator who names none receives
(`defaultMaxBindingTTLSeconds`). Lowering a limit binds what is bound next,
not what stands. A sign-in's binding never lapses. Only signing out ends it
(`harnessconfigs.bindHarnessSecret`). `liftConfiguredSecretGrantLimits` zeroes the
old 3600 column default on the secrets the retired configure flow created,
once, on the upgrade that adds `saved_env_name`.

## What a route's host covers

A route's host is a pattern read by [`secretroute`](../../../../pkg/secretroute)
(ADR 26-10-27-880 §4, ADR 26-10-27-939): an exact name covers itself alone,
`*.suffix` the hosts strictly beneath the suffix, and `*` everything. Hosts are
stored lowercased with no port and no trailing dot (`hostscope.Normalize`), the
form the proxy reports, so `h.` is matched as h, and an IP literal in its
canonical form, so `::ffff:192.0.2.1`, `3221225985` and `64:ff9b::c000:201`
are matched as 192.0.2.1. A route stored before patterns, whose host covered
the hosts beneath it, was converted by the upgrade without widening (`database`'s
`upgradeRouteShapes`).

## A refused credential is recorded, and only the unfixable kind

`rejections.go` is the control-plane half of [ADR 0132](../../../../docs/adr/0132-a-credential-rejected-after-its-retry-is-recorded-against-its-secret.md).
A pool agent's proxy reports what an upstream made of a credential it swapped
in — `rejected`, `rejected-after-retry`, or `accepted` — and this decides
whether that needs a person. The proxy cannot: it knows a value was refused,
and whether that is recoverable depends on what kind of credential it is and
whether it can be renewed, neither of which it may ever be told.

The judgment, in one line each: a `token` has nothing to renew, so the refusal
is the answer; an `oauth` credential is **renewed first**, past
`oauthRefreshSkew` and through the same singleflight as every other refresh,
because an access token can die before its stated expiry while its refresh token
is perfectly good. A renewal that produced a new token clears everything and
says nothing — the proxy dropped its cached copy on the way here, so the next
request carries the new value.

**Only an answer is a verdict** (`renewal`, in `renew.go`). A 4xx other than
`429` from the token endpoint is a refusal and is recorded (`refusedStatus`);
an unreachable, `429` or 5xx endpoint, a renewal skipped for that secret's
backoff ("OAuth", below), a value that will not decrypt, a forced refresh that
joined a *non*-forced one on the shared singleflight, and a value replaced
since it was refused (below) are all `renewalUnavailable` — nothing is
recorded, and a later report tries again once any backoff has passed.
Recording one of those would ask a person to redo a sign-in they do not need,
and then suppress the renewal that would have worked.

Four windows bound the work, and they are deliberately different lengths: the
proxy reports one rejection a minute, a standing rejection is re-judged no more
often than `rejectionJudgeCooldown` (5m), a renewal that got no verdict holds
off the next for at most `renewalBackoffMax` (5m, "OAuth"), and a renewal stands for
`rejectionRefreshCooldown` (10m, `renewedRecently`, in memory). The last is the
longest because it guards a refresh token that rotates on use, and it is what
stops the quiet failure: a lapsed subscription can hold a good refresh token, so
every rejection would renew happily, read as recovered, record nothing, and be
refused again a minute later — forever, with nothing on screen.
The renewal memory is per value: it holds the generation the renewal was spent
on, which a renewal in place keeps, so a value a person saved since has never
been renewed and its first refusal is judged afresh, renewed rather than
condemned.

What is stored is live state, not history: one `SecretRejection` per secret and
host, cleared when the value is replaced, when an `accepted` report retracts it,
and when nothing has re-reported it for `rejectionStaleAfter` (30m). That one
is swept as it falls due (`RejectionExpiryReconciler`, the
`secretRejectionExpiry` reconcile resource), because sandbox events carry the
refusals shown on each box and are followed with no console reading them
([ADR 26-12-02-358](../../../../docs/adr/26-12-02-358-the-sandbox-event-stream-carries-what-raises-a-console-band.md));
the listing also drops a stale row on the read, so it never waits on the
sweep. The expiry matters because a clearance can only come from the
proxy process that reported the rejection: restart the pool agent, or delete the
discobox that hit the failure, and a credential fixed upstream would otherwise
keep a band nobody can dismiss.

Three readers see the rows. The project's (`ListSecretRejections`) feeds the
console and drops a stale row on the read. The sandbox events' projection
shows each refusal on the boxes the console would, while their desired
state is present (`store.loadSandboxAttention`). Which harness configs own a
refused secret is derived once, in the store (`SecretHarnessOwners`), for the
listing and the events alike. A config owns two kinds of secret (ADR
26-12-18-506 §4). The first is a secret that the config's use binding holds at
a variable the config declares. The second is the secret of a sign-in that
names the config. When a harness and its variants share a key, each of them
owns the key, and a refusal of the key shows on the boxes of each. The listing
names the first owner in ID order, with the variable that owner's binding
delivers. When there are several owners, the listing also lists every owner in
`harnessConfigIds`, and the console's `rejectionsFor` matches against that
list. When there is one owner, the server leaves the list out, because a
client generated before the field existed rejects a response that carries it.
The listing names every owner, whatever the secret is. The console chooses
the remedy, not the listing. Signing in again is the remedy when a provider
of the owner takes a sign-in or a key, has no routes of a person's own, and a
sign-in of it covers the variable the listing names. Any other refusal, such
as a key bound by hand for a provider with manual routes, keeps the remedy
that replaces the secret's value (`cli/internal/tui`, `signInReplaces`).
A sandbox's list of what it holds
(`ListSandboxCredentials`) carries each standing rejection of a secret it
holds at a host one of its grants may send it to (`secretroute.HostAllowed`
over the grant's route lists), with host, reason and when, so `discobox-access
list` tells the agent a held credential is dead (#1745). That read writes
nothing and leaves out where the rejection was seen. A row is the secret's,
reported from any sandbox holding it. So a host outside this sandbox's grants
would say where another sends the secret, and the row is told as advice for
when the sandbox's own requests are refused too, never as a verdict: a sandbox
can draw a 401 on a good credential by sending it where the upstream does not
read it.

**A report is about the value it names.** A resolve answers with the value's
generation (`Secret.ValueGeneration`: the secret, and when its value was
written, which a replacement or a rebind to another secret moves and a
renewal in place does not), and the pool's proxy
reports a refusal or an acceptance with the generation of the value the
upstream answered for. One about a value since replaced is not judged: a dead
login reported after a new one was saved over it would otherwise force a
renewal of the new login — spending its rotating refresh token — or clear what
was recorded about it (#1022). A report naming no generation, from an agent
that predates them, is about the value stored now. The forced renewal holds to the
same rule a second time: it names the generation that was refused, and the
singleflight's re-read of the row renews nothing if a person replaced the value
in between (`errValueReplaced`), so the new login's refresh token is never spent
on, nor remembered against, a refusal it never drew. The same generation is what
a pool drops a replaced value by ([`sandboxes/DESIGN.md`](../sandboxes/DESIGN.md)).

Replacing a value clears the rejections on it in `store.UpdateSecret`. Every
writer passes through `store.UpdateSecret`, including the secrets service and
a sign-in's update in place. The check compares against what is stored, not
the shape of what arrived, so it works with an encryption provider and
without one. The server derives which harness configs own a credential at
read time, from the configs' bindings and sign-ins. The server does not store
the owners, because every path that would have to clear a stored copy belongs
to the secret.

**Which requests are evidence is the harness's to say**
([ADR 26-10-13-595](../../../../docs/adr/26-10-13-595-a-harness-names-the-requests-whose-refusal-means-its-login-is-dead.md)).
A resolve answers with the rejection scope the sandbox's harness config
declares for the variable the sentinel is bound to (`reportScope`,
`SandboxSecretResolution.ReportScope`), and the pool's proxy reports nothing
about a request outside it. Each rule carries the statuses besides 401 that its
harness declared refuse the credential there (ADR 26-12-01-379), which the
proxy reports as it does a 401 and which are judged as one: the report carries
no status. It is read from the config on every resolve, never
kept on the assignment or the secret, so a stored login gains a scope when its
harness bundle does. Nothing here filters a report: one that arrives is judged
as above.

## Sentinel shape

Sentinels are minted from the secret's `Format` through the root
`secretformat` package, so a placeholder is byte-shape-identical to a real
provider key. Every binding's sentinel — a person's, a harness config's, an
approved agent use's — comes from that one function
(`secretformat.MintSentinel`) on the format `Store.SentinelFormat` reads; a
sentinel shaped by different rules on different paths would be distinguishable
from the real thing.

A `Format` nobody set is the value's shape, and the store keeps it so: it is
re-read on every write of the secret (`sealSecretForWrite`), the OAuth refresh's
value-only write included (`UpdateSecretValueIfUnchanged`), for every writer
and every type — an OAuth secret's access token is in `Token` — so a saved
harness login's rows carry one too. `Store.RefreshSecretFormats` runs at
startup as the upgrade path: it re-reads every such row, so a shape stored under
an older provider table (`sk-ant-{alnum:5}-` before the kind marker was kept) is
corrected without anybody replacing the value. A person may set a format instead
(`format` on create and update, held by `secretformat.ParseChosen` to no hidden
character, braces that pair and do not nest, known charsets, at least 64 random bits — two
sentinels must never come out the same — and its length bound, and by
`secretformat.CheckValue` to no text of eight bytes or more copied from the
token past its prefix — a format is stored in the clear — checked against the
token the update writes, or else the stored one, so every client is held to it
and not only the console; all of it when it is
written: a format stored under older rules keeps minting until somebody
replaces it, and an update that does not name a format does not re-check it);
`FormatSet` then keeps it through every write and the startup pass, and setting
it to empty clears it. Minters read it through `Store.SentinelFormat`. A changed
format reaches every sentinel minted after it — a new sandbox's, and the pool
agent's per-use ones — but not the stable sentinel already in a running
sandbox's environment, which is minted once and stored.

## OAuth

An OAuth secret's access token rides in `SecretValue.Token` so the proxy swap is
identical to a token's. It is refreshed server-side on resolve when near
expiry, collapsed onto one upstream refresh by a singleflight group so a
rotating refresh token is spent once, persisted behind a `revision` guard so
a concurrent rotation elsewhere wins rather than being clobbered, and the
resolution's expiry is capped by the token's own so the proxy re-resolves as it
ages out. See ADR 0011.

**A refresh outlives its caller** (`renew`). It runs on a context detached
from the resolve or report that started it (`context.WithoutCancel`), bounded
by its own timeouts: `tokenRenewTimeout` for the request, `renewStoreTimeout`
for the read before it and, separately, the write after. Callers wait on their
own context and leave when it ends; the refresh carries on and stores the pair
it rotated. A refresh token rotates on use, so a refresh the endpoint processed
whose answer was dropped is a spent token kept, and presenting it again can
have the session revoked (#2006). The refresh is the service's work, as
`assets`' detached fetches are its: `Stop`, which the process's shutdown
calls, refuses new ones and waits for those in flight without canceling them,
since canceling one already sent is the same loss. A refresh sent whose answer
was lost or unusable anyway (the endpoint's own timeout, a dropped connection,
a `2xx` whose body broke off, did not parse, or carried no access token) is
`unheardRenewal`: backed off like any refresh without a verdict, and
logged as possibly having spent the refresh token.

**Several servers refresh once between them** (`renew`, ADR 26-12-08-417 §3).
Behind the singleflight, the refresh runs under the cluster lease
`secret-renewal/<secret>`. A server that finds another holding it waits
(`renewalLeaseWait`, longer than the holder's read, refresh and write), then
re-reads the secret from the primary (`readForRenewal`) and finds the pair the
holder stored, spending nothing. The holder presents the refresh token only
while it still holds the lease (`errRenewalLeaseLost`), and a refresh already
sent carries on. The backoff after a refresh with no verdict stays per server.

A failed refresh serves the token on hand, and the upstream decides whether it
still works — except a token already past its stated expiry whose refresh got
no verdict (unreachable, a timeout, a `429`, a `5xx`, an unparseable answer, or
a backoff). That one is certain to draw a `401`, which a harness reads as a
dead login, so the resolve answers `503` instead: the pool holds the request and
answers it as transient, and the token is never sent. A refused refresh still
serves the token, since only signing in again fixes that and the `401` is what
says so. Having no token at all fails the resolve. See ADR 26-12-01-840 §1.

A refresh that gets no verdict backs that secret's value off (`backingOff`,
in memory, per process, per value generation, beside `renewals`): no refresh
of it, on resolve or forced by a rejection, calls the endpoint until its
`Retry-After` or an exponential step (5 s doubling, capped at 5 min) passes,
and a success ends it. Without it, every request from every box holding an
expired token resolves again and refreshes again, keeping a rate-limited
endpoint rate-limited. See ADR 26-12-01-840 §2.

Every refresh sent upstream logs one line, `OAuth token renewal`
(`logRenewal`), never carrying a token: the secret, what asked (`expiring`, a
resolve finding the token due by `needsRenewal`, whose stated expiry before
the refresh the line carries; `rejected`, a box's report), the box, the row's
revision and value generation before and after, its duration, and its
`outcome`:

- `rotated` (`INFO`), with whether the refresh token changed and whether the
  pair was stored. A failed write is `ERROR` with `stored: false`. The row
  keeps the refresh token this refresh spent, so the login's next refresh is
  refused. Lost to a renewal another process stored first
  (`WARN`, `stored: false`, `lostToConcurrentRenewal`), the row holds that process's new pair, which
  stands unless the endpoint revoked it for seeing one refresh token twice.
- `refused` (`WARN`), with the status and the endpoint's OAuth `error` and
  `error_description`.
- `no-verdict` (`WARN`): a `429`, a `5xx`, or a request that never reached the
  endpoint whole, with the backoff it started.
- `unknown` (`WARN`): the request reached the endpoint and no usable answer
  came back (a timeout, a dropped connection, a `2xx` that is not a token). The
  refresh token may be spent and its successor lost, so this is the line that
  explains a login refused right after. `refreshOAuthToken` tells it from
  `no-verdict` by whether the request was written (`httptrace`).

`no-verdict` and `unknown` together are what ADR 26-12-01-840 calls no
verdict: both back off, with the line carrying the `backoff`, and both answer
an expired token's resolve with `503` as above. The split is only in what the
line says about the refresh token. On these outcomes and failed writes,
`callerGone` records whether the initiating caller stopped waiting. Backoff
depends on the renewal's own failure.

Refreshes skipped during a backoff log nothing. See ADR 26-12-01-840 §3.

The refresh request is JSON unless the secret records
`tokenRequestEncoding: form`, which sends it form-encoded as RFC 6749 defines
(xAI's endpoint requires it). JSON stays the default because every secret stored
before the field existed was refreshed that way. The encoding is recorded at
capture and never guessed at refresh time: a refresh token rotates on use, so a
request retried in the other encoding may be spending a token the first attempt
already spent. See ADR 0127 §3.

- **A refresh follows no redirect** (`tokenHTTPClient`): a 307 or 308 would
  re-send the refresh token to whatever the Location names.
- **A 429 is not a refusal** (`refusedStatus`): it says nothing about the
  credential.

## A sign-in changes only by signing in or out

A secret marked as a harness sign-in (`Secret.SignInHarnessConfigID`,
`SignInProvider`; ADR 26-12-15-359 §2) is written and removed only by the
harness config's sign-in routes. See
[harness configs](../harnessconfigs/DESIGN.md#sign-ins-from-a-client).

This package refuses the following changes with a 409 that names the config
and provider:

- `UpdateSecret` refuses a change to the value, routes, `allowRaw`, binding
  limit, lifetime, refresh command or value expiry. A binding limit would
  make the sign-in's config binding expire. A lifetime, a refresh command or
  a value expiry would ask for a new value that only signing in gives.
- `RefreshSecret` refuses a new value, and `DeleteSecret` refuses to delete
  it.
- `CreateSecretBinding`, `UpdateSecretBinding` and `DeleteSecretBinding`
  refuse a binding of the sign-in on its own config. Signing in makes the one
  binding there, at the provider's variable.

A person can still rename the sign-in's secret, set its format and account,
and bind it anywhere other than its own config.

## A retired exchange secret

There was a third type, `exchange`: fields the server traded at a recipe's
endpoint for a short-lived token. It is gone (ADR 26-11-12-957), so the server
never sends a request built from a person's template to a URL they wrote from
its own network position. A row stored with it is converted at startup by
`RetireExchangeSecrets`, before anything is served: its value is sealed, so
it waits for the keyring, which the database migration runs before.

- **The key a person stored is kept**, and nothing the server made: one
  stored field is the token; more are the fields as a JSON object. A value
  that cannot be opened or read is dropped, and the row converted with an
  empty token: one unreadable credential never stops the server starting.
- **It is sent nowhere**: routes none, `allowRaw` cleared with its raw
  bindings, no value lifetime, rejections of the old value retracted, holders
  marked. Keeping the routes would send the key itself wherever the token
  went, from every bound sandbox. Plain bindings and route constraints stay.

The approval inbox also composes the sandbox service's adoption requests
(ADR 26-11-03-970). Their lifecycle belongs to sandboxes, not credentials.
Secret request ownership reads the requester's current parent; adoption and
release never change credentials, bindings or delegations.

Approval scope (`routes`, `hosts`, `anywhere`) changes the proposed use list
before the handoff proof. Hosts that discard delegation method/path/block limits
are refused; anywhere adds no binding restriction and inherits the chosen
parent's effective limits. Consent history and mutation receipts both use the
secret checked under the handoff locks. Person history retains both snapshots;
sandbox request reads omit both to preserve private child bindings.
