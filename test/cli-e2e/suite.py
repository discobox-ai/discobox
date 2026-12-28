#!/usr/bin/env python3
"""End-to-end tests of the discobox CLI against a running server.

Usage: suite.py [--server URL] [--cli PATH] [--project NAME] [--logs DIR]
                [--jobs N] [--require-pause] [COMMAND...]

It starts no server and builds nothing. With no --server the CLI reaches the
local one, as a person's does. COMMAND picks test files (`suite.py stop rm`);
with none, every cli_*.py beside this file runs.
"""
import argparse
from concurrent.futures import ThreadPoolExecutor
import importlib
import os
from pathlib import Path
import signal
import sys
import tempfile
import threading
import traceback
import uuid

import e2e

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
PRINT = threading.Lock()


def say(line):
    with PRINT:
        print(line, flush=True)


def run_file(target, module):
    """Run one file's steps and return what failed, each named."""
    command = module.__name__.removeprefix("cli_")
    name = module.__name__
    failures = []

    def attempt(label, action):
        try:
            action()
        except e2e.Skip as skip:
            say(f"SKIP {name} {label}: {skip}")
        except e2e.Interrupted:
            raise
        except Exception as exc:
            detail = str(exc) if isinstance(exc, AssertionError) else traceback.format_exc()
            failures.append(f"{name} {label}")
            say(f"FAIL {name} {label}: {detail}")
            return False
        else:
            say(f"PASS {name} {label}")
        return True

    with tempfile.TemporaryDirectory(prefix=f"cli-e2e-{command}-") as workdir:
        file = e2e.File(target, command, workdir)

        def setup():
            file.purge_leftovers()
            if module.SHARED:
                file.shared = file.box(command)

        try:
            if attempt("setup", setup):
                for number, step in enumerate(module.STEPS, 1):
                    attempt(f"step {number}", lambda: step(file))
        except e2e.Interrupted:
            failures.append(f"{name} interrupted")
        finally:
            file.cleaning = True
            attempt("cleanup", file.purge_run)
    return failures


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--server", default=os.environ.get("DISCOBOX_E2E_SERVER", ""))
    parser.add_argument("--project", default=os.environ.get("DISCOBOX_E2E_PROJECT", "default"))
    parser.add_argument("--cli", type=Path, default=ROOT / "build/discobox")
    parser.add_argument("--logs", type=Path)
    # Each file has its own boxes, so files can run together.
    parser.add_argument("--jobs", type=int, default=3)
    parser.add_argument("--require-pause", action="store_true",
                        help="fail the pause steps, rather than skip them, on a pool that cannot pause")
    parser.add_argument("commands", nargs="*")
    args = parser.parse_args(argv)

    files = sorted(path.stem for path in HERE.glob("cli_*.py"))
    if args.commands:
        unknown = [c for c in args.commands if f"cli_{c}" not in files]
        if unknown:
            parser.error("no test file for " + ", ".join(unknown))
        files = [f"cli_{c}" for c in args.commands]
    modules = [importlib.import_module(f) for f in files]

    run_id = "e2e" + uuid.uuid4().hex[:6]
    logs = args.logs or ROOT / "build/cli-e2e" / run_id
    target = e2e.Target(args.cli.resolve(), args.server, args.project, run_id, logs, args.require_pause)
    say(f"run {run_id}, server {args.server or 'local'}, commands logged in {logs}")

    # A skip here would read as a pass, so an unreachable server is a failure.
    probe = e2e.File(target, "probe", ROOT)
    harnesses = probe.ok("admin", "harness", "ls", "-o", "json").json()["harnessConfigs"]
    e2e.check(any(h["slug"] == "shell" for h in harnesses), "the server has no shell harness")

    def stop(signum, _frame):
        e2e.STOP.set()
        say(f"signal {signum}: cleaning up")

    signal.signal(signal.SIGINT, stop)
    signal.signal(signal.SIGTERM, stop)

    with ThreadPoolExecutor(max_workers=args.jobs) as pool:
        failures = [failure for result in pool.map(lambda m: run_file(target, m), modules)
                    for failure in result]

    if failures:
        say(f"\n{len(failures)} failed:\n  " + "\n  ".join(failures))
        return 1
    say("\nevery step passed or was skipped")
    return 0


if __name__ == "__main__":
    sys.exit(main())
