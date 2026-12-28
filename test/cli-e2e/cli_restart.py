"""`discobox restart`."""
import e2e

SHARED = True


def restart(t):
    result = t.cli("restart", t.shared, timeout=300).exit(0).stdout([f"{t.shared} restarted"])
    t.running(t.shared)
    return result


def step1(t):
    restart(t).quiet()
    e2e.check(t.row(t.shared), "the box is not listed under its ID")


def step2(t):
    t.sh(t.shared, "echo keepme > ~/persist.txt")
    e2e.background_sleep(t, t.shared)
    restart(t)
    t.sh(t.shared, "cat ~/persist.txt").stdout(["keepme"])
    t.exec(t.shared, "pgrep", "sleep").exit(1).stdout([])


def step3(t):
    t.ok("stop", t.shared)
    t.wait_state(t.shared, "stopped")
    restart(t)


STEPS = [step1, step2, step3]
