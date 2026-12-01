# 26-12-01-322 — A box may be forked from a stopped box, and its harness continues that conversation

- **Status**: Proposed (would extend [0123](0123-a-discobox-is-exported-as-its-spec-and-its-durable-tree.md)
  §1's copy to a same-pool fork, and add a third launch to
  [0086](0086-a-harness-image-extends-the-base-and-its-manifest-is-override-only.md)
  §§3–4's `discobox-harness-run [--resume]` convention)
- **Date**: 2026-12-01
- **Issue**: [#1836](https://github.com/discobox-ai/discobox/issues/1836)
- **Relates to**: [0123](0123-a-discobox-is-exported-as-its-spec-and-its-durable-tree.md),
  what a copy carries and why;
  [0129](0129-the-sandbox-agent-reads-the-tree-an-export-carries.md),
  who reads that tree;
  [26-10-09-106](26-10-09-106-disco-vm-is-a-pool-runtime-and-the-server-runs-its-machines.md),
  which defers a machine sandbox's export;
  [0094](0094-the-pool-cache-is-partitioned-by-the-sandbox-users-uid.md),
  the per-source data a fork already shares;
  #1665 (proposed 26-11-23-564), a pool's warm image, which drops the agent's
  state by design; #1682, a resume that drops its prompt.

## Context

A box's agent pays an orientation before its first change: it reads the
project's `CLAUDE.md`/`AGENTS.md`, the docs they point to, and the code its
task touches. #1836's reporter, on a Claude Code subscription, ran two boxes in
parallel and spent their five-hour window in three: each box paid the same
orientation. They ask to prime one box and start others from its session
(`discobox run --from-session <box>`).

At `cb96c124d`:

- **Sequential tasks are covered.** A box keeps its conversation across stops
  and server restarts, so the next task can go to the same box
  (`discobox send`, `cli/internal/cli/terminal_drive.go`), after
  `discobox push` for a newer main. Parallel boxes have no equivalent: each new
  one starts cold.
- **A launcher resumes only its own box's conversation.** The runtime types
  `discobox-harness-run '<prompt>'` on a box's first start and
  `discobox-harness-run --resume '<prompt>'` on every later one, chosen by a
  durable marker in the sandbox agent's store (`AgentState`,
  `sandbox-agent/DESIGN.md`). A resume replaces the prompt with the CLI's own
  continue flag (0086 §4): `claude --continue`
  (`harness/claude-code/launch.sh`, which checks for a `.jsonl` under
  `~/.claude/projects/<cwd slug>` first), `codex resume --last`, and
  `--continue` for copilot, opencode, omp and pi. No launch continues a
  conversation *and* sends it a new message.
- **Every harness keeps its sessions differently**, all under the sandbox
  user's home: Claude Code by working directory, Codex as rollouts under
  `$CODEX_HOME/sessions`, opencode and omp in databases.
- **A box can already be copied whole.** `discobox admin box export` writes
  0123 §1's spec and durable tree: the home, the workspace with its git
  history, push-delivered origins, and the agent's own state. Import is the
  ordinary create against a restored tree, and `transfer --keep` composes the
  two into a copy. But it streams through the client, needs a second server
  (`--to`), and restores the launch marker, so the copy resumes its old
  conversation and has no way to be given a new task.
- **Export is refused on a machine pool** (`refuseMachinePool`,
  `server/internal/resources/sandboxes/DESIGN.md`), deferred by
  26-10-09-106 until disco-vm can read a stopped instance's disk.
- **What boxes on one source already share** is the source's per-source data
  on the pool (`/.discobox/data-per-source/<slug>`). Claude Code's
  auto-memory lives there (`launch.sh`), per uid, so every box on a source
  already sees what earlier boxes wrote to memory. That is not their context.

## Decision

### 1. A fork is a copy of a stopped box, not of a harness session

`discobox run --fork BOX ['<prompt>']` creates a new box from BOX's durable
tree as 0123 §1 defines it: its home, its workspace, its origins and its
agent's state, under a new ID and name, on BOX's spec. The fork's harness then
continues BOX's latest conversation as a new session, with the prompt as its
next message (§5).

The copy is of the tree, not of a harness's session files, so Discobox learns
nothing about where any harness keeps its sessions. What makes a fork work for
a harness is a launch it declares (§5), never a path Discobox knows.

### 2. The fork stays in BOX's project, on BOX's pool, on BOX's harness

- **Project**: a fork is created in BOX's project. Forking into another
  project is refused. A transcript holds what the agent read, including tool
  output; it is that project's data.
- **Pool**: the pool agent copies BOX's tree to the fork's, on the pool. The
  bytes never reach the server or a client, so the control plane carries no
  transcript, as it does not today. A fork on another pool is refused.
- **Harness**: the fork runs BOX's harness config, re-pinned to its current
  bundle as an import is (0123 §1). Naming another harness is refused: another
  CLI cannot read the conversation.
- **Who may fork**: whoever may both export BOX and create a box in its
  project. A fork reads everything an export does.

### 3. BOX must be stopped

A fork of a running box is refused, as an export is (0123 §2), for the same
reason: a live copy can catch a session file, a SQLite database or a git index
part way through. A frozen box counts as running. `--stop` stops BOX first and
leaves it stopped.

The intended use is a primer box: one whose agent was asked to read the
project and stop, which then stays stopped and is forked once per task.

### 4. The fork starts on BOX's tree as it stands

The forked conversation describes BOX's workspace, so the fork gets that
workspace: BOX's checkout, its HEAD, and any uncommitted change in it. Context
and tree agree by construction. `discobox run --fork` prints the commit the
fork starts on.

Nothing moves the fork onto a newer main. A person who wants that runs
`discobox push` against the fork, and its agent is not told; that is also
what happens when a person pushes to any box today. To prime on a newer main,
push to the primer and have it read again.

### 5. A third launch: continue as a new session, and send the prompt

The convention gains a launch mode beside the first start and the resume:

```
discobox-harness-run --fork '<prompt>'
```

It continues the box's latest conversation **as a new session** where the CLI
can fork one, else as itself, and sends the prompt as the next message. For
Claude Code that is `claude --continue --fork-session '<prompt>'`. A box's
own copy of the session is already private, so a fork-session is about the
session ID alone: two boxes then report different IDs over their hooks.

A harness declares that its launcher implements `--fork` in its manifest, as
a platform declares what it has (`harness/DESIGN.md`, ADR 0145 §3). A fork of
a box whose harness declares none is refused before anything is copied, and
says the harness cannot continue a conversation in a new box. Claude Code
declares it when this lands. Each other harness declares it once its CLI is
shown to continue and take a prompt in one launch.

As Claude Code's resume does today, a `--fork` launch that finds no
conversation starts a fresh session with the prompt. So a fork of a box that
never ran its harness is a new box on a copied tree, not a failure.

The fork's marker records that its first launch is a fork launch. Every later
start is an ordinary `--resume`, of the fork's own conversation.

### 6. What the fork does not inherit from BOX's home

The copy is BOX's tree less what names BOX itself:

- **Its identity**: `~/.discobox/meta.json` (name, description, tags). The
  fork starts with none, and takes the name `run` gives it.
- **Its wakes and notes**: `~/.discobox/wake` and its `.next/` and `.done/`.
  A fork does not wake on BOX's schedule.
- **Its launch marker**, replaced as §5 says.
- **Its credentials and config**: rewritten for the fork by the create, as
  an import's are (0123 §1). A credential file in the home is re-delivered
  with the fork's own sentinels, never kept as BOX's.

Server-side records of BOX (its terminals' logs, its events, its audit) are
BOX's and are not copied.

### 7. Docker pools first; a machine pool is refused until it can copy a stopped disk

A fork is the tree copy 0123 defines, and a machine pool cannot yet read a
stopped instance's disk (26-10-09-106, Deferred). A fork of a box on a
machine pool is refused, as its export is. Revisited when a machine driver
can copy a stopped box's disks: the machine snapshot build
(26-11-03-986) already commits a shut-down VM, which is the likely place to
start.

### 8. What a fork saves, stated before it is built

A fork does not make a box's context free. Its first turn sends BOX's whole
conversation as input, as any resume does. What it saves is the orientation
itself:

- **The tool round trips.** An orientation of *k* turns re-sends a context
  that grows to *C* on each turn, about *k·C/2* input in all, most of it
  cache reads, plus the tool output and the agent's own output on each turn.
  A fork reads *C* once.
- **The output tokens and the wall-clock time** of those turns.
- **Cache warmth is a bonus, not the saving.** Forks started within the
  provider's cache lifetime of each other share a prefix and may read it
  from cache. One started later pays *C* as a cache write once.

Two costs come with it: *C* is carried into every turn of every fork for the
rest of its conversation, until the CLI compacts it, and BOX's whole
conversation is carried, not only the orientation. So the primer should be
short-lived: read, then stop. A person can compact it before stopping, to
fork a summary rather than a transcript.

How a subscription plan counts cache reads against its limit is the
provider's and is not published in a form we can compute from. So
implementation measures it: one real orientation (Claude Code, this
repository, a task that reads its `CLAUDE.md` and the code it names), started
cold and forked from a primer. The usage each reports goes in the
implementing PR. If a fork's first task does not use materially less than a
cold start's, the feature stops there and the PR says so.

## Rejected alternatives

- **Copy only the harness's session store** (Claude Code's
  `~/.claude/projects/<slug>/<id>.jsonl`, launched with `--resume <id>`), as
  #1836 sketches. Discobox would hold each harness's session layout, and
  each CLI change to it would break the fork. The session would describe a
  tree the new box may not have: a primer's reads of files changed since, or
  its uncommitted edits. And some harnesses keep sessions in a database
  shared with their credentials. The whole tree costs one copy and knows
  none of this.
- **Fork a running box from a live snapshot.** It would spare stopping the
  primer, and copy a session file, database or git index mid-write: the torn
  copy 0123 §2 refuses an export over.
- **Type the prompt into the fork's terminal after a plain resume**
  (`discobox send` once the harness is up). The runtime cannot tell when a
  TUI is ready to take input, and a prompt typed too early is lost or lands
  in the shell. The launcher passing it as an argument is the convention
  already used for the first start.
- **Carry the fork through the server**, so it may cross pools or projects.
  The control plane would carry transcript bytes for the first time, and a
  cross-project fork moves one project's data into another. Neither is
  needed for the case asked for. Revisited if forking onto another pool of
  the same project is asked for.
- **Move the fork onto main as it is made.** Its conversation would describe
  a tree it does not have, which is the mismatch a fork exists to avoid.
- **Point people at `admin box transfer --keep`.** It needs a second server,
  streams through the client, and its copy resumes the old conversation
  with no new prompt. It is the machinery to reuse, not the feature.
- **A project brief Discobox keeps** (#1836's proposal 2). The repository's
  own `CLAUDE.md`/`AGENTS.md` is that brief already, and a brief regenerated
  by a model when main moves is a separate feature. Split from this issue.
- **A pool's warm image** (#1665). It warms the repository's default branch
  and drops the agent's state by design, so it saves installs, not context.
  The two are complementary.

## Consequences

- Parallel boxes can share one orientation, on Claude Code first and on the
  other harnesses as each declares `--fork`.
- A fork costs a copy of BOX's home and workspace on the pool, the same order
  as a new box's clone plus BOX's home. Many forks of one primer multiply
  it.
- A fork's first turn carries BOX's conversation; a long primer makes every
  fork's turns costlier. The CLI help says to keep the primer short.
- A fork is refused on a machine pool until 26-10-09-106's export deferral is
  revisited.
- The launch convention has three modes, and a harness that declares `--fork`
  implements all three in its launcher.

## Open, for implementation

- **The flag and the console.** `--fork BOX` on `run` is proposed; whether
  the console offers "fork" on a stopped box, and whether the box row records
  what it was forked from for `ls` to show.
- **How the pool agent copies the tree**: a full copy, or reflinks where the
  pool's filesystem has them. Behaviour is the same either way.
- **Claude Code's command.** `claude --continue --fork-session '<prompt>'`
  is to be confirmed against the pinned CLI, including that it starts the
  interactive TUI with the prompt sent, and how it picks the latest
  conversation for the workspace's directory.
- **Which other harnesses declare `--fork`**, each by its CLI's own
  continue-with-prompt and fork support. Until one does, a fork on it is
  refused, never degraded to a fresh start.
- **The manifest field's name** for the declaration.
- **The permission** a fork is checked against, given §2's rule: export of
  BOX plus create in its project.
