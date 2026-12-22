# access review notes

- The CLI never carries, prints or asks for a credential's value, and no
  protocol call it makes returns one. A command that would — a `get`, a
  wrapper that injects a value, a request for one raw — is a new protocol
  decision, not a flag. A raw value handed over (ADR 26-10-27-840, 26-12-09-907)
  is the sandbox agent's to deliver; the CLI only says one is held (`list`, and a
  granted `request`/`wait`, which says how it was handed over) and where its
  file is (`env`), never what it is.
- A request's name, variable, and that it names a route or host are checked
  before anything is sent, and a refusal names the flag (and the JSON key)
  that fixes it. A route itself is the service's to read: no parser here,
  neither imported (the module depends only on `agentcreds`) nor copied; the
  service's `invalid` naming the route is printed whole.
- `list --routes` shows every list a grant is held to. Dropping or merging
  one would tell the agent it may do what the egress refuses. An absent
  `routeLists` prints as not reported, never as no routes.
- `agentcreds` is standard library only through everything it imports, not
  only in its own files: `cd access && go list -deps ./...` lists no module
  outside the standard library and this repository. A root package it
  imports that gains a third-party dependency puts that in this module too.
  `hostscope` did (`golang.org/x/net/idna`, #2491), so the port reading
  `agentcreds` needs lives in `hostport` instead.
- `routeSyntax` is a copy of `secretroute.Syntax`; change both together
  (cli's `command_conventions_test.go` fails when they differ).
- A skill asks for routes as narrow as its task, not bare hosts: a host is
  exact, and `*.h` (or `*`) is a widening someone has to read and approve.
- Change `skills/discobox-access/SKILL.md` and the help in the same commit as
  the flag or field they describe.
- Every request example in a skill — this module's, `.agents/skills`' and
  the discobox-ai/skills repository's alike — passes this CLI's own validation: run it against a stub or read it
  against `runRequest`. A delegation names no `--env-var` (`"envVar"`), and
  two skills shipped an example that refused itself, so a lead following them
  could never hold a delegation.
- A policy document is carried as the file holds it and never resolved here
  (ADR 26-11-02-022 §2): the service resolves it, so what is stored and what
  a person is shown come from one parse. The checks here — size, one object,
  no repeated key — are for the agent's sake, not the boundary.
- A `--policy-arg` belongs to the `--policy` or `--delegate-policy` before it,
  which only holds because the flag package calls `Set` in command-line
  order: keep every policy flag on the one shared `policyScopes`.
