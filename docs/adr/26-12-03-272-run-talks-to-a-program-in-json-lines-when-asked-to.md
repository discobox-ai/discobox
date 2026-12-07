# 26-12-03-272 — `run` talks to a program in JSON lines when asked to

- **Status**: Accepted with #2049
- **Date**: 2026-12-03
- **Issue**: [#2030](https://github.com/discobox-ai/discobox/issues/2030)
- **Relates to**:
  [26-09-24-630](26-09-24-630-a-discobox-delivers-the-source-of-the-discoboxes-it-creates.md)
  §4, `--from-json` (spelled so by
  [26-10-24-254](26-10-24-254-a-discobox-is-one-positional-and-flags-take-one-type-each.md)),
  which this leaves as it is;
  [0060](0060-provisioning-progress-is-a-recorded-phase-the-client-polls.md),
  the create's narration the progress events carry;
  [26-11-17-264](26-11-17-264-the-cli-serves-the-api-to-a-local-program.md),
  the API a desktop program drives beside this command.

## Context

Disco, a desktop program over `admin api serve`, creates boxes by running
`discobox run --from-json` with the request on stdin, so the CLI resolves and
delivers sources, draws the handle and binds secrets as it does for a person.
Three things a person at a terminal gets, a program does not (#2030):

1. **Questions.** Every question `run` asks goes through `pickOne`
   (`cli/internal/cli/picker.go`), which asks only when stdin and stderr are
   terminals and otherwise fails with its "ambiguous" text. The git
   credentials question (`sourcepull.go`) then fails naming
   `--git-credentials`; the harness question is refused outright under
   `--from-json`, even at a terminal (`askRunHarness`); a directory in no
   repository is copied without asking. A program has to answer every
   question up front with a flag, and a person using it never sees the
   choice — lending credentials to the pool for one pull, say.
2. **Progress.** The create's steps (`sandboxcreate.Step`) reach only the
   stderr status line. `--from-json` is silent on stdout until it prints the
   box, minutes later on a cold pool.
3. **Errors.** A failure is a sentence on stderr. A server's RFC 9457 problem
   is flattened to text, in `cli`'s `responseError` (`responses.go`) and
   again in `sandboxcreate`'s copy of it, and lost.

The issue also names `--project` being hidden and `--server local` not
matching an unregistered primary. Those are small and independent of the
protocol, so they are delivered on their own issues (#2046, #2047), not
here.

## Decision

### 1. A flag, `--machine`, on `run`

`discobox run --machine` turns the command into a conversation with the
program that started it: stdout carries JSON events, one object per line,
and stdin carries the program's answers. It works with the request given as
flags or with `--from-json`; with `--from-json`, stdin holds the request
first and the answers after it, read by one JSON decoder. It creates without
attaching, as `-d` does; `--raw` and the prompt `-` (which reads the prompt
from stdin) are refused beside it.

Stderr is unchanged and still human text: what a person would read, never
something to parse.

### 2. Events

Every line on stdout is one object with a `type`:

- `progress` — `{"type":"progress","message":"…"}`: a step of the wait, in
  the words the status line says it in (`sandboxcreate.Step`). A step
  repeated by the server's heartbeat is sent once, as the non-terminal status
  line writes it once.
- `note` — `{"type":"note","level":"info"|"warning","message":"…"}`: a line
  that stays — a declared source resolved, an inline secret stored, a
  warning — which the terminal run prints above its status line.
- `question` — `{"type":"question","id":"1","kind":"git-credentials",
  "prompt":"…","choices":[{"id":"lend","label":"…","detail":"…",
  "explanation":"…"}],"default":"…"}`: see §3.
- `result` — `{"type":"result","sandbox":{…}}`, the box as `--from-json`
  prints it today, and the last line of a run that succeeded.
- `error` — `{"type":"error","problem":{…}}`, the last line of a run that
  failed: an RFC 9457 problem document (§4).

Exactly one `result` or `error` is written, last, and the exit status is zero
only after a `result`; a run refused before it starts (a `--server` that names
nothing, a `client.yaml` it cannot read) still ends in its `error`. Every
string in an event is escaped as `--from-json`'s output is: a control or
bidirectional-override character a repository or a box wrote arrives as a
`\u` escape, which decodes to the same text. A consumer ignores a `type` it does not know, and a
field it does not know, so events can grow.

### 3. Questions and answers

In machine mode every question `run` would ask at a terminal is asked as an
event instead, whatever stdin and stderr are: the source when none was
named, the harness when the project has no default (now asked under
`--from-json` too, in this mode only), copying a directory in no
repository, and lending git credentials to the pool. Adding Include lines to
this machine's SSH config is not asked: it is left alone, as without a
terminal, and the line saying how to add them is a `note`.

- **`id`** names this occurrence, unique within the run; a run can ask the
  git credentials question once per remote. **`kind`** names the question
  and is stable: `source`, `harness`, `copy-directory`, `git-credentials`.
  A program decides how to draw a question from its kind and answers it by
  its id.
- **`choices`** are in the order a terminal lists them; each has an `id`,
  the `label` and `detail` the picker shows, and an `explanation` where the
  picker has one. **`default`** is the choice taken when nobody answers (it
  is absent where nobody answering fails, as it does today).
- A question whose prompt is still being worked out — the size of the
  directory being counted behind the copy question — is sent again, with the
  same `id`, as its prompt changes (at most once a second, and once when it
  is final). A program replaces the prompt it shows.
- **An answer** is one JSON object on stdin, `{"answer":"<id>",
  "choice":"<choice id>"}`, or `{"answer":"<id>","cancel":true}`, which is
  Esc at the picker. One question is open at a time. An answer to another
  id, a choice not offered, or a line that does not parse fails the run: it
  is the program's bug, and guessing would act on it.
- **No timeout.** The question waits for an answer, the process being
  stopped, or stdin closing. Closing stdin says nobody will answer: each
  question then does what it does without a terminal today — the copy is
  made, and the source, harness and git credentials questions fail with today's text naming the flag that answers
  them. A program that wants today's behaviour closes stdin after the
  request.
- **The flags stay the pre-answers.** `--git-credentials`, `-H`, SOURCE,
  `--no-source` and the rest answer a question before it is asked, and a
  question so answered is never sent.

Git's own prompts are not relayed: in machine mode git runs without a
terminal, as it does for any run without one, and lending reads the
credential from git's credential helper alone.

### 4. Errors are problem documents

The server's problem survives into the CLI's error: one `ResponseError`, in
`sandboxcreate` and used by `cli` too, returns a typed error keeping the problem's `type`, `title`, `status`, `detail` and
`instance`, and its text is what it prints today. The `error` event's
`problem` takes those from the first problem in the error's chain, with
`detail` the CLI's whole sentence — what a person would have read, the
server's detail inside it. An error the CLI raised itself has no `status`
or `type`, and a `title` saying what failed ("Question not answered",
"Canceled", "Source not delivered", "Run failed"). A run that fails after its
box was created — its source not delivered, the SSH config sync after it —
carries the box's ID as the extension member `sandbox`, so a program knows a
box exists, to retry delivery into or to show.

### 5. `run` first; other commands by the same protocol

The protocol lives in the CLI apart from `run` (`machine.go`), so `push` or
attach recovery can take `--machine` and speak it unchanged. They are not
given it here: nothing drives them yet. Revisit when a program does — Disco's
list (#1488) is where that will show.

## Consequences

- A desktop program offers the choice a terminal would, shows the create's
  steps as they happen, and places a failure by its status and kind.
- `--from-json` alone is unchanged: one object in, one box out, no
  questions, for the agents and skills that use it.
- Progress has no `fraction`: no step reports one in a form the CLI holds
  (`sandboxcreate.Step` is text). Revisit when the create's narration carries
  counts structurally — the provisioning step progress
  ([26-11-24-336](26-11-24-336-a-provisioning-step-reports-its-progress-and-the-agent-counts-what-the-box-receives.md))
  is where they would come from.
- A new question `run` asks needs a `kind`, or it cannot be asked in machine
  mode.

## Alternatives rejected

- **`--from-json` implies machine mode.** Its stdout is one JSON object today,
  and agents in discoboxes, taught by the in-box skills, parse exactly that.
  Changing what it writes breaks them; a flag of its own breaks nothing.
- **`-o json` (or a new `-o` value) as the switch.** `-o` is every command's
  output format, a persistent flag. Making one of its values mean "stdin
  carries answers" would make stdin's meaning hang off an output format, and
  every command that never asks would accept the value and do nothing with it.
- **Pre-answering by question id** (`"answers": {"git-credentials": "lend"}`
  in the request). The flags and request fields already pre-answer every
  question; a second spelling of each answer is two ways to say one thing
  that can disagree.
- **A timeout that takes the default.** A person with the dialog open would
  have the choice made for them while they read it, and the right length is
  the program's to know. A program that wants a bound closes stdin or stops
  the process.
- **Stable step ids on `progress`.** Most steps are the server's recorded
  phases, rendered as text (`sandboxcreate.Status`); ids would be invented
  for them and drift from the words. The message is what a UI shows.
- **Relaying git's own username and password prompts.** That would carry a
  credential through the program's stdin and stdout. Lending already goes
  through the credential helper, and the copy-locally choice needs no
  credential from the program.
