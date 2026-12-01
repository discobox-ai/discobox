# 26-12-01-433 — A harness declares how its conversation is compacted or cleared, and `send` runs it first

- **Status**: Proposed
- **Date**: 2026-12-01
- **Relates to**: [26-11-04-204](26-11-04-204-help-is-grouped-and-colored-and-a-terminal-is-driven-from-the-top-level.md),
  `send`, `send-key` and `wait`, and its rejection of a client-side table of
  harness vocabulary; [0137](0137-a-terminal-can-be-read-typed-into-and-waited-on-without-attaching.md),
  the terminal routes; [0146](0146-a-hook-keeps-the-name-its-harness-used-and-gains-a-canonical-one.md),
  a hook's canonical name; [0086](0086-a-harness-image-extends-the-base-and-its-manifest-is-override-only.md),
  the harness image contract.
- **Issue**: #1926

## Context

Reusing a box for the next task is cheap, because the box already knows the
code (#1836). The cost is that the agent keeps the whole previous
conversation, and every step of the next task sends it again. Today a person
compacts or clears it by hand:

```
discobox send BOX /compact && discobox send-key BOX Enter
discobox wait BOX --until PostCompact --for 10m
discobox send BOX 'next task' && discobox send-key BOX Enter
```

This is easy to forget. A script also has to know which command to type and
which hook ends it, and both depend on the harness.

What exists at `51c2b62c9`:

- **`send` only types.** It sends one `text` part through the input route and
  never presses Enter (`cli/internal/cli/terminal_drive.go`, `newSendCommand`;
  ADR 26-11-04-204 §2). It does not know which harness the terminal runs.
- **`wait` already ends on a hook**, by its own name or its canonical one
  (`parseWaitUntil`, ADR 0146). By default it counts from the terminal's last
  input (ADR 26-11-04-204 §4), so `send`, then `wait`, never misses a quick
  answer.
- **Harnesses spell the commands differently.** Claude Code clears with
  `/clear`, while opencode, omp and pi start a new session with `/new`. The
  plain shell harness has neither command.
- **Harnesses signal the end differently.** The images publish an end of
  compaction as follows: Claude Code `PostCompact`
  (`harness/claude-code/managed-settings.json`), codex `PostCompact`
  (`harness/codex-cli/hooks.json`), opencode `session.compaction.ended`, omp
  and pi `session_compact`. `harness/hookevent.go` maps these last three onto
  `PostCompact`. Copilot publishes `preCompact` and no end
  (`harness/copilot/hooks.json`). A clear ends, where it ends on anything, on
  a new session: Claude Code fires `SessionStart` for a clear.
- **The image already declares per-harness commands.** `harness.Image`
  (`harness/driver.go`) carries `runCommand` and `relaunchCommand`, projected
  into the `io.discobox.image.v1` label. They are snapshotted into the box's
  config as `sandboxconfig.ImageLayer` (`pkg/sandboxconfig/document.go`) and
  read by the box's agent (`sandbox-agent/config`, `Harness`). The server
  shows them on a harness config (`api/openapi/server.yaml`,
  `HarnessConfig.runCommand`).
- **A terminal record names its harness.** `SandboxExec.harnessId` is the
  harness the terminal runs, set only for a terminal made in harness mode. The
  box's agent serves the record (`api/openapi/sandbox.yaml`).

ADR 26-11-04-204 rejected having `wait --until finished` fall back to the
hook `Stop`. Its reason was that ADR 0137 leaves the server holding no
harness's vocabulary, and "a client-side table is the same table in a
different place". That argument applies here as well.

## Decision

### 1. The harness image declares its conversation commands

`harness.Image` gains `conversation`, with two optional entries: `compact` and
`clear`. Each entry declares two things:

- `input` is what to send to the terminal to run the command, in the input
  route's own parts (`SandboxExecInputPart`: `{text}` or `{key}`). An example
  is `[{"text": "/compact"}, {"key": "Enter"}]`. The harness decides how its
  command is typed and submitted. Neither the CLI nor the server encodes that.
- `until` is what ends the command, in the wait route's own terms
  (`SandboxExecWaitUntil`): `hookEvents` and `programStates`, at least one of
  them. `quietSeconds` and `exit` are refused here, because a quiet period is a
  guess about timing and the end of a command is not the exit of a program.

```json
"harness": {
  "id": "claude-code",
  "conversation": {
    "compact": {
      "input": [{"text": "/compact"}, {"key": "Enter"}],
      "until": {"hookEvents": ["PostCompact"]}
    },
    "clear": {
      "input": [{"text": "/clear"}, {"key": "Enter"}],
      "until": {"hookEvents": ["SessionStart"]}
    }
  }
}
```

- A hook named in `until` is the harness's own event name, and it must be
  an event the same image publishes. Each harness folder's tests check that
  against its hook configuration (`managed-settings.json`, `hooks.json`, its
  plugin or extension). A declaration therefore cannot wait on an event that
  never arrives.
- An entry is absent when the harness has no such command, or has no signal
  for when the command ends. **The command is not declared when nothing marks
  its end.** It is never declared with a timed wait in place of a signal.
- `conversation` is image-owned, like `secrets` and `volumes`. No project
  layer or harness config overrides it. It is unlike `runCommand`, whose
  override grant exists so that a repository can launch its agent its own way.
  How a harness compacts is a fact about the harness, not about a repository.

### 2. The box's agent reports it on the terminal

`sandboxconfig.ImageLayer` and the agent's `config.Harness` carry
`conversation` from the box's pinned manifest. `SandboxExec` gains
`conversation`, with the same shape. It is present only when the terminal runs
in harness mode, under the harness of the box's effective config. In every
other case it is absent: a plain shell, an exec, or a terminal whose harness
is not the box's current one.

The terminal is where `send` already aims (`-t`), so the answer covers that
terminal and no other. Because the agent reads the box's own pinned
manifest, a box on an older bundle reports what that bundle can do, not what
today's harness config declares.

### 3. `send` gains `--compact` and `--clear`

```
discobox send DISCOBOX [-t TERMINAL] [--compact | --clear] [--for DURATION] [TEXT...]
```

`--compact` or `--clear` makes `send` do three things in order:

1. Read the terminal's record. If its `conversation` lacks the entry, refuse
   before sending anything, and say that this box's harness has no compact
   command (or no clear command). The two flags are mutually exclusive.
2. Send the entry's `input` through the input route, then wait on its `until`
   through the wait route. The wait counts from that input (`fromLastInput`)
   and is called again past the 60s bound, as `wait` is (`waitTerminal`).
   `--for DURATION` bounds the wait. When the time runs out, `send` prints
   `timeout POINT`, sends no TEXT, and exits 124, as `wait` does. Without
   `--for` there is no limit.
3. Type TEXT when it is given, as plain `send` does. **TEXT is typed and not
   submitted.** Enter is still `send-key DISCOBOX Enter`, so `send` means the
   same thing with or without the flag.

With either flag, TEXT is optional: `discobox send BOX --compact` only
compacts. Without a flag, `send` is unchanged and still requires TEXT.

`send` does not wait for a turn in progress to finish before it compacts. A
caller that is not sure the agent has finished waits with `--until finished`
first, as it would before any `send`.

The usual sequence becomes:

```
discobox wait BOX --until finished
discobox send BOX --compact 'next task' && discobox send-key BOX Enter
```

### 4. What the built-in harnesses declare

Each harness folder declares only what its image already publishes:

| Harness | `compact` | ends on | `clear` | ends on |
| --- | --- | --- | --- | --- |
| claude-code | `/compact` | `PostCompact` | `/clear` | `SessionStart` |
| codex | `/compact` | `PostCompact` | `/new` | `SessionStart`, if codex fires it for a new session (see Open) |
| opencode | `/compact` | `session.compaction.ended` | `/new` | `session.created` |
| omp | `/compact` | `session_compact` | `/new` | `session_start`, if omp fires it for `/new` (see Open) |
| pi | `/compact` | `session_compact` | `/new` | `session_start`, if pi fires it for `/new` (see Open) |
| copilot | none: its CLI publishes no end of compaction | | `/clear`, if `sessionStart` fires for it (see Open) | |
| shell | none | | none | |

**Copilot gets no `postCompact` hook from Discobox.** Its image publishes
every event its CLI offers, and the CLI offers no end of compaction. When the
CLI adds one, the image publishes it and the harness declares `compact` in the
same change. Until then, `send --compact` on Copilot is refused, and the error
names the harness.

## Alternatives rejected

**A table in the CLI keyed by harness ID.** This is the smallest diff. It is
also the table that ADR 26-11-04-204 rejected for `finished`, moved into the
client. Each new harness, including one a user registers from their own
image, would need a CLI release before `--compact` works on it. Every CLI
version would also hold its own copy of every harness's slash commands. The
image already declares its run and relaunch commands, and it is the one
artifact that knows its CLI's commands and the hooks it publishes.

**A server or agent route that runs the whole sequence** (`POST
.../execs/{id}/conversation`). A compaction can take minutes. A route that
holds until it ends breaks the 60s bound (ADR 0137 §3). A route that returns
early leaves the caller waiting anyway, on a condition it can't see. The
input and wait routes already compose this, and the CLI's `wait` already
handles the bound. The agent's part is only to report the declaration.

**Reading the declaration from the harness config** (`GET .../harnessConfigs`,
next to `runCommand`). The config shows the current bundle, but a box runs
the bundle it was pinned to (`harnessManifestDigest`). A declaration added
or changed after the box was made would make `send` wait on a hook that the
box's harness does not publish. It also says nothing about which harness a
`-t` terminal runs.

**Waiting `idle` for a harness with no end signal.** `--clear` would then
"work" on every harness, but whether it works depends on the agent being
quiet before the timer ends. A slow clear lets the next task land in the old
conversation, and nothing reports it. Refusing is clear to the user and
easy to fix: declare a signal once the harness has one.

**`--compact` submits TEXT too.** This matches the issue's "then sends the
prompt". But `send` would then press Enter for TEXT with the flag and not
without it, and ADR 26-11-04-204 §2 made "send never presses Enter" the rule
that a script can rely on. Submitting a message is still `send-key Enter`.
If that rule should change, it changes for every `send`, in an ADR of its own.

**A `discobox compact BOX` command.** It would be a second verb for what is
really "send the next task, after a fresh start". It also cannot carry the
next task in the same call, which is what makes a script hard to get wrong.

**`input` as a plain string the CLI types and then submits with Enter.** That
puts the CLI back in charge of how a harness submits. A pasted slash command
is a different thing from a typed one in a program that uses bracketed paste,
and only the harness author knows which one their CLI accepts.

## Open, for implementation

- **The end signal of each `/new`.** Run each built-in (codex, omp, pi,
  copilot) to check whether its new-session command publishes the session-start
  event in the table, and declare `clear` only where it does. A harness
  whose new-session command publishes nothing gets no `clear`.
- **A failed compaction.** Check what each harness publishes when a compaction
  fails (pi publishes `session_compact_failed`), and whether that belongs in
  `until`. If it does, `send` has to tell a failure from a success and must
  not type TEXT after a failure. Without `--for`, a failure that publishes
  nothing leaves `send` waiting.
- **Typed or pasted.** For each harness, check that its declared `input`, as
  the input route delivers it, runs the command and is not inserted as text.
- **sandbox.json versioning.** Check whether a new `ImageLayer` field needs
  the agent's declared sandbox.json versions to change, by the rule of
  ADR 26-11-24-519.

## Consequences

- `send --compact` and `--clear` work on any harness whose image declares
  them, including a user's own image, with no CLI change. A harness author
  documents the commands in `image.json`, next to `runCommand`.
- The harness contract and the `io.discobox.image.v1` label gain a field,
  which is additive. A bundle without it declares nothing, and on that bundle
  `send --compact` is refused.
- A box whose agent predates this reports no `conversation`, so the flags are
  refused there. The error says the box's harness or agent declares no such
  command.
- `SandboxExec` gains a field in the box's agent API and in the server API
  that relays it.
- `cli/DESIGN.md` and `harness/DESIGN.md` describe the declaration and the
  flags when the work lands. Each harness folder's `DESIGN.md` says what it
  declares, and the reason for anything left out.
