#!/usr/bin/env python3
"""Run the CLI lifecycle suite against a server of its own (ci:cli-lifecycle).

The server, its bundles and its teardown are the Docker UX smoke's: this
imports test/ux-smoke/run.py and calls the same functions. Three things differ
from the smoke's main(). The built-in `shell` harness is the real one, since
the suite's boxes run it. The flows are `go test` on this package. And
pull_images() runs before the builds, because this runs on a GitHub-hosted
runner, where ECR Public answered the builds' burst of requests with 429.

build() and boot() repeat main()'s own steps, which run.py has no function for.
They do so because #2942 splits main() too, and the two changes would conflict.
#2534, one owner for this build and boot, is what removes the copy.
"""
import json
import os
from pathlib import Path
import re
import shutil
import signal
import sqlite3
import subprocess
import sys
import time

ROOT = Path(__file__).resolve().parents[2]
# The whole run's bound, and what of it is the suite's own. The smoke sizes the
# base image's build from the bound it is given, so it is given the rest.
LIMIT = int(os.environ.get("CLI_LIFECYCLE_LIMIT", "2400"))
SUITE_LIMIT = 900
os.environ["UX_SMOKE_LIMIT"] = str(LIMIT - SUITE_LIMIT)
sys.path.insert(0, str(ROOT / "test/ux-smoke"))
import run as stack  # noqa: E402

SUMMARY = stack.ARTIFACTS / "summary.md"
# What the reference of every bundle this run builds starts with.
RUN_BUNDLE = "discobox-ux-"
HARNESSES = ("CLAUDE_CODE", "CODEX", "OPENCODE", "COPILOT", "OMP", "PI")


def build():
    """Build the stack, with the real shell harness's bundle added to it."""
    # Asked in the caller's environment: the stack's own has an empty cache
    # directory, and a build from cold outlasts the limits below.
    stack.ENV["GOCACHE"] = subprocess.check_output(["go", "env", "GOCACHE"], text=True).strip()
    chosen = stack.command(["go", "tool", "task", "--silent", "buildx:local-builder",
                            "BUILDX_BUILDER=" + stack.BUILDER], limit=60).strip()
    if chosen == stack.BUILDER:
        stack.command(["docker", "buildx", "create", "--name", stack.BUILDER, "--driver", "docker-container"])
        stack.BUILDER_CREATED = True
    stack.BUILDER = chosen
    stack.command(["docker", "buildx", "inspect", "--bootstrap", stack.BUILDER], limit=180)
    pull_images()
    pool, agent, platform, synthetic = stack.build_stack()
    metadata = json.dumps(json.loads((ROOT / "harness/shell/image.json").read_text()))
    shell = stack.bundle("shell", "harness/shell/Dockerfile", context="harness/shell",
                         metadata="HARNESS_METADATA=" + metadata)
    image = stack.command(["docker", "image", "inspect", stack.BASE, "--format", "{{.Id}}"]).strip()
    manifest = stack.ARTIFACTS / "manifest.json"
    manifest.write_text(json.dumps({"version": 1, "images": [{"reference": stack.BASE, "id": image}],
                                    "bundles": [pool, agent, platform, synthetic, shell]}))
    stack.configure_server()
    stack.ENV.update({
        "DISCOBOX_DEV_DOCKER_IMAGE_SYNC": "true",
        "DISCOBOX_DEV_DOCKER_IMAGE_MANIFEST": str(manifest),
        "DISCOBOX_DOCKER_SANDBOX_BASE_IMAGE": stack.BASE,
        "DISCOBOX_POOL_AGENT_BUNDLE": pool["reference"],
        "DISCOBOX_AGENT_BUNDLE": agent["reference"],
        "DISCOBOX_PLATFORM_BUNDLE": platform["reference"],
        "DISCOBOX_HARNESS_SHELL_BUNDLE": shell["reference"],
    })
    # The server seeds every built-in, and must not pull the released ones.
    for slug in HARNESSES:
        stack.ENV[f"DISCOBOX_HARNESS_{slug}_BUNDLE"] = synthetic["reference"]


