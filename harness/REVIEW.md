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
  tested program sees it. The generator quotes every declared value it writes
  into a script, `agent.conf` or `provision.yaml`, not only those `Validate`
  leaves free, and refuses a variable name that is not a shell identifier,
  since a name cannot be quoted; `internal/harnesstest` refuses a test path a
  single quote cannot hold; exercise a path with spaces and dollar signs
  locally.

- A settings key a harness CLI writes by itself, before any input, is local
  bookkeeping and goes in its declaration's `capture.settings` exclude. Otherwise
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
  #1682), so each adapter's `sessions.has` checks the CLI's own session store and otherwise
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
- A credential file a launcher writes itself (Claude Code's launch preparation for a
  bound `CLAUDE_CODE_OAUTH_TOKEN`, ADR 26-12-03-730) is not a delivered
  document. The agent's restore loop never repairs it, and the installer
  skips a path where a file already exists. So a launcher-written file with
  the current sentinel hides a document the installer skipped (capture
  watcher failed) or one bound later under the same sentinel. Such a writer
  rewrites only a file it can prove is its own (absent, a known old alias, or
  the digest it recorded), and a change to it must keep that rule.
  Claude Code also needs `scopes` beside a file-read token, or it answers
  "Not logged in".

- A built-in changes through its `harness.json`, its `adapter.ts`, its
  assets or the shared runtime (ADR 26-11-06-596). Never hand-edit what
  `discobox-harness-bundle` stages, and never add a per-harness Dockerfile,
  Go package, shell script or watcher entry: if the shape cannot say it, the
  shape changes, with its validation and tests.
- `harness/runtime` never branches on a harness's ID. A vendor difference is
  a method of the capability the declaration selects (`required` in
  `runtime.ts`), named for what it does, typed in `runtime/types.ts`, and
  tested in `runtime.test.ts`. A fact about a credential document (it holds
  one login, handoff retires the login, what absent reads as) is a field of
  the declaration's store, never an adapter flag. A capability's method is
  required unless it has a stated default; an optional method nothing calls
  without a declaration that needs it belongs in `required`, not as a stub.
  An inline shell string in a declaration is not a strategy.
- Nothing a built-in installs is shared with another built-in: every path is
  the vendor's own or carries the harness's id (ADR 26-12-01-878), which
  `TestNoTwoBuiltInsInstallOnePath` holds. `/usr/local/bin/discobox-harness-run`
  is the platform's dispatcher; a built-in never installs it.
- A changed file under `internal/harnessbundle/testdata/labels` is a change
  to a published label, the contract every registered config snapshots.
  Review it as one: a renamed secret, provider, command or path strands
  saved configurations unless a migration carries them.
  One under `internal/harnessbundle/testdata/features` is a change to what
  every box on the harness runs (its launcher, `provision.yaml`, capture,
  install and check scripts, `agent.conf`): read it as the box will, and
  regenerate them with `go test ./internal/harnessbundle -update` only after.
- An installed path, home path, capture command or credential document shape
  never moves in a refactor (ADR 26-11-06-596 §5); a move needs its own
  idempotent migration.
- Harness TypeScript is erasable syntax only, run as written: no `enum`,
  namespace or parameter property, `import type` for every type, and `.ts`
  on every relative import. The generator compiles a file without its
  neighbours and rewrites only relative `.ts` imports to `.mjs`, so anything
  that needs a type checker or a bundler to emit breaks on the box, not in
  `check:ts`.
- A vendor document is `Vendor` (any) only at the edge where it is parsed;
  what the runtime and an adapter exchange is typed in `runtime/types.ts`.
  Widen a contract type there, with its reason, rather than casting around it.
