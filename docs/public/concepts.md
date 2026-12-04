# Concepts

## Boxes and sources

A discobox, or box, is the sandbox one harness runs in: its own writable
disk, terminals, services and copy of your source. You can give it
passwordless sudo and nested Docker without giving it your host checkout. A
box can be short-lived, one per task and archived once its work is pushed,
or long-lived: a named agent with its own files, logins and credentials that
you stop, start and talk to for as long as you need it. Its name is a display
label; its ID is unambiguous. Names and tags make parallel tasks easier to find.

`discobox run SOURCE [PROMPT...]` creates a box. A source can be a local
repository, repository URL, or `OWNER/REPO`. A local source starts at the
checked-out commit. Uncommitted changes are included only with
`--include-dirty`; they arrive as uncommitted changes. Additional sources can
be supplied with `-i`. At a terminal, a directory without Git asks whether to copy it. Without a
terminal, the directory is copied automatically.

The box fetches its source through a read-only origin. Your host's files
stay separate. `discobox push BOX` delivers your local commits into an
existing box; it does not bring the box's changes home. Commit and push the
agent's result to a Git host, then review and merge it in your normal workflow.

## Harnesses

A harness packages an agent CLI and the instructions for launching it.
Included harnesses include Claude Code, Codex, OpenCode, GitHub Copilot, omp,
pi and a shell. `discobox configure` opens the harnesses screen, where you
review settings and logins. `discobox run -H HARNESS` selects one for a task.

Saved configuration is applied when a box is provisioned. Changes made in
one box are reviewed before being saved back as shared harness settings.
The console's `H` action opens that review; inspect its changes before saving.

## Skills

A skill is a folder of instructions a harness can follow: how your team
triages an issue, fixes a bug, or opens a pull request. Each subdirectory
holding a `SKILL.md` is one skill.

- `discobox run --skills DIR` copies the skills in `DIR` into the box.
- `discobox run --skills URL[@REF][//PATH]` checks a Git repository out in the
  box and links its skills rather than copying them, so an improvement to a
  skill can be committed and pushed back for the next box.
- `--user-skills` brings your own `~/.claude/skills` and `~/.agents/skills`.
- A repository can declare skills under `.discobox/skills`, and
  `discobox admin skills` manages skills repositories every new box in the
  project gets. `--no-project-skills` leaves those out of one box.

## Boxes that lead other boxes

A box created with `--discobox-api` can create boxes of its own and lead
them: run commands and copy files in them, read and type into their
terminals, wait until they finish or ask a question, start and stop them, and
archive them when their work is done. It acts only on the boxes it created
or was allowed to adopt. A lead box given a credential to delegate
(`--delegate`) can bind it to the boxes it creates and answer their access
requests itself, within the routes it was delegated.

This is how a software factory runs on Discobox. Skills define each step of
your process: how to pick up a task, do it, and record the result. The state
of the work lives somewhere every box can read and write, such as GitHub
issues, labels and pull requests. A long-lived lead box watches that state and
starts a box with the right skill for whichever step is due. Each box moves
one piece of work one step forward and is done, and a person still makes the
decisions and merges.

## Providers and pools

The server is the control plane. A provider supplies runtime capacity; a
pool uses that provider to run boxes and share downloads and build caches.
The CLI can connect to a local or remote server. The same command on your
machine can therefore run a box on a different host. A project groups its
boxes, harnesses, pools and secrets.

On your desktop, Discobox includes built-in providers, so boxes run on your
own machine with nothing else to set up. For the cloud and for scale,
providers integrate with third-party sandbox and infrastructure platforms.
Whichever provider runs a pool, harnesses, sources, secrets, policy and the
pool proxy work the same way. Choose the pool for one box with
`discobox run --pool POOL`.

Use `discobox admin provider catalog` to inspect the provider types offered
by the connected server. Provider-specific flags for create and update are
**runtime definitions**, supplied by that server's catalog, rather than
compiled Cobra flags. They can differ between servers and versions. Inspect
both the catalog and the matching help before configuring a provider:

```sh
discobox admin provider catalog -o json
discobox admin provider create --help=docker
discobox admin provider update --help=docker
```

The [CLI reference](cli.md) exports every visible static command and flag,
including the generic `--type`, `--config` and `--secret` options. It does not
claim to snapshot runtime provider fields. Use `--help=TYPE` on the same
server you will modify for their names, required values and descriptions.
Secrets are supplied separately from provider config. Never put a token in
a documentation snapshot or a catalog fixture.

### VM providers: boxd, archil and hcs

