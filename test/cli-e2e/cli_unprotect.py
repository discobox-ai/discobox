"""`discobox unprotect`."""
import e2e

SHARED = True


def protected(t):
    row = t.row(t.shared)
    e2e.check(row, f"{t.shared} is not listed")
    return row["PROTECTED"]


def unprotect(t):
    t.cli("unprotect", t.shared).exit(0).stdout([f"{t.shared} unprotected"])


def step1(t):
    t.ok("protect", t.shared)
    t.until("PROTECTED yes", lambda: protected(t) == "yes")
    unprotect(t)
    t.until("PROTECTED -", lambda: protected(t) == "-")


def step2(t):
    e2e.equal(protected(t), "-", "PROTECTED")
    unprotect(t)


def step3(t):
    result = t.cli("rm", t.shared).exit(0).stdout([f"{t.shared} archived"])
    result.stderr_has(f"{t.shared} is kept until ", "and then purged",
                      f'until then "discobox admin box unarchive {t.shared}" restores it')


STEPS = [step1, step2, step3]
