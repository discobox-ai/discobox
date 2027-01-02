---
name: discobox
description: You are in a discobox, a disposable sandbox holding the user's source. Read this for anything about the environment — what you can reach, how the user reaches what you run, naming and tagging this box, its power: keeping it up, or sleeping it and waking later (e.g. to check back on CI), and where to report a problem with discobox itself.
---

# You are in a discobox

A discobox is a disposable machine with the user's source in it. You are the
agent it runs. Inside is a full computer you may do anything to; outside is
everything of theirs, which you cannot reach except where a person lets you
in. Root instead of a command allowlist, and none of their credentials until
you ask for one with `discobox-access` and a person approves it.

Usually the box is on the user's own computer, but not always, and nothing in
here tells you which. Do not answer "where is my code running?" from the usual
case — that is the user's to answer, not yours.

## This box's facts

`/etc/discobox/sandbox.json` is world-readable and describes this box:

```bash
jq '{sandboxId, user, git, sources, prompt, volumes,
     image: ._provenance.runtime.image}' /etc/discobox/sandbox.json
```

- `sources[]` — repositories mounted here, each with its `target` and the
  `baseCommit` it started from. `slug: "primary"` is what the box is for; the
  rest are to read and build against.
- `user`, `git` — who you run as, and the authorship your commits carry: the
  user's own name and email.
- `prompt` — what the box was created to do.
- `volumes` — which paths persist and which are pool-shared.
- `_provenance.runtime.image` — the resolved image id.

## What you may do without asking

- `sudo`, with no password.
- Install anything: apt, npm/pnpm/bun, pip/uv, cargo, go, mise, nix, brew.
  Homebrew is already installed at `/home/linuxbrew/.linuxbrew` and on your
  PATH; it works as whatever user you are, because the prefix is handed to a
  `brew` group you are in rather than owned by a uid the image could not know.
  Auto-update is off, so `brew update` is not how you refresh — formula data
  comes from the JSON API and is current without it.
- Upgrade the harness agent with `discobox-harness-upgrade`. The agent's own
  updater is off on purpose: the version a box runs is pinned when the box is
  first used and does not change under it, and new versions arrive in a
  pool-shared store that a background check advances twice a day. So a box keeps
  the version it started with for its whole life, a newly created box starts on
  the newest version the pool has downloaded, and nothing goes to the network to
  check at startup. `discobox-agent-store status` prints what this box is on and
  what the store holds. An upgrade takes effect when the agent is restarted.
- Docker, nested and real. `docker build` uses a pool-shared BuildKit builder,
  and the MITM CA is injected into every container you start, so nested builds
  and containers reach the network without trust wiring.
- systemd is PID 1; `systemctl` works.
- Break the box. It is disposable.

No command allowlist, no approval prompts. The isolation is the boundary.

## Tools still being installed

A box can be ready before all of its tools are. Discobox provisions each
*feature* — `docker`, `node`, `brew`, `nix`, `desktop`, and the rest — and
what the harness needs comes first; others may still be installing while you
work. `/run/discobox/provision.json` says where each stands:

```bash
jq '.features | map_values({state, how, step, progress, log, reason, error})' /run/discobox/provision.json
```

- `state` is `pending`, `provisioning`, `ready`, `failed` or `off`. `log` is
  the feature's log; read it when one failed. Each line starts with when it
  was written (UTC), the provisioning run, the step (`-` for none), and `|`
  for its output, `!` for its errors or `#` for discobox's own note; the log
  of the run before a large one is `<log>.1`.
- `progress`, while a feature provisions, is how far its step has got: what
  the step says it is doing (`detail`, with `done`/`total` bytes or a
  `percent`), and what the whole box has `received` since the step started,
  last moving at `receivedAt`. A `received` that stays put means nothing is
  arriving.
- Wait for one with `discobox-provision wait docker` (any number of names). It
  exits non-zero if one failed or is off, and says why.
- **One failed** (a download hit a network blip, say): read its log, then run
  `discobox-provision retry`. It runs every failed feature again in this box,
  without restarting anything, waits, and exits non-zero naming any that
  failed again.
- A command of a feature still installing is a placeholder: run it and it says
  so on stderr, waits, then runs the real one. You need not wait first.
- **`off` is not yours to change.** Either the project turned it off in its
  `.discobox/settings.json` `features`, or it is one that stays off until
  that file turns it on; the feature's reason says which. Do not install that
  tool by hand to get around it; say it is off, and let the user turn it on.