Each VM driver the server links is a provider type of the driver's own name.
Its own settings are under `driver`, as `--driver-*` flags, and its key is the
secret `driver.apiKey`. The catalog reads them from the driver, so
`--help=boxd` on your server is the complete list.

| Type | Driver fields | Pools |
| --- | --- | --- |
| `boxd` | `driver.apiKey` (secret, required), `driver.region` (required), `driver.addr` and `driver.tokenUrl` (advanced endpoints) | Linux |
| `archil` | `driver.apiKey` (secret, required), `driver.region`, `driver.baseUrl` (advanced endpoint), `driver.dataDisk` | Linux. The pool's machine never holds the key: it holds a stand-in, which the pool's proxy swaps for the key only on its calls to Archil's API. `driver.dataDisk` is off by default: a new machine keeps its data on its root, so a box made from a snapshot boots once, and a spec change rebuilds it in place. On, each new machine gets a data disk of its own, and a spec change gives it a new root and keeps the disk. A machine made with a data disk keeps it, and gets new roots, either way |
| `hcs` (Windows) | none | refused until Windows pools |

`boxd` and `archil` also take `controlPlaneUrl`, `base` and the pool policy.
An `archil` provider with no `base` makes its machines from discobox's sandbox
base image (`ghcr.io/discobox-ai/discobox-sandbox-base`) of an earlier
discobox release, pinned by digest, rather than Archil's default image, which
has no systemd. A
`base` you set replaces it. A `boxd` provider with no `base` uses boxd's
default image.
Every `driver` field is fixed while the provider has pools. An endpoint field
is where the driver sends your key, so the server checks it: it must be a
public host over https, or a public `HOST:PORT`, and a write that sets or
changes one must carry `driver.apiKey` in the same request. To allow a private
endpoint, the server's operator lists it in `providerEndpoints`
(`DISCOBOX_PROVIDER_ENDPOINTS`).

Creating a provider checks only its config. `discobox admin provider check`
asks the server whether it can reach what the provider's pools need, and
makes nothing. It answers `ok`, `refused` (the service answered and refused,
such as a key it does not accept or a region not enabled: fix the provider's
config), or `unreachable` (nothing answered: fix the server's network or
proxy). Each check calls the provider's service with the key.

A provider's key never goes on a pool's machine. A pool's machine
authenticates as itself where its driver allows it (boxd), or uses a key the
driver issues the pool; a pool on a driver that does neither is refused.
[Running boxes on boxd](boxd.md) sets up a `boxd` provider, step by step, and
says what its key and its pool machines can reach, and how to rotate or
remove the key.

