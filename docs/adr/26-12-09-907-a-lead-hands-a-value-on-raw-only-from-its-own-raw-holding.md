# 26-12-09-907 — A lead hands a value on raw only from its own raw holding

- **Status**: Accepted (supersedes [26-10-27-840](26-10-27-840-a-binding-may-hand-over-the-raw-value-held-in-memory-and-watched-for-at-the-proxy.md)
  §2's "only a person makes a binding raw" and "a binding written under a
  parent is never raw", and its rejected alternative "A sandbox may delegate
  raw"; [26-11-04-389](26-11-04-389-a-lead-binds-secrets-within-its-delegation.md)
  §1's "Raw delivery remains person-only on every path" and §4's "Further
  delegation and raw delivery remain person-only" as it reads for raw)
- **Date**: 2026-12-09
- Accepted with #PR_NUMBER
- **Issue**: [#2308](https://github.com/discobox-ai/discobox/issues/2308)
- **Keeps**: 26-10-27-840 §§1, 3–5 (both opt in, the value never on disk, the
  proxy watch, the audit) and §2's "nothing asks for raw"; 26-11-04-389
  §§1–3 (every handoff door, route containment, lifetimes and races) and §4's
  "only a person grants delegation authority".

## Context

Only a person hands a discobox a credential's value itself. A lead that
holds a secret raw, and was delegated it, can hand its workers only a
sentinel, so a worker whose program needs the value (it signs with it, or
sends it where the pool's exchange cannot reach) waits for a person even when
its lead could give it from what it holds.

26-10-27-840 rejected "a sandbox may delegate raw" because a handed-over
value cannot be taken back, and one person's decision should not become a
tree of sandboxes holding it. The first is still true. What has changed is
that a lead already reaches into its children: it runs commands in them and
copies files to them (26-11-04-684). A lead holding the value raw can put it
in a child today, and nothing records it, holds it to routes, or watches for
it. A checked raw grant does not widen what the lead can do; it puts the
handover on record and under the proxy's watch, within what a person gave.

## Decision

### 1. A lead holds a secret raw when its delegation is a raw use of it

A discobox may hand a secret on raw only under a delegate binding that is
itself a raw use binding: one binding with use, raw delivery and delegate,
live, covering the discobox, and the binding that delivers its variable there
(not shadowed by another binding of that variable). That binding is the
child's parent, as for any handoff.

Holding the value and being allowed to pass it on are one person's decision
on one binding. A person who wants a lead to hold the value but never pass
it on raw gives the use and the delegation as two bindings, as an approval of
a request with both parts does; the delegation then hands on sentinels only.

### 2. The raw grant is held as any handoff is, and more

- Every door that hands on use takes raw: approving a request (the use part's
  `raw`), the direct grant on a led discobox, and a binding in a create's
  body (which `run --bind` has no syntax for; the CLI reaches it through the
  first two). A request still never asks for raw; the lead chooses, as a
  person does.
- The fit is 26-11-04-389's: one whole delegation, routes proven contained
  in it, a lifetime no longer than it. A candidate delegation that is not a
  raw holding is skipped with that reason, and none fitting is a 403 naming
  the missing raw holding. Holding the value as a sentinel never becomes a
  value.
- The secret must allow raw (`--allow-raw`), for a lead as for anyone; a
  discobox still never sets that.
- The delivery (`env` or `file`) is the granter's choice, not the parent's.
- The child is a use binding only: it never delegates, so no chain grows
  from it, and the tree under one person's decision is one level deep.

### 3. The raw child stands only while its parent holds raw

- At use, a raw child's value is handed out only while its parent is still
  a live raw use binding; the child's route lists include its parent's, so
  the proxy watches for the value against both, as for any child.
- Whether the parent still delivers its variable in the lead is checked at
  the grant only, not at each use. A person binding another credential in
  that variable on the lead changes what the lead uses, not whether the value
  it already handed on may stand; making the child's value hang on every
  binding of another discobox's variable would revoke it as a side effect of
  an unrelated edit, and a value already read is not taken back by revoking
  it anyway. A person who means to take it back makes the parent a sentinel
  or removes it, which does (below).
- When a person makes the parent a sentinel, or turns its use off, its raw
  children are removed, each with its event; its sentinel children stay.
  The parent's removal, lapse, losing its delegate side, or the secret no
  longer allowing raw take them as they take any child.
- What a child already read cannot be taken back. That is the cost 840
  named, accepted here for a lead a person chose to trust with both.

### 4. It is recorded as any approval is

The request records the discobox that decided it, the raw delivery granted,
and the parent binding (its grant's `parentBindingId`); the binding's events
and receipt name the same. A person sees it in the request's history and in
the binding listing, which marks raw bindings.

## Alternatives rejected

- **Any raw use beside any delegation of the secret.** A lead holding the
  value in one binding and a delegation in another would qualify, but the
  child would stand on two bindings with only one recorded as its parent, so
  removing the raw one would not take back what it supplied. It would also
  give every existing raw holder with an unrelated delegation the power to
  pass the value on without anyone having chosen that.
- **Keep raw person-only.** The lead can already copy the value into its
  child unrecorded; refusing the checked path only hides the handover.
- **Let a raw child delegate.** That is recursive delegation, which 389 §4
  keeps with people.
- **Leave a raw child standing, undelivered, when its parent turns
  sentinel.** It would read as raw in listings while delivering nothing;
  removing it with an event says what happened.

## Consequences

A worker whose program needs the value gets it from its lead without a
person, within one binding a person made to allow it. Existing bindings that
are already use, raw and delegate at once gain the power; a person who does
not want that splits them. The proxy watch and the audit cover the child as
they cover a person's raw binding, and its confinement is as best-effort.