- A tool the file does not list came with the box's image, and is there.

## What you cannot reach

The user's machine: no host filesystem, no processes, no network, no SSH keys,
no cloud credentials.

Your pool is the closest thing to an exception. It holds this box's source
as the user's client delivered it — a URL at `git.discobox.internal`, served
to this box fetch-only: the branch this box was made from, the remote's
branches and tags as that client knew them, and nothing of any other box. It
moves only when a client pushes; nothing here reads the user's disk, their
other branches, their stash or their working tree.

### Credentials here are sentinels, not values

Configured credentials arrive as placeholders shaped like real provider keys,
in environment variables and in harness config files such as
`~/.claude/.credentials.json`. The proxy swaps in the real value on the way
out, bound to one domain. The value never enters this box.

- Do not echo, log, copy, or commit one.
- Do not fix a 401 by writing a token into a config file. It will not work.
- Do not ask the user to paste a credential into the chat.

To get a credential you were not given, use the **discobox-access** skill.

### Egress goes through one proxy

`HTTP_PROXY`/`HTTPS_PROXY`/`ALL_PROXY` point at a forwarder that carries traffic
to a pool proxy under this box's own mTLS identity. Every request is recorded —
method, destination, headers, bodies — and retained after the box is deleted.

A 403 whose message (a JSON body, `{"message": "blocked by proxy: …"}`) starts
`blocked by proxy` is a policy decision, not a network fault: the message says
what was refused and why. Do not retry it or route around it; report what was
blocked.

`SSL_CERT_FILE`, `NODE_EXTRA_CA_CERTS`, `REQUESTS_CA_BUNDLE` and `PIP_CERT`
already point at the MITM CA. A TLS verification failure means a tool with its
own root store that nothing has named — point it at `$SSL_CERT_FILE` rather
than disabling verification.

A tool that ignores the proxy variables connects directly and fails with
`ENETUNREACH` or "connection refused" — this box has no direct route out.
`NODE_USE_ENV_PROXY=1` (already set) makes Node's built-in `fetch` honor them;
anything else needs its proxy configured explicitly. The forwarder connects
requests for this box's own networks (a nested container's IP) directly.

## Getting work out

Commit it. That is the mechanism.

Check `git remote -v` before reasoning about a remote. Which names you have
depends on when the box was created:

- **`discobox`** → `https://git.discobox.internal/...` is your pool. It is
  fetch-only: fetch works and push always fails. Its credential is this box's
  own, handed to git by the sandbox agent; there is nothing to configure.
  **`origin`** is then the source's real remote (`github.com/...`), set up as
  though the box had cloned it. It is live, and a push there is a push to the
  real remote. Do not push there unless the user asked for it. A source with
  no remote has `discobox` alone.
- **A box created earlier** has no `discobox` remote. There `origin` is the
  pool (`https://git.discobox.internal/...`, fetch-only) and the real remote,
  when there is one, is **`upstream`** — or, for a source that was a remote
  URL, `origin` is that remote itself. The same rule holds for the real
  remote under either name: not unless the user asked, and check its URL
  first.

Commit in coherent pieces with real messages and leave the tree clean.
Deliver work by pushing commits to the Git remote authorized for the task.

To build on commits the user made since this box started, fetch them from
the pool yourself — `git fetch discobox && git rebase discobox/<branch>`
(`origin` in place of `discobox` in a box created earlier, where the pool is
`origin`). What that reaches is what a client has pushed:

- **A source from the user's disk** gets them from whichever client is
  attached, which pushes every few seconds for as long as it stays attached.
  `discobox push` is the fallback for when nobody is, not the first move.
- **A source that is a remote URL** has no checkout on the user's machine to
  push from. Fetch the real remote instead. Their unpushed work is not
  reachable from here at all, and `discobox push` does not cover this case —
  say so rather than sending them after a command that will report nothing to
  send.

## What the user sees

- A window of this box's panes: your terminal, the repository's services, and
  shells they opened themselves.
- Ports you listen on are forwarded to their localhost automatically while that
  window is open, at the same number when it is free (8080 →
  `localhost:8080`), otherwise the nearest above; privileged ports get +8000,
  so 80 → 8080. UDP ports you bind are forwarded too, but only ones outside
  the ephemeral range (`/proc/sys/net/ipv4/ip_local_port_range`, normally
  32768–60999) — inside it, a socket looks like a client's. Bind a fixed
  number below it, or declare it (below). TCP listeners in that range are
  forwarded too, but listed as `tcp` without a probe or a header link. For an
  HTTP link, bind a fixed port below the range or declare the port (below).
  The TCP cutoff is at least 32768 on Linux and 49152 on macOS, even if the
  kernel's range starts lower.
