# 26-12-12-338 — A terminal comes back through rex's restore, and `--resume` covers a harness that reports nothing

- **Status**: Accepted. It supersedes these parts of
  [26-12-08-817](26-12-08-817-rex-server-runs-every-terminal-and-exec-in-a-box-and-the-sandbox-agent-keeps-its-api-over-it.md):
  that every exec with a TTY runs on rex (Decision, §6, and the part of §11's
  phase 7 that needs it), for a terminal whose user or groups are not rex's;
  rex running as root with restore off and its socket closed to everyone but
  the agent (§2); revive as the only way a terminal comes back, and that no
  process starts outside a scope (§3); a launch socket only root can open
  (§4.1); adoption before the program starts, so that nothing escapes it
  (§4.2); the launcher as the program's parent and holder of its transcript,
  signals and exit (§4, and the rows of §5 and §7 that rest on it); and the
  rejection of "Adopt the block's process into a scope after it starts", of
  "rex-server as the run user" and of "rex's own restore". It narrows §4.5 and
  §9: the run user can reach rex's socket without passing the route's filter,
  and input written there is not in the transcript. It amends
  [26-12-01-895](26-12-01-895-the-primary-runner-reports-the-harness-ending-as-its-status.md)
  §1, since every harness terminal now runs under the runner and a run rex
  resumes from a report has none;
  [26-12-01-209](26-12-01-209-a-harness-reads-its-prompt-from-a-file-the-agent-writes.md)
  §2, since the runtime types the runner and hands it the harness's command,
  overrides included, in its environment;
  [26-11-05-719](26-11-05-719-a-repository-can-run-an-interactive-tour-before-its-primary-harness.md)
  in how the commands reach the runner; and
  [0038](0038-terminal-identity-is-the-exec-id-terminals-revive-in-place.md),
  since rex's restore brings a terminal back before revive does.
- **Date**: 2026-12-12

  Accepted by merging #2436, 2026-12-16
