#!/usr/bin/env python3
"""Run the end-to-end CLI tests against a server of their own (ci:e2e:cli).

The server, its bundles and its teardown are the Docker UX smoke's: this
imports test/ux-smoke/run.py and calls the same functions.

With E2E_VERSION, the CLI, the server, and the images are those of a published
main build, and nothing is built. Without it, they are built from this checkout.

Four things differ from the smoke's main() then. The built-in `shell` harness is
the real one, since the suite's boxes run it. The flows are `go test` on
test/e2e/cli. And pull_images() runs before the builds, because this runs on a
GitHub-hosted runner, where ECR Public answered the builds' burst of requests
with 429. And build_snapshot() runs before the tests, so that their boxes start
with every tool installed.

The rest of build() and boot() repeats main()'s own steps, which run.py has no
function for.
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
import threading
import time

ROOT = Path(__file__).resolve().parents[2]
# The whole run's bound, and what of it is the suite's own. The smoke sizes the
# base image's build from the bound it is given, so it is given the rest.
LIMIT = int(os.environ.get("E2E_LIMIT", "2700"))
SUITE_LIMIT = 1200
# Which tests to run, as a pattern for go test -run. "." is every test.
RUN = os.environ.get("E2E_RUN", ".")
# The published main build to test. "main" is the newest one, and "" is this
# checkout.
VERSION = os.environ.get("E2E_VERSION", "")
MAIN_BUILDS = "https://github.com/discobox-ai/discobox-main/releases/download"
# How many tests run at once. On the workflow's runner, which has 4 CPUs, 8 was
# not measurably faster. The tests took 232 s on average in seven runs with 4,
# and 213 s in nine with 8, but single runs with 8 took from 152 to 298 s. No
# test failed with either (#2999).
PARALLEL = 4
# How long the pool may take to build its snapshot.
SNAPSHOT_LIMIT = 300
os.environ["UX_SMOKE_LIMIT"] = str(LIMIT - SUITE_LIMIT)
sys.path.insert(0, str(ROOT / "test/ux-smoke"))
import run as stack  # noqa: E402

# Asked in the caller's environment: the stack's own has an empty cache
# directory, and a build from cold outlasts the builds' limits.
stack.ENV["GOCACHE"] = subprocess.check_output(["go", "env", "GOCACHE"], text=True).strip()

SUMMARY = stack.ARTIFACTS / "summary.md"
# What the reference of every bundle this run builds starts with.
RUN_BUNDLE = "discobox-ux-"
HARNESSES = ("CLAUDE_CODE", "CODEX", "OPENCODE", "COPILOT", "OMP", "PI")
# The main build's images that Docker did not have before this run, by name.
NEW_IMAGES = []


def install_cli():
    """Install the main build's CLI, with the installer that the build uploaded.

    https://main.discobox.ai runs this same installer for a build. This does not
    ask that site, which can answer a cloud machine with a page that wants a
    browser."""
    global VERSION
    if os.geteuid() == 0:
        # HOME does not move root's install, which is in /usr/local/lib/discobox.
        raise RuntimeError("the installer would replace this machine's own discobox when root runs it; "
                           "test a published main build as another user")
    if VERSION == "main":
        VERSION = re.search(r"^version=(\S+)$", stack.command(["scripts/e2e-main-build.sh"]), re.M).group(1)
    installer = stack.ARTIFACTS / "install.sh"
    stack.command(["curl", "-sSfL", "--retry", "3", "-o", installer, f"{MAIN_BUILDS}/{VERSION}/install.sh"])
    # A home directory of its own, since the installer keeps the CLI in there
    # and would replace the one that a developer has.
    home = stack.ARTIFACTS / "home"
    home.mkdir()
    stack.command(["env", f"HOME={home}", "DISCOBOX_NO_MODIFY_PATH=1", "sh", installer,
                   "--version", VERSION, "--dir", stack.ARTIFACTS], limit=600)


def download_server():
    """Have the installed CLI download its server and the images, and return the
    server's path. The CLI checks each digest."""
    started = time.monotonic()
    staged = json.loads(stack.command([stack.ARTIFACTS / "discobox", "--output", "json",
                                       "admin", "server", "stage"], limit=900))
    print(f"TIMING download {time.monotonic() - started:.1f}s", flush=True)
    NEW_IMAGES[:] = [image["reference"] for image in staged["images"]
                     if not docker("image", "ls", "-q", image["reference"])]
    stack.configure_server()
    # The CLI passes this to a server that it starts. Without it, the server
    # would download the images again.
    stack.ENV["DISCOBOX_IMAGE_CACHE_DIR"] = staged["imageCache"]
    return staged["command"]


