# CLI lifecycle tests

These tests run the real `discobox` CLI against a real server and real boxes.
They cover the commands that make, list, use, change, and delete a box: `run`,
`ls`, `exec`, `stop`, `start`, `restart`, `pause`, `rm`, `protect`,
`unprotect`, `rename`, and `tag`. Each test checks what a person sees: the
output, the exit code, and the error text.

## Run them

`go tool task ci:cli-lifecycle` builds this checkout, starts a server of its
own with Docker, runs every test, and deletes all of it. It needs Linux and a
Docker daemon. The `CLI lifecycle` workflow runs this target on a pull request
that changes the tests, every night, and by hand.

`go tool task test:cli-lifecycle` runs the tests against a `task dev` that is
already running. Add `RUN='TestLifecycle/stop'` for one command's tests, and
`SERVER=<url>` for another server. The server needs the built-in `shell`
harness, and `jq` must be installed.

Without a server, `go test ./test/clilifecycle` skips the live tests. It still
checks the scripts themselves, so every CI run does too.

## A test

A test is one [testscript](https://pkg.go.dev/github.com/rogpeppe/go-internal/testscript)
file in `testdata/<command>/`. Its first line is the test's name, and is a
sentence that says what the test checks:

```
# Stopping a box that is already stopped succeeds and changes nothing.
box ID
discobox stop $ID
await $ID STATE stopped
discobox stop $ID
prints stdout $ID' stopped'
prints stderr
```

A later comment starts a new step. When a test fails, its log shows the step,
the commands the step ran with their output, the line that failed, and what
that line expected and got.

A test that hits a known bug ends with testscript's `skip`, which takes a
message. The message names the bug's issue. The check that the bug breaks
follows the `skip`, ready for when the bug is fixed.

Some pools can't pause a box. The `pause` tests are skipped on those, except
in `ci:cli-lifecycle`, whose pool can.

Each test has its own boxes and its own home directory, so a test never
depends on another one and they run at the same time. A new home directory
also means a new SSH key, as for a person who runs the CLI for the first time.

Scripts have these commands besides testscript's own:

| Command | What it does |
|---|---|
| `discobox ARGS...` | Runs the CLI, which must exit with 0. |
| `exits CODE COMMAND ARGS...` | Runs a command, which must exit with `CODE`. |
| `box VAR [NAME]` | Makes a box named `$NAME-NAME`, waits until it is ready, and sets `VAR` to its ID. |
| `await ID COLUMN VALUE` | Waits until `discobox ls` shows `VALUE` in that column for the box. |
| `await ID ready` | Waits until the box is running and provisioned. |
| `boot VAR ID` | Saves which boot of the box this is. |
| `await ID restarted BOOT` | Waits until the box is ready again after the boot saved in `BOOT`. |
| `prints STREAM [LINE...]` | Checks that `stdout` or `stderr` is exactly these lines, or is empty. |
| `says STREAM TEXT...` | Checks that `stdout` or `stderr` contains each text. `!` before it checks that it doesn't. |
| `jq FILTER VALUE` | Checks what `jq` makes of `stdout`. |
| `save VAR [FILTER]` | Sets `VAR` to `stdout`, or to what `jq` makes of it. |

Two variables are set for every script. `$NAME` starts the name of each box
the test makes. `$TAG` goes on every `discobox run` as `--tag $TAG`, because
the cleanup finds the boxes by it.

`stop`, `start`, and the other lifecycle commands return before the box has
finished changing. Use `await` after them, never a check of `ls` right away.

## Cleanup

Each test deletes its boxes and its SSH key when it ends, whether it passed or
failed, and fails if they are not gone within two minutes. An interrupt or a
timeout ends the running tests the same way. After the last test, the suite
lists the boxes it tagged and fails if there are any.

`ci:cli-lifecycle` then deletes the server's pool, containers, volumes,
network, images, builder, and state, and fails if any of its Docker resources
are still there. Docker's build cache stays, as for any local build. The logs
stay in `build/ux-smoke/<run>`. When a run fails, the workflow uploads the
server's log, the errors from the cleanup, and the summary.

If the test process itself is killed, its boxes stay on a `task dev` server.
`discobox ls --archived --tag cli-lifecycle` lists them.

## Totals

The last lines of a run give the totals. The workflow's summary page shows
them for each command, with the log of every failed test and the name of every
test.

## The server

`ci.py` starts the server with functions from
[`test/ux-smoke/run.py`](../ux-smoke/README.md), which also does the final
cleanup. The UX smoke gives every built-in harness a synthetic bundle.
`ci.py` replaces the one for `shell` with the real `harness/shell` bundle,
because every test's box runs it.