- **Issue**: [#2079](https://github.com/discobox-ai/discobox/issues/2079)
- **Relates to**:
  [0027](0027-harness-terminals-run-as-a-shells-typed-in-job.md), the harness
  as a shell's typed-in job;
  [26-10-24-650](26-10-24-650-a-stopped-sandbox-can-change-its-harness.md),
  a stopped box changes harness;
  [26-10-27-840](26-10-27-840-a-binding-may-hand-over-the-raw-value-held-in-memory-and-watched-for-at-the-proxy.md),
  raw secrets, which the hook exports and rex must never write to disk;
  [26-12-01-209](26-12-01-209-a-harness-reads-its-prompt-from-a-file-the-agent-writes.md),
  `discobox-harness-run --resume`;
  [26-10-08-127](26-10-08-127-a-sandboxs-bootstrap-is-static-and-the-intake-carries-the-rest.md),
  the runtime config every first launch waits for;
  [26-12-12-200](https://github.com/discobox-ai/discobox/pull/2456), the box's
  memory cap and the slice that serves its terminals. It was written against an
  earlier draft of this ADR with two rex units, and what it says of
  `discobox-rex-user.service` holds for the one unit here.

## Context

A terminal that is started again today runs a new login shell, and the agent
types the harness's relaunch command, `discobox-harness-run --resume`. Each
launcher turns that into its CLI's "most recent session".

The owner decided on #2079 (2026-12-11 and 2026-12-12) that rex's restart
brings terminals back, that a harness which never reports how to resume it
falls back to `--resume`, and that a terminal may therefore be running after a
server restart without anyone starting it. The owner also suggested that each
harness's config carry rex's restart config, after rex's
[Session Restore](https://www.superlogical.com/rex/docs/features/session-restore)
page.

rex resumes a program in two ways, each only when a rule in its `init.lua`
allows it
([Resume Rules](https://www.superlogical.com/rex/docs/customize/resume-rules)).
A program **reports** its own resume command over OSC 7577, the
[Program Resume Protocol](https://www.superlogical.com/rex/docs/build/program-resume).
Or a rule with `detect = true` names a command line, and rex restarts the
terminal's foreground program that matches it, with the rule's `run` command if
it has one. rex ships trust rules for Claude Code, Codex, Pi and others.

What follows was observed on rex 1.0.1 (API revision 31) with stand-in
programs and shell scripts:

- **A root server resumes nothing**, reported or detected. It sets no
  `OSC7577_TOKEN`. Its blocks come back as plain shells.
- **A program under a parent that is not a shell is not trusted** (reason
  `wrapped`). `rex-launch` is such a parent, and so is `discobox-primary-run`.
  A shell script as the parent is trusted. A launcher that `exec`s the login
  shell is trusted.
- **A restored block keeps its block ID, its saved directory and its `env`
  option.** It does not keep its command: rex logs `not replaying creation
  options on restore` and starts the account's login shell. It ignores the
  server's `$SHELL`. `rex-launch` therefore never runs again.
- **A restored session keeps its session ID,** after `rex server stop`,
  `SIGTERM` and `SIGKILL`.
- **A block with no trusted record comes back as a plain shell** at a prompt.
  This held after `rex server stop`, `SIGTERM` and `SIGKILL`.
- **rex starts a resumed program only after the shell has read its profile,**
  and the program gets the variables the profile exports.
- **Detection looks at the process the shell started**, not at its
  descendants. A rule naming a shell script matches while the script stays the
  parent, whatever arguments the CLI under it has. After the script `exec`s the
  CLI, only the CLI's command line matches.
- **A detect record on a parent beats the report of its child.** A report
  beats detection of the same process.
- **A detected program that the user quit leaves no record.** The `run`
  command is detected again after a restart, if the rule matches it.
- **A reported program that does not report again is not resumed a second
  time.**
- **rex exposes no saved record after a restart.** A record appears in
  `program_resume_records` only when a program reports or is detected.
- **rex writes the `env` option to disk** in its snapshot. Variables that a
  launcher adds before it `exec`s the shell, and variables the profile
  exports, were not found in its state directory.
- **rex's hook makes Claude Code report and not Codex.** A stand-in `claude`
  running the hook that `rex skill setup` installs got a trusted record, and
  the same for `codex` got none. rex's Session Restore page says nothing
  reports yet for Codex, OpenCode, Copilot CLI or Crush. rex's Pi rule keeps
  no flags.

## Decision

**rex's restore brings a box's harness terminals back. Each harness declares
how rex restarts it. A harness that does not report gets a detect rule that
runs `discobox-harness-run --resume`. A harness that reports is resumed from
its report. Any harness for which rex recorded nothing is started again with
`--resume`, as revive does today.**

### 1. rex runs as the run user, and the agent starts it

A new unit, `discobox-rex-user.service`, runs `rex server` as the box's run
user. It is the only rex unit, and restore is on except in the boxes named at
the end of this section. The `rex` feature installs it and enables, starts and
restarts nothing. It no longer installs `discobox-rex.service`, the root unit
of 26-12-08-817, and disables one an earlier version enabled. The agent starts
the unit once the box is ready for a terminal. That means everything
a terminal start waits for today has happened: this boot's first runtime-config
document is applied (26-10-08-127 §6), its managed skills are installed, and
the sources are delivered. Features and files are provisioned too, the
harness's hooks and files are installed again, and the primary's prompt file is
written. "The unit" below is `discobox-rex-user.service`.
Nothing is restored into a box that is half provisioned, and the agent is
always there to be asked.

The unit restarts rex whenever it exits, a `rex server stop` from inside the
box included (`Restart=always`), and the restored terminals are taken back the
same way (§3). It runs in `discobox-terminals.slice`, outside the box's memory
cap, and keeps the default `oom_score_adj`, as 26-12-12-200 §6 requires. Every
run's scope is under `system.slice`, inside the cap, and never names another
slice.

The socket stays private to the run user and root. Every block in that rex runs
as the run user, so the socket gives nobody a user they did not have. An account
the box made has passwordless sudo besides. What changes is that the root agent
now hears from processes that run as the run user. It takes a caller's PID from
`SO_PEERCRED` and checks it against `/proc` itself, never from what the caller
or rex says, and it signals only processes it has confirmed are in the run's
scope. It also means the agent no longer
owns everything in rex. The agent stores the ID of the session it created and
takes up that one only, never the first session rex lists. It neither attaches
to nor opens terminals in another. No person's code is to run in rex's group,
which is outside the cap. So the agent kills the process tree of every block it
did not open, in any session, and closes the block, as soon as it sees it. A
restored block that a window still holds is not one of those. What rex reports
is only a lookup. The agent reads the tree from `/proc`, and it signals a
process only when `/proc` shows it in rex's cgroup at the moment it signals,
by a handle that cannot name a process that reused the PID. If its session is
gone, it creates one, and
the runs it held are `lost` and revived. A root rex left running across an
upgrade (§7) is reachable by root only, and the agent takes the session it finds
there, as today.

The agent keeps the session ID in its database, and there too, for each exec's
latest run: the block ID; the rex instance it runs in (§3); whether it exited,
failed or was stopped; the user and groups it started with; what rex last held
for it; and whether its runner, where
it has one, started the harness (§5). The runtime records under `/run` are
cleared at boot.

Before it starts the unit, the agent writes its user, groups and restore
setting in a drop-in under `/run/systemd/system`, which only root can write, so
the restarts systemd does itself use them too. systemd resolves the user's
supplementary groups at every start. A terminal runs on rex only when its
exec's user ID, group ID and groups are those. Any other runs on `exec-shim`, which applies them at
each launch as today: another user, a request that names its own groups, or a
group added by a reprovision while the box runs. A running rex picks a new group up at its next start.

A box whose run user is root, or has a login shell with no startup hook (§3),
runs the same unit with restore off,
and revives its terminals.

### 2. The launcher becomes the shell, and a keeper holds the transcript

`rex-launch` keeps its handshake, its adoption into the run's scope and its
single-use launch spec. It then `exec`s the program in place of running it as
a child. It resolves the program first and reports one that cannot run (exit
126 or 127), and reports a failed `exec`. The launch socket, root only today,
admits the run
user for three callers: the launcher, whose pid is the process of the block the
launch names; the helper of a restored shell's hook (§3); and a runner reporting
that it started its harness (§5), only from a process in that run's scope.

The launcher's other duties move to a **keeper**: one root process per run, in
a unit of its own in `discobox-terminals.slice`, started by the agent before it
releases the launcher. The
keeper does what the launcher does today from outside the program:

- holds the run's rex data connection on a client of its own, writes the
  transcript and reports output times;
- reports the line editor ready, from the terminal modes of the run's pty;
- records the exit from rex in the run's runtime record, and asks whether rex
  still answers, so that a rex stop reads as `lost` and not as `exited`.

The keeper outlives an agent restart. The agent signals the terminal's
processes itself. The block's `env` option carries `DISCOBOX_EXEC_ID` and
nothing else.

### 3. A restored shell is taken back before anything runs in it

**Only a new instance of rex is restored.** An instance is one start of the
unit, known by its `InvocationID`. A lost connection holds starts, but only a
new instance opens a window or kills what is left in rex's cgroup. The sweep of
blocks no run claims runs on every connection, as today, and a run claims its
block by block ID. On a new instance it runs only after the list the window
opens from. From the moment a run on a restoring rex is recorded `lost`,
neither the sweep nor the run's retirement closes its block while a restore may
still bring it back. That ends when the instance the run ran in answers the
agent, since no restore is coming then. On a new instance it ends when that list
shows the block is not expected, the window's bound passes, or its takeover is
confirmed or fails. The agent keeps, under `/run`, the instance it last finished
a hold for, so at a box's start there is none. When the agent starts, and each
time it connects to rex, it compares the instance with the one it kept, before
it launches anything on it.

**Everything waits for the list.** From the box's start, or from the moment the
agent loses its connection to rex, until the hold is released below, the agent
holds revive, attach, start and every new launch on rex, so nothing starts a
terminal before rex has restored it. It keeps a hook's call waiting until it has
the list of its session's blocks.

An instance is lost when its connection ends, or when it leaves a call
unanswered for 30 seconds. The agent calls it regularly, so a rex that hangs is
noticed. It is reached again only when it answers.

The wait for that list is bounded, at 60 seconds, a number the implementation
may tune, as are the other times here.

- If the kept instance is lost, and in 60 seconds it is not reached again and no
  new instance has listed its blocks, the agent kills the unit's processes
  without waiting for them to stop, starts it, and keeps rex's saved state, so
  the new instance is restored from it.
- If the first new instance of a hold starts, and in 60 seconds no instance has
  listed its blocks, the agent stops the unit, discards rex's saved state so the
  next start does not repeat the wait, puts the terminals on `exec-shim`, and
  refuses any later call. A later instance within the hold does not reset the
  time, so a rex that crashes on every restore cannot extend the hold.

A connection that comes back to the instance the agent kept releases the hold at
once. No window opens and nothing is killed.

An agent that restarts during a hold finds the instance unfinished and holds
again. A run it had already taken back records the current instance, so it is
running, its block is claimed, and it is not expected. A takeover the agent
never saw confirmed is a failed takeover (below).

A box that will not start a restoring rex has no hold: its readiness failed,
its `rex` feature failed or is off, it is one whose rex has restore off (§1), or
it still runs the root rex of before an upgrade (§7).
The agent releases the hold as soon as it knows, and attach, start and revive
behave as today, the readiness error included.

**A restored block waits for its shell.** When the new instance reports ready,
the agent lists those blocks.
A block is **expected** when all of these hold:

- its ID is the block ID on the latest run of an exec;
- that run was running when its instance went away: it belongs to an earlier
  instance or an earlier boot, and it did not exit, fail or get stopped. Whether
  its end is recorded as `lost`, for any reason, or not yet at all makes no
  difference, and the agent records it as `lost` before it lists;
- it is a harness terminal that revive would relaunch;
- the user and groups that run started with are the new instance's, so a
  restore adds no group the run did not have;
- rex held a trusted record for that run, whether or not it has since cleared
  it (§5);
- it had no runner, or its runner started the harness (§5);
- it is not a primary that would be resumed from a report past a source's
  pre-harness gate (26-11-05-719). That one is revived, so the gate runs.

An expected block counts as claimed until its window closes, so the sweep
leaves it. Every other unclaimed block is closed as today.

**The old run is retired at once, all but its block.** Before the agent adopts
the shell, it stops the old run's scope and keeper and drops its live state, so
that no event for the block reaches the old run. It cancels a close already
pending for the block. Nothing about an earlier run may close a block that the
exec's latest run holds, and the new generation claims the block by the block ID
on its run, because the block's label still names the old one.

**The window is bounded.** It opens when the list returns. It closes for a block
when its shell has called in, or for every block after 30 seconds, a number the
implementation may tune. At the bound the agent closes every expected block
that has not called in, gives their processes 5 seconds, and refuses any later
call.

**The hold is released last.** Once every window has closed and every shell that
called in has confirmed or failed (below), the agent kills every process left in
rex's cgroup except the rex server. That also ends a `setsid` child that
`block.close` leaves behind. Every launched or taken-back terminal has left that
cgroup for its scope by then. Only after the kill does the agent release the
hold, and record the instance as finished.

**What "revived" means here.** A terminal with no expected block, because rex
listed none for it or the agent closed it, is treated as a terminal is today
after a box start: the primary is relaunched as soon as the hold is released,
and any other harness terminal at its next attach or start. An attach or a start
made during the hold waits for it, then acts on the running or revived terminal.
A stop or a delete closes the block at once.

**The hook.** The box installs a hook for each shell rex can restore into, as
the first thing that shell runs from any system startup file, so no other
startup file starts a process before the shell is in its scope. The hook acts
only in a shell that has `DISCOBOX_EXEC_ID` and is still in rex's cgroup, so a
nested login shell skips it. It asks the agent over the launch socket and
blocks until the agent answers. rex runs its resume command only after that.

The hook asks through a helper process. The agent takes the shell back when the
helper's parent is the process rex reports for an expected block, that process
is in rex's cgroup, and the block is not yet taken back. `DISCOBOX_EXEC_ID`
and a block's label only say which exec to look up: any run-user rex client
can set them.

It then adopts the shell and the helper into the scope of a new generation of
the exec (0038), starts the keeper, and returns the environment revive would
give it, `DISCOBOX_WAKE` included, and the exec's secrets. It waits for raw
secret values as a relaunch does before it answers. The hook exports them, runs
the preparation the harness declares (§4), and confirms to the agent that both
succeeded.

**A takeover can fail.** The agent records the new generation as started only
when the hook confirms, and then acknowledges the confirmation. The hook returns
to its shell, where rex types its resume command, only on that acknowledgement,
and ends the shell otherwise, with an exit status of its own that the keeper
records as a failed takeover, even where the agent had recorded the start. If the preparation fails, or no confirmation arrives
within 60 seconds, a number the implementation may tune, the agent closes the
block, records a failed start and revives the terminal through the launcher,
which shows the error as a launch does today. A failed takeover is never
recorded as the harness exiting, so the box does not power off on it, and rex's
resume command does not run.

Otherwise, or when it cannot reach the agent, the hook ends the shell, and the
agent closes the block. A harness terminal is then left to revive. Plain
shells, tool sessions and other TTY execs are not brought back, as today. The
agent also closes the block of every run that ends, is stopped or is deleted,
except a block that the exec's latest run holds and whose window is open, or a
lost run's block that a restore may still bring back (above).

### 4. The harness declares how it is restarted

A harness's image or bundle declares, never a file the box can write or save
back:

- whether its CLI reports;
- a preparation command, run in a restored shell before rex's command. It is
  every step the harness's launcher takes before it starts the CLI that a
  resume skipping the launcher would otherwise lose. It is safe to run again,
  and the launcher runs the same command, so there is one copy;
- rex rules of its own, in Lua, where rex's built-in trust rules do not cover
  its report.

The box writes the rules to the config the unit passes to rex, before the agent
starts it.

Every harness terminal runs under one shell runner, `discobox-primary-run`
made a shell script and used for every harness terminal. The primary's runs the
source's gate and the ending report, each through the agent binary. The
command and relaunch command, a manifest's overrides included, reach the
runner in its environment, so its command line is the same in every box. The
harness runs as its child. The script keeps `SIGINT`, `SIGQUIT`, `SIGTERM` and
`SIGHUP` from ending it, as 26-12-01-895 requires, with handlers that do
nothing and never with `trap ''`, which the harness would inherit.

**A harness that does not report** needs no rule of its own. Discobox writes
one detect rule that names the runner, with `run` set to the runner with
`--resume`, and lists `--resume` so the restarted runner is detected again. rex
restarts the harness through its runner and launcher, and leaves a shell where
the user had quit it.

**A harness that reports** gets no detect rule on the runner, which would take
the place of its report.

### 5. A terminal rex recorded nothing for is revived

For every harness terminal, the agent follows `program_resume_changed` for the
run's block, and reads `program_resume_records` again when it takes a run up
after its own restart. It stores on the run record what rex last held, from a
report or a detect rule:

| Stored state | After a restart |
| --- | --- |
| no trusted record ever, or a runner that never started its harness | the agent does not take the shell back, and revive starts the terminal with `--resume` |
| a trusted record | rex resumes it |
| cleared, because the program quit | the agent takes the shell back, and it stays a shell |

The runner tells the agent, through the agent binary, when it starts the
harness, and the agent stores it (§1). A runner that never did, as when the user
leaves a pre-harness gate without passing it, falls in the first row, even when
rex's record for the runner itself was cleared. Revive runs the gate again, as
26-11-05-719 requires. The test applies only to a run that had a runner: a run
rex resumed from a report, and a shell taken back after a quit, have none and go
by their record alone.

A new generation starts with no record, with one exception. A shell taken back
because its record was cleared keeps that state until a program in it reports or
is detected, so a harness the user quit stays quit across later restarts too.

So a harness's declaration decides only whether its runner gets a detect rule.
A CLI that was declared to report and does not, a rule rex rejects, and a
runner that detection misses all end in `--resume`.

The agent decides while the hook waits, so it types nothing into a restored
shell. Where rex declines a trusted record, for example because the program was
uninstalled, the terminal stays a shell and rex logs why. The restart after that
revives it with `--resume`.

A harness switch (26-10-24-650) drops what the old harness left: the agent
discards rex's saved state before it starts rex, and revives.

### 6. A restart saves records before programs exit

rex removes a record a few seconds after its program exits. At box shutdown,
every run's scope and keeper must stop after `discobox-rex-user.service`, so
their units are ordered `Before=` it.

### 7. Moving running boxes, and going back

- `discobox-rex-user.service` has a name of its own, and only the agent starts
  it. So no reload or exit on a running box turns a root rex into a run-user rex
  under an agent that does not expect one. It `Conflicts=` with
  `discobox-rex.service`, which a rolled-back feature starts.
- An upgrade never restarts a running rex. A new agent under a running box keeps
  the old rex and its launchers until the box starts again. Its runs are recorded as not restoring. If that rex goes away and systemd does
  not bring it back, the agent starts no unit before the next box start, and
  revives on `exec-shim`. The agent restarts the new unit only as §3 says.
- A run records, when it starts, whether its rex restores. At a box's next
  start the agent treats every run that does not as revived (§3), discards the
  root-owned state, and starts the unit (§1).
- Rolling the feature back on a running box costs every terminal rex holds: the
  older feature restarts `discobox-rex.service`, which stops the run-user rex,
  and those terminals are revived. A rolled-back box ignores the saved state.
  The `rex` feature's off switch still sends runs to the shim.

## What each harness gets

| Harness | Declared | After a restart |
| --- | --- | --- |
| Claude Code, with rex's hook (Q1) | reports | rex resumes the session by ID, after its preparation: the launcher's memory setting and `claude-code-capture init` |
| Codex | does not report | `--resume`. rex has a rule, but neither the CLI nor rex's hook produced a report. |
| Pi | does not report | `--resume`. Pi reports from releases after 1.6.1, but rex's rule drops `--approve`, and a resumed Pi would wait at its trust dialog. |
| OpenCode, GitHub Copilot CLI | does not report | `--resume`. rex has a rule, but the CLI reports nothing yet. |
| omp | does not report | `--resume`. It reports nothing, and rex has no rule for it. |

`--resume` continues the most recent session, not necessarily the one the
terminal was running. Pi moves to "reports" when a trust setting that does not
depend on its arguments exists.

## Alternatives rejected

- **Keep rex as root and wait for rex to support it.** rex has no setting that
  turns resume on for a root server. The owner chose to use what rex has.
- **rex as root with restore on.** It restores plain shells and resumes
  nothing.
- **A second, root rex server for other users' terminals, or dropping those
  terminals.** A second server splits a box's terminals across two sessions,
  and root's would still not resume. Dropping them takes away what a box has.
- **A second unit that keeps rex as root where restore is off.** Those boxes
  work on the one unit, and a second adds a path the agent has to handle for a
  run user that harnesses often refuse to run as.
- **rex started by systemd at boot.** It can restore before features, files
  and the harness's hooks are back, and before the agent can be asked.
- **Keep the launcher as the program's parent.** rex marks every report
  `wrapped`.
- **Name a launcher `bash` so rex takes it for a shell.** It depends on how rex
  recognizes shells, and the restore would still not run it.
- **Make the launcher the run user's login shell.** It changes what every
  login in the box runs, including ones Discobox did not start.
- **The hook alone, with no launcher.** One path for both starts, but a shell
  that skips its profile would start an exec with no scope.
- **Put the exec's environment in the block's `env` option.** rex would write
  secrets to disk.
- **The agent keeps the transcript.** An agent restart would leave a hole, as
  26-12-08-817 found.
- **The agent reads OSC 7577 and resumes on revive** (the closed
  [#2080](https://github.com/discobox-ai/discobox/pull/2080)). The owner wants
  rex to restart programs.
- **Type `--resume` into a restored shell that is idle.** It races rex's own
  resume, which starts at the first prompt, and it would restart a harness the
  user quit.
- **The agent's fallback for every harness, with no detect rules.** rex does
  it for a harness that never reports, at the prompt of the restored terminal,
  and the terminal keeps its block.
- **Take the declaration's word that a harness does not report.** Such a
  harness would stay a plain shell whenever rex recorded nothing for it.
- **Run the pre-harness gate from the hook.** rex runs its resume command
  whether or not the gate passed.
- **Run every terminal whose groups may change on rex anyway.** A terminal
  would start without a group its exec asked for.
- **A detect rule on the runner for every harness.** It would replace a
  harness's own report.
- **Detect rules on each CLI's command line.** A rule must list every flag, a
  prompt that starts with `-` stops the match, and under a runner rex does not
  look at the CLI at all.
- **The launcher reports a fallback command itself.** rex does not trust a
  report whose command is another program than the one that sent it.

## Decisions of the owner

The owner answered the three questions this ADR asked, on
[#2079](https://github.com/discobox-ai/discobox/issues/2079#issuecomment-7760720502)
(2026-12-16): "Accept all three recommendations. Ship rex's hook for Claude
Code, bring quit harnesses back as a shell, and accept that a resumed primary
sends no exit reports."

- **Q1. Claude Code gets rex's hook.** Discobox's managed settings for Claude
  Code carry the `SessionStart` command that `rex skill setup` writes, with its
  output discarded, and Claude Code is declared as reporting. The command prints
  text that tells the agent to use `rex` to open panes. A stand-in run with the
  output discarded still produced a trusted record. Discobox does not run
  `rex skill setup`: it writes the user's `settings.json`, which the harness
  saves back to every box, and installs a skill that teaches the agent to open
  rex blocks outside an exec's scope, which the agent closes (§1). The other
  choice was to declare Claude Code as not reporting and resume it with
  `--resume`.
- **Q2. A harness that ended stays a shell.** A harness the user quit, or that
  crashed or was killed for memory, has its record removed, and its terminal
  comes back as a shell, as rex does. Revive starts it again today. The other
  choice was to revive it with `--resume`, which also restarts one the user quit
  on purpose.
- **Q3. A primary resumed from a report goes without an exit report.** It has no
  runner, so no `done` or `error` is reported when the harness exits or crashes.
  A resumed harness still reports its own state, so a wait for the end of a turn
  completes. The session resumed is the one the terminal was running. The other
  choice was to revive every primary with `--resume` and resume only other
  terminals from reports.

## Consequences

- A box that restarts has the harnesses rex resumes running before anyone
  attaches. An idle box that is started again resumes them too.
- A run rex resumes from a report is the command rex built. It has no runner,
  so nothing reports that its harness exited or crashed. The harness's own
  reports still arrive.
- Where rex declines a trusted record, the terminal is a plain shell until the
  next restart.
- `exec-shim` stays for terminals of other users and groups, so 26-12-08-817's
  phase 7 does not complete for them.
- A primary whose source has a pre-harness gate and whose harness reports is
  resumed with `--resume`, not by session ID.
- A harness whose resumed session does not report again is revived with
  `--resume` after the next restart.
- A harness declared as not reporting loses its own reports to the detect rule.
- Every terminal resumed with `--resume` in one directory continues the same
  most recent session, as revive does today, but now all at once.
- While a hold lasts, a new terminal on rex waits for it, `discobox exec -t` and
  SSH TTY sessions included.
- A restored shell that never runs the hook, and what it started, run outside
  any scope until the agent kills them at the end of the window.
- A user's process can open a rex block that no exec owns, or stop rex. The
  agent kills and closes a block it did not open, so the run user cannot use
  this rex for panes of their own, as they cannot today. A process that leaves
  such a block's process tree first stays in rex's group, outside the memory
  cap, until rex next starts. The run user has sudo, so the cap guards against
  a runaway program and not against its owner.
- A process of the run user with fewer groups than rex, as a terminal on
  `exec-shim` may be, can open a block with rex's groups, until the agent
  closes it.
- A user's profile can override the exported environment, as it can for a new
  terminal.
- rex is not pinned. CI's live suite must cover what this relies on: the plain
  shell, the trusted resume, the profile's order, the `env` option, the
  `wrapped` rule, the detect rule on a shell script, which record wins, and
  that a secret the hook returned never appears in rex's state directory. It
  must also cover the session ID across a restore, records surviving a
  `SIGKILL`, rex waiting on a blocking profile for as long as the hook can
  block, `program_resume_changed` when a detect record is removed, that a
  restored block keeps its block ID, and that a program started through
  `rex-launch` keeps rex's `OSC7577_TOKEN`.

Not yet verified, and to be checked by the implementation: a real Claude Code
under rex's hook, the shutdown ordering on a real box stop, how long rex waits
on a blocking profile, zsh and fish startup hooks, that rex lists every
restored block once it reports ready, that records survive a `SIGKILL`, and that
`program_resume_changed` reports a detected record removed when its program
quits.
