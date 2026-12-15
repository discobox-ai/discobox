# 26-12-01-790 — A discobox asks for discobox API access, and a person turns it on until a person turns it off

- **Status**: Accepted. Amends
  [26-10-27-880](26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md)
  §9 with an addition: beside a person setting `DiscoboxAPI` at create or on
  an existing sandbox, a person may set it by approving the sandbox's own
  request. Nothing else in §9 changes.
- **Date**: 2026-12-01
  Accepted by the owner by merging #1890, 2026-12-02
- **Issue**: [#1823](https://github.com/discobox-ai/discobox/issues/1823), split
  from [#527](https://github.com/discobox-ai/discobox/issues/527)
- **Relates to**:
  [0140](0140-a-discobox-reaches-the-discobox-api-through-its-pool-with-a-fixed-role.md)
  §4 (the sandbox role this flag gates);
  [26-11-03-970](26-11-03-970-a-discobox-adopts-another-as-its-child-when-a-person-approves.md)
  (adoption, the request-and-approve shape this follows, and the parent
  authority the flag gates);
  [26-11-03-329](26-11-03-329-a-box-may-be-granted-routes-for-a-time-beside-its-binding-without-replacing-it.md)
  (timed grants, the shape this does not follow).

## Context

ADR 26-10-27-880 §9 made calling the discobox API a flag on the sandbox,
`DiscoboxAPI`, that "a person sets at create, or on an existing sandbox". It
recorded no way for a running box to ask for it. A box started without it was
refused on every call and could only wait for a person to notice.

`5502cd971` (2026-11-05) added that way, without an ADR. As built on `main`:

- `model.APIAccessRequest` (`server/internal/model/api_access.go`) holds the
  project, the requesting sandbox, a justification, a status (`pending`,
  `approved`, `denied`), and who decided and when.
- `POST /projects/{id}/api-access-requests`, `GET` on the list and on one
  request, and `POST .../{requestId}/approve` and `/deny`
  (`api/openapi/server.yaml`; handlers in `server/internal/handlers/api_access.go`).
- The service (`server/internal/resources/sandboxes/api_access.go`) lets only
  a sandbox principal file a request, for itself. Only a user principal may
  decide one.
- `SandboxRoleAuthorizer.authorizeDiscoboxAPI`
  (`server/internal/auth/authorizers.go`) lets a sandbox without the flag
  reach exactly three routes: `POST` and `GET` on `api-access-requests`, and
  `GET api-access-requests/*` for its own request (`ownAPIAccess`). It
  refuses everything else.
- `Store.DecideAPIAccessRequest` (`server/internal/store/api_access.go`)
  writes the decision and, on approval, `SetSandboxDiscoboxAPI(true)` in one
  transaction under the project lock.
- `discobox api-access request --reason` files a request from inside a box and
  waits for the answer (`cli/internal/cli/api_access.go`).
  `api-access ls/get/approve/deny` and the console's "Allow discobox API
  access?" dialog (`cli/internal/tui/api_access.go`) answer it.

On #527 the owner decided that approval has no time limit (2026-11-26). This
ADR records the flow as built and that decision.

## Decision

### 1. A sandbox may ask for the flag for itself, and for nothing else

A sandbox files an `APIAccessRequest` with a justification (required,
non-blank, at most 8192 bytes). The requester is the authenticated sandbox
principal and is never taken from the body, so a sandbox can't ask on
another's behalf. A parent can't ask for its child.

Filing is the one thing a sandbox without the flag may do through the API.
Along with it, a sandbox may list its own requests and read one of them. The
store narrows a sandbox's listing to its own requests, and the role refuses a
read of another's. Every other route still requires the flag.

Filing is refused for a sandbox that already has the flag (409) and for an
archived or deleting one (409). Filing again while a request is pending
returns that pending request, so a sandbox has at most one open request. Once
one is answered, the sandbox may file again. Nothing limits how often.

### 2. Only a person decides, and the decision is final

Approve and deny are a user principal's alone. The service checks this, and
the sandbox role doesn't list either route, so no sandbox can answer one: not
the requester, and not its parent. A parent answers its children's secret
requests within its delegation (26-11-03-970 §2), but this request is not a
secret request, and nothing is delegated that could cover it. Any member of
the project may decide (`ProjectAuthorizer`). No narrower role exists today.

A request is decided once. A second decision is refused with 409. Approval
re-checks the sandbox under the project lock and refuses one that is now
archived or deleting, leaving the request pending.

### 3. Approval sets the flag, and the flag is all it sets

Approval sets `Sandbox.DiscoboxAPI` in the transaction that records the
decision, through the same setter a person's direct change uses. It creates
no grant, binding, role or record of its own. The sandbox then holds exactly
what §9 says the flag confers: the sandbox role, over the discoboxes it leads
(26-11-03-970), with the credentials of the project's harness configs for the
discoboxes it creates. Every per-call check still applies: direct parenthood,
egress containment for writes (`withinCaller`), and delegation for
credentials.

Approval takes effect on the sandbox's next call. The authorizer reads the
flag from the primary on every call, and §9 already sends the pool nothing
when the flag changes. The box doesn't restart, and nothing is delivered to it.

The requesting CLI polls until it sees the decision, then reports it. On
approval the command succeeds. On denial it fails. Interrupting the CLI
leaves the request pending.

### 4. Approval has no time limit

An approved flag stays on until a person turns it off. The request has no
expiry, and nothing sweeps the flag. The dialog says so: "Access stays on until
a person turns it off in Settings."

### 5. Revocation is a person turning the flag off

The only revocation is the one §9 already had: a person sets `discoboxApi`
to false on the sandbox, in the console's settings or with
`discobox admin box update --discobox-api=false`. A sandbox can't change the
flag on any sandbox, including itself (`UpdateSandbox` refuses a sandbox
principal). Revocation takes effect on the next call, as approval does.

Denying a request doesn't revoke. A denial records the answer and leaves the
flag as it is. Revocation doesn't touch the approved request either: that
record keeps saying what was decided and by whom. Once revoked, a sandbox may
ask again.

Revocation doesn't cascade. The sandbox's children keep their own flags and
stay its children. The sandbox just can't act on them (`AuthorizeChild`) or
hand them credentials (`secrets/handoff.go`) until it has the flag again.

### 6. Requests are kept, and a box that goes closes its open one

Requests are history. They outlive the purge of their sandbox
(`TestAPIConsentIsAtomicSingleDecisionAndRetained`). When a sandbox is
archived or purged, its pending request is closed as denied, decided by
`system` (`DenySandboxOpenRequestsTx`). A start-up backfill closes pending
requests whose sandbox was already gone (`denyOrphanedSandboxRequests`).

## Alternatives rejected

- **Approval for a time**, like a timed grant (26-11-03-329). #527 asked for
  it as optional. It would add an expiry column with a migration, a field in
  the API contract, an expiry check in `authorizeDiscoboxAPI` and
  `AuthorizeChild`, and a duration in the dialog and the CLI. The owner
  declined it on #527 (2026-11-26): a box that needs the API usually needs it
  for its whole life, a person can turn it off at any time, and an expiry
  would strand a lead mid-task with children it can no longer reach.
- **The parent answers its child's request**, as it answers the child's
  secret requests. The parent would then pass on a power it never had to
  delegate: the flag reaches every harness config's credentials (§9). A
  person deciding keeps "only a person grants the flag" true.
- **Approval as its own grant record**, read beside the flag. There would be
  two sources of truth for one yes/no, and every check would have to read
  both. Setting the existing flag keeps §9's "the flag lives in one place,
  read on every call".
- **Denial turns the flag off.** A denial answers one request. Revoking is a
  separate act with its own control, and tying them together would let a
  stale request revoke access a person had just given in settings.
- **Requests stay open until withdrawn when the box goes.** That would leave
  an inbox item no one can act on. Closing it as denied by `system` matches
  the box's other requests (secrets, host trusts, adoption).

## Consequences

- A box without the flag can reach the control plane on three routes. Each
  one is bound to the caller (it files or reads only its own request), and
  none of them leaks anything about other sandboxes.
- §9's "a person sets it" stays true. What's new is that a box can ask, so
  the flag can be set in the inbox as well as in settings.
- Granted access stays on until someone acts. Taking it away is a deliberate
  act, in settings or in the CLI.

## Open

- **A person turns the flag on in settings while a request is pending.** The
  request stays pending. Approving it later is a no-op on the flag, and
  denying it leaves the flag on (§5). Whether settings should close a pending
  request (as approved, by that person) is left to implementation. Nothing is
  decided here.
- The refusal a box without the flag gets still says "a person allows it by
  setting discoboxApi on it", and doesn't mention `discobox api-access
  request` ([#1824](https://github.com/discobox-ai/discobox/issues/1824)).
