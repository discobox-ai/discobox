---
name: add-harness
description: Add a new built-in coding harness (a terminal agent CLI such as Claude Code, Codex, OpenCode or GitHub Copilot) to Discobox — probe the real CLI, decide credential delivery, hooks and trust, write its harness/<dir> declaration (harness.json), vendor adapter (adapter.ts), assets and DESIGN.md, add it to the inventory and hook-event table, test it end to end on the nested dev server, and fold what it taught back into this skill. Use when the user asks to add, support, or package another agent CLI as a harness, or to change how an existing harness's declaration, adapter, launcher or save-back export works.
allowed-tools: Bash, Read, Glob, Grep, Edit, Write, Agent, AskUserQuestion, Skill
metadata:
  argument-hint: "<cli name or npm package>"
---

# Add a Harness

A built-in harness is one declaration and one vendor adapter
([ADR 26-11-06-596](../../../docs/adr/26-11-06-596-built-in-harnesses-have-one-declaration-and-one-vendor-adapter.md),
[`harness/DESIGN.md`](../../../harness/DESIGN.md#built-in-harness-shape)):
`harness/<dir>/harness.json` says what it is, how it installs and launches,
its environment, settings, local state, credentials, hooks and capture, and
`adapter.ts` implements the capabilities those choices select. Its bundle —
label, provision steps, launcher, capture command — is generated from them, on
a shared launcher and capture runtime, and installs only under its own id
([ADR 26-12-01-878](../../../docs/adr/26-12-01-878-a-built-in-harness-installs-under-its-own-id-and-names-its-run-command.md)):
the launcher `/usr/local/libexec/discobox/<id>-run`, the runtime
`<id>-runtime/` and the version store's `<id>-agent.conf` beside it, reached
through the base's dispatcher, `discobox-harness-run <id>`. So most of the work is finding out,
**from the CLI itself**, how it authenticates, where it keeps state, how it is
told to trust and auto-approve, and where a system-owned hook layer lives —
and then declaring what you found, and writing the operations no declaration
can express.

There is no setup step. A person signs in to the harness inside a box, the way
they would on their own machine, and the box's save-back offers the login and
settings as a harness change to save for every box on the harness
(ADR 26-11-02-152, 26-10-26-573). So a signed-out first launch has to work, and
whatever the CLI writes when it signs in has to be something the export can
read and a sentinel can stand in for.

Read `harness/DESIGN.md` first, and the closest existing harness end to end:
its `harness.json`, `adapter.ts` and `DESIGN.md`. `copilot` is the smallest
(a token delivered in the environment); `codex-cli` is the reference for an
OAuth credential the control plane refreshes and for system-layer trust;
`opencode` and `omp` for a native credential store; `pi` and `omp` for an SDK
extension's hooks.

## 0. Ground rules

- **This skill grows with every harness.** Each harness so far taught
  something this file did not say — a CLI quirk, a layer that looked right and
  was not, a test that passed vacuously, a step of the end-to-end run that
  needed the user. Keep a running list as you go, and fold it in before you
  finish (§7). A harness that ships without updating this skill leaves the
  next one to relearn it.

- **Verify every CLI fact against the installed binary**, and keep what you
  measured apart from what you remember. Vendor docs lag, model memory is
  about older versions, and a recalled endpoint stated as found is the most
  expensive mistake in this work. Write "measured" or "inferred" next to each
  fact in your notes, and carry the distinction into the ADR and the report.
- **Probe with fakes, not credentials.** A fake model server and a fake
  identity host answer almost every question. Ask for a real credential
  (`discobox-access`) only for what a fake cannot show, on only the routes
  the CLI sends it on (`--route`, a host exact). See
  [probing-a-cli.md](probing-a-cli.md).
- **Decisions about security posture are the user's.** If the CLI's
  credential reaches more than its model API (a GitHub token with `repo`,
  a cloud key), stop and ask with the trade-offs before designing around it.
- **An ADR is needed** whenever a plausible alternative was rejected for a
  non-obvious reason — and a new harness always has some (where the credential
  lives, which config layer, which routes its credential gets). Probe first (§1), so
  the ADR records measured facts; then draft it `Proposed`
  (`docs/adr/README.md` for the ID scheme) and stop for the user to accept
  it. Accepting is the gate: build against an accepted ADR, and land the ADR
  as a commit of its own ahead of the harness. Amend it while nothing has
  shipped against it, as probing the real CLI keeps turning up facts.

## 1. Probe the CLI

Install it into the scratchpad (`npm install --prefix <scratch> <pkg>`), and
answer each of these with evidence. [probing-a-cli.md](probing-a-cli.md) has
the techniques.

| Question | Why it matters | How it went before |
| --- | --- | --- |
| How does it run a prompt interactively, and non-interactively? | `launch.prompt` | claude/codex: after `--`, so a dash-led prompt is not an option; opencode: a launch plugin that waits for the project model; copilot: `--interactive=` (the `=` keeps a dash-led prompt a prompt) |
| How does it resume, and where is a resumable session stored? | `launch.resumeNeedsSession` and the adapter’s `sessions.has` | Probe the real CLI’s filters. A fresh launch receives the prompt when no session matches. |
| Does a browser sign-in call back to a localhost port? Fixed, or a new one each run? | whether sign-in in a box works from the user's browser | the console's workspace forward binds a box's listening port at its own number when that is free, which is where the redirect goes; when it is taken, the CLI's device-code or paste-back sign-in is the way. codex: fixed 1455; opencode: 1455 and 1456; copilot: a new one each run (`listen(0)`) |
| Does a first launch with no login reach a sign-in, unattended? | every box starts signed out until a login is saved | omp's setup wizard blocked it until `startup.setupWizard: false`; claude's onboarding is merged into local state by the launcher |
| Where does a sign-in land, in what shape? | the save-back export | claude/codex: a JSON file; opencode 2: rows in SQLite, reached only through `auth export`/`auth import`; copilot: a "managed automatically" `config.json` it rewrites |
| Does it run a shared background server? | launch flags, hook attribution | opencode 2: a per-user service by default; `--standalone` on every command, or one terminal's environment publishes every terminal's hooks |
| Is there a documented env var for the credential? Does it outrank the stored one? | env vs file delivery | copilot: `COPILOT_GITHUB_TOKEN` outranks a stored login |
| Which hosts and paths receive the credential, and what else can it do there? | the secret's routes (and which to block), and whether to escalate to the user | copilot's token goes to `api.github.com` *and* `githubcopilot.com`, and carries `repo` |
| Does the token expire? Is there a refresh token, and a standard refresh endpoint? | `token` vs `oauth` secret | codex: OAuth refresh; copilot: OAuth App token, never expires |
| Is there a system/managed config layer the user cannot override? Does it carry hooks? | `Managed Layers` | `/etc/claude-code/managed-settings.json`, `/etc/codex/hooks.json`, `/etc/opencode/opencode.json` plugin, `/etc/github-copilot/policy.d/*.json` |
| What are the hook events, and their payloads? | `hooks.json`, canonical names, audit summary | read them off the CLI's own schema; record payloads with a recorder hook |
| What blocks an unattended interactive launch? | policy baseline | trust dialogs survive `--allow-all`-style flags more often than not — test in tmux, in a directory shaped like a real source: pi asks about any repository holding `.agents/skills` (this one does) until `--approve`, and reads a discobox's `~/.agents/skills` as the user's own |
| How is auto-update turned off? | the agent version store owns versions (ADR 0114) | env var or system config |
| What does it write on first run, and where? | volumes, caches | copilot unpacks 185 MB under `~/.cache` (already pool cache); pi downloads `fd` from GitHub into its home unless `fd` or `fdfind` is on PATH — install the distribution's package in the image |
| Where does it copy to? | OSC 52 vs the box's own X clipboard | codex needed `SSH_CONNECTION`; copilot writes OSC 52 always |
| Does it keep memories in a directory you can point elsewhere? | source-scoped memory | claude: managed setting; codex: bind mount; opencode/copilot: none |
| Is the credential store a file at all? Is there an export/import? | delivery | omp: SQLite, but `omp auth export`/`import` is a published document — bind its secret leaves, import at launch |
| Is there a system layer at all? Do settings layers merge lists or replace them? | where hooks and policy can live | omp: none; its `PI_CONFIG_FILES` overlay outranks the user but *replaces* any list it sets |
| What does one-shot mode do with a non-terminal stdin? With several words? With `@word`, after `--` too? | `launch.prompt` | omp and pi `-p` wait for stdin to close; each word is its own message; `@x` attaches a file — `</dev/null`, and the prompt after `--`. pi reads `@x` as a file even after `--`: a prompt that starts with `@` gets a leading space, which pi sends as it is |
| Does every provider's client honour `HTTPS_PROXY`? | a sandbox's egress is the proxy | pi installs undici's `EnvHttpProxyAgent` globally and every provider answered through the proxy; omp's Anthropic client reads only `PI_PROXY` and otherwise connects direct, hanging every request in a discobox; fakes on `127.0.0.1` never see this, so make one real request through the sandbox's proxy before §6. Derive such a variable from `HTTPS_PROXY` (`environment.aliases`, with a `profile` script for login shells): a loopback proxy address written into the manifest's env is rewritten by a build in a discobox |
| What do its dependencies' install scripts fetch? | image build, version store | omp's onnxruntime-node downloads a CUDA build from GitHub on linux-x64 and hung the build: `ONNXRUNTIME_NODE_INSTALL_CUDA=skip` at build time and in the image's env. A scratchpad install that takes minutes is the warning |
| Does a first interactive run open a wizard? | unattended launch | omp's five-step setup wizard stalls a launch until `startup.setupWizard: false` |
| Does a provider read anything out of the token itself? | whether a sentinel can stand in for it | a sentinel copies a token's shape, not its contents: pi's ChatGPT provider reads the account from the access token's JWT claims and fails locally on a sentinel, so the export leaves that login out and says why |
| Is a "refresh" a standard OAuth refresh, or an exchange? | `oauth` vs a sentinel the CLI exchanges itself | pi's Copilot login keeps a GitHub token as `refresh` and swaps it at `copilot_internal/v2/token` for a 30-minute Copilot token. The control plane cannot; read where the exchange sends the token (a header the proxy can swap, or a body it cannot) through a TLS-terminating proxy, and take the in-sandbox exchange to the user |

The shared launcher uses `discobox-harness-prompt --message` to read the
agent’s `DISCOBOX_PROMPT_FILE` (ADR 26-12-01-209). Only the optional
`--resume` flag comes from the typed command.

## 2. Decide

Write these down before writing scripts; most become ADR sections.

1. **Directory, ID (the config slug), bundle, hook provider.** Make them one
   name (`discobox-harness-<id>` for the bundle). They are four declared
   identities, and renaming one later strands saved configurations and stored
   hooks: `codex-cli`, `codex` and `discobox-harness-codex` stay as they are
   for that reason.
2. **Credential secrets.** Name, `required`, `oneOfGroup` for alternatives,
   `type` (`token`, or `oauth` only when the control plane can run a standard
   refresh), and `host` (one host or none).
   `rejectionScope` (`[{host, paths}]`) only when the provider refuses or
   accepts the login at endpoints that do not answer for it — a `401` for what
   the login may do, beside inference that works; name the endpoints that do
   (ADR 26-10-13-595). Otherwise leave it out. A rule retries and reports a
   `401` alone; when the provider refuses a dead login on those endpoints
   with another `4xx` (Anthropic's `403 permission_error`), list it in the
   rule's `statuses` (`[{host, paths, statuses: [403]}]`), never `401`, `407`
   or `429` (ADR 26-12-01-379). Without it that refusal is neither retried
   nor reported.
3. **Delivery.** `delivery: file` when the CLI reads metadata beside the token
   or prefers an env var that would defeat the file (claude-code, codex); the
   default env delivery when the CLI documents an env var for headless use
   and the stored-login file is its own churned state (copilot). A store that
   is not a file is delivered as the CLI's own export document, with explicit JSON secret references, and
   imported by the launcher — never write the database yourself. omp imports
   the whole document on every launch, since each import replaces that
   provider's key and that account's login; opencode 2's import never updates
   an id it has, so its launcher imports under ids the image owns and changes
   only what differs. Never ship a baseline credential file: an empty one reads as
   "signed in". A login the CLI exchanges for a short-lived token (pi's
   Copilot) is delivered as the long-lived token's sentinel, bound to the one
   host it is exchanged at, with the short-lived field a placeholder already
   expired — only when the user accepts the short-lived token landing in the
   sandbox. A login nothing in a sandbox can use (one read from its claims,
   one with no key at all, like Bedrock's AWS profile, a key that is a
   command) is left out, and the export says so in a diagnostic: a silent drop
   reads as "No provider is signed in".
4. **Policy baseline**: auto-approve and trust, in a layer save-back cannot
   replace — a system config, an image env var, or a launcher flag. Not the
   user's settings file: a saved harness change replaces that.
   Codex folder trust belongs in the sandbox's system config so later direct
   CLI starts see it too. It needs exact folder entries: trusting `/` does
   not cover child repositories. Use an inline TOML `projects` map, with
   paths quoted as data. Test the pinned binary's TUI with an untrusted
   control; explicit approval/sandbox policies can hide the trust dialog.
5. **Hooks**: which system layer, and which events. With none (omp), a
   harness file in the CLI's user extension directory that re-exports a
   module the image installs keeps the code the image's; never a settings
   list in an overlay that would replace the user's. Publish every event with
   `discobox-hook-publish --provider <id> --event <name>` (silent on stdout,
   always exits 0, so it is safe in decision hooks).
## 3. Write `harness/<dir>/`

The shape is fixed; fill it in. Nothing else in the folder: no Dockerfile,
`provision.yaml`, launcher, capture script, `<id>-agent.conf` or Go driver — the
generator (`go run ./internal/cmd/discobox-harness-bundle stage <id>`) makes
them, and validation refuses what does not fit.

| File | Contract |
| --- | --- |
| `harness.json` | The declaration, `schema: 1` (`harness.Declaration`; read a sibling's). Every part configured or declared absent with its reason. `install`: `requires` (`core`, `node`; omp `bun` too), the npm `package` and `executable`, any `osPackages` and install `env`. `launch`: fixed `args`, `resume` (and `resumeNeedsSession`, with an adapter `sessions.has`, when the CLI's resume fails or starts an empty session without forwarding the prompt), the `prompt` form (`positional`, `separator`, `option`, `option-joined`; `leadingAt: space` for a CLI that reads `@x` as a file after `--`), `home` and `retry` when the CLI needs them. `environment`: `static` (the manifest's env: updater off, policy), launcher `defaults`, `aliases` (with a `profile` script for login shells), `fromSettings`, `volumes`. `settings`: seed `files`, `policy` assets with their vendor `layer`. `localState`: `trust` and `memory` strategies. `credentials`: `secrets` (routes, `delivery`, `rejectionScope`), `egressHosts`, the `store`: its `strategy` and `document`, and the facts about its documents — `single` (one login at a time, codex), `retire` (handoff removes the local login, which is delivered in the environment, copilot), `empty` (what an absent delivered document reads as, when not `{}`; opencode's `[]`). A missing document holds no logins for every harness. `hooks`: the `provider`, published `events` and the `command`, `extension` or `plugin` transport. The label publishes the full event list, and the command transport also generates its wiring from that list. `capture`: the save-back definition without its commands; every path in its `credentialFiles` is a credential document, the store's own first. No `runCommand`: the generator gives the label `discobox-harness-run <id>` and its `--resume` relaunch. No `config` (ADR 26-11-02-152) |
| `adapter.ts` | TypeScript, `export default { ... } satisfies Adapter` (`harness/runtime/types.ts`): implement the capabilities its declaration selects (`required` in `harness/runtime/runtime.ts`), each with its required methods. `credentials` with a capture definition: `logins(doc, path)` for every credential document, `deliver` (each login into the document it came from), `compose` (unless the store is `retire`) and `replace` (or, for a native store, `native.handoff`); `plan` for a store of many providers' logins (the secret names, kept logins, renewable secret and expiry notice are the runtime's `PlanContext`; decide only which login is which secret); `renew` for one login the control plane renews; `token`, `renewable`, `signedOut`, `unsupported` only where the vendor's documents differ from the default. `native` (`export`, `import`, optional `importWanted`) for a native store; `localState.prepare`, `systemTrust.layer`, `sessions.has`, `environment.fromSettings` for those strategies, and `settings.normalize`, the one capability no declaration selects, for a settings file the CLI writes its own bookkeeping into. The runtime refuses an adapter missing a required method, and `go tool task check:ts` typechecks, lints and formats it. Erasable TypeScript only, `import type` for types, `.ts` on relative imports: the generator compiles it file by file. Each method is a named vendor fact, tested; never a lifecycle of its own or a second launcher |
| `assets/` | Literal files the declaration names, nothing else: a policy file, an SDK hook entry point. An asset nothing names fails validation. A JavaScript hook (opencode, omp, pi) publishes an allowlist of events, and each payload is an allowlist too, never a list of field names to drop: the transcript travels under many names. Projecting by shape (scalars, a tool's input) holds only while nothing large is a scalar — pi's `before_agent_start.systemPrompt` is a string, so pi's extension names the fields it keeps per event; check every scalar of every published event's type |
| `DESIGN.md` | The vendor's semantics, the evidence for them, and what is not supported: its identity table, what it declares and why, its adapter's capabilities, its credentials and settings, its hooks and policy layer |

A strategy the shape does not have — a new trust mechanism, a store neither
`file` nor `native`, a prompt form — is a change to the shape: its validation
in `harness/declaration.go`, its generation in `internal/harnessbundle`, its
runtime in `harness/runtime`, and tests of each. It needs the user, and an ADR
when it changes trust policy, account semantics or a public bundle protocol.

**Presentation and sign-in** — declare the description, vendor, icon, accent color and homepage in `harness.json` as applicable. Use licensed SVG path data for icons. A capture provider can declare `signIn` when clients can start the CLI’s login outside the box. If the provider also declares `oauth`, its client ID and token URL must agree. See [the harness design](../../../harness/DESIGN.md#presentation-and-sign-in).

**Save-back** — copy the shape of `codex-cli` (a file credential the control
plane refreshes) or `opencode` (a store reached through the CLI's own
export/import). The declaration's `capture` names what to watch, the
credential files and their schemas, and the providers; the generated
`<id>-capture` runs the shared runtime with the harness's adapter. Lessons
that each cost a bug:

- The first launch is signed out. The launcher has to reach the CLI's sign-in
  with nothing delivered, and must not treat a missing credential file as an
  error.
- A sign-in is a candidate, not a save: the export captures it before anything
  restores the delivered sentinel over it, and the handoff after a save
  replaces only the credential that was saved.
- With several accounts of one provider (omp), match each by its sentinel,
  then its account — never by its position in what the CLI exported; a
  re-login moves it.
- Keep settings literal. Declare credential-file schemas and use explicit JSON
  `{"$secret":"NAME"}` objects at secret leaves. Launchers own local trust and
  onboarding; file templates and settings suffixes are unsupported.
- Export the user's settings file minus anything the image set for its own
  sake; never the CLI's state files or trust maps.
- Look at the token a sign-in produced, not the gesture that produced it.
  Copilot's PAT sign-in takes any token Copilot accepts, gh's repo-scoped
  `gho_` included; name the secret for what the token is, and say in a
  diagnostic when it is broader than the harness needs.

Moving a harness to a new major of its CLI is this whole skill again, against
the existing folder: probe, an ADR superseding the old one, and every
configuration saved under the old CLI keeps working without a new sign-in
(opencode 2's adapter reads opencode 1's `auth.json` at import). When the npm
package changes too (`opencode-ai` → `@opencode/cli`), `install.package`
changes, and the agent store replaces a pin into the old package's directory.

## 4. Wire it in

- `harness/builtin.go`: the directory in `builtinDirectories`, in seeding
  order. The registry, the bundle build, the release and the development
  watcher all read this one list.
- `harness/hookevent.go`: a `canonicalHookEvents` entry per event with a true
  Claude Code counterpart, and none for the rest (ADR 0146 §3 — never copy a
  name Claude Code has not chosen; an event that fires on a retried error is
  not `StopFailure`).
- `internal/harnessbundle/testdata/labels/<dir>.json`: the label it publishes,
  copied from what the generator stages, which the golden test holds it to.
- `internal/harnessbundle/testdata/features/<dir>/`: the launcher (`<id>-run`),
  `provision.yaml` and the other scripts the generator writes for it, from
  `go test ./internal/harnessbundle -update`. Read them as the box will run
  them before committing them.
- `.env.example` (`DISCOBOX_HARNESS_<ID>_BUNDLE`).
- `cli/internal/cli/audit_list.go` `hookPayload`/`hookSummary` if the CLI's
  tool-hook payload has a new shape, with a case in `audit_test.go`.
- Docs: a new `harness/<id>/DESIGN.md`, laid out as its siblings', with the
  CLI's no-session resume behaviour; a `harness/<id>/REVIEW.md` if it has
  pitfalls of its own; `harness/DESIGN.md` (the built-in list and the
  managed-layers table only: what is particular to one harness never goes
  there); `README.md`;
  `sandbox-agent/features/core/skills/discobox/SKILL.md` (harness row).

## 5. Test

In `harness/<id>/`, mirroring the siblings:

- **Launcher**: `harnesstest.RunLauncher`, which stages the harness, installs
  its feature under a test directory and runs the generated launcher with a
  stubbed CLI — split words, quoted prompt, a dash-led prompt, no prompt,
  resume. `harnesstest.Stage(t, ".").Install(t, paths)` for anything the
  launch prepares (trust, memory, an import): assert what landed.
- **Hooks**: every expected event has exactly one publisher with a 1–3 s
  timeout; every published event has a canonical name or is listed as having
  none.
- **Manifest**: secrets, delivery, policy env, the run command naming its id, read from
  the staged label (`Stage(...).Label()`), and the feature installs each file
  where the contract says (`Installs`, `Installed`).
- **The export, behaviorally**, in `harness/runtime/runtime.test.ts` and
  against `harnesscapture.Definition.ValidateCandidate`: stub the CLI with the
  storage shape you measured and cover a first sign-in, an unchanged delivered
  sentinel (no candidate), a replaced login, a cleared login, the handoff
  after a save, and each login it leaves out saying why. Put the delivered
  credentials file in the home rendered with sentinels the sandbox was *not*
  given: rendered with none, its fields are empty and get skipped anyway, so a
  missing check passes. Check each test fails when the behavior it names is
  broken — break it and run the test; most first drafts pass something.
- **Synthetic events in their real shapes.** A driver that fires a hook event
  with `{}` cannot see a payload that leaks the transcript; take the shapes
  from a recorded session or the CLI's own types. A stub store mimics the
  CLI's ordering too (omp moves a replaced login to the end).

Then: `go test ./harness/... ./internal/harnessbundle/ ./internal/cmd/discobox-docker-image-watch/`,
`go run ./internal/cmd/discobox-harness-bundle check`, `go tool task check:ts`, the CLI audit test,
`go tool task build:harness-bundle HARNESS=<id>`,
`go tool task ci:check`, and `go tool task check-hooks`.

## 6. Prove it end to end

Against the nested `task dev` server (`.agents/skills/verify-recipes/driving-task-dev.md`
— it is already running; always `--server http://127.0.0.1:8080`), with a real
credential the user grants through `discobox-access`. Copilot's run, which
passed, is the template:

1. **prep, no credential**: in a detached tmux pane, create a box on the
   harness as a user would, `discobox new --no-source -H <id>`, and drive it
   to the point where the CLI's TUI is up, signed out, ready for a sign-in.
   Waiting on a pane's text is enough; save every pane to `/dev/shm` for the
   report.
2. **run, from a shell started after it is granted**, so the credential's
   variable holds its sentinel: write the credential into the CLI's store in
   that box on stdin (`discobox exec <box> -- sh -c 'umask 077; cat > …'`,
   below), never typed into the TUI. Its save-back reports a harness change:
   `discobox admin harness changes <box>` previews it (credentials redacted),
   and `discobox admin harness save <box> <candidate>` saves it. Then
   `discobox new --no-source -d -H <id> -p <one-line question with a
   checkable answer>` — a second box, which receives the saved login — and
   wait on its screen for the answer.
3. Check the audit: `discobox admin audit hooks <box>` shows the
   image's hooks under its provider, and `--event Stop` (a canonical name)
   finds them.

What this needs, learned the hard way:

- **The running image watcher predates a new harness.** It reads the
  inventory when it starts, so it builds nothing for one added since, and the server
  falls back to the definition's `discobox-harness-<id>:local` bundle —
  which, held only by the host's daemon, the asset API cannot serve a pool,
  so a box on it fails to fetch it. Restart `task dev` once the watcher's
  list names the harness: it exports the bundle as an OCI layout under
  `build/assets/` and sets `DISCOBOX_HARNESS_<ID>_BUNDLE` in `.env` to its
  content-addressed tag, and the dev server seeds what `.env` names and
  re-reads a manifest only when the reference changes.
- **The box's own Claude login can stand in for a real one** — as far as
  the request. When the user says so, the sentinel in
  `~/.claude/.credentials.json` works one level down
  (`scripts/nested-claude-auth.sh` explains why). Put it where the CLI
  stores a login inside the box (omp: its `!` shell escape,
  `omp auth import`), as a credential nothing will refresh, and the
  rest of the flow runs for real. Anthropic may still refuse the answer to a
  third-party harness ("Third-party apps now draw from your extra usage",
  a 400 — pi warns of it in its TUI first): then everything up to the model
  is verified, and an answer needs an API key. Ask for a workspace-scoped
  one: an organization-level key is refused without an
  `anthropic-workspace-id` header most CLIs never send.
- **A granted key goes into the box on stdin**, never typed into the CLI's
  TUI: typing echoes it into the pane and its scrollback. `discobox --server …
  exec <box> -- sh -c 'umask 077; cat > <the CLI's credential file>'` from a
  shell started after it was granted.
- **A model chosen in a session may not persist.** pi's `/model NAME` sets
  the session's model; only its picker saves a default. Read `settings.json`
  (or the CLI's equivalent) in the harness change's preview before saving.
- **`terminal input` prints a resume point; pass it to `terminal wait
  --after`.** A one-line answer's `Stop` lands before a wait started after
  it, which then times out.

- **A granted credential arrives as a sentinel in its variable**, in every
  command started after it. The nested server stores *that* sentinel, which
  the outer proxy swaps for as long as its binding lives; ask for a lifetime that covers
  the whole run.
- **Every host the CLI sends the credential to, in one request** (`hosts`,
  ADR 26-10-02-393) — Copilot needed `api.github.com` and
  `githubcopilot.com`. Missing one shows up as the CLI's own "authorization
  error", not as anything naming the proxy.
- **A failed nested pool is often a stale image tag** from a rebuild in
  flight; `discobox admin pool ls` shows it recover on its own.
- `discobox run` against the nested server enrolls an SSH key and adds an
  `Include` to the box's `~/.ssh/config`; say so in the report.

Report anything only a real account can confirm as unverified until it has
run.

## 7. Fold what you learned back into this skill

Before you hand the harness back, go through the list from §0 and put each
item where the next harness will meet it: a probing question in §1's table, a
decision in §2, a contract in §3, a wiring site in §4, a test in §5, an
end-to-end step in §6, a technique or pitfall in
[probing-a-cli.md](probing-a-cli.md). Write the lesson, not the story — what
to do, and the one fact that makes it necessary. Correct anything here the
new harness proved wrong; do not leave an exception beside it. Then name the
harness among the precedents if it is now the clearest example of something.

## Save-back changes

- A harness with `capture` installs the same generated label that labels its
  bundle (`<id>-image.json`). The export reads refresh provider metadata from
  it; do not maintain a second client table.
- Exercise exporter output against `harnesscapture.Definition.ValidateCandidate`,
  not only JavaScript fixtures. In particular, native exports with a top-level
  array and settings with literal dotted keys exercise different schema paths.
- Database launcher imports take `~/.config/discobox/harness-capture.lock` and
  check for a new local login first. The agent already holds this lock when
  invoking export/handoff, so those commands must not acquire it recursively.
- Process-based deferral must be scoped to the sandbox's HOME as well as the
  CLI invocation: concurrently running harness test fixtures otherwise look
  like a live writer in the target database. Verify real CLI argv at runtime.
- A database handoff implemented as logout then import needs durable progress
  before logout. Test an import failure after a successful logout, and another
  account being promoted: retry must finish the accepted import and restore the
  captured active choice without deleting or overriding unrelated/newer logins.
