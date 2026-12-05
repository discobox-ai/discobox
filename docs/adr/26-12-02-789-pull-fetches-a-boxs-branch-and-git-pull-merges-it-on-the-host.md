# 26-12-02-789 — `discobox pull` fetches a box's branch, and git pull merges it on the host

- **Status**: Accepted
- **Date**: 2026-12-02
  Accepted by the owner on #1593, 2026-12-02, who chose this design there.
- **Supersedes**: [0014](0014-disco-apply-pulls-sandbox-commits-via-cherry-pick.md),
  and the two ADRs that refined `apply` alone,
  [0084](0084-the-first-apply-into-a-repository-with-no-commits-is-its-history.md)
  and [0139](0139-the-first-apply-into-a-directory-with-no-repository-makes-one.md).
- **Narrows**: [26-10-24-254](26-10-24-254-a-discobox-is-one-positional-and-flags-take-one-type-each.md)
  §1 for `pull`: its arguments are git pull's, not a command after `--`.
- **Relates to**: #1593.

## Context

ADR 0014 brought a box's commits home as `apply`: a cherry-pick onto the host
branch, with the applied commits recorded on the server. It rejected merging or
rebasing onto the host branch. `apply`, its API and its console band were
removed on 2026-10-31 (8153c0b3e), with no ADR. Since then the only documented
way out of a box has been for the box to push to a Git host. That means giving
the box push rights, or running `git fetch` through the managed ssh_config,
which people have been doing by hand (#1593).

## Decision

1. **`discobox pull [GIT_PULL_OPTION...] [DISCOBOX [BRANCH...]]` is git pull,
   with the box where git takes the repository.** git pull's options pass
   through untouched. DISCOBOX is the first word that is not an option, or
   the one after `--`. Each BRANCH is a branch in the box's working tree. With
   none, it is the branch the box has checked out.
2. **It is a fetch from the box, then git pull on the host.**
   - git fetches each branch from the box's working tree into
     `refs/remotes/discobox-<box ID>/<branch>`.
   - `git pull <options> . <those refs>` then merges or rebases them, so
     whatever git does with the user's options, configuration and hooks is
     git's own.
   - Nothing is recorded anywhere but those refs. Nothing on the server
     changes, and no remote is added.
3. **The ssh applies to the box's URL alone.** The fetch, and the `ls-remote`
   that finds the box's branch, run with a `GIT_SSH_COMMAND` set on those
   processes only. It is built from `sshClientOptions`, the `tools ssh`
   session: the CLI as ProxyCommand, the enrolled key, the pinned host key,
   and `-F none`. The fetch does not recurse into submodules. The merge step
   runs in the user's own environment, so submodules, LFS and every other
   remote reach their hosts the way they always do. The user's remotes and
   ssh_config are never touched.
4. **What the box writes is the box's.** The fetch's output reaches the
   terminal escaped, as other box-written text does. The merge prints paths,
   attribute values and commit subjects as git has them, so a pull is refused
   before the merge when what it brings (the paths changed since the merge
   base, the `.gitattributes` and `.gitmodules` among them by any name a disk
   opens as one, and the new commits' messages) holds a control a terminal
   acts on. A branch name the box reports is held to git's rule for a branch
   name and to the same test, as a typed one is. The fetch runs with no hooks.
   The bearer token its ProxyCommand needs reaches no other process.

## Alternatives rejected

- **Bring back `apply` (cherry-pick plus a server record).** It needs an API,
  server state, and conflict handling of its own. A fetch plus git's own merge
  needs none of that, and the user already knows how to drive git.
- **A server git route to fetch from the box**, the way `push` delivers.
  This would change the API contract and add a server capability for
  something the CLI's ssh session already reaches.
- **`GIT_SSH_COMMAND` on the whole `git pull`.** git would run every ssh
  connection the pull makes through the box's proxy, including submodule
  fetches, with the box's key. Those fetches fail.
- **`[DISCOBOX] [--] [ARG...]`, as `tools ssh` takes its arguments.** The
  owner chose git pull's own shape (#1593): `discobox pull --rebase mybox`
  reads as the git command it is.

## Consequences

- Fetched refs under `refs/remotes/discobox-<box ID>/` stay until the user
  deletes them, like any remote-tracking branch.
- A long git pull option that takes its value as the next word is recognized
  only when spelled in full; `--opt=value` always works.
- The first pull enrolls an ssh key in the project, as `tools ssh` does.
