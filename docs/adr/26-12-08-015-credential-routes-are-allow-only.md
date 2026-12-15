# 26-12-08-015 — Credential routes are allow-only

- **Status**: Accepted (supersedes the blocked-route decision in [ADR
  26-11-23-665](26-11-23-665-a-request-needs-an-open-route-and-no-blocked-route.md)
  and the blocked-route representation for retired judge rules in [ADR
  26-10-27-880](26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md) §8)
- **Date**: 2026-12-08
- Accepted by the owner by merging #2169, 2026-12-08
- **Issue**: [#2167](https://github.com/discobox-ai/discobox/issues/2167)

## Context

A credential route can grant use or subtract it from a list with
`blocked: true` (the CLI spells it `=blocked`). A missed block can leave a
broader grant in force. The current matcher already treats ambiguous paths,
method overrides, and unreadable protocol bodies conservatively in several
cases. Keeping subtraction still requires both the positive match and the
negative match to agree with how the upstream interprets the request. It
also makes containment proofs and policy reviews depend on both matchers.

The switch lives in [the policy schema](../../cli/credential-policy.schema.json),
[request matching](../../pkg/secretroute/decide.go) and
[containment](../../pkg/secretroute/contain.go). Approval presentation, role
summaries and API conversion also carry it. GraphQL operation and root-field
lists and MCP tool lists use the enclosing route's polarity. They have no
independent deny syntax. The old credential judge has already been retired.
[Database upgrades](../../server/internal/database/upgrade_routes.go) and
[pool snapshot readers](../../pool-agent/proxyagent/secrets.go) can still
encounter old judged routes that are read as blocks.

[The egress policy type](../../proxy/egress/egress.go) has `allow`,
`denyByDefault` and `passthrough`. Its four levels have no explicit deny
entries. [ADR 26-10-01-032](26-10-01-032-a-sandboxs-egress-is-denied-when-any-of-its-levels-says-so.md)
uses “denied” for the outcome of restriction against the effective allow
list. Harness tool permissions, such as OpenCode's web search setting, govern
the harness itself and are outside this credential-policy change.

## Decision

### Credential grants

Remove subtractive routes from authoring, transport and enforcement. Reject
the retired JSON field and CLI suffix at policy ingress, including role
documents, image or harness policy, approval payloads and pool publication.
An old document must never become a broader grant through permissive
decoding. Compatibility readers for persisted data apply the migration below.

A request must positively match within each required list of a live grant.
Keep the intersection of secret, binding, historical constraints and
delegation limits, and keep independent grants and their expiry. Require
positive coverage for every credential placement and every supported reading
of the request. An unreadable or ambiguous attribute required by a
constrained route cannot establish a match. In particular, a method-scoped
grant must establish every effective method, including applicable overrides.
The current exception for unreadable JSON and multipart POST bodies needs
review at this boundary. An endpoint that requires such traffic can use an
explicitly authorized route without a method constraint scoped to that
endpoint, or a separately scoped upstream credential.

GraphQL retains positive operation types and root fields, and MCP retains
positive tool names. Every operation or call in a request that requires
protocol matching must be covered. Where a previously blocked field or tool
shared an endpoint with approved traffic, enumerate the approved fields or
tools on a protocol-scoped route and remove the overlapping unrestricted
route. Keep explicit body and WebSocket placement requirements. Keep
containment conservative where the prover cannot establish coverage.

### Current uses and their replacements

- **Built-in credentials.** Copilot CLI, and the Copilot providers in
  OpenCode and omp, previously used blocks on the agent and MCP surfaces and
  on GitHub hosts. Their current shipped routes already enumerate approved
  vendor paths, including read-only MCP and agent memory, and approved
  GitHub API paths for token exchange and CLI releases. Keep these positive
  scopes. Pi already limits the source token to its token exchange. Other
  built-in credentials use positive destination policies or require a
  separately configured endpoint. Older saved Copilot credentials can carry
  blocks in their original or historical lists. Apply the stored-policy
  rule below and restore service through a newly enrolled credential using
  the current bundle policy. Keep manually bound secrets under their
  owner-approved policy. [Built-in credential destinations](../../harness/credential-destinations.md)
- **GitHub role policies and examples.** Replace the documented broad
  repository route with a merge carve-out by listing the needed repository
  and endpoint families with their methods. A PR reader can allow the
  specific read routes it needs. A delivery role can add named create or
  update routes and leave merge authority with a separate credential. Apply
  the same pattern to factory roles for Actions, issues, refs and other
  capabilities, using repository-scoped routes and an upstream credential
  with reduced privileges where a route cannot express the boundary.
  Rewrite existing examples to show positive grants. The live factory
  `roles/` tree is outside this checkout and the worker credential could
  not read its repository. The factory follow-up must inventory each role,
  record the replacement for every block and check that required operations
  still work before the enforcement cutover.
- **Retired judged routes.** Preserve their refusal during conversion.
  An owner may issue a new explicit grant for approved requests or keep the
  credential unavailable. No judge is reintroduced.

### Stored policies and renewal

Migrate in place. Preserve lists that have no active block, removing an
explicit false marker when present. A list with any true block or retired
judged route becomes an explicit required list that admits nothing.
Preserve the containing grant and list boundaries, including empty
historical constraints. Where an empty binding list means inheritance,
store the migrated refusal in a required constraint or equivalent durable
state. An empty refusal must survive export, import, reconciliation and
restart. Never remove a historical constraint as part of a refresh or a
credential rotation.

Migration covers secrets, historical constraints, bindings and additions,
delegation and pending approvals, stored harness policy and other durable
route owners. An affected pending request must be rewritten and approved
before it can grant use. Preserve records and values, and report affected
resource identifiers and the reason without logging secret values. People
can replace editable policies with reviewed positive routes. Where a
historical constraint prevents renewal, create and authorize a replacement
credential rather than widening the old record.

Apply the conversion idempotently before publishing grants. Pool compatibility
readers must apply the same rule to old cached snapshots before using them,
and running holders must receive the narrowed policy or have delivery
disabled until they do. A newer component must refuse undecodable policy.
The supported mixed-version and rollback path must preserve explicit
refusals and must not reactivate a grant from stale snapshots. Exact storage
representation and version fencing are implementation details subject to
those invariants.

### Egress and audit

Keep restricted egress as specified in ADR 26-10-01-032. Any level can turn
restriction on. A restricted sandbox reaches the union of allowed
destinations from its levels and the image. Existing passthrough behavior
and child containment also stay. There are no destination deny entries to
remove at this base revision and no egress data migration. A policy that
needs to exclude a destination must scope the positive lists so no
contributing level grants it.

Keep refusal outcomes and actionable diagnostics when a credential has no
eligible route, a request cannot establish a required match, or restricted
egress has no matching destination. Retain audit history and existing
refusal filters, including `--blocked` where it denotes an exchange outcome.
Stop generating “blocked by a rule” explanations for credential policy.
Historical explanations remain readable.

## Alternatives considered

- **Keep blocks and harden matching.** Each new matcher or upstream
  interpretation would still need correct behavior on both sides of the
  grant. Positive matching makes a miss on a required attribute a refusal.
- **Drop the block and warn.** This preserves availability by silently
  broadening effective authority at the point of enforcement.
- **Compute the exact complement on upgrade.** The route vocabulary cannot
  generally express wildcard subtraction or the complement of a tool or
  field set. Automatically inferring a replacement also requires proving
  equivalence across path readings, methods and credential placements.
  Refusing the affected list gives a bounded availability cost and leaves
  policy replacement to the person who knows which operations are needed.
- **Reject the whole database or pool snapshot.** Keep unrelated grants
  available when the affected lists are identifiable and can be made
  explicitly refusing.

## Follow-up issues

- **Move factory role policies and examples to positive grants.** Inventory
  deployed roles and their consumers, verify built-in images and document
  the replacement scopes and distinct credentials.
- **Migrate stored credential policy and cached grants without widening.**
  Cover old judged routes, required empty constraints, mixed versions and
  running holders. Expose the affected policies and how owners can replace
  them.
- **Remove subtractive credential routes from the product.** Update
  schemas, CLI, console, grant and containment matching, and audit
  explanations. Verify required match attributes fail closed and restricted
  egress continues to enforce its effective allow list.
