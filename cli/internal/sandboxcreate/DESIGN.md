# Sandbox Creation

This package owns UI-independent client-side preparation and submission of
sandbox create requests.

- Frontends provide typed options; this package resolves source refs, snapshots
  dirty local workspaces, captures local user identity, captures the local Git
  authorship, derives the origin keys a folder is listed by (`OriginKeys`,
  over the root a create records for its source, `SourceRoot`), classifies
  environment and secret inputs (`-s KEY[=VALUE|=@FILE][@HOST]`: a value from
  the shell's `$KEY`, a file, or the argument, stored as an anonymous secret), parses `--bind` and `--delegate`
  (`ParseBindings`, the variable defaulting to `secretenv.Name`), resolves
  `--bind SECRET[:VAR],policy=FILE,NAME=VALUE` through `credentialpolicy` (repeat
  `policy=FILE` within one binding to merge independently parameterized files;
  inline `@ROUTE` values are mutually exclusive), builds the API
  body, and submits prompt sandbox creates.
- `ResponseError` (`problem.go`) is the one mapping of an API response other
  than the expected one to an error, for this package's calls and every CLI
  command's: a server's RFC 9457 problem stays whole as a `ProblemError`
  (status, type, title, detail, instance), so `run --machine` can report it as
  data (ADR 26-12-03-272 §4), and its text is the escaped sentence a person
  reads.
- The console and inline harness pickers use the same choice labels and
  selection rules. An agent choice sets the project default, and Shell
  supplies an override for the current box.
- Every path placed in the sandbox is judged by the sandbox's platform
  (`PromptOptions.Platform`, through `sandboxpath`; ADR 0145 §6), never by this
  machine's: where a source lands and the working root it lands under. This
  machine's account is sent only to a sandbox with POSIX ids (Linux); any other
  has one account its template provisions and refuses a user naming ids, groups
  or a home (ADR 0145 §5), so it is sent none. The frontend supplies the platform,
  read from the pool the create lands on — `--pool`'s, which the create then
  asks for (`PromptOptions.PoolID`), or the project's default pool, which is
  where the server puts a create that names none (`App.newSandboxPlacement`). A
  pool that has declared no platform is taken as Linux, which every pool from
  before platforms is, and so is the default pool of a caller the server
  refuses the project's read (a discobox creating another, which reads pools
  but not its project; ADR 26-11-23-743). A caller refused the pool's read too
  (a server from before that) naming `--pool` is refused, because the platform
  it chose is one it cannot learn.
- Skills are read here, as content, because nothing past this machine can read
  its disk (`ReadSkills`; ADR 26-10-09-395 §4). `--user-skills` reads
  `~/.claude/skills` then `~/.agents/skills`, each skipped when absent; every
  `--skills DIR` follows, in order, and must exist. A subdirectory holding a
  `SKILL.md` is a skill named after it, and the last declaration of a name
  replaces the earlier ones whole. Links are followed — a skill in
  `~/.claude/skills` is often a link into a checkout — except a linked
  directory inside a skill, so nothing loops; `.git` is left out. Reads stop
  at the first file that takes the whole request past its byte or file limit
  (a skill this one replaces left out of the count), before reading it, and
  the refusal names the largest skills read before it. The host audience marker
  is checked first, and a marked local skill is skipped with a warning.
  A `--skills` repository is not read: `SplitSkills` (`ParseSkills`) takes a
  Git URL or GitHub shorthand, `[@REF][//PATH]`, as a skills source, resolved
  like a remote `-i` but placed below home, at
  `~/.discobox/skill-sources/<name>` (`skillsSourcesRoot`), so it is never
  under the working root a discobox with no source works in. The key is
  home-relative and slash-separated on every platform; only the sandbox knows
  its user's home and expands it (ADR 26-11-01-692). It is marked
  `purpose: skills`, and its paths filed in `skillsSources` in the order given;
  one repository at one ref is one reference whatever its paths and however
  its URL is spelled (`SkillsRepository.Key`), and at two refs is refused. A
  directory takes no `@REF` or `//PATH`: its skills are read as they are, and
  one whose own name holds `@` or `//` is that directory when it is there. A directory is content whether or not it is a checkout
  (ADR 26-10-14-294 §1).
  Both `discobox run` and `admin box create` take the flags; the frontend
  resolves `discobox run`'s against `client.yaml` before they reach here
  (ADR 26-10-09-389).
  The project's skills sources arrive as `PromptOptions.ProjectSkills`
  (`ProjectSkillsRepository`), read from the server by the frontend, and are
  filed ahead of the `--skills` repositories, so a person's own are the later
  ones; a refusal names a project entry as the project's (ADR 26-10-14-894
  §2).
