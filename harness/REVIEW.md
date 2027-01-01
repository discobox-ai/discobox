# Harness Review Notes

These apply to every harness; a harness's own pitfalls are in its
`harness/<id>/REVIEW.md` ([codex-cli](codex-cli/REVIEW.md)).

- There is no setup step (ADR 26-11-02-152). A launcher must reach the CLI's
  sign-in with no credential delivered, and treat a missing credential file as
  signed out, never as an error. Every box on a harness config with no login
  starts signed out.
- Every launch-time writer and import must consume the current credential
  document format. Changing a document or its installation without updating
  the writers and imports can leave valid JSON objects where the vendor expects a token string
  and silently break a delivered login.
- A bundle declaring `harness.config` is refused at registration; do not
  reintroduce a setup command, configure ports, or a script that writes a
  harness config's result. A sign-in reaches the config only through the
  config's sign-in route. That route takes its destination from the
  provider's `signIn` declaration (ADR 26-12-15-359 §2). A bundle that
  declares `harness.saveBack` is also refused at registration
  (ADR 26-12-18-506 §2). Nothing reads a harness's files out of a box.
- Hold the credential lock, `~/.config/discobox/harness-capture.lock`, around
  every Discobox-owned read/modify/write of credential-bearing state,
  including startup initialization. Use that exact path. The agent's install
  and its restore loop take the lock at that path, and so does an older
  bundle's launcher. Without the lock, a writer working from a stale snapshot
  can undo a repair the agent just made, or lose concurrent trust edits.

- A shell script that holds a token in a variable unsets the name first. An
  assignment to a variable the caller exported stays exported, so the token
  would go into the environment of every command the script runs after it.
- Pass host paths into POSIX test launchers as quoted data, not interpolated
  shell source. Windows backslashes are consumed as shell escapes, and spaces,
  quotes and dollar signs in a checkout path can change the command before the
  tested program sees it. Exercise a path with shell metacharacters locally.
- In a `harness/<id>` package, the test process itself reads every file that a
  `sh` or `node` child loads. `scripttest.ReadSources` does that for the
  package and `harness/capture` (`launchertest.Run` calls it). Call it unless
  the test already reads all of them. Go's test cache records only the files
  the test process opens or checks, so otherwise a test run alone with `-run`
  reports a cached pass after a script changes (#2858). The `harness` root
  package cannot use it: its paths start one directory down.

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
- A step a launcher takes before it starts the CLI, in a harness whose
  `harness-restart.json` says `reports`, goes in the `prepare` command the
  launcher itself runs. rex resumes such a harness without its launcher, so a
  step left in `launch.sh` is skipped after a restart. Don't declare `reports`
  until a restart of the real CLI was seen to resume it with every launch flag
  it needs.
- A credential file a launcher writes itself (Claude Code's `init` for a
  bound `CLAUDE_CODE_OAUTH_TOKEN`, ADR 26-12-03-730) is not a delivered
  document, but the agent's install and restore loop now write into the same
  paths. They rewrite delivered logins and remove competing fields, keeping
  one that holds only current sentinels. Such a writer still rewrites only a
  file it can prove is its own (absent, a known old alias, or the digest it
  recorded). A change to it must keep that rule, and must write only current
  sentinels, or the loop takes its login out. Claude Code also needs `scopes`
  beside a file-read token, or it answers "Not logged in".

- A restore command treats a failed or empty store export as a failure, never
  as an empty store. An empty export once read as "nothing differs", so a
  login made in the box stayed.
- A manifest field that a server snapshots and that holds routes
  (`harness.Route`, as `secrets` and `providers` do) needs its column listed
  in `routeTables` (`server/internal/database/upgrade_routes.go`). The entry
  also says where in the column the routes sit, `typeRoutes` included.
  Otherwise the next route upgrade converts the field's siblings but not the
  field. `providers` was first added without such an entry.
- Every place a manifest declares a credential's variable (`secrets`,
  `providers`) feeds `HarnessConfig.CredentialVariable`. Otherwise a person's
  plain value at that variable is accepted and delivered past the proxy.
  Registration also refuses a `secrets` or `providers` entry at a runtime
  variable (`RefuseRuntimeEnvVar`). When `providers` was first added, it did
  neither.
- A sign-in writer (`<id>-signin.cjs`) says only what an entry is in its CLI's
  format. Reading the context, choosing the providers, the record of what was
  written, the removal after sign-out and the file writes are the engine's
  (`harness/capture/signin.cjs`), the same for every harness. A writer that
  writes a file itself skips the engine's symlink refusal and its record, and
  then sign-out cannot remove what it wrote.
- omp's store writer (`omp-signin-store.ts`) calls omp's own store API, not
  a command, and omp installs at its latest release. No test runs it against
  a real omp. Run a restore against the omp the bundle installs when that
  file changes, and when a launcher reports `~/.omp/agent/agent.db`. Why:
  omp 19.7.1 has `listAuthCredentials` synchronous and
  `replaceAuthCredentials` asynchronous, and a release that renames or
  reshapes either fails every omp restore (#2408 review).
- After sign-out the engine removes only an entry that still holds the
  sentinel or the value it recorded. Removing by key alone deletes a login the
  person made in the box since. A launcher's sign-in failure prints the file
  it could not write and never an error's detail, which can hold a token.
- Check a sign-out against the CLI itself, not only against the file. Codex
  reads an empty `auth.json` as a ChatGPT login and will not start, so the
  engine removes a file its removal leaves empty. Why: the first engine left
  `{}`, its tests passed, and Codex failed to launch after every sign-out
  (#2408 verify).
- A restore command must compare every field Discobox writes, and the fields
  the CLI would use instead. A box keeps its sentinel when its config signs in
  to another account, so comparing the token alone leaves the old account ID.
  Run it twice against the real CLI: the second run must write nothing. A
  field the CLI drops or rewrites on import would make every 30-second pass
  rewrite the store.
- A restore command never puts what `auth export` printed on a command line,
  in the environment, in a file, or in its output. Other users in the box can
  read command lines, and resource reports carry them out of the box. In
  shell, pipe it from the builtin `printf`. `jq --argjson` puts it on a command
  line.
- A delivered login is what the box has a sentinel for now. A restore command
  that trusts a file in the home instead, such as the delivered document after
  an unbind, imports a login that no longer works.
