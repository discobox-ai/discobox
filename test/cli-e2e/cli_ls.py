"""`discobox ls`."""
import e2e

SHARED = False


def step1(t):
    result = t.ls()
    e2e.equal(len(result.out.splitlines()), 1, "lines")
    e2e.equal(result.rows(), [], "rows")


def step2(t):
    box = t.create("ls1")["ID"]
    rows = t.ls().rows()
    e2e.equal([(row["ID"], row["NAME"]) for row in rows], [(box, t.name("ls1"))], "boxes listed")
    # `run` printed the state the box was made in; here it may already run.
    e2e.check(rows[0]["STATE"] in ("starting", "running"), f"STATE {rows[0]['STATE']!r}")
    t.running(box)


def step3(t):
    t.ls("-q").stdout([t.boxes[0]])


def step4(t):
    listed = t.ls("-o", "json").json()
    e2e.equal([item["id"] for item in listed["sandboxes"]], [t.boxes[0]], "sandboxes[].id")


def step5(t):
    t.ok("rm", t.boxes[0])
    t.until("the box gone from ls", lambda: t.ls().rows() == [])


def step6(t):
    box = t.boxes[0]
    seen = []

    def archived():
        row = t.row(box)
        e2e.check(row is not None, "ls --archived does not list the box")
        e2e.check(row["STATE"] in ("archiving", "archived"), f"STATE {row['STATE']!r}")
        seen.append(row)
        return row["STATE"] == "archived"

    t.until(f"{box} archived", archived)
    e2e.equal(seen[-1]["ERROR"], "", "ERROR")


STEPS = [step1, step2, step3, step4, step5, step6]
