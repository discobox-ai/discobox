"""`discobox tag`."""
import e2e

SHARED = True


def own_tags(t):
    return [t.file_tag, t.run_tag]


def listed(t, selector):
    return t.shared in [row["ID"] for row in t.ls("--tag", selector).rows()]


def expect_listed(t, selector, want=True):
    t.until(f"ls --tag {selector} {'lists' if want else 'omits'} the box", lambda: listed(t, selector) == want)


def description(t):
    record = t.record(t.shared)
    e2e.check(record, "ls -o json does not list the box")
    return (record.get("meta") or {}).get("description")


def step1(t):
    t.cli("tag", t.shared, "tgagent-wip", "tgagent-ticket=ENG-1").exit(0).stdout(
        sorted(own_tags(t) + ["tgagent-wip", "tgagent-ticket=ENG-1"]))
    expect_listed(t, "tgagent-wip")
    expect_listed(t, "tgagent-ticket=ENG-1")


def step2(t):
    t.ok("tag", t.shared, "tgagent-ticket=ENG-9")
    expect_listed(t, "tgagent-ticket=ENG-9")
    expect_listed(t, "tgagent-ticket=ENG-1", False)


def step3(t):
    t.ok("tag", t.shared, "--rm", "tgagent-wip")
    expect_listed(t, "tgagent-wip", False)


def step4(t):
    want = sorted(own_tags(t) + ["tgagent-ticket=ENG-9"])
    t.ok("tag", t.shared, "--rm", "tgagent-nosuch").stdout(want)


def step5(t):
    t.ok("tag", t.shared, "--description", "Fix test")
    t.until("meta.description 'Fix test'", lambda: description(t) == "Fix test")


def step6(t):
    t.ok("tag", t.shared, "--description", "")
    t.until("meta.description gone", lambda: description(t) is None)


def step7(t):
    t.cli("tag", t.shared).exit(1).stdout([]).stderr_has(
        "nothing to change: give a KEY[=VALUE] to set, --rm KEY, or --description")


def step8(t):
    for argument, message in (
            ("=novalue", 'tag "=novalue": a tag key cannot be empty'),
            ("bad key", 'tag "bad key": tag key "bad key" cannot contain whitespace or control characters'),
            ("tgagent-a,b", """tag "tgagent-a,b": tag key "tgagent-a,b" cannot contain ','""")):
        t.cli("tag", t.shared, argument).exit(1).stderr_has(message)


def step9(t):
    t.cli("tag", e2e.UNKNOWN, "tgagent-x").exit(1).stderr_has(e2e.no_box())


def step10(t):
    got = t.ok("tag", "-o", "json", t.shared, "tgagent-json").json()
    e2e.equal(got, {"description": "", "id": t.shared, "tags": {
        "test-file": "cli-tag", "test-run": t.run_tag.partition("=")[2],
        "tgagent-ticket": "ENG-9", "tgagent-json": ""}}, "JSON")


STEPS = [step1, step2, step3, step4, step5, step6, step7, step8, step9, step10]
