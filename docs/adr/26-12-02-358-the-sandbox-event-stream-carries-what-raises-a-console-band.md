# 26-12-02-358 — The sandbox event stream carries what raises a console band

- **Status**: Accepted
- **Date**: 2026-12-02
  Accepted by the owner by merging #1947, 2026-12-02
- **Issue**: [#1541](https://github.com/discobox-ai/discobox/issues/1541)
- **Amends**:
  [26-10-29-316](26-10-29-316-sandbox-state-changes-are-a-resumable-event-stream.md)
  §1's fields, and its rule that an event's data is only the sandbox row's
  own columns: an event also carries the box's pending approvals, its
  refused credentials and its harness change to save (§§1–2 here);
  [26-11-01-560](26-11-01-560-discobox-box-watches-other-boxes-through-the-sandbox-event-stream.md)
  §1's ground that a box's stream carries only what `list-sandboxes` shows
  it (§3 here), and §3's "secret requests are not on the stream".
- **Relates to**:
  [26-11-19-459](26-11-19-459-pending-credential-requests-block-the-discobox.md)
  (Proposed), whose box-level blocker is a pending approval and which leaves
  its field names open;
  [26-12-01-572](26-12-01-572-an-event-names-a-box-as-its-listing-does.md)
  (Proposed), which changes the event's `name`;
  [0132](0132-a-credential-rejected-after-its-retry-is-recorded-against-its-secret.md),
  the refusal record;
  [0149](0149-a-host-certificate-is-trusted-for-one-sandbox-when-a-person-pins-it.md)
  §7, the approval inbox as one read;
  [26-10-16-337](26-10-16-337-a-discobox-asks-to-sleep-and-names-when-to-wake.md)
  and
  [26-10-16-420](26-10-16-420-a-docker-pool-freezes-a-sleeping-sandbox-and-a-person-can-suspend-one.md),
  whose Deferred "an idle sandbox whose agent is blocked" this keeps
  deferred.

## Context

A person runs `discobox run -d`, closes the terminal, and the agent files a
credential request. Nothing tells them. The box waits for about 50 minutes,
until they open `discobox console` (#1541). The issue asks for a host
notification. Its triage named three choices: who raises it when no console
is open, what the event stream says about requests, and whether a pending
request holds off the idle stop.

The owner settled the order (on #1541): first, `discobox events` streams
everything that raises a band in the console. A host notifier comes later,
built on that stream.

The console's workspace has one attention band, in three kinds, with this
precedence (`bannerKinds`, `cli/internal/tui/banner.go`;
`cli/internal/tui/DESIGN.md`, "The attention band"):

| Band | Colour | Raised when (`bannerWanted`) | Its occurrence (`bannerInstance`) | Where the console reads it |
| --- | --- | --- | --- | --- |
| refused credential | red | the box has a refusal | secret, host and first-seen of each refusal (`SecretRejection.occurrence`) | `ListSecretRejections`, one project-wide poll (`rejectionsHere`, `cli/internal/cli/tui_credentials.go`) |
| request | red | an approval request waits on the box | the IDs of the pending requests | `ListApprovalRequests` with `status=pending`, one project-wide poll (`requestsHere`) |
| harness change | green | the box offers a harness change to save | the candidate ID | the candidate from the box's posted agent status (`harnessConfigCandidate`, `cli/internal/cli/tui.go`), then one preview read per running box with a candidate (`refreshHarnessChanges`, `tui_harness_changes.go`) |

Details that matter here:

- **Requests are the approval inbox** (0149 §7): `credential`, `trust`,
  `refresh`, `adoption` and `apiAccess`. The console counts every pending
  one whose box is this box. The same set marks the row with a red `!`
  (`Sandbox.PendingRequests`, `setPending`, `cli/internal/tui/list.go`).
  They live in their own tables, each keyed by the box that asked
  (`secret_requests`; `host_trust_requests`; adoption and API-access
  requests by `requester_sandbox_id`; a refresh request by its optional
  `sandbox_id`).
- **A refusal belongs to a box or to a harness config**
  (`rejectionsFor`, `cli/internal/tui/rejections.go`). If it has a harness
  config, every box running that config shows it. Otherwise only the box
  that last hit it shows it. A refusal's `lastSeen` moves on every refused
  request. Its occurrence does not.
- **A harness change is the box's own state.** The sandbox agent posts
  `harnessConfigCandidate` and `harnessConfigState` with every status
  (`sandbox-agent/server/handler.go`). Those land in the row's `agent_status`
  column, and the event projection already reads that column for `program`.
  Whether a candidate is worth offering is decided against the stored
  config, from the files only the box holds (`describeCapturePreview`,
  `server/internal/resources/harnessconfigs`). The console therefore reads
  the box's preview on every listing and shows the band when its state is
  `saved-handoff-pending`, or `pending` with files or credentials in it.

The event stream (316, as amended by 560 and 572) carries each box's whole
state as a snapshot: existence, power and why it went down, the program's
state, tags, creator and display state. It carries none of these three.
560 §3 has its monitor list secret requests on every run because "secret
requests are not on the stream". 459 makes a pending request a box-level
blocker for `ls` and `wait`, and leaves the field names and how a wait sees
a change open.

## Decision

### 1. An event carries what raises a band on the box

`SandboxEventData` gains three fields, each absent when empty:

- **`approvals`**: the box's pending approval requests, as
  `[{"id": "…", "kind": "credential"}]`, sorted by ID. Every kind the inbox
  lists counts (`credential`, `trust`, `refresh`, `adoption`, `apiAccess`)
  whose requesting box is this one. That is the console's `!` and request
  band. Only ID and kind are included. Name, justification, routes and the
  rest are read from the inbox by ID.
- **`rejections`**: the refusals the console shows on this box, as
  `[{"secretId": "…", "host": "…", "firstSeen": "…", "harnessConfigId": "…"}]`.
  This means the box's own refusals, plus those owned by the harness config
  the box runs. Sorted by secret, then host. `lastSeen` is left out: it
  moves on every refused request, so it would make each one an event.
- **`harnessChanges`**: `{"candidateId": "…", "state": "…"}` from the
  posted agent status. It is present only while `runtimeState` is `running`
  and `state` is one that offers a save (`pending`,
  `saved-handoff-pending`), as `program` is only for a running box.

Each field is the occurrence the console's band is about. A consumer that
remembers what it has already shown can tell a new request, refusal or
candidate from one it has seen, even when the count stays the same. The
console's dismissals work this way.

**Whether a harness change is worth offering stays a read.** The event says
the box offers a candidate. It does not say whether that candidate differs
from the stored config now. Deciding that needs the candidate's files, and
only the box holds them. A consumer about to raise something confirms it
with one read of the box's harness changes, as the console does. The read
is needed only when `candidateId` changes or the consumer is about to
notify, not on every event.

### 2. The writers of these note the box on their transaction

These fields are part of 316 §1's set. The projection reads them from their
tables when it projects a box, and a change to any of them is a
`sandbox.updated`. Each write that can change them notes the affected boxes
on its transaction's event batch (316 §2):

- **Approvals**: a write that creates a pending request of any kind, or
  moves one out of pending (an approval, a denial, a refresh dismissed, the
  deny-on-delete of `denySandboxSecretRequestsTx`, or any other write that
  closes one), notes the requesting box. A refresh
  request with no box notes nothing.
- **Rejections**: recording a new occurrence and clearing one note the
  affected boxes. For a box's own refusal that is the box. For a refusal
  owned by a harness config it is every live box running that config. A
  refusal seen again (only `lastSeen` moves) notes nothing.
  `UpdateSandbox` already notes a box whose harness config changes, and
  that change can change its refusals.
- **Harness changes**: `UpdateSandboxAgentStatus` already notes the box. The
  projection reads the two fields from the `agent_status` it already
  decodes.

The comparison stays with the projection, not with the writer (316 §2). A
noted box whose three fields came out the same records nothing.

### 3. A box sees approval IDs and kinds, and no refusals

560 §1 opened the stream to a box with `discoboxApi`, on the grounds that
every field is in `list-sandboxes`. The new fields break that, so each one
is decided for a box principal:

- **`approvals`** is served. It tells a box that a peer it did not create
  or adopt has a pending request, and of what kind. It does not reveal the
  request's content, which stays scoped as `list-secret-requests` is
  (`ownedRequest`, `server/internal/auth/authorizers.go`). Revealing that a
  peer is waiting on a person is accepted. A box already sees each peer's
  tags (`needs-input`, `blocked`) and its program's `blocked` state, and
  both say the same thing.
- **`rejections`** is left out. It names a secret and a host, and a box may
  list only the secrets delegated to it (`GET secrets`, 26-09-30-782 §3).
  A refusal is also a person's to fix (replace the credential), not a
  box's.
- **`harnessChanges`** is served. It is an opaque candidate ID and a state,
  posted by the box itself.

A person's stream carries all three.

### 4. Existing boxes are projected again on upgrade

The migration that adds the fields appends one `sandbox.updated` for every
sandbox whose projection now differs from its latest event. 560 §2 and 572
§4 did the same. Without it, a stream opened with no cursor would replay a
box's pending requests as absent until something else about the box
changed.

### 5. `discobox events` shows them

A line gains `approvals=N` (with the kinds when they are not all
`credential`), `rejected=N` and `harness-changes`, each only when present.
`-o json` carries the fields as the stream sends them. With this, a script
can raise its own notification from the stream with no other poll, as can a
later notifier: a new approval ID, a new refusal, or a new candidate,
confirmed with one read for a harness change (§1).

### 6. 459's blocker reads `approvals`

459 §1's box-level permission blocker is `approvals` being non-empty, from
the same projection. This settles the field name 459 left open for the
stream. Whether `ls` serves the same field and how a `wait` sees a change
are still 459's to decide. Following the stream is one way.

## Alternatives rejected

- **Separate event types for requests and refusals** (`request.created`,
  `rejection.recorded`, …) on the same stream. 316 keeps the latest event
  per sandbox as all a client needs, and compacts to it. A second kind of
  resource would need its own compaction key, and a client would have to
  fold two kinds of state into one picture of a box. A refusal owned by a
  harness config would also have to be joined to boxes by every consumer.
- **Counts only** (`pendingApprovals: 2`). An answered request and a new one
  in the same transaction would leave the count unchanged, and a consumer
  would never see the new one. The console's band already identifies each
  occurrence for this reason.
- **Request contents on the event** (name, justification, routes). An agent
  writes these and they can be large. They are not part of the box's state,
  and a box may not read another box's requests (560 §3). The ID is enough
  to fetch them.
- **The server decides whether a harness change is worth offering, on every
  status post.** It would have to fetch the candidate from the box each time
  the candidate changes, and fetch it again from every running box on a
  harness each time that harness's stored config moves. The console's single
  read when it is about to show the band costs less and gives the same
  answer.
- **A second stream for attention.** A consumer would hold two cursors and
  line them up. It is the same box, and its snapshot already has a place
  for this.

## Consequences

- The projection reads pending approvals and refusals for each box it
  projects. On the agent-status path this adds two indexed reads per noted
  box, on a path 316 §2 kept to one primary-key read. The implementation
  may skip those reads when the batch knows that nothing feeding them was
  written. Measuring that cost is part of the implementation.
- Every approval store (secret requests, host-trust requests, adoption,
  API access, refresh) notes the requesting box. A new approval kind has to
  do the same, or it never reaches the stream. A test should fail when a
  kind is listed in the inbox but not projected.
- `discobox-box` (560) can report `box.request` from the stream and drop its
  per-run request listing. That is a change to the monitor, not decided
  here.
- The console still polls. It could follow the stream for all three bands
  and the `!` instead. Whether it should is left to the implementation, or
  to a later change.

## Deferred

- **A host notifier**, which raises a native notification or a terminal
  bell when no console is open. The owner put this after the stream. It
  would be a long-running `discobox` command that follows each registered
  server's stream, with a choice of backends (macOS Notification Centre,
  freedesktop D-Bus, Windows toast) and of whether and how it starts on its
  own. Revisit once this ADR's fields have shipped.
- **The console ringing the bell or raising a native notification** when a
  band comes up for a box it is not showing. Revisit with the host
  notifier, so the two share one rule for what is new.
- **Whether a pending approval holds off the idle stop.** Today a box whose
  agent waits on a person stops after its idle timeout, and the wait is
  lost. 337's Deferred `blocked` power-down reason, which freezes where the
  runtime can (420; 26-11-21-395) and stops where it cannot, is the
  candidate. `approvals` being non-empty would be one of its triggers.
  Revisit as its own decision, with the evidence from #1541's report. That
  report is the case 420's Deferred was waiting for.
