# 26-12-01-209 — A harness reads its prompt from a file the agent writes

- **Status**: Accepted
- **Supersedes in part**: [0086](0086-a-harness-image-extends-the-base-and-its-manifest-is-override-only.md)
  §3's `'<prompt>'` argument and §4's mechanism: the prompt still reaches the
  harness on every launch, but through a file named in the environment, never
  on the typed command line
- **Amended by**: [26-12-12-338](26-12-12-338-a-terminal-comes-back-through-rexs-restore-and-resume-covers-a-harness-that-reports-nothing.md):
  the runtime types the runner and hands it the harness's command in its
  environment.
- **Date**: 2026-12-01
- Accepted by the owner by merging #1916, 2026-12-02
- Amended before anything shipped against it (§2, a terminal takes a prompt
  and no arguments): the owner's decision on #1837, 2026-12-07
- **Issue**: [#1837](https://github.com/discobox-ai/discobox/issues/1837)
- **Relates to**: [0086](0086-a-harness-image-extends-the-base-and-its-manifest-is-override-only.md)
  §§3–4 (the harness-run convention), [0027](0027-harness-terminals-run-as-a-shells-typed-in-job.md)
  (a harness command is typed), #1076 (the exec shim reads its environment
  from its runtime record), #1802 (a primary that never starts still shows
  `running`).

## Context

A box's prompt reaches its harness as command-line arguments, twice over.

1. The terminal service appends the prompt's words to the harness command
   (`sandbox-agent/terminal/service.go`, `Service.Create`: `command =
   append(command, req.Args...)`), and that whole command becomes the
   primary's `StartupCommand`.
2. The exec shim is started with the startup command on its own argv, as one
   base64'd JSON argument (`sandbox-agent/execs/shimargs.go`,
   `--startup-command`). The shim then types it into the login shell
   (`execs/shim.go`, `writeStartupCommand`, through `QuoteShellCommand`), and
   the shell runs `discobox-harness-run '<prompt>'`.
3. Each of the six built-in wrappers (`harness/*/launch.sh`) joins the words
   back into one string and passes it to its CLI as one argument: a
   positional for `claude` and `codex`, `--interactive=` for `copilot`,
   `--prompt=` for `opencode`, and after `--` for `omp` and `pi`.

Linux caps one argument at 128 KiB (`MAX_ARG_STRLEN`). Step 2 inflates the
prompt by 4/3, so a prompt of about 99 KB is refused by the shim's `execve`
with `E2BIG`. The shim never runs, its socket never appears, and the start
fails as a `dial … no such file or directory` that only `discobox admin
audit execs` shows. Even with step 2 fixed, steps 1 and 3 hand the CLI the
prompt as one argument, so 128 KiB stays a hard ceiling. Nothing upstream
limits a prompt (`api/openapi/server.yaml` has no `maxLength` on `prompt`),
and pasting a design document, a log or a review into a prompt gets to that
size.

