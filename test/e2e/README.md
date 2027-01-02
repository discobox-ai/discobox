# End-to-end tests

There are two sets of tests here. [`cli`](cli) tests the CLI's commands, and most
of this page is about it. [`upgrade`](upgrade) upgrades a server from one release
to another. [The upgrade test](#the-upgrade-test) describes it. The code that
both use to run the CLI is in [`testcli`](testcli).

The CLI tests run the real `discobox` CLI against a real server and real boxes.
Each test checks what a person sees: the output, the exit code, and the error
text.

They cover these commands:

- The commands that make, list, use, change, and delete a box: `run`, `ls`,
  `exec`, `stop`, `start`, `restart`, `pause`, `rm`, `protect`, `unprotect`,
  `rename`, and `tag`.
- The commands that type into a box's terminal, read its screen, and wait on
  it: `send`, `send-key`, `capture`, and `wait`.
- The command that joins a box's terminal: `attach --raw`. Without `--raw`,
  `attach` opens a window, which needs a terminal, so it has no test.
- The commands that move commits between a checkout and a box: `push` and
  `pull`.
- The command that forwards a box's ports to this machine, and the one that
  tells you when a box waits on you: `proxy` and `notify`.
- The commands that copy files, change a box's skills, show what a box
  installs, and print its state changes: `cp`, `skills`, `provision`, and
  `events`.
- The commands that manage secrets, release a box from its parent, and run a
  development tool on a box: `secret`, `release`, and `tools`.
- The commands that need no box: `version`, `completion`, and `skill`.

## Run them

`go tool task ci:e2e:cli` builds this checkout, starts a server of its own with
Docker, runs every test, and deletes all of it. It runs four tests at a time,
which `PARALLEL` in `ci.py` sets. It needs Linux and a Docker daemon. Add
`RUN='^TestStop$'` for one command's tests.

Add `VERSION=main` to test the newest published main build. Nothing is built
from this checkout then, except the tests. `VERSION=<version>` tests an older
main build, such as `v0.20.1-main.5050.gfbcca67`. Main builds are kept for 14
days.

The `E2E CLI` workflow runs this target. What it tests depends on what started
the run:

| Started by | Tests | Run against |
|---|---|---|
| A main build that was published | All | The newest published main build |
| The nightly schedule | All | The newest published main build |
| A pull request that changes only files in `test` and `docs`, and Markdown files at the top of the repository | Those of the changed test files | The newest published main build |
| Any other pull request that changes a test file | Those of the changed test files | A build of the pull request |
| A person | All | A build of the commit that the run is started on |

After a main build and at night, the workflow checks out the commit that the
main build was made from. The tests and the build then match. Not every commit
on `main` gets a build of its own, so a commit can be tested first in a later
commit's build.

On a pull request, the workflow runs only the tests of the commands whose test
files the pull request adds or changes. A change to `cli/stop_test.go` runs all
of `TestStop`. If a test depends on a change that is on `main` but not yet in a
published build, it fails on a pull request that changes only tests. Run the
workflow again after the next main build.

A pull request that changes only a helper file, `testcli`, `ci.py`,
`test/ux-smoke/run.py`, or the code under test runs no end-to-end CLI test. Run
`go tool task ci:e2e:cli` yourself before you merge a change to a helper file,
`testcli`, `ci.py`, or `run.py`. After a change to `ci.py`, run it with
`VERSION=main` too.

`go tool task test:e2e:cli` runs the tests against a `task dev` that is already
running. Add `RUN=TestStop` for one command's tests, and `SERVER=<url>` for
another server. The server needs the built-in `shell` harness.

Without a server, `go test ./test/e2e/cli` skips the tests that need one. It
still checks their names, so every CI run does too.

## Write a test

The tests are in [`cli`](cli). Each command has one file and one test function,
such as `TestStop` in `cli/stop_test.go`. The tests of `send-key` are in
`TestSendKey` in `cli/send_key_test.go`, and the totals call them `send-key`.
Keep to these names, because a pull request's run finds a changed file's tests
by them.
Each test is a `t.Run` in it:

```go
func TestStop(t *testing.T) {
	t.Parallel()
	t.Run("Stopping a box that is already stopped succeeds", func(t *testing.T) {
		t.Parallel()
		id := newBox(t)
		run(t, "stop", id)
		waitState(t, id, "stopped")
		if got, want := run(t, "stop", id), id+" stopped\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
	})
}
```

- **Name.** The name is a plain sentence that says what the test checks. Don't
  put a `/` in it, because `go test` reads that as another level of subtest. A
  name that is not a sentence fails.
- **Checks.** A check is a plain `if`. The message gives what the test got,
  then what it wanted.
- **Waiting.** `stop`, `start`, `restart`, `pause`, and `rm` return before the
  box has finished changing. Wait with a helper after them. Don't check
  `discobox ls` right away. A box also applies a change to its skills later, up
  to 30 seconds after the command returns. `waitSkills` in `cli/skills_test.go`
  waits for that.
- **Known bugs.** A test that hits a known bug calls `t.Skip` with the
  issue's number. The check that the bug breaks follows it, ready for when the bug is
  fixed.

Each test has its own boxes, secrets, and home directory, so a test never depends
on another one and they run at the same time. There are two exceptions:

- The test that binds a secret to the whole project, because every box gets that
  binding. It doesn't call `t.Parallel`, so it ends before the other tests in
  `TestSecret` start.
- The tests in `TestNotify`, because `notify` tells of the requests of every box
  on the server. They don't call `t.Parallel`, so they run one after another.
  The tests of other commands still run at the same time as they do.

A new home directory also means a new SSH key, as for a person who runs the CLI
for the first time.

A test has five minutes. One CLI call has two.

These helpers are in `cli/cli_test.go`, `cli/box_test.go`,
`cli/terminal_test.go`, `cli/secret_test.go`, `cli/release_test.go`,
`cli/run_test.go`, and `cli/pull_test.go`:

| Helper | What it does |
|---|---|
| `run(t, args...)` | Runs the CLI, which must exit with 0, and returns its stdout. |
| `runWithInput(t, input, args...)` | Does the same with `input` on the command's stdin. |
| `try(t, args...)` | Runs the CLI and returns its stdout, stderr, and exit code, whatever they are. |
| `tryIn(t, dir, args...)` | Does the same as `try`, from the directory `dir`. |
| `runIn(t, dir, args...)` | Does the same as `run`, from the directory `dir`. |
| `quiet(t, args...)` | Runs the CLI, which must exit with 0 and print nothing. |
| `checkRefused(t, res, stderr)` | Checks that a command exited with 1 and printed only this on stderr. |
| `checkRefusedStart(t, res, start)` | Does the same when stderr only has to start with `start`. |
| `follow(t, args...)` | Starts a command that doesn't end by itself, such as `discobox events`. The test reads its output with `lines` and `waitLine`. The command is stopped when the test ends. `onStderr` makes `lines` and `waitLine` read stderr, for a command such as `discobox proxy` that prints there. |
| `followWithInput(t, stdin, args...)` | Does the same as `follow`, with an open file as the command's stdin. |
| `waitEnd(t)` | Waits until a command started with `follow` ends by itself or by a signal, and returns how it ended. |
| `newBox(t)`, `newNamedBox(t, name)` | Makes a box, waits until it is ready, and returns its ID. |
| `createBox(t, dir, args...)` | Runs `discobox run -d` with `args` from `dir`, for a test of `run` itself. |
| `newRepo(t, file, text)` | Makes a git repository on this machine that holds one file, and returns its directory. |
| `newBoxFrom(t, repo, name)` | Makes a box from that repository, waits until it is ready, and returns its ID. |
| `newSourceBox(t)` | Makes a repository and a box from it, and returns both. |
| `commitFile(t, repo, file, text)`, `commitInBox(t, id, file, line)` | Commits a file in the repository, or in the box's checkout, and returns the commit. |
| `boxName(t, name)` | Returns the full name of the test's box called `name`. |
| `list(t, args...)` | Runs `discobox ls` for the test's own boxes. |
| `waitState(t, id, state)` | Waits until `discobox ls` shows the box in that state. |
| `waitColumn(t, id, column, value)` | Does the same for any column. |
| `cell(t, table, row, column)` | Returns one cell of a table that a command printed, by the row's first cell and the column's heading. |
| `waitReady(t, id)` | Waits until a new box is running and provisioned. |
| `bootOf(t, id)`, `waitRestarted(t, id, boot)` | Waits until a box that was stopped or restarted is running and provisioned again. Call `bootOf` before the `stop` or `restart`, and pass what it returned. |
| `newShell(t)` | Makes a box, waits for its shell's prompt, and returns the box's ID and the prompt. |
| `newTerminal(t, id)` | Starts another shell in the box, and returns its terminal's ID and its prompt. A test that checks what happens after a shell exits uses this one, because the box stops when its first shell exits. |
| `typeLine(t, id, text)` | Sends the text and then Enter to the box's first terminal. |
| `waitScreen(t, id, rows...)` | Waits until the box's first terminal shows exactly these rows. |
| `createSecret(t, name, args...)` | Makes a secret called `secretName(t, name)` and returns its ID. |
| `secretName(t, name)` | Returns the full name of the test's secret called `name`. |
| `newLead(t)`, `newChild(t, lead, name)` | Makes a box that can run `discobox` itself, and makes a box from inside it. |
| `parseJSON(t, out, &v)` | Decodes a command's whole output, and fails on a field `v` doesn't have. |

A failed test's log shows every command it ran, with the exit code, stdout, and
stderr. It ends with what the server says of each of the test's boxes, as one
line of JSON for each. The summary page cuts long lines, and the job log doesn't.

`newBox`, `newNamedBox`, and `createBox` add the `e2e` tag that the cleanup
finds boxes by. The other helpers fail a test that passes them `run`, one of its
aliases, or `admin box create`, so no test can make a box without the tag. They
don't check a command that runs inside a box, after `exec <box> --`. Make a box
from inside another one with `newChild`, which adds the tag.

The cleanup finds secrets by name. Name each one with `secretName`.

Some pools can't pause a box. A test that pauses one is skipped on those pools,
except in `ci:e2e:cli`, whose pool can.

## Cleanup

Each test stops the commands it started with `follow`, and deletes its secrets,
its boxes, and its SSH key when it ends, whether it passed or failed. Deleting a
box denies the API access requests it left waiting. The server keeps the
answered requests on record, and the CLI has no command that deletes them. The
test fails if a request of its boxes still waits, if the boxes are not gone
within two minutes, or if the CLI fails while it deletes any of these, even when
a later try works. An interrupt or a timeout ends the running tests the same
way. After the last test, the run fails if any box or secret it made is still
there. The server deletes a secret's bindings when it deletes the secret.

`ci:e2e:cli` then deletes the server's pool, containers, volumes, network,
images, builder, and state, and fails if any of its Docker resources are still
there. Docker's build cache stays, as for any local build. The logs stay in
`build/ux-smoke/<run>`. When a run fails, the workflow uploads the server's log,
the errors from the cleanup, and the summary.

If the test process itself is killed, its boxes and secrets stay on a `task dev`
server. `discobox ls --archived --tag e2e` lists the boxes. `discobox secret ls`
lists the secrets, whose names start with `e2e-`.

## Totals

The last lines of a run give the totals. The workflow's summary page shows them
for each command, with the result of every test, why a test was skipped, and the end
of each failed test's log. The job log and the summary page both start with what was tested: the
published main build if there is one, the commit, the output of
`git describe --tags`, the version the CLI prints, and which tests the run
chose. When the run tests a main build, the commit is the commit of the tests. On a pull request they give the pull request's commit and the `main`
commit it was merged with.

## The server

`ci.py` starts the server with functions from
[`test/ux-smoke/run.py`](../ux-smoke/README.md), which also does the final
cleanup. The UX smoke gives every built-in harness a synthetic bundle.
`ci.py` replaces the one for `shell` with the real `harness/shell` bundle,
because every test's box runs it.

With `VERSION`, `ci.py` builds none of this. It runs the installer that the main
build uploaded, in a home directory of its own. The installed CLI then downloads
its server and the images from `ghcr.io/discobox-ai`. Every harness has the
bundle that the main build published. Run it as a user other than root, because
the installer would replace the machine's own `discobox` when root runs it.

The default pool must be a Docker pool. A server prefers libkrun on a machine
that has it, so `ci.py` fails on such a machine and says why.

Before the tests, `ci.py` has the pool build its snapshot, which is a box with
every tool installed. If that takes more than five minutes, the run fails and
says so. The tests' boxes start from the snapshot and have their tools within
seconds. On a pool without a snapshot, each new box downloads all of them, which
can take minutes. A `task dev` pool builds its snapshot after its first box.
Until then the `provision` tests are slow and can fail, because they wait two
minutes for a box's tools. Run them once `discobox admin pool ls -o json` lists
the snapshot under `held`.

## The upgrade test

The upgrade test installs a published release, makes two Docker pools with one
box in each, and upgrades to a newer release. It then checks that the pools and
boxes still work. It needs Linux on amd64, a Docker daemon, `curl`, and internet
access. Nothing is built from the checkout.

The test installs and upgrades the way a person does:

1. It installs the old release with the install script:
   `curl -sSfL https://discobox.ai | sh -s -- --version <FROM>`.
2. It runs `discobox ls`, which downloads and starts the old server.
3. It installs the new release over the old one with the same script and
   `--version <TO>`.
4. It runs `discobox ls`, which stops the old server and starts the new one.

The CLI, the server, and their data are in the run's own folder, apart from any
discobox on the machine. The test refuses to run as root, because the install
script then replaces the machine's own discobox.

Some networks get an error from `https://discobox.ai`. The test then downloads
the install script from the newest stable release on GitHub, and the summary says
so.

The host's default pool must be a Docker one, because the test covers only Docker
pools. A server prefers libkrun, so the test fails in its first phase on a host
that can run libkrun VMs. A discobox can't run them, and the test works there.

```bash
go tool task ci:e2e:upgrade                     # to the newest main build
go tool task ci:e2e:upgrade TO=edge             # to the newest release, prereleases included
go tool task ci:e2e:upgrade TO=v0.21.0-rc.2     # to this release
go tool task ci:e2e:upgrade FROM=v0.20.0 TO=v0.21.0-rc.1
```

Without `FROM`, the test upgrades from the newest stable release that is older
than `TO`. A release is stable when its prerelease mark on GitHub is cleared.
`TO` must be newer than v0.20.0. Boxes of older releases do not report when they
started, so the test could not tell that a box had restarted.

Set `GITHUB_TOKEN` if GitHub refuses to list the releases because your address
asked too often.

The `E2E upgrade` workflow runs the same target:

- after the `Release` workflow succeeds, to upgrade to the new tag
- every night, to upgrade to the newest main build
- by hand, with the two versions as inputs
- on a pull request that changes the test, to upgrade to the newest main build

A failed run does not block or undo a release. A bug on main can fail the run of a
pull request that changes only the test. That check is not required to merge.

### Phases and checks

The test has four phases, which are the test functions in
`upgrade/upgrade_test.go`: pre-upgrade, upgrade, post-upgrade, and box upgrade.
A phase is skipped when the one before it failed. The first failure ends the
pre-upgrade and upgrade phases. The other two phases run every check, even after
one fails.

A check is one thing that must survive the upgrade, such as the files in a box.
It has two halves. `setup` runs in the pre-upgrade phase. `verify` runs in the
post-upgrade phase, and again in the box upgrade phase after the first box was
stopped and started. Both halves run for each of the two boxes and return an
error that says what they got and what they wanted.

To add a check, write a new file like `upgrade/files_test.go` and add the check
to the `checks` list in `upgrade/checks_test.go`. Set `needsBox` if `verify` runs
something in the box, so that it is skipped when the box is not running.

A box goes on installing tools such as `nix` after it is ready, and the upgrade
happens meanwhile. The post-upgrade phase therefore waits until each old box has
installed all its tools. The box tries a failed one again up to three times, and
the test fails if a tool is still failed after that. The box upgrade phase
repeats this for the first box, because a restart starts its installs again.

### Logs and cleanup

Each run has a folder in `build/e2e-upgrade`, whether it passed or failed. The
workflow uploads these files from it:

| File | What it holds |
|---|---|
| `summary.md` | The two versions, each phase's result, and each failure. The workflow's summary page shows the same. |
| `server.log` | The log of both servers, one after the other. |
| `healthz-<version>.json` | Each server's last answer on `/healthz` while the test waited for it to be ready. The cleanup's own is in `healthz-cleanup.json`. |
| `commands.log` | The install script's runs, and the CLI commands that changed something or ran in a box, with their output. |
| `recorded.json` | The containers and the checksums of the files before the upgrade. |
| `<phase>/` | What `admin pool get`, `admin box get`, and `docker inspect` say of each pool and box after the phase, and each pool agent's journal. |

At its end the test deletes its boxes, pools, and server, and then any container,
image, or network that Docker still has for those pools. The run fails if any of
them stays. The two releases' base images stay in Docker, so that the next run
does not download them again.

An interrupt ends the test the same way. If the test process itself is killed,
its pools stay. A pool's containers can also stay if the server crashes before
the test learns the pool's ID.
`docker ps --filter label=discobox.pool_id` lists the containers of every pool on
the machine, including those of other servers.

### In a discobox

The test also runs in a discobox. A pool made with `discobox admin pool create`
has no internet access there, because only the server's default pool gets the
discobox's proxy. The test then makes its second pool through the API, with the
default pool's proxy.
