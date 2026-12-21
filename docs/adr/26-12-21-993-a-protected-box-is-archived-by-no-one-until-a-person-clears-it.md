# 26-12-21-993 — A protected box is archived by no one until a person clears it

- **Status**: Accepted by merging #2741, 2026-12-21. Narrows
  [26-11-03-724](26-11-03-724-a-discobox-archives-the-discoboxes-it-created.md)
  §1 and [0022](0022-sandbox-deletion-is-archive-then-confirmed-purge.md) §§2 and 3,
  for a protected box only: neither archive nor purge reaches one, whoever
  asks.
- **Date**: 2026-12-21
- **Issue**: #2739
- **Relates to**:
  [26-11-03-970](26-11-03-970-a-discobox-adopts-another-as-its-child-when-a-person-approves.md),
  whose parent check decides which boxes another box may protect (§2).
  [0136](0136-a-sandboxs-meta-lives-in-the-sandbox-and-the-server-caches-it.md),
  whose meta file is why protection is not a tag (§1).
  [26-10-27-880](26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md)
  §9, whose `DiscoboxAPI` field is the model for a field only a person
  changes.

## Context

Checked against `main` at `b132af6f0`.

A lead box, such as the manager of discobox-ai/manager, archives the workers it
is done with. ADR 26-11-03-724 gave it that right, and ADR 26-11-03-970 made the
right follow the box's parent rather than its creator. Some of the boxes a lead
leads must never be archived by it. The manager creates long-lived service
boxes, such as the merge gate and the merge queue. It also creates the boxes the
owner works in by hand, because only a box it leads can join its process. Both
kinds are its children, so the sandbox role lets it archive them.

Nothing in the server refuses an archive because of what the target box is. The
checks are about the caller:

- A box archives only a box it is the parent of, and only when the target's
  egress policy is covered by its own. This is the `withinCaller` check on
  `DELETE sandboxes/*` in `sandboxRole` (`server/internal/auth/authorizers.go`).
- A workload archives only the boxes it created (`workloadRole`,
  `server/internal/auth/workload.go`).
- A person archives their own boxes as a member, and any box as an admin
  (`PersonRoutes`, `server/internal/auth/person.go`).
- `Service.DeleteSandbox` and `Service.PurgeSandbox`
  (`server/internal/resources/sandboxes/service.go`) record the intent without
  reading anything about the box except whether it is already being deleted.

The manager keeps a guard in its own code: it never retires a box tagged as a
service box or as the owner's. That guard covers only the acts that go through
it. An agent in the manager's box that runs `discobox rm` itself, another
script, or a bug in the tag matching gets nothing in its way.

The other ways a box's row could go away already refuse a box that exists.
`DeleteProject` refuses a project that still has boxes
(`server/internal/resources/projects/service.go`). `DeletePool` refuses a pool
that still has boxes (`server/internal/resources/pools/service.go`). The
reconciler's retention purge (`expireArchive`,
`server/internal/resources/sandboxes/archive.go`) acts only on a box that is
already archived. So the only ways to remove a box are archive and purge, and
the retention purge that follows an archive.

## Decision

### 1. Protection is a server field on the box, not a tag

`Sandbox` gains `Protected` (`protected` in the API), a boolean, false by
default. A migration adds the column with false for every existing box. No
existing box becomes protected by the upgrade.

The field has its own setter in the store, as `discobox_api` and the egress
level do. A whole-row save never writes it, so a reconcile that loaded the row
before a person cleared or set protection cannot write the old value back. The
column joins `sandboxOmittedColumns` in `server/internal/store/sandboxes.go`.

A box's tags cannot hold the flag. The tags live in `~/.discobox/meta.json`
inside the box, and the box's own agent edits that file directly (ADR 0136 §1).
The server keeps only a copy. A protected box could remove its own tag, and the
server would learn of it on the next status poll. A tag reserved by the server
would need its own rule that the box may not write it, a rule the meta file has
no way to keep.

### 2. Whoever may archive a box may protect it

Protecting a box is allowed to exactly the callers that may archive it today:

- a person, on their own box as a member, or on any box as a project admin;
- a box with discobox API access, on a box it is the parent of, held to the
  `withinCaller` check that archive uses;
- a workload, on a box it created;
- the operator.

A box cannot protect itself through the sandbox role, because no box is its own
parent. This matters: a worker that protected itself could stop its lead from
archiving it, and only a person could undo that. A person protects a lead such
as the manager, or the lead's own parent does.

A box can be protected when it is created. The create request gains
`protected`, which any caller allowed to create the box may set. A box creating
a child may protect it, because it would be that child's parent.

Protecting a box that is already protected succeeds and changes nothing.
Protecting a box that is archived, or that is being deleted, is refused with
`409`. A person unarchives the box first. As a result, a protected box is never
archived and never being deleted, and the retention purge never reaches one.

### 3. Only a person may clear protection

Clearing protection is allowed only to a caller for whom `Principal.Person()` is
true (`server/internal/auth/context.go`). That is the operator, a person
discobot vouches for, and a person signed in through an identity provider. Among
persons, the same role rule as archive applies: a member clears protection on
their own box, and an admin on any box.

A box is refused, whatever it leads. A box created by a person is still a box,
not that person. A workload is refused too. A CI job holding a workload token
can protect the boxes it created but cannot clear protection.