The owner chose (on #1837, 2026-12-01) to deliver a prompt of any size
through a file or stdin in the box, with each built-in harness reading it
from there, instead of refusing a prompt over the limit at create.

## Decision

### 1. The agent writes the prompt to a file, and the environment names it

Before every launch of the primary terminal (the first launch and every
relaunch, as [0086](0086-a-harness-image-extends-the-base-and-its-manifest-is-override-only.md)
§4 requires), the sandbox agent writes the box's prompt to a file and sets
`DISCOBOX_PROMPT_FILE` to that file's absolute path in the primary's
environment.

- **The file is the prompt, exactly.** The prompt's words are joined with
  single spaces, once, in the agent. That join is what each wrapper does
  today, and it moves out of all six. No trailing newline is added.
- **It is the run user's alone.** The file is owned by the account the
  primary runs as, with mode `0600`. A prompt stops being readable to every
  user in the box through `/proc/<pid>/cmdline`, the same reason the
  environment left the shim's argv in #1076.
- **No prompt means no variable.** A box created without a prompt gets
  neither the file nor `DISCOBOX_PROMPT_FILE`. An empty file is never
  written.
- **The path belongs to the agent.** Wrappers read the variable and never a
  fixed path. The exact location (on Linux, under `/run/discobox`, which is
  tmpfs and rewritten at every launch) is left to implementation, as is its
  form on a non-Linux sandbox.

`DISCOBOX_WAKE` already uses an environment variable for the same reason
(`terminal/service.go`, `WakeEnv`): a program that doesn't know about the
variable ignores it, where an extra argument would change what it does.

### 2. The typed command carries no prompt

The runtime types `discobox-harness-run`, or `discobox-harness-run --resume`
for a relaunch, with nothing after it. A `runCommand` or `relaunchCommand`
override is typed as declared, also with nothing appended. This replaces the
`discobox-harness-run [--resume] '<prompt>'` form of 0086 §3.

0086 §4 kept the prompt on the typed line so that a person landing at a
failed launch could see what the box was asked to do and press Enter to try
again. The variable keeps both. The login shell has `DISCOBOX_PROMPT_FILE`
in its environment, so running `discobox-harness-run` again picks up the
prompt without anyone retyping it, and `cat "$DISCOBOX_PROMPT_FILE"` shows
it. Typing a prompt of a hundred kilobytes would also have flooded the
scrollback and the exec's input log. The prompt is still recorded on the
sandbox, server-side.

**A terminal takes a prompt, and no arguments.** A terminal created through
the exec API in harness mode took `args`, appended to its typed command, and
every wrapper joined them into its prompt. That field is replaced by
`prompt`, a string, which the agent writes to that terminal's own file and
names in the same variable, as §1 does for the primary. This is a breaking
change to the API and to `discobox admin terminal create`, whose `--arg`
becomes `--prompt`. A command that needs arguments runs as a plain exec, not
as a terminal. A wrapper therefore receives nothing but `--resume`, and
ignores any other argument.

### 3. A wrapper hands its CLI the prompt verbatim when it fits, and by file when it doesn't

The prompt a person wrote should arrive as their first message, word for
word, which is what happens today. A file reference changes what the model
sees and costs it a tool call, so it is used only when an argument can't
carry the prompt.

- **One limit, defined once.** The core feature ships
  `discobox-harness-prompt` next to the `discobox-harness-run` stub
  (`sandbox-agent/features/core/provision.yaml`). It reads
  `$DISCOBOX_PROMPT_FILE`.
  - If the prompt fits in one argument, it prints the prompt.
  - If it doesn't, it prints nothing and exits with a distinct status.

  The limit is 100,000 bytes. That leaves room under `MAX_ARG_STRLEN`
  (131,072) for a flag prefix such as `--interactive=`, and no wrapper
  restates it.
- **Under the limit**, each wrapper passes the prompt as it does today, in
  its CLI's form (§Context, step 3). A prompt that begins with `-` must
  still reach the CLI as a prompt and not as a flag. Where a CLI's current
  form doesn't guarantee that (`claude`, `codex`), that is #1802's fix, made
  on the same wrapper.
- **Over the limit**, the wrapper's first message is a short pointer that
  names the file and asks the agent to read the whole file and treat its
  contents as the task. The text is defined once, in
  `discobox-harness-prompt`, so all six harnesses say the same thing. Every
  built-in harness is a coding agent with a file-reading tool that pages
  through a large file, so the pointer works on all of them without
  per-CLI support.
- **A native file mechanism may replace the pointer for one harness**, but
  only where implementation shows it puts the file's whole contents into
  the first message without truncating it at 200 KB. `pi` and `omp` read a
  leading `@path` as a file to attach, and Claude Code expands `@path`
  mentions; neither has been checked for that size. Which harnesses use
  their native mechanism is **open**, settled per harness in its `DESIGN.md`
  with a test.
- **A resume ignores the prompt**, as now: a wrapper continuing a session
  reads the file only when it falls back to a fresh start (Claude Code's
  `has_conversation` check, for example).

### 4. The shim's argv stops carrying commands

The shim reads `Command` and `StartupCommand` from its owner-only runtime
record, as it already does its environment (#1076), instead of from
`--command` and `--startup-command`. With §2 a startup command is small, but
`discobox exec` takes a caller's command of any size, and a command too long
for the shim's own `execve` fails the same unexplained way. Moving the
commands off the argv removes that failure for every exec. It also keeps a
command line, which can hold whatever a caller typed, out of the process
table.

### 5. No prompt-specific size limit

The API adds no `maxLength` to `prompt`, and the CLI adds no check. Whether
to add a generous cap, well above any model's context, to bound the size of
the sandbox record and the box's config document is **open**. If one is
added, it is a request-size rule, not a harness limit.

### 6. Not decided here

A primary that fails to start still shows the box as `running`, with an
empty ERROR, and `wait` and `capture` answer 409. That is #1802's (and
#1711's) fix, and it covers this failure too. This ADR removes the cause of
this particular failure. It does not change how start failures are
surfaced.

## Alternatives rejected

- **Refuse a prompt over the limit at create** (`maxLength` on `prompt`,
  with a clear error from `run` and `--from-json`). It is simpler, but it
  caps what a person can paste in, and the owner chose delivery at any size
  instead.
- **Stdin.** The harness's stdin is the terminal, and every built-in CLI is
  an interactive TUI that needs it. Piping a prompt in replaces the
  terminal or switches the CLI to its non-interactive mode (Claude Code's
  `-p`, `codex exec`), which is a different product.
- **Paste the prompt into the TUI once it is ready**, as bracketed paste
  through the PTY. This depends on knowing when each CLI is ready to take
  input, on each CLI's handling of a very large paste, and on not racing a
  person typing at the same time. Six timing-sensitive integrations would
  replace six argument forms.
- **Always use the pointer, never inline.** One path is simpler, but every
  prompt would then reach the model as an indirection and a tool call. Over
  99% of prompts fit, and today they arrive verbatim.
- **Keep typing the prompt when it fits, and add the file only above the
  limit.** This keeps a wrapper outside the built-ins working unchanged
  below the limit. The cost is two delivery channels for the same thing,
  where every wrapper must know which one is in use. A harness outside the
  built-ins switches to `DISCOBOX_PROMPT_FILE` once (see Consequences).
- **Hand a terminal create request's `args` to the CLI as they are.** Once
  wrappers stopped joining them into a prompt, this kept the field meaningful,
  but what an argument means differs per CLI (opencode's positional is a
  project directory), and a terminal is for running a harness on a prompt.
  The owner chose (on #1837) to drop `args` for `prompt`; arguments belong to
  a plain exec.
- **Split the prompt across several arguments.** Every CLI takes its prompt
  as a single argument, and the total of argv and the environment is
  capped too (`ARG_MAX`).
- **Put the prompt in an environment variable.** An environment string is
  under the same 128 KiB cap as an argument.

## Consequences

- A prompt of any size reaches the harness. One over 100,000 bytes arrives
  as a pointer to its file, unless that harness's native mechanism is
  adopted under §3.
- **The harness-run convention changes, and that breaks it for harnesses
  outside the built-ins.** A wrapper written to 0086 §3 receives no
  arguments and starts without a prompt. The fix is to read
  `$DISCOBOX_PROMPT_FILE`, or to call `discobox-harness-prompt`. The six
  built-in wrappers, the stub in `sandbox-agent/features/core/harness-run`
  and the test images (`test/harness-stub`, `test/ux-smoke`,
  `test/performance/terminal-latency`) change with the runtime. The
  `add-harness` skill, `harness/DESIGN.md` and the `RunCommand` comment in
  `harness/driver.go` must say the new form. Harness and platform bundles
  come from the same server release, so a built-in wrapper and the agent
  that writes its file always match.
- The word join leaves the six wrappers, along with the comment in
  `harness/driver.go` that explains why it is there.
- Each harness's `check-launcher.sh` and driver tests gain two cases: a
  prompt under the limit arrives verbatim, and a prompt of about 200 KB
  starts the CLI, with the pointer or the native mechanism in its first
  message.
- `sandbox-agent/execs/shimargs.go` loses `--command` and
  `--startup-command`. The runtime record gains both fields.
