# 26-12-15-675 — An instance names the queue its events go to, and a pop reads one queue

- **Status**: Accepted (amends [26-10-31-073](26-10-31-073-a-box-runs-the-monitors-its-agent-enables-and-queues-their-events-until-it-pops-them.md)
  §6: a box has the one queue §6 laid out, now called `default`, and any
  number of named queues beside it)
- **Date**: 2026-12-15

  Accepted by merging #2509, 2026-12-16
- **Relates to**: [ADR 26-11-01-375](26-11-01-375-a-monitor-is-enabled-by-its-path-an-instance-changes-its-options-in-place-and-test-starts-in-the-past.md)
  §2, `enable --update`, which this extends to the queue;
  discobox-ai/discobox#1526, acknowledged delivery and consumer liveness,
  which would apply per queue.

## Context

ADR 26-10-31-073 §6 gave a box one event queue:
`~/.discobox/events/pending/` and `~/.discobox/events/read/`
(`HomeDirs` in `sandbox-agent/monitors/instance.go`). Every instance's
runner queues into it, and so does `emit`. `Filter` selects only by instance
(`sandbox-agent/monitors/queue.go`), and a `pop` with no `--name` takes
every pending event.

A box that runs two harness sessions with different jobs can't split that
queue between them. The manager's box shows it. Its loop session runs
`discobox-monitor pop --follow` with no name, because it watches several
instances and `--name` takes one. Its chat session needs its own events, new
Slack messages appended to a file. If the chat session enabled the `file`
built-in, the loop's pop would take those events. So the chat session runs
Claude Code's Monitor tool on `tail -F` instead, which stops every 30
minutes and is re-armed by hand.

The only split today is for every consumer to pop by instance name. Then
each consumer must name every instance it owns, and a single pop with no
name, from any session, still takes everything.

Some facts about the code that the decision rests on:

- `Queue.list` reads and parses every file in `pending/`, and `Peek`,
  `Pop`, `Count` and `Wait` all start from it. `Wait` watches `pending/`
  with fsnotify and lists it again on every change.
- Ids come from the files in `pending/` and `read/`, with `.seq` as a
  floor. An id is taken by linking a file to `e<N>.json`, which fails if
  the name exists.
- The pending cap and keyed replacement are per instance (`Queue.add`
  compares `ev.Instance`).
- The runner queues its own `monitor.failed`, `monitor.recovered` and
  `monitor.dropped` events through the same `Queue.Add`
  (`sandbox-agent/monitors/runner.go`).

## Decision

### 1. A queue is a pair of directories; the default queue keeps today's

The box's existing queue is the **default queue**, named `default`. Its
directories stay where 073 §6 put them:

```
~/.discobox/events/pending/          # default
~/.discobox/events/read/
~/.discobox/events/queues/<name>/pending/
~/.discobox/events/queues/<name>/read/
```

A **named queue** has its own pair under `events/queues/<name>/`, with its
own `.seq`. Everything §6 says about one queue holds for each queue
separately: events written under a dot name and linked into place, a pop's
claim by hard link, and `read/` pruned by age and count.

A queue needs no declaring. Its directories are made the first time
something queues to it or pops from it, as `pending/` is today. Nothing
removes an empty named queue's directories.

Each queue's `Wait` watches only its own `pending/`, and each list reads only
its own files. A busy queue costs a pop of another queue nothing.

### 2. A queue name is an instance name, and `default` is reserved

A queue name matches the pattern instance names do,
`^[a-z0-9][a-z0-9._-]{0,63}$`: it is a directory name, and an agent types
it back. `default` names the default queue wherever a queue is named. No
named queue can be called `default`, so `events/queues/default/` is never
made.

### 3. An instance names its queue at enable

```
discobox-monitor enable <monitor> [--name N] [--queue Q] [--update] [-o k=v]...
```

- `--queue` is the queue the instance's events go to. Omitted, or
  `default`, it is the default queue.
- The enabled file gains a `queue` field, written only for a named queue.
  An absent field is the default queue, so every enabled file written
  before this change means what it meant.
- The runner reads the instance's queue from its enabled file each time it
  queues an event, and queues the event there. A polling run and a
  streaming run alike pick up a move at their next event, so a move never
  waits for a run to end. A streaming run, such as the `file` built-in,
  can last until the box stops. The runner's own `monitor.failed`,
  `monitor.recovered` and `monitor.dropped` events go to the same queue, so
  a failure reaches the session that consumes the instance.
- A move does not restart a run. Two files of one instance that differ
  only in `queue` run it the same way (`Instance.sameRun` compares path,
  workdir and options, and not the queue). Restarting a streaming run
  would make a `tail` replay or skip lines, and a queue move changes where
  events go, not what the monitor watches.
- The pending cap and keyed replacement stay per instance. An instance is on
  one queue at a time, so they count within that queue.
- `enable` of the same monitor and options under an existing name, but on
  another queue, is refused without `--update`, as other options are.
- `enable --update --queue Q` moves the instance to `Q`, keeping its ID and
  state. Events it already queued stay in the old queue. An event the
  runner was queuing as the file changed may still land there too, because
  it read the old queue just before. So `enable` prints the `pop` command
  that takes them (`pop --queue <old> --name <instance>`) and no count,
  since a count printed at that moment could already be short by one.
- `enable --update` without `--queue` keeps the instance's queue. The
  options given replace the old ones whole (375 §2), but the queue is not an
  option. It says which session consumes the instance, and a session that
  widens a shared instance must not move that instance away from its
  consumer.

### 4. `emit` names its queue the same way

`discobox-monitor emit --queue Q ...` queues to `Q`; without it, to the
default queue. `emit --name` stays a label for the event and is not looked
up among the enabled instances, so an `emit --name` that matches an
instance on another queue still goes to the default queue unless `--queue`
says otherwise.

