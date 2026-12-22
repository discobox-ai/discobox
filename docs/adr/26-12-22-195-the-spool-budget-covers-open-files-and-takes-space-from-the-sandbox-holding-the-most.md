# 26-12-22-195 — The spool budget covers open files, and takes space from the sandbox that holds the most

- **Status**: Proposed
- **Date**: 2026-12-22
- **Issue**: [#2712](https://github.com/discobox-ai/discobox/issues/2712)
- **Amends**: [26-10-08-698](26-10-08-698-the-pool-audit-spool-is-bounded-by-bytes-and-truncates-before-it-deletes.md)
  §2 and §3. A budget pass may now cut a file that is still being written, it
  chooses files one sandbox at a time, and writing stops at a fixed multiple of
  the budget. The size of the budget, the 64 KiB head, the 90% target, and the
  rest of that ADR stand.
- **Relates to**:
  [26-11-26-536](26-11-26-536-a-disco-vm-pool-hands-over-to-its-new-agent-and-the-old-one-drains.md),
  whose handover has two proxies writing the same files;
  [26-12-01-953](26-12-01-953-a-model-responses-tokens-are-recorded-on-its-proxy-audit-row-and-a-boxs-totals-are-summed-from-them.md),
  which reads token counts from recorded responses;
  [26-12-21-741](26-12-21-741-a-sandbox-past-its-audit-database-bound-has-its-requests-refused.md),
  which bounds the rows in the audit database.

## Context

The pool proxy records HTTP bodies and upgraded streams in files, called spool
files. ADR 26-10-08-698 gives all of a pool's spool files one budget: the
lesser of 100 GiB and 5% of the filesystem, which is 5 GiB on a 100 GiB disk.
When the files exceed the budget, a budget pass frees space until they are down
to 90% of it. The pass first cuts files to their first 64 KiB, the head,
starting with the largest. If that is not enough, it deletes whole files,
starting with the oldest.

Today, at `489f8de80`, one sandbox can get around the budget in two ways:

- **A file still being written has no limit.** `EnforceBudget`
  (`proxy/internal/audit/budget.go`) never cuts an open file, and
  `BodySpool.Write` and the stream writer never stop. A response that never
  ends fills the disk. The audit database and every other recording in the pool
  then fail too.
- **The pass ignores which sandbox a file belongs to.** One sandbox can write
  enough bodies that the pass cuts and deletes the recordings of the others.

No pass runs during a handover until the draining proxy has exited
(`Config.SweepGate`), so a limit that only a pass applies is not enough.

ADR 26-10-08-698 left open files alone for two reasons:

- The writer keeps its position in the file. If a pass shortened the file, the
  writer's next write would leave a hole in it.
- Because an open file could not be cut, counting its full size would have made
  one long upload delete every closed file.

Both reasons depend on the pass making the cut from outside the writer. The
writer is in the same process, holds a lock on its file, and can make the cut
itself.

The ADR also rejected a size cap on each file at write time, because a cap
loses data on a pool that has free space. This ADR keeps that rejection.

## Decision

### 1. A pass can cut an open file, and the file's writer makes the cut

An open file counts at its full size, and a pass may choose it for cutting as
it would a closed file. The pass asks the file's writer to cut it. The writer
shortens the file to its head and writes nothing more to it. A stream is cut
after its last whole frame that fits in the head, as a closed stream is.

The proxy keeps relaying the traffic. Cutting a recording never slows, changes,
or ends the exchange.

A pass never deletes an open file. An open file stays tracked until its
exchange ends, so the age sweep skips it.

An upload larger than everything else its sandbox has recorded is now the first
file cut. It no longer needs an exemption to stop it from pushing out smaller
files.

### 2. A pass takes space from the sandbox that holds the most

A pass adds up the bytes each sandbox holds in both trees, open files included.
While the total is above the 90% target, the pass frees space from the sandbox
that holds the most at that moment. Within that sandbox the order is the one
ADR 26-10-08-698 chose: cut the largest file first, and delete whole closed
files, oldest first, only when no file is larger than its head.

A sandbox's **equal part** is the budget divided by the number of sandboxes
that hold spool files. Archived sandboxes count until their files expire.

- A sandbox may use space the others leave free. Nothing is taken from anyone
  while the total is within the budget.
- A pass never takes from a sandbox that holds no more than an equal part of
  the 90% target. If every sandbox above that has nothing left to free, the
  pass ends above its target, and §3 limits the disk.

Files recorded for no named client are counted together as one sandbox's. The
sandbox is known from the file's directory (`bodies/<client>/` and
`streams/<client>/`), so the pass needs no index.

### 3. Writing stops at a limit above the budget

Passes are at least 10 seconds apart and do not run during a handover. The
writers therefore check two limits themselves, on every write:

| Bytes in both trees | Whose files stop growing |
| --- | --- |
| 1.25 times the budget | Those of each sandbox above its equal part |
| 2 times the budget | Everyone's |

