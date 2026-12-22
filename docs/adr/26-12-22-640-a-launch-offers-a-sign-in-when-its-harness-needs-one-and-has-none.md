# 26-12-22-640 — A launch offers a sign-in when its harness needs one and has none

- **Status**: Proposed. Would narrow
  [26-11-02-152](26-11-02-152-a-harness-is-set-up-in-the-box-it-runs-in-and-configure-is-removed.md)
  §4, which removed the console's notice for a harness with no credential
  bound. §1 of that ADR, which lets every registered harness run without a
  login, stands.
- **Date**: 2026-12-22
- **Issue**: [#2804](https://github.com/discobox-ai/discobox/issues/2804)
- **Relates to**:
  [26-12-15-359](26-12-15-359-a-client-signs-in-to-a-harness-from-its-bundles-declaration.md),
  whose client sign-in this ADR offers;
  [26-12-18-506](26-12-18-506-save-back-is-removed-and-what-it-saved-stays-with-its-config.md)
  §1, whose rule that nothing reads a harness's files out of a box §5 keeps;
  and
  [26-12-01-953](26-12-01-953-a-model-responses-tokens-are-recorded-on-its-proxy-audit-row-and-a-boxs-totals-are-summed-from-them.md),
  whose per-box token reports §5 reads.

## Context

A box on a harness with no login starts the harness signed out. ADR
26-11-02-152 §4 removed the console's notice about it, because a person was
meant to sign in inside the box and save that login for every other box. ADR
26-12-18-506 removed saving. A login made inside a box now stays in that box,
so a person who doesn't know about `discobox admin harness login` signs in
again in every new box.

Today, at `ce17938f8`:

- No client checks for a login before it creates a box. `discobox run`
  (`cli/internal/cli/run.go`) and the console (`create` in
  `cli/internal/cli/tui.go`) both go straight to the create.
- `claude-code`, `codex`, and `copilot` declare `required` secrets in
  `image.json`. `omp`, `pi`, and `opencode` declare only `providers`. `omp`
  and `pi` can't work without a login, and `opencode` can, on its free model.
  Nothing in the three declarations says so. `shell` declares neither.
- `HarnessConfig.boundSecrets` counts every use binding on the config. It
  includes expired bindings and bindings at unrelated variables, and leaves
  out the project's bindings (`withBoundSecrets` in
  `server/internal/store/harness_configs.go`).
- `ResolveBindings` (`server/internal/store/effective_bindings.go`) already
  works out which bindings apply to a box, or to a harness config and its
  project.
- API clients refuse a response that holds a field they don't know. Adding a
  field to `HarnessConfig` breaks every older CLI on every route that returns
  one (`server/REVIEW.md`).
- A box response already has `warnings`. The CLI prints them, and the console
  shows them on the box's row.
- Only a person who is a project admin can sign a harness config in. A box
  can't, and a box may not read the project or its harness configs
  (`server/internal/auth/authorizers.go`).

The issue's sponsor settled four questions: "launch anyway" is not
remembered, a new declaration field is set only on `opencode` and `shell`,
the offer is the default answer on Enter, and the design needs an ADR.

## Decision

### 1. A harness needs a sign-in unless its bundle says otherwise

`harness` in `image.json` gains `signInOptional`, a boolean. `opencode` and
`shell` set it to `true`. No other built-in sets it. The server snapshots it
onto the harness config with the bundle's other fields, and a config that
extends another takes its parent's value. The field is not added to the
`HarnessConfig` response, for the reason in Context.

A harness that doesn't set it needs a sign-in as follows:

- If the bundle declares `required` secrets, every one of them is needed.
  Secrets that share a `oneOfGroup` are one need, which any of them meets.
- Otherwise, if the bundle declares `providers`, it needs a credential for at
  least one of them, whichever it is.
- A bundle that declares neither needs no sign-in, because there is nothing to
  sign in to. This covers a third-party bundle written before the field.

### 2. The server decides whether the need is met

A need is met when a credential is delivered at one of its variables. A
numbered variable, such as `NAME_2`, counts only for a provider that declares
`multipleAccounts`, because no other harness reads one. The credential can come
from:

- a live binding that applies to the box, as `ResolveBindings` resolves them.
  The binding can be on the box, its harness config, a harness config attached
  to it, or the project, and it can be a client sign-in; or
- a value the box's own environment sets at that variable.

