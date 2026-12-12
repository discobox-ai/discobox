# 26-12-12-338 — A terminal comes back through rex's restore, and `--resume` covers a harness that reports nothing

- **Status**: Proposed. Once accepted, it supersedes these parts of
  [26-12-08-817](26-12-08-817-rex-server-runs-every-terminal-and-exec-in-a-box-and-the-sandbox-agent-keeps-its-api-over-it.md):
  that every exec with a TTY runs on rex (Decision, §6, and the part of §11's
  phase 7 that needs it), for a terminal whose exec user is not the run user;
  rex running as root with restore off and its socket closed to everyone but
  the agent (§2); revive as the only way a terminal comes back, and that no
  process starts outside a scope (§3); the launcher as the program's parent and
  holder of its transcript, signals and exit (§4, and the rows of §5 and §7
  that rest on it); and the rejection of "rex-server as the run user" and of
  "rex's own restore". It narrows §9, since the run user can reach rex's socket
  without passing the route's filter. It amends
  [26-12-01-895](26-12-01-895-the-primary-runner-reports-the-harness-ending-as-its-status.md)
  and [26-11-05-719](26-11-05-719-a-repository-can-run-an-interactive-tour-before-its-primary-harness.md)
  for a run rex resumes from a report, which has no runner, and
  [0038](0038-terminal-identity-is-the-exec-id-terminals-revive-in-place.md):
  rex's restore brings a terminal back before revive does.