- Git authorship is read with git's own resolution from the source directory, so
  a repository-local `user.email` beats the global one. Unset stays unset: git is
  the authority on whether an identity is configured, and a `$USER@$(hostname)`
  fallback here would only relocate the wrong answer
  ([ADR 0042](../../../docs/adr/0042-git-authorship-identity-is-a-first-class-sandbox-property.md)).
  This inference belongs to the prompt path only — `discobox admin box create` is
  flag-driven and reads nothing from the environment.
- Local user identity is captured from the client machine, and only where the
  sandbox's guest gives its account ids (`sandboxuser.AccountIDsFor`): Linux and
  macOS. Windows has no POSIX identity to capture and instead sends a fixed
  one: `discobox`, uid/gid the guest's first account id (1000 on Linux, 501 on
  macOS), home left to the sandbox. Translating a SID and a `C:\Users`
  home yields nothing usable. Sending nothing gets the server's default account
  instead, which on Linux is this same `discobox` account
  ([ADR 26-11-19-859](../../../docs/adr/26-11-19-859-sandbox-create-supplies-an-account-and-a-handle.md)),
  but a server from before that default gives the image's own user, which is
  root on the sandbox base image. A stated identity is not a guess about the
  local machine, because there is no local answer to get wrong.
- Every identity sent carries both ids, because sandbox create refuses an account
  named without its uid and an id its guest does not give an account
  ([ADR 0141](../../../docs/adr/0141-a-sandbox-account-is-created-with-an-id-the-guest-gives-accounts.md),
  [ADR 26-11-12-060](../../../docs/adr/26-11-12-060-a-macos-sandbox-account-takes-uids-from-501.md)).
  The host account is normalized against the sandbox's guest, read from its
  pool's platform. An id the host has that the guest cannot give an account is
  replaced here, not dropped: for a Linux guest a uid outside 1000–60000 (a
  macOS account's 501) becomes 1000, and a gid outside it (macOS's 20, Linux's
  `users` 100) becomes the uid. For a macOS guest, whose range starts at 501
  and which puts every account in `staff` (20), a macOS client's own 501/20
  travels unchanged; a uid outside it becomes 501 and a gid outside it 20
  (`AccountIDs.DefaultGID`), and no home is sent, since the one account's
  home is its own. Root's group is replaced on either. A name no Linux
  account can have becomes `discobox`. The server refuses rather than
  clamps, so this is the one place the choice is made. A root host asks for
  nobody.