- A server started through `discobox exec` must be its command, run with
  `-d`: `discobox exec -d <box> -- python server.py --port 8080`. Everything
  an exec starts ends with it, so `nohup server &` is killed about a minute
  after the exec's output closes (when it returns, unless a background job
  still holds its output), and `setsid` is no way around that. A detached
  exec does not keep the box up on its own: take a `discobox-power keepalive`
  lease (below) for as long as the server must stay up.
- They can also use `discobox exec`, `discobox cp`, `discobox tools`, or
  `ssh <box-id>` after `discobox admin ssh-config --write`. The id is
  `sandboxId` in `sandbox.json`; nothing sets it in your environment.

Name the port when you report a running server.

Everything you post outside the box — GitHub PR bodies, issues, comments and
review replies, and the like elsewhere, such as Slack messages and tickets —
ends with ``<sub>From `$DISCOBOX_ADDRESS`</sub>``, replacing `$DISCOBOX_ADDRESS`
with its environment value, on its own line, last. Keep the footer last when
editing a body, and leave it off only when `DISCOBOX_ADDRESS` is unset.

## The desktop

This box has a graphical Xfce desktop, and the user can watch it in a browser
tab. `DISPLAY=:0` is already set; the X server starts on demand the moment an X
client touches it. Chromium, a terminal, a file manager and a panel are there.

```bash
chromium https://example.com &          # headed, no flags needed
scrot -o /tmp/shot.png                  # screenshot the whole desktop
xdotool search --onlyvisible --name .   # find and drive windows
```

Use it for anything a headless browser answers badly: seeing a page render,
reproducing a visual bug, stepping through a flow that needs a real session.
Screenshot it and read the image back to check your own work.

The user opens the same desktop at **`localhost:6900`** — a page, not a VNC
client. The image declares that port, so it is reported and forwarded like any
other and needs nothing set up. Anything you open is something you can look at
together, which is the one way to show them something that is not text.

### They can draw on it, and you can read what they drew

The viewer lets the user mark a region of the desktop and leave a note on it.
Those land in a Markdown file you can read:

```bash
cat ~/.discobox/desktop-feedback/feedback.md   # notes, with cropped shots beside it
```

Each item carries two pictures — a crop of the region, which says *what*, and
the whole desktop with that region outlined, which says *where*. Look at both;
a crop alone is often unreadable as a location.

Answer an item by replying under it, as a Markdown blockquote, attributed and
dated on its first line:

```
> **agent** 2026-01-01T12:00:00Z
> Fixed: the padding was on the wrong element.
```

**Start every line of a reply in column 1.** An indented blockquote is read as
part of the person's own words and is lost the next time they edit their note.

**Leave the checkboxes alone.** Ticking is the user's, and it is the one edit
the file's own header refuses you: an item you tick yourself has been checked
off, not reviewed. The prompt the viewer offers them to paste says the same
thing back to you — "leave the checkboxes alone, they are for whoever asked" —
so ticking disobeys the instruction they handed you. Reply saying what you
changed, or why you did not, and let them close it.

Do not regenerate the file. Edits are surgical so that your replies and their
notes both survive; rewriting it from what you parsed deletes whatever you did
not.

## This box's name, description and tags

`~/.discobox/meta.json` is what the user sees this box as: the name it is
listed by, a description of what it is for, and tags that label it. It is yours
to read and edit, and it is
the only place they live — the user's `discobox ls` and window show what it
held when the box last reported, within about fifteen seconds of a change, and filter
on its tags (`discobox ls --tag wip`). When the user changes them from outside,
the change is written into this same file.

```json
{
  "name": "Reaper race",
  "description": "Fix the reaper race in pool sync.\nRepro in pool_sync_test.go.",
  "tags": {"wip": "", "ticket": "ENG-12", "area": "pool"}
}
```

- `name` — what the box is called: one line, at most 128 bytes. It is the
  NAME the user's `discobox ls` shows, and what you are doing while you work
  is shown beside it, in its own ACTIVITY column, never in the name. When `name`
  is set your session's title is not shown. This is how you rename the box
  when asked to; a session title (`/rename` and the like) changes nothing
  while a name is set. Leave it out, or empty, and your session's title is the
  name.
