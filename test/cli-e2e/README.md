# CLI end-to-end tests

These tests run the real `discobox` CLI against a real server, and every box
they make is a real box with the `shell` harness. There is one file per command,
`cli_<command>.py`, for `run`, `ls`, `exec`, `stop`, `start`, `restart`,
`pause`, `rm`, `protect`, `unprotect`, `rename`, and `tag`.

## Run them

With `task dev` running:

```bash
go tool task test:e2e:cli            # every file
go tool task test:e2e:cli -- stop rm # some of them
```

The CLI reaches the local server, as yours does. Set `DISCOBOX_E2E_SERVER` to a
URL to use another one, and `DISCOBOX_E2E_PROJECT` for a project other than
`default`. A discobox's dev loop listens on TCP, so inside a box:

```bash
DISCOBOX_E2E_SERVER=http://127.0.0.1:8080 go tool task test:e2e:cli
```

The server needs the `shell` harness. An unreachable server fails the run rather
than skipping it. Run only one copy of the suite against a server at a time,
because each file starts by purging the boxes an earlier run of it left.

`go tool task ci:cli-e2e` needs no running server. It builds this checkout and
starts an isolated server the way the [Docker UX smoke](../ux-smoke/README.md)
does, with the real `shell` bundle, then runs the suite against it. It needs
Linux and Docker, and the whole run is limited to 40 minutes. The
`CLI end-to-end` workflow runs it on pull requests that change the suite or its
server setup, every night, and by hand. It is not a required check.

## Read a failure

Each step prints `PASS`, `FAIL`, or `SKIP` with its file and number. A failed
step doesn't stop the ones after it, so fix the first one first. A failed setup
does: the file's steps don't run, and the totals leave them out. The last line
is the totals: `90 total, 89 passed, 0 failed, 1 skipped`. They count each
file's setup and cleanup too. In CI the run's summary page shows the same totals
in a table, with the message of each failed or skipped step. Every command a
file ran, with its output, is in `build/cli-e2e/<run>/`. In CI that directory
is under `suite/`, beside the server's log.

Two steps can be skipped:

- `cli_exec` step 8 is always skipped
  ([#2931](https://github.com/discobox-ai/discobox/issues/2931)).
- `cli_pause` steps are skipped on a box whose pool cannot pause.
  `ci:cli-e2e` fails them instead, because its Docker pool can pause.

## Write a test

A file sets `STEPS`, its functions in order, and `SHARED`. With `SHARED` true,
the runner makes one box before the first step, and the steps use it as
`t.shared`. `e2e.py` documents what a step can call.

- Make boxes with `t.box` or `t.create`. They carry the file's tag and the run's
  tag, and are purged when the file ends.
- A lifecycle command returns before the box finishes changing. Wait with
  `t.wait_state` or `t.until`, never assert the state straight after.
- Use a fresh box for a step that archives, protects, or ends a box that later
  steps need.
- List with `t.ls`, which shows this file's boxes of this run alone.