- A local source keeps its own absolute path inside a **Linux** sandbox **when
  that path is one a sandbox may hold** — a child of `/home`, `/Users`, `/mnt`,
  `/workspace`, `/Volumes`, `/media`, `/srv`, `/opt`, `/data` or `/var/home`
  (the real home path on an ostree system, where `/home` is a symlink)
  (`mirrorableSourceRoots`), minus the paths the image itself occupies
  (`sandboxOwnedPaths`, which is `/opt/discobox`) — so a path means the same
  thing on both sides of the boundary. Anywhere else it is placed
  where a source with no host path goes: the primary at `/workspace/source`, a
  reference at `/workspace/<name>` (a declared one at the sibling path its
  checkout would have had), with the requested subdirectory honored by
  its position within the repository. A **remote** primary is placed by its
  repository's name, `/workspace/<name>` (`remoteRunDestination`), unless that
  name slugs to nothing; a reference that lands on the
  same directory keeps it and the primary moves to `/workspace/source`
  (`yieldPrimaryDirectory`), so the primary's directory is settled only after
  every reference is, and filed on the request then. A declared source naming
  the primary's own repository is the primary itself and is skipped, as it is
  for a local primary (`heldAgainst`); an `-i` of it, at any ref, is a second
  checkout and takes the name. The destination is a mount target — the
  sandbox-agent binds `/.discobox/sources/<slug>` onto it — and the sandbox is a
  systemd machine that owns some of those directories: a source targeted at
  `/tmp` is mounted onto a tmpfs systemd puts there during boot, so the discobox
  comes up healthy with nothing in it. It is a placement rule and not a refusal,
  because the host directory is the caller's and the mount point is ours; see
  [ADR 26-09-09-044](../../../docs/adr/26-09-09-044-a-source-keeps-its-host-path-only-where-a-sandbox-may-hold-it.md).
  The roots are not a guarantee: a repository rooted exactly at the sandbox
  user's home (`/home/<name>`) is mirrored over it and the harness volumes
  under it, a known collision the client cannot see because it does not know
  which user the image resolves to (ADR 26-09-09-044 §1).
  On Windows it keeps that path in
  the spelling WSL gives it: `E:\src\project` becomes `/mnt/e/src/project`, the
  drive letter lowercased because that is how `/mnt` is spelled and the rest left
  in the case it has on the host. A Windows path cannot be mirrored verbatim —
  the sandbox runs Linux, and the daemon rejects `E:\src\project` as not
  absolute — but it already has a POSIX name, so the mapping stays one-to-one
  instead of collapsing every source onto one container directory. A path with no
  drive letter has no `/mnt` name — a UNC share, or a path already inside a
  distro — and falls back the same way an unmirrorable POSIX path does. One
  predicate answers both (`sandboxSourceRoot`), and one routine places the
  result (`placeRunSource`). A sandbox of any other platform keeps no host
  path: it is a VM that shares no filesystem with this machine (ADR 0126), and
  the roots above are a Linux container's, so every source in it is placed by
  name under its working root (`C:\workspace\source` on Windows).
- A source's path on this machine and its path in the sandbox are therefore two
  different things off a POSIX host, and the code that reads the client's disk —
  `.discobox/settings.json`, the checkout beside the primary source — takes the
  first, while destinations and reference keys take the second.

- Sources resolve in order — the order decides which wins a name or a
  directory, and a local one may ask the person something — but each remote's
  `ls-remote` is started ahead of its turn (`remoteRefs`): the primary,
  `-i` and skills sources' when the build starts, the declared ones' once the
  settings are read, before any `-i` resolves. A create waits about as long as
  its slowest lookup, not their sum. A prefetch asks nobody: only a remote
  git reaches, `insteadOf` rewrites applied, over https, http, git:// or
  file:// is started early, with git's asking off (`sandboxgit.NoPromptEnv`);
  ssh asks on the terminal itself and is looked up in its turn. One that failed only because it could not ask is
  looked up again in its turn, so a credential is still asked for, alone; any
  other failure is the answer.