def build():
    """Build the stack, with the real shell harness's bundle added to it."""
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
    server = download_server() if VERSION else build()
    stack.CLI = [str(stack.ARTIFACTS / "discobox"), "--server", stack.URL, "--project", "default",
                 "--auto-start-server=false", "--output", "json"]
    stack.start_server(server)
    # When this run built the bundles, a built-in that HARNESSES misses would
    # run its released one.
    ours = VERSION or RUN_BUNDLE
    others = [h["slug"] for h in stack.obj("admin", "harness", "ls")["harnessConfigs"] if ours not in json.dumps(h)]
    if others:
        raise RuntimeError(f"harnesses {others} have no bundle with {ours!r} in its name. "
                           "If this run built its bundles, add the harnesses to HARNESSES")
    stack.eventually("pool ready", lambda: any(p.get("ready") and p.get("schedulable")
                                               for p in stack.obj("admin", "pool", "ls")["pools"]), seconds=180)
    # A server prefers libkrun for its default pool on a host that has it. The
    # tests need the pool that every other run has.
    for pool in pools():
        if not docker("ps", "-q", "--filter", "label=discobox.pool_id=" + pool):
            raise RuntimeError(f"pool {pool} has no Docker container, want a Docker pool")
    build_snapshot()


def build_snapshot():
    """Have the pool build the snapshot that the tests' boxes start from.

    A pool with no snapshot makes a box from its base image, and each box then
    downloads and installs every tool while the pool builds the snapshot beside
    it. The tests that wait for all of a box's tools would depend on how many
    boxes do that at once. The first box asks for the snapshot, and is deleted
    once the pool has started on it. The box is made as newBox makes one, since
    a snapshot is of one harness and its settings."""
    started = time.monotonic()
    box = stack.obj("run", "-d", "-H", "shell", "--no-source", "--name", "e2e-snapshot", "--", "hello")["id"]
    stack.BOXES.append(box)
    stack.eventually("the pool starts its snapshot", lambda: snapshots("building", "held"))
    stack.purge_box(box)
    stack.BOXES.remove(box)
    # The pool would let the build take 45 minutes, so this ends a slow one.
    stack.eventually(f"the pool's snapshot was not ready {SNAPSHOT_LIMIT // 60} minutes after the first box asked for it",
                     lambda: snapshots("held"), seconds=started + SNAPSHOT_LIMIT - time.monotonic())
    print(f"TIMING snapshot {time.monotonic() - started:.1f}s", flush=True)


def snapshots(*states):
    """The pools' snapshots in any of these states, as the pools last reported."""
    found = []
    for pool in stack.obj("admin", "pool", "ls")["pools"]:
        # Neither is there until the pool's first report of it.
        reported = (pool.get("resources") or {}).get("snapshots") or {}
        if failed := reported.get("failed"):
            raise RuntimeError(f"the pool failed to build its snapshot: {json.dumps(failed)[-4000:]}")
        for state in states:
            found += reported.get(state) or []
    return found


def tested():
    """What this run tests, as Markdown: the main build or the commit, and the
    version that the CLI prints. It installs or builds that CLI."""
    def git(*args):
        return subprocess.check_output(["git", *args], cwd=ROOT, text=True).strip()

    def commit(name):
        return git("show", "--no-patch", "--format=`%H`", name)

    lines = [("Commit of the tests: " if VERSION else "Commit: ") + commit("HEAD")]
    if os.environ.get("GITHUB_EVENT_NAME") == "pull_request":
        # GitHub checks out a merge of the two, which is on no branch.
        lines = ["Pull request's commit: " + commit("HEAD^2"), "Merged with `main` at: " + commit("HEAD^1")]
    lines.append(f"`git describe --tags`: `{git('describe', '--tags', '--always')}`")
    if VERSION:
        install_cli()
        lines.insert(0, f"Published main build: `{VERSION}`. The CLI, the server, and the images are from this build.")
    else:
        # Built here for its version. build() has it from Go's cache afterwards.
        stack.command(["go", "build", "-o", stack.ARTIFACTS, "./cli/cmd/discobox"], limit=600)
    version = stack.command([stack.ARTIFACTS / "discobox", "version", "--client"]).strip()
    lines.append(f"`discobox version`: `{version}`")
    lines.append("Tests: all" if RUN == "." else f"Tests: only those that match `{RUN}`")
    return "".join(f"- {line}\n" for line in lines)


