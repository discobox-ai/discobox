"""What every cli_<command>.py file uses: running the CLI, reading `discobox ls`,
making boxes and removing them again.

A test file has two module attributes. STEPS is its steps in order, each a
function taking a File. SHARED says whether the steps share one box, made and
running before the first step, as File.shared.
"""
import contextlib
import json
import os
from pathlib import Path
import re
import signal
import subprocess
import threading
import time

# Set when the run is interrupted: no new command starts but cleanup's.
STOP = threading.Event()

UNKNOWN = "nosuchbox-zz9"

# One `run` at a time. The first enrolls the CLI's SSH key with the server, and
# two that both find it missing make one fail (discobox-ai/discobox#2940).
RUN_LOCK = threading.Lock()


def no_box(name=UNKNOWN):
    return f'no discobox named "{name}"; run `discobox ls` to see them, or write the discobox ID'


class Skip(Exception):
    """A step that does not run. The message is printed with the step."""


class Interrupted(BaseException):
    pass


def check(condition, message):
    if not condition:
        raise AssertionError(message)


def equal(got, want, what):
    check(got == want, f"{what}: got {got!r}, want {want!r}")


def background_sleep(t, box):
    """Leave a `sleep 1000` running in box, typed into its terminal: what an
    exec leaves running ends with the exec."""
    check(t.exec(box, "pgrep", "sleep").code == 1, "a sleep is already running in the box")

    def typed():
        # The terminal may still be preparing just after a start.
        if t.cli("send", box, "nohup sleep 1000 >/dev/null 2>&1 &").code != 0:
            return False
        t.ok("send-key", box, "Enter")
        return True

    t.until("the line typed into the terminal", typed, timeout=60)
    t.until("sleep running", lambda: t.exec(box, "pgrep", "sleep").code == 0, timeout=60)


class Result:
    def __init__(self, args, code, out, err):
        self.args, self.code, self.out, self.err = args, code, out, err

    def __str__(self):
        return (f"discobox {' '.join(self.args)}\nexit {self.code}\n"
                f"stdout:\n{self.out}\nstderr:\n{self.err}")

    def exit(self, code):
        check(self.code == code, f"want exit {code}\n{self}")
        return self

    def stdout(self, want):
        """Exactly these lines on stdout."""
        check(self.out.splitlines() == want, f"want stdout lines {want!r}\n{self}")
        return self

    def stderr_has(self, *wants):
        """Each of these on stderr, ignoring case."""
        for want in wants:
            check(want.lower() in self.err.lower(), f"want stderr to hold {want!r}\n{self}")
        return self

    def quiet(self):
        check(self.err == "", f"want empty stderr\n{self}")
        return self

    def json(self):
        try:
            return json.loads(self.out)
        except ValueError:
            raise AssertionError(f"stdout is not JSON\n{self}") from None

    def rows(self):
        """The table on stdout, one dict per row keyed by the header's words."""
        lines = self.out.splitlines()
        check(lines, f"want a table\n{self}")
        columns = list(re.finditer(r"\S+", lines[0]))
        check(columns[0].group() == "ID", f"want a table starting with an ID column\n{self}")
        ends = [column.start() for column in columns[1:]] + [None]
        return [{column.group(): line[column.start():end].strip()
                 for column, end in zip(columns, ends)} for line in lines[1:]]


class Target:
    """The server under test and the CLI that reaches it."""

    def __init__(self, cli, server, project, run_id, logs, require_pause):
        # The server's pool can pause, so a refusal to is a failure.
        self.require_pause = require_pause
        self.argv = [str(cli), "--project", project, "--auto-start-server=false"]
        if server:
            self.argv += ["--server", server]
        # Nothing of the box or shell the suite runs in, which would point the
        # CLI at another API. The directory variables stay: without --server
        # they are how the CLI finds the local server's socket.
        self.env = {k: v for k, v in os.environ.items()
                    if not k.startswith("DISCOBOX_") or k.endswith("_DIR")}
        # A time the CLI prints is then one a step can compute.
        self.env["TZ"] = "UTC"
        self.run_id = run_id
        self.logs = Path(logs)
        self.logs.mkdir(parents=True, exist_ok=True)


