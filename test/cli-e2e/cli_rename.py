"""`discobox rename`."""
import e2e

SHARED = True


def listed_name(t, box):
    row = t.row(box)
    e2e.check(row, f"{box} is not listed")
    return row["NAME"]


def named(t, box, name):
    t.until(f"ls NAME {name!r}", lambda: listed_name(t, box) == name)


def step1(t):
    name = t.name("rn new name")
    # NAME is cut at a width in the table; this one fits.
    t.cli("rename", t.shared, name).exit(0).stdout([name])
    named(t, t.shared, name)


def step2(t):
    old = t.name("rename")
    t.cli("rename", old, t.name("rn-x")).exit(1).stderr_has(e2e.no_box(old))


def step3(t):
    name = t.name("rn-third")
    t.cli("rename", t.name("rn new name"), name).exit(0).stdout([name])
    named(t, t.shared, name)


def step4(t):
    name = t.name("rn2")
    second = t.box("rn2")
    t.ok("rename", t.shared, name)
    named(t, t.shared, name)
    named(t, second, name)


def step5(t):
    before = listed_name(t, t.shared)
    result = t.ok("rename", t.shared)
    e2e.check("?" not in result.err, f"rename prompted\n{result}")
    fallback = result.out.strip()
    e2e.check(fallback and fallback != before, f"want the fallback name, not {fallback!r}\n{result}")

    def shows_fallback():
        shown = listed_name(t, t.shared)
        # The table cuts a long name with an ellipsis.
        cut = shown.endswith("…") and len(shown) > 1 and fallback.startswith(shown[:-1])
        return shown == fallback or cut

    t.until(f"ls NAME {fallback!r}", shows_fallback)


def step6(t):
    before = listed_name(t, t.shared)
    t.cli("rename", t.shared, "").exit(1).stderr_has("the name is empty: leave NAME out to clear the name")
    e2e.equal(listed_name(t, t.shared), before, "NAME")


def step7(t):
    name = t.name("rn-json")
    got = t.ok("rename", "-o", "json", t.shared, name).json()
    # A box whose program says what it is doing has an activity beside these.
    got.pop("activity", None)
    e2e.equal(got, {"id": t.shared, "name": name}, "JSON")


STEPS = [step1, step2, step3, step4, step5, step6, step7]
