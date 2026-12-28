"""`discobox rm`."""
from datetime import datetime, timedelta, timezone
import re

import e2e

SHARED = True


def note(box):
    """The line `rm` writes on stderr for a box it archived."""
    return re.compile(
        rf"{box} is kept until (?P<until>.+?) \(archive retention (?P<retention>.+?)\) and then purged; "
        rf'until then "discobox admin box unarchive {box}" restores it')


def archived_note(result, box):
    match = note(box).search(result.err)
    e2e.check(match, f"want {box}'s retention line on stderr\n{result}")
    return match


FIRST = {}


def purge_time(archived, retention):
    """The UTC time, to the minute, a retention such as 15m or 24h after the
    API's timestamp archived."""
    seconds = sum(float(amount) * {"h": 3600, "m": 60, "s": 1}[unit]
                  for amount, unit in re.findall(r"([\d.]+)([hms])", retention))
    # Without the fraction and with Z as an offset: older Pythons read neither.
    stamp = re.sub(r"\.\d+", "", archived).replace("Z", "+00:00")
    start = datetime.fromisoformat(stamp).astimezone(timezone.utc)
    return (start + timedelta(seconds=seconds)).strftime("%Y-%m-%d %H:%M UTC")


def archived_at(t):
    record = t.record(t.shared)
    e2e.check(record, "ls -o json --archived does not list the box")
    return record["runtime"]["stateChangedAt"]


def step1(t):
    result = t.cli("rm", t.shared).exit(0).stdout([f"{t.shared} archived"])
    FIRST["retention"] = archived_note(result, t.shared)["retention"]


def step2(t):
    boxes = []
    for _ in range(2):
        boxes.append(t.box("dup"))
    result = t.cli("rm", t.name("dup")).exit(1).stdout([])
    result.stderr_has(f'failed to archive discobox "{t.name("dup")}": "{t.name("dup")}" '
                      "names more than one discobox (",
                      "); use the discobox ID", "failed to archive 1 discobox")
    named = re.search(r"more than one discobox \(([^)]*)\)", result.err)
    e2e.equal(sorted(named.group(1).split(", ")), sorted(boxes), "the IDs named")
    for box in boxes:
        t.running(box)


def step3(t):
    box = t.box("b")
    result = t.cli("rm", box, e2e.UNKNOWN).exit(1).stdout([f"{box} archived"])
    result.stderr_has(f'failed to archive discobox "{e2e.UNKNOWN}": {e2e.no_box()}',
                      "failed to archive 1 discobox")
    archived_note(result, box)


def step4(t):
    box = t.box("json")
    result = t.ok("rm", "-o", "json", box)
    e2e.equal(result.json(), {"results": [{"argument": box, "id": box, "result": "archived"}]}, "JSON")
    archived_note(result, box)


def step5(t):
    e2e.check("retention" in FIRST, "step 1 archived nothing to archive again")
    t.wait_state(t.shared, "archived")
    # The server counts retention from when the box became archived. The time
    # step 1 printed was an estimate made before that, so the two lines can
    # name different minutes.
    before = archived_at(t)
    result = t.cli("rm", t.shared).exit(0).stdout([f"{t.shared} archived"])
    printed = archived_note(result, t.shared)
    e2e.equal(printed["retention"], FIRST["retention"], "the retention")
    e2e.equal(archived_at(t), before, "stateChangedAt, which the purge time counts from")
    e2e.equal(printed["until"], purge_time(before, printed["retention"]), "the purge time")


def step6(t):
    rm = t.ok("rm", "--help").out
    e2e.check("Aliases:\n  rm, delete, remove, archive" in rm, f"rm --help names no aliases:\n{rm}")
    for alias in ("delete", "remove", "archive"):
        e2e.equal(t.ok(alias, "--help").out, rm, f"{alias} --help")


STEPS = [step1, step2, step3, step4, step5, step6]
