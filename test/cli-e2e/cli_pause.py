"""`discobox pause`."""
import e2e

SHARED = True


def pause(t):
    result = t.cli("pause", t.shared)
    # An older pool agent, and a runtime that cannot freeze, both say this.
    if "does not support it" in result.err and not t.target.require_pause:
        raise e2e.Skip("this box's pool cannot pause: " + result.err.strip())
    result.exit(0).stdout([f"{t.shared} paused"])
    t.wait_state(t.shared, "paused")
    return result


def start(t):
    t.cli("start", t.shared, timeout=300).exit(0).stdout([f"{t.shared} started"])
    t.running(t.shared)


def step1(t):
    t.running(t.shared)
    pause(t).quiet()


def step2(t):
    if t.state(t.shared) != "paused":
        pause(t)
    start(t)


def step3(t):
    e2e.background_sleep(t, t.shared)
    pause(t)
    start(t)
    t.exec(t.shared, "pgrep", "sleep").exit(0)


def step4(t):
    pause(t)
    t.exec(t.shared, "echo", "hi").exit(0).stdout(["hi"])
    t.running(t.shared)


def step5(t):
    t.ok("stop", t.shared)
    t.wait_state(t.shared, "stopped")
    t.cli("pause", t.shared).exit(1).stdout([]).stderr_has(
        f'failed to pause discobox "{t.shared}": request failed: 409 Conflict: '
        "cannot suspend sandbox: it is not running",
        "failed to pause 1 discobox")
    e2e.equal(t.state(t.shared), "stopped", "STATE")


STEPS = [step1, step2, step3, step4, step5]
