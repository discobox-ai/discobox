# Getting started

This manual describes the release the documentation site shows it for. The
installers below install the latest release on their channel. To run exactly
these commands, install the manual's release by its tag.

## Install

Discobox runs on Linux, Windows 11, and macOS on Apple Silicon. Windows 10 and
Intel Macs are not supported, and the installers refuse them.

On macOS or Linux, install the stable channel with Homebrew:

```sh
brew install discobox-ai/tap/discobox
```

Or use the stable installer on macOS or Linux:

```sh
curl -sSfL https://discobox.ai | sh
```

On Windows 11, run this in PowerShell:

```powershell
irm https://discobox.ai/install.ps1 | iex
```

Windows 11's Smart App Control blocks a program that is neither code-signed
nor already known to Microsoft. If it blocks `discobox.exe`, the installer says
so and removes the file again. For a build that is not code-signed, the way to
run it is to turn Smart App Control off in Windows Security > App & browser
control > Smart App Control settings, then run the installer again. That turns
it off for every program on the machine, and on some Windows builds it can't be
turned back on without reinstalling Windows. If the installer says an
Application Control policy blocked it instead, your organisation's policy is
the cause: ask its administrator to allow Discobox.

Some network resolvers block newly registered domains. If `discobox.ai` does
not resolve on your network, use Homebrew, which downloads from GitHub. Or
fetch the same stable installer from the GitHub release:

```sh
curl -sSfL https://github.com/discobox-ai/discobox/releases/latest/download/install.sh | sh
```

```powershell
irm https://github.com/discobox-ai/discobox/releases/latest/download/install.ps1 | iex
```

When the Discobox download mirror is unreachable, both installers fall back
to GitHub. So does the server download the CLI makes on first use.

The edge installer includes release candidates and other prereleases. To
install one published version, pass its tag in place of `TAG`, such as the
tag of the release this manual describes:

```sh
curl -sSfL https://discobox.ai | sh -s -- --version TAG
```

```powershell
& ([scriptblock]::Create((irm https://discobox.ai/install.ps1))) -Version TAG
```

`discobox-beta` is Homebrew's beta channel. It installs the newest dot
release, never an `-rc` tag. To try the main branch, install its newest build
with `curl -sSfL https://main.discobox.ai | sh`. Main builds are kept for
fourteen days. All channels share one local state, so two installs cannot run
their servers at the same time.

On Linux, the built-in provider needs Docker, installed and usable by the
user the server runs as. On first use Discobox may download the server, images
and agent bundles, which takes time and needs network access. A remote server
runs its pools on the server side.

