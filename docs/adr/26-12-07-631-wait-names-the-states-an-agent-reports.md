# 26-12-07-631 — Wait names the states an agent reports

- **Status**: Accepted
- **Date**: 2026-12-07

  Accepted with this PR.

- **Amends**: [26-11-04-204](26-11-04-204-help-is-grouped-and-colored-and-a-terminal-is-driven-from-the-top-level.md)
  §§3–5 for wait conditions, quiet fallback and result names.
- **Issue**: #1710

## Context

A terminal can go quiet while an agent thinks or runs a tool. A five-second
pause can end an idle wait even when the agent reports that it is working.

## Decision

The top-level wait selects OSC 7501 states directly: `idle`, `done`, `error`
and `blocked[:KIND]`. It prints the state that held, including the kind for a
blocked report when present. Conditions can still be repeated, including
`exit` and hook names. The last-input and resume-point rules still apply
to program reports.

`idle[=DURATION]` selects an idle report and also requests terminal quiet
(default five seconds). The shim suppresses quiet whenever the effective
report is working or blocked, including reports from before the wait's
resume point. It otherwise measures quiet as before. This applies to every
caller of the shared terminal wait, including older clients.

## Alternatives

**Keep the aggregate condition.** The earlier decision treated idle and
done as interchangeable when a caller only wanted to know that a turn ended.
A caller can still request both. Separate conditions let a caller wait
specifically for a new result (`done`), readiness for input (`idle`), or failure
(`error`), and tell which happened from the output. The CLI drops `finished`.

**Disable quiet after any status report.** That can strand a caller in three
cases:

- The agent is already idle and has nothing new to report after the point
  the wait counts from.
- The agent reported once and then exited to its shell, which sends no
  reports of its own.
- An older CLI or `admin terminal wait --idle` requests quiet alone against
  an upgraded box and has no program-state condition to satisfy.