- A lookup in its turn runs before any discobox exists, so before the pool's
  Git credentials choice can be offered, while the create's window or status
  line owns the terminal. Git asks there only through the frontend's terminal
  handoff (`PromptOptions.RunGit`: the window's `ExecProcess`, the inline
  status line paused — what lending's `credential fill` takes; `admin box
  create`, which draws neither, runs git on the terminal as it is), and only
  after looking without asking anything (ssh in batch mode) failed for want of
  asking. With no handoff git's own prompt is off (`sandboxgit.NoPromptEnv`);
  ssh, whose questions are its own, is in batch mode only in an operation that
  asks nothing. A remote that wants a credential fails naming it and how to
  give git one (ADR 26-11-04-253 §4).
- Every source argument — `run`'s SOURCE, `-i`, `--skills`, a `.discobox/settings.json`
  `sources` entry — is `LOCATION[@REF][//PATH]`, read by `sourceref` and settled here
  (`ParseSource`; ADR 26-10-15-664). A GitHub repository may be named short —
  `owner/repo` or `github.com/owner/repo` — and is
  `https://github.com/owner/repo.git` only when no such path exists locally:
  both spellings are valid relative paths, and a directory that is there always
  wins. A declared source never names a directory, so its shorthand is always
  the repository (`sourceref.Ref.Expand`). The CLI expands SOURCE once, before
  anything else reads it, and the console's Source field reads a typed source the same way.
  `//PATH` is where the harness starts, which only the primary source says: a
  local `DIR//PATH` is `DIR/PATH`, and a remote one sets the destination's
  working directory beneath where it is placed; `-i` and a declared source
  refuse one, and on `--skills` it is the skills directory. A remote PATH is
  checked at delivery (`checkRemoteWorkingPath`), against the commit in this
  client's cache of the remote — fetched for it even when the pool needs
  nothing sent — before the pool is pinned, so a missing one is refused rather
  than left for the harness to fail to start in.

- Whether a dirty workspace is snapshotted is the caller's policy
  (`PromptOptions.IncludeDirty`), settled before it gets here: `discobox run`
  from `--include-dirty`, the console from its own dialog. When there is
  uncommitted work it leaves behind, it says so (`Warn`). See the CLI design
  doc's "Uncommitted Work at Create".
- A source directory in no repository asks its own question, whether to copy
  the whole directory (`ConfirmCopyDirectory`, or `CopyDirectory` answered
  ahead of time). `IncludeDirty` does not decide it: there is no commit to
  start from instead, so copying leads. This package measures what would be copied for the frontend to
  show while it asks (`MeasureDirectory`, polled through `DirectoryWalk.Total`).
  Both frontends count the same thing the same way; only where the number is
  drawn is theirs.
- Resolution can answer "no source": declining that question returns the zero
  `resolvedRunSource` (`resolved()` reports it), and the request is built with no
  `config.source` exactly as `NoSource` builds it. A reference that answers the
  same way is dropped instead
  ([ADR 0077](../../../docs/adr/0077-declining-a-directory-copy-creates-a-discobox-with-no-source.md)).
  An empty directory is a different case — it is not asked about and becomes an
  empty source, placed by the same rule as any other local one.
- `PromptOptions.NoSource` builds a request with no `config.source` at all.
  `Source` is then only what the origin and the Git authorship are read from, so
  a sourceless sandbox is still one you started here and listed here. A ref is
  refused rather than dropped, since there is nothing to check it out of; extra
  sources are unaffected, and declared ones fall away with the checkout that
  would have declared them. See the CLI design doc's "No Source At All".
- `PromptOptions.Include` names extra sources, resolved exactly as the primary
  source is and filed as the request's `sourceCodeReferences` under the sandbox
  directory each lands in. This package settles their slugs and destinations;
  see the CLI design doc's "Extra Sources".
- The primary source's own settings name more of them: the `sources` of its
  `.discobox/settings.json` (`declared.go`, read through
  `sandboxconfig.ReadSettings`). They are read here, on the client, because
  deciding what a declared source resolves to means looking at this machine's
  disk for a checkout of it; the pool agent reads the same file's project
  layer out of the materialized clone, and each takes only its own keys
  ([ADR 26-10-16-423](../../../docs/adr/26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md) §11).
  A repository without `settings.json` is read through the `sources.json` it
  replaces, and the create warns about every old file there, and about any key
  of `settings.json` it does not read (`Warn`); one holding both kinds is
  refused, and so is a `settings.json` in the shape of a `sources.json`
  (nothing but `$schema` and unknown string-valued keys), which is one moved
  into place without its `sources` wrapper. A declared URL names a
  repository on a network: the client fetches it and delivers it into the
  discobox, and the declaration is repository content, so a `file://` URL or
  a path — this machine's disk — is refused. A remote primary source
  declares sources too (`readRemoteSettings`): the file is read from
  the remote at the pinned commit, by fetching that commit alone
  (`--depth=1 --filter=tree:0`, at depth 1 when the remote refuses the filter)
  into a repository thrown away afterwards, and one listing of the commit says
  which of the three files it holds. It has no directory to look
  beside, so each source it declares resolves to its URL ([ADR 26-10-10-545](../../../docs/adr/26-10-10-545-git-reaches-a-pool-only-from-a-client-and-is-cached-there-per-remote.md) §4). Reporting is the frontend's
  (`ReportDeclaredSource`, `Warn`); this package prints nothing. See the CLI design
  doc's "Declared Sources" and
  [ADR 0056](../../../docs/adr/0056-a-repository-declares-the-sources-it-is-worked-on-with.md).
- `DeliverSource` delivers the sources the server recorded as a client's to
  deliver. Every source created now is delivered into its pool's cache
  (`cachedeliver.go`, [ADR 26-10-10-545](../../../docs/adr/26-10-10-545-git-reaches-a-pool-only-from-a-client-and-is-cached-there-per-remote.md) §3):
  a pin naming every ref of the delivery, then one `git push --atomic` of what
  the pool could not create. A local checkout is delivered out of the
  `LocalSources` the create returned — its branch at the pinned commit, its
  snapshot, and its remote's branches (as `refs/remotes/origin/*`) and tags,
  and the remote's HEAD as `sourcecache.DefaultHeadRef`
  (`refs/discobox/default-head`), apart from the branches so a branch named
  `HEAD/…` still delivers. A remote URL's delivery fetches and pushes it the
  same way. The pool records a member delivery's default head as the
  remote's default tip, which a warm image is built at
  ([pool-agent DESIGN.md](../../../pool-agent/DESIGN.md#repository-warm-images));
  a delivery without it (a CLI from before it was delivered, a checkout with
  no `origin/HEAD`) leaves the recorded tip as it was, and the pool never
  moves the tip back to an ancestor on a delivery's word.
  Its checked-out submodules go first (`submodules.go`,
  [ADR 26-12-01-215](../../../docs/adr/26-12-01-215-a-local-sources-checked-out-submodules-are-delivered-with-it-and-the-rest-are-named.md)):
  each gitlink of the delivered tree (the snapshot's when dirty) whose path here
  is a repository of its own holding the commit, recursively, pinned and pushed
  from that repository under `sourcecache.SubmoduleRef` — one component per
  path, escaped, so a nested submodule's ref is not beneath its parent's — before
  the branch, which a sandbox clones as soon as it lands; the delivered tree is
  named under `sourcecache.SubmodulesConsideredRef` with the branch whenever it
  has a gitlink. A gitlink whose path the tree spells, or a link resolves,
  outside the source (`localPath`, `checkedOutHere`) is never run in or pushed
  from, and a shallow one is not pushed, since a cache is never shallow; both
  are left out like an uninitialised one. The create warns (`warnSubmodules`) of the submodules not
  checked out here, and, when it carries uncommitted work, of the work inside
  delivered ones, which arrive at their commit. A
  remote URL is listed with `ls-remote`, and only when the pool lacks
  something fetched into this client's bare cache of that remote
  (`clientGitCacheRoot`, `<user cache dir>/discobox/client/git`): first what
  the pool has, best effort, then the remote, with the user's own Git
  configuration and no prompt. Cache deliveries start at once, run together,
  and wait only for a pool that is not up yet. A `push` source of a discobox
  created earlier still waits for `awaiting_source` and is pushed into its
  own repository. Each local source's delivered commit is recorded as the
  origin lease ref a later `discobox push` leases against
  ([ADR 0058](../../../docs/adr/0058-a-push-delivered-source-has-a-pool-side-origin.md)
  §6). Completion may cover a subset of sources; the server resumes only
  when every source has arrived. `sourcepull.go` waits for a pool's anonymous
  pull when the client lacks the commit, and optionally lends a credential
  with the typed `DeliveryOptions.Credentials` client policy (ADR 26-11-04-253).
  Ask without a frontend question fails before a helper runs; local fetches
  here and lend attempts the synchronous pool pull. Cancellation aborts.
  Noninteractive execution is carried in the context through ref lookup and
  every transport/credential subprocess; sandboxgit owns its environment and
  process-tree cancellation. It is a no-op when nothing awaits delivery,
  so callers invoke it unconditionally. See the CLI design doc's "Origin and
  Source Delivery".
- Delivery is also reachable from outside a create: `PendingSourcePushes`,
  `NewLocalSources`, `RecoverSource`, and `CheckDeliverable` let `discobox push` hand a discobox
  still owed its delivery — parked, or failed and repaired first — the source
  its create never delivered, out of the
  repositories still on the client — or, for a source that is a remote URL
  (`PendingSourcePush.Remote`), from that remote, by any client that can read
  it. The push and the completion call are the
  same `DeliverSource`; only where the repositories come from differs — a create
  has just resolved them, a later delivery finds them again from each source's
  recorded local directory. See the CLI design doc's "Re-delivering Source".
- `RefreshSource` (`refresh.go`) refreshes a delivered remote source's pool
  copy of its remote for `discobox push`
  ([ADR 26-11-24-142](../../../docs/adr/26-11-24-142-a-push-refreshes-a-remote-sources-pool-copy-of-its-remote.md)):
  the `pull` route anonymously, then the credential policy
  (`chooseCredentialDelivery`, the create's own), with `fillCredential`
  shared with the create's lend. Its local form fetches into the same client
  cache `deliverRemote` uses, pruned so no tag the remote dropped is pushed
  back, and with the remote's HEAD into that cache alone, so a later create
  from it does not deliver a stale default head; it pushes
  `refs/remotes/origin/*` and `refs/tags/*`, never the default head. What
  moved is git's porcelain report. It drops no branch: a pool takes no delete in a
  push, so only the pool's own refresh drops what the remote dropped.
- A non-Git directory is captured in a temporary repository after copy consent.
  Before create, `pending.go` publishes a self-contained bare repository and
  versioned manifest under `<os.UserConfigDir()>/discobox/client/pending-sources`.
  Both are private to this user, including Windows ACLs. All workspace captures (ordinary Git, unborn Git and non-Git) and
  directory measurement exclude the pending store; explicit Git exclusion pathspecs
  keep a source's .gitignore negations from re-exporting other snapshots. Entries record the
  credential-free selected endpoint, project, host, source key/slug, original
  directory, checkout/workspace identity and exact snapshot object. Create binds
  them to the returned sandbox; interrupted binding requires one exact staged
  match. `RecoverSource` owns lookup for attach, push and console recovery;
  it never reads today's directory. Validation precedes repair and delivery.
  `LocalSources.Close` releases temporary resources and locks, retaining pending
  entries on cancellation, create ambiguity or delivery failure. Per-entry file
  locks serialize retries with cleanup. Aggregate completion acknowledgment or
  an authenticated `sourceDeliveredAt` reread permits cleanup; partial delivery,
  archive state and elapsed time do not. Failure output names retained paths and
  explains manual removal forfeits recovery. See ADR 26-11-05-928.
- A source repository with no commits — an unborn HEAD, which is what `git init`
  leaves — is resolved into the same shape without building anything: the empty
  base commit, the snapshot, and their refs go into the user's own repository,
  no branch moves, and the source records `noLocalCommits` rather than
  `noLocalRepository`, so it stays deliverable afterwards. Nobody
  is asked. `internal/gitunborn` detects an unborn HEAD.
  `captureWorkspaceTree` snapshots all workspaces through a temporary index
  seeded from the pinned base, excluding private pending-source data.
  See the CLI design doc's "A Repository With No Commits" and
  [ADR 0083](../../../docs/adr/0083-a-repository-with-no-commits-is-uncommitted-work-on-an-empty-base.md).
- A source repository whose `.git` is not a real directory — a linked worktree
  or submodule checkout — records `noLocalGitDirectory`. It is delivered like
  any other checkout; the fact is recorded and decides nothing.
  See the CLI design doc's "A Repository Whose `.git` Is Not Its Git Directory"
  and [ADR 0093](../../../docs/adr/0093-a-local-sources-origin-is-its-git-directory.md).
- A shallow checkout is refused as a source (`refuseShallowRepository`), with
  `git fetch --unshallow` as the remedy: a pool's cache is never shallow.
- A local source records the URL of its remote (`upstreamUrl`, `localRemote`):
  the remote its checked-out branch tracks, else `origin`, else the
  repository's only remote. The sandbox has it as `origin`, and the server
  keys the pool cache by it ([ADR 26-10-10-545](../../../docs/adr/26-10-10-545-git-reaches-a-pool-only-from-a-client-and-is-cached-there-per-remote.md) §§2, 6).
  A remote on a pool's origins host is passed over: inside a discobox that is
  the checkout's route to its own pool. It is the remote's first URL, the one
  Git fetches from: as written when written in full, so this machine's
  `insteadOf` rewrites (https to ssh for a key the sandbox lacks) stay here,
  and as Git resolves it otherwise, so an alias like `gh:org/repo` arrives as
  a real URL. Credentials written into it are dropped, and a remote the
  sandbox cannot reach (another local branch, a path on this machine) sends
  nothing rather than a broken remote.
- SSH sources carry public SSH metadata beside the remote URL. The CLI asks
  OpenSSH for the resolved hostname, user and port with `ssh -G` and reads
  matching public keys from its known-hosts files with `ssh-keygen -F`.
  OpenSSH evaluates any `Match exec` in the client's own configuration. The
  CLI validates URL host and user tokens before invoking it. The sandbox
  keeps the original remote and applies the endpoint to its SSH alias. The
  pool terminates the sandbox's SSH, so the carried host keys are checked
  only on a session it doesn't (a passthrough host): strictly, with
  `accept-new` when there are none.
  Missing OpenSSH or unavailable metadata leaves the remote usable as written.
- A source records its remote's default branch (`defaultBranch`), which the
  sandbox's `origin/HEAD` names: a local checkout's own `<remote>/HEAD`
  (`localUpstream`), and for a remote source the HEAD symref of the same
  `ls-remote` that pins it (`resolveRemoteGitRef`). Unknown, it is left out,
  and the sandbox has no `origin/HEAD`, as a clone that lacks one.
- Do not depend on `internal/cli` or `internal/tui`. Both frontends consume this
  package through their adapters.
- Keep terminal waiting, attach, and rendering in the frontend packages; those
  behaviors begin after sandbox creation. The one thing that does not begin
  after it is naming the steps taken here: `CreatePromptSandbox` and
  `DeliverSource` take a `Report` and call it as they enter each one, because
  no round trip can tell a process what it is currently doing
  ([ADR 0060](../../../docs/adr/0060-provisioning-progress-is-a-recorded-phase-the-client-polls.md)).
  The words are `Step` constants here so the two frontends cannot describe one
  stage differently; where the line is drawn and when it is cleared is theirs.
  For the same reason the provisioning log's text is here, escaped
  (`provisionlog.go`, [ADR 26-11-25-752](../../../docs/adr/26-11-25-752-a-box-serves-its-provisioning-log-per-item-or-combined-and-a-client-waiting-on-it-tails-it.md)
  §§7–8): the item list (`ProvisionTable`), a log line (`ProvisionLogText`),
  and a wait's rows and failure report (`ProvisionWait`). Reading the stream
  and drawing these are the frontends'.
- Delivery preparation does not claim a push occurred. Actual client transfers
  say "client fetching" or "client pushing"; recorded `fetching_source` says
  "pool fetching", and `materializing_source` says "sandbox checking out".
- Not every line is a step this client takes. `ProvisionStatus` renders what the
  pool agent recorded on the discobox — a phase, for a pull its byte and
  layer counts, and for a source's clone the source and git's counts — ignoring
  a phase older than `ProvisionProgressFresh`. `Status`
  is the entry point every narrated wait uses: when the sandbox's answer is only
  `StepWaitingForPool`, it reads the pool (`PoolReader`) and renders what the
  pool's driver recorded instead (`PoolProvisionStatus`). `awaitSourceRequested`
  reports it through the same `Report` as it waits, out of the reads that wait is
  making anyway. It lives here rather than in a frontend for the same reason the
  `Step` constants do, and because `internal/cli`'s other narrated waits — the
  attach watch and the wait for a provisioned sandbox — render from it too.
  `AwaitCreateFinished`, a start's wait after a delivery, does not use `Status`
  while the state is still `awaiting_source`: `Status` would say that the
  discobox waits for a source it already has.
  A discobox with nothing left to provision renders nothing, which leaves the
  caller's own step standing rather than blanking it.
- A repair in flight (`Repairing`: `displayState` is `repairing`,
  ADR 26-10-12-711 §8) is rendered ahead of the state, which reads `failed`
  until the repair lands. The line is `StepRepairing`, then the rebuild's fresh
  phase, else `AutomaticRepairCause`: the trigger and the failure of a repair
  nobody typed, taken from `runtime.automaticRepair` only while its generation
  is the sandbox's — the record outlives its repair. `awaitSourceRequested`
  waits through a repair rather than reporting its `failed` as the answer.
- Waits on a discobox are bounded by silence, not total time (`StallClock`):
  the deadline restarts whenever the reported status changes.
  `awaitSourceRequested` and `AwaitCreateFinished` give up after five minutes
  with no progress, and `internal/cli`'s provisioned-sandbox and pool-staging waits use the same
  clock.
- The sandbox name is generated here (`randomname`), and sandbox names are
  unique within a project, so `CreatePromptSandbox` retries a 409 with a fresh
  name a bounded number of times. The server draws one itself for a create
  that names none (ADR 26-11-19-859), but a server from before that refuses
  such a create, and `run` works against both, so the prompt path keeps its
  own draw; `admin box create` without `--name` relies on the server's. A draw that repeats an attempted name gets a
  numeric suffix so no rejected name is sent again. Only a generated name is replaced this way: a
  name the user typed is theirs, so `discobox admin box create --name` reports
  the conflict instead of quietly creating something else.

An unknown pool after server restart is narrated as "waiting for the pool agent
to become ready". Fresh driver provisioning progress refines that message;
image preparation can continue while the health wait is pending. The server
holds creation until a current status report permits placement.

Provision narration also respects the server display state: a converged running
container shown as `starting` describes the agent's blocking feature and step,
while it runs, and how far that step has got (`ProgressText`,
[ADR 26-11-24-336](../../../docs/adr/26-11-24-336-a-provisioning-step-reports-its-progress-and-the-agent-counts-what-the-box-receives.md)
§7): the step's detail, its bytes (a percentage only of a total it reports,
and no total when it is under what is done) or its own percentage, and, for a
step that counts no bytes, what the box has received, or how long nothing has
once that reaches `ProgressStalled` (30 s). A box that could not count what
it received says neither. Every part is the box's word and is escaped. Before its feature plan arrives it
says "loading provisioning bundles". A missing agent report falls back to
"preparing the discobox" until readiness. This current agent report outranks the pool phase
from boot or source delivery, even while that older phase is fresh. This is
shared by CLI and console waits.