A file that stops growing keeps what it has, even if that is less than a head,
and does not start again. A file that would be created past the limit is not
created. The proxy keeps relaying the traffic, as in §1. Once a pass frees
space, new exchanges are recorded again.

The first limit makes the sandbox that caused the excess lose its own
recordings first. The second is the hard limit on the disk: 10 GiB on a 100 GiB
disk with the default budget.

These limits use a running count for each sandbox. A starting proxy counts the
existing files and works out its budget before it records anything, without
waiting for the handover to finish. During a handover each proxy counts the
files it found and its own writes, but not what the other proxy writes
meanwhile. The two together can therefore hold up to twice the hard limit until
the draining proxy exits and a pass runs.

With no budget configured, there are no limits, as now.

### 4. A recording cut while open reads like one cut after it closed

- The row records the full size of the body that passed through, not the part
  that was kept. Today it records only the bytes the file took.
- The file gets the same `.truncated` marker as a closed file that was cut. A
  reader is told the kept size and the full size. A cut is not recorded as a
  body error.
- When the exchange ends, the file and its marker get that time as their
  modification time. The age sweep matches files to rows by time, and a file
  cut long before its exchange ended would otherwise expire before its row.
- A body whose file was never created because of §3 is reported as reclaimed,
  not as a body that was never sent.

### 5. Token counts are protected, up to the limits

Token counts come from the end of a model response's recording.

- An open response that will be read for token counts is cut only after the
  sandbox's other files have been cut to their heads.
- A closed response waiting to be read keeps its hold of at most 10 minutes
  (`UsageHoldDeadline`). As now, a pass does not touch it and counts it as only
  its head when choosing what to free. Its full size counts toward the limits
  in §3.
- A WebSocket connection whose recording was cut still has its later messages
  counted. The proxy passes them to the token counter without writing them.

An HTTP response that is cut anyway has its token count recorded as
unavailable, as one reclaimed before it was read is today.

## Alternatives rejected

- **A separate limit on the total size of open files.** The issue's triage
  suggested this. If all sandboxes share the limit, one sandbox can use all of
  it with a response that never ends, and nobody else's open files can grow
  while it lasts. If the limit is divided in advance, a sandbox loses data
  while other parts sit unused. Either way, the disk holds a second allowance
  beside the budget. Cutting open files needs neither a second allowance nor a
  division in advance.
- **A fixed size limit for each file.** It loses data on a pool with free
  space, as ADR 26-10-08-698 found. It also does not limit the disk, because a
  sandbox can hold many files open.
- **A fixed part of the budget for each sandbox.** On a pool with 20 sandboxes
  and a 5 GiB budget, each would get 256 MiB, even with the other 19 idle.
- **Cut every large file in the pool before deleting any whole file.** This
  keeps the order of ADR 26-10-08-698 across sandboxes. A sandbox that writes
  thousands of small files would then cost every other sandbox its large
  recordings.
- **Only stop writing, and never cut an open file.** A response that never ends
  would keep the space it had taken for as long as its sandbox held it open.
  The pass would then delete all of that sandbox's closed files to make up for
  it.
- **Refuse the request when its body would not fit.** ADR 26-12-21-741 does
  this for rows, which are the record that an exchange happened. Bodies are far
  larger. One image pull or large upload could cost a sandbox its network
  access, and the row already records the exchange and its size.
- **Stop when the filesystem is nearly full.** ADR 26-10-08-698 rejected a
  budget based on free space because it changes with what sandboxes write. A
  nearly full disk is also too late for the audit database, which needs room
  to write.

## Open for implementation

- How a pass asks a writer to cut its file, provided the relay never waits for
  a pass.
- How the running counts are kept, and whether the 10 second spacing between
  passes is still needed.
- When the marker of a file cut while open is written, provided a crash never
  leaves a short file that reads as whole.
- How a row says that its body's file was never created because of §3.

## Consequences

- One sandbox can no longer fill the disk with recordings. It also can no
  longer remove the recordings of a sandbox that holds less than an equal part
  of the 90% target.
- A sandbox can still push out its own older recordings by writing more, as it
  can today. The rows remain, with the full sizes.
- A sandbox above its equal part can lose small recordings while another keeps
  a large one.
- A long download or upload on a busy pool may be cut while it is still
  running. Before, it was cut soon after it ended.
- An operator who sets a budget above half of the disk gets a hard limit larger
  than the disk.
- There is no new setting.
- The response cache is outside this decision. Its existing size ceiling needs
  to count stores in progress, all of them together. That is a fix to the
  ceiling, not a new design.
- When this is accepted, the `Status` line of ADR 26-10-08-698 names what it
  amends. When it is implemented, `proxy/DESIGN.md` "Spool budget" describes
  it, and the rule in `proxy/REVIEW.md` that a budget pass must never touch an
  open spool is replaced: only the file's writer may cut it.
- `TestBudgetDoesNotDeleteToMakeRoomForAnOpenSpool` and
  `TestBudgetLeavesOpenSpoolsAlone` expect every byte of an open file to be
  kept past the budget. Both change.
