"""`discobox start`."""
import e2e

SHARED = True


def stop(t):
    t.ok("stop", t.shared)
    t.wait_state(t.shared, "stopped")


def start(t):
    t.cli("start", t.shared, timeout=300).exit(0).stdout([f"{t.shared} started"])
    t.running(t.shared)


def step1(t):
    stop(t)
    start(t)


def step2(t):
    t.sh(t.shared, "echo keepme > ~/persist.txt")
    stop(t)
    start(t)
    t.sh(t.shared, "cat ~/persist.txt").stdout(["keepme"])


def step3(t):
    t.running(t.shared)
    # A process that a restart would end, to show that nothing changed.
    e2e.background_sleep(t, t.shared)
    t.cli("start", t.shared).exit(0).stdout([f"{t.shared} started"])
    t.running(t.shared)
    t.exec(t.shared, "pgrep", "sleep").exit(0)


STEPS = [step1, step2, step3]
