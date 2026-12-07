# 26-12-01-879 — `wait --until` refuses a hook the box's harness does not publish

- **Status**: Accepted with #1983
- **Date**: 2026-12-01
- **Amends**: [26-11-04-204](26-11-04-204-help-is-grouped-and-colored-and-a-terminal-is-driven-from-the-top-level.md)
  §3, whose rule "a word that is none of the keywords is a hook name" gains a
  check, and whose `hook:NAME` gains a second meaning. The rest of 26-11-04-204
  stands.
- **Relates to**: [0146](0146-a-hook-keeps-the-name-its-harness-used-and-gains-a-canonical-one.md),
  a hook's own and canonical names; [0137](0137-a-terminal-can-be-read-typed-into-and-waited-on-without-attaching.md),
  the wait route, which holds no harness's vocabulary.
- **Issue**: #1912

## Context

`discobox wait DISCOBOX --until WORD` takes any word that is not a keyword as
a hook name (ADR 26-11-04-204 §3; `parseWaitUntil`,
`cli/internal/cli/terminal_drive.go`), and the wait route matches it against
the hooks the terminal records (`FirstHarnessHookSince`,
`sandbox-agent/store/store.go`). Nothing on the way can say whether such a hook
will ever come. These two cases wait until `--for` runs out and exit 124:

- a word near no keyword and no hook, such as `notarealstate`. #1835 refuses
  a word close to a keyword, in the CLI, but cannot refuse this one;
- any hook at all on the `shell` harness, which wires none.

What each harness publishes is written down today, but only in its image's
wiring, in each harness's own format:

| Harness | Wiring |
| --- | --- |
| claude-code | `harness/claude-code/managed-settings.json`, one key per event |
| codex-cli | `harness/codex-cli/hooks.json`, one key per event |
| copilot | `harness/copilot/hooks.json`, one key per event |
| opencode | `PUBLISHED_EVENTS` in `harness/opencode/hook-plugin/server.js` |
| omp | `PUBLISHED_EVENTS` in `harness/omp/hook-extension.js` |
| pi | `PUBLISHED_FIELDS`' keys in `harness/pi/hook-extension.js` |
| shell | none |

The server never reads them. A harness reaches the server as its bundle's
`io.discobox.image.v1` label (`harness.ImageMetadata`, authored as
`image.json`), which `snapshotImageMetadata`
(`server/internal/resources/harnessconfigs/service.go`) copies onto the
harness config, as it does `imageEgressHosts`. The API's sandbox carries its
harness config.

Three facts make a strict check wrong:

1. **Anything in a box can publish a hook.** `discobox-hook-publish` is on
   every box's PATH (`sandbox-agent/features/core/link-agent.sh`), the shell
   harness's included. A person's script, or their own Claude Code settings,
   can publish an event the harness's wiring lacks, and a wait on it matches
   today.
2. **A terminal's program need not be the box's harness.** `claude` started by
   hand in a shell box, or in a second terminal, publishes Claude Code's
   hooks. The wait route is per terminal, and the server does not know what a
   terminal other than the primary runs.
3. **A wait matches a hook by its own or its canonical name** (ADR 0146 §4):
   `--until Stop` ends on codex's `Stop` and opencode's
   `session.execution.succeeded` alike.

## Decision

### 1. A harness declares the hooks it publishes, in its manifest

`harness.Image` gains `hooks`: the `provider` its image's wiring publishes as
(`discobox-hook-publish --provider`), and the `events` it publishes, by the
names it publishes them under:

```json
"harness": {
  "id": "codex",
  "hooks": {
    "provider": "codex-cli",
    "events": ["SessionStart", "SessionEnd", "PreToolUse", "..."]
  }
}
```

- **The provider is declared, not taken from the ID.** A hook is recorded,
  and its canonical name looked up, under the provider its wiring names, and
  that need not be the harness's ID: codex's ID is `codex` and its hooks
  publish as `codex-cli`.
- **Absent means undeclared, and is not checked**: a bundle from before this
  field, or one Discobox did not build (ADR 0086). An empty list means the
  harness publishes no hook, which is what the shell harness's `image.json`
  now says (`"hooks": {"events": []}`).
- **Layers merge as every list does** (ADR 0086): a layer's events join those
  beneath it and remove none, and a provider it names wins. A bundle that adds
  wiring on top of a harness adds the events that wiring publishes, and cannot
  take away what the wiring beneath it still publishes.
- **The list is the manifest's; the wiring is checked against it.** Each
  built-in harness's own test reads its wiring, with the parser that package
  already has for its format (the table above), and fails unless `image.json`
  declares the same provider and events. A new Claude Code event is then two
  edits in one folder, `managed-settings.json` and `image.json`, and the test
  says so when one is missed. This keeps 0146's rule that no Go code builds a
  harness's hook format.

### 2. The harness config snapshots it, with each event's canonical name

