# End-to-end tests

These tests run the real `discobox` CLI against a real server and real boxes.
Each test checks what a person sees: the output, the exit code, and the error
text.

They cover these commands:

- The commands that make, list, use, change, and delete a box: `run`, `ls`,
  `exec`, `stop`, `start`, `restart`, `pause`, `rm`, `protect`, `unprotect`,
  `rename`, and `tag`.
- The commands that type into a box's terminal, read its screen, and wait on
  it: `send`, `send-key`, `capture`, and `wait`.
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

The `E2E CLI` workflow runs this target. It runs every test each night, when
someone starts it by hand, and on a push to `main` that changes the CLI, the
server, the pool agent, the sandbox agent, `api`, `pkg`, the `shell` harness,
`test/ux-smoke/run.py`, or the tests.

On a pull request, the workflow runs only the tests of the commands whose test
files the pull request adds or changes. A change to `cli/stop_test.go` runs all
of `TestStop`. A pull request that changes only a helper file, `ci.py`,
`test/ux-smoke/run.py`, or the code under test runs no end-to-end test. Run
`go tool task ci:e2e:cli` yourself before you merge a change to a helper file,
`ci.py`, or `run.py`.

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
on another one and they run at the same time. The test that binds a secret to the
whole project is the exception, because every box gets that binding. It doesn't
call `t.Parallel`, so it ends before the other tests in `TestSecret` start.

A new home directory also means a new SSH key, as for a person who runs the CLI
for the first time.

A test has five minutes. One CLI call has two.

These helpers are in `cli/cli_test.go`, `cli/box_test.go`,
`cli/terminal_test.go`, `cli/secret_test.go`, and `cli/release_test.go`:

| Helper | What it does |
|---|---|
| `run(t, args...)` | Runs the CLI, which must exit with 0, and returns its stdout. |
| `runWithInput(t, input, args...)` | Does the same with `input` on the command's stdin. |
| `try(t, args...)` | Runs the CLI and returns its stdout, stderr, and exit code, whatever they are. |
| `tryIn(t, dir, args...)` | Does the same as `try`, from the directory `dir`. |
| `quiet(t, args...)` | Runs the CLI, which must exit with 0 and print nothing. |
| `checkRefused(t, res, stderr)` | Checks that a command exited with 1 and printed only this on stderr. |
| `checkRefusedStart(t, res, start)` | Does the same when stderr only has to start with `start`. |
| `follow(t, args...)` | Starts a command that doesn't end by itself, such as `discobox events`. The test reads its output with `lines` and `waitLine`. The command is stopped when the test ends. |
| `newBox(t)`, `newNamedBox(t, name)` | Makes a box, waits until it is ready, and returns its ID. |
| `createBox(t, dir, args...)` | Runs `discobox run -d` with `args` from `dir`, for a test of `run` itself. |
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

Each test deletes its secrets, its boxes, and its SSH key when it ends, whether
it passed or failed. The test fails if the boxes are not gone within two
minutes, or if the CLI fails while it deletes any of these, even when a later
try works. An interrupt or a
timeout ends the running tests the same way. After the last test, the run fails
if any box or secret it made is still there. The server deletes a secret's
bindings when it deletes the secret.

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
commit, the output of `git describe --tags`, the version the built CLI
prints, and which tests the run chose. On a pull request they give the pull request's commit and the `main`
commit it was merged with.

## The server

`ci.py` starts the server with functions from
[`test/ux-smoke/run.py`](../ux-smoke/README.md), which also does the final
cleanup. The UX smoke gives every built-in harness a synthetic bundle.
`ci.py` replaces the one for `shell` with the real `harness/shell` bundle,
because every test's box runs it.

Before the tests, `ci.py` has the pool build its snapshot, which is a box with
every tool installed. If that takes more than five minutes, the run fails and
says so. The tests' boxes start from the snapshot and have their tools within
seconds. On a pool without a snapshot, each new box downloads all of them, which
can take minutes. A `task dev` pool builds its snapshot after its first box.
Until then the `provision` tests are slow and can fail, because they wait two
minutes for a box's tools. Run them once `discobox admin pool ls -o json` lists
the snapshot under `held`.