class File:
    """One test file's run: its tags, its boxes and its commands."""

    def __init__(self, target, command, workdir):
        self.target = target
        self.command = command
        self.workdir = Path(workdir)
        self.file_tag = f"test-file=cli-{command}"
        self.run_tag = f"test-run={target.run_id}-{command}"
        self.tags = ["--tag", self.file_tag, "--tag", self.run_tag]
        self.boxes = []
        self.shared = None
        self.cleaning = False

    # Commands.

    def interrupted(self):
        return STOP.is_set() and not self.cleaning

    def cli(self, *args, input=None, cwd=None, timeout=180):
        args = [str(a) for a in args]
        with RUN_LOCK if args[0] == "run" else contextlib.nullcontext():
            if self.interrupted():
                raise Interrupted()
            return self.invoke(args, input, cwd, timeout)

    def invoke(self, args, input, cwd, timeout):
        started = time.monotonic()
        # A session of its own, so a timeout ends whatever the CLI started too.
        with subprocess.Popen(self.target.argv + args, cwd=cwd or self.workdir, env=self.target.env,
                              stdin=subprocess.DEVNULL if input is None else subprocess.PIPE,
                              stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                              start_new_session=True) as process:
            try:
                out, err = self.wait_for(process, None if input is None else input.encode(), timeout)
            except BaseException as exc:
                try:
                    os.killpg(process.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                out, err = process.communicate()
                self.log(Result(args, process.returncode, out.decode(errors="replace"),
                                err.decode(errors="replace")), started)
                if isinstance(exc, subprocess.TimeoutExpired):
                    raise AssertionError(f"no exit after {timeout}s: discobox {' '.join(args)}") from None
                raise
        result = Result(args, process.returncode, out.decode(errors="replace"), err.decode(errors="replace"))
        self.log(result, started)
        return result

    def wait_for(self, process, input, timeout):
        """process's output, waited for in slices so an interrupt ends it."""
        deadline = time.monotonic() + timeout
        while True:
            try:
                return process.communicate(input, timeout=min(1, max(0, deadline - time.monotonic())))
            except subprocess.TimeoutExpired:
                # Taken by the first call; a later one refuses it.
                input = None
                if self.interrupted():
                    raise Interrupted() from None
                if time.monotonic() >= deadline:
                    raise

    def log(self, result, started):
        with (self.target.logs / f"cli_{self.command}.log").open("a") as log:
            log.write(f"$ {result}\nseconds {time.monotonic() - started:.2f}\n\n")

    def ok(self, *args, **kwargs):
        return self.cli(*args, **kwargs).exit(0)

    def exec(self, box, *command, **kwargs):
        return self.cli("exec", box, "--", *command, **kwargs)

    def sh(self, box, script):
        return self.exec(box, "sh", "-c", script).exit(0)

    # Waiting.

    def until(self, what, probe, timeout=90):
        """probe's first true value. It is asked until the deadline."""
        deadline = time.monotonic() + timeout
        while True:
            value = probe()
            if value:
                return value
            check(time.monotonic() < deadline, f"not within {timeout}s: {what}")
            time.sleep(1)

    # Boxes.

    def name(self, suffix):
        return f"{self.target.run_id}-{suffix}"

    def create(self, suffix, *args, **kwargs):
        """`run -d` of a box named for suffix, and its row."""
        result = self.cli("run", "-d", "-H", "shell", *self.tags, "--name", self.name(suffix),
                          *(args or ("--no-source", "--", "hello")), timeout=300, **kwargs).exit(0)
        rows = result.rows()
        check(len(rows) == 1, f"want a one-row table\n{result}")
        self.boxes.append(rows[0]["ID"])
        return rows[0]

    def box(self, suffix):
        """A fresh box, running."""
        box = self.create(suffix)["ID"]
        self.running(box)
        return box

    def ls(self, *args):
        """`ls` of this run's boxes of this file."""
        return self.ok("ls", "--tag", self.run_tag, *args)

    def row(self, box):
        """box's row in `ls --archived`, or None."""
        rows = self.ls("--archived").rows()
        return next((row for row in rows if row["ID"] == box), None)

    def state(self, box):
        row = self.row(box)
        return row and row["STATE"]

    def wait_state(self, box, state, timeout=90):
        seen = []

        def probe():
            seen.append(self.state(box))
            return seen[-1] == state

        try:
            self.until(f"{box} {state}", probe, timeout)
        except AssertionError as exc:
            raise AssertionError(f"{exc}; last STATE {seen[-1]!r}") from None

    def running(self, box):
        """Wait until box takes a command and is listed as running and done
        provisioning. A new box can be listed running, then starting again
        (discobox-ai/discobox#2941), and the listing trails the box: ERROR can
        name what it is provisioning after a command has run in it. ERROR is
        also blank before the box's agent first reports, so a blank one alone
        does not say provisioning is over."""
        # A box's first start can pull and unpack its images.
        self.wait_state(box, "running", timeout=240)
        self.ok("exec", box, "--", "true", timeout=240)

        def settled():
            row, record = self.row(box), self.record(box)
            if not row or not record:
                return False
            agent = record["runtime"].get("agentStatus") or {}
            provision = agent.get("provision") or {}
            # The box's agent tries again by itself while retry is set.
            check(provision.get("state") != "failed" or provision.get("retry"),
                  f"{box} failed to provision: {row['ERROR']}")
            return (row["STATE"] == "running" and provision.get("state") == "ready"
                    and not any(text in row["ERROR"] for text in ("provisioning", "preparing features")))

        self.until(f"{box} running and provisioned", settled, timeout=240)

    def record(self, box):
        """box's object in `ls -o json`, or None."""
        listed = self.ls("--archived", "-o", "json").json()["sandboxes"] or []
        return next((item for item in listed if item["id"] == box), None)

    # Removing boxes.

    def tagged(self, tag):
        listed = self.ok("ls", "--archived", "--tag", tag, "-o", "json").json()
        return [item["id"] for item in listed["sandboxes"] or []]

    def purge(self, boxes):
        """Purge each box, whatever state a step left it in."""
        errors = []
        for box in boxes:
            def gone():
                got = self.cli("admin", "box", "get", box)
                return got.code != 0 and "404" in got.err

            try:
                if gone():
                    continue
                # A protected box cannot be purged.
                self.cli("unprotect", box)
                purged = self.cli("admin", "box", "purge", box)
                if purged.code != 0 and "will be retried in the background" not in purged.err:
                    raise AssertionError(f"purge failed\n{purged}")
                self.until(f"{box} purged", gone, timeout=120)
            except AssertionError as exc:
                errors.append(str(exc))
        check(not errors, "cleanup: " + "\n".join(errors))

    def purge_leftovers(self):
        """What an earlier run of this file that crashed left behind."""
        self.purge(self.tagged(self.file_tag))

    def purge_run(self):
        try:
            self.purge(self.boxes)
        finally:
            # By tag too: a `run` that made a box and then failed printed no ID.
            self.purge([box for box in self.tagged(self.run_tag) if box not in self.boxes])