On upgrade, a `vm` provider on boxd becomes a `boxd` provider with the same
ID, pools and key (see [Running boxes on boxd](boxd.md#upgrading-a-vm-provider)).
A `vm` provider on any other driver (vz, for example) is disabled and left for
you to delete, with its pools. Those pools never ran.

Behind an egress proxy (`HTTPS_PROXY`, or a SOCKS5 `ALL_PROXY`), the server
reaches a VM provider's endpoints through the proxy by name, and the proxy
resolves them. What the proxy lets the server reach is the proxy's to decide:
if it can reach your internal network, refuse private addresses there, since a
project member can name a provider endpoint.

### DNS on machine providers

Discobox tries to make `169.254.53.53`, its local DNS stub, the system resolver
inside a machine box. The stub carries lookups through the pool. If the provider
locks `/etc/resolv.conf` or repeatedly replaces it, Discobox leaves the provider's
resolver in place and logs the limit. Proxy traffic continues to work; programs
that resolve names themselves depend on the provider's DNS in that case. The
stub remains available to programs that query its address directly.

## Lifecycle and storage

Running, starting, stopped, archived and error states appear in the console.
Stopping releases runtime resources while retaining the box's persistent
workspace. Starting resumes or boots it; terminals may be preserved by a
freeze or relaunched after shutdown. Leaving an attached window is different
from stopping: the box and its sessions keep running.

A terminal keeps its id when it, or its box, is stopped and started. When it
starts again it runs its harness's resume command, unless the program in it
registered its own: a program writes
`ESC ] 7577 ; token=<token> : cmd=<base64> ESC \` to its terminal, where
`<token>` is `$DISCOBOX_RESTART_TOKEN` from its environment and `<base64>`
encodes the command's arguments joined by NUL bytes
(`printf 'claude\0--resume\0%s' "$id" | base64 -w0`). Without the token
nothing is registered, so text a terminal only prints cannot choose what it
runs. The terminal then runs exactly that command, as typed into its shell,
until the program registers another, clears it with an empty one
(`printf '\033]7577;token=%s\033\\' "$DISCOBOX_RESTART_TOKEN"`), or the box
changes harness.
Claude Code registers its session this way once a prompt is sent, so a
restarted Claude Code terminal resumes the conversation it was in. `discobox admin terminal ls`
shows the registered command.

Idle boxes stop automatically. Active terminal output, connections and
explicit keepalive leases affect idleness; a background server alone does
not guarantee that a box stays awake. The pool determines the idle timeout.
A box that stopped itself says why in `discobox ls`: `stopped (idle)`,
`paused (asleep)` after an agent put it to sleep, or `stopped (shell exited)`;
`discobox events` says `why=idle`, `why=sleep` or `why=exit`. A plain
`stopped` was stopped by a person, or went down some other way.

Archiving hides a box and starts its retention lifecycle. Unarchive can
recover it while retained; purge permanently destroys its data. Push useful
work to a remote before discarding a box. Shared caches are performance
storage, not trusted copies or backups. Never place a secret in a cache.

### Disk use

A box's own disk is its workspace and home, its container's writable layer
(whatever it installed outside its workspace, such as system packages), and
the traffic the pool's proxy recorded for it. A fresh box holds little more
than its source. One that has installed its dependencies and built its
project commonly holds several GB, since its packages, build output and
language toolchains are its own. Stopping a box keeps all of it. Archiving
removes the container, and with it the writable layer, but keeps the
workspace, home, config and secrets until the box is purged.

What boxes share is counted once per pool, not once per box: the images every
box runs from (the sandbox base and each harness, a few GB together), the
pool's package and build caches, its build store, its registry of images boxes
pushed, and its proxy's cache of downloads. These grow with use.

`discobox admin pool resources` shows the real figures: each box's disk, what
the pool shares, and what is not attributed to either.
`discobox admin box resources BOX_ID` shows one box. See the
[CLI reference](cli.md#discobox-admin-pool-resources).

**Where the disk lives.** Each built-in pool is a virtual machine with its own
disk files on your machine:

| OS | Files, per pool |
| --- | --- |
| macOS | `data.raw` and `cache.raw` in `~/Library/Application Support/discobox/vz/pools/POOL_ID/` |
| Linux | `data.raw` and `cache.raw` in `~/.local/share/discobox/libkrun/POOL_ID/`, or `local-vm/POOL_ID/` there on a machine that ran a release from before the provider was named libkrun |
| Windows | `storage.vhdx` in `%LOCALAPPDATA%\discobox\wslc\POOL_ID\` |

On macOS and Linux, `$XDG_DATA_HOME` replaces `~/Library/Application Support`
or `~/.local/share` when it is set, and a provider configured with its own
state or storage directory keeps its pools' disks there instead.

Each disk has a ceiling (100 GiB of data and 50 GiB of cache on macOS and
Linux, 100 GiB on Windows) but is sparse, so a file takes only what the pool
has written. The files grow as boxes and images are added, and do not shrink
when boxes or images are removed: the space is freed inside the pool, where
new boxes reuse it, but the files on your disk stay at their largest size. A
Linux pool that runs on Docker, because the host cannot run libkrun, keeps its
boxes, images and caches in Docker's own storage instead.

**Reclaiming space.**

1. Push or collect the work you want to keep from each box first.
2. `discobox rm BOX` archives a box. Its data stays until the archive
   retention runs out: the project's, set with
   `discobox admin project update --archive-retention`, or else the server's,
   24 hours unless the server is configured otherwise.
3. `discobox admin box purge BOX_ID` destroys a box's data now, archived or
   not, and returns once it is gone. In the console, `P` purges the selected
   archived box, after asking.
4. `discobox admin pool clear-cache POOL` stops the pool's running boxes and
   empties its caches, its build cache and its registry: an image a box pushed
   there is gone until the box pushes it again. It also removes the images no
   box uses, except the sandbox base image, the newest image of each
   repository a box still uses, and any that arrived in the last hour. The boxes start again
   the next time they are used.
5. On a pool with disk files, that frees space inside the pool but not on your
   disk. To shrink the files, replace the pool with a new one on the same
   provider, then delete the old one. A pool that still has boxes, archived
   ones included, cannot be deleted, so purge them all first:

   ```sh
   discobox admin pool create NEW_POOL --provider PROVIDER
   discobox admin pool set-default NEW_POOL
   discobox admin pool rm OLD_POOL
   ```

   PROVIDER is the built-in provider, named `macOS`, `libkrun` or `Windows`
   (`discobox admin provider ls` lists them). The old pool's files are
   removed shortly after it is deleted.

### Memory and CPUs

A pool on a built-in provider (`macOS`, `libkrun` or `Windows`) runs its boxes
in one virtual machine, and they share it. By default that VM gets every
logical CPU of your machine and half of its memory: 16 GB on a 32 GB PC. That
is the most the VM may use, not what it takes when it starts. A box with no
size of its own can use the whole VM. A Linux pool that runs on Docker, because
the host cannot run libkrun, has no VM: its boxes share the host's memory
directly.

How much of that memory the VM holds at any moment is up to your operating
system. On Windows the VM is a WSL container session, and Windows manages its
memory; Task Manager shows it as `Vmmem` or `VmmemWSL`. Discobox does not
return memory to Windows itself. Linux in the VM keeps files it has read in its
file cache, so after builds, installs or databases have run, the VM can hold
well above what your boxes' programs use, up to its size.

If that is more than you want to give, make the pool's VM smaller:

```sh
discobox admin pool ls
discobox admin pool update POOL --memory 6g
discobox admin pool update POOL --cpu-vcpus 4
```

The change takes effect at once, with no restart of the server: the pool's VM
is replaced by one of the new size, which stops its running boxes. Their
workspaces, images and caches are kept. Back to the default with
`--memory 0` or `--cpu-vcpus 0`.

A built-in provider can also be given a size for every pool it hosts, in MiB
and whole vCPUs (`discobox admin provider update --help=TYPE` names its
fields). A pool's own size comes before the provider's, and `--memory 0` on a
pool falls back to the provider's size where it has one, and to half of your
memory only where it has none. Changing a provider's size needs no restart of
the server either, but it restarts the VM of every pool on that provider,
stopping all their running boxes, where a pool's own size touches only that
pool. One box can also be held to less than its pool's VM with
`discobox run --memory`.

## Credentials

Managed secrets stay outside the sandbox. A box receives a placeholder
(sentinel); the pool proxy substitutes the real credential only for allowed
requests. A binding chooses who may use a secret, which routes it allows,
and how long it lasts. Project, harness and box bindings serve different
scopes. Raw credentials, when explicitly allowed, are a different grant:
they are readable by the box.

An agent can request access it lacks. Review the destination, methods,
paths, lifetime, and the routes behind any named role. A request may ask for
use, delegation to children, or both. Decide each part; approving use does
not imply approving delegation. The console marks boxes with pending
requests; open the request action to approve or deny it. Do not approve a
role just because its name sounds appropriate.

Every request a box makes leaves through its pool's proxy: the box's network
has no other route out. Outbound requests are subject to egress policy and
auditing. Egress can be restricted to allow lists of hosts, wildcards, IP
addresses or CIDR ranges, set on the project, the pool, the harness or one
box. Isolation and
credential routing do not make agent-written code trustworthy: review code
and results before merging or running them on your machine.

### GitHub, one repository per box

To let a box push to one repository and open pull requests on it, keep your
GitHub token in a secret and bind it to each box with routes for that
repository alone. The token itself never enters the box, and the pool sends
it nowhere else.

Save this policy as `github-repo.json`. It covers Git over HTTPS to the
repository, with or without `.git` on its URL, reading it through the REST
API, and opening pull requests:

```json
{
  "version": 1,
  "description": "Push to and open pull requests on one GitHub repository",
  "parameters": {
    "owner": { "type": "pathSegment" },
    "repo": { "type": "pathSegment" }
  },
  "routes": [
    { "hosts": ["github.com"], "methods": ["GET", "POST"],
      "paths": ["/${owner}/${repo}.git/**",
                "/${owner}/${repo}/info/refs",
                "/${owner}/${repo}/git-upload-pack",
                "/${owner}/${repo}/git-receive-pack"] },
    { "hosts": ["api.github.com"], "methods": ["GET"],
      "paths": ["/repos/${owner}/${repo}/**"] },
    { "hosts": ["api.github.com"], "methods": ["POST"],
      "paths": ["/repos/${owner}/${repo}/pulls"] }
  ]
}
```

Create the secret once. Its own routes are the most any binding of it can
get, here every repository of one owner:

```sh
discobox secret create --name github --type token \
  --refresh-command "gh auth token" --max-binding-ttl 2w \
  --route 'github.com/OWNER/**' --route 'api.github.com/repos/OWNER/**'
```

Then bind it to a new box for one repository:

```sh
discobox run --bind 'github:GH_TOKEN,policy=github-repo.json,owner=OWNER,repo=REPO'
```

or to a box that already exists:

```sh
discobox secret bind github BOX --as GH_TOKEN --for 1w \
  --policy github-repo.json --policy-arg owner=OWNER --policy-arg repo=REPO
```

`discobox secret bound BOX` shows the routes the binding holds. A request
must fall on the secret's routes and the binding's both, so the token is not
sent to another repository, to GitHub's GraphQL API, or to any API call the
policy leaves out, such as merging a pull request.

The routes bound where the token goes, not what a push does. One Git push is
one request, and the branches and tags it changes are inside it, where no
route looks: the box can push to any branch of the repository, the default
branch included, delete one, or push a tag. A pushed branch can also change
a workflow, or a script one runs, and GitHub then runs it with the
repository's Actions secrets. Protect the default branch with a branch
protection rule or ruleset, and prefer a fine-grained token limited to that
repository without the Workflows permission.

`GH_TOKEN` holds a sentinel, which the pool swaps for the token only on those
routes, including inside Git's Basic authentication. A shell started before
the binding, such as an agent's tool shell, does not have the variable;
`eval "$(discobox-access env)"` loads it. So in the box, have Git load it each
time it asks, then push over HTTPS. An SSH remote does not go through the
swap.

```sh
git config --global credential.https://github.com.helper \
  '!f() { test "$1" = get || exit 0; eval "$(discobox-access env)"; echo username=x-access-token; echo "password=$GH_TOKEN"; }; f'
git push https://github.com/OWNER/REPO.git HEAD:refs/heads/my-branch
```

`gh pr create` goes through GitHub's GraphQL API, whose requests all go to one
URL that says nothing about the repository. No route can hold it to one
repository, so the policy leaves GraphQL out. Open the pull request through
the REST API instead, which names the repository in its path:

```sh
eval "$(discobox-access env)"
gh api -X POST repos/OWNER/REPO/pulls \
  -f head=my-branch -f base=main -f title='Fix the thing' -f body='What and why'
```

Anything outside the routes, another repository's API or a `gh` command that
uses GraphQL, gets a 403 that starts `blocked by proxy:`. For each further
call a box needs, add a route to the policy, such as `PATCH` on
`/repos/${owner}/${repo}/pulls/*` to edit its pull requests. A binding keeps
the routes its policy had when it was made, so bind the box again to give it
the new ones.

## Services, ports and tools

Repositories can declare services under `.discobox/services`. They start at
boot and their output appears in service tabs. A service that exits remains
exited. Listening ports are discovered or declared and forwarded while the
client is connected; the console shows where to reach them.

Tools under `.discobox/tools` open editors or other programs for a box.
`discobox tools ls` lists available tools. Repository tools run inside the
box; only user-owned tools may request execution on the user's host.

## Private Git sources

When a pool needs authentication for missing source objects, choose how this
client supplies them with `--git-credentials=ask|lend|local` on `run`, `attach`,
`start`, or `console`. The command-line option overrides `git.credentials` in
your client configuration. Omission defaults to `ask`. For example:

```yaml
git:
  credentials: local
```

This machine-wide setting covers all servers and repositories used by this
client. Saving `lend` authorizes future eligible pulls without another question.
Choosing an option in a dialog does not save it.

- `ask` explains both choices before you confirm. Without interactive input it
  fails with the configuration path and a retry command when a choice is needed.
- `lend` sends your local Git helper's username/password or token through the
  control plane to the pool for the synchronous HTTPS pull. Discobox does not
  save it in server/pool resources, cache Git configuration, or credential stores.
  Your local helper may save it on success. Discobox's use ends with the request;
  the original credential keeps its provider scope and expiry and is not revoked
  or restricted to this repository. Trust the server and pool with it. If the
  pool pull cannot finish, the client reports its switch to local fetching.
- `local` authenticates with this machine's Git configuration, downloads objects
  and sends them to the pool, without lending the upstream credential. Objects
  remain cached and the initial download travels through this machine twice.

These choices govern consent, not the location of every fetch: public sources
and commits already cached need no question. A failed delivery leaves the box
awaiting source; use the reported attach command to retry. Noninteractive
operations suppress Git, askpass, credential-manager and SSH questions; configure
a noninteractive credential helper or an SSH key and known host first.

A discobox creating another discobox uses its proxy to fetch locally and cannot
lend credentials. Use `local` there. The older `run --lend-git-credentials`
spelling still works: true means `lend`, false means `ask`; it cannot be combined
with `--git-credentials`.
