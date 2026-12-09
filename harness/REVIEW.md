# Harness Review Notes

These apply to every harness; a harness's own pitfalls are in its
`harness/<id>/REVIEW.md` ([codex-cli](codex-cli/REVIEW.md)).

- There is no setup step (ADR 26-11-02-152). A launcher must reach the CLI's
  sign-in with no credential delivered, and treat a missing credential file as
  signed out, never as an error: every box on a harness with nothing saved
  starts that way.
- Every launch-time import and handoff must consume the current credential
  document format. Changing export/installation without updating them can
  leave valid JSON objects where the vendor expects a token string and
  silently break a delivered login.
- A bundle declaring `harness.config` is refused at registration; do not
  reintroduce a setup command, configure ports, or a script that writes a
  harness config's result. A sign-in reaches the config only as a saved
  harness change.
- Hold `~/.config/discobox/harness-capture.lock` around every Discobox-owned
  read/modify/write of credential-bearing state, including startup initialization.
  Otherwise a stale initializer snapshot can restore a raw login after handoff
  has replaced it with an acknowledged sentinel, or lose concurrent trust edits.

- Pass host paths into POSIX test launchers as quoted data, not interpolated
  shell source. Windows backslashes are consumed as shell escapes, and spaces,
  quotes and dollar signs in a checkout path can change the command before the
  tested program sees it. Exercise a path with shell metacharacters locally.

- A settings key a harness CLI writes by itself, before any input, is local
  bookkeeping and goes in its manifest's `saveBack.settings` exclude. Otherwise
  every fresh box opens the save-back prompt (Codex: `tui.model_availability_nux`,
  then `tui.screen_reader_detection_done`). CLIs install at their latest
  release, so a new such key arrives with no change here. When touching a
  harness's settings, start a fresh box, give it no input, and check that
  `admin harness changes` reports `clean`.

- A launcher's resume must still open a session when there is none to
  resume, with the prompt, never fail to the login shell or drop the prompt. A
  relaunch reaches a primary whose harness never got a message (a re-attach
  after a stop, the tour's hand-off). Claude Code's `--continue` exits 1 there
  (issue #1421), and every other built-in's opens an empty session (issue
  #1682), so each launcher checks the CLI's own session store and otherwise
  starts fresh with the prompt, which was never sent. Don't rely on the
  resume's exit status: only Claude Code's fails. Check the vendor CLI's
  no-session behaviour and where it records a session when adding or changing
  a harness's resume, and record both in that harness's own
  `harness/<id>/DESIGN.md`, as each built-in's is. opencode's is the one
  exception that resumes when it cannot tell: it asks the CLI, and a failed
  answer says nothing about whether a session exists.
- A launcher's session check applies every filter the CLI's own resume does,
  not just whether a file exists: the directory, the session's source, and
  whether it is empty. A file the resume passes over (a `codex exec` rollout,
  an omp header-only stub) counted as a session drops the prompt all the
  same; both were missed once. Probe each filter against the real CLI.
- A credential file a launcher writes itself (Claude Code's `init` for a
  bound `CLAUDE_CODE_OAUTH_TOKEN`, ADR 26-12-03-730) is not a delivered
  document. The agent's restore loop never repairs it, and the installer
  skips a path where a file already exists. So a launcher-written file with
  the current sentinel hides a document the installer skipped (capture
  watcher failed) or one bound later under the same sentinel. Such a writer
  rewrites only a file it can prove is its own (absent, a known old alias, or
  the digest it recorded), and a change to it must keep that rule.
  Claude Code also needs `scopes` beside a file-read token, or it answers
  "Not logged in".
- Discobox reports a session over OSC 7577, the Program Resume Protocol, for
  Claude Code alone, from its `SessionStart` hook; any other harness's CLI
  emits the protocol itself or is not resumed by session. A report replaces
  `--resume`, so the argv it names must mark the session started on the
  box's prompt and send that prompt, from `DISCOBOX_PROMPT_FILE`, when the
  session has nothing saved, never continue another session in its place,
  and never carry the prompt itself, which a multi-line or long prompt
  cannot be (ADR 26-12-04-219;
  `claude-code/restart.sh`), and the hook signs it with the token from the
  launcher's file, never from claude's environment.
- A hook that writes to the terminal does not write to `/dev/tty`: a vendor
  CLI may start its hooks in a session of their own (Claude Code does), with
  no controlling terminal, and the write fails without a word. Write to the
  CLI's own terminal, its process's standard output (`/proc/<pid>/fd/1`),
  and check it under the real CLI, not only a test that gives the hook a
  terminal (`claude-code/restart.sh`).
