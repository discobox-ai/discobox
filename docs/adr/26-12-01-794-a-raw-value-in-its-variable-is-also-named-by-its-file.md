# 26-12-01-794 — A raw value in its variable is also named by its file

- **Status**: Accepted with #1982
- **Date**: 2026-12-01
- **Amends**:
  [26-10-27-840](26-10-27-840-a-binding-may-hand-over-the-raw-value-held-in-memory-and-watched-for-at-the-proxy.md)
  §3 (`discobox-access env` omits `env` names: it now names their file).

## Context

A person may hand a sandbox a credential's value itself (26-10-27-840). With
`env` delivery the sandbox agent reads the value from
`/run/discobox/raw-secrets/<VAR>` when it starts an exec or terminal and puts
it in that process's environment alone (`sandbox-agent/execs/manager.go`,
`rawEnv`). With `file` delivery the variable holds the file's path.

An agent asks for a credential from inside a harness that is already
running. Its tool calls are the harness's children and inherit the harness's
launch environment, however late they start. For a sentinel, and for a raw
value in a file, `eval "$(discobox-access env)"` brings a grant in. For a raw
value in its variable, nothing does: `env` leaves the name out, as §3
requires, so that no channel hands a process the value. Nothing the agent
can read names the file, although it exists for every raw binding, whatever
its delivery, 0400 and owned by the sandbox user.

So the session that asked for the value, and that a person decided to give
it to, cannot use it without a harness restart or a second grant in a file
(#1911). The grant message, `env`'s help and the skill also tell it the
value is "in VAR for every command you start from now on", which an agent
reads as its next tool call.

## Decision

### 1. `env` names an `env`-delivered value's file in `<VAR>_FILE`

The protocol's environment read (`credentialBroker.Environment`) answers,
for each raw binding delivered in its variable, `<VAR>_FILE` set to
`sandboxconfig.RawSecretPath(VAR)`, the file the sandbox agent keeps the
value in. `discobox-access env` prints it as an export like any other
variable. The value itself is still never printed, and `VAR` is still left
out: what it holds in a new exec is the value, and the read never says that.

`_FILE` is the convention programs already read a secret's path from
(Docker secrets, and the images that take `POSTGRES_PASSWORD_FILE` and the
like), so a program that knows it can be pointed at the file as it is. The
suffix is defined once, in the protocol package (`agentcreds.RawFileVar`),
for the pool, which answers with it, and the CLI, which names it.

### 2. It never shadows a variable a binding delivers

`<VAR>_FILE` is a name the read makes up, so it gives way: if a binding
delivers a credential in a variable of that name (a sentinel, or a raw value
in a file), the read answers that binding's value and leaves the file name
out. What a binding delivers is always what its variable holds.

### 3. The text says what reaches whom

- A granted request delivered raw in its variable says that the value is in
  `VAR` in a new discobox exec or terminal only, never in a running harness
  or the commands it runs, and that in this session
  `eval "$(discobox-access env)"` puts its file's path in `VAR_FILE`; when
  `env` names no file for it, it says to have the person restart the
  harness or bind it in a file instead, which no request can ask for (a
  justification can say why).
- A granted request delivered raw in a file, or as a sentinel, says its
  variable is set in a new exec or terminal, and that a running harness
  takes it up with `env`.
- `list` names `VAR_FILE` beside such a credential. The pool decides it, from
  the record `env` is answered from, and returns it on the credential
  (`fileVar`, in `list` and a granted request's status), so what `list` and
  a grant say is what `env` sets; the CLI does not work it out again.
- A person's `discobox secret bind --raw env` on a discobox says the value
  is in `VAR` for processes started from then on, and that one already
  running, a harness included, reads it from the file `env` names in
  `VAR_FILE`.
- `env`'s help and the `discobox-access` skill say the same.

### 4. Nothing else changes

An exec or terminal the sandbox agent starts gets the value in `VAR` as
before, and not `VAR_FILE`: it has the value already. The file, its mode,
its directory and when it is written are 26-10-27-840 §3's. A value rotated
or revoked reaches the file as before, so a reader of the file sees the
current one, which a process holding it in `VAR` does not.

## Alternatives rejected

- **Default to `file` delivery mid-session, or warn the approver** (#1911's
  2b). Every sandbox an agent asks from has a running harness, so it would be
  the default always, and an approver who still picks `env` leaves the
  session that asked with nothing usable. A warning moves the problem to the
  person; it fixes nothing for the agent.
- **Print the value in `VAR`.** The read is a protocol call any process in
  the sandbox can make, and §3's rule that no channel hands a process the
  value is what keeps it out of shell history, logs and transcripts. The
  file is already readable to the same user; its path discloses nothing new.
- **Print the file's path in `VAR` itself.** `VAR` would then hold the value
  in a new exec and a path in the agent's shell: a program reading it could
  not tell which, and would send the path as the credential.
- **Put the value into the running harness.** A process's environment is its
  own; nothing outside it can change it.
- **A new verb that prints the path** (`discobox-access path VAR`). It is one
  more command to learn, for what `env` is already the answer to: how a
  shell started before a grant takes it up.

## Consequences

An agent given a raw value in its variable mid-session can read it from the
file named in `VAR_FILE`, or hand that path to a program that takes one,
without a harness restart or a second grant. A variable named `<VAR>_FILE`
appears in its shell that a new exec does not have. A binding whose variable
is itself `<VAR>_FILE` keeps it, and the file of `VAR`'s value is then not
named by `env` (the agent can still find it under `/run/discobox/raw-secrets`).
