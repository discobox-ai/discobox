# Review Notes

When changing code, first read the closest `DESIGN.md` and `REVIEW.md` files in
this directory and parent directories.

Global review expectations:

- A new release asset is written by `release:build` or `release:stage`, never
  by `release:publish` or anything after it. The workflows attest
  `build/release/bin` between `release:stage` and `release:publish`, so a file
  that appears later is uploaded with no attestation, and nothing fails to
  say so (ADR 26-11-23-787 §1).
- A documented `gh attestation verify` names the signing workflow and the ref
  it ran from (`--signer-workflow` and `--source-ref`), and takes the ref from
  GitHub, never from the file being checked. Without both, `--repo` accepts any
  workflow and `--signer-workflow` that workflow edited on any branch and
  dispatched there. Even with both, a `v*` tag pushed on an unreviewed commit
  runs that commit's `release.yml`, so the docs say the check rests on who can
  push tags.

- A PASETO token checked on a clock other than its signer's (a VM, archil or
  sandbox guest checking the pool's, the control plane checking a guest's)
  backdates IssuedAt and NotBefore both, by a named skew. Backdating
  NotBefore alone tolerates no skew: paseto's ValidAt rejects a token issued
  after the verifier's now. It has been fixed four times: `pkg/poolauth`,
  `server/internal/auth/poolagent`, `proxy/control_auth.go`, and the pool's
  sandbox-agent tokens (`poolToken`, #2067).
- Keep changes scoped to the package responsibility.
- A new shared root-module package goes under `pkg/`, not at the repository
  root; the root holds only components and `internal` (`DESIGN.md`, root module
  package map).
- A repostd bump compares the old and new versions' rules and starter files,
  not only what `go tool repocheck sync` rewrites. Sync leaves the Taskfile,
  `.repocheck.yaml`, and this repository's own text alone, and nothing reports
  a waiver that no longer matches a finding. The bump for #2976 left an unused
  `adr.files` waiver, and a `sync` description that promised an ADR index.
- Moving a directory: check backticked paths as well as markdown links, in docs
  and comments alike, and check that a backticked `a/b` is a path at all before
  rewriting it. The move to `pkg/` missed `api/model/DESIGN.md`'s backticked
  `../../sandboxconfig/DESIGN.md`, and rewrote the GitHub labels
  `platform/windows` and `platform/macos` because they looked like paths.
- A paste's bracketed-paste markers are stripped until none is left, not in
  one pass, and in one linear scan, not a pass per layer: taking one out of
  `\x1b[20\x1b[201~1~` joins its two sides into another, which ends the paste
  early and runs the rest as typed, and a pass per layer is quadratic in a
  clipboard a box can fill (OSC 52). termpane's `stripPasteMarkers` cuts a
  marker off the output's tail as it forms, and sandbox-agent's
  `shimruntime.BracketPaste` does the same for the shim's and rex's input.
- Renaming an identifier a doc cites (a function, a type, a field): grep for
  the old name across docs, `REVIEW.md` notes, Dockerfile comments and code
  comments, not only the Go callers the compiler finds. Renaming
  `agentlayer.AgentLayer` to `ExtractAgent` left five citations of the old
  name, a review note among them, pointing at code that was gone.
- Removing or renaming a CLI command: grep comments and docs for the bare verb
  too, `pkg/` included. A grep for the program name and verb together missed
  "push and apply" and "the apply report", which outlived the `apply` command.
- A generator `go tool task generate` runs writes its output through
  `pkg/genfile` (`WriteFile`, or `SyncDir` for a tool that writes a whole
  directory, as `api/internal/genogen` does for ogen), never `os.WriteFile`
  or a tool's own clean-then-write: a rewrite of unchanged content still shows
  the hooks a modified or deleted file and sets off every hook over it. A
  generator not written in Go cannot import it and keeps the same rules
  itself, as `scripts/build-harness-settings.mjs` does (`writeIfChanged`); a
  change to one is made to the other.
- A hook in `.discobox/hooks` that lists the inputs of what it runs
  (`30-generate.sh` for `task generate`) is changed with them: moving one,
  adding a generator, a `//go:generate` line or a file a generator reads,
  updates the pattern in the same change. `test/repohooks` fails on a listed
  entry that matches no tracked file, never on an input left out. The
  generate hook watched three directories that no longer existed, and never
  fired, until #21.
- A websocket keepalive must not call its peer dead for a ping left
  unanswered while this end was not reading or was backed up behind its own
  write. coder/websocket reads a pong only inside a `Read`, and gives every
  ping and pong it writes five seconds to take the connection's one writer,
  closing the connection when one that took it stalls that long; behind a
  data write blocked on a peer that is not reading, a ping fails and an
  automatic pong fails the `Read` that answered it. An end that carries data
  both ways uses `pkg/wskeepalive`: it marks its reads and data writes on the
  `Watch`, passes `Watch.AnswerPing` as `OnPingReceived`, and runs
  `Watch.Keepalive`; a probe of its own (`execstream.Prober`) sends nothing
  while `Watch.Writing()` and returns `execstream.ErrProbeSkipped`. A
  declined ping is gone for good (coder/websocket sends no pong for it), so a
  ping whose window was busy at any point is given up, never carried into the
  next window and judged there; carried, it called a live peer dead. Change
  the rule in `pkg/wskeepalive`, never in one end: the exec attach's two ends were hand-kept
  copies, and the sandbox agent's got it wrong (#1408) while the CLI's kept
  only the read half (#1268) until #1680. An end that only reads data may
  count no missing pong at all, as `pkg/wstunnel` does. No write pending does
  not mean the next frame will not block: a write returns once the kernel has
  its bytes, and a full send buffer stalls the next ping or pong into that
  five-second close with nothing pending (#1695). Nor is a read waiting the
  moment after the reads were stopped idle: TCP may hold back a segment it
  dropped meanwhile for about as long as they were stopped, its peer's write
  still pending, so `Watch` judges an unanswered ping only once the read has
  waited the stops' sum since the peer last answered (capped at 2 minutes;
  #2375). The time before the first read is a stop like any other: the
  peer's writes back up from the moment the connection is open (#2662). Sum
  the stops: a slow drain is many short ones, and TCP backs off
  through them all. Give every read the whole grace: the quiet follows the
  first bytes drained. Never hold the ping itself back for the grace: only an
  answer resets the sum, and a busy stream's sum outgrows the wait between
  its reads, so held-back pings would stop for good. A relay's end toward a
  client is such an end too, though it only passes on what another
  connection sends: the Rex hops (`pkg/rexrelay.Client`) were written with a
  keepalive of their own that dropped a client backed up behind the relay's
  writes, the third hand-kept copy.
- An exec attach's keepalive is in-band where both ends agree it
  (`pkg/execstream/keepalive`, ADR 26-11-24-684): its frames queue with the
  data and nothing about them has a deadline, which is the only way a paused
  client's full send path stops ending the attach. Keep it that way: no
  websocket ping, pong or close on an agreed attach while the peer is alive
  (the agent leaves the close to the client after the exit), every frame
  through the one frame writer, the lock held for one frame and never across
  a read, and a peer judged only by a read that waited with nothing arriving,
  with the stall grace above on top. A pong judges nothing, and it clears only
  the stops counted before its ping was written, not the whole sum as a
  websocket pong does: it queued behind the peer's data, so it does not say
  nothing is backed up. The two keepalives' graces are kept apart on purpose;
  a change to the stall rule is made to both, each with its own reset. Change
  the rule in that package, never in one end. An agent end's `Close` after
  the exit does not close the connection, since the host stream closes the
  conn it served (the rex attach closed it under a paused client before
  that): it returns at once and leaves the connection open until a read of
  the client fails, draining the client itself meanwhile, never handing a
  caller a frame, so a client's close is read even with no caller reading.
  `Close` returning is not the wait: the agent's handler must not return
  before the client's read has failed (the host stream's `Attach` waits for
  its reader; `bridgeFrames` for its input copy). The `Conn`'s context is the
  request's, which net/http cancels once a hijacked handler returns, and that
  closes the socket under a paused client, as the rex attach once did.
- A hop that carries a Rex client's requests to a box's rex passes on only
  what `pkg/rexrelay.Refused` lets through: the methods `Forwarded` lists,
  each terminal method by its own name, a `block.method` only for a block
  method on the same list, and a `block.event` only for an event type the
  box's route records as input (`blockEvents`: key, paste). Both hops, the
  project endpoint and the box's route, apply it. Never all but a refused
  few, nor a whole namespace or a method that names another: rex is not
  pinned, and a method a later rex adds, or one that reopens a block
  (`client.undo_close`), would start a program outside any exec. It reads a
  request's payload as rex does, by exact keys, from the canonical form it
  passes on (`rexrelay.ReadRequest`, `Lookup`): a struct decode matches keys
  in any case and keeps the last of a key given twice, so a payload carrying
  `args` and `Args` typed into a terminal unrecorded.
- A file or tree something trusts after a hard stop (a record, a marker, a
  key, a cache entry, a harness's settings) is staged and renamed through
  `pkg/fsdurable`, in every module, and so is any staged write that syncs at
  all: `fsdurable.WriteFile` for bytes in hand, `fsdurable.Create` (or
  `CreateIn` through an `os.Root`) and `Commit`/`CommitNew` for one streamed,
  chmodded, chowned or checked first, `fsdurable.Symlink` for a link; never
  `os.CreateTemp`, a hand-written `Sync` and `os.Rename`. A staged tree is
  synced before its rename (`SyncTree`, or `SyncDirs` when its files are
  durable already), as is whatever a record or marker vouches for before the
  record. A listing or cleanup of a directory with staged writes in it knows
  `fsdurable.IsStaged` names. A sync that failed is never retried as proof:
  a second fsync after a failed one can succeed over data the kernel already
  dropped, so `File.Commit` keeps a sync failure final and a caller stages
  the write again. The same write-then-rename was hand-written, and
  half of the copies synced nothing, in the sandbox agent, the pool agent, the
  libkrun driver and four `pkg` packages (#1113), and a hard stop of a pool's
  host keeps an unsynced rename and loses its data. A rename that only keeps
  a reader from seeing half a file, of something nothing trusts across a hard
  stop, needs neither. Two staged writes that would otherwise qualify are
  exempt: a directory on memory (`rawsecrets`, which refuses any other), and
  a user's own output under an in-progress name the program reports (the
  CLI's export to `<file>.partial`).
- Changing how a sandbox is named on screen (`sandboxmeta.Name` and `Title`,
  `model.Sandbox.ListedName`, `Activity` and `DisplayName`) also updates every place that
  tells a person or an agent the rule, most of them off the change's path: the
  `SandboxMeta.name`, `Sandbox.name`, `Sandbox.activity`, `displayName` and
  `SandboxEventData.name` descriptions in
  `api/openapi/server.yaml`, the `Meta.Name`
  comment, `writeSandboxName` in `cli/internal/cli/rename.go`, `sandboxName`
  in `cli/internal/cli/output.go` (its rule for a server from before `name`),
  the names the adoption card shows (`describeAdoption`'s `ChildName` and
  `RequesterName`), the root `DESIGN.md` package-map rows for
  `pkg/sandboxmeta` and `pkg/programstatus`, each harness `DESIGN.md` that
  says what its title becomes, the comments on
  the console's `windowTitle` and `paneName`, the rename dialog in
  `cli/internal/tui/DESIGN.md`, the in-box `discobox` and `discobox-monitor`
  skills (`sandbox-agent/features/core/skills/`; the monitor's names a
  watched box by the event's `name`), the `discobox events` line in
  `cli/DESIGN.md`, and the status
  line of every ADR the rule supersedes. The rule has changed four times, and
  each change left some of these describing the rule before it.
- Whether a name or title is shown is `sandboxmeta.Shown`, which `Name` uses.
  Code that must agree with what is shown asks it, never tests the name
  itself: the store's old `GivenName() != ""` kept counting an ID-spelled
  name as a name after `Name` stopped showing it, and dropped the window
  title of the box the listing then fell back to (`model.Sandbox.Named`).
- A new rule for a sandbox's meta (`sandboxmeta.ValidateName` and the rest)
  holds for meta being given, never for meta already recorded: a file that
  breaks it is refused whole by `Parse`, and the box's meta can then take no
  change at all while the server keeps showing the copy it last recorded
  (`reportedMeta`). Tighten what `Validate` and `Apply` refuse for a value
  being set, keep `ValidateRecorded` reading what was written before, and
  make what is shown pass over the recorded value the rule now refuses (as
  `Name` does an ID-spelled name).
- A box's name (`Sandbox.name`) never holds what its program is doing, which
  is its activity (ADR 26-11-19-075): never join the two into a value that is
  read back as a name, matched against an argument, or prefilled into the
  rename dialog (`askRename`), where a word added to it writes the msg into
  the box's name for good. The `displayName` the server still sends is that
  join, kept for readers of the joined form; nothing in this repository reads
  it, and `sandboxName` works out the name for a server from before `name`
  by the server's rule, never from `displayName`.
- Retiring a concept: grep every `DESIGN.md`, `REVIEW.md`, `AGENTS.md` and
  skill under `.agents/skills` for it, and the shared skills in the
  discobox-ai/skills repository, not only the docs on the change's path.
  A doc off that path goes on describing what no longer exists, and an agent
  follows it: retiring harness images left `AGENTS.md`, the pools design and
  several verify recipes naming targets and images that were gone. Grep for
  the concept's other words as well as its name: removing Discobot left two
  docs describing its "asserted" users, which a search for "discobot" misses.
- Deleting or renaming an ADR (a declined one is marked `Rejected` and kept,
  `docs/adr/README.md`; delete one only on the owner's word): grep the whole
  tree for its bare number and its `§` citations, not only its links. Each
  ADR that cites it gets a note naming the commit that last holds its text;
  a code comment, `DESIGN.md` or `REVIEW.md` drops or replaces the citation.
  `adr:check` sees only inline links in `docs/adr`, so the rest go on
  pointing at a file nobody can find.
- Preserve desired-state reconciliation semantics for orchestrated resources.
- Persist accepted intent and resource changes in the same transaction as the
  reconcile dirty mark that drives them (`MarkDirtyTx`); there is no separate
  job queue.
- Do not let provider/runtime code depend on the public control-plane API DTOs
  in `api/gen` and `api/model`; use provider/domain-owned types at that
  boundary. Pool-local generated client/DTO packages (`pool-agent/api`) are
  not public control-plane API DTOs and may be used where pool-agent HTTP API
  calls or pool-local runtime contracts are the package responsibility.
- Prefer short-lived tokens and explicit key ownership for auth flows.
- A CI job that builds what a tag publishes never reads a build cache that a
  pull request can write. Go trusts what `GOCACHEPROG` returns for a key, and a
  pull request's test code runs with that cache's credentials, so it can plant
  compiled packages a release would link. `.github/actions/task` keeps Depot
  Cache only for `pull_request` events and pushes to a branch, by event rather
  than by ref: `main-build.yml` publishes from a run whose ref is `main`, so a
  rule by ref would hand it the cache, and choosing by event keeps a trigger
  added later off it too. A release path that skips that action has to turn
  it off itself.
- A CI job that runs code this repository does not pin (a vendor's install
  script, say) runs on a GitHub-hosted runner, never a Depot one copied from
  the job beside it: root there reaches the runner's Depot Cache credential,
  and what it writes is trusted by later builds that read the cache. A job
  that starts a box on the runner's own Docker is such a job: the box's
  features run vendors' own installers as root, in a privileged container.
  `ux-smoke` still does this on a Depot runner (#2955). Don't copy its
  `runs-on`.
- A Taskfile target the macOS or Windows CI job runs (`ci:darwin`, `ci:test`,
  `release:build`, and what they call) uses only Go, `go tool`
  dependencies, git, and what the runner image ships (on Windows, Git Bash).
  Those jobs have no Nix devShell (ADR 26-11-02-173), so a target reaching for
  jq, shellcheck, bats or node works in a developer's shell and fails, or finds
  the image's own version, in CI.
- A CI script that needs root calls `sudo -n` when it has no terminal, and
  plain `sudo` when it has one. The fix it prints for a refused step must work
  when followed word for word: run in a terminal, as the user it names. A
  macOS job can land on a self-hosted Mac without passwordless sudo
  (`scripts/darwin-sandbox-dirs.sh`). There a bare `sudo` fails the job on its
  password prompt, and a `sudo -n` probe would refuse the hand run meant to
  prepare the Mac.
- A check added to CI that reads anything under `docs/` (a Markdown lint, a
  link check, a test of `docs/public`) is added to `ci:docs` too. A pull
  request that changes only `docs/` runs `ci:docs` and skips every other job,
  so a check reachable only from `verify`, `ci:test` or `ci:check` lets such a
  PR pass and fails the next push to `main`. Nothing enforces this.
- A CI job gated on `changes` uses
  `!cancelled() && needs.changes.outputs.code != 'false'` so a failed
  `changes` job still runs the code checks. A skipped `changes` job allows
  main pushes and merge groups through and skips all jobs on an ignored pull
  request label event.
- A workflow's concurrency group keys eligible pull request runs on the
  pull request number. An event on a merged or closed PR can have the base
  branch as `github.ref`, so grouping by ref alone let a label event cancel
  main's push run (#1271). Ignored label events use a per-run group so they
  cannot cancel active or pending CI.
- A run that publishes is never cancelled: a cancelled one leaves a release
  half made. That takes two things. `cancel-in-progress` is `false` for it
  (or `${{ !startsWith(github.ref, 'refs/tags/') }}` when the workflow's
  other runs should cancel), which stops a newer run cancelling it in
  progress. And it has a group of its own, one per release: GitHub keeps one
  pending run per group and a newer run replaces it whatever
  `cancel-in-progress` says. A tag push is grouped by its ref; `release.yml`'s
  dispatch by the tag it names, which is the ref it must run off.
  `promote.yml` (`release` events) shares one group, which is safe only
  because each run recomputes from the newest blessed release.
  `main-build.yml` shares one group on purpose (ADR 26-11-16-249 §3): a
  newer green commit replacing a pending main build is the coalescing it
  wants, and a pending run has published nothing. Only a run that will build
  may join it; any other (a cancelled or failed CI run, a dispatch off
  another branch) gets a group of its own, or it would replace the pending
  build and then skip, leaving main unbuilt. Its `if` and its group's
  expression state the same condition.
  `test/cichanges` checks the tag-triggered workflows (`on.push.tags`),
  `ci.yml` and `main-build.yml`, not the rest.
- A Taskfile target that must force an environment variable sets it on the
  command (`VAR=value go tool task <target>`), never as a task's `env:`. Task
  lets a variable the caller already exports win over `env:`, so a forced
  `GOPROXY=off` there was silently ignored on any machine that exports one.
- An environment variable a CI step or job exports around `go tool task`
  either is a Taskfile input, named for the variable it sets (`RELEASE_TAG`),
  or is named so no Taskfile variable could share it (`DISCOBOX_CI_…`), or is
  unset before Task runs. Task hands every environment variable to its
  templates, so one named like a task's variable fills it wherever the task
  leaves it unset: the task action's `TARGET` became `release:image`'s
  Dockerfile stage and failed the release's images job.
- A Dockerfile's `FROM` that names the target platform
  (`FROM platform-${TARGETOS}`) uses BuildKit's builtin TARGETOS/TARGETARCH,
  never one declared in the global scope (`ARG TARGETOS` before the first
  `FROM`). The older Dockerfile frontend the release's depot builders run takes
  a bare global declaration as an empty value over the builtin, so the stage
  name became `platform-` and failed the Main build's images job (#1803). A
  local `docker buildx` build passes either way; only the release shows it.
- A client's patience with something the server bounds comes from the
  server's bound plus a margin (`health.PoolUpgradeWait`), never from a
  constant that happens to equal it: with no margin the client times out on
  the eve of the server's own answer (ADR 0069 recorded the same mismatch the
  other way round).
- A constructor that starts a goroutine reading into an object takes its own
  claim on that object first. `wstunnel.Client.DialNew` started a tunnel's
  reader before claiming its stream, so a server closing at once left nothing
  to claim, and it returned a nil stream with no error.
- The moby client in every module stays at v0.6.3 or later. Before it, a
  hijacked call (`ExecAttach`, `ContainerAttach`, `DialHijack`) used its
  context only to dial, and then waited for the upgrade with nothing tied to
  it, so a daemon that accepted the call and never answered held it for
  ever (#1361). Never work around such a call by racing it against its
  context in a goroutine: whatever is left blocked keeps its goroutine and
  socket for good. The call has to end by itself when its context does.
- An ADR names, in its `Status` and its index row, every section of an
  accepted ADR whose decision it reverses or narrows, and its "what stays"
  claims are checked against those sections. Read the ADRs that the touched
  code and design docs cite before writing the header: a proposal that
  reversed several accepted decisions without naming them was the most
  common finding in its review (ADR 26-10-16-423).
- The image watcher never rewrites what a published development manifest
  names. It publishes the manifest and `.env` only once a whole pass has
  built, so whatever a pass rewrites before a later build fails stays named
  by the manifest still in force: a bundle layout overwritten in place left
  the server refusing its own platform, the layout holding another digest
  than the manifest named, until a pass succeeded. Name the output by its content and remove a
  superseded one only after the manifest replacing it is out.
- A test server on a fixed port that counts what reaches it must ignore the
  sandbox-agent's port probe (`User-Agent: discobox-sandbox-agent (port probe)`).
  It is asked `HEAD /` once, or twice if it sends no bytes within a second
  and still listens three seconds later. Undeclared listeners in the ephemeral
  range are listed without a probe. This repository is worked on inside a
  sandbox, so an unguarded fixed-port counter is a flake that only fires there. See `sandbox-agent/ports/probe.go`.
- No file may carry a build constraint that excludes darwin, linux, and
  windows together (`!darwin && !linux && !windows`). An editor's gopls opens
  such a file in an `aix/ppc64` view, the first port its list has left, and
  type-checks the whole workspace for aix, failing on `syscall.Flock` and
  `modernc.org/libc`. Nothing here builds for another OS, so write the
  darwin, linux, and windows halves and no fallback.
- A `date-time` query parameter that a reader pages by needs
  `x-ogen-time-format: 2006-01-02T15:04:05.999999999Z07:00`. ogen's default
  encodes it with `time.RFC3339`, whole seconds. An upper bound truncated below
  a page's oldest record skips the rest of that second; a lower bound truncated
  below a page's newest re-reads the page, and when one second holds more than
  a page the reader never gets past it (the audit lists' `until` and `since`).
- An ordering a client recomputes from what the API returns uses only the
  precision the API carries. A `date-time` in a body is whole seconds (ogen's
  RFC 3339); `pkg/bindingplan` once ordered bindings by the stored
  nanoseconds on the server and by those whole seconds in the CLI's preview,
  so two bindings made within one second were kept one way and previewed the
  other.
- A binary embedded from a gitignored `artifacts/` directory (the server's
  guest relay, the Linux CLI's clipboard helper) builds without it by design,
  so a fresh checkout compiles. That makes a release without it silent:
  every such artifact gets a check in `release:verify` that the release
  binary's own architecture has one.
- Update package-local design docs when changing architecture or data model.
- A machine a hosted provider creates for discobox is created with what the
  provider gives a machine by default switched off: a hosted VM may come with
  the provider's CLI and a token that acts on the account or org, credential
  helpers, and network peers it can exec or copy into, and some of it can be
  set only at create. On boxd a machine that is not `isolated` has all of
  these. A sandbox machine — created by the pool agent — is always isolated
  as its driver carries a pool (`sandboxruntime.PoolFencing`): on a driver
  that fences on networks, stripped and on a network shared only with its
  pool's machine; on one that fences at its provider's edge, holding nothing
  of the account, on no network, its fence closing DNS and its URL answering
  only the edge's credential (ADR 26-11-16-619 §1). Its forks and restores
  keep that. The pool's machine is the one exception, because boxd peers
  isolated machines only with non-isolated ones, and it is on that network
  alone. A sandbox machine that kept them could reach its pool's machine and
  the provisioning key there (ADR 26-10-23-551 §4).
- An ADR's `Status` line that gains a later ADR's note gets it inside its
  parenthesis, before the `)` that closes `Accepted (`: appending after that
  `)` leaves the note outside it and a stray `)` at the end, and one change
  made that mistake on three index rows (ADR 26-10-23-551). The index is now
  printed from those lines (`go tool task adr:index`), so the mistake shows
  there.
- A change that adds an index table, or a list of ADRs, to
  `docs/adr/README.md` brings back the conflict every open ADR PR hit when
  another merged. The index is printed from the ADR files instead.
- Import `pool-agent/vmtest` only from `_test.go` files, in any module.
  `RunFakeGuestIfInvoked` turns the running binary into disco-vm's fake guest
  agent when its first argument is `guest`, and that agent runs whatever exec
  requests reach its listen address as host processes. In a shipped binary
  (the pool agent, the server) that is a host-exec backdoor one argument
  opens, and nothing in the build refuses the import, so a review has to.
- When the dead-code check flags a function whose last caller went with a
  retired concept, remove everything only that function fed — a type, a field,
  a branch that reads it, a helper only its tests still call — not just the
  function it flagged. The check counts tests and a branch that can never fire
  as callers: deleting only `NewStatusErrorOfKind` left the whole problem-kind
  mechanism and `secrets.Redact` in place, unreachable from anything real
  (ADR 26-10-27-880).
- Retiring a field of a persisted model checks `pkg/` for what only that field
  used: a shared type, its constructor, its comparison and its error stay
  compiling because a test or a discarded return still names them, and the
  dead-code check counts a discarded return as a caller. Retiring a harness's
  platforms left `platform.Set` alive only through `publishedImage`'s return
  its one caller threw away, and the harness's kind left `platform.PlaceKind`
  and `KindMismatchError` comparing a hard-coded `OCI` (ADR 26-11-01-122).
- A skill's (or doc's) claim about what a credential's routes allow or stop is
  checked against what each route actually matches, not against what the
  skill means to do with it: a REST route reads no body, so `PATCH …/pulls/*`
  can close a PR as well as edit its body; a GraphQL mutation's arguments are
  not routed, so `updatePullRequest` closes PRs and every node-ID mutation
  acts on any repository the token can write; `graphql=query` reads every
  repository the token can see; and a git push route is held to a repository,
  never to a ref. A skill once told approvers "nothing that closes is routed"
  over `updatePullRequest`. Say what the routes stop and what they do not,
  and keep repository-scoped writes on REST where REST has them.
- A route a skill tells the agent to ask for names its repository in the
  path (`api.github.com/repos/OWNER/REPO/...`), never only in a query the
  agent writes: a route matches no query, so `GET api.github.com/search/issues`
  searches every private repository the approver's token can read, whatever
  `q=repo:` the skill meant. The issue-reporting section of the `discobox`
  skill once asked for exactly that as a fallback.
- No ADR number or reference in user-facing text: OpenAPI descriptions
  (`api/openapi/server.yaml`, `pool-agent/api/openapi/pool.yaml`) and the code
  generated from them, model `doc:` tags, CLI help, error messages, and console
  text. The spec is the API's documentation and is user facing (owner, PR #549);
  an ADR is history for this repository's developers. Say what the thing does,
  in plain words. ADRs are cited in code comments, `DESIGN.md` and `REVIEW.md`.
- An OpenAPI schema that extends another is written out whole, never as an
  `allOf` over a schema with `additionalProperties: false` (as nearly every
  schema in `api/openapi/server.yaml` has). JSON Schema checks each `allOf`
  branch on its own, so the base refuses every field the extension adds. ogen
  does not catch it, and nothing checks a schema that no operation references,
  such as an event stream's data. Pin the copy to its base with a test instead
  (`WatchedExec`, beside the sandbox agent's watch).
- A response field that a reader can do without, such as advice beside a
  status, is a plain string in `api/openapi/server.yaml` when another
  component chooses its values, such as a pool agent that may run newer than
  the server. List its values in the description. A generated client checks
  every enum it decodes, so a value added later fails every current CLI's
  read of the whole response, though the CLI could act without the field. A
  status the client must act on stays an enum: an older CLI cannot act on a
  status it does not know, and a newer server explains the failure
  (`cli/DESIGN.md`). A bound pull's source `answer` was first written as an
  enum. The same trap is noted for the sandbox agent's responses in
  `sandbox-agent/REVIEW.md`.

- Required real-box smoke tests retain each command's output even on timeout,
  and collect sandbox container logs before purging boxes. Cleanup must not
  overwrite the failure evidence it is meant to preserve. Adoption tests use a
  sandbox-created child and assert a nonempty creator: comparing absent
  creator IDs cannot detect a regression that clears one.
- The UX smoke run's builder choice is pinned twice: in `test/ux-smoke/run.py`
  and in its unit test, `test/ux-smoke/test_runner.py`, which fakes every
  command the choice runs. `ci:ux-smoke` runs the unit test first, so a change
  to how the smoke picks or prepares its builder changes the fake in the same
  change, or CI fails before the smoke starts.
- `test/e2e/ci.py` calls the functions of `test/ux-smoke/run.py` and
  repeats the steps of its `main()`: the builder choice, the manifest, the
  server's environment, and the list of built-in harnesses. A change to those
  steps in `main()` is made in `ci.py` too, until #2534 gives them one owner.
  No pull request runs the end-to-end CLI tests because `run.py`, `ci.py`, or a
  helper in `test/e2e/cli` or `test/e2e/testcli` changed. The first run is the
  one after the next main build, so run `go tool task ci:e2e:cli` before the
  merge. A change to `ci.py` needs a second run with `VERSION=main`, because the
  runs on main install a published build and never build from source.
- The run that starts after `Main build` never uses
  `github.event.workflow_run.head_sha` as the commit that was built. `Main build`
  is itself started by a `workflow_run`, so its `head_sha` is the newest commit on
  main at that time. The commit is `revision` in the build's release manifest.
- A test in `test/e2e/cli` waits with a helper, such as `waitState`, after a
  command that changes a box's state. The command returns before the state
  changes, so a check of `ls` right after it passes or fails by chance. After a
  box that was stopped starts again, the helper is `waitRestarted` and not
  `waitReady`: the server keeps what the box's agent said before the stop, so
  `waitReady` can pass at once.
- A test in `test/e2e/cli` that uses a box's terminal makes the box with
  `newShell`, not `newBox`. A box starts its terminal after it is ready, and
  `discobox capture`, `send`, and `send-key` fail until the terminal is up.
  After `newBox` they pass or fail by chance.
- A test in `test/e2e/cli` that uses a box after a shell in it exits runs that
  shell with `newTerminal`. The box stops after its first shell exits. The
  stop can come at once or up to 15 seconds later, so a test that uses the
  first terminal after the exit passes or fails by chance.
- A test in `test/e2e/cli` that checks that no event comes waits longer than
  15 seconds. The pool agent asks a box's agent for its state that often, so
  a check made sooner passes even when the event is on its way.
- A helper in `test/e2e/cli` never hides a CLI command that failed. A cleanup
  or a wait that tries again after an unexpected error still fails the test,
  or a server that sometimes answers 500 passes with no trace.
- A test in `test/e2e/cli` that checks that a time did not change compares the
  full value from JSON, never the text the CLI prints. The CLI rounds to the
  minute, so a comparison of the text fails when a minute passes and misses a
  change of seconds.
- `test/e2e/upgrade` runs the CLI of the old release as well as the new one, so
  it uses only commands and flags that both have. `discobox ls --archived`, for
  one, is not in v0.20.0. Its cleanup can run on either release.
- `test/e2e/upgrade` installs with the install script and has `discobox ls` start
  and replace the server, as `docs/public/getting-started.md` tells people to.
  It never runs `discobox-server` itself, which would skip the replacement. Its
  other commands set `DISCOBOX_SERVER_AUTOLAUNCH=false`, or the next command
  after a server crash would start a new one and hide the crash.
- The cleanup of `test/e2e/upgrade` never overwrites a file that a phase
  wrote. It waits for the server's health too, and once replaced the answer kept
  from the upgrade with its own.
- A failure in `test/e2e/upgrade` names what the test got and what it wanted.
  A check that fails only because an earlier one did is skipped instead, so that
  the summary lists each problem once.
- A helper that `test/e2e/cli` and `test/e2e/upgrade` both need goes in
  `test/e2e/testcli`, never in both.
- `scripts/live-run-ci.sh` copies the UX smoke's bundle build, builder choice
  and manifest from `test/ux-smoke/run.py`, and nothing tests the copy: it
  runs only in the daily Live providers workflow. A change to the smoke's
  bundle set, builder or manifest version changes the copy in the same
  change, or the next scheduled run fails against a live provider.
- In `live-providers.yml`, a secret goes in the `env:` of the `run:` step
  that uses it, never of a `uses:` step or the job: a composite action hands
  its environment to every step inside it, and `.github/actions/task` may run
  its target twice (`test/cichanges` checks this). A new workflow with keys
  to a paid account does the same.
- A public artifact names the files it uploads. A pool journal or terminal
  capture holds whatever a program wrote there: boxd's exec runs through
  `sudo`, which logs each command line with its variables.
- A process a script or a Go test backgrounds and still needs after an interrupt is
  started with `setsid`, as `scripts/live-run-ci.sh` starts its server. The
  shell starts a background job with SIGINT ignored, but a Go program that
  calls `signal.Notify` takes it again, so Ctrl-C reaches it with the group.
- A stand-in command answers only the subcommands the pinned component has.
  `test/liverun`'s `disco-vm` went on answering `cache ls` after disco-vm
  dropped it, so the tests passed while every real run failed its teardown.
- A restart regression proving a running terminal program survived checks its
  process state, such as a nonce kept only in its shell's memory. Terminal IDs
  survive an in-place relaunch, so an unchanged ID and running status cannot
  distinguish recovery from a replacement program.
- A live check of a boundary (`scripts/live-run.sh`) passes only on what its
  probe observed at that boundary. A probe that failed on the checking side
  (the checking box's own egress or DNS refusing it, a timeout there, no curl
  in the guest) proves nothing, and is a failure or a check for a person,
  never a pass: otherwise the run meant to show the boundary holds reports it
  holding untested. No connection passes only where the probe runs inside
  the boundary under test, as the guest's probes around its fence do, and
  then only when the probe shows no connection was made, or that the fence
  refused it: boxd's fence accepts TCP and closes TLS at the ClientHello
  (curl 35), so that refusal passes, and only while an address no server
  answers from (192.0.2.1) is refused the same way. A baseline that can be an
  origin (the allowed host) cannot tell the fence from a fence that forwards
  every connection; and any other failure after a connection (a certificate,
  an empty reply, a reset, a timeout) may be an origin's, never a pass.
- A live-run step reports `GAP` only for the exact provider fault that an open
  issue describes, after its probe has seen that fault. A probe that did not
  start or got no answer is `CHECK`, which fails the run. A setup failure
  prints the error of the command that failed. The port token step once threw
  that error away, so its broken listener went unexplained (#2762). When the
  issue closes, the step's `GAP` becomes `FAIL` again.
- A live-run step removes every URL from `disco-vm exec`'s error output before
  it reports that output. On archil, a failed connection's error quotes the
  signed URL that runs a process in the guest, and the job log and the report
  are public.
- A script that takes port 7302 from a sandbox's agent stops
  `discobox-sandbox-agent.path` together with `discobox-sandbox-agent.service`.
  The path unit starts a stopped agent again at once, because
  `/etc/discobox/sandbox.json` is still there. Starting the path unit brings
  the agent back.
- A live check of an inbound path probes where the path is, not only the
  URL the driver reports. A driver stops reporting a URL it has closed, but
  what it closed can still answer there: boxd keeps a sandbox machine's
  default proxy, locked to port 0, at its name in its zone. Probing only what
  `disco-vm url` printed never reached it, and the step could not tell a
  closed proxy from an open one. A proxy's refusal (boxd's 502) passes only
  while the guest listens where an open proxy would forward: an open proxy
  forwarding to a port nothing listens on answers the same 502.
- A test's stand-in for a real component (a stub CLI, a canned probe answer)
  answers what that component sends, read from its code, never what the code
  under test expects. The live run's first stand-ins had the proxy answer a
  denied CONNECT with 403, which it then never did (it closed the
  connection), and so passed a check the real proxy would fail. It does
  answer 403 now; a stand-in follows that change with the proxy's code.
- A live-run branch keyed on a response header (`x-boxd-proxy`, `server`)
  has a case whose curl stand-in writes that header, CRLF-ended as curl's
  `-D` file is. The stand-in once wrote no headers, so the header branch for
  boxd's bot-protection challenge was never reached in a test, and `server`
  carried curl's trailing CR in every real report unseen.
- A script or test that waits on a box reads `.runtime.displayState`, the
  server's one composition, never `.runtime.state` (existence: `ready`,
  `failed`) or `.runtime.runtimeState` (power) alone or combined by hand.
  The live run's `snapshot-start` waited for `.runtime.state` to read
  `running`, which it never does, and its stand-in answered that same wrong
  shape, so the suite passed a step no live run could (#1595). Power alone
  is no better: it reads `running` while the box's required setup still runs
  or has failed.
- A live-run probe that says "through the proxy" requires both what shows the
  request went through it: a proxy in the guest's environment and the
  proxy's CONNECT 200, not only an answer. A check shared between two paths
  keeps every condition either caller relied on: folding the on-demand
  egress check into the warm path's dropped those two, which the warm path
  covered with its probes around the proxy and the on-demand path did not,
  so an answer from around the proxy passed as one through it.
- A function local in `scripts/live-run.sh` never takes the name of a global
  its exit trap reads (`started`, the ids it cleans up): a run stopped while
  that function runs has the trap read the local. The on-demand step's
  timers were named `started` and turned the report's start date into a
  count of seconds.
- A script that CI runs in `nix develop` stops exporting the variables it
  inherits and assigns, as `scripts/live-run.sh` does at its top. `nix
  develop` exports `out` and `name`, and Bash keeps an inherited variable
  exported after an assignment. The live run read a long pool journal into
  `out`, and every later command, the cleanup's included, failed with
  "Argument list too long" (#2719).
- A script that CI runs in `nix develop` never calls `compgen`. The Bash there
  is built without it. List the environment with awk's `ENVIRON` instead.
  Assign the list to a variable before a loop reads it, as
  `scripts/live-run.sh` does. Under `set -e`, a failed assignment stops the
  script. A loop that reads the listing from a `< <(...)` substitution, or a
  listing that ends in `|| true`, carries on when the listing fails.
- A Go test that passes a repository script to `bash`, `sh`, or `node` also
  reads the script itself, and the files the script loads, with `os.ReadFile`.
  Go reuses a cached pass until a file that the test process opened or checked
  changes, and it does not see the files that the shell or `node` opens.
  `test/liverun` reported `ok (cached)` after an edit that broke
  `scripts/live-run.sh` (#2783). `harness` did the same for its `capture`
  scripts (#2855).
  Go also ignores files outside the test's own module, even when the test
  reads them. A test that runs a script from the root `scripts` directory
  therefore belongs in the root module.
- A test that matches paths the `os` package returned or logged converts them
  with `filepath.ToSlash` first. On Windows, `filepath.Glob` returns
  backslashes, and the test log records each path as it was passed, so a
  pattern written with `/` matches nothing there (#2855 review). The same
  applies to a path the code under test built with `filepath.Join`: build the
  expected value from the same path, or with `filepath.Join` (#3112 review).

- A watcher build deadline stops the whole process tree before cleanup and
  retry. Docker starts buildx as a child, and builder setup is go → task →
  docker: killing only the parent leaves an exporter able to overwrite the
  next attempt's `.partial.tar`. `WaitDelay` only bounds pipe draining; it
  does not kill descendants. Keep a non-exec child exporter in deadline tests.
- A watcher build deadline measures silence, not total time: a cold base
  image build behind a slow mirror outlasts any total budget and, cancelled,
  leaves no cache, so it would retry forever. Feed every build's stdout and
  stderr through its deadline; probes keep a total deadline.

- A watcher test that lowers the Docker deadline (`dockerCommandTimeout`)
  lowers it for every inspection and tag command, not only the one meant to
  stall; builds have their own `buildCommandTimeout`. Set it to seconds a
  loaded runner meets, never milliseconds, and wait on what the watcher
  published rather than reading after one tick. The stall itself outlasts the
  test's own time limit, or a command the deadline never cut off ends on its
  own and passes as a recovery.

- A watcher test that lowers `buildCommandTimeout` and expects a progressing
  build to survive is protected by the deadline minus the gap between the
  fake build's outputs, not by the deadline: a scheduler stall that long
  between two writes cuts the build off. Keep that margin at seconds (a 1s
  deadline over 200ms writes flaked under load). Assert the build ran past
  the deadline, or the test proves nothing about silence over total time.

- A real-box restart regression keeps its fixtures and progress markers off
  `/tmp`, which Docker sandboxes mount as tmpfs and clear on restart. Keep
  markers on the persistent root filesystem, and give a marker written by a
  declared service a directory writable by the sandbox user: the agent's
  `/var/lib/discobox` directory is root-owned.

- Render filesystem paths as escaped URLs when a development shell pins a
  socket address. Raw concatenation truncates paths containing `#` or `?`
  and rejects `%`, disagreeing with the platform endpoint resolver.
- Tests that override the default local socket through XDG or TMPDIR must clear
  `DISCOBOX_SERVER_ADDRESS` before contacting a listener. The Nix shell exports
  it, and a shutdown test can otherwise stop the developer's real server.
- Empty local IPC shorthand must not recursively resolve an address override
  that is itself shorthand. Parse that default once and reject a missing path.

- Watcher rebuilds use a fresh output on the same filesystem as the live
  executable, then rename after signing. Do not build directly over the live
  path: Go may copy in place, and a truncated file retaining its build ID can
  be accepted unchanged on retry.
- An exec attach (`pkg/execstream/host`) never puts a deadline on a pipe
  stream's output, its closing drain included, and nothing that owns a stream
  closes `Options.Done` under an attach still taking it (the shim waits out
  its attachers after its exit linger): a pipe exec has no repaint, so a
  viewer cut off loses the rest of the command's output and its exit status.
  #1261's first cut did both, with a 30s drain budget and the 60s linger.
  Only a terminal stream's viewer may be detached for being slow, and it
  recovers by reconnecting with a replay. Keep the protocol `Error` frame
  behind the output it ends, too: a client stops reading at it.
- Anything that waits for a stream's attaches to end (the shim's
  `lingerThenFinish`) relies on every attach being told to end: list the
  attachers to send `Exit` and `Close` only after `MarkExited`, so an attach
  that joins meanwhile is either on that list or finds the retained exit frame
  itself. Listing them before the output drained left a late joiner with
  neither, and the shim waiting on it for good.
- `check:ubuntu` (`scripts/ubuntu-pin.sh`) reads Dockerfiles as text, so it
  holds only what it is taught: the mirror list, Ubuntu's sources and
  `apt-get-retry` are written by `scripts/ubuntu-apt/setup` alone, which a
  stage runs by the exact two-line bind-mount `RUN` the check matches, and a
  new way of writing any of them (a heredoc, a `COPY`, a second script)
  needs the check taught to refuse it in the same change. Its first version
  accepted a stage that wrote an https list with `Trusted: yes` outside the
  setup, because any mention of the list's path counted as the setup. A rule
  for what apt reads belongs in the setup script's check (`setup_script`) as
  well as the Dockerfiles', since the setup is no longer in a Dockerfile.
  Such a check fails closed: it refuses when it finds no file to read or its
  reader fails, and passes file names NUL-separated, never through a plain
  `xargs`. `setup_script` once split a name with a space in it, awk stopped
  before reading anything, and the check passed with every rule switched off.
- A change to `scripts/ubuntu-apt` changes every image on the Ubuntu pin,
  the pool VM guest and the libkrun kernel among them: like a change under
  `vm-image/`, it needs a new `vm/v*` and `vm-kernel/v*` release before the
  next product release (`release:check-vm-pins` lists it as their input).
- `apt-get-retry` (`scripts/ubuntu-apt/apt-get-retry`) rewrites the mirror
  list for each attempt, putting it back before it exits; it reorders or
  leaves out entries and never adds one. Keep it that way. A stage's apt
  step runs `apt-get-retry update` or `install`, never a bare `apt-get`: the
  check refuses one, because a mirror mid-sync or down fails a bare one
  (#1753). An install's retry after a failure other than its download
  timing out reads the indexes again (an update from that attempt's mirrors)
  before it downloads: an install resolves against the last update's
  indexes, so retrying the download alone repeats a failure a stale mirror's
  indexes caused, three times over (#2269). After a download timeout it
  keeps them, so a slow mirror is never traded for a stale one.
- What `apt-get-retry` remembers between its calls (the mirrors attempts
  failed on, #2635) lives in `/dev/shm`, the tmpfs BuildKit gives each `RUN`
  its own of, and nowhere else: on the root filesystem it would land in the
  image layer and reach later builds through the layer cache. Nothing in a
  box may call `apt-get-retry`, since a box's `/dev/shm` lasts as long as
  the box and the record would never expire.
- `internal/filelock` locks byte 0 and nothing else on Windows, and keeps
  the holder's record past it (`recordOffset`). Every earlier holder locks
  byte 0, so another range stops excluding them, and a Windows range lock
  denies other handles reads of its bytes: the record used to be at offset 0,
  and no waiter on Windows could ever name a holder.
- A lock file can sit where other users write (`/tmp`), so `filelock` opens
  it without following a symlink and writes or believes a record only in a
  regular file this user owns with one link (not a symlink, not a hard link).
  Writing the record through a planted link truncates the file it leads to;
  believing a planted record names a pid the planter picked for the user to
  kill.
- A development service a `task` target starts on the host (a database, a
  registry) is reachable from the boxes of the dev pool: a port on loopback
  is `host.docker.internal` to a Docker Desktop box, and a container on the
  default bridge is reachable from every other one. Give it a credential made
  on its first start and kept 0600 under `.tmp`, never a fixed one, as
  `discobox-dev-ha`'s PostgreSQL does.
- A test in `test/e2e/cli` that checks a list the whole project shares, such as
  `discobox secret ls` or `discobox secret bound`, looks only at the entries it
  made. Other tests run at the same time, and `test:e2e:cli` runs against a
  developer's own `task dev` server, which can have secrets and bindings of its
  own.
- A test or `task` target that runs a Go tool's binary by its path builds it
  with `go build -o`. It never runs the path `go tool -n <tool>` prints. With
  `GOCACHEPROG` set, as on Depot's CI runners, that path is in a temporary
  directory that Go deletes before it exits. A pull request from a fork has no
  `GOCACHEPROG`, so its CI passes and `main` fails after the merge.
  `build:vet-tool` and `test/releasepublish` build theirs.
