"""`discobox run`."""
import subprocess

import e2e

SHARED = False


def step1(t):
    row = t.create("t1")
    e2e.equal(row["NAME"], t.name("t1"), "NAME")
    e2e.equal(row["STATE"], "starting", "STATE")


def step2(t):
    before = t.tagged(t.run_tag)
    t.cli("run", "-d", "-H", "shell", *t.tags).exit(1).stderr_has(
        "run needs SOURCE, what to cut the discobox from: a directory (. for this one), "
        "a repository URL or OWNER/REPO; or --no-source")
    e2e.equal(t.tagged(t.run_tag), before, "boxes, live and archived")


def step3(t):
    before = t.tagged(t.run_tag)
    t.cli("run", "-d", "-H", "nope", *t.tags, "--no-source", "--", "hello").exit(1).stderr_has(
        "create discobox: request failed: 404 Not Found: harness config not found")
    e2e.equal(t.tagged(t.run_tag), before, "boxes, live and archived")


def step4(t):
    repo = t.workdir / "repo"
    repo.mkdir()

    def git(*args):
        return subprocess.run(["git", "-C", str(repo), *args], check=True, capture_output=True,
                              text=True, timeout=60).stdout.strip()

    git("init", "--quiet", "--initial-branch=main")
    git("config", "user.name", "CLI E2E")
    git("config", "user.email", "cli-e2e@example.invalid")
    git("config", "commit.gpgsign", "false")
    (repo / "hello.txt").write_text("hello\n")
    git("add", "hello.txt")
    git("commit", "--quiet", "-m", "hello")
    row = t.create("src", ".", "--", "hello", cwd=repo)
    e2e.equal(row["NAME"], t.name("src"), "NAME")
    e2e.equal(row["STATE"], "starting", "STATE")
    box = row["ID"]
    t.running(box)
    t.exec(box, "git", "rev-parse", "HEAD").exit(0).stdout([git("rev-parse", "HEAD")])


STEPS = [step1, step2, step3, step4]
