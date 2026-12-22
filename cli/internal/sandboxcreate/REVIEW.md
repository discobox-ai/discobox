# sandboxcreate — review rules

- **What a repository's own files name is confined before it touches this
  machine.** `.discobox/settings.json` is repository content: a box can push
  the commit a create reads, and a repository can come from anyone. A declared
  source's name is joined onto the primary's parent to find the checkout beside
  it, so it is one path element and nothing else (`checkDeclaredSources`); a
  name of `..` reached the home directory, and once copying a directory in no
  repository became the default answer, it would have carried `~/.ssh` into the
  box. What stands in locally for a declared repository is a checkout of one,
  never a plain directory that would be copied whole.
- **A default that carries more into a box is checked against every way a
  source arrives.** `run`'s SOURCE, `-i`, and a declared source all resolve
  through `resolveRunSource`. A rule written for the one a person names (copy a
  directory in no repository) reaches the ones a repository names too, unless
  they are kept out of it on purpose.
- **The value of `-s KEY=@FILE` is read once in a run, by the create.** FILE
  can be a pipe (`KEY=@<(op read …)`), and a second read of a pipe is empty or
  waits forever. Code that needs only the variable's name takes the argument
  apart with `parseSecretArg`, which opens nothing. The sign-in check once read
  the file for its name, and the create then failed on an empty value.
- **A lookup started ahead of its turn must not be able to ask anybody
  anything.** A create runs one step ahead of a terminal, and two questions on
  it at once cannot be answered. Turning git's prompt off is not enough: git
  runs an askpass program before it checks that setting (an IDE's terminal
  sets `GIT_ASKPASS` to a dialog), which the prefetch empties (`prefetchEnv`)
  — and, separately, a noninteractive operation's shared execution policy.
  Interactive lookups in their turn preserve IDE helpers: for a
  person's own remote an askpass is often how the credential arrives, and
  emptying it in `sandboxgit.NoPromptEnv` broke cache delivery of a private
  https repository from an IDE's terminal; and
  ssh asks for a passphrase or a new host key on `/dev/tty` itself and waits
  rather than failing. So a remote is prefetched only when git, its
  `insteadOf` rewrites applied, reaches it over a transport whose questions all
  go through git (`prefetchable`) — judging the URL as written let an https
  GitHub URL rewritten to ssh through — and only a failure to ask is looked up
  again in its turn (`lookInTurn`): retrying every failure waited out a dead
  host twice. A lookup in its turn never runs git with its prompt on except
  through `PromptOptions.RunGit`: under a create's window git's `Username for`
  prompt was drawn into the window, with every key, Ctrl-C included, going to
  the window rather than to git (#1543). `sandboxgit.NoPromptEnv` quiets git,
  not ssh: ssh asks on `/dev/tty` itself unless it is in batch mode
  (`sandboxgit.WithNoninteractive`), so a doc or comment saying "git asks
  nothing" there is true of https only. A failure judged by its message
  (`wantedAsking`) needs git's messages in English (`LC_ALL=C`), or a
  non-English locale reads every one as some other failure. Noninteractive cache delivery uses the same no-question executor, including
  its best-effort fetch from the pool cache; an expired pool API token can
  trigger Git askpass there too.

- Private pending-source repositories must never become another source's files.
  Keep their capture and measurement exclusions together, including copies of
  home/config ancestors, direct store paths, path aliases and .gitignore negations.
  A retained bare repository carries another directory's original private bytes.

- **A repository this package then walks, restricts, renames or removes is
  written with auto maintenance off:** `git fetch --no-auto-maintenance`, and
  `-c maintenance.auto=false` for commit, merge, am, rebase or pull, which
  reject that flag. Each of them otherwise leaves a detached
  `git maintenance run --auto` writing into the repository after it returns,
  so a permission walk meets `objects/maintenance.lock` as it vanishes (#2268),
  and files appear after the walk with the umask's modes. `-c gc.auto=0` is not
  enough: it stops maintenance only while gc is its one auto task, and the
  user's own git config (`maintenance.strategy`, `maintenance.<task>.enabled`)
  can add others.

- **A remote that refuses the pool is answered by `chooseCredentialDelivery`
  alone.** A create's delivery (`waitForPull`) and a push's refresh
  (`RefreshSource`) both meet `needs_credential`, and both decide lend, local,
  ask or refuse by that one function: the policy, a discobox never lending,
  and the refusal's wording. A second copy of the decision is how two callers
  drift apart — the refresh first shipped with its own, with different
  refusal text (#1730).

- A submodule's path comes from a commit's tree, which can be anyone's: a ref
  or snapshot is never checked against git's own path rules. Follow one only
  when `localPath` accepts it and its resolved directory stays inside the
  resolved source root; anything else is named as left out, never pushed
  from. A shallow submodule cannot go into a cache (`refuseShallowRepository`),
  so it is named, not pushed.
- Never approve a lent credential to the credential helper
  (`credential.settle(ctx, true)`) when the pool's answer names bindings.
  With bindings, the pool fetched with a binding and never tried the
  credential, whatever the status. The first fix for this covered
  `missing_branch` and missed `refreshed`.
