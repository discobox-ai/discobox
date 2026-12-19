# 26-12-01-895 — The primary runner reports the harness ending as its status

- **Status**: Accepted with #1910
- **Amended by**: [26-12-12-338](26-12-12-338-a-terminal-comes-back-through-rexs-restore-and-resume-covers-a-harness-that-reports-nothing.md):
  every harness terminal runs under the runner, and a run rex resumes from a
  report has none.
- **Date**: 2026-12-01
- **Amends**: [26-11-05-719](26-11-05-719-a-repository-can-run-an-interactive-tour-before-its-primary-harness.md)
  §2 ("An absent hook preserves current behavior": on Linux every primary
  harness now goes through `discobox-primary-run`, hook or not) and §3 (the
  runner runs the harness as its child instead of `exec`ing it, and reports
  how it ended).
  [26-11-04-204](26-11-04-204-help-is-grouped-and-colored-and-a-terminal-is-driven-from-the-top-level.md)
  §3 (a wait that holds on the agent's `error` prints `error POINT` and exits
  1, and `error` also ends a `blocked` wait) and §4 (a terminal never sent
  input counts from the start of its current run, not from the call).
- **Relates to**: [0027](0027-harness-terminals-run-as-a-shells-typed-in-job.md),
  the harness as a shell's typed-in job;
  [26-10-16-424](26-10-16-424-a-terminals-status-is-what-its-program-reports-over-osc-7501.md),
  the terminal's status as its program reports it;
  [26-10-31-618](26-10-31-618-a-sandboxs-name-is-followed-by-what-its-program-reports.md),
  the box's name followed by that status's msg;
  [26-11-16-372](26-11-16-372-a-sandbox-powers-down-when-its-primary-terminals-shell-exits.md),
  under which the harness ending never powers the box down; issue #1889.

## Context

The harness is a command typed into the primary terminal's login shell
(ADR 0027, `sandbox-agent/execs/shim.go` `writeStartupCommand`). The shim
types it and never learns when it ends. Everything Discobox knows of the
harness comes from what the harness itself reports over OSC 7501
(ADR 26-10-16-424): the `AGENT` column of `discobox ls`, the msg after the
box's name (26-10-31-618), the console's glyph, and `discobox wait --until
finished|blocked`, which the shim answers from those reports
(`shimruntime.Await`).