- **Date**: 2026-12-12
- **Issue**: [#2079](https://github.com/discobox-ai/discobox/issues/2079)
- **Relates to**:
  [0027](0027-harness-terminals-run-as-a-shells-typed-in-job.md), the harness
  as a shell's typed-in job;
  [26-10-24-650](26-10-24-650-a-stopped-sandbox-can-change-its-harness.md),
  a stopped box changes harness;
  [26-10-27-840](26-10-27-840-a-binding-may-hand-over-the-raw-value-held-in-memory-and-watched-for-at-the-proxy.md),
  raw secrets, which the hook exports and rex must never write to disk;
  [26-12-01-209](26-12-01-209-a-harness-reads-its-prompt-from-a-file-the-agent-writes.md),
  `discobox-harness-run --resume`.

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
its report, and is started again with `--resume`, as revive does today, when
it never reported.**

### 1. rex runs as the run user, and the agent starts it

`discobox-rex.service` runs `rex server` as the box's run user, with restore
on. The `rex` feature no longer enables or restarts the unit, and disables it
where an earlier version enabled it. The agent starts it once the
box is ready for a terminal: features and files are provisioned, the harness's
hooks and files are installed again, and the primary's prompt file is written.
Nothing is restored into a box that is half provisioned, and the agent is
always there to be asked.

While rex restores, the agent holds revive, for the primary and for an attach
or start by id. A terminal rex does not bring back is revived as today.

The socket stays private to the run user and root. The run user already has
sudo, so the socket gives them no new power.

A box whose run user is root, or has a login shell with no startup hook (§3),
keeps rex as it is today, as root with restore off, and revives its terminals.
A terminal whose exec user is not the run user runs on `exec-shim`.

### 2. The launcher becomes the shell, and a keeper holds the transcript

`rex-launch` keeps its handshake, its adoption into the run's scope and its
single-use launch spec. It then `exec`s the program in place of running it as
a child. It resolves the program first and reports one that cannot run (exit
126 or 127), and reports a failed `exec`. The launch socket admits the run
user, and only from the pid of the block the launch names.

The launcher's other duties move to a **keeper**: one root process per run, in
a unit of its own, started by the agent before it releases the launcher. The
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

The box installs a hook in the system startup file of each shell rex can
restore into. The hook acts only in a shell that has `DISCOBOX_EXEC_ID` and is
still in rex's cgroup, so a nested login shell skips it. It asks the agent over
the launch socket, and blocks until the agent answers. rex runs its resume
command only after that.

The agent takes back a shell only when all of these hold:

- its pid is the block's child, and the block is the named exec's;
- the exec is a harness terminal that was running when rex stopped, and that
  revive would relaunch;
- its harness declares no reporting, or a program in it did report: rex held
  a trusted record, or the record was cleared (§5).

It then starts a new generation of the exec (0038): adopts the shell into the
run's scope, starts the keeper, and returns the environment revive would give
it, `DISCOBOX_WAKE` included, and the exec's secrets. The hook exports them and
runs the preparation the harness declares (§4).

Otherwise, or when it cannot reach the agent, the hook ends the shell, and the
agent closes the block. A harness
terminal is then revived as today. Plain shells, tool sessions and other TTY
execs are not brought back, as today. The agent also closes the block of every
run that ends, is stopped or is deleted.

The same path serves a rex that crashed under a running agent.

### 4. The harness declares how it is restarted

A harness's image or bundle declares, never a file the box can write or save
back:

- whether its CLI reports;
- a preparation command, run in a restored shell before rex's command, for what
  a resume that skips the launcher would otherwise lose;
- rex rules of its own, in Lua, where rex's built-in trust rules do not cover
  its report.

The box writes the rules to the config the unit passes to rex, before the agent
starts it.

Every harness terminal runs under one shell runner, `discobox-primary-run`
made a shell script and used for every harness terminal. The primary's runs the
source's gate and the ending report, each through the agent binary. The
command and relaunch command, a manifest's overrides included, reach the
runner in its environment, so its command line is the same in every box. The
harness runs as its child.

**A harness that does not report** needs no rule of its own. Discobox writes
one detect rule that names the runner, with `run` set to the runner with
`--resume`, and lists `--resume` so the restarted runner is detected again. rex
restarts the harness through its runner and launcher, and leaves a shell where
the user had quit it.

**A harness that reports** gets no detect rule on the runner, which would take
the place of its report.

### 5. A harness that reports and never did is revived

For a harness that reports, the agent follows `program_resume_changed` for the
run's block, and reads `program_resume_records` again when it takes a run up
after its own restart. It stores on the run record what rex last held:

| Stored state | After a restart |
| --- | --- |
| no trusted record ever | the agent refuses the shell and revives the terminal with `--resume` |
| a trusted record | rex resumes it |
| cleared, because the program quit | the agent takes the shell back, and it stays a shell |

The agent decides while the hook waits, so it types nothing into a restored
shell. Where rex declines a trusted record, for example because the program was
uninstalled, the terminal stays a shell and rex logs why.

A harness switch (26-10-24-650) drops what the old harness left: the agent
discards rex's saved state before it starts rex, and revives.

### 6. A restart saves records before programs exit

rex removes a record a few seconds after its program exits. At box shutdown,
every run's scope and keeper must stop after `discobox-rex.service`, so their
units are ordered `Before=` it.

### 7. Moving running boxes, and going back

- A running rex is never restarted. A new agent under a running box keeps the
  old rex and its launchers until the box starts again.
- A run records, when it starts, whether its rex restores. At a box's next
  start the agent revives every run that does not, discards the root-owned
  state, and starts rex as the run user.
- An older bundle restores the old unit, root with restore off, and ignores the
  saved state. The `rex` feature's off switch still sends runs to the shim.

## What each harness gets

| Harness | Declared | After a restart |
| --- | --- | --- |
| Claude Code, with rex's hook (Q1) | reports | rex resumes the session by ID, after `claude-code-capture init` as its preparation |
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
  it for a harness that never reports, without the agent keeping state.
- **A detect rule on the runner for every harness.** It would replace a
  harness's own report.
- **Detect rules on each CLI's command line.** A rule must list every flag, a
  prompt that starts with `-` stops the match, and under a runner rex does not
  look at the CLI at all.
- **The launcher reports a fallback command itself.** rex does not trust a
  report whose command is another program than the one that sent it.

## Open questions for the owner

- **Q1. How does Claude Code get rex's hook?** Without a hook it reports
  nothing. Recommended: Discobox's managed settings for Claude Code carry the
  `SessionStart` command that `rex skill setup` writes, with its output
  discarded, and Claude Code is declared as reporting. The command prints text
  that tells the agent to use `rex` to open panes. A stand-in run with the
  output discarded still produced a trusted record. `rex skill setup` itself writes the user's
  `settings.json`, which the harness saves back to every box, and installs a
  skill that teaches the agent to open rex blocks outside an exec's scope. The
  other choice is to declare Claude Code as not reporting, and resume it with
  `--resume` like the rest.

## Consequences

- A box that restarts has its harnesses running before anyone attaches. An
  idle box that is started again resumes them too.
- A run rex resumes from a report is the command rex built. It has no runner,
  so the source's gate does not run and the harness's ending is not reported.
- A harness whose resumed session does not report again is revived with
  `--resume` after the next restart.
- A harness declared as reporting that does not is still revived. One declared
  as not reporting loses its own reports to the detect rule.
- A user's process can open a rex block that no exec owns. The agent closes
  blocks it did not open when it sees them.
- A user's profile can override the exported environment, as it can for a new
  terminal.
- rex is not pinned. CI's live suite must cover what this relies on: the plain
  shell, the trusted resume, the profile's order, the `env` option, the
  `wrapped` rule, the detect rule on a shell script and which record wins.

Not yet verified, and to be checked by the implementation: a real Claude Code
under rex's hook, the shutdown ordering on a real box stop, how long rex waits
on a blocking profile, and zsh and fish startup hooks.
