#!/usr/bin/env python3
"""The suite on a server of its own: build this checkout, start it as the
Docker UX smoke does (test/ux-smoke/run.py) with the real shell harness, run
suite.py against it and remove it all. Linux with a Docker daemon.

run.py is a script with module state, imported here as
harness_migration.py imports it. Giving the stack a module of its own is left
for when its bundle and manifest build gets one owner
(discobox-ai/discobox#2534).

Everything is kept under build/cli-e2e/<run>: the server's log, the build
logs, suite.log and each test file's commands in suite/.
"""
import os
from pathlib import Path
import signal
import subprocess
import sys
import threading
import time

HERE = Path(__file__).resolve().parent
os.environ["UX_SMOKE_NAME"] = "cli-e2e"
sys.path.insert(0, str(HERE.parent / "ux-smoke"))

import run as stack  # noqa: E402  It reads UX_SMOKE_NAME as it is imported.


# Kept back from the run's bound (UX_SMOKE_LIMIT) for what follows the suite:
# its purges of its boxes, up to STOPPING, then the stack's removal.
STOPPING = 150
TEARDOWN = STOPPING + 150
# Kept back from the base image's build: the boot, the suite and teardown.
stack.AFTER_BUILDS = 1200


def suite():
    """Run suite.py against the started server, and say whether it passed."""
    args = [sys.executable, "-B", "-u", str(HERE / "suite.py"), "--server", stack.URL,
            "--cli", str(stack.ARTIFACTS / "discobox"), "--logs", str(stack.ARTIFACTS / "suite"),
            # The stack's pool is a Docker one, which can pause.
            "--require-pause"]
    left = stack.STARTED + stack.RUN_LIMIT - TEARDOWN - time.monotonic()
    with (stack.ARTIFACTS / "suite.log").open("w") as log, \
            subprocess.Popen(args, cwd=stack.ROOT, env=stack.ENV, stdout=subprocess.PIPE,
                             stderr=subprocess.STDOUT, text=True) as process:

        def copy():
            for line in process.stdout:
                print(line, end="", flush=True)
                log.write(line)

        # Read on a thread, so the waits here are bounded and what the suite
        # prints while it cleans up is still kept.
        reader = threading.Thread(target=copy)
        reader.start()
        try:
            process.wait(timeout=max(0, left))
        finally:
            if process.poll() is None:
                # The suite purges its boxes on SIGTERM, which needs the server.
                print("ending the suite", flush=True)
                process.terminate()
                try:
                    process.wait(timeout=STOPPING)
                except subprocess.TimeoutExpired:
                    process.kill()
            reader.join(timeout=10)
    return process.returncode == 0


def main():
    signal.signal(signal.SIGTERM, stack.interrupted)
    failed = True
    try:
        stack.boot({"shell": "harness/shell"})
        failed = not suite()
    finally:
        stack.cleanup(failed)
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