One server function makes this decision for every use below. No client
repeats the rule, and nothing uses `boundSecrets` for it.

The decision is about whether a credential is there, not whether the provider
accepts it. A login that a provider refuses keeps the notice it has today.

### 3. Clients read the state from a route of its own

`GET /api/projects/{projectId}/harness-sign-in-states` returns, for each
harness config:

- its state: `signedIn`, `signedOut`, or `notNeeded`;
- whether a client sign-in can meet an unmet need, which takes a provider that
  has a fixed destination and delivers one of the needed variables;
- the variables that would meet each unmet need; and
- whether the caller may sign it in, by the same check the sign-in route
  makes.

A client that is about to create a box names the harness and lists the
variables the request itself will set, from `--bind`, `--secret`, and `--env`.
It sends names and never values. The server counts those variables as
delivered.

Whoever may list the project's harness configs may read the route, a workload
identity included. A box may not. The harness listings read it too: `discobox
admin harness ls`, the console's harnesses screen, the create card, and the
harness picker in `discobox run`.

A client that gets no answer, because the server is older, the caller is a
box, or the request fails, makes no offer and creates the box as it does
today.

### 4. The offer comes before the create, and never blocks it

`discobox run` and the console's create card make the offer. When the state is
`signedOut` and a person can answer, the client asks before it creates
anything:

- **Sign in** is selected, so Enter takes it. It runs the same flow as
  `discobox admin harness login`, with the provider picker when there are
  several, and then reads the state again. The launch continues once every need
  is met. A sign-in that fails, is abandoned, or leaves another need unmet
  returns to this question.
- **Launch anyway** creates the box signed out. The answer is not remembered,
  so the next launch asks again.
- **Cancel** creates nothing.

A person who may not sign the config in is not offered the sign-in. The
question says to ask a project admin, and **Launch anyway** is selected.

Some harnesses need a credential that no client sign-in can provide. An example
is a third-party bundle that declares `required` secrets and no `providers`.
The question then names the variables and the command that binds a secret to
them, `discobox secret bind`. It has no **Sign in** choice, and **Launch
anyway** is selected.

The console asks in a dialog. `discobox run` asks wherever it asks its other
questions: in the console window when it opens one, and on the terminal when
it doesn't, as with `--raw` or with `-d` typed at a terminal.

A launch with nobody to ask is never held up. That covers a script, a request
read from standard input with `--from-json`, and any launch from inside a box.
The box is created, and the answer to the create carries the warning in §5.
The server adds that warning, so a box that can't read the project still gets
it.

`discobox run --machine` doesn't ask either, although the program driving it
can answer questions. A sign-in needs a person at a browser or a key prompt,
and the `--machine` protocol has no step for one. The program gets the same
warning. A program that wants to make the offer, such as Disco Desktop, reads
the route in §3 and runs its own sign-in before it starts the run.

Every other way to put a box on a harness warns and doesn't ask:

- `discobox admin box create` creates a box without attaching to it, and asks
  no other question about the harness. `discobox create` is another name for
  `discobox run`, so it makes the offer.
- A harness change, from `discobox admin box update --harness` or the console's
  settings, applies to a stopped box and leaves it stopped. The harness row in
  the console's settings marks a harness that is signed out.
- `discobox admin box import` and `discobox admin box transfer` create a box
  from an existing one.

The answer to each of these requests carries the warning in §5, judged for the
harness the box will run.

### 5. A box whose harness has no login carries a warning

The server adds a warning to a box when all of these are true:

- its harness needs a sign-in, and §2 finds a need unmet;
- the box is running, or this is the answer to the request that created or
  imported it or changed its harness; and
- the server has not seen the harness work, as described below.

The warning is worked out on each read. It uses the existing `warnings` field,
so no response schema changes. It describes the present and makes no claim
about how the harness started. It says three things:

1. Discobox delivers no login to this harness, and a login made inside the box
   stays in the box.
2. A project admin can sign in for every box on the harness by running
   `discobox admin harness login HARNESS` outside any box. For a harness that
   no client sign-in can serve, the warning names `discobox secret bind`
   and the variables instead.
3. A box that is already running uses the login after its harness is launched
   again.

The same words serve every reader, admin or not.

**When a credential is bound, the warning goes away at once.** The running
harness stays signed out until its next launch. The warning tells the person so
beforehand, and `discobox admin harness login` says so again when it finishes.