On macOS and Windows, and on Linux where libkrun runs, the built-in pool runs
its boxes in a virtual machine that may use up to half of your computer's
memory. On Windows that memory is not always given back while the VM runs. To
set a smaller size, see [Memory and CPUs](concepts.md#memory-and-cpus).

The pool's boxes share that VM's memory. When it runs out, the kernel kills
one process to free some, and it may be in a box other than the one that grew:
`discobox ls` then says `out of memory` in the ERROR column of the box it was
in. Give a box memory of its own with `discobox run --memory 4g`, so a process
that outgrows it is the one killed, or give the pool more with
`discobox admin pool update POOL --memory 8g`.

Discobox writes an SSH alias for each box to its local state directory. It
can also add Include lines for them to your SSH config, if you agree. The
first time Discobox syncs the SSH config at a terminal, it asks, with Yes
selected. Without a terminal, it edits your SSH config only if you already
agreed. With the Includes in place, `ssh BOX_ID` connects through the Discobox
server, and editors that connect over SSH use the same configuration. Under
WSL, your choice covers both the Linux and the Windows OpenSSH. Change it with
`discobox admin ssh-config enable` or `discobox admin ssh-config disable`.
`discobox admin uninstall` removes the Includes Discobox manages.

## Verify a download

The installers check every binary they download against digests written into
the installer itself. To check a download without trusting `discobox.ai` or the
mirror it came from, verify its build provenance with the GitHub CLI. Every
file a release or main build publishes is attested by the GitHub Actions
workflow that built it, in `discobox-ai/discobox`, whichever repository the
file was downloaded from.

Name both the workflow that signed the file and the ref it ran from. `--repo`
alone accepts an attestation made by any workflow in the repository, and
`--signer-workflow` alone accepts that workflow run from any branch.

| What you installed | `--signer-workflow` | `--source-ref` |
| --- | --- | --- |
| A release (stable, beta, edge, or a version such as `v0.20.0`) | `discobox-ai/discobox/.github/workflows/release.yml` | `refs/tags/TAG` |
| A main build (the main channel, or a version ending `-main.N.gSHA`) | `discobox-ai/discobox/.github/workflows/main-build.yml` | `refs/heads/main` |

Replace `TAG` with the tag of the release you meant to install, taken from
GitHub rather than from the file you are checking, which could name any tag.
The newest stable release's is
`gh release view --repo discobox-ai/discobox --json tagName --jq .tagName`. A
release republished by hand is signed from its tag too. Before that, one was
signed from `main`: if a release's tag finds no attestation, check it with
`--source-ref refs/heads/main`.

To check a binary you already have, such as one installed by Homebrew or an
installer:

```sh
gh attestation verify "$(command -v discobox)" \
  --repo discobox-ai/discobox \
  --signer-workflow discobox-ai/discobox/.github/workflows/release.yml \
  --source-ref refs/tags/TAG
```

```powershell
gh attestation verify (Get-Command discobox).Source `
  --repo discobox-ai/discobox `
  --signer-workflow discobox-ai/discobox/.github/workflows/release.yml `
  --source-ref refs/tags/TAG
```

To check the installer before it runs, save it to a file, verify it, then run
it. A verified installer checks each binary it installs against the digests it
carries, so those binaries are covered too:

```sh
curl -sSfL https://discobox.ai -o install.sh
gh attestation verify install.sh \
  --repo discobox-ai/discobox \
  --signer-workflow discobox-ai/discobox/.github/workflows/release.yml \
  --source-ref refs/tags/TAG
sh install.sh
```

```powershell
Invoke-WebRequest https://discobox.ai/install.ps1 -OutFile install.ps1
gh attestation verify install.ps1 `
  --repo discobox-ai/discobox `
  --signer-workflow discobox-ai/discobox/.github/workflows/release.yml `
  --source-ref refs/tags/TAG
powershell -ExecutionPolicy Bypass -File .\install.ps1
```

Run a verified installer with no arguments, and with `DISCOBOX_VERSION` and
`DISCOBOX_CHANNEL` unset. Given a version or a channel, it downloads and runs
another release's installer, and nothing checks that one. To verify a
particular release, download `install.sh` or `install.ps1` from that release's
assets on GitHub, verify it as above, and run it with no arguments.

A passing check says which workflow, ref and commit built the file. It does not
say that commit was reviewed or is safe to run: a release's workflow runs from
whatever commit its tag points at, so the check is only as strong as control
over who can push tags to `discobox-ai/discobox`.

Releases published before attestations were added, `v0.20.0-rc.1` and earlier,
and main builds from before then, have none: `gh attestation verify` finds no
attestation for them.

## Take the tour

Start the guided tour from your host:

```sh
discobox run discobox-ai/tour
```

If asked, select a default harness. The tour opens full screen in the box,
before that harness starts. Use the mouse or the keyboard, and take the
chapters in any order. It needs no agent account, and the shell harness works
too.

**Continue to my harness** starts the harness and skips the tour on later
starts of this box. **Exit tour** leaves you in a shell and does not start
the harness. Replay
the tour from a shell in the box with `.discobox/scripts/pre-harness --replay`.
Detach with Ctrl-A then d, and come back from your host with
`discobox attach BOX`. When you are done, archive the box with
`discobox rm BOX`. Replace BOX with its name or ID.

The tour is ordinary repository code that runs inside the sandbox.
[Repository startup scripts](repository-scripts.md) says how and when that code
runs.

## Configure and run

Open a terminal in a committed Git repository:

```sh
cd ~/src/my-project
discobox configure
```

A harness is an agent program with its saved configuration. Choose one with
the arrow keys and press **s** to make it the default. Sign in and change its
settings inside a running box, as you would on your own machine. Then use the
console list's **H** action to review those changes and save them for future
boxes. Credentials may need a person's approval.
[Concepts](concepts.md#credentials) explains how access works.

Create a box and open its workspace:

```sh
discobox run . 'fix the failing tests'
```

`.` is the source, and the words after it are the agent's prompt. Each box
gets its own checkout at the commit you select. Uncommitted files stay on your
machine unless you add `--include-dirty`.

A run names three things: the harness, the source and the task. Choose a
harness for one run with `-H`, and give a repository as the source instead of
a directory:

```sh
discobox run -H codex OWNER/REPO -p 'fix the flaky retry test'
```

Without `-d`, your terminal becomes the box's window. It shows the harness's
own interface, with shells and services beside it. Press **Ctrl-A**, then
**d**, to detach. The box keeps running.

For an empty box, use `discobox run --no-source`. To start a task without
opening its workspace, add `-d`. Run then prints the box's ID:

```sh
discobox run -d . 'investigate the slow build'
discobox ls
```

To come back, open the console with `discobox console`, or attach to the box
with `discobox attach BOX`. Replace `BOX` with the box's name or ID. When
several boxes share a name, Discobox refuses the name, so use the ID.
`discobox` with no command prints help.

## Work and collect the result

In the workspace, the agent terminal is on the left. Press **Ctrl-A**, then
**s**, to open a shell. Use it to run your project's checks. **Ctrl-A**, then
**q**, leaves the console. Sessions keep running, and the box does not stop.
The [Console guide](console.md) covers the other keys.

Ask the agent to commit its changes and push a branch to a Git host for
review. Grant only the access that task needs. Review and merge through your
normal Git workflow. The box's source origin is read-only, so a commit in the
box does not change your original checkout. A commit that exists only in a
box has no remote backup.

`discobox stop BOX` stops a box, and `discobox start BOX` starts it again.
`discobox rm BOX` archives it and removes it from the normal list.
`discobox ls --archived` lists archived boxes until they are purged. Purging
destroys their stored data. Collect your work before you archive a box, and do
not keep your only copy in an archived box. [Disk use](concepts.md#disk-use)
says how much space boxes take and how to get it back.

## If something does not work

Run `discobox --help` or append `--help` to any command. `discobox version`
prints the client version and asks the server for its version. It does not
start a server. `discobox admin server status` and
`discobox admin server logs` show the local server's state and logs.

If your outer terminal intercepts a key, check its keyboard settings. You can
change the console's leader key with `DISCOBOX_LEADER` or
`discobox console --leader ctrl+b`. `--server SERVER` selects a remote server.
Connection and provider failures then concern that server's host, which may
not be your machine.

### VPN and proxy software on Windows

Some VPN and proxy tools add a layered service provider (LSP) to Windows
networking, and it loads into every program that uses the network. Discobox
talks to the pool VM through sockets that WSL hands back to it, and an LSP can
refuse them. Every operation in the pool VM then fails with
`HRESULT 0x8007273D (WSAEOPNOTSUPP: operation not supported)`, and the pool
keeps retrying. The error names the component when Discobox can find it, for
example `ASProxy64.dll`. `netsh winsock show catalog` lists every provider;
entries that are not from Microsoft are the ones to look at.

WSL exempts its own programs from LSPs, but not Discobox's. To fix it, do one
of these:

- Switch the tool to a mode without the LSP, or uninstall it.
- Exempt `discobox-server.exe`, the program that receives those sockets, from
  LSPs by setting its Winsock application category to `LSP_SYSTEM`. This needs
  administrator rights. Tools that make the `WSCSetApplicationCategory` call,
  such as `NoLsp.exe`, can do it. The server's own network traffic then no
  longer passes through the LSP; if the tool is your organization's VPN or
  security software, check with whoever manages it first. Each Discobox
  version stages its own copy of `discobox-server.exe`, so exempt it again
  after an upgrade. `discobox.exe` does not need it.

Then restart the server with `discobox admin server shutdown`; the next command
starts it again.

### An elevated terminal on Windows

Discobox keeps its boxes, secrets, and pools in the profile of the Windows
account it runs as. An elevated terminal can run as another account than the
one you signed in with, and then it has a profile of its own:

- With Windows Administrator protection turned on, "Run as administrator" runs
  the terminal as a separate account, `ADMIN_<you>`.
- When a standard user elevates by typing an administrator's credentials, the
  terminal runs as that administrator.

While your own server is running, such a terminal uses it, like any other.
A server started from such a terminal would come up with none of your boxes,
so when yours is not running, Discobox refuses to start one there and says so.
Run `discobox` from a terminal that is not elevated.

If you want that account's own separate Discobox, set
`DISCOBOX_ALLOW_SEPARATE_ACCOUNT=1` in that terminal. Both accounts' servers
listen on the same local pipe, so only one of them can run at a time. Run
`discobox admin server shutdown` from an elevated terminal to stop the
elevated account's server before you use Discobox from a normal terminal
again: a normal terminal can't reach that server, so it can't stop it either.

An administrator who elevates without Administrator protection keeps their own
account, and the elevated terminal uses the same Discobox as any other.