There is no `--force` on archive or purge. Clearing protection is the deliberate
step a person takes, and it is a separate request.

### 4. Protection refuses archive and purge, for every caller

While a box is protected, `DELETE sandboxes/{id}` and
`POST sandboxes/{id}/purge` answer `409`. The refusal applies to every caller,
the operator and a project admin included. The message says that the box is
protected and that a person clears the protection with
`discobox unprotect <box>`. It names no ADR.

The check is made in the sandbox service, inside the same transaction that
records the archive or delete intent, next to the existing check for a box
already being deleted (`writeSandboxIntent`,
`server/internal/resources/sandboxes/intents.go`). Setting protection reads the
box's desired state inside its own transaction. So an archive and a protect that
race cannot both succeed.

The refusal is a `409` and not a `403`. The caller may be allowed to archive the
box; the box's state is what stops it.

Protection does not refuse anything else:

- **Repair and upgrade stay allowed.** Both rebuild the container and discard
  what is outside the box's kept directory, but the box and its kept data
  remain. A lead that keeps service boxes running needs to repair and upgrade
  them. Protection guards whether the box exists, not how it runs.
- **Start, stop, restart, typing into a box, and source reset stay allowed.**
  Refusing those is the second level the issue asks about, and §6 defers it.
- **Adoption and release are unchanged.** A protected box keeps its protection
  when it is adopted or released.

### 5. Protection is visible

- The sandbox in the API carries `protected`, and so does the sandbox event on
  the project's event stream. A change to it is a sandbox event, so a watching
  lead and the console see it without polling.
- The CLI gains `discobox protect <box>...`, `discobox unprotect <box>...`, and
  `discobox run --protect`. `discobox ls` marks a protected box.
- The console shows that a box is protected and lets a person clear it. Its
  archive and purge actions on a protected box say why they cannot proceed.
- The in-box `discobox` skill says that a box may protect the boxes it leads,
  that it cannot clear protection, and what a `409` for a protected box means.

### 6. The hands-off level is deferred

The issue asks for a second level that also refuses start, stop, restart, and
typing into a box (`send`, `send-key`, and `send-prompt` from #2738) from any
box, while people are unaffected. This ADR does not decide it.

It is a different question. Deletion protection is about whether the box
exists, and applies to every caller. Hands-off is about whether boxes may drive
the box, and applies to boxes only. Each can ship without the other. The
parent check already keeps a box away from every box it did not create or
adopt, and a person can release a box from its lead to cut the lead off
entirely, at the cost of the lead no longer reading it.

Revisit when a lead must keep reading a person's box but must not start it or
type into it, and releasing the box from the lead is not acceptable. The
same ADR would decide whether hands-off is a second value of this field or a
field of its own.

The issue's other open question, whether a box a person creates in a project
that a lead works in should be hands-off by default, is deferred with it. A
box a person creates has no parent, so no lead reaches it unless a person
approves its adoption (ADR 26-11-03-970 §3).

### Left to implementation

- Whether the routes are `POST sandboxes/{id}/protect` and
  `POST sandboxes/{id}/unprotect`, or a `protected` field on
  `PATCH sandboxes/{id}`. Either way the role tables in
  `server/internal/auth` give setting to the callers in §2, and the service
  refuses clearing to any caller that is not a person (§3). Separate routes
  let the role tables say which caller may set and which may clear.
- Whether the server also records who protected a box and when.
- Whether an export carries the flag to the imported box.
- How `discobox rm` of several boxes reports a protected one among them.

## Alternatives rejected

**A reserved tag, such as `protected`.** §1. The box's agent writes its own
tags, and the server only caches them.

**Only a person may protect a box.** The manager is the one that knows which
of its children are service boxes, and the point is that it marks them as it
creates them. Setting protection only makes the box harder to remove, so a
lead gains nothing it could misuse against the box.

**Any box may protect any box in its project.** A box could then pin boxes it
has no relation to, such as another lead's workers, which that lead could not
undo. The parent check is the rule every other write from a box already
follows.

**Let a box clear protection on a box it protected.** The case the issue names
is an agent in the lead's box that runs `discobox rm` past its own guard. If
that agent could clear protection, it would run `discobox unprotect` first, and
protection would be one more step in the same guard.

**Let `--force`, or a project admin, archive past protection.** A person who
means to remove a protected box clears protection first. A bypass would turn
protection back into a check that the caller's own code may skip.

**Also refuse repair and upgrade.** §4. They keep the box and its kept data,
and a lead keeps its service boxes healthy with them. Revisit if a box's
non-kept state turns out to matter to a person in the way its existence does.

**Decide the hands-off level here.** §6.

## Consequences

- `discobox rm` of a protected box answers `409` and names
  `discobox unprotect`. That holds for the person who owns it too.
- The manager protects its service boxes and the owner's boxes as it creates
  them, with `discobox run --protect` or `discobox protect`. An archive of one
  of them is refused by the server, whoever starts it.
- A box cannot make itself unremovable by its lead.
- A person who wants a protected box gone takes two steps: clear protection,
  then archive.
- The retention purge never sees a protected box, because a protected box is
  never archived.
- The upgrade adds one column, false on every existing box.
- `DESIGN.md` for `server/internal/resources` and `server/internal/auth` gains
  the rule, and `sandbox_role_internal_test.go` and the workload role tests
  cover setting allowed on a led or owned box, clearing refused, and archive and
  purge refused on a protected box.