**When the harness is seen to work, the warning goes away.** The pool's proxy
reports the tokens of each box's model responses. A response with tokens means
that a provider accepted a request, so the person has most likely signed in
inside the box. The server keeps a mark on the box's row for it:

- The mark is set when a report shows tokens from a response received while the
  box is on its current harness.
- The mark is cleared when the box's harness changes. It is also cleared when
  the box loses its harness's credential because someone signed out or removed
  the binding.

The box's stored total (`Sandbox.ModelUsage`) can't replace the mark. It covers
the box's whole life and doesn't say which harness spent the tokens.

Two gaps are accepted:

- **A binding that expires does not clear the mark.** A box that worked until
  then gets no warning. Its harness reports the failure itself, as today.
- **Tokens are not counted for every provider.** `copilot` declares no usage
  route, `omp` and `pi` declare them for some providers only, and Claude Code
  is counted only at Anthropic's own API. A box that uses an uncounted provider
  through a login made inside it, or through a cloud provider's variables,
  keeps the warning for as long as it runs. The warning's first statement is
  true in that box, but its advice may not be useful there.

## Alternatives rejected

- **A field on `HarnessConfig` for the state.** The listings would need no
  second request. It would also stop every older CLI from reading any harness
  config, and it can't account for the variables one launch sets.
- **Let the client work out the state.** The client would repeat the server's
  rules for groups, expiry, levels, and numbered accounts, and Disco Desktop
  would repeat them again.
- **Have the create refuse with "not signed in", and retry after the
  answer.** The server would judge the exact request. The refusal would arrive
  after the client has prepared and stored the source, and a create that can
  refuse for a missing login is close to the gate ADR 26-11-02-152 removed.
- **A field that marks the harnesses that do need a sign-in.** A bundle author
  who forgot it would get no offer and no sign of why. With `signInOptional`,
  forgetting it shows an offer that the author sees on the first launch.
- **Remember "launch anyway".** The answer would need a place to live, a scope
  (person, project, or machine), and a way to undo it. Someone who chose it
  once would also stop learning about the sign-in that would save them the
  repeated logins.
- **Have the agent report a login made inside the box.** It would clear the
  warning for every harness. It needs detection code for each CLI, and it
  reads the login files that ADR 26-12-18-506 §1 stopped reading.
- **Let a person dismiss the warning in each box.** Someone on an uncounted
  provider would dismiss it again in every new box. The setting in Deferred
  would remove it for all of them at once.
- **Show no lasting warning for a harness whose tokens are not counted.** It
  would spare a person who signed in inside a Copilot box. It would also hide
  the state from everyone who opens a signed-out Copilot box that a script or
  another box created, since only the creator saw the answer to the create.
- **Keep the warning until the harness launches again after a sign-in.** It
  would match what the running harness shows. The server would have to compare
  each harness launch with each binding change, for a step the warning already
  names.

## Deferred

- **Turning the offer and the warning off for one harness config.** A person
  can give a harness a credential that its bundle doesn't declare, such as
  Claude Code through a cloud provider's own variables. The server can't see
  that as a sign-in, so every launch asks and every running box keeps the
  warning. The warning also stays in a box signed in from the inside to an
  uncounted provider. Revisit when someone reports either one. The likely
  answer is a setting on the harness config, not a remembered answer.

## Open for implementation

- The exact wording of the question and the warning.
- How the server tells a response received before a harness change from one
  received after it. A pool can drop old counts, or count older traffic again,
  when the harness's usage routes change, so a rise in the total is not enough.
- How a listing of many boxes resolves their bindings without a query for
  each box.
- How the console learns that a warning cleared when a binding changes and the
  box itself does not.

## Consequences

- A new user is asked to sign in at the first launch, and every later box on
  that harness starts signed in.
- A person who signs in inside each box on purpose answers one more question
  at every launch. On Copilot and other uncounted providers, each of those
  boxes also shows the warning for as long as it runs.
- The box's row gains a column for the mark in §5.
- Every launch by a person makes one more request before the create.
- A bundle that works without a login, and declares providers or required
  secrets, has to set `signInOptional`. Until it does, its launches show the
  offer, and still go ahead.
- A harness config still on a bundle from before the field is judged without
  it. An `opencode` config shows the offer until the server's seeding or a
  refresh takes up the new bundle.
- `docs/public/getting-started.md` still tells people to save a box's login
  with **H**, which no longer exists. The implementation replaces that section
  with the offer.