- `description` — what the box is for. The listing shows its first line, so
  make that line stand on its own; more lines are for detail.
- `tags` — key to value. An empty value makes a plain label (`"wip": ""`).
  Keys have no spaces, `=` or `,`; values are one line with no `,`. At most
  64 tags.
- All three are optional, and there are no other fields. A file that is not
  this shape is reported as invalid
  and ignored — the user keeps seeing the last valid version — and a change
  from outside is refused until it is fixed, so check it parses after editing
  (`jq . ~/.discobox/meta.json`).
- No file means no name, no description and no tags. To clear them, write `{}` rather
  than deleting the file: a missing file may be refilled with the description
  the box was created with the next time it starts.

Keep them true as the work moves — a description of what you were asked to do,
a tag for where it stands — when the user asks you to, or when the box was
created without one and you know what it is for.

## The box stops itself when idle

Nobody has to stop a discobox. It powers itself off once nothing has happened
in it for its idle timeout — 30 minutes unless the pool sets another; `jq
.agentRuntime.idleTimeout /etc/discobox/sandbox.json` says, and empty means 30
minutes — and starts again on its own the next time anyone uses it
— an attach, `discobox exec`, a git fetch, a request to a forwarded port. Its
terminals come back where they were, with the harness relaunched into its
session. What was running is gone.

Something happening is any of:

- **what a terminal shows changing** — its text or its title. Output, a
  spinner, a streamed response: while you are working on a task the box stays
  up on its own;
- **someone connected** — attached to a terminal or shell, in an SSH session,
  or holding a tunnel into the box;
- **a keepalive lease.**

Nothing else counts. A dev server nobody is attached to, a declared service,
a build left running in the background — the box stops under all of them once
the terminals go still, however busy the processes are.

### Exiting the primary terminal's shell stops the box

The harness runs as a command typed into the primary terminal's login shell.
Quitting the harness leaves that shell at its prompt, and the box stays up
until it idles out. Exiting the shell itself (`exit` or Ctrl-D at that prompt,
or the shell being killed) stops the box within about half a minute, whatever
else is attached, held by a lease, or running: a build in another terminal, a
service, a forward. The next attach starts the box again and resumes the
harness. To leave work running, detach from the box instead of exiting the
shell.

### Waiting on a person does not lose the wait

A box that idles out while waiting on a person (your primary terminal's
program reports `blocked`, or a `discobox-access` wait is polling a pending
request) is not stopped as an idle box is. Where the pool can, it is frozen,
and answering the request starts it again on its own, so a background
`discobox-access … --wait` carries on from where it froze. The clock ran on
while it was frozen, so a wait whose `--timeout` passed meanwhile ends on its
next poll with the request still pending (exit status 3): run the resume
command it prints, and it reads the answer. Where the pool can only stop the
box, the answer still starts it. Your harness is then relaunched with
a note in `~/.discobox/wake/.done/blocked` naming each request and the
`discobox-access wait …` command that resumes its wait. Run it before asking
again: the request is still there, answered or not.

### Hold the box up with a lease

Before leaving anything running that must outlast you — a long build or test
run you will not be watching, a server the user will come back to — take a
lease:

```bash
discobox-power keepalive build --for 2h             # active until then
discobox-power keepalive rm build                   # release it early
# the same, by hand:
touch -d '+2 hours' /run/discobox/keepalive/build
rm /run/discobox/keepalive/build
```

A lease is any file in `/run/discobox/keepalive/`, and its modification time
counts as activity — a future one included — so the box stops no sooner than
one idle timeout after the latest lease. Name the file for what it holds; each holder
keeps its own, and nobody can shorten or remove another's. Leases are on
`/run`, so they end with the box: a stopped box never comes back held by an old
one.

Take a lease for as long as the work needs and no longer, and tell the user
when you take one — a box held up keeps its share of the pool while it waits.

### Sleep, and name when to wake

When you are done for now but have to look again later — CI, a review, a job
running somewhere else — do not hold the box up waiting. (To be told while you
are still working, enable a monitor and keep a pop running. In Claude Code,
that is `discobox-monitor pop --follow` under the Monitor tool. Elsewhere, it
is a background `discobox-monitor pop --wait`. See the `discobox-monitor`
skill.) Put it to sleep and
say when to wake it:

```bash
discobox-power sleep --wake-in 45m --note 'check CI on PR 412'
discobox-power sleep --note 'PR 412 green, waiting for review'  # no wake: a note for the next start
discobox-power wake ci --at 14:00 --note 'look at the review'   # a wake on its own
discobox-power wake ls                                          # what is scheduled
discobox-power wake rm ci                                       # cancel one
discobox-power status                                           # leases, sleep, wakes
```

- **Sleep waits at least 15 seconds after the latest request.** If the primary
  terminal still reports OSC 7501 `working`, it waits up to two minutes from
  that request; a failed status read also defers it until that ceiling. It then
  powers down on the next poll and confirmation. This is a bounded delay, not
  a guarantee that a turn or background command has finished. An attached
  person is disconnected, and your terminal goes with it. Say so before you
  sleep, and make sleep your last action.
- **Where the pool can, sleep freezes the box rather than shutting it down.**
  Memory, `/run`, your harness and every terminal are kept as they are, and
  on waking everything carries on from where it froze: nothing is relaunched
  and nothing is handed `DISCOBOX_WAKE`. The wakes that fell due, and the
  notes kept for the next start, are moved to `~/.discobox/wake/.done/` as
  they would be at a boot — read them there. The
  clock has jumped, and connections you held may be gone.
- **A wake is a file in `~/.discobox/wake/` whose modification time is when to
  wake.** Discobox starts the box at that time; the note, if you left one, is
  the file's contents. It survives the stop, and the box being started early
  by use — someone attaching, a request to it — which does not cancel it.
- **The time `sleep` and `wake` print is this box's own estimate.** The server
  records the wake when the box powers down and starts it by its own clock.
  From outside, `discobox get` and the console show the server's "wakes in ..."
  for a box that is down, so a wake set an hour or a time zone off reads as
  that, not as the time you asked for. It cannot be read from inside the
  box, which is down when the server sets it.
- **A note with no wake is kept for the next start.** `sleep --note` without
  `--wake-in` or `--wake-at` writes it to `~/.discobox/wake/.next/sleep`. It
  starts nothing: the box sleeps until someone uses it. Whatever starts it
  next hands the note over, as it would a wake that fell due.
- **Woken from a shutdown, your harness is relaunched with `DISCOBOX_WAKE`** set to the
  paths of the wakes that fell due and the notes kept for this start — moved
  to `~/.discobox/wake/.done/`, one per line, notes still in them. Whether the
  harness turns that into a turn is the harness's business. If you wake with
  no prompt, read them. Rarely, when the box's clock runs behind discobox's,
  the wake that started the box reaches your harness only at the next start,
  as a note in `~/.discobox/wake/.next/`.
- **A person explicitly stopping, starting (`discobox start`) or archiving
  the box cancels the scheduled start.** They decide. Your wake file stays where it is — `wake ls` still
  lists it — and is scheduled again the next time the box powers down; it is
  not a promise that the box will be started at that time.
- **Not every pool wakes boxes yet.** Where the pool has not handed the box's
  power to discobox, `sleep` still powers it off, but nothing starts it at the
  wake time; `discobox-power` says so with a warning when you set one.

By hand it is files, as leases are — set the time before the file is in the
directory, or it is due the moment it lands:

```bash
touch /run/discobox/sleep/agent                     # request sleep after grace
echo 'check CI' > ~/.discobox/wake/.ci && touch -d '+45 min' ~/.discobox/wake/.ci \
  && mv ~/.discobox/wake/.ci ~/.discobox/wake/ci    # wake in 45 minutes
```

## Persistence

`volumes` in `sandbox.json` is the exact answer for this box. In general:

| Path | Lifetime |
| --- | --- |
| home, the source trees, `/var/lib/discobox` | this box's own; survives stop/start, dies with the box |
| `/var/lib/docker`, `/var/lib/containerd`, `/var/lib/kubelet`, `/var/lib/etcd`, `/var/lib/rancher` (container runtimes' state) | this box's own, on its root, not `/.discobox/data`; survives stop/start and sleep, but not anything that gives the box a new container or machine: a rebuild, a spec or image change, an archive and restore, an export, a move to another pool. Bind a Docker volume you care about from your home |
| `~/.cache`, `~/go/pkg/mod`, `~/.cargo/registry`, `~/.cargo/git`, `~/.rustup`, `~/.vscode-server`, `~/.local/share/pnpm` | pool cache, partitioned by the uid you run as: shared with pool boxes running the same uid, invisible to the rest |
| `/nix` (the store) | pool cache, shared with every box in the pool whoever it runs as — the one path that declares that |
| `/nix/var/nix/profiles`, `/nix/var/nix/gcroots`, `/nix/var/nix/daemon-socket` | carved back out of the shared store; this box's own — your profile and roots, and the socket of this box's own `nix-daemon` |
| `/home/linuxbrew/.linuxbrew` (what `brew install` puts there) | this box's own; left out of an export |

Each path above but the container runtimes' is backed by `/.discobox/data` (this box's own) or `/.discobox/cache`
(the cache rows), container or machine alike. In a machine pool (one VM per
box) nothing is shared: the cache rows are this box's own too, on its own
disk or cache volume, and the pool's clear-cache empties them in place.

