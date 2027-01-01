# cli — review rules

## Ordering

- **A sort on API times breaks ties by ID only where its input has no order
  of its own.** The API's times are whole seconds. The console's followed
  beats come from a map, and a stable sort on time alone swapped boxes created
  in the same second between refreshes (`listHere` now ends in the ID). A
  server's listing does have an order, its true creation order: an ID
  tie-break there put the built-in harnesses, seeded in one second, in
  random-ID order in `run`'s picker and `admin harness ls`. Keep it with a
  stable sort (`sortedByRecency`).

## Writing to the screen

- **Work that runs under a full-screen program may not choose a stream.** A
  create runs inside the console's window, and `discobox run` runs one step
  ahead of the terminal it is about to attach. Anything either of them calls
  that has something to say takes a `noteFunc` (`statusline.go`) and reports
  through it; it never takes a `*cobra.Command` in order to reach
  `ErrOrStderr()`, and never reaches for `os.Stderr`. Prefer passing a
  `context.Context` and the sink, so writing to the wrong screen is impossible
  rather than merely discouraged — see `writeProjectSSHConfig`.

- **A line a command prints is its answer; everything else is a note.** The
  discobox `-d` printed, the stanzas `admin ssh-config` emitted, "Created
  discobox …, attaching when it is ready" — those are what was asked for. Which
  key got enrolled, which `ssh_config` got rewritten, what a declared source
  resolved to: those are notes, and where they go is the caller's call
  (`printedNotes`, `statusLine.note`, the window's busy line).

- **Nothing may be left standing above a terminal handover.** A row printed
  before an attach is content the discobox's own full-screen program never drew
  and will not redraw, so everything it paints lands shifted. The status line
  exists for this — it rewrites one row and takes it back down — so narrate on
  it and clear before the stream changes hands.

- **In a one-line audit summary, the pool's verdict comes before any text the
  box chose** (`socksAuditRecord`). The timeline has no result column and cuts
  a long row at its end. A verdict written after a destination or command can be
  imitated by that text, or pushed off the row by it.

- **Text a discobox wrote is escaped before it is printed.** A refusal's
  reason, a request's justification, an argv, a hook payload, a prompt, and every ID or name that arrived beside
  them: anything composed inside a discobox goes through `terminalSafe`
  (`audit.go`) on its way to a terminal, and JSON carrying it through
  `writeTerminalSafeJSON`. A name or comment a person gave a resource is
  escaped the same way: other people list it, and one stored before the server
  checked names can hold an escape sequence. A saved credential's scopes and
  plan are the box's own words, stored as it gave them. It is display data, and
  printed raw a control sequence in it is an instruction to the reader's
  terminal. That includes a sandbox command's stderr folded into an error: the console puts the
  error on its status line, outside any pane's emulator. A repository's `.discobox`
  files count too, local or remote: a box can push the commit a create reads,
  and a JSON key or value decodes `\u001b` to a raw escape. Quote what they
  name (`sandboxcreate.quoteKeys`, `%q`) and escape the line it lands in.
  An API error the sandbox agent answered with is that text too: moving a
  step off an exec onto an API call (the files API, ADR 26-10-22-499) moves
  the box's words out of a stderr that was escaped into an error message that
  is not, unless the call's error is (`sandboxFileResponse`). A discobox's
  recorded failure is that text as well: `runtime.errorMessage` carries the
  provisioning's stderr, and `agentStatus.provision.error` is the agent's own
  words, so `sandboxFailureReason` escapes them for every caller that prints
  it (#1198). `sandboxMessage`, every table's ERROR column and the console's
  row message, escapes what it returns for the same reason: a purge's
  `runtime.deleteError` names a file in the box's own tree.
  A Git remote's server is outside text as well: a fetch or push
  this client runs against a source's remote carries the server's `remote:`
  lines in its stderr, and a box may have chosen that remote, so `discobox
  push`'s report escapes every line it writes (`printPushSource`) and its
  JSON (#1730).
- **Every text field of a secret is escaped too.** Another project member wrote
  them, and a person reads the refresh command before running it here. Print a
  command with `refreshcmd.Display`, never `refreshcmd.Join`, a sentinel format
  through `termsafe.EscapeHidden`, the name and the OAuth fields through
  `terminalSafe`, and a secret's JSON through `writeTerminalSafeJSON` (#2663).
- **A new secret's command, format, and type are checked before its command
  runs.** A create runs the refresh command for the first value, so a refusal
  after it loses the value printed. `refreshcmd.Split` refuses hidden
  characters, `secretformat.ParseChosen` a bad format, and `secret create` a
  command on an OAuth secret. `refreshcmd.Run` does not check, since a command
  stored earlier must still run. The server's other refusals, such as a taken
  name or a command over its size limit, still come after the run (#2663).

- **A refusal `ImportSandbox` makes that the CLI can foresee is also made in
  `transferSandbox`, before the stop.** Why: the transfer stops the source
  before it streams, so a move the import refuses leaves a running discobox
  stopped where it was.

- **A line built from several box values is escaped as it is written.**
  Escaping each field of a struct misses the error later built from another
  one: `discobox proxy` escaped a port's service name and ID, while a failed
  dial still carried the address the box reported and the in-box hop's
  refusal raw (#925). Where a line mixes fields and errors, escape the whole
  line at the writer (`proxyStatusLines`); a service listing the CLI prints
  escapes every column the sandbox answered, its IDs included
  (`writeSandboxServices`).

- **A role a box named is never shown without what it grants.** A credential
  request's role names, descriptions and arguments are the asking discobox's
  words (ADR 26-11-02-022 §3): wherever one is drawn, `requestrole.Summary` of
  its routes is drawn beside it, roles are grouped by digest (never by name),
  and the box's text is escaped like a justification. A label shown alone is
  a box describing its own access to the person approving it.
- **Escape the form of a line that is drawn.** A line kept in two forms —
  its text, and the tokens or spans it is drawn from — is escaped in the form
  the screen draws: the policy rendering's tokens and notes, not only its
  text, and a raw JSON view through `writeTerminalSafeJSON`, not an encoder
  that passes C1 controls and bidirectional overrides. Twice one form was
  escaped while the other reached the screen.
- **A field a box writes reopens every writer of its resource.** Adding
  box-written text to an existing resource (a snapshot build's error on
  `Pool.resources`) makes each place that prints that resource print it, the
  JSON writers included, though none is in the diff: `writePool`,
  `writePools` and the pool resources view wrote `-o json` with plain
  `writeJSON` while the new table escaped every cell. Grep for every writer
  of the resource and send each through `terminalSafe` or
  `writeTerminalSafeJSON`.
- **A field added to a wire contract reopens every CLI report that embeds
  it.** Server text added to `health.Status` (a pool's error) reaches the
  diagnosis steps and `admin server status`; its table escaped the new
  detail while `-o json` still went through plain `writeJSON`. Follow the
  field to every report that carries it, and write each report's JSON
  through `writeTerminalSafeJSON`. This is the third time one form was
  escaped while the other reached the screen.
- **A writer of a resource includes what is derived from it.** A short ID
  resolved against a listing is the listed ID, so the line that confirms it
  (`terminal rm`'s "deleted terminal"), an ambiguous-match error listing the
  matches, and a completion's description are writers of that resource too.
  Fixing the exec and terminal tables left exactly these three printing the
  box's ID and command raw. A completion's value cannot be escaped, because
  the shell types it back, so a box's ID that `terminalSafe` would change is
  left out of the completions: zsh and fish take what follows a tab in it as
  the description they draw.
- **Bound the work done on text from a box.** A diff, parse or layout run over
  content a sandbox supplied has a cost bound, not only escaped output: a
  line-by-line diff's memory grows with lines times edits, and a 2 MiB
  settings file from a box once used up the client's memory.
  Bound the output, not only the input: re-indenting JSON grows by depth
  times values, and a 118 KB document indented to a gigabyte — the same
  mistake, made twice in one function.
- **Nothing teaches configuring a harness.** A harness runs with no setup
  (ADR 26-11-02-152). Help, a hint or a console band must not send somebody
  to a setup step outside a box, because that setup step was removed.
  Signing in from here is a login, not a setup (ADR 26-12-15-359 §2):
  `admin harness login`, the console's `l`, and the question `run` and the
  console ask when a launch's harness is signed out (ADR 26-12-22-640). That
  question always lets the launch go ahead without a login.
- **Nothing offers to save what a box changed.** A login made in a box is
  never saved (ADR 26-12-18-506), and a delivered login is put back over it
  (ADR 26-12-23-117). Help or console text must not say that a
  box's settings or login can be saved, shared or reviewed for other boxes,
  because that feature is gone. To share a login with other boxes, a person
  signs in from here or binds a secret. Text may say that a login typed in a
  box is readable inside that box.
  `admin harness reset --include-overrides` is the one way back to a config
  with nothing but its bundle's files. A plain reset keeps the person's own
  files.
- **A sign-in flow sends nothing before the person confirms.** Every request
  of `internal/signin` goes through its own client (`NewHTTPClient`: no
  redirect, no environment proxy, no address that is not public), and after
  `Run`'s confirmation that names each host. A new endpoint, a claim fetch or
  a retry on `http.DefaultClient`, or before the confirmation, sends a code or
  a token where the person never agreed. Nothing in it names a provider: a
  provider's URLs, client and scopes are its bundle's declaration. Show a
  provider's error as its `error` and `error_description` alone, shortened,
  since a response body can echo a code or a token. A provider's answer is
  outside text too: escape it (`terminalSafe`) before it reaches the
  terminal, as any server's text. The first version printed it raw (#2408
  review).
- **The status line owns its rows while it is up.** Anything else written to that
  stream goes through `print`, `note`, or `suspend`; written past it, a line
  comes out with the spinner glued to its front.
- **A status-line row is never wider than the terminal at the moment it is
  drawn.** `erase` takes back the rows it drew, so a row that wraps leaves
  its wrapped part on the screen for good. Measure in cells
  (`lipgloss.Width`, `ansi.Truncate`), never runes; cut as the row is drawn
  (`draw`), at the width the terminal has then; and draw no detail rows when
  the width is unknown. Each of those has been got wrong once: the spinner's
  width left out, rows cut by runes, rows cut at a width a resize had made
  stale.
- **A provisioning wait's rows and its item list write the same box fields
  twice.** `sandboxcreate.ProvisionWait.Rows` and `ProvisionTable` each build
  rows of an item's name, state and step; escape every field in both as the
  row is built. The wait's rows once wrote the state raw while the list
  escaped it, and the state is the box's word, not held to the states there
  are.

## Flags

- **A flag's usage backquotes only the name of its value.** pflag reads the
  first backquoted text in a usage as that name and prints it after the flag
  (`--body ID`), so a command quoted that way makes a boolean flag look as if
  it took one: `--policy-as-asked discobox secret request get`. Quote a
  command in usage text with plain quotes.
- **A group that ignores a global flag hides it from its own help.** Help
  and the reference list inherited flags under every command, so a scoping
  flag offered where it scopes nothing reads as a promise (`admin project
  rm --project X` deletes the argument's project, not X). Name it in the
  group's `ignoresGlobalFlagsAnnotation`, as `admin project` does for
  `--project`; never shadow it with a flag of the same name.
- **A typed value is a `pflag.Value`, parsed as it is set.** A length of time
  is `lifetime.Flag`, a size `byteSizeFlag`: a `StringVar` parsed in `RunE`
  is the pattern they replaced, five ways for five flags. Its `String` is
  empty until set, so help prints no default; what leaving it out means goes
  in the usage. `Changed` alone is not "given" for a bool a `=false` can
  clear: `listCleared` reads the value.
- **A `~` meant for the discobox is taught quoted.** Help, examples and hints
  that show a remote home write `'~'` and `'~/PATH'`: a bare `~` word (and
  `--flag=~` under zsh's `magic_equal_subst`) is expanded by the shell on this
  machine, so the box is sent the local home and the command fails, or works
  by accident where the two users share a name. `exec --workdir ~` was taught
  that way first (#1548), and a test through `SetArgs` never sees a shell to
  catch it.

## Command names and arguments

The rules are DESIGN.md's "Command Naming", and `command_conventions_test.go`
enforces the ones a tree walk can see. These are the ones it cannot:

- **A placeholder is checked against the resolver behind it.** `Use` saying
  `DISCOBOX` promises a name works. `trust ls DISCOBOX` called
  `resolveSandboxID`, which takes IDs only, and nothing caught it. Read which
  `resolve*` the command calls before accepting its `Use`.
- **A DISCOBOX goes through `selectSandbox`** (or `resolveListedSandbox`
  where one server is all there is): the NAME `discobox ls` prints, an ID or a
  short ID, on every server; a full ID nothing lists is taken on the primary
  as it stands, which is what keeps a deleted discobox's audit readable.
  `resolveSandboxID` is the rule of `admin box rm`, `unarchive` and `purge`
  alone. `selectSandbox` once resolved IDs only, so `attach mybox` sent a
  name to the server as an ID. The other raw `admin box` forms rejected a
  name with a "no such short ID" error until they called `selectSandbox` too.
- **A blank DISCOBOX is refused by `selectSandbox` itself.** A given
  argument always goes to `selectSandbox`, which refuses `""` and whitespace
  ("DISCOBOX is blank"); no argument at all goes to `pickSandbox`, reached
  only through `selectOptionalSandbox` (a `[DISCOBOX]` form's positionals)
  or a line that records whether it named one (`targetCommandLine.targeted`,
  `pullLine.targeted`). Never turn "none given" into `""` and pass it to
  `selectSandbox`, nor test `!= ""` to decide whether one was given: with one
  discobox listed the pick needs no answer, so a script's unset `"$BOX"`
  would act on whatever box is there (`cobra.ExactArgs` accepts `""`).
  The same holds where "none" means a wider default rather than a pick:
  `resolveBindingTarget` takes the `[DISCOBOX]` positional as a slice, so a
  blank one beside `--project-wide` is two targets, not a project-wide
  binding, and `admin pool console` reads `targeted`, so a blank pool is
  refused rather than taken for the default pool.
- **A listed name never beats an ID-shaped reference.** The box writes its
  listed name (its meta name, its terminal's title), so a box named `01hq`
  would take what was meant for the discobox whose ID begins that way: `push` the user's source, `exec` their keystrokes.
  `matchSandboxName` refuses a name that is a short ID of another discobox;
  anything that matches a name keeps going through it. The check is only as
  good as the IDs it is given: with a server silent an ID-shaped name is
  refused rather than matched.
- **One-server and many-server resolution are two paths that must agree.**
  `selectSandbox` resolves with `resolveListedSandbox` on one server and
  `selectSandboxOnEveryServer` on several; a rule added to one (the ID-shadow
  refusal, the unlisted full ID) is added to both, through the shared
  `matchSandboxName` where it can be.
- **Use the App `selectSandbox` returns.** It is aimed at the server the
  discobox is on; a call made on the App it was called on goes to the primary.
- **Which positional is which is decided by position and flags, never by
  what an argument looks like.** `run`'s first argument is SOURCE unless
  `--no-source` is given; a SOURCE that does not resolve is an error naming
  the form that works, not a guess that it was a prompt. Only zero arguments
  open a picker. A command that runs a command reads `[DISCOBOX] [--] [ARG...]`
  through `splitTargetCommand`; one that parses no flags (`tools ssh`) has
  to say what a leading `-` means itself, since nothing stops it reaching
  DISCOBOX.
- **`pull` is the one exception to `[DISCOBOX] [--] [ARG...]`** (ADR
  26-12-02-789): it reads git pull's own shape, options anywhere and DISCOBOX
  where git takes the repository, so its `--` means "what follows are
  positionals", not "what follows is the command's". A new value-taking git
  pull option belongs in `gitPullLongWithValue`, or the word after it is taken
  for the discobox.
- **`-q` prints what the group's other verbs take back,** not necessarily an
  ID: a remote's name, a harness secret's env name, a skills entry the way
  `skills rm` takes it.
- **A flag removed is removed from what teaches it.** `--discobox-id` was in
  the in-box skills (`access/skills/discobox-access`, `orchestrate.sh`), the
  verify recipes, scripts and the latency harness; a skill a box carries that
  names a gone flag is an agent's first failed command.
- **A flag that "does nothing" is checked before it goes.** `admin exec
  create -i` was called a docker-compatibility no-op; it is what sends stdin
  to the command.
- **A command rename keeps the old spelling as an alias, and teaches only the
  new one.** A flag rename does not: the old flag goes (ADR 26-10-24-254), so
  everything that teaches it moves in the same change. One command is an
  exception to ADR 26-10-23-600 §1: `skills`, moved to `admin skills`, kept
  no root alias for project skills, by the owner's call on #490. Root
  `discobox skills` manages skills for individual boxes. Skills (`.agents/skills`, `sandbox-agent/features/*/skills`,
  `access/skills`, and the discobox-ai/skills repository), bats tests, harness hints (`harness/*/image.json`),
  design docs and the argv the console builds (`tui/options.go`) move with it. The `run` rename also
  missed, on a first pass:
  - format strings (`"%[1]s new"`, `"%s new %q"`);
  - the bare word in help prose ("By default new opens…").
  The `shell` → `exec` rename missed, on a first pass, the worked scripts in
  another command's help (`tools --help`'s host script, `db shell …`,
  `"$DISCOBOX_CLI" shell …`) and the comments that quote them (`pkg/tools`):
  grep for the old word after `$DISCOBOX_CLI`, after a shell function that
  wraps the CLI, and in every `Long` and `Example`, not only after `discobox`.

  Leave what records history: ADRs and audit argv in tests. A persisted configuration
  key is renamed only with a read path for the old one, as `client.yaml`'s
  `new:` is read as `run:`. Tests drive the canonical
  name. A blind replace of a word hits more than the command, so read every
  replaced line:
  - quoted words, such as dialog actions and fixtures;
  - another CLI's flag of the same name: renaming `run --json` hit a comment
    about `discobox-access request --json`, which kept its name;
  - format strings, as `%d new keys` became `%d run keys` in a test's failure
    message.

- **A check the CLI makes ahead of a server refusal tests the field the
  server tests.** `discobox push`, the automatic push and `discobox attach`
  refuse an archived discobox before they open the git route or the window,
  because the server refuses an action on its desired state; all three ask
  `sandboxArchived`. Testing the display state instead refused a discobox
  whose unarchive was recorded but not yet carried out, and let through a
  failed archive the server then refused with less to say, or with the window
  open (#1670, #1506). A second copy of the same check is how it drifted:
  `push` was fixed while `pushableNow` kept the old one.

- **A state the CLI writes for a person goes through `stateWord`.** The API
  says `suspended` and the CLI says `paused` (ADR 26-10-20-317 §4): tables, the
  picker, completion, and every error or note that names a box's state in
  prose (`discobox %s is %s`). `-o json` and `events` print the API's
  record and keep its word. Code that *decides* on a state compares the API's
  value, never `stateWord`'s output: the console's `toTUIState` matches
  `suspended`. The first pass of the rename missed one prose message
  (`reprovision.go`), so grep for `is %s` after adding a state word.

- **Changing where flag parsing stops requires auditing argv producers.**
  Scripts and console launchers must put CLI flags before DISCOBOX; otherwise
  those flags become the remote command. Check callers outside Go tests too.

- **A check that reads a discobox reference before `selectSandbox` keeps an
  address's server half, and takes no short ID.** A full generated ID, bare or
  in `discobox:///`, may be taken as itself: generated IDs do not collide. An
  address that names a server names a box on that server, which independent
  servers can reuse IDs across, so it is this box only when that server is the
  one `DISCOBOX_ADDRESS` names. A short ID can be another box's, so it is never
  taken without the server. `refuseOwnSandbox`'s
  first draft dropped the server of `discobox://<server>/<id>` and matched any
  prefix of its own ID, refusing attaches to other boxes.

## Secrets and bindings

- **A person's binding verbs print sentences, not IDs.** `secret bind`,
  `unbind` and `bound` say what changed for whom; an ID, a raw record or a
  table of target kinds belongs in `admin binding`. A new field on a binding
  is said in the sentence, or it is raw.
- **A binding's target is `[DISCOBOX]`, `--harness` or `--project-wide`,
  exactly one,** read by `resolveBindingTarget`. A new `secret` verb that names
  a target takes the same three (`command_conventions_test.go` checks).
- **A binding's words are `--as`, `--route` (one per flag) and `--for`**, on
  the person's verbs and `admin binding` alike. `--to`, `--env` and `--ttl` for
  a binding are a second vocabulary; `--ttl` is a token's staleness.
- **A subcommand's flag must not reuse a root persistent flag's name.** It
  shadows the global one on that command: a local `--project` made
  `secret bind … --project acme` stop choosing the project.
- **A variable, route or name a discobox wrote is escaped wherever printed**:
  a request's env name and routes, a child binding's variable and routes
  (`routesText` escapes its own output; the console's copy is escaped word by
  word in `terminalSafeRoute`, hosts, methods, paths, fields and tools alike). The secret's name beside them was
  never the only box-written cell.
- **Unbinding takes back the half asked for.** A binding that both delivers a
  variable and may be given on is updated, not deleted, by an unbind of one
  half.
- **`-s` is a new secret's value only, read from where it is.**
  `KEY[=VALUE|=@FILE][@HOST]` makes an anonymous secret, from `$KEY` or a
  file before a literal value: help and examples lead with those, since a value
  on the command line reaches shell history and the process list;
  nothing in `-s`, `--from-json`'s `secrets` or the console's Secrets row may
  name a stored secret — that is `--bind`. The host is what follows the last
  `@`, and a word with no dot after it is refused, not taken for a host: a
  password's tail is not a route. One with a dot is taken, so every create
  says where each inline secret is sent; a create path that does not print
  `InlineSecretLine` hides a misread `@`.
- **A default variable is `secretenv.Name` of the secret's name, everywhere.**
  `--bind` without `:VAR`, `secret bind` without `--as` and the console's
  binding form must agree; a secret given by ID is looked up first
  (`NameBindingVariables`, `defaultBindingVariable`), never upper-snaked as an
  ID.
- **A route goes through `secretroute.Parse` and `secretroute.Format`,
  never a parser or printer of its own.** A route converts to and from the
  API's shape only in `internal/apiroute`; a new route field is added there
  and nowhere else. Routes on one line are joined by `; ` (a comma is the
  route's own), and `--route` never splits on commas.
- **Help that describes a route says a host is exact** (`*.h` for beneath
  it) and uses `secretroute.Syntax`/`routeHelp`; `HOST[/PATH]` and "a host covers
  the hosts beneath it" are the routes before ADR 26-10-27-880 §4
  (`command_conventions_test.go` checks).
- **A secret is created with a route.** The CLI and the console both refuse a
  secret with none and say `*` is anywhere (ADR 26-10-27-939); a route-less
  secret is sent nowhere and fails far from where it was made.
- **A refresh request is dismissed, never denied.** It is its own kind
  (`secret-refresh-requests`); answering one through the credential request
  endpoints is a 404 at best.

## Handing the sandbox's paths to host tools

- **A host program that reaches a box over its ssh session for something
  other than an interactive shell escapes what the box prints.** `runSSHClient`
  hands the terminal to the far side, which is the point of `tools ssh` and
  wrong anywhere else: git, scp or rsync over that session copy the box's
  stderr through byte for byte, so `pull`'s box-facing steps write through
  `terminalSafeWriter`. A local command over what was fetched counts too:
  git pull prints merged paths, and quotes checked-out attribute values and
  commit subjects, raw, so `pull` checks what the fetch brings
  (`checkPulledText`) before merging, and checks a branch name the box reports
  as it checks a typed one. Refuse only what a terminal acts on
  (`terminalControl`), and only what the box brings: a check over the whole
  tree, or by `terminalSafe`'s display rule, blocks real repositories for
  good. Why: a box can set the clipboard (OSC 52)
  or rewrite the lines saying what came in.
- **The box's `GIT_SSH_COMMAND` is set on the box-facing git process alone.**
  On a `git pull` it would reach every ssh connection git makes, submodule
  and LFS fetches included, through the box's proxy with the box's key; and
  that environment carries the token the ProxyCommand needs, which the user's
  hooks must not see. So `pull` fetches with it (no hooks), then merges with
  `git pull .` in the user's own environment.

- **A folder from the server's record is checked before a host tool gets it**
  (`sandboxSSHFolder`): absolute in the sandbox, not a Windows share, no
  control character. A host tool reads it on the far side of an SSH host
  (`ssh-remote+<host><folder>`), where `@attacker.example/x` is another host,
  and the record is not the client's alone: a box can create boxes, and an
  archive is anyone's (ADR 26-10-15-417). Anything new that puts a sandbox path
  into a host-side URL or command goes through the same check.
- **A URL joins a sandbox path to its host through `/`.** `tools.Remote`'s
  `{workdir.urlpath}` always begins with one, a drive path written
  `/C:/src/app`: a Windows path begins with its drive, and `C:\x@host` read as
  authority is another host.
- **A child process that names a server sets `DISCOBOX_TOKEN` outright.**
  Start its environment from `App.childCLIEnv`, never bare `os.Environ()`, and
  say which token it carries: the App's own for the ProxyCommand, none for a
  host tool, whose CLI is authorized by its transport.
  An App aimed at a registered server carries no token (`forServer`), so an
  inherited `DISCOBOX_TOKEN` was given for the primary, and beside a
  `DISCOBOX_SERVER` naming another server it sends the primary's bearer token
  there. The ProxyCommand had this right; the host script's environment, which
  started handing `DISCOBOX_SERVER` (ADR 26-11-03-982), first did not.
- **A command line the CLI writes for later runs with another environment's
  token, so it names only the primary with `--server`.** A resume command
  (OSC 7577, `resumeArgv`) runs with whatever `DISCOBOX_TOKEN` the terminal's
  environment has. `--server <registered>` makes that server the primary and
  sends it that token; a box there is named by its full ID, which is asked of
  every server. A command whose token came from `--token` writes none: the
  environment's token was not given for its server.
- **What the CLI reads back goes to a script, never to an editor.**
  `DISCOBOX_SERVER` and `DISCOBOX_PROJECT` are `--server` and `--project` to
  every `discobox` run with them, and a `.yaml` host tool is usually an editor
  whose terminals inherit its environment for the life of the window, so
  `Remote.Environ` is a script's alone (ADR 0125 §4); a `.yaml` tool takes the
  values as placeholders in its own args.
- **A file this CLI puts into a pool-shared volume, or tells anyone to fetch
  into one, is checked before it runs.** `~/.cache` is shared by every box in
  the pool that runs as the same sandbox uid (ADR 0094 §2 keys it on the uid
  alone, so on a shared pool that can be another person's box), so any of them
  can plant an executable there first. Code here that would run a file from it
  delivers it elsewhere instead (`deliverToolScript`), and help, docs or a skill
  that tell someone to download into it pin the file's sha256, check it, and run
  a checked copy in the box's own home, never the cached file or a link to it;
  an `-x` test proves nothing. The first `tools --help` worked example missed
  this (#513). It governs what this package delivers and recommends; the
  image's own cache volumes that hold programs (`~/.vscode-server`,
  `~/.rustup`, ...) are the image's decision, not this rule's.
- **The console runs a host tool with no terminal.**
  `apiDataSource.RunHostTool` gives it empty stdin and discards its output, so
  anything that documents a host tool's console key (`tools --help`, a skill)
  says it suits a tool that opens its own window; a terminal program runs
  through `discobox tools <id>`.

## Crossing into Windows from WSL

- **Ask Windows through `internal/wsl`, never with a copy of it.** Detection,
  `wslpath`, finding a Windows program (`cmd.exe`, `powershell.exe`) and
  reading a Windows variable each have a detail a copy forgets — a
  distribution with `appendWindowsPath=false`, a probe that never returns — and
  four copies had drifted into two meanings of "is this WSL" before they were
  folded into one.
- **WSL is the two variables WSL sets, never the kernel's release string.**
  That string says "microsoft" in every container on a WSL2 kernel (Docker
  Desktop, a wslc pool's boxes), where there is no Windows to reach, and the
  CLI's tests clear the variables to stay out of a developer's real Windows
  profile.

## The managed ssh_config

- **A Host pattern derives from the discobox's ID, never its name.** A
  generated name is neither stable nor unique the way an ID is, and ssh takes
  the first matching block, so a name that spells another discobox's ID would
  quietly reach the wrong one. What a tool is handed as `{ssh.host}` is the
  server-and-project-qualified alias from `sshConfigHost`. Preserve that scope
  through host tools: independent servers can reuse both project and box IDs.
- **Retire route-matching legacy SSH stanzas even for an empty project.**
  Keep the expected proxy route independent of rendered box stanzas: the last
  box disappearing must remove old aliases too, while other servers' files stay.
- **A managed `Include` outside this install's state directory is not
  ours to drop by location.** Another install with its own `XDG_STATE_HOME`
  writes the same `.../discobox/cli/ssh/<project>/config` shape into the same
  `~/.ssh/config`. Remove such a line only when `staleManagedInclude` finds
  its file gone, never for where it sits — "not under my state", or a named
  old directory another install's `XDG_STATE_HOME` can still point at.
- **An Include of this target's own file is written, and every managed
  Include matched and removed, in all of `includeSpellings`.** Git for
  Windows' MSYS ssh reads the same `ssh_config` and cannot follow a
  drive-letter Include; a writer or matcher that handles only `C:\…` breaks
  `git fetch` from a box, or leaves the `~/…` line behind. Resolve a field
  through `includeFile` before comparing it. Another install's line is not
  respelled (the note above).
- **Never write an Include path a Windows ssh reads from the current drive's
  root.** Windows OpenSSH reads every line of the file, including one written
  for another build: `/c/Users/…` is `C:\c\Users\…` to it, which any local
  user can create, and a config there runs its `ProxyCommand` as the user.
- **A new spelling of a managed Include is judged by every older CLI's stale
  rule.** An older CLI sharing the `ssh_config` finds no file at the literal
  new path and drops the line. Keep the spelling older CLIs read alongside
  it, so the line they take away is never the only one.
- **Every write of a project's managed config or known_hosts is restricted
  and locked.** Each is put through `target.restrict` once written — over an
  existing file `os.WriteFile` keeps the ACL an older CLI left, and an
  Included config ssh refuses fails every host in the user's ssh_config — and
  made under `sshConfigLockName`, since a write also re-keys other projects'
  configs and a read-modify-write without it can put back stanzas another
  command just replaced. (The key and its Windows mirror are not locked, since
  nothing reads one back to rewrite it, and each is restricted where it is
  written: the key through `privatefs.Restrict`, the mirror through
  `restrictFile`, ADR 0102 §1.)
- **Every edit of the user's ssh_config is made under `lockUserConfig`,** the
  lock beside that file, never only under `sshConfigLockName`: every install
  on the machine edits that one file, and each has its own state directory.
  Read the file under the lock, not before it — a body computed earlier (the
  uninstall's plan) puts back a file without the line another install added.

## Reading files a paste names

- **The box can write what gets pasted.** OSC 52 puts its text on the user's
  clipboard, and its screen is what the user copies from, so pasted text that
  leads to reading a file on this machine checks what is actually opened — an
  image by name and bytes (`clipimage.ReadFile`), on a local drive — and never
  trusts the text that named it. A `file://` link's fragment, a `.png` symlink
  and a Windows share path all led somewhere else. Paths a paste names are
  sent off this machine only once the person has seen them and said so (the
  files panel's drop waits for Enter, `tui/files.go`); an upload on the paste
  alone sent whatever a box had planted.

- A remote's URL path is decoded text. Render it through `terminalSafe` in
  credential consent, and reject controls before forming Git credential input:
  a declared repository can percent-encode OSC or CSI sequences in its URL.

- Retiring a command must preserve tests for shared live UI behavior. Rewrite
  fixtures using the remaining Git states instead of deleting the whole test:
  removing Apply's state initially removed the workspace-header refresh check.

## Writing what a box names on this machine

- **A name a box chose is written below a directory opened with
  `os.OpenRoot`, and claimed there before it is filled** (`DownloadFile`,
  `claimLocalName`, `copyarchive`). A check by path then a write by path lets
  a name or link reach past the directory, and a name checked free can be
  taken before the write replaces it.
- **Never into the home directory itself.** A box's file named `.bashrc` or
  `.profile` landing there is one the shell runs; a download goes to the
  downloads directory, made when it is missing.

## A discobox owed its delivery

- **A client decision about delivery keys on `sandboxOwedSource`**, never on
  `awaiting_source` or an inline `SourceDeliveredAt` / `PendingSourcePushes`
  pair. A discobox is owed its delivery while parked, failed, or being
  repaired (ADR 26-11-03-618 §1), and every place that decided by state, or by
  its own copy of the rule, let an ordinary push or a start through to one.

- **Escape decoded API errors before printing them.** Preparation failures can
  carry feature logs from the sandbox. `sandboxcreate.ResponseError` keeps the
  server's problem as a `ProblemError`, whose `Error` escapes its text
  (`displaySafe`) at the CLI boundary; a JSON escape becomes an active terminal control
  after decoding unless the decoded string is escaped again.

## A response that gains a body

- **Giving a body to a response that had none breaks this CLI against every
  older server, and on a write it breaks after the write took effect.** The
  regenerated decoder requires the new content type, and a server from before
  the change answers with none, so the call fails although the server did what
  it was asked. `explainUndecodable` explains only a *newer* server. Say so
  where the change is decided (a `!` commit, the PR), the mirror of
  `server/REVIEW.md`'s rule on removing a required field. Why: the archive's
  DELETE gained its purge-time answer this way (#1549), and against an older
  server `rm` reports a failed archive of a box it archived.

## A field kept for older clients

- **Before keeping a response field "for older CLIs", check that they could
  still read the response.** Response decoding is strict (ADR 0118), so a CLI
  generated before a field was added refuses the whole body over it, and the
  kept field reaches no older CLI at all. Say what a kept field is really kept
  for. Why: `displayName` was first kept for CLIs from before `name` and
  `activity` (#1462), which refuse those two fields before reading it.

## Public CLI reference

- Keep terminal help in a fenced text block when exporting Markdown: shell
  comments and heredocs otherwise become headings and HTML. Generate from the
  command tree without loading user tools or exposing machine paths. User tool
  declarations may contain private names and descriptions.

- File-copy preservation uses nanosecond timestamps on both stat responses and
  metadata requests. Set the canonical time-format extensions and exercise
  generated codecs: plain encoding/json time.Time fixtures hide ogen's default
  whole-second RFC3339 encoding and once let single-file -p lose precision.

- Check single-file copy streams against the stat size before publishing, even
  when HTTP reaches EOF without an error. The pool proxy can finish a chunked
  response cleanly after upstream revocation; runtime verification once showed
  curl succeeding with only 22 MiB of a 32 MiB file. Archive transfers already
  require their final checksum manifest; raw files need their extent checked.

- Every one-off stream requires an explicit exit status (`RequireExit`): a pool
  console command and a non-TTY exec alike. Interactive attach EOF means
  detach, so its default success cannot prove command completion, and a
  one-off stream without it exits 0 with truncated output when its stream is
  cut (#1831). Reading the exec's record afterwards is no substitute: a
  record that is not `exited` is not a success (`sandboxExecOutcome`).
- **An error built from an exec's record is escaped whole.** Its status,
  error and ID are the box's words, and a box can end a stream to make the CLI
  print them; run the composed line through `terminalSafe`, and put a box-chosen
  ID in a suggested command line only when a shell reads it as written (#1831,
  `execAttachError` before it).

- **A change to how a terminal attach ends reaches every caller of it.**
  `attachSandboxTerminal` and `copyTerminalInput` serve `attach`, `run`,
  and `admin terminal attach`/`create --attach` alike, and
  their stdin means different things: an attach command's is the caller, while
  `run . -` has already read the prompt from it. Make a new ending a per-caller
  option (`execAttachOptions.detachAtInputEnd`), and check `run`'s piped prompt
  before changing it for everyone — making EOF a detach for all of them once
  ended `echo prompt | discobox run . -` before the harness answered.
- **SIGHUP is not SIGINT or SIGTERM to an attach that outlives it.** A
  terminal attach detaches on a hangup (`client.Options.DetachOnHangup`),
  while INT and TERM are forwarded to the
  program in front. Do not fold the three back into one policy: it has moved
  twice already — all three ended the attach locally (0c5e9cc77, #1217), then
  all three were forwarded (50185c597), which ended the box's program
  whenever the caller's own terminal closed (#2352).

## Observing a terminal

- **A terminal observe does not wait out a start; the command does.** The
  screen, wait and events routes are observes (ADR 26-10-12-711 §1): refused
  while the discobox is not running, with whatever the refusing hop says —
  the pool's 404 "sandbox not found" for a box it has not made, the agent's
  409 for a primary terminal it has not started yet, which lasts past the box
  first reading `running`. A command that waits on one reads the box when
  refused and waits only through `starting`/`repairing` (`awaitTerminalBox`)
  and that 409 (`primaryTerminalNotUp`), within its own limit; it never
  starts a stopped box (#1198). A command that only reads one (`capture`)
  reads the box when refused too (`refusedTerminalBox`), and says a
  `starting`/`repairing` box is still in that state rather than pass on a
  refusal that tells to start it (`captureRefused`, #1711). Advice in a
  refusal follows the box's state on the server too (`SandboxNotRunning`): fix
  wrong advice where it is written, not in one client. A wait on a terminal whose program exited in this boot
  answers exit. The agent's 409 can mean a primary lost with an earlier
  boot or a primary that has yet to start. A restarted box lists its last
  run's primary, lost, until the new one is up. Retry the 409 within the
  grace period. The pool's 404 is
  plain text, which the transport returns as an error (`plainStatusError`),
  not a response: tests serve it that way, and serve the 409 after
  `running` rather than accepting the call the moment the box reads running.
- **`wait` rides out a pool it cannot reach, and only that.** It retries,
  1 s backing off to 5 s within `--for`, on a hop that never reached the
  pool (`poolNotReached`: a plain-text 502/503/504, the server's JSON 502
  "the discobox's pool could not be reached", or its 409 "sandbox pool is
  not reachable", which comes while the pool still reads ready), and on a 409/502/503/504 while
  the box reads running on a pool that is not ready (`awaitTerminalBox`'s
  `poolDown`). Never retry the agent's own JSON 502/503 from a ready pool:
  it answered, and its answer is the result (ADR 26-12-02-200 §6). A box
  that reads stopped is refused at once, whatever its pool reads: a pool
  reads `registering` for every agent replacement, not only a restart that
  stopped boxes, and a restart is recorded before its new agent can report
  a box stopped.
- **Text a box wrote is never where a program reads its options.** Passing
  it as an argument rather than splicing it into a script is not enough: a
  box's title starting with `-` is an option to `osascript` (`-e` runs it as
  a statement, on the user's machine). Put it after `--`, or behind a fixed
  first argument (`desknotify`'s `osascriptArgs`).

- Bearers read from a token file must stay out of Git command arguments and
  debug traces. Pass the credential through child-only Git config for the
  Discobox transport, with redirects disabled, and clear both token settings
  for child tools aimed at another server.
