#!/usr/bin/env python3
"""End-to-end tests of the discobox CLI against a running server.

Usage: suite.py [--server URL] [--cli PATH] [--project NAME] [--logs DIR]
                [--jobs N] [--require-pause] [COMMAND...]

It starts no server and builds nothing. With no --server the CLI reaches the
local one, as a person's does. COMMAND picks test files (`suite.py stop rm`);
with none, every cli_*.py beside this file runs.

The last line printed is the totals. They and each failed or skipped step are
also added to the file GITHUB_STEP_SUMMARY names, if set, which GitHub shows on
the run's summary page.
"""
import argparse
from collections import Counter, namedtuple
from concurrent.futures import ThreadPoolExecutor
import importlib
import os
from pathlib import Path
import re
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
# GitHub drops a step's whole summary past 1 MiB. The log has the full message.
MESSAGE_LIMIT = 4000

# outcome is PASS, FAIL or SKIP; step is the file and step, as printed.
Outcome = namedtuple("Outcome", "outcome step message")


def say(line):
    with PRINT:
        print(line, flush=True)


def attempt(outcomes, step, action, print_pass=True):
    """Run action, print and record how it ended, and return False if it failed."""
    outcome, message = "PASS", ""
    try:
        action()
    except e2e.Skip as skip:
        outcome, message = "SKIP", str(skip)
    except Exception as exc:
        outcome = "FAIL"
        message = str(exc) if isinstance(exc, AssertionError) else traceback.format_exc()
    outcomes.append(Outcome(outcome, step, message))
    if outcome != "PASS" or print_pass:
        say(f"{outcome} {step}" + (f": {message}" if message else ""))
    return outcome != "FAIL"


def run_file(target, module):
    """Run one file's steps and return their outcomes."""
    name = module.__name__
    command = name.removeprefix("cli_")
    outcomes = []

    with tempfile.TemporaryDirectory(prefix=f"cli-e2e-{command}-") as workdir:
        file = e2e.File(target, command, workdir)

        def setup():
            file.purge_leftovers()
            if module.SHARED:
                file.shared = file.box(command)

        try:
            if attempt(outcomes, f"{name} setup", setup):
                for number, step in enumerate(module.STEPS, 1):
                    attempt(outcomes, f"{name} step {number}", lambda: step(file))
        except e2e.Interrupted:
            outcomes.append(Outcome("FAIL", f"{name} interrupted", "a signal ended the run before this file finished"))
        finally:
            file.cleaning = True
            attempt(outcomes, f"{name} cleanup", file.purge_run)
    return outcomes


def summary(outcomes):
    """The Markdown for the run's summary page."""
    count = Counter(o.outcome for o in outcomes)
    lines = ["## CLI end-to-end tests", "", "| Total | Passed | Failed | Skipped |", "|---|---|---|---|",
             f"| {len(outcomes)} | {count['PASS']} | {count['FAIL']} | {count['SKIP']} |", ""]
    for title, outcome in (("Failed", "FAIL"), ("Skipped", "SKIP")):
        if count[outcome]:
            lines += [f"### {title}", ""]
        for o in outcomes:
            if o.outcome != outcome:
                continue
            message = o.message.strip()
            if len(message) > MESSAGE_LIMIT:
                half = MESSAGE_LIMIT // 2
                message = f"{message[:half]}\n... cut here, the log has all of it ...\n{message[-half:]}"
            if outcome == "SKIP" and "\n" not in message:
                # Text, so that GitHub links an issue it names.
                lines += [f"- `{o.step}`: {message}", ""]
                continue
            # A fence longer than any run of backticks in a command's output.
            fence = "`" * max(3, 1 + max(map(len, re.findall("`+", message)), default=0))
            lines += [f"`{o.step}`", "", fence + "text", message, fence, ""]
    return "\n".join(lines) + "\n"


def report(outcomes):
    """Print the failed steps and, last, the totals, write the summary, and
    return the exit code."""
    count = Counter(o.outcome for o in outcomes)
    if count["FAIL"]:
        say("\nfailed:\n  " + "\n  ".join(o.step for o in outcomes if o.outcome == "FAIL"))
    say(f"\n{len(outcomes)} total, {count['PASS']} passed, {count['FAIL']} failed, {count['SKIP']} skipped")
    path = os.environ.get("GITHUB_STEP_SUMMARY")
    if path:
        with open(path, "a", encoding="utf-8") as page:
            page.write(summary(outcomes))
    return 1 if count["FAIL"] else 0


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

    def check_server():
        harnesses = e2e.File(target, "probe", ROOT).ok("admin", "harness", "ls", "-o", "json").json()
        e2e.check(any(h["slug"] == "shell" for h in harnesses["harnessConfigs"]), "the server has no shell harness")

    # A skip here would read as a pass, so an unreachable server is a failure.
    # A pass is neither printed nor counted, so the PASS lines match the totals.
    unreachable = []
    if not attempt(unreachable, "server check", check_server, print_pass=False):
        return report(unreachable)

    def stop(signum, _frame):
        e2e.STOP.set()
        say(f"signal {signum}: cleaning up")

    signal.signal(signal.SIGINT, stop)
    signal.signal(signal.SIGTERM, stop)

    with ThreadPoolExecutor(max_workers=args.jobs) as pool:
        outcomes = [outcome for result in pool.map(lambda m: run_file(target, m), modules)
                    for outcome in result]
    return report(outcomes)


if __name__ == "__main__":
    sys.exit(main())
