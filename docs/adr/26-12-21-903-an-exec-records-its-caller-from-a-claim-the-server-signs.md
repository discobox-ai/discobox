# 26-12-21-903 — An exec records its caller from a claim the server signs, by ID and never by name

- **Status**: Proposed
- **Date**: 2026-12-21
- **Issue**: [#2670](https://github.com/discobox-ai/discobox/issues/2670)
- **Relates to**: [0130](0130-an-audit-record-is-read-where-it-was-written-and-names-its-attestor.md),
  whose exec trail this adds a field to and whose attestor rule it keeps;
  [0038](0038-terminal-identity-is-the-exec-id-terminals-revive-in-place.md),
  under which one exec ID has many runs, each with its own cause;
  [0140](0140-a-discobox-reaches-the-discobox-api-through-its-pool-with-a-fixed-role.md)
  §4, which records what a sandbox does as the sandbox's doing;
  [26-10-12-711](26-10-12-711-using-a-failed-discobox-with-no-container-repairs-it-once.md)
  §1, whose use trigger this carries into the box;
  [26-12-08-817](26-12-08-817-rex-server-runs-every-terminal-and-exec-in-a-box-and-the-sandbox-agent-keeps-its-api-over-it.md)
  §9, whose Rex route is a second way to type into an exec;
  [26-12-14-049](26-12-14-049-a-person-signs-in-through-an-identity-provider-and-a-projects-admins-grant-their-role.md)
  §1, under which discobox keeps no names of people.

## Context

A sandbox agent records each exec's command, directory, TTY flag and Linux
user, and not who asked for it. On one host a single polled command was more
than 95% of each long-lived box's exec history, and finding its source took a
code search across the organisation (#2670).

What is true at `aad65320b`:

- **The server knows the caller and drops it.** Every request made for
  somebody goes through `AcquireSandboxHTTPClient`
  (`server/internal/resources/sandboxes/service.go:666`) with an
  `auth.Principal` in its context. That includes the exec and service routes,
  SSH sessions (`sshd/session.go:315`) and the project's Rex endpoint
  (`rexproject/boxes.go:78`). The server's own calls use
  `AcquireSandboxHTTPClientForServer`. Both end in
  `sandboxAgentAuthTokenProvider`
  (`server/providers/poolruntime/agent_client.go:903`), which signs a token
  naming the project, pool, sandbox and scopes only.
- **The pool agent forwards that token and cannot change it.** It arrives in
  its own header, signed with the control plane's key. The pool agent's own
  key is accepted for pool-only scopes alone
  (`sandbox-agent/server/auth.go`, `authorizePoolToken`), so the pool agent
  cannot start an exec through the agent's API.
- **There are no API tokens.** #2670 asks for a token's ID and name. The
  server's principals are `user`, `person`, `workload`, `sandbox` and `pool`.
  26-12-14-049 defers operators who sign in with a token. Every request on the
  local socket is the default user, whichever program sent it. An enrolled
  peer is that same user with its peer ID beside it.
- **The server has few names.** Boxes, SSH keys and enrolled peers have one.
  A person is an ID built from an issuer and a subject, and 26-12-14-049
  rejected a user table.
- **Root in the box can read and rewrite the agent's database** (0130).
- **One exec ID has many runs.** Services, monitors and terminals relaunch
  under the ID they were created with, and `exec_records` is written once.
- **Signals and resizes are frames inside an attach.** A resize is not
  recorded. A signal is recorded by the shim, a separate process, and only
  when it was not carried as asked. Text typed by the input route leaves no
  event at all.

## Decision

### 1. The caller is a claim in the sandbox agent's token

The server puts a `caller` claim in every sandbox agent token it signs for a
request into a box. The sandbox agent reads the caller from the verified
token and from nowhere else. A header, a request body field and exec
`metadata` never set it.

The caller is fixed when the lease is acquired, from the principal that
`AcquireSandboxHTTPClient` authorized. `AcquireSandboxHTTPClientForServer`
sets the server as the caller. The provider's `AcquireHTTPClient` takes the
caller as a required argument, so a new way into a box cannot leave it out.

### 2. What a caller is

| Field | Meaning |
|---|---|
| `kind` | One of the kinds below |
| `id` | The principal's stable ID |
| `credential` | The ID of what authenticated it, when the principal's ID does not say: `peer:<peer ID>` or `ssh-key:<ID or fingerprint>` |
| `reason` | What the operation was for |

| `kind` | Who | `id` |
|---|---|---|
| `user` | The operator, or a person discobot asserts | The user ID |
| `person` | Someone a people issuer's token names | The person ID |
| `workload` | An OIDC workload | The workload ID, built from its issuer and subject |
| `sandbox` | Another box | The calling box's ID |
| `server` | The server on its own account | None |
| `agent` | The box's sandbox agent on its own account | None |

- **A box is recorded as itself**, not as the user whose authority it carries
  (0140 §4). That user is on the calling box's row.
- **`reason` is the server's or the agent's word, never the caller's.** For a
  call through the server it is the trigger the route already names, such as
  `exec create`, `ssh` or `service restart`. For the agent it is
  `primary terminal`, `service <name>` or `monitor <name>`.
- **There is no kind for the pool agent**, because it has no way to start an
  exec. If it gains one, that change adds the kind.
- **SSH sessions carry the key.** The principal sshd builds gains the ID of
  the project key, or the fingerprint of the `authorized_keys` line, that
  admitted the connection. It has neither today.
- **No credential's value is recorded.** Every field is an identifier that
  authorizes nothing.

"Everything this token ran" is therefore a filter on a workload's ID, a
peer's, or an SSH key's. When operator tokens exist, a token's ID goes in
`credential`.

### 3. The box is given IDs, and the reader looks up names

The claim and the stored record carry no display name, login or email. #2670
asks for the name to be stored. This decision differs, for two reasons: what
is stored in a box is readable by whatever runs there, and a box's name
changes while its ID does not.

The CLI and the console show a name beside the ID when the reader may already
list it: a box's from the sandbox listing, an SSH key's and a peer's from
theirs. Otherwise they show the ID. A lookup that fails or is refused never
fails the listing. A purged box shows as its ID.

A person's ID holds the subject their identity provider issued. A provider
that uses an email address as the subject therefore puts that address in the
box. That is accepted: an ID that could not be matched to a person would not
answer who ran the command.

### 4. Each operation records its own caller

The exec's stored record gains the caller that created it, and never changes.
Each event that somebody caused carries the caller that caused it:

| Event | Caller |
|---|---|
| `exec.created`, `exec.started`, `exec.relaunched` | Who asked for that run |
| `exec.stop.requested`, `exec.stopped`, `exec.deleted` | Who asked for the stop or the deletion |
| `exec.attach.opened`, `exec.attach.closed` | Who attached |
| `exec.input` (new) | Who typed, without the text |

Events that report what happened, such as `exec.exited` and
`exec.status.changed`, carry none.

- **The request's caller is recorded when a request caused the operation, and
  the agent when none did.** A service the agent starts at boot is the
  agent's. A user's restart of it records that user on the restart's events,
  and the exec's record still says the agent created it.
- **Creating the primary terminal is always the agent's act**, even when an
  attach arrives first and triggers the launch. Otherwise the creator would
  depend on which came first. Reviving an ended primary is the caller's whose
  attach or start revived it.
- **A launch several callers wait for is recorded once**, as the caller's that
  began it. The others appear on their own attaches.
- **Signals and resizes are not given a caller.** The attach they arrive on
  has one. When two clients are attached at once, the record says both were
  and not which one sent the signal.
- **`exec.input` is recorded once for each call to the input route**, and once
  for each Rex connection and exec, on its first input. A Rex client types
  over a connection the exec API does not see, and would otherwise be absent
  from the trail. Closing a block over that connection is recorded as a stop
  request with its caller.
- **The caller is a required argument** of the exec manager's create, start,
  relaunch, stop, delete, attach and input operations. It is not read from a
  context value: a call site that forgot one would record nothing, and
  launches run in contexts that outlive the request.

### 5. Reading it

- `SandboxExec` and `SandboxExecEvent` gain an optional `caller`. It reaches
  the exec listing of a stopped box too, which is served from its inventory.
- The exec listing and both event listings take a caller filter, applied by
  the sandbox agent before the limit. It matches `kind`, `id` or
  `credential`. The caller is stored in columns, not only in the event's JSON
  details, so that the filter is a query.
- `discobox admin exec ls` and the exec trail in `discobox admin audit` show
  the caller and take the filter.
- Whoever may read an exec may read its caller. No role gains a route.

### 6. The record stays the sandbox's word

The claim is signed, so no client and no pool can name a false caller. The
stored row is still in a database the box's root can rewrite, so the exec
trail stays `sandbox`-attested (0130 §2). The caller is a diagnostic, not
evidence against somebody who controls the box.

### 7. Upgrading

- The new columns are added empty. An exec or event with no caller reads as
  `unknown`. Nothing is backfilled or guessed from metadata.
- A sandbox agent older than this ignores the claim. A newer agent behind an
  older server gets no claim and records `unknown`, never the agent or the
  default user. The pool agent needs no change to carry it.

## Alternatives rejected

- **A header or body field beside the token.** It is less work, and the pool
  agent or a client could set it. The token is already signed and already
  forwarded unread.
- **Recording callers in the server's database.** It would be out of the
  box's reach. It would also copy a trail that 0130 §1 keeps where it is
  written, need its own retention, and miss every exec the agent starts
  itself. A trusted record is deferred below.
- **Storing the name with the ID**, as #2670 asks. A record would stay
  readable after the calling box is purged. It would also give whatever runs
  in the box the operator's email or a key's label, and keep names that have
  since changed.
- **An opaque reference in the box, resolved by the server.** It would hide
  people's IDs. It needs a mapping table that outlives every exec, and a
  filter by caller would have to be translated for each box.
- **The caller in exec `metadata`**, where services and monitors put their
  names. Metadata is the client's to write, so any client could claim to be
  the agent.
- **A label the client declares**, such as a program name. It is the one
  thing that would tell two programs on the operator's local socket apart. It
  is not an identity, and beside verified fields it would be read as one. A
  tool that wants to label its execs has `metadata`.
- **One caller per exec.** It is smaller, and wrong for a service or terminal
  that others restart, attach to and delete under one ID.
- **Carrying the caller on every signal and resize.** It needs the shim's
  protocol to identify each attach, and a resize event for every window drag.

## Consequences

- An exec run from inside a box names that box. A poll like the one in #2670
  is found with one filter if it runs in a box, over an enrolled peer, or
  with a workload token.
- **A program on the operator's own machine is still only the operator.** If
  the manager polls over the local socket, its execs say `user` and
  `exec create`, the same as a command the operator typed. Telling them apart
  needs a credential of the program's own.
- #2671 can tell the agent's own execs from requested ones by `kind`.
- Input adds one event per send. These events age out with the others under
  the pruning proposed in
  [#2669](https://github.com/discobox-ai/discobox/pull/2669).
- A box's outbound SSH, which
  [#2158](https://github.com/discobox-ai/discobox/pull/2158) would end at the
  pool, is not affected. It goes from the box to a remote and starts no exec
  in the box, and the pool records it on the box's SOCKS trail. SSH into a
  box still ends at the server's sshd, which names the caller (§2).
- Files, port tunnels, Git and HTTP into a box carry the same claim. Nothing
  records it there, since none of them is an exec.

## Deferred

- **Operator tokens.** 26-12-14-049 defers them. Revisit when telling the
  operator's own programs apart is needed often enough to manage a credential
  for each.
- **A record of callers the box cannot rewrite.** Revisit when the exec trail
  is needed as evidence and not for diagnosis. The server authorizes every
  request, so it can log one without the box.
- **A caller on file writes, tunnels and Git pushes.** Revisit when one of
  them gains a trail.

## Open for the implementation

- The claim's encoding, the column names, and the filter's flag and query
  parameter names.
- How the listing shows a caller in a narrow terminal.