def pull_images():
    """Pull what the builds start from, one image at a time.

    build_stack() starts its builds together, and each asks ECR Public for the
    same images. ECR Public limits how often an address may ask, and a
    GitHub-hosted runner shares its address with other jobs. Once the builder
    has the Ubuntu image, whose digest is pinned, it does not ask again."""
    dockerfile = (ROOT / "pool-agent/Dockerfile").read_text()
    ubuntu = re.search(r"^ARG UBUNTU_IMAGE=(\S+)$", dockerfile, re.M).group(1)
    registry = re.search(r"--from=(public\.ecr\.aws/\S+)", dockerfile).group(1)
    # The base image is built by the daemon's own builder, the bundles by the
    # run's. They can be the same one.
    own = stack.command(["docker", "context", "show"]).strip()
    for builder, image, step in ((own, ubuntu, "true"), (stack.BUILDER, ubuntu, "true"),
                                 (stack.BUILDER, registry, "/bin/registry --version")):
        # Only build cache is kept, so there is no image to delete afterwards.
        # The step has the builder fetch the layers, and not the manifest alone.
        ask(["docker", "buildx", "build", "--builder", builder, "--provenance=false",
             "--output", "type=cacheonly", "-"], input=f"FROM {image}\nRUN {step}\n")


def ask(args, **kwargs):
    """Run a command that asks a registry, waiting when it says it was asked
    too often. Any other failure is the command's own."""
    for wait in (15, 30, 60, None):
        try:
            return stack.command(args, limit=300, **kwargs)
        except stack.CommandFailure as exc:
            if wait is None or "429 Too Many Requests" not in str(exc) and "toomanyrequests" not in str(exc):
                raise
        print(f"the registry was asked too often; asking again in {wait}s", flush=True)
        time.sleep(wait)


def boot():
    build()
    stack.CLI = [str(stack.ARTIFACTS / "discobox"), "--server", stack.URL, "--project", "default",
                 "--auto-start-server=false", "--output", "json"]
    stack.start_server()
    # A built-in that HARNESSES misses would run its released bundle.
    released = [h["slug"] for h in stack.obj("admin", "harness", "ls")["harnessConfigs"]
                if RUN_BUNDLE not in json.dumps(h)]
    if released:
        raise RuntimeError(f"harnesses {released} have no bundle of this run's; add them to HARNESSES")
    stack.eventually("pool ready", lambda: any(p.get("ready") and p.get("schedulable")
                                               for p in stack.obj("admin", "pool", "ls")["pools"]), seconds=180)


def suite():
    """Run the scripts, with their output on this process's own."""
    env = dict(stack.ENV, DISCOBOX_CLI_LIFECYCLE_BIN=str(stack.ARTIFACTS / "discobox"),
               DISCOBOX_CLI_LIFECYCLE_SERVER=stack.URL, DISCOBOX_CLI_LIFECYCLE_SUMMARY=str(SUMMARY),
               DISCOBOX_CLI_LIFECYCLE_MUST_PAUSE="1")
    test = subprocess.Popen(
        ["go", "test", "-count=1", "-v", f"-timeout={SUITE_LIMIT}s", "./test/clilifecycle"],
        cwd=ROOT, env=env, start_new_session=True)
    try:
        if code := test.wait(timeout=SUITE_LIMIT + 60):
            raise RuntimeError(f"the suite failed (exit {code}); its output is above")
    finally:
        if test.poll() is None:
            # An interrupt has the tests delete their boxes and end. The go
            # command waits for them on SIGINT, and not on SIGTERM.
            os.killpg(test.pid, signal.SIGINT)
            try:
                test.wait(timeout=150)
            except subprocess.TimeoutExpired:
                os.killpg(test.pid, signal.SIGKILL)
                test.wait()


def leftovers():
    """Have the smoke's cleanup record and purge any box the suite left."""
    if stack.SERVER and stack.SERVER.poll() is None:
        stack.BOXES[:] = [box["id"] for box in stack.obj("ls", "--archived")["sandboxes"]]