### 5. A pop reads one queue: the one it names, or the default

```
discobox-monitor pop  [--queue Q] [--wait[=DUR]] [--follow] [--name N] [--max N] [--json]
discobox-monitor peek [--queue Q] [--name N] [--max N] [--json]
```

- `pop`, `peek` and their `--wait` and `--follow` read the queue `--queue`
  names, or the default queue without it. `--name` narrows within that
  queue.
- A pop with no queue named never reads a named queue. Two sessions, each
  popping its own queue, take disjoint events. This is the issue's
  requirement of no overlap, and a pop with no queue named in a box with no
  named queues behaves exactly as today.
- `pop --name N` without `--queue`, when `N` is enabled on a named queue, is
  refused, naming that queue. Without the refusal the pop would wait on the
  default queue for events that never arrive there.
- `pop --queue Q`, when no enabled instance uses `Q` and `Q` has no events,
  prints one line saying so on stderr and waits anyway. A queue that only
  `emit` writes to is normal, and a pop may start before the enable that
  feeds it, so the line is a warning against a mistyped name and not a
  refusal.
- `--queue` takes one name. There is no pop of every queue.

### 6. A named queue's ids carry its name, so `read` stays box-wide

An event in the default queue keeps its id, `e17`. An event in a named queue
is `<queue>/e<N>`, for example `chat/e3`. The file in the queue's
directories is still `e<N>.json`, and `<N>` comes from that queue's own
files and `.seq` as today.

The `id` stored in an event's file stays queue-local, `e3`. File names and
the id sequence are built from it (`Queue.path`, `highestID`), and an event
file does not move between queues. The CLI adds the queue's name when it
prints an id or writes a `--json` line, and strips it when `read` is given
one.

`read <id>` takes either form and needs no `--queue`. The id says which
queue's `pending/` and `read/` to look in. Ids are unique in the box without
a shared allocator, because each queue's numbers are its own and the prefix
tells two queues' `e3` apart. `pop`'s headers, its `--json` lines and the
`read` hint it prints all carry the full id, so an agent types back what it
was shown.

### 7. `status` shows each instance's queue

`status` gains a `QUEUE` column, `default` for the default queue, and its
`--json` rows gain a `queue` field. An instance's `PENDING` counts its events
in its own queue. The closing line counts pending events per queue that has
any: `5 events pending: default 3, chat 2`. A box with only the default queue
prints `3 events pending`, as today.

### 8. The skill teaches one queue per session

The `discobox-monitor` skill keeps one pop with no queue named as the way to
watch in a box with one session. For a box with more than one session that
each want their own events, it teaches enabling each session's instances
with `--queue <session's job>` and running that session's Monitor tool on
`pop --follow --queue <session's job>`. It keeps telling a session to run
only one pop per queue.

## Alternatives rejected

- **A queue field on each event, in the one `pending/` directory, filtered
  at pop.** It keeps one id sequence and needs no new directories, but
  `Queue.list` reads and parses every pending file, and `Wait` lists again
  on every fsnotify change in `pending/`. A chat session's waiting pop would
  wake on every loop event and parse every loop event pending, up to the
  per-instance cap for each of the loop's instances, to find none of its
  own. A directory per queue isolates the wakes and the reads for nothing
  more than a path.
- **Every queue under `events/<queue>/`, the default one moved to
  `events/default/`.** One layout for every queue, but every box with events
  pending would need its `pending/` and `read/` moved on upgrade. Readers and
  writers at the old and new versions would disagree during that move, and
  `read <id>` of an event popped before it would miss. A queue named
  `pending` or `read` would also collide with today's directories. Keeping
  the default queue where it is needs no migration.
- **A pop with no queue named reads every queue.** It is the closest to
  today for a pop, but the loop's pop would go on taking the chat session's
  events, which is the bug the issue reports.
- **Letting `pop --name` take a list of instances.** It would fix the
  manager's loop without queues, but routing would stay with each consumer:
  the loop would have to restate its list on every enable, `emit` events and
  runner events would need their instance names known in advance, and any
  pop with no name, from either session, would still take everything. A
  queue is decided once, by whoever enables the instance.
- **A queue per harness session, chosen automatically.** A relaunched
  session gets a new identity, so its instances' events would go to a queue
  no one pops. 073 §5 made instances belong to the box so that a relaunch
  keeps them, and an automatic per-session queue would undo that.
- **An environment variable naming a session's default queue.** One shell
  with it set and another without would make `enable` and `pop` disagree
  with nothing on the command line to show it. A named queue is always on
  the command line.
- **Ids from one box-wide sequence across queues.** `read <id>` would need no
  prefix, but taking an id by linking works only within one directory. A
  sequence shared across queues needs a lock or a separate allocation
  directory that every writer touches, which §6's lock-free claim was built
  to avoid. The queue prefix gives unique ids without either.

## Consequences

- Two sessions in one box each pop their own events, with no overlap and no
  lost events. The manager's chat session can use the `file` built-in on its
  own queue instead of re-arming `tail -F` every 30 minutes.
- A box that names no queue sees no change: same directories, same ids, same
  output, except that `status` shows a `QUEUE` column.
- An enabled file written before this change stays valid, and one written
  after it carries `queue` only for a named queue.
- An event id may now contain a `/`. A consumer that parses ids as `e<N>`
  breaks only once it uses a named queue.
- A pop that names a queue nothing writes to waits forever. The stderr
  warning in §5 is the only guard.
- discobox-ai/discobox#1526's acknowledged delivery, consumer liveness and
  dead-letter would apply per queue. A lease, a liveness alert or a parked
  event belongs to one queue, and `status` would report them per queue.
  This ADR settles none of them.
