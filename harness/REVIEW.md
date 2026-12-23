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
- A credential file a launcher writes itself (Claude Code's `init` for a
  bound `CLAUDE_CODE_OAUTH_TOKEN`, ADR 26-12-03-730) is not a delivered
  document. The agent's restore loop never repairs it, and the installer
  skips a path where a file already exists. So a launcher-written file with
  the current sentinel hides a document the installer skipped (a login made
  in the box) or one bound later under the same sentinel. Such a writer
  rewrites only a file it can prove is its own (absent, a known old alias, or
  the digest it recorded), and a change to it must keep that rule.
  Claude Code also needs `scopes` beside a file-read token, or it answers
  "Not logged in".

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
- omp's sign-in writer (`omp-signin-store.ts`) calls omp's own store API, not
  a command, and omp installs at its latest release. No test runs it against
  a real omp. Run a sign-in against the omp the bundle installs when that
  file changes, and when a launcher reports `~/.omp/agent/agent.db`. Why:
  omp 19.7.1 has `listAuthCredentials` synchronous and
  `replaceAuthCredentials` asynchronous, and a release that renames or
  reshapes either fails every omp sign-in at launch (#2408 review).
- After sign-out the engine removes only an entry that still holds the
  sentinel or the value it recorded. Removing by key alone deletes a login the
  person made in the box since. A launcher's sign-in failure prints the file
  it could not write and never an error's detail, which can hold a token.
- Check a sign-out against the CLI itself, not only against the file. Codex
  reads an empty `auth.json` as a ChatGPT login and will not start, so the
  engine removes a file its removal leaves empty. Why: the first engine left
  `{}`, its tests passed, and Codex failed to launch after every sign-out
  (#2408 verify).
- A check that decides whether a launcher writes a CLI's credentials (omp's
  and opencode's `guard`, `capture/runtime.cjs`) must know a sign-in's
  entries as the image's own, both while signed in, after sign-out, and after
  a sync that failed. Test it with a
  sign-in and nothing else bound. Why: opencode's guard read only the delivered document, which a
  sign-in is not in, so once opencode had run, no sign-in or sign-out reached
  it (#2408 review).
- `guard` judges the CLI's native store by its contents alone. The store
  passes only when every login in it holds either a sentinel the box was
  delivered for one of that login's provider's variables, or the delivered
  document's own value. `guard` reads the variables from `harness.providers`
  in `<id>-image.json`. It reads the sentinels from `harness-sentinels.json`,
  whose `knownSentinels` lists every sentinel the agent has ever delivered to
  the box. A guard that trusts anything else imports over a login made in the
  box. One example is a value the store holds under another provider's
  variable.