`snapshotImageMetadata` writes the events onto the harness config as
`hookEvents`, a list of `{name, canonicalName}`, `canonicalName` from
`harness.CanonicalHookEvent` under the declared provider, absent where Claude
Code has no word for the event (ADR 0146 §3). The API's `HarnessConfig` exposes it, read-only and
nullable: `null` is undeclared, `[]` is "publishes none". So does the harness
config a sandbox carries.

- The canonical name is computed when the snapshot is taken, as a hook's is
  when it is recorded. A built-in harness is re-snapshotted at startup when
  its declared list, canonical names included, differs from what it holds, as
  it already is when its secret declarations differ. A change to the
  canonical table therefore reaches the built-ins on the next start. A
  person's harness config takes it on its next refresh.
- A config that extends another inherits the list with its bundle
  (`InheritBundle`).
- The server checks nothing with it. The wait route keeps holding no
  harness's vocabulary (ADR 0137).

### 3. `wait --until` checks a bare word against the box's harness, and `hook:NAME` is not checked

- **A bare word that is no keyword** is a hook name, as before. It is now
  refused unless the box's harness declares an event by that name, its own or
  its canonical one. The error names the box's harness and lists the hooks it
  publishes (or says it publishes none), and says that `hook:NAME` waits on a
  hook published by something else in the box. `wait` exits as any refused
  command does, before waiting.
- **`hook:NAME` is never checked.** It stays what it was, the spelling for a
  hook named like a keyword, and is also the way to wait on a hook the
  harness's own wiring does not publish: a person's script, a program run by
  hand in a terminal.
- **The list checked is the box's harness's, whatever the terminal.** A
  harness's wiring is box-wide (a managed settings file, a system layer, an
  extension in the run user's home), so the same harness's program in any
  terminal publishes the same set. A different program in a terminal is the
  case `hook:NAME` is for.
- **An undeclared list is not checked**: a bare word is taken as a hook name,
  as today.
- The CLI reads the list from the sandbox's harness config, one `GetSandbox`
  call, made only when some `--until` is a bare hook word.
- `admin terminal wait --hook` is the raw interface, and is not checked.

`wait --help` says so: a `HOOK` is one the box's harness publishes, and
`hook:NAME` waits on any.

## Alternatives rejected

**A strict refusal of any hook outside the list, `hook:NAME` included.** It
breaks a wait on a hook a person publishes themselves, or on `claude` started
by hand in a shell box (Context, 1 and 2), and leaves no way to express either.

**A warning, and wait anyway.** A script reads no warning, and the wait it
warns about still runs until `--for` and exits 124: the outcome the issue is
about. A refusal with an escape hatch serves both a person and a script.

**The terminal's program's list rather than the box's harness's.** The server
knows what a non-primary terminal runs only as an argv it was given, not as a
harness, and a shell in a terminal can start anything later. The box's
harness is the one thing known about every box.

**A layer's list replaces the one beneath it.** It would let a bundle built
on a harness declare away events the harness's wiring still publishes, so a
wait on one would be refused as a typo. ADR 0086 has no unset for any list a
manifest carries, and the hook list is no different.

**The canonical name looked up by the harness's ID.** The ID is the
manifest's name for the harness, and the provider is what its wiring passes
`discobox-hook-publish`. They differ for codex, whose events would all lose
their canonical names, and a `--until Stop` would be refused on a harness
that publishes `Stop` under another name.

**The wiring generated from the list.** Three of the seven formats are code:
the opencode plugin and the omp and pi extensions publish chosen fields of
each event and filter some to the root session. A generator for them would be
a second implementation of each extension. A test that the two agree gives the
same guarantee for every format.

**The list read from the wiring by the bundle build.** It would put a parser
of each harness's format, JavaScript included, in the build. The test already
needs those parsers, and keeps them out of the product.

**The check in the wait route.** The route would need the harness's
vocabulary, which ADR 0137 keeps out of it. The sandbox agent does not know
which hooks a harness publishes, and the raw route stays the escape for any
caller. The CLI is where `--until`'s words are read.

**Canonical names computed by the CLI.** The CLI would carry the canonical
table and disagree with a server of another release. The server already
computes it for the hooks it records.

## Consequences

- `discobox wait shellbox --until Stop` and `wait box --until notarealstate`
  are refused at once, naming what the harness publishes, rather than waiting
  until `--for` runs out.
- A script that waits on a hook it publishes itself with a bare word is
  refused, and must write `hook:NAME`.
- A built-in harness whose wiring gains or loses an event, without
  `image.json` following, fails that harness's own package tests (`go test ./harness/...`).
- A box keeps the bundle it started on, and the check reads its harness
  config's current list. A harness refreshed onto a bundle with a different
  list checks a box still on the old one against the new list. `hook:NAME`
  covers the gap.
- `HarnessConfig` gains `hookEvents` and a `hook_events` column. A config
  snapshotted before it is `null` (undeclared, unchecked) until it is
  re-snapshotted; the built-ins are on the next start.