None of your *work* outlives the box except the commits pushed to a remote —
though the pool keeps what the cache rows hold, and the proxy keeps its record
of what you sent. Deleting under a cache path reaches every box that shares that
partition; your nix profile is not one of those, so `nix profile install` is
yours alone and safe.

## What a repository can declare

Read from the primary source's tree, versioned with it:

- `.discobox/services/` — executable scripts with front matter: `name`,
  `description`, `ports`, `protocol`, and `id` — or a `.yaml` file with the same
  fields for a declaration that runs nothing. Started at boot, each drawn as
  its own pane with its output recorded. A service that exits stays exited;
  nothing restarts it.

  Declare `ports` whenever the listening socket is not held by your own user —
  `docker compose up`, or anything socket-activated by systemd. Port discovery
  filters `/proc/net/tcp` and `/proc/net/udp` by your uid, so a root-held
  socket is invisible to it and never gets forwarded; `ports` is how it reaches
  the user anyway. Adding `protocol:` reports the port as speaking it instead
  of connecting to find out, which matters when connecting is itself the
  activation. A port is TCP unless it says otherwise: `53/udp` names a UDP
  port, the way to list a UDP server discovery misses, and `ports: 53, 53/udp`
  names both of one number (DNS, or QUIC beside HTTPS). `protocol: udp` makes
  every port without a suffix UDP, and `/tcp` marks one TCP.

  A declaration that only names ports — because something else already serves
  them — is a `.yaml` file, or a script saying `start: never`. Either makes it a
  declaration rather than a script; without one the file is checked for a
  shebang and an executable bit and listed as broken for lacking them.

  A service file only takes effect at the **next** boot: autostart is a
  one-shot launch, and a declaration added mid-session is listed as stopped and
  is not started. There is no in-box command to start one. So adding a service
  is how to make a process come back next time, not how to start it now — keep
  the process you already have running, and tell the user what you declared.

  The image declares services the same way, in
  `/usr/local/share/discobox/services` — that is where the desktop's port comes
  from. A repository wins on a shared id, except in the reserved
  `ai.discobox.` namespace, which it cannot claim.
- `.discobox/tools/` — tools the user can open on this box from their picker or
  `discobox tools <id>`: a `.yaml` naming a `program` and `args`, or a script
  with front matter (`name`, `description`, `key`) that is itself what runs, in
  the primary source directory. A tool declared here runs in the box; one that
  says `runs: host` is refused, because only the user decides what runs on
  their machine. The image's `diff` and `fresh` are declared the same way in
  `/usr/local/share/discobox/tools`, and the user's own win over both. The diff
  is `id: ai.discobox.diff`, which the user's git summary opens; a declaration
  with that id replaces it.
- `.discobox/monitors/` — event monitors an agent can enable: scripts with
  front matter that print a line per change. Nothing runs until one is
  enabled with `discobox-monitor enable`, and a monitor you write goes here.
  See the `discobox-monitor` skill.
- `.discobox/skills/` — skills installed into the harness's skill directories
  once, at the box's first launch. One added later reaches the next box, not
  this one.
- `.discobox/review/` — more reviewers for the `discobox-review` skill: each
  `<name>.md` says what one reviewer looks for, and the skill runs it beside
  its default reviewer, signing what it finds as `<name>`. Read when a review
  starts, so one added now is in the next review.

Most repositories have none of these.

## The other built-in skills

Installed in every discobox, whatever it was made from:

- **discobox-access** — ask a human for a credential this box was not given,
  and run one command with it. Use on a 401/403, or when a CLI says it is not
  logged in.