A harness that ends before it reports anything leaves no trace. A launcher
error, an agent CLI that exits on a bad flag or a bad config, a prompt read as
an option (#1802): the shell is back at its prompt, `ls` shows the box
`running` with AGENT `-` and no error, and `wait --until finished` never
returns, because nothing will ever report. The shell is still up, so the
power-down on a primary shell's exit (26-11-16-372) does not apply, and must
not: the harness ending leaves the person at the shell on purpose.

`discobox-primary-run` (26-11-05-719) already sits in front of the harness, as
the shell's foreground job, but only when the source has a pre-harness hook,
and it `exec`s the harness, so it is gone by the time the harness ends.

A report alone is not enough for the issue's own script, `run -d … && wait
--until finished`. Its wait counts from the terminal's last input
(26-11-04-204 §4), and a terminal never sent input counts from the call
(`sandbox-agent/server/terminal_io.go`). A harness that failed at start
reported before the wait was made, so the wait would pass over the report and
hold forever, as it does today.

## Decision

**On Linux, every primary harness runs under `discobox-primary-run`, as that
runner's child. When the harness ends, the runner reports it over OSC 7501 on
the terminal, as the terminal's root record: `done` for a zero exit, `error`
naming the status for any other. A wait on a terminal never sent input counts
from the start of its run, so it finds that report however early it came. The
shell is left as it is.**

### 1. The runner wraps every primary harness and waits on it

`terminal.Service.primaryStartupCommand` composes
`discobox-primary-run <source root> <command…>` for every primary terminal on
Linux that types a command, on launch and on revival alike, whether or not the
source has a pre-harness hook. The runner checks for the hook itself, as it
already does. A primary that types nothing (the `shell` harness) is wrapped,
as today, only when the source has a hook: with no harness there is nothing to
report.

The runner starts the harness as its child, in the runner's own process
group, which is the shell's job: the terminal's signals reach both, and Ctrl-Z
stops both, as for any job. While it waits it keeps `SIGINT`, `SIGQUIT`,
`SIGTERM` and `SIGHUP` from ending it, as a shell does for its foreground
child, so that it outlives the harness to report. A signal meant for the job
reaches the harness directly, because it is sent to the group. The runner
exits with the harness's status (128 plus the signal for one killed by a
signal), so the shell's `$?` is what it was before.

### 2. Every end is reported, at any time, as the root record

When the harness ends, whenever that is, the runner writes one OSC 7501
report to the terminal, as the root record with `app=discobox`:

| The harness | Record |
| --- | --- |
| exited 0 | `done`, no msg |
| exited non-zero | `error`, msg `the harness exited with status N` |
| was killed by a signal | `error`, msg `the harness was killed by signal N (its description)` |
| could not be started (not found, not executable) | `error`, msg saying why |
| never started: the pre-harness hook failed | `error`, msg naming the hook and its status |

- **Any exit, not only a non-zero one.** A harness that has ended will report
  nothing more, so a waiter that is told nothing waits forever, whatever the
  status. A clean end is `done`: the harness finished.
- **`done` carries no msg.** The msg follows the box's name in every listing
  (26-10-31-618), and a finished interactive session's has none, as Claude
  Code's own `done` has none. An `error`'s msg does follow the name, which is
  where `ls` and `get` show it: `mybox: the harness exited with status 1`.
- **At any time, not only before the first report.** A harness that crashes
  in the middle of a session leaves its live records to be dropped
  (26-10-16-424 §2), and the waiter is in the same place as with one that never
  reported.
- **The root record.** It replaces whatever the harness last reported as root,
  which is right: the newest word on that terminal is that the harness is gone.
  `done` and `error` are not live, so they outlive the job's group leaving the
  foreground and the shell's next prompt, until the next report or the next run
  of the exec, as 26-10-16-424 already provides. A person who runs the harness
  again from the prompt replaces it with that harness's first report.

The shim needs no change: it already keeps the records the program in its
terminal reports. Nothing powers down: 26-11-16-372 stands.

### 3. A wait finds it, and fails on it

- **A terminal never sent input counts from the start of its current run**,
  not from the call (amending 26-11-04-204 §4). The run's launch carried its
  first input, the prompt, so "since the last input" is since then. A wait made
  after the harness already ended and reported finds that report. A terminal
  that has been sent input counts from that input, as before.
- **`error` ends any wait on an agent state.** The CLI adds `error` to a wait
  on `blocked` as `finished` already includes it: an agent that failed will
  neither finish nor block.
- **A wait that holds on `error` fails** (amending 26-11-04-204 §3). It prints
  `error POINT` in place of `finished POINT`, writes the msg to stderr, and
  exits 1. `wait --until finished && next-step` no longer goes on past an agent
  that failed.

`discobox get` gains the AGENT column `ls` has.

## Alternatives rejected

**The shim watches the PTY's foreground group return to the shell.** It covers
any typed command without a wrapper. Rejected because it cannot say how the
harness ended: the shell, not the shim, is the job's parent and reaps it, so no
exit status is available. It also cannot see a job that starts and ends between
two samples of the foreground group, which is exactly the fast failure this is
about, nor tell a job that has not yet started from one that has ended.

**Type a status report after the command,
`<command>; discobox-report $?`.** It gets the status without a long-lived
parent. Rejected because bash runs the next command in a list when the job is
suspended (as 26-11-16-372 found for `; exit`), so Ctrl-Z would report a stop as
an exit, and because what is typed is the person's own shell line, which it
makes longer and odder for no reason they asked for.

**Each harness's `discobox-harness-run` reports its own exit.** Rejected for
the reason 26-11-05-719 rejected putting the gate there: it misses run-command
overrides and third-party bundles, and repeats the same code in every
launcher.

**Report only a non-zero exit, or only before the first report.** Either leaves
a waiter hanging in a case the issue names: a harness that exits 0 without
reporting (the base image's `discobox-harness-run`, a one-shot agent), or one
that crashes after its first report.

**A new field on the session status for the harness's exit.** The status the
harness reports is already the terminal's definitive agent status
(26-10-16-424 §3), carried to every consumer. A second channel for the same fact
would need every consumer to merge the two.

**Let a standing `error` or `done` end a wait whenever it was reported.** It
would also find an exit before the wait, without moving the point a wait
counts from. Rejected because it breaks 26-11-04-204 §3 for the case that rule
exists for: after `send`, a `done` left from the previous turn would end the
wait before the agent answered. Counting a never-sent terminal from its run's
start keeps that rule, and only changes the one case where there was no input
to count from.

**Keep `wait` exiting 0 on an agent's `error`.** The answer line already says
which state held, and 26-11-04-204 chose exit 0 for every condition that held.
Rejected because the issue asks for a failure a script sees without parsing:
`run -d … && wait --until finished && …` should stop at a harness that never
started, not carry on as if it had finished its work.

**Show the agent's error in the ERROR column of `ls` as well.** The msg
already follows the box's name there (26-10-31-618), and the same text twice
in one row says nothing more.

## Consequences

- A harness that exits at start shows `error` in `ls`'s AGENT column, with its
  status after the box's name, at the pool's next status poll. `wait --until
  finished` on it exits 1 naming the status, at once, however long after the
  exit it is called.
- Quitting a harness leaves the box's agent `done`, with no msg, instead of
  `-`.
- The line typed into every Linux primary terminal starts with
  `discobox-primary-run <source root>`, where before it did only for a source
  with a pre-harness hook.
- The harness is the runner's child rather than the job's first process. A
  `SIGKILL` sent to the whole job kills the runner too, and nothing is
  reported.
- `wait` on an agent state exits 1 on any reported `error`, including one a
  harness reports of itself while still running.
- A default wait on a terminal never sent input, whose agent already stands
  `idle`, `done` or `blocked` from this run, holds at once rather than waiting
  for the next report; a hook or quiet period is likewise counted from the
  run's start.

## Deferred

- **Non-Linux sandboxes.** `discobox-primary-run` is Linux-only, as the gate
  is (26-11-05-719 §2), so a harness ending in a macOS or Windows sandbox is
  still not reported. Revisit when the gate gains a native contract there.
- **A harness started by hand at the prompt** is not wrapped, so its ending is
  reported only if it reports itself. Revisit if people drive boxes that way.