class Output(threading.Thread):
    """Prints what the tests print, as it comes, and keeps each one's log."""

    def __init__(self, stream):
        super().__init__(daemon=True)
        self.stream, self.logs, self.ended = stream, {}, {}

    def run(self):
        for line in self.stream:
            try:
                event = json.loads(line)
            except ValueError:
                # The go command's own words, about a build that failed say.
                print(line, end="", flush=True)
                continue
            text, test = event.get("Output", ""), event.get("Test", "")
            print(text, end="", flush=True)
            if test:
                self.logs[test] = self.logs.get(test, "") + text
                if event["Action"] in ("fail", "skip"):
                    self.ended[test] = event["Action"]

    def page(self):
        """The end of each failed test's log, then why each skipped one was, as
        Markdown."""
        text = ""
        for test, action in sorted(self.ended.items(), key=lambda item: item[::-1]):
            # A function fails with its tests. One of the helpers' own has none.
            if any(other.startswith(test + "/") for other in self.ended):
                continue
            # The totals count a test that never started, which has no log.
            if re.search(r"^ +\w+_test\.go:\d+: not run: ", self.logs[test], re.M):
                continue
            title = test.replace("/", ": ", 1).replace("_", " ")
            if action == "skip":
                why = re.findall(r"^ +\w+_test\.go:\d+: (.*)", self.logs[test], re.M)
                text += f"\n### Skipped: {title}\n\n{why[-1] if why else 'No reason was given.'}\n"
            else:
                # Indented rather than fenced: a log can hold a fence of its own.
                # A box's JSON is one line of many kilobytes, and GitHub drops a page
                # over 1 MiB. The job log has the whole line.
                log = [line if len(line) <= 500 else line[:500] + " (cut here, whole in the job log)"
                       for line in self.logs[test].splitlines()[-60:]]
                text += f"\n### Failed: {title}\n\n" + "".join(f"    {line}\n" for line in log)
        return text


def suite():
    """Run the tests, with their output on this process's own."""
    env = dict(stack.ENV, DISCOBOX_E2E_BIN=str(stack.ARTIFACTS / "discobox"),
               DISCOBOX_E2E_SERVER=stack.URL, DISCOBOX_E2E_SUMMARY=str(SUMMARY),
               DISCOBOX_E2E_MUST_PAUSE="1")
    test = subprocess.Popen(
        ["go", "test", "-count=1", "-json", f"-parallel={PARALLEL}", f"-timeout={SUITE_LIMIT}s", "-run", RUN,
         "./test/e2e/cli"],
        cwd=ROOT, env=env, start_new_session=True, text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    output = Output(test.stdout)
    output.start()
    try:
        if code := test.wait(timeout=SUITE_LIMIT + 60):
            raise RuntimeError(f"the tests failed (exit {code}); their output is above")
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
        output.join(timeout=10)
        if SUMMARY.exists():
            with SUMMARY.open("a") as page:
                page.write(output.page())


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
    # By name and not by ID, which would delete an image's other names too.
    found["image", "rm", "-f"] += [name for name in NEW_IMAGES if docker("image", "ls", "-q", name)]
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
    for name in ("data", "config", "cache", "state", "xdg-config", "xdg-data", "xdg-cache", "xdg-state", "home"):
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


def publish_summary(about, failed):
    text = "## End-to-end CLI tests\n\n" + about + "\n"
    if failed:
        # The totals can't say so when it was the build, the server, a helper's
        # own test or the last check for boxes that failed.
        text += "**The run failed.** The job log says where.\n\n"
    text += (
        SUMMARY.read_text() if SUMMARY.exists() else
        "No totals: the run stopped before the tests finished. See the job log.\n")
    add_to_page(text)


def add_to_page(text):
    if path := os.environ.get("GITHUB_STEP_SUMMARY"):
        with open(path, "a") as out:
            out.write(text)
        # Only a signed-in person can open the summary page, so the log says what
        # went on it, less the list of every test, which the log already has.
        shown = re.sub(r"<details>.*?</details>\n", "", text, count=1, flags=re.S)
        print("on the run's summary page:\n" + shown, flush=True)


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, stack.interrupted)
    failed, about = True, ""
    try:
        about = tested()
        print("What this run tests:\n" + about, flush=True)
        boot()
        suite()
        failed = False
    finally:
        try:
            publish_summary(about, failed)
        finally:
            # After the page, so that a cleanup that is killed cannot lose it.
            try:
                cleanup(failed)
            except BaseException:
                add_to_page("\n**The cleanup after the tests failed, so the run failed.** The job log says where.\n")
                raise