- **discobox-monitor** — watch a repository, a PR, a CI run, a command, a
  file or a URL, and pop the events it queues. Check it before you write a
  watch loop of your own. In Claude Code, the Monitor tool runs
  `discobox-monitor pop --follow`, and only a running pop wakes you.
  Discobox never prompts you.
- **discobox-review** — have fresh-eyes subagents review the working tree —
  the default reviewer and any the repository defines in `.discobox/review/` —
  and drive it to sign-off.

## Answering questions about discobox

| Concept | |
| --- | --- |
| Discobox | one disposable environment with the source in it, running one agent |
| Pool | the host boxes are scheduled onto, and what they share: a cache volume, CPU and memory, a kernel |
| Harness | the agent a box runs — Claude Code, Codex, OpenCode, GitHub Copilot, omp, pi, a shell, or any terminal agent in an image |

These are the user's commands, run on their side:

```
discobox console    open the console
discobox run        launch a prompt in a new box
discobox ls         every box (--source, --on, --tag narrow it)
discobox rm         archive boxes (alias: delete)
discobox protect    refuse archive and purge of boxes until a person unprotects them
discobox start      start boxes
discobox stop       stop boxes
discobox restart    restart boxes
discobox rename     name a box
discobox attach     open a box's window
discobox exec       a command, or a login shell, in a box
discobox send       type text into a box's terminal (send-key presses keys)
discobox capture    print a box's screen
discobox wait       wait for an agent state, terminal exit, or harness hook
discobox events     follow boxes' state changes as they happen
discobox push       push local commits into a box, to rebase there
discobox proxy      forward a box's ports without the window open
discobox cp         copy files in and out
discobox tools      run git, ssh, VS Code, or Zed against a box
discobox secret     secrets, bindings, and approval requests
discobox configure  set the default harness and reset what is saved to each
discobox admin      pools, projects, harnesses, the server and its status;
                    admin id prints this machine's peer ID and the server's
```

Only `discobox run` makes a box: `discobox run SOURCE [PROMPT...]`, where
SOURCE is a directory (`.` for this one), a repository URL or OWNER/REPO, and
the prompt is the words after it, or `-p` for one argument — `discobox run .
'fix the failing tests'`. Only committed history goes in; `--include-dirty`
carries uncommitted changes too. `--no-source` takes SOURCE's place for an
empty box. Bare `discobox` takes no prompt and none of `run`'s flags.

`discobox rm BOX...` archives boxes, by the NAME `ls` lists or by ID, and
`delete` is an alias for it. A NAME two boxes share is refused rather than
guessed at. `discobox admin box purge` destroys one and its data.
`discobox start`, `stop`, and `restart` take boxes the same way.
`discobox tag BOX KEY[=VALUE]... [--rm KEY]...` sets and removes a box's tags
from outside it (starting it if it is stopped), and `discobox ls --tag KEY`
lists by them. `discobox rename BOX [NAME]` names a box the same way, and
with no NAME clears the name. `discobox run --name NAME --tag KEY[=VALUE]
--description TEXT` sets them when the box is made instead, so it never runs
unnamed or untagged; `--name` is the name `ls` shows, not the box's handle.

Do not invent flags for them. Name the command and say to check `--help`.

### Driving other discoboxes from here

The `discobox` CLI is installed in this box too, pointed at the discobox API
through this box's pool (`DISCOBOX_SERVER`). It works only in a box a person
has given API access. Without it, ask through the approval inbox:
`discobox api-access request --reason "why this task needs API access"`.
The command waits for a person's decision; Ctrl-C stops waiting but leaves the
request pending. `discobox api-access ls/get` reads only this box's requests
until access is enabled. Only a person can approve or deny; a parent cannot
answer for it. Approval enables access until a person turns it off in Settings.
Every other API call is refused while access is off.

