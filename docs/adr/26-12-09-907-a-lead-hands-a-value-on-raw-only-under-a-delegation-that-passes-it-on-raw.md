# 26-12-09-907 — A lead hands a value on raw only under a delegation that passes it on raw

- **Status**: Accepted (supersedes [26-10-27-840](26-10-27-840-a-binding-may-hand-over-the-raw-value-held-in-memory-and-watched-for-at-the-proxy.md)
  §2's "only a person makes a binding raw" and "a binding written under a
  parent is never raw", and its rejected alternative "A sandbox may delegate
  raw"; [26-11-04-389](26-11-04-389-a-lead-binds-secrets-within-its-delegation.md)
  §1's "Raw delivery remains person-only on every path" and §4's "Further
  delegation and raw delivery remain person-only" as it reads for raw)
- **Date**: 2026-12-09
- Accepted with #2328
- **Issue**: [#2308](https://github.com/discobox-ai/discobox/issues/2308)
- **Keeps**: 26-10-27-840 §§1, 3–5 (both opt in, the value never on disk, the
  proxy watch, the audit) and §2's "nothing asks for raw"; 26-11-04-389
  §§1–3 (every handoff door, route containment, lifetimes and races) and §4's
  "only a person grants delegation authority".

## Context

Only a person hands a discobox a credential's value itself. A lead that was
delegated a secret can hand its workers only a sentinel, so a worker whose
program needs the value (it signs with it, or sends it where the pool's
exchange cannot reach) waits for a person even when a person would gladly
have let the lead decide.

26-10-27-840 rejected "a sandbox may delegate raw" because a handed-over
value cannot be taken back, and one person's decision should not become a
tree of sandboxes holding it. The first is still true. The second is a
person's to weigh per delegation, as they weigh delegation itself: a lead
already reaches into its children (it runs commands in them and copies files
to them, 26-11-04-684), so a person who trusts a lead to decide which worker
needs the value is better served by a checked, recorded, watched grant than
by none.

Whether the lead should hold the value itself is a separate question. A lead
that only coordinates needs no value to hand one on, and a value in the
lead's own environment is one more process tree, harness and transcript it
can leak from.

## Decision

### 1. Passing the value on raw is the delegation's own flag

A delegate binding gains `delegateRaw`: a discobox it covers may hand the
value itself on to the discoboxes it leads. A discobox hands a secret on raw
only under a delegation with it set, live, covering the discobox; that
binding is the child's parent, as for any handoff.

`delegateRaw` is apart from the binding's own `raw`, which says only what the
binding delivers to the discobox it covers:

- A lead may pass the value on raw while it holds a sentinel of it, or
  nothing at all (a delegation alone). It never needs to see the value.
- A lead holding the value raw passes it on only if `delegateRaw` is set
  too; holding it grants nothing more.

Only a person sets it, on a delegate binding (create or update), and only
for a secret that allows raw. Turning delegate off turns it off.

### 2. The raw grant is held as any handoff is

- Every door that hands on use takes raw: approving a request (the use part's
  `raw`), the direct grant on a led discobox, and a binding in a create's
  body (which `run --bind` has no syntax for; the CLI reaches it through the
  first two). A request still never asks for raw; the lead chooses, as a
  person does.
- The fit is 26-11-04-389's: one whole delegation, routes proven contained
  in it, a lifetime no longer than it. A candidate delegation without
  `delegateRaw` is skipped with that reason, and none fitting is a 403
  naming it. A sentinel delegation never becomes a value.
- The secret must allow raw (`--allow-raw`), for a lead as for anyone; a
  discobox still never sets that.
- The delivery (`env` or `file`) is the granter's choice.
- The child is a use binding only: it never delegates, so no chain grows
  from it, and the tree under one person's decision is one level deep.

### 3. The raw child stands only while its parent passes the value on raw

- At use, a raw child's value is handed out only while its parent is live
  and still has `delegateRaw`; the child's route lists include its parent's,
  so the proxy watches for the value against both, as for any child.
- When a person turns the parent's `delegateRaw` off, its raw children are
  removed, each with its event; its sentinel children stay. The parent's
  removal, lapse, or losing its delegate side take them as they take any
  child. The secret no longer allowing raw deletes its raw bindings and turns
  every `delegateRaw` of it off, each with its event; such a delegation goes
  on delegating by sentinel.
- What the parent delivers to the lead itself (raw, a sentinel, nothing) has
  no part in it: making that a sentinel or turning its use off leaves the raw
  children standing.
- What a child already read cannot be taken back. That is the cost 840
  named, accepted here for a lead a person chose to trust with it.

### 4. It is recorded as any approval is

The request records the discobox that decided it, the raw delivery granted,
and the parent binding (its grant's `parentBindingId`); the binding's events
and receipt name the same. A person sees it in the request's history and in
the binding listing, which marks raw bindings and delegations passing the
value on raw.

## Alternatives rejected

- **A lead passes the value on raw from its own raw holding: one binding that
  is use, raw and delegate.** The first form of this decision. It makes the
  lead hold the value to pass it on, so a lead that only coordinates is
  handed a value it never uses, in its environment, for nothing. It also
  gave every existing binding that was use, raw and delegate at once the
  power at deploy without anyone having chosen it, and made the child's
  standing hang on the lead's own delivery (shadowing, use turned off).
- **Any raw use beside any delegation of the secret.** The child would stand
  on two bindings with only one recorded as its parent, and every existing
  raw holder with an unrelated delegation would gain the power silently.
- **`raw` on a delegation alone (no use) meaning "passes it on raw".** It
  overloads a delivery (`env` or `file`) that delivers nothing on a
  delegation, makes the granter's choice of delivery look like the
  parent's, and still cannot say "uses a sentinel, passes on raw".
- **Keep raw person-only.** The lead can already copy a value it holds into
  its child unrecorded; refusing the checked path only hides the handover.
- **Let a raw child delegate.** That is recursive delegation, which 389 §4
  keeps with people.
- **Leave a raw child standing, undelivered, when its parent stops passing
  raw.** It would read as raw in listings while delivering nothing;
  removing it with an event says what happened.

## Consequences

A worker whose program needs the value gets it from its lead without a
person, within a delegation a person marked to allow it, and the lead need
not hold the value. No existing binding gains the power: `delegateRaw` is a
new field, off everywhere at upgrade. The proxy watch and the audit cover
the child as they cover a person's raw binding, and its confinement is as
best-effort. A lead's own credential listing does not yet say which of its
delegations pass the value on raw; it learns by the grant's 403, which names
the delegation.
