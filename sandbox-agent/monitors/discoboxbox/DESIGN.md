# Discobox monitor

The [built-in](../DESIGN.md#built-ins-written-in-go) follows project events
through the pool gate as the current sandbox. Each poll holds the stream for
a bounded interval so the runner can handle failures and configuration
changes. If enabled, the later request listing uses the boxes discovered
by the stream.

The project stream has no per-instance selection. Save every box's state
in `discobox-box.json` so a later tag, adoption or option change can select
an existing box. Use the server's `displayState` and `parentSandboxId`.
The persisted selector remains `created-by`.

## Replay and delivery

The first replay establishes a quiet baseline. A normal event can advance
the cursor immediately. During initial or reset replay, wait for the
ID-only event marking completion. Only a complete reset establishes that
missing boxes are gone. After interruption, repeat the incomplete replay.

State, terminal activity and individual requests have separate replacement
keys. A request created after the baseline can still be news when the
instance starts watching its box later. Baseline comparisons use the
sandbox clock against server timestamps.