def docker(*args):
    return stack.command(["docker", *args]).split()


def pools():
    """The pools in the run's own database, where a failed boot's are too."""
    path = stack.ARTIFACTS / "db.sqlite"
    if not path.exists():
        return []
    with sqlite3.connect(path) as db:
        return [row[0] for row in db.execute("select id from pools")]


def pool_volumes(ids):
    """The volumes of the pools' containers. Docker does not say whose a volume
    is once its container is gone, so this is asked before the cleanup."""
    volumes = set()
    for pool in ids:
        for container in docker("ps", "-aq", "--filter", "label=discobox.pool_id=" + pool):
            volumes.update(docker("inspect", container, "--format",
                                  '{{range .Mounts}}{{if eq .Type "volume"}}{{.Name}} {{end}}{{end}}'))
    return volumes


def left(ids, volumes):
    """What the run made in Docker that is still there, by the command that
    removes each kind."""
    found = {("rm", "-f", "-v"): [], ("image", "rm", "-f"): docker("image", "ls", "-q", stack.BASE),
             ("network", "rm"): [], ("volume", "rm", "-f"): sorted(volumes & set(docker("volume", "ls", "-q")))}
    for pool in ids:
        label = "label=discobox.pool_id=" + pool
        found["rm", "-f", "-v"] += docker("ps", "-aq", "--filter", label)
        # The pool builds a snapshot image of its own to start boxes from.
        found["image", "rm", "-f"] += docker("image", "ls", "-q", "--filter", label)
        found["network", "rm"] += docker("network", "ls", "-q", "--filter", "name=" + pool)
    return {remove: sorted(set(names)) for remove, names in found.items() if names}


def delete_the_rest(ids, volumes):
    """Delete what the smoke's cleanup does not (#2954), saying what it was, and
    fail if anything stays. The pool's snapshot image is expected here. A
    container or a network is one that deleting the pool should have removed."""
    for remove, names in left(ids, volumes).items():
        print(f"still there after the cleanup, now deleted: docker {' '.join(remove)} {' '.join(names)}", flush=True)
        docker(*remove, *names)
    if still := left(ids, volumes):
        raise RuntimeError(f"cleanup left Docker resources behind: {still}")
    # The logs stay, for a failed run. The server's state does not.
    for name in ("data", "config", "cache", "state", "xdg-config", "xdg-data", "xdg-cache", "xdg-state"):
        shutil.rmtree(stack.ARTIFACTS / name, ignore_errors=True)
    for path in [stack.ARTIFACTS / "shell.tar", *stack.ARTIFACTS.glob("db.sqlite*")]:
        path.unlink(missing_ok=True)


def cleanup(failed):
    ids, volumes = [], set()
    try:
        # Either fails when the server or Docker did, and the cleanup below
        # still has the rest to delete.
        ids = pools()
        volumes = pool_volumes(ids)
    except Exception as exc:
        print(f"WARNING: could not list the pools' volumes: {exc}", flush=True)
    try:
        leftovers()
    except Exception as exc:
        print(f"WARNING: could not list the boxes left over: {exc}", flush=True)
    try:
        stack.cleanup(failed)
    finally:
        delete_the_rest(ids, volumes)


def publish_summary():
    text = SUMMARY.read_text() if SUMMARY.exists() else (
        "## CLI lifecycle tests\n\nNo totals: the run stopped before the tests finished. See the job log.\n")
    if path := os.environ.get("GITHUB_STEP_SUMMARY"):
        with open(path, "a") as out:
            out.write(text)
        # Only a signed-in person can open the summary page, so the log says what
        # went on it, less the list of every test, which the log already has.
        print(f"on the run's summary page:\n{text.split('<details>')[0]}", flush=True)


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, stack.interrupted)
    failed = True
    try:
        boot()
        suite()
        failed = False
    finally:
        try:
            publish_summary()
        finally:
            cleanup(failed)