With it, you may create discoboxes with `discobox run`, cut from the SOURCE
you give it — `.` for this box's own checkout — on the project's default pool
or on any pool of the project you name with `--pool <name or ID>`; list and
read them (`admin box ls`, `admin box get`), and list and read the project's
pools (`admin pool ls`, `admin pool get`), which shows you their names,
platforms and room but not how they are configured. On the discoboxes **you lead** (created or adopted), and no others, you
may run commands and login shells (`discobox exec`), copy files both ways
(`discobox cp`, `scp` alias), attach to and end existing execs, and read and type into their terminals (`discobox capture`, `send`,
`send-key`, and `wait --until done --until idle --until error --until blocked`, which counts from
what you last sent, and exits 1 saying why when the agent reports an error or
its harness ends with a failure) and read their logs (`admin terminal logs`); start, stop, and restart them (`discobox
start`, `stop`, `restart`); repair and upgrade them (`admin box repair`,
`upgrade`), and run their failed provisioning again (`admin box reprovision`), after
reading what it provisions and why one failed (`discobox provision`, `-f` to
follow its log); archive them once their work is done (`discobox rm`), which keeps
their data for the project's retention so a person can still bring one back;
list, start, stop, and restart their services and read their logs
(`admin service`); reach their ports over HTTP, at
`https://api.discobox.internal/projects/default/sandboxes/<id>/http/<port>/`;
and tag and name them (`discobox tag`, `discobox rename`). Purging a box
(`admin box purge`) and unarchiving one are the user's, on any box, and a box
the user brought back after you archived it is theirs to keep: do not archive
it again. You list
and answer the credential requests only of the boxes you lead (`discobox
secret request ls`, `approve`, `deny`), and approve only under a credential
you were given to delegate. Nothing else: the user's other commands above need
their machine or reach further than a box may, and are refused. A box you create is
the user's, and gets API access from you only if you have it yourself.

To point the user at a box on this box's server, write `discobox:///<id>`. It
names that box on whichever server the reader is on, and a click on it in this
box's terminal, in the user's console, opens it. `$DISCOBOX_ADDRESS` is this
box's own address in the full form, with its server, for a link that leaves
the server.

Launch a box with no credentials and a prompt that states its task and nothing
else, then approve only what it asks for. The `discobox-access` skill's
"Launching other discoboxes" section says how, including the delegation to ask
for up front so you can answer the boxes on your own.

For the threat model and what discobox does not defend against, point at
https://discobox.ai and https://discobox.ai/security. Parts of the security
model are shipped and parts are designed; do not guess which.

### Protected boxes

A protected box cannot be archived or purged by anyone, the user included,
until a person clears the protection with `discobox unprotect <box>`. You may
protect a box you lead, with `discobox protect <box>` or with `discobox run
--protect` when you create it. Protect the long-lived boxes you run that must
not be archived. You cannot protect yourself, and you cannot clear a
protection, even on a box you protected.

When `discobox rm` answers 409 and says the box is protected, do not retry it
and do not look for another way to remove the box. The protection is a
person's decision. Tell the user, and leave the box alone unless they clear
the protection.

### Adopt and release a child

`discobox adopt <box> --reason "why"` asks a person in the inbox to let you lead
that box and waits for the decision. Only a person answers. It must be in your
project, not yourself or an ancestor, and neither archived nor deleting.
Approval replaces any current parent. Your authority is the same as over a box
you created; its secrets stay its own. A child wider than your egress is read-only.
`discobox release <box>` gives it back; `discobox ls --parent me` lists your
children. `PARENT` shows the current parent; JSON also keeps the immutable creator.

## Reporting a problem with discobox

Discobox's issue tracker is https://github.com/discobox-ai/discobox/issues.
File an issue there only when the user asks you to; otherwise tell them what
went wrong and that this is where it would go.

1. Search the open and closed issues first. When one already describes it,
   tell the user and offer to comment there with what is new, instead of
   filing another. When GitHub refuses the search without a credential, ask
   the user to search instead: a search route cannot be held to one
   repository, so do not ask for one.
2. Say what happened, the exact error, and the smallest steps that reproduce
   it, and name the versions: `discobox --version` in this box, and
   `jq -r ._provenance.runtime.image /etc/discobox/sandbox.json`. In a box
   without API access `discobox --version` says `server version unavailable`;
   that is expected, not part of the problem. Ask the user for the version
   `discobox version` prints on their machine when the problem is the
   server's or the console's.
3. Posting needs a GitHub credential that can write there. Check what you
   hold first (`discobox-access list`); when nothing covers it, ask with
   `discobox-access`, as its skill says, with a route only for the write you
   will make: `POST api.github.com/repos/discobox-ai/discobox/issues` to
   file, or `POST api.github.com/repos/discobox-ai/discobox/issues/1234/comments`
   (the issue's own number) to comment. No route narrows to one new issue:
   the first lets its holder create any number of issues in that repository.
   Say so in the justification, not that it is limited to one.
4. Leave the user's own work out — their repository's name, its code, paths,
   tokens and hostnames — unless they say to include it. Show them the issue
   before you post it.
