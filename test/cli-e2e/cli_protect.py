"""`discobox protect`."""
import e2e

SHARED = True


def protected(t, box):
    row = t.row(box)
    e2e.check(row, f"{box} is not listed")
    return row["PROTECTED"]


def refusal(t, verb):
    return (f'failed to {verb} discobox "{t.shared}": request failed: 409 Conflict: sandbox {t.shared} '
            "is protected, so it cannot be archived or purged; a person clears the protection with "
            f"`discobox unprotect {t.shared}`")


def step1(t):
    t.cli("protect", t.shared).exit(0).stdout([f"{t.shared} protected"])
    t.until("PROTECTED yes", lambda: protected(t, t.shared) == "yes")


def step2(t):
    t.cli("rm", t.shared).exit(1).stderr_has(refusal(t, "archive"), "failed to archive 1 discobox")
    t.running(t.shared)
    e2e.equal(protected(t, t.shared), "yes", "PROTECTED")


def step3(t):
    t.cli("admin", "box", "purge", t.shared).exit(1).stderr_has(
        refusal(t, "purge"), "failed to purge 1 discobox")
    e2e.check(t.row(t.shared), "the purge removed the box")


def step4(t):
    t.cli("protect", t.shared).exit(0).stdout([f"{t.shared} protected"])


def step5(t):
    box = t.box("archived")
    t.ok("rm", box)
    t.wait_state(box, "archived")
    t.cli("protect", box).exit(1).stderr_has(
        f'failed to protect discobox "{box}": request failed: 409 Conflict: '
        "an archived sandbox cannot be protected; unarchive it first",
        "failed to protect 1 discobox")


STEPS = [step1, step2, step3, step4, step5]
