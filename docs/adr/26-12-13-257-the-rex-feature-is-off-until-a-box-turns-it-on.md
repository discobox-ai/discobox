# 26-12-13-257 — The rex feature is off until a box turns it on

- **Status**: Accepted. It supersedes the part of
  [26-12-08-817](26-12-08-817-rex-server-runs-every-terminal-and-exec-in-a-box-and-the-sandbox-agent-keeps-its-api-over-it.md)
  that turns the `rex` feature on by default (its 2026-12-12 amendment, §8,
  and §11's phase 3). The rest of that ADR stands.
- **Date**: 2026-12-13

  Accepted by merging #2465, 2026-12-14
- **Issue**: [#2222](https://github.com/discobox-ai/discobox/issues/2222)

## Context

26-12-08-817 had the `rex` feature off until phase 3, which serves attach from
rex, and then on for every Linux box. On 2026-12-13, with that phase up for
review as #2428, the owner asked (relayed to the discobox delivering it, which
answered on #2428): "Is it possible to not be on by default? Do we still have the
old approach available as an option? I'd prefer it not be on by default."

The `exec-shim` path for terminals is complete and stays in the tree. A
feature can still be left off until asked for (`optIn` in its
`provision.yaml`). No released version has turned rex on by default.

## Decision

**The `rex` feature stays off unless a box's `features` turn it on, after
phase 3 as before it.** A box that does not turn it on runs its terminals on
`exec-shim`. A box that does is as 26-12-08-817 describes.

So, where that ADR speaks of every Linux box or every box, read every box with
rex on. This includes the project endpoint (§9), which lists a session only
for such a box. Its narrowing of
[26-10-16-423](26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md)
§4, that every feature is on unless opted out, does not end with phase 3.

Removing the shim's terminal half (§11, phase 7) waits for a later decision to
turn rex on for every Linux box, because until then boxes need the shim.

## Alternatives rejected

- **On by default once attach is served.** The owner prefers that a box asks
  for rex. A box that does not ask loses nothing it had. Revisit when the
  owner wants every box on rex.

## Consequences

- Both terminal paths are kept and tested until rex is the default.
- Fewer boxes run rex, so its faults are found more slowly.
