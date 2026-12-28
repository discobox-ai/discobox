"""`discobox stop`."""
import e2e

SHARED = True

UNKNOWN_LINES = (f'failed to stop discobox "{e2e.UNKNOWN}": {e2e.no_box()}',
                 "failed to stop 1 discobox")


def step1(t):
    t.cli("stop", t.shared).exit(0).stdout([f"{t.shared} stopped"]).quiet()
    t.wait_state(t.shared, "stopped")


def step2(t):
    second = t.box("stop2")
    # Step 1 stopped it, and a stop that left it running has to show.
    t.ok("start", t.shared, timeout=300)
    t.running(t.shared)
    t.cli("stop", t.shared, second).exit(0).stdout([f"{t.shared} stopped", f"{second} stopped"])
    t.wait_state(t.shared, "stopped")
    t.wait_state(second, "stopped")


def step3(t):
    t.cli("stop", t.shared, e2e.UNKNOWN).exit(1).stdout([f"{t.shared} stopped"]).stderr_has(*UNKNOWN_LINES)


def step4(t):
    got = t.ok("stop", "-o", "json", t.shared).json()
    e2e.equal(got, {"results": [{"argument": t.shared, "id": t.shared, "result": "stopped"}]}, "JSON")


def step5(t):
    result = t.cli("stop", "-o", "json", t.shared, e2e.UNKNOWN).exit(1).stderr_has(*UNKNOWN_LINES)
    results = result.json()["results"]
    e2e.equal(len(results), 2, "results")
    e2e.equal(results[0], {"argument": t.shared, "id": t.shared, "result": "stopped"}, "first result")
    e2e.equal(results[1]["argument"], e2e.UNKNOWN, "second argument")
    e2e.check(results[1].get("error"), f"the unknown name has no error entry: {results[1]}")


def step6(t):
    t.wait_state(t.shared, "stopped")
    t.cli("stop", t.shared).exit(0).stdout([f"{t.shared} stopped"])


STEPS = [step1, step2, step3, step4, step5, step6]
