"""`discobox exec`."""
import e2e

SHARED = True


def step1(t):
    t.exec(t.shared, "echo", "hi").exit(0).stdout(["hi"]).quiet()


def step2(t):
    t.exec(t.name("exec"), "echo", "hi").exit(0).stdout(["hi"])


def step3(t):
    t.exec(t.shared, "sh", "-c", "exit 7").exit(7).stdout([]).quiet()


def step4(t):
    t.exec(t.shared, "pwd").exit(0).stdout(["/workspace"])


def step5(t):
    home = t.sh(t.shared, "echo $HOME").out.strip()
    e2e.check(home.startswith("/"), f"HOME {home!r}")
    t.ok("exec", "--workdir", "~", t.shared, "--", "pwd").stdout([home])


def step6(t):
    t.exec(t.shared, "cat", input="hi\n").exit(0).stdout(["hi"])


def step7(t):
    t.exec(e2e.UNKNOWN, "echo", "hi").exit(1).stderr_has(e2e.no_box())


def step8(t):
    raise e2e.Skip("exec --workdir with a missing directory fails with an internal socket error "
                   "(discobox-ai/discobox#2931)")


STEPS = [step1, step2, step3, step4, step5, step6, step7, step8]
