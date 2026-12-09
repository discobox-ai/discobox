# 26-12-09-943 — A box that asked to power down is put down without its agent

- **Status**: Accepted with #2267 (supersedes the unconfirmed idle stop of
  [26-12-07-469](26-12-07-469-a-running-box-can-have-an-unreachable-agent.md)
  §Decision, second paragraph: "Sleep and exit still require confirmation",
  the pool's own idle sample, the refusal on a sample's pending wake, and the
  kept wake; its first and third paragraphs stand)
- **Date**: 2026-12-09
- **Issue**: [#2254](https://github.com/discobox-ai/discobox/issues/2254)
- **Preserves**: 26-12-07-469's unreachability rule (three consecutive
  transport failures spanning at least 30 seconds, broken by any answer), its
  degraded display and its repair guidance; 26-10-16-337 §5's fresh
  confirmation under the power lock, which a live agent still answers.

## Context

ADR 26-12-07-469 let a pool finish an **idle** power-down without the
sandbox agent's confirmation once the agent had been unreachable for long
enough. It left every other reason out. In issue #2254 a box asked to
**sleep**, then its agent stopped answering. The pool refused to finish the
sleep, so the control plane's `sandboxPower` job retried confirmation forever
and the machine kept billing.

Two more holes, found at triage:

- `exit` and `blocked` are stuck the same way.
- Even an idle stop is stuck after a pool-agent restart. The pool's evidence
  is in memory (`pool-agent/sandboxruntime/power.go`,
  `ObserveAgentReachability`), and a failed probe with no earlier successful
  one was dropped. A pool agent that starts after a box's agent died never
  gets the idle sample the fallback needs.

The pool's own idle sample did two jobs: it said the request was real, and
that it came from the box's current run. The control plane already holds the
request: it sends the power-down because the last good status it stored
asked for one (`server/internal/resources/sandboxes/power_reconcile.go`,
`powerDownAsked`). What it lacked was knowing that status came from the
current run: the stored status outlives a stop and a start.

## Decision

1. **Every reason may finish unconfirmed.** A pool may carry out an idle,
   sleep, exit or blocked power-down without the agent's confirmation when
   the confirmation, under the power lock, fails at the transport layer, and
   the pool's status poll has established sustained unreachability within the
   last minute. A live agent's answer, a refusal above all, still wins.
   While the pool reports the agent unreachable, each report marks the
   power reconcile again for the request the stored status holds, as a good
   status asking for one does: a request the live agent refused before it
   died (an attached client, a sleep's grace) has no failure to retry, and
   no new status will come to mark it.
2. **The pool needs no sample of its own, unless it started the run.** Its
   evidence is the probes it made: a failed probe counts without an earlier
   successful one, so a pool agent that restarted after the box's agent died
   can act after the usual three failures over 30 seconds. A power
   transition still fences earlier probes. A run this pool agent booted
   (a create's boot included) or thawed must have answered once before it
   is put down unconfirmed; a start that found the box running begins no
   run. Until it answers, it may still be booting, or be a run the control plane has not seen
   start (state reports are best effort, and a complete sync carries only
   the final state, so a missed stop and start reads as running throughout).
   A transition the pool only observed, such as every box its first state
   poll sees, sets no such requirement.
3. **The control plane asks only for the current run.** The stored status
   is marked from an earlier run when the box leaves `running`, and the mark
   is cleared by the next good status. A marked status asks for no
   power-down. Upgrading marks every box not running at the time. Together
   with §2 this is what the pool's idle sample used to prove: the control
   plane fences runs it saw end, and the pool fences runs it started.
4. **Unconfirmed is always a stop.** An unconfirmed sleep or blocked stops
   the box even where its runtime can freeze it. A thaw would bring back the
   same dead guest; a stop boots a fresh one.
5. **The wake comes from the stored status.** An unconfirmed power-down
   records the earliest of the wake the server already holds and the
   `autostop.wakeAt` the stored status advertised. The pool no longer refuses
   on a sample's pending wake. A wake made after the last good status may
   stay in the guest until its next boot, as before.

## Alternatives rejected

- **Keep confirmation required, and only surface the stuck stop** (the
  retry error on the box, a hint to `discobox stop` or repair). The machine
  keeps billing until someone notices, which is the cost #2140 and #2254
  were filed about.
- **Have the pool fence the run by time,** comparing the stored status's
  `observedAt` with the run's start. The two come from different clocks (the
  guest's and the pool host's), and the machine runtime keeps no start time.
  The control plane already orders a run's status against its state
  transitions without clocks.
- **Freeze an unconfirmed sleep where the driver can.** It keeps a guest
  whose agent cannot answer, and the thaw that comes back to it is broken.

## Consequences

A sustained partition can now end a sleep, exit or blocked request as well
as an idle one, and a blocked box comes back booted rather than thawed: a
harness waiting on a person restarts instead of resuming. Treating a single
failed probe as permission is still ruled out.

An unconfirmed sleep skips what only a live agent can check at confirmation,
such as a sleep's grace period and whether the primary terminal is still
working: an agent that cannot answer cannot keep the box up either. One gap
remains: a pool agent that restarts during a run its agent never answered in,
after the control plane missed that run starting, can put it down on the
earlier run's request. That takes a missed transition, a dead new run and a
pool-agent restart together, and its cost is a box already unusable being
stopped.

A pool agent from before this decision keeps the idle-only rule. A server
from before it can send a pool agent from after it a request from an earlier
run, and keeps the server's wake rather than the advertised one; servers and
pool agents ship together.
