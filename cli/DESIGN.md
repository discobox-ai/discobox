# CLI Design

The CLI module owns the `discobox` command implementation and talks to the
control plane through generated root-module API clients plus a few handwritten
transport helpers where OpenAPI does not model the stream.

## Package Map

| Package/path | Ownership |
| --- | --- |
| `cmd/discobox` | Binary entrypoint. |
| `internal/cmd/discobox-docs` | Offline public CLI reference exporter; see [the import contract](../docs/public-import.md). |
| `cmd/discobox-clipwatch` | The Windows clipboard helper the Linux CLI carries and runs from WSL (`internal/clipwatch`). Windows only. |
| `internal/cli` | Cobra command tree, output formatting, local server resolution and auto-start, console API adapter, and the attach transports and policy layered on `pkg/execstream/client`. Staging itself is the root module's `serverstage`. |
| `internal/sandboxcreate` | UI-independent client-side sandbox request preparation and creation, including prompt options, source resolution, workspace snapshots, environment/secrets, local user identity, and source push delivery; also the one mapping of an API error response to an error (`ResponseError`, keeping the server's problem as a `ProblemError`), which every command uses. See [`internal/sandboxcreate/DESIGN.md`](internal/sandboxcreate/DESIGN.md). |
| `internal/sandboxgit` | The client's git transport to a sandbox: the worktree and origin repository URLs the control plane proxies, bearer-token auth on those requests, and the client-side ref names that record what has been sent. Shared by create and push; owns Git authentication execution policy and process-tree cancellation for source ref lookup, delivery and lending. |
| `internal/sandboxpush` | `discobox push`: sending a local source's commits into the origin on its pool that its sandbox fetches from, under a lease (ADR 0058), and resolving locally whether there is anything to send (ADR 26-09-05-008). A remote source's refresh is `sandboxcreate.RefreshSource`, beside the create's remote delivery it reuses. |
| `internal/origin` | Resolves the client host a sandbox is created from, and a directory's project root (its repository root). Host identity itself is shared, in the root module's `internal/hostid`. |
| `internal/gitunborn` | A repository with no commits: whether HEAD is unborn. Used by create (ADR 0083). |
| `internal/tui` | The `discobox console` window: Bubble Tea presentation and interaction state, expressed against its own `DataSource` interface. See [`internal/tui/DESIGN.md`](internal/tui/DESIGN.md). |
| `internal/signin` | The provider logins a harness bundle declares, run in this process for `admin harness login` and the console (ADR 26-12-15-359 §2): `pkce-paste`, `device-code` and `codex-device-code`, with every URL, client and scope from the declaration and nothing per provider. `Run` shows the account and every host it reaches, and asks before it opens a page or sends a request; a verification page on a new host is asked about again. Its HTTP client follows no redirect, takes no proxy from the environment and refuses at dial time an address that is not public (`pkg/publicaddr`). The CLI keeps no list of approved hosts: the person's confirmation is the approval. |
| `internal/portforward` | Frontend-independent dynamic port forwarding: local TCP listeners and UDP sockets kept in sync with a remote's announced ports, over a caller-supplied dialer. |
| `internal/lifetime` | How long a binding lasts, said the way people say it: the presets an approval offers, the words every length-of-time flag parses (`Flag`: `--for`, `--ttl`, `--max-binding-ttl`, `--expires-in`, and `--since` counting back), and how one is read back, with the time a live one has left (`Left`: to the second in its last minute, so it never rounds to the zero that reads as forever). Owned here because the window's picker and the flags have to mean the same thing by "1 week", and `secret bind`, `secret bound` and the window the same thing by "20 seconds left". Zero is forever. |
| `internal/bytesize` | A size in bytes, said the way `docker run --memory` takes one (`512m`, `8g`, `8GiB`): `Parse`, behind the CLI's size flags (`byteSizeFlag`) and the console's pool size fields alike. Owned here, outside `internal/cli`, because the window cannot import that package and has to mean the same thing by `8g` as the flags do. |
| `internal/apiroute` | A secret route between the API's shape and `secretroute.Route`, the one reading of a route (ADR 26-10-27-880 §4). The CLI and the console parse, print and edit routes as `secretroute.Route`; this is the one place the two shapes meet, so a field added to a route is carried in one place. |
| `internal/requestrole` | How a credential request's policy files are shown to the person answering it (ADR 26-11-02-022 §3), shared by `secret request get` and the console's request card: grouped by document digest, never by the name the asking discobox gave them, each beside a summary worked out from the routes the server resolved — hosts, methods, path patterns with wildcards marked, GraphQL operations, MCP tools — and marked when two documents share a name or an argument narrows nothing. Plain text: the caller escapes it. |
| `internal/secretenv` | The variable a binding that names none is delivered in: the secret's name upper-snaked (`github` is `GITHUB`, `npm-token` is `NPM_TOKEN`). Shared by `--bind`, `secret bind` and the console's binding form, so the three agree on which variable a secret lands in. |
| `internal/refreshcmd` | Running the command a token suggests for its renewal (ADR 26-09-25-122): an argument vector split as a person types it, run with no shell, no stdin, a deadline, and a bound on output, printed value trimmed. Shared by `discobox secret refresh`/`create` and the console's data source, so the command a person was shown is run one way everywhere. |
| `internal/clipimage` | What a paste means on this machine: the OS clipboard's image (osascript, wl-paste/xclip, PowerShell from Windows and WSL), the image files a pasted path names, and the local files a paste names for the files panel's drop. The console carries them into a discobox. |
| `internal/clipwatch` | Keeping up with the Windows clipboard while the console is open — in process on Windows, through the embedded `discobox-clipwatch` helper (installed under `%LOCALAPPDATA%\discobox\bin\<digest>`, the other builds' copies pruned) on WSL — so a dictation tool's Ctrl-V is answered with the text it pasted before it puts the clipboard back. Event-driven (`AddClipboardFormatListener`), idle at zero CPU. |
| `internal/winlsp` | The Winsock LSP category Windows keeps for an executable (`WSCGetApplicationCategory`/`WSCSetApplicationCategory`) and starting a program elevated through UAC (`ShellExecuteExW` with `runas`), for `discobox admin server lsp-exempt` (ADR 26-11-24-372). Windows only, but for the `LSP_SYSTEM` bit. |
| `internal/wsl` | The questions only Windows can answer when the CLI runs in a WSL distribution: whether it does, `wslpath` either way, where a Windows program is (PATH, or its fixed Windows path when the distribution does not inherit PATH), and a Windows environment variable through `cmd.exe`. Every package that crosses into Windows from WSL asks through it. |
| `internal/termguard` | Putting the terminal back when the console dies holding it, and saying why: a second process (`discobox admin console-guard`) on a lifeline pipe, plus the runtime's crash output sent to a temporary file it names. See below. |
| `internal/github` | Reading a GitHub issue or pull request as its page shows it — the issue, its sub-issues, its whole timeline, and for a pull request (an issue to this API, so the same read) its branches, reviewers, review threads and checks (`pull.go`) — commenting on one, closing or reopening it, and merging a pull request (by one of the ways its repository allows, naming the head commit that was read), over the REST API as the person at this machine (`GH_TOKEN`, `GITHUB_TOKEN`, then `gh auth token`; anonymous with none). A re-read of an issue nothing has happened to is one request — its `updated_at`, trusted for ten minutes with a token, since a reaction does not move it — and with no token an issue is read at most every five minutes (`AnonymousRefresh`): GitHub allows 60 anonymous requests an hour. An open pull request's checks are the exception: a check finishing moves no `updated_at`, so with a token they are read again on every re-read that is otherwise answered from the last one, and so is whether it can merge (`mergeable_state`), which moves with the base branch. With no token neither is: the re-read stays one request, and GitHub answers "unknown" to a reader it does not know, so a full read does not wait for that answer either. The checks are also not the pull request — a token that may not read them leaves the page without them, a failed read of them leaves the ones known, and a list that is not whole says so (`ChecksPartial`). A read the person asked for (`full`) is always a full one. It also owns which command is this machine's gh login (`LoginCommand`, `LoggedIn`): the credential dialog offers it for a GitHub request, and a credential stored from it keeps that command as what renews it (`tui_credentials.go`). The console's issue tab is its one reader of GitHub; the data source (`tui_issue.go`) turns its answers into the console's own types, making every string safe to draw on the way, since anyone who can comment on an issue writes them: names, paths, branches and diffs with `terminalSafe`, and what is written to be read (titles, bodies, commit messages) with `pageSafe`, which drops a page's invisible break hints and keeps the joiners an emoji sequence is made with. A pull request's files changed are not read from GitHub at all: they are discobox-review run in the discobox (`PullReview`, in `tui_terminal.go`), between the two commits the tab read. |
| `internal/hostskill` | The embedded skill for the agent on the user's machine, and the audience marker shared by its installer and sandbox creation. See [Host agent skill](#host-agent-skill). |
| `internal/clientconfig` | `client.yaml`, this client's own configuration file: its settings, loading, the in-place edit of `run.skills` that `discobox admin skills` makes (ADR 26-10-14-894 §3), and the generated reference and schema (ADR 26-10-09-389). See [Client Configuration](#client-configuration-adr-26-10-09-389). |
| `internal/attention` | The one rule for when a discobox has started waiting on its person (ADR 26-12-02-939 §1): an approval request ID or a refusal (`RefusalName`) the consumer has never seen on that box (nothing is forgotten while the box exists, so a short read makes nothing new again). Shared by `discobox notify` and the console's bell so the two announce the same things. |
| `internal/desknotify` | Raising one desktop notification: freedesktop's `Notify` on the session D-Bus (Linux), Notification Center through `osascript` (macOS). Windows has none yet (ADR 26-12-02-939 §3); a caller falls back to the terminal bell. |
| `internal/keys` | The leader: its default, its `DISCOBOX_LEADER` override, normalization, and the bytes a raw stream matches it as. Owned here because the console's panes and a plain attach must reserve the same key. |

## UI Dependency Direction

- Keep reusable sandbox creation workflows out of `internal/cli`; place them in
  `internal/sandboxcreate` so Cobra and console adapters consume the same behavior.
- `internal/tui` must not import `internal/cli`. It owns presentation state and
  frontend contracts only; API and terminal adapters belong outside it.
- `internal/cli` may adapt generated API clients and terminal transports to the
  console's interfaces, but must not become the owner of logic shared by frontends.
- **The command that makes a discobox is `run`, and `new`, `create`, `r` and
  `n` are its aliases.** It is one registration (`newRunCommand`), and help
  lists every spelling: each is what somebody reaching for "make a discobox"
  types, and none is going away. Only `run` is taught — help, examples, hints,
  the console's preview, the skills and the commit messages a create writes.
  The in-box skill and the in-box `discobox` it teaches ship in the same
  platform bundle, so a box's skill always matches its CLI. A client from
  before `run SOURCE` reads the skill's `discobox run . '...'` as a prompt
  starting with `.`; only the command's name carries back that far.
  `client.yaml`'s section is still `new:`,
  because it is persisted configuration. See [ADR 26-10-23-600](../docs/adr/26-10-23-600-the-cli-is-spelled-one-way-run-takes-its-source-and-only-commits-go-in.md), which reverses
  [ADR 0133](../docs/adr/0133-the-command-that-makes-a-discobox-is-new.md)'s `new`.
- **Only `run` makes a discobox.** The root registers none of its flags, so
  `discobox -p '...'` or `discobox -d` is an unknown flag, and `Execute`
  (`withRunFlagHint`) adds a line pointing a flag `run` takes at `discobox run`.
  `run`'s prompt is the words after it, or `-p`/`--prompt` for one argument;
  examples lead with `discobox run . '...'`, and no example may spell a form that
  is gone. `-p` is therefore not `--project`'s shorthand: `--project` is
  persistent and would reach `run`, so it has a long form only. See
  [ADR 26-09-25-027](../docs/adr/26-09-25-027-only-new-makes-a-discobox.md),
  written when the command was `new`.
- **An entire prompt of `-` is composed before creation.** With terminal
  stdin, `tui.ComposePrompt` opens an inline multiline field on stderr (also for
  `-d` and `--raw`): Enter (or Ctrl-D) submits, Shift-Enter and the other
  modified Enters add a newline, Esc/Ctrl-C cancels,
  and Alt-E uses the console's external editor round trip. With nonterminal
  stdin, the prompt is read verbatim as one argument, retaining newlines.
  Empty or whitespace-only input cancels before creating anything. `-` among
  other prompt words and JSON request prompts remain literal.
  Esc confirms before discarding any nonempty buffer; `y` discards, `n` or
  Esc returns to editing. Ctrl-C cancels directly.
  The field starts at two rows, grows with wrapped content up to the terminal
  height, then scrolls; leaving the composer removes its rows.
- **The interactive window is `console`, with alias `c`.** It was `tui` first, so `tui` is
  registered a second time, hidden (`hiddenSpelling`):
  not an alias, since cobra prints aliases in help and `tui` is not taught.
  `internal/tui` keeps its package name.
- Bare `discobox` prints help in terminals, pipes, and scripts. Open the
  interactive window explicitly with `discobox console` (`App.runConsole`).
- **Words after the bare command are subcommands, not a prompt.** A prompt is
  words and a misspelling is a word, so nothing can tell the two apart once
  they share a spelling — a prompt goes after `run`, and the words at the root
  name commands. The root's `Args` is `rootArgs` (`internal/cli/root.go`):
  `discobox lst` reports `unknown command "lst"` and suggests `ls`, and a word
  past a `--` is refused naming `discobox run` with the words. Cobra's own
  check does not run under `TraverseChildren`; see
  [Where a Global Flag Is Parsed](#where-a-global-flag-is-parsed). See
  [ADR 0100](../docs/adr/0100-the-prompt-is-a-flag-and-the-root-takes-no-words.md),
  which supersedes [ADR 0089](../docs/adr/0089-the-bare-command-is-a-run-and-costs-unknown-command.md)'s
  trade on that point; `run` keeps its trailing prompt, where the name in front
  of the words says what they are.
- `discobox version` is an ordinary subcommand (`newVersionCommand`,
  `printVersion`), listed under Other beside `--version`, because anything
  driving the CLI without reading its help reaches for both spellings of a
  version. Both print this client's version and
  the server's, which is asked for on its health endpoint
  (`endpoint.ProbeHealth`) with autolaunch off: a server that does not answer is
  `unavailable` and the command still succeeds, and none is ever started to
  answer. When nothing is listening on the local endpoint
  (`endpoint.ListenerGone`), the line also says why (`localServerHint`): not
  downloaded yet, or there and not running, with what downloads or starts it
  under this invocation's autolaunch setting. Which of the two comes from the
  same decision `resolve` acts on (`serverResolver.choose`, read by
  `needsDownload`), and nothing is downloaded or written to answer it. No hint
  for a remote server; for a probe that timed out, was refused permission, or
  was answered by something that is not a Discobox server, since something is
  there; or for a build with nothing to stage from, where "stage it" would send
  somebody to a command that fails. The client's line is written first, before
  the server is asked. Under `-o json` the answer is one object written once
  the server has answered, `{"client": …, "server": …}`, with `server` null
  when none did (and no hint) and left out under `--client`; any other `-o`
  value is the text, since the root's validation of it is skipped (below). The
  wait for the server's is bounded at five seconds around the whole attempt
  rather than the request alone, because over iroh preparing this machine's
  identity and binding the transport happens on a context of its own and is most
  of that wait — this dials exactly as any other command that reaches a peer
  does, identity file included. `--version` (and `-v`) is therefore the root's own
  flag rather than cobra's, whose template cannot make a request. Neither runs
  the root's validation — the subcommand carries its own `PersistentPreRunE`,
  and the root's returns early for the flag — because what somebody diagnosing
  a broken environment asks first is what they are running, so a leader key the
  environment spells wrong must not be what stops them hearing it.
- `discobox configure` is the same console opened on its harnesses screen
  (`tui.WithHarnesses()`), not a window of its own. See *Harnesses*.
- `discobox run` and `discobox attach` are the same console, opened on one run
  (`tui.WithRun`) and on one discobox (`tui.WithAttach`), not a terminal stream
  on the caller's screen. What run creates is a machine with terminals,
  services and ports on it, and the workspace screen is where all of that
  already is; a second, poorer view of the same session is the thing to avoid.
- **`discobox run` hands the window its request and the window makes the
  discobox** (`App.runWindowRequest` → `tui.WithRun` → `Model.runRequest`). It
  takes the path Enter in the prompt takes, so a question still open — where
  to cut from, or whether to copy a directory in no repository — is the
  window's own dialog and the wait is the window's own screen —
  which is the point: one flow, asked and drawn one way, however the run was
  started. The flags are still parsed on this side first
  (`sandboxcreate.ParsePromptOptions`): a flag that contradicts itself is the
  command's error to report, on the terminal, before a window opens over it.
- **`run SOURCE [PROMPT...]`: SOURCE is the first argument, and only a run
  with none is asked one** (`tui.WithRun`'s `askSource`: no arguments, no
  `--no-source`). Which argument is SOURCE is decided by position and
  `--no-source` alone, never by what an argument looks like; one that names
  no directory is refused with the reminder that SOURCE comes first
  (`runSourceArgument`). The window opens on the create card, holding every
  flag given; turning it down ends the command with an error, since nothing
  was made. With nobody to ask, SOURCE is required (`errRunNeedsSource`), and
  a `--from-json` request names it as `"source"`.
- **Source and directory-copy questions require a terminal** (`canAskInline`, which
  is `canOpenWindow` plus a terminal stderr for the picker to draw on). One
  test decides it for both questions — the source, and copying a directory in
  no repository — so a run either asks both or neither: in the window, or
  inline for `-d` and `--raw` (`askRunSource`, offering what the card offers,
  via `projectSources`). Piping stdout disables those questions, unless a
  program drives the run with `--machine`: then both are asked of it as
  events (`canAsk`), whatever the streams are. The
  [inline harness picker](internal/cli/DESIGN.md#harness-selection-for-inline-runs)
  uses stdin and stderr. The
  [sign-in offer](internal/cli/DESIGN.md#the-sign-in-a-run-offers) follows it,
  under `canAskInline`. Uncommitted work is never a question for `run`:
  `--include-dirty` is off unless given (see "Uncommitted Work at Create").
- Such a window *is* the attach on what it opened or made, so leaving it leaves
  the window: the leader's `d`, and the primary session ending, close it
  (`Model.exit`) rather than falling back to a list nobody asked for, and an
  attach that never came up ends the window with its own failure, which
  `tui.Run` hands back as the command's error. Detaching still leaves every
  session running.
- `--raw` creates the discobox on this side and streams its terminal: for a
  pipe, a recording, or a terminal to keep as it is. It is also what a run or attach with no terminal to draw a
  window on gets (`canOpenWindow`), and
  what `-d` implies — it prints the discobox on stdout, which a window would be
  sitting on.
- `discobox attach` fetches the sandbox record before either way in, and
  refuses a discobox archived by intent there, naming `discobox admin box
  unarchive`: the server would refuse the attach only once the window was
  open. The window is opened on that record rather than on the id, so the
  attach starts without waiting for a listing to come back. The window follows
  the server from there (`Model.currentBox`).
- `discobox attach` run inside a discobox, naming that discobox, says it is
  already there before asking the server (`refuseOwnSandbox`): the server's
  refusal of a discobox without API access advises turning that access on,
  the wrong advice for someone who forgot where they are typing. Only what
  names it for certain without the server counts: its full ID (`sbx_` or the
  hostname's `sbx-`), bare, in a `discobox:///` address, or in an address whose
  server is the one `DISCOBOX_ADDRESS` names, matched against the sandbox
  config (`App.ownSandboxID`). A short ID, a name, a pick, or an address on
  another server goes to the server as before.
- `DISCOBOX_LEADER` sets the prefix key, normalized by `keys.NormalizeLeader`:
  a bare letter is taken as Ctrl-that, since a leader that is not a chord would
  be a character you could never type; `alt+` (or `meta+`, `option+`) a letter
  is the other chord. Only a letter is accepted because the leader has to
  survive being turned back into the bytes a terminal sends (`keys.Sequence`:
  Ctrl-x is one control byte, Alt-x is Escape then x).
  `discobox console --leader` overrides it for the console; nothing else takes a flag.
  It is one key for both the console's panes and a plain attach's detach chord.
- Attach and shell are terminals rather than commands, and are drawn inside the
  window by the `termpane` module. A discobox's sessions come through
  `OpenExec` (an existing
  exec) and `NewShell`/`NewTerminal`/`NewTool` (a new one), all of which end in
  `openFramedTerminal`: `framedTerminal` (`internal/cli/tui_terminal.go`)
  presents the reconnecting, replaying framed exec attach as the byte stream a
  pane draws. The primary terminal is the virtual primary exec id and needs no
  start — the agent resolves the sandbox's current primary terminal and
  relaunches it if it has stopped. A shell creates a new interactive TTY exec,
  the same one `discobox exec` with no command runs; every new session carries
  `COLORTERM` and `NO_COLOR` from this terminal (`paneTerminalEnv`) so the
  sandbox knows how much color to use. `TERM` is deliberately not forwarded: the
  terminal on the client side of a pane is an emulator, not the user's, and the
  sandbox's own `xterm-256color` default describes it — a forwarded
  `xterm-kitty` names a terminal the sandbox has no terminfo for. A created exec
  is not a running one: it is started only after the attach is up
  and sized (`newSandboxSession`), the order `attachSandboxExec` uses. Started first, its opening
  output would go out before anything was listening. `TestPaneTerminalsE2E`
  (opt-in, `DISCOBOX_PANE_E2E=1`) is what catches the omission, since a pane
  attached to an unstarted exec draws an empty screen forever with no error.

## The Console Leaves the Terminal as It Found It

The console must not leave the terminal broken, however it ends. Bubble
Tea restores it on every exit it sees, but not one it does not: a panic on a
goroutine it did not start (its own renderer and input reader included), a
runtime fatal error, `os.Exit`, SIGKILL. `runConsole` therefore starts
`internal/termguard` just before the window opens: the same binary re-run as
`discobox admin console-guard`, which saves the terminal's modes and waits on
a pipe only the console writes. A proper exit writes a byte before closing
it; a pipe that closes without one is a console that died, and the guard
writes every reset Bubble Tea could have needed, restores the modes, and
names in one line the temporary file holding the crash report
(`debug.SetCrashOutput`, tracebacks of every goroutine) that the alternate
screen swallowed. The report is named rather than printed: it runs to a
thousand lines, and on screen it would scroll the rest away. With no report,
the guard still says why where it can. SIGHUP is the one catchable signal
that ends a Go program without a trace and that Bubble Tea leaves alone, so
the console catches it, writes its name down the lifeline, and re-raises it.
On Linux the guard polls its cgroup's `oom_kill` count and blames the
out-of-memory killer for a rise within a poll of the death: the cgroup may be
a tmux server's or an ssh session's, shared with other panes. Where that count
can be read, what is left is a SIGKILL from another process or an exit that
skipped `Release`, and the guard says so with the `bpftrace` line that shows
the next sender; elsewhere it says only that the console was killed without
warning. A kill that takes the whole cgroup (systemd-oomd) takes the guard
with it, and nothing is said. Bubble Tea's own panic recovery stays on:
a panic it recovers ends `Run` normally, so the terminal is already back and
an in-flight push still finishes (`waitForPushes`); the guard is for the
deaths nothing in the process can catch. The guard is a child rather than a
supervisor so nothing the command did before the window is run twice; the
cost is that the shell gets the terminal back as the guard does, which the
guard wins in practice because the kernel closes the pipe before it tells
the shell, and survives otherwise by ignoring SIGTTOU/SIGTTIN (and SIGHUP,
which a console that led its own session sends it by dying).

## The Key That Dials Is Not the Key That Is Enrolled

A CLI process dials with a key it generates at startup and never writes down,
and proves the identity an operator enrolled by presenting a certificate for
that key (ADR 0104). `irohTransportKey` (`internal/cli/peer_identity.go`)
makes the transport key and hands it to the endpoint with the enrolled one as
`IrohConfig.Issuer`. The endpoint signs a fresh certificate on every dial and
sends it on its own stream the moment a connection is up. A certificate expires
(`endpoint.PeerCertLifetime`) and the server checks that only at admission, so
one signed at startup would refuse a long-running console's first redial after
it lapsed.

The enrolled key is what an operator sees: the file under `<state>/iroh/`, the
value `discobox admin peer id` prints, the thing `discobox admin peer add`
enrolls. It is the certificate's issuer, not the address this client dials
from.

The split exists because one key cannot do both jobs. A relay keeps **one
active connection per endpoint ID** and hands the newest one all inbound
traffic, so discobox processes on one machine sharing one identity would take
the relay slot from each other. That is invisible while direct paths carry the
traffic, and bites the moment everything is forced back onto the relay at once,
which is exactly what a server restart does: every direct path dies, and hole
punching needs the relay to rebuild them. The processes would then starve each
other mid-handshake and none of them would reconnect.

The ALPN carries the negotiation. A client that has a certificate dials
`discobox/http/1+cert`; one that does not dials `discobox/http/1`; a server
serves both. So a client without certificates is admitted by its own endpoint
ID with no stream read, and a certificate-carrying client meeting a server
without certificate support is refused at the TLS layer — an unambiguous "this
server has no certificates" rather than a misleading "not enrolled".

## The Endpoint Owns the Connections, the App Owns the Client

A process's **QUIC connections to a peer are its iroh endpoint's**
(`IrohEndpoint.acquire`, `pkg/endpoint/iroh_transport.go`): usually one, more
only while one is busy, and every round tripper to that peer opens its streams
on them. They are the endpoint's rather than a round tripper's because round trippers are built freely: a connection per
round tripper was a connection per request, and a console polling every two
seconds for hours opened tens of thousands from one endpoint until new connects
stopped resolving. A dead connection is replaced by one dial that every request
waiting on the peer shares; the dial runs on its own, bounded
(`irohDialTimeout`), and each request waits for it only as long as its own
context allows.

A peer grants a connection a fixed number of concurrent streams (iroh's
default is 100) and a stream past that waits, while a console's streams
include long-lived ones — every attached pane, the event stream, each
connection through a port forward. So past `irohStreamsPerConn` open streams
the endpoint dials the peer another connection, and closes the extra one once
its streams have all ended. Opening a stream is bounded too
(`irohStreamOpenTimeout`); a connection that does not grant one within it is
retired — given no new streams, closed when its open ones end — and the stream
is tried on another.

An `App` builds its HTTP client once and reuses it for every request
(`httpClientWithAutoStart`), as it keeps the resolved server: a client built
per request would leave each earlier one's idle streams open on the shared
connection until they timed out. Configuring the transport again on a second
build sets iroh's own tracing only the first time, because iroh refuses a
second call (`SetIrohLogging`).

The server's API is under `/api`, and older registered servers do not serve it
there. Until the CLI and console can assume a server does, they send what an
older one serves: `newServerAPIClient` takes each generated operation's
published path to the legacy or root path it had
(`pkg/serverroutes.OlderServerPath`), and hand-built streaming and upgrade
requests use those paths directly. An operation newer than `/api` has no older
path and is sent as published. A server that serves `/api` answers every one of
these.

## A Client Remembers Where a Server Answered

`peer_addrs.go` keeps one entry per peer under `<state>/iroh/peer-addrs.json`:
the socket addresses that peer turned out to answer on. They are offered back on
the next dial through `IrohConfig.Locate`, and recorded through
`IrohConfig.Reached`, which the transport calls with the direct paths of a live
connection.

It exists because discovery publishes a peer's **relay and nothing else**. A
client holding only a peer ID must therefore reach the server through a relay
before hole punching can build a direct path — and that bootstrap is the whole
connection budget when the relay is having a bad day. Measured against one
server: 5.9s per round trip through the relay, 4ms dialling the same server at
its address, and a 20s connect deadline that two relay round trips do not
reliably fit inside.

The memory is a hint, and the design follows from that:

- It is offered **beside** discovery, never instead of it. iroh dials every
  address it is given at once, alongside the relay, and takes whichever answers
  first, so a wrong entry costs a probe nobody waits on. Verified: a peer dialed
  with a dead address still connects, in 1.07s against 5ms for a live one.
- It is read from the live connection, not from what the server advertises. A
  server publishes every socket it bound — Docker bridges, loopback, VPN
  addresses — and which of them this client can route to is a fact about the
  client that only a connection answers.
- It is recorded by watching the connection, not on a request. A connection
  starts relayed and moves to a direct path only once hole punching succeeds,
  a relay round trip or two after the handshake; the first stream opens before
  that, and every later request reuses it. So the transport polls the new
  connection's paths (`watchPaths`, bounded) and reports the first direct one.
  A command that exits before then learns nothing and spends nothing.
- The path carrying traffic is recorded first, so the per-peer bound never cuts
  off the one that worked.
- Entries expire (`peerAddrsLifetime`) and are bounded per peer and in total. An
  unchanged entry is rewritten once a day (`peerAddrsRefresh`), so a server
  that stays put is not expired for it.
- An entry that does not parse is dropped on read: the memory may only add
  candidates, never fail a dial.

A server restart is the case that hurts most: it kills every direct path and
forces every client back onto the relay at once — the stampede described in the
section above. A remembered address is what lets a client skip that queue, so
the server asks for the same UDP ports on every start (see
[server](../server/DESIGN.md#the-port-survives-a-restart)). When it cannot get
them, every entry is wrong at once, and the cache re-learns the address from the
first connection that gets through.

## CLI State Directory

`cliStateDir()` (`internal/cli/statedir.go`) is `<state>` throughout this
document: the picker's memory, the console's unsent prompts, this machine's
iroh identity (`<state>/iroh/id_ed25519`, whose peer ID `discobox admin peer id` prints
and an operator enrolls), the SSH identity, and the generated per-project
`ssh_config` files. It is `<discobox state>/cli`, a sibling of
`<discobox state>/server` where staged server versions live
(`stagedServerRoot()`): what is staged there is another program, and the CLI is
only what fetched it. `<discobox state>/images`, beside both, is the image cache
that server's images are staged into (`stagedImagesRoot()`, ADR 0113). It is state the CLI derives,
not configuration anyone edits, so it follows each platform's convention for
that — `$XDG_STATE_HOME` or `~/.local/state` on Unix, `%LOCALAPPDATA%` on
Windows, which is the local one rather than the roaming `%APPDATA%`: an SSH
identity belongs to a machine, and a path to a generated config on this disk
means nothing on another. `XDG_STATE_HOME` overrides it everywhere, Windows
included, because nothing there sets it by accident.

Everything created under it goes through `ensureStateDir`, which creates the
directory *and* restricts it to this user. The two are one step because a mode
is not a permission on Windows: `os.WriteFile(path, data, 0600)` sets the
read-only attribute at most and never writes an ACL, so a file lands with
whatever its parent grants — and a profile that grants a group anything grants
it on every private key written underneath. `privatefs.Restrict`
([`internal/privatefs`](../internal/privatefs))
replaces the inherited list with this user, SYSTEM and
Administrators, and takes ownership; on Unix it is a no-op, because the mode
bits already said it. Files are restricted individually as well as inheriting
from the directory, since a file may predate its directory's restriction.

This is not cosmetic: OpenSSH refuses to read a config, a `known_hosts` or a
private key another principal can reach, and reports only "Bad owner or
permissions". `privatefs.Check` in the tests checks the real thing on each
platform — the mode on Unix, the owner and every ACE on Windows.

The JSON memories under it — `recent-selections.json` and `console.json` —
are written by `writeStateFile` (`internal/cli/statefile.go`) through a
temporary file beside the target, so a crash mid-write cannot leave a reader
parsing half a file for the rest of the install's life. Each is best-effort on
every read and write: a missing, unwritable or corrupt file costs the
convenience and never the command.

- `console.json` (`internal/cli/consolestate.go`) is the console's memory,
  one of each on this machine whatever directory a window opens in (ADR
  26-10-20-596): the composer's unsent prompt (`tui.Session.Draft`,
  `DataSource.SaveDraft`), the header's server, folder and tag filters
  (`Session.View`, `SaveView`), and the source the last create was cut from
  (`Session.LastSource`, `SaveLastSource`). Each save rewrites one field and
  keeps the rest, serialized across processes by `console.lock` beside it
  (`acquireFileLock`, as the server registry's lock is). A prompt past the cap
  is cut on a rune boundary — a state file is not where a pasted log belongs.

## Client Configuration (ADR 26-10-09-389)

`internal/clientconfig` reads `<XDG config>/discobox/client.yaml`, or what
`DISCOBOX_CLIENT_CONFIG_FILE` names (empty reads none), through the root
module's `configfile` — the same tag-driven strict decode, reference and schema
as the server's `server.yaml` (ADR 0096). `cli/generate.go` emits
`cli/config.schema.json` and `cli/client.example.yaml`. A client reading the
default path that finds nothing there (`clientconfig.MissingDefault`) rewrites
`client.example.yaml` beside it, whenever it reads the configuration and when
the console starts (`refreshClientConfigExample`). Nothing is written beside a
path the variable names: that location is the user's own.

- **Read on use, every use.** `loadClientConfig` runs where a setting is
  needed — never at startup, so a command that takes no setting never fails on
  it — and again on every create, so a console left open sees the file as it
  is now, a fixed typo included.
- **A setting is a flag's default.** `newSkills` resolves `--skills` and
  `--user-skills` against `run.skills` and `run.userSkills`: a flag given (or a
  `--from-json` field present) replaces its setting whole, and one not given — nil
  — takes it. `discobox run` resolves before a window opens, so a file that
  does not parse is reported on the terminal; `RunRequest` carries the flags
  as given and the console's create resolves again, which is how the create
  card's skill rows, left alone, get the configured ones (its User skills row
  says "as configured" until it is set either way).
- **Paths in the file are the file's.** A relative directory is relative to the
  file's directory and `~` is home, resolved at load. A `run.skills` entry that
  names a repository (`sandboxcreate.ParseSkills`, the same reading `--skills`
  gets, with a shorthand judged against the file's directory) names a skills
  source, not a path, and is kept as the URL it stands for; one whose
  `//PATH` or `@REF` is refused is kept as written, so the create refuses it
  naming it and `skills rm` can still read the file (ADR 26-10-15-664).
- **`run.skills` is written by `discobox admin skills add` and `rm`**
  (`clientconfig.AddSkill`, `RemoveSkill`). The edit goes through the file's YAML node tree, so its comments and other settings
  stay; a missing file is created; a file that does not parse is refused rather
  than written over; and what is written is decoded as `Load` decodes it before
  it replaces the file, through a rename. A directory is written absolute,
  since one relative in the file is relative to the file. An entry is matched
  as a create reads it, so `./team` in the file is the absolute directory it
  names.
- **`new:` is read as `run:`.** The section was named after the command when
  it was `discobox new`, and a file written then still says so: it is decoded
  through a shape that takes `new:` into the same section (`decode`), an edit
  renames the key in place (`renameLegacySection`), and a file naming both is
  refused. The schema and the example teach `run:` alone (ADR 26-10-24-254 §4).
- `admin box create` does not read it: that command infers nothing locally.

## Project Skills (ADR 26-10-14-894)

A project's skills sources are skills repositories on its server that every
discobox of the project gets. The server keeps the list and never adds it to a
create: the client pins and delivers every source, so the client copies them
in. `projectSkills` reads the list on every create — `discobox run`, the
console's, `admin box create`, and a discobox creating discoboxes, whose
sandbox role reads it — and `sandboxcreate.PromptOptions.ProjectSkills` puts
them ahead of the `--skills` (or `run.skills`) repositories, so a person's own
win on a skill's name. `--no-project-skills`, the `--from-json` field
`noProjectSkills`, and the create card's Project skills row leave them out, and
the list is then not read. A prompt create (`discobox run`, the console's)
reads it at the same time as its placement (`App.newSandboxSettings`): both
stand between Enter and the create, and neither waits on the other. A server that predates the route is a project with
none: it answers a person with net/http's plain 404 and a discobox with its
sandbox role's refusal. A repository the project names at one ref and a
`--skills` at another is refused as two `--skills` are, naming
`--no-project-skills`. Each entry is checked again on the client
(`sandboxcreate.ProjectSkillsRepository`, `sandboxconfig.ValidateSkillsRepository`)
before Git runs on it, since another member wrote it and the server is only
what answered: a URL or ref Git would read as an option, a credential in the
URL, or a directory outside the repository refuses the create, naming the
entry, rather than reaching `git ls-remote`.

`discobox admin skills` (`skills.go`) manages what every new discobox gets: `ls`
lists the project's and client.yaml's, each in the short spelling it is typed
back in (`sourceref.Display`), and `add`/`rm` file a value by what it is, read
as `--skills` reads it — a repository, a Git URL or GitHub `owner/repo`, with
the project, sent as its URL; a directory in `run.skills` (ADR 26-10-15-664).
`rm` asks client.yaml first, for the value as a create reads it, so an entry
there of any form or name comes out of the file; anything else is the
project's, by its ID, a unique prefix of one, or its `LOCATION[@REF][//PATH]`.
Both compare entries by key (`clientconfig.SkillKey`, `SkillsRepository.Key`),
so any spelling of a repository names it. `run.skills` is read the same way:
a shorthand entry is resolved against the file's directory and kept as the URL
it stands for, so a create reads it alike from anywhere.

## Host agent skill

`discobox skill` prints the embedded `discobox-host` skill stamped with the
client version (ADR 26-11-17-675). It points agents to the running CLI's tool
help for the declaration reference and explains how to check for duplicates and
prepare a public issue report from the host. With explicit install or uninstall,
the command manages copies in the user, Git worktree, or supplied skill
directories. Admin uninstall lists and removes marked user copies.

Local sandbox creation skips skill files whose front matter marks them
`metadata.discobox.audience: host`, before counting them against upload limits.
A skill in a checked-out project can reach the agent directly, so the embedded
skill also checks the sandbox marker before applying its host instructions.

## Uninstall (`discobox admin uninstall`)

`internal/cli/uninstall.go` removes the files Discobox owns on this machine: `<discobox state>` (CLI state, staged servers, images),
the server's data, config, cache and state directories (from their defaults and
the `DISCOBOX_*_DIR` variables), the VM providers' `<XDG data>/discobox`,
`<XDG config>/discobox` (where `server.yaml`, `client.yaml`, `servers.json` and
`host-id` are whatever `DISCOBOX_CONFIG_DIR` says), the tool configuration directory, the
runtime directory holding the socket, the managed `Include` lines in this
machine's `~/.ssh/config`, what `install.sh` and `install.ps1` leave beside the
command (`installerLeftovers`: a replaced `discobox.exe.old`, an interrupted
run's staged copy), and this user's Discobox files in the temporary directory
(`tempDirLeftovers`).

- **Managed shell installs** add their recorded binaries, command links and
  PATH blocks to the plan. The [CLI install manager](../internal/cliinstall/DESIGN.md)
  revalidates the confirmed manifest and edits under the same lock as install.
  Package-manager and unmanaged commands use the general executable protection.
- **Plan, then ask, then act.** `planUninstall` changes nothing; what it lists
  is exactly what is removed. The answer is a `y`/`yes` line on stdin, with no
  flag to skip it; no answer is an error.
- **Locations fold.** Overlapping locations (on Linux the CLI's state root is
  the server's state directory) collapse into the outermost one that exists.
- **Some locations are kept, never trimmed.** One that holds this executable,
  or that is or holds home, a platform base directory, the temp or runtime
  directory, or the working directory. A directory an environment variable
  names is kept unless its own name contains `discobox`: a variable can point
  anywhere, `DISCOBOX_STATE_DIR=.` in a project's `.envrc` included.
- **A running local server stops first.** The default endpoint, and `--server`
  when it is local, are probed, and each one that answers is asked to shut
  down. Not answering is not stopped: a server closes its listeners, then
  drains providers and closes its database, and releases `<data>/server.lock`
  last. Uninstall waits for that lock before Docker teardown or file removal.
  A lock still held at the deadline ends the uninstall before either step.
- **A server can come back.** An editor's ProxyCommand or an open console can
  autolaunch one mid-run, and nothing prevents that. The endpoints are probed
  again afterwards, and a server that answers fails the command.
- **Docker pools use offline teardown.** Before confirmation the CLI asks
  the staged server for its pool inventory and lists the Docker pools and
  their recorded box counts. The CLI probes the binary's capability through
  its version command so that older binaries never interpret the probe as a
  request to start. After shutdown and before file removal, the CLI submits
  the confirmed plan to the same binary, which rechecks it under the server
  lock. A failed removal keeps the database for retry. See the server's
  [offline teardown](../server/DESIGN.md#offline-uninstall-teardown).
- **Resources kept.** The plan names remote pools and keeps Docker images.
  Docker pools are kept when the database survives the uninstall, the
  inventory is unavailable, or their daemon does not answer. The command
  prints how to find and remove the remaining Docker resources. Directories
  relocated by server configuration, provider-configured disk directories,
  and files named by `DISCOBOX_CONFIG_FILE` and
  `DISCOBOX_CLIENT_CONFIG_FILE` remain outside file discovery.
- On the local side, uninstall removes Includes whose generated files are being
  removed or are already gone. From WSL it also removes the distribution's
  Includes in the Windows SSH config, identified by the generated file's
  distribution marker or legacy ProxyCommand. Windows-side generated files
  sit beside the native installation's state and are kept.
  The lines the plan listed, and only those, are cut from the file as it is
  once the user has answered, read again under the ssh_config lock rather
  than the copy the plan showed: another install may have added its own line
  since. The lock file beside `~/.ssh/config` stays, and the help says so,
  since other installs may still edit that file under it.
  The console's clipboard helper (`%LOCALAPPDATA%\discobox\bin`) is left the
  same way; each install of it prunes the copies other builds left.
- The root's pre-run hook is skipped, as `version` skips it: a configuration
  that no longer parses must not block removing it.

## Many Servers (ADR 0116)

A client has one **primary** server — `--server`, `DISCOBOX_SERVER`, the
registered server `discobox admin remote primary` recorded (ADR 0135), or the
local default — and any number of **registered** ones, kept in
`<user config dir>/discobox/servers.json` (`internal/cli/servers.go`). That file
is configuration rather than state: it is what `discobox admin remote
add|rename|rm|primary` write and what a person may edit, so it sits beside the
server's `server.yaml` rather than under `<state>`, and one that does not parse
is an error rather than a lost convenience.

- **A server is an App.** `App.forServer` is this invocation aimed at another
  address: the same transport flags, source directory and output; never
  auto-started; the server's default project, since a project ID names a
  project on one server; and no `--token`, which was given for the primary.
  Every path to "the server" — the API client, the git transport, the
  terminals, the ssh ProxyCommand, the child commands the console runs — reads the
  App it is on, so aiming one is the whole of routing.
- **`App.servers`** is the set, the primary first, read once per invocation. A
  primary that is also registered is listed once, under its registered name:
  `serverKey` compares the endpoints two addresses parse to, not their
  spelling. A primary nobody registered goes by the name `GET /server` offers
  once there is more than one server to tell apart, and by its address until
  then. A name picks among the registered servers only, since the primary's is
  whatever it offers and may be one of theirs.
- **The recorded primary** is `servers.json`'s `primary`, an address, applied
  by the root's pre-run hook (`resolveServerName`) only when neither `--server`
  nor `DISCOBOX_SERVER` was given. Recording one registers nothing unless
  `--register-current` asks. Without it, a replaced primary nobody registered
  drops out of the listings. With it, that primary is registered in the same
  locked write, once it has answered, as `add` requires. `rm` refuses the
  recorded primary; `primary --unset` clears it, which makes the local server
  the primary again and leaves the old one registered for `rm` to remove.
- **A registration records the server's peer ID** (`registeredServer.ID`),
  read the way `discobox admin id` reads it: off the address when that names a peer,
  a `discobox://` name resolved to one included, and from `GET /peer`
  otherwise. Every current server has one, whatever it listens on (ADR 0117),
  so it is empty only for a server from before that. It is
  what `discobox admin remote` lists in its ID column, and what recognizes one
  server registered again under another address — its http address and its
  peer address are two keys and one peer (`byServer`), so `admin remote add`
  refuses the second and an address that connects does not register it twice.
  It is recorded, not refreshed: a server registered before it had an ID
  shows none until it is registered again.
- **`--server <name>`** is resolved in the root's pre-run
  (`resolveServerName`): an address always has `://` and a name never can, so
  which was written is never a guess. A registered name is looked up first;
  otherwise the name `admin api serve` lists the unregistered primary under
  (its address label, `_primary` on a collision) selects that primary. It is
  matched against the primary a command run without `--server` reaches
  (`unchosenPrimary`), so it is the name an `api serve` started without
  `--server` gives.
- **A listing** (`listEveryServer`) asks every server concurrently. The primary
  is waited on as before and its failure fails the command. A registered
  server that sends nothing for `registeredServerTimeout` is left out, with a
  note on stderr. The limit is on silence, not on the whole request: response
  headers and every piece of the body start it again (`withSilenceLimit`,
  `silenceTransport`), so a large listing on a slow link is read to its end.
  A registered server also has `registeredServerTotalTimeout` (minutes) for
  its whole answer, so one that sends a little at a time cannot hold the
  listing forever. Looking up a discobox ID on a registered server has the same
  limits. A discobox two servers both list is one server registered under two
  addresses, and is listed once. `ls` gains a SERVER column, and each `-o json`
  object a `server` field, only when there is more than one server. A listing
  narrowed to one server (`sandboxFilter.server`, `ls --on`)
  asks that server alone, and its failure fails the command.
- **The console's listing is a snapshot, not a round trip.** A command asks
  once and exits; the window polls every five seconds for as long as it is
  open, so each server keeps what it last said to each poll (`serverPoll`:
  `tuiServer.listing`, and `tuiServer.requests` for the credential inbox,
  which is every server's too — ADR 0131 §1) and each poll
  (`pollEveryServer`) asks only the servers that are not already being asked,
  waits `listPatience` for the answers, and reports what it has. Five rules
  follow from that, and every one of them is about a server that has gone
  quiet costing the window nothing but its own rows:
  - **Every request is on a leash, the primary included** (`pollTimeout`),
    and the leash is long — minutes, not a listing's bound. Nothing waits on
    it: a poll gives up after `listPatience` and draws the answer whenever it
    lands, so a server that takes half a minute is listed half a minute later
    rather than cut off at ten seconds and never listed at all. What the leash
    is for is the request that will never end, which would otherwise leave a
    server marked as still being asked for the life of the window and never
    asked again. The polls that ride the same beat — `Resources`,
    `CredentialRequests` — are on it too. A *command* that spans servers has
    someone waiting on it, so it drops a registered server that sends nothing
    for `registeredServerTimeout`. Its total limit,
    `registeredServerTotalTimeout`, is longer than `pollTimeout`, because it
    only ever ends a server that is still sending, and a person waiting on
    `ls` wants that server's boxes.
  - **A poll never waits on a server twice.** A request outlives the poll that
    started it and its answer is drawn by whichever poll comes after, so a
    server that hangs costs one poll its patience and the rest nothing.
  - **The window asks for one listing at a time**, which is where a window
    with one server gets the same protection: `d.servers` is nil there, `List`
    waits for the one answer there is, and it is the window that declines to
    send a second while the first is out. Every one of the window's polls —
    the listing, the machine readout, the credential inbox, the refused
    credentials, the pools, and an open workspace's exec and service listings — goes
    through a `poll` (`cli/internal/tui/model.go`), which holds when the
    request still out was sent and whether another was asked for meanwhile.
    The listing, the inbox and the pools send that follow-up when the answer
    lands, since an action asks for each by itself — an archive, an approval, a
    pool edited — and the answer in flight was taken before the action happened. The others do not:
    only the beat asks for them.
  - **A server that has not answered yet is not a server that failed.** It is
    reported in `Listing.Waiting` and the window says `still listing` where its
    rows go, because a request still in flight at the end of a poll has
    already outlasted that poll's patience. A server with rows already on
    screen keeps them while it is asked again, and `Listing.Listed` says when
    it last answered (`serverPoll.answeredAt`; with one server, when `List`
    came back), so the window can say how old those rows have got rather than
    drawing them as current.
  - **A beat reads only what moved** where a server streams its events
    ([ADR 26-12-03-793](../docs/adr/26-12-03-793-the-console-follows-the-sandbox-event-stream.md)).
    Each server's data source keeps a copy of its sandboxes
    (`sandboxFollow`, `internal/cli/tui_follow.go`) and follows that
    server's `GET /projects/{projectId}/events` for the window's life. An
    event marks its box and wakes the window (`ListingChanged`). An action
    the window takes on a box marks it too (`changedBox`), without a wake:
    the window reads after an action anyway, and that read is owed the
    action's result before its event lands. A beat then
    reads with `GetSandbox` the marked boxes and the box in focus
    (`tui.ListFocus`, which `List` is given), and lists the project whole only
    when the stream cannot account for the rest: before it has caught up, on
    its catching up from a start or a `reset`, every `relistEvery` (60s), and
    when more than `relistMarks` boxes are marked. A row is always a box the
    API served, never one built from an event's data. A stream refused (an
    older server) or dropped lists whole on every beat, which is the polling
    above, and a dropped one is resumed from its cursor after the server's
    `retry:`, doubling while it fails to catch up. A deleted box is marked as
    well as dropped, so a read in flight that puts it back is read again. The
    logins' plan windows are read by the same rule (`attachLoginPlans`). A
    whole listing lists the secrets once. A beat reads only the logins of the
    boxes it read, and every other login keeps its last windows. Usage is not
    on the event stream, so a login used only while its box is out of focus
    shows old windows until the next whole listing. The credential inbox and
    the refused credentials are still one project-wide read a beat.
  - **A whole listing is a summary listing**
    ([ADR 26-12-07-683](../docs/adr/26-12-07-683-sandbox-listings-offer-an-agent-status-summary.md)).
    `listSandboxes` asks `view=summary`, whose rows carry
    `runtime.agentSummary` (program state and kind, Git, a final provisioning
    failure) instead of the agent report, and
    `withFocusDetail` replaces the focus's row with its `GetSandbox`, the one
    read beside it, polling or seeding a followed copy: the box somebody is
    reading keeps its ports, program text and provisioning text, and
    no read fans out across the rows. A focus read that fails keeps the
    summary row. Pickers, name and ID lookups,
    completion, `ssh-config` and pool resources list with the summary too
    (`sandboxFilter.view`). `discobox ls` and `admin box ls` ask for the full
    view, whose compact rows add the primary terminal and the unfinished
    provisioning to the summary.
  - **Every command reads a listing through one function**, `listSandboxes` in
    `internal/cli/sandbox_listing.go`
    ([ADR 27-01-01-612](../docs/adr/27-01-01-612-a-cli-asks-for-a-compact-sandbox-listing-and-an-older-cli-keeps-the-full-one.md)).
    It asks for `compact=true`, where the server sends each pool and harness
    config once, and puts both back in the rows that name them. Rows on one
    pool share what its value points to, so no code may change a row's pool or
    harness config in place. A server from before `compact` ignores the
    parameter, so `listSandboxes` reduces that server's rows itself with the
    function that a newer server uses (`agentsummary.Compact`). No caller needs
    to know which server answered, and no caller but `ls --full` gets a row with
    an agent report.
  - **The primary is a server like the others here**
    ([ADR 0122](../docs/adr/0122-a-window-that-polls-lists-the-servers-that-answer.md),
    which supersedes ADR 0116 §4's "the primary not answering fails the
    command" for the console and leaves it standing for `ls` and the picker).
    One that fails is reported as not answering (`Listing.Unreachable`), the
    other servers are still the listing, and the window reports *that* server
    as an error rather than a note, since it is still where a create goes
    from `all servers`, whose harnesses, secrets and pools the screens show there,
    and whose machine the readout measures. A window with one server keeps §4's rule: there is no listing
    without it, so its failure is the listing's failure. A server that failed
    is asked again after `unreachableServerRetry`.
- **A server newer than the CLI answered; it is not a server that did not.**
  Response decoding stays strict
  ([ADR 0118](../docs/adr/0118-whoever-serves-an-api-is-strict-and-whoever-reads-it-is-tolerant.md),
  whose tolerant readers are deferred), except that a field added to `Pool`,
  `HarnessConfig`, `Sandbox`, `SandboxRuntime`, `SandboxAgentSummary`, or
  `ListSandboxesBody` is skipped. Any other field or enum value added since
  this CLI was built fails the read: ogen's `DecodeBodyError`, or a
  `validate.Error` from a body that decoded. `explainUndecodable` then asks
  that server's `/healthz`, and makes the failure a `newerServer` when the
  server answers it and either reports a newer release than the CLI's or —
  a development build on either side, or no version reported — the decode
  names an unexpected field. That error gives both versions and says to
  upgrade the CLI; the decode error itself is printed only under `--debug`.
  Where a server's listing is read — `server.listSandboxes`,
  `server.findSandbox`, the console's `fetchFrom` and its one-server `List` —
  it is asked of that server, so `ls` and the picker say its discoboxes are not
  listed because of it, a lookup by ID says it rather than "did not", and the
  console carries such servers in `Listing.Newer` beside `Unreachable`, since
  their rows are missing all the same. Every other command's failure is
  asked of the primary, once, on the way out of `Execute` — but only for a
  command that sent no other server anything (`App.aimedElsewhere`, set on
  the primary's App when an App `forServer` made builds its client; making
  one, as the server set does for every registered server, does not). A
  failure that reaches the top of the command does not say which server sent
  the answer, so one that may be another server's keeps its own error rather
  than the primary's version.
  A failure from anything else — a server that is not newer, or something
  that does not answer `/healthz` as a Discobox server — is left as it was.
- **A discobox argument** goes through `selectSandbox`, which returns the App
  aimed at the discobox's server; its callers carry on with that App
  (`pushSelected`, `runToolInSelected`). A
  `discobox://<server>/<discobox>` address (`endpoint.ParseSandboxAddress`) —
  or `discobox+http://<host>:<port>/<discobox>`, which is how a discobox on a
  plain-http server is named, a bare host being https (ADR 0116 §1) —
  names the server outright, and finding the discobox on one that is neither
  the primary nor registered registers it under the name it offers
  (`registerServer`) — only then, so a mistyped address leaves nothing
  behind. A bare ID is looked for on the primary, then on every registered
  server at once, so an ID copied from `ls` works whichever server listed it.
  The picker lists every server; a registered server's rows say `on <name>`
  and are keyed `<name>/<id>`, which is how the pick says where to go.
- **`discobox:///<discobox>` is the primary's**
  ([ADR 26-11-03-113](../docs/adr/26-11-03-113-a-discobox-uri-names-a-box-and-the-console-opens-one-clicked-in-a-pane.md)
  §§1–2). An empty authority names no server, so the reader supplies its
  own, and for a command that is the primary: `selectAddressedSandbox` and
  `resolveCPTarget` put `serverURL` in its place before anything is
  compared or dialed. It is looked for there alone, never on the
  registered servers, which is what keeps it an address and not a bare ID,
  and it registers nothing, since the primary needs no registering. In a box
  the primary is the box's own server, through its pool, so a tool there
  writes `discobox:///<id>` for a box beside it without knowing its server's
  peer ID. `ParseSandboxAddress` takes the bare `discobox` scheme only (a
  named transport needs a host) and nothing after the discobox: no second
  segment, no query, and on any address no fragment. The console reads it
  on the server of the pane it was printed in (`cli/internal/tui/DESIGN.md`,
  "A box link in a pane focuses the box").
- **A name follows the same rule.** `selectSandbox`, every DISCOBOX's resolver,
  matches a name against what `ls` lists across every server and routes it to
  the row's server (`matchServerSandboxName`, the same `matchSandboxName` one
  server uses), and asks every server for an ID, full or short, which says
  which server answered an ambiguous short ID (`selectSandboxOnEveryServer`).
  A full ID no server lists is taken on the primary as it stands, as with one
  server, so a removed (archived) discobox's audit trail stays readable; a
  purged one's is gone with it. `cp`
  matches what stands before its colon against the cross-server candidates
  (`matchServerSandboxArg`). The picker is `pickServerSandbox`, over
  candidates the caller has already listed, in the caller's words.
  `findOnEveryServer` and the picker answer with the `*server`, so a caller
  comparing where two discoboxes are can name both.
- **The console pins box operations to their snapshot's server.**
  `DataSource.ForServer` returns a single-server `apiDataSource`; lifecycle
  actions, confirmations, workspace interactions and their follow-ups retain
  that source. A newer listing cannot redirect an old visible box by ID.
  Independent servers may list the same box ID; aliases deduplicate only when
  their server peer identities agree. A call about a server's configuration — harnesses, secrets, bindings, answering a
  credential request — is handed the server's name and resolves it
  (`apiDataSource.on`), because a secret ID says nothing about where it lives
  until that server has been asked, and asking is the call that needs to know
  (ADR 0131 §3).
- **The SSH config is every server's.** `discobox admin ssh-config --write`
  syncs each server in turn (`writeEverySSHConfig`), and registering one syncs
  it there and then, which is the same rewrite a create on that server does
  (`writeProjectSSHConfig`, per server and per project). The files are per
  project and the Include lines accumulate, so the servers' stanzas sit beside
  each other rather than replacing one another; a registered server that
  cannot be reached is a note, and the rest are still written. Printing
  without `--write` stays the primary's, since that output is one block to
  paste — `--server` picks another. A stanza is keyed by the discobox's ID,
  which no other discobox on any server shares.
- **An address is taken everywhere a discobox is named; a name is not.**
  Every DISCOBOX resolves one through `selectSandbox` (ADR 0116 §6).
  `cp` takes one too: the `discobox://` prefix is what
  makes the operand safe to recognize, and `splitCPAddress` cuts it where the
  discobox segment ends — the authority runs to the first `/` and may carry a
  port, the segment after it carries no `:`, `?` or `/`, so whichever of `:` or
  `?` comes first ends the address. A `:` is the separator, and a trailing one
  is the home directory exactly as `mybox:` is; a `?` is a query this cannot
  split past, since `?addr=` holds `host:port` and the colon after it is as
  likely the port's as the path's, so such an operand is refused by name with
  `discobox admin remote add` as the way round it. One scp is pointed at
  one server, so `resolveCPTarget` decides from the operands alone — before anything is
  contacted, and so before an address registers its server — that they name one
  server, refuses two, and then resolves each address there. **A name or a bare
  `:PATH` in the same command resolves on that server too**, not on the
  primary: it is the only server the copy can reach. With no address present,
  each distinct reference is resolved across every server
  (`resolveCPTargetOnEveryServer`) — a short ID matching no candidate is still
  looked for project-wide on each, a name matching none is an error — and
  references that land on two servers are refused like two addresses are.
  What stays the primary's is completion, since a registered server that is
  down would hang a shell's tab.

## The Server Is a Separate Program

`DISCOBOX_RELEASE_MANIFEST` selects a full release artifact manifest independently
of the CLI/server binary version. An explicit `--binary` can run against its image set. Otherwise an explicit
release manifest outranks a sibling binary: its matching `servers` entry supplies
the verified download, including when this CLI is a development build. The manifest's image roles supply staging
directly, including for development binaries, and the environment passes the
same file to the server. See [release manifests](../pkg/releasemanifest/DESIGN.md).

The CLI does not contain the control plane. `discobox admin server` resolves a
`discobox-server` binary and runs it as a child, passing through its stdio and
its exit status; the autolaunch starts the same binary in the background
(ADR 0099). The CLI never re-invokes itself to get a server.

`discobox admin server migrate-database` resolves the same binary and runs
its offline `migrate-database` subcommand in the foreground, the target DSN
in the environment rather than the child's arguments. It asks the binary's
`--version --capabilities` first, as uninstall does for teardown, because a
server from before the subcommand would start serving instead
([server design](../server/DESIGN.md#offline-database-migration)).

Resolution (`serverResolver`, `server_resolve.go`) is, in order:

1. `--binary` or `DISCOBOX_SERVER_BINARY`, made absolute and used as it is —
   absolute because `os.Stat` resolves a bare name against the working
   directory and `exec.Command` hands one to `PATH`, so the two halves would
   otherwise disagree about which file was named.
2. `--manifest` or `DISCOBOX_SERVER_MANIFEST`, staged. An explicit manifest is
   an instruction, so it outranks whatever is lying beside the binary. It names
   a **file**: a manifest fetched over the network is what ADR 0099 §3 rejected
   and §8 deferred, since its digests are what every download is checked
   against and one that arrived over TLS alone moves the trust root out of the
   binary.
3. `discobox-server` in the directory of the running `discobox`, through any
   symlink it was reached by. This is what makes a development build work with
   nothing configured — `task build` writes both into `build/` — and what lets a
   package shipping both skip a download. **`PATH` is not searched**: a
   directory mate of the executable is no more attacker-controlled than the
   executable itself, and a `PATH` entry is a different claim entirely.
4. The manifest this build was linked with, staged.

A build with none of them fails saying so and naming both ways out. It never
guesses at a URL.

`serverstage` (root module) holds the format and the staging. A release CLI
carries `serverstage.DefaultManifest`, base64 JSON describing the server assets
for *its own* platform: a name, an ordered list of URLs, a SHA-256 and a size
each, plus which one is the command. The URLs are tried in order — a mirror
ahead of the release URL (ADR 0106) — and every one is checked against the same
digest, so an extra source is somewhere else to find a known artifact, not
something the binary trusts. One platform's, because the release fans out natively (ADR 0066 §4) and
no link step sees every platform's digest — but the runner that builds a
target's server links its CLI moments later, which is the pairing that matters.
`discobox admin server manifest` prints it, which is both how a user asks what
would be downloaded and how `release:verify` proves the ldflag reached the
binary.

Staging writes into `<discobox state>/server/<os>-<arch>/<version>`
(`stagedServerRoot`) — a sibling of the CLI's own state, because what is there
is another program. Keyed by platform as well as version because staging for
another machine is a supported use: keyed by version alone, a darwin set and a
linux set of one version resolved to one directory and evicted each other on
every command, each re-downloading what the other had just deleted.

Each asset is hashed as it is written, is bounded by the size the manifest
declares (`io.LimitReader`, so a URL that has started serving something else
cannot fill the disk before the check rejects it), and is `Sync`ed before it is
closed — as is the temporary directory before the rename and the parent after
it, since on ext4 or xfs the rename can reach the journal ahead of the data and
nothing re-verifies a staged set. The set is downloaded into a temporary sibling
directory and renamed into place only once every digest matches, so a directory
that exists is complete and verified: an interrupted or corrupted download can
never be mistaken for a staged version, and the file it would leave behind is
one that gets executed.

A set that no longer matches its manifest, or a `stage --force`, moves the old
one aside first and puts it back if the move into place fails. A commit that
fails is a failure under `--force`, which asked for the bytes to be fetched and
checked again; only without it does a directory another process just staged
count as the answer. The manifest is written in beside the assets as
`manifest.json`, which is what marks the directory complete and what records
where the contents came from. Re-verifying on every use was rejected: it is a
hash of ~100 MB in front of every command that starts a server, defending a
directory under the user's own state root against the user.

Two things bound a download besides its size. A stall watchdog rides the
progress ticker and cancels a body that has stopped arriving, because the CLI's
root context is never canceled and the launch deadline is taken *after* staging
runs — without it a dead connection leaves a first `discobox run` on one status
line indefinitely. And each staging sweeps `*.staging-*`/`*.replaced-*`
leftovers older than an hour, at both levels — beside the destination, where a
temporary is created, and directly under the root, where the alphas created one.
Ctrl-C kills the CLI outright, so the deferred cleanup never runs and nothing
else was going to look. The age is measured against the newest thing *inside*
the directory rather than the directory itself: appending to a file does not
touch the directory holding it, so a download still arriving after an hour would
otherwise look exactly as old as one abandoned an hour ago, and the sweep would
take it from the process filling it.

A set staged by v0.6.0-alpha.1 or .2 sits at `<root>/<version>`, from before the
layout carried a platform. `migrateLegacyLayout` renames it into place using the
platform its own `manifest.json` states, before the staged check, so it is not
re-downloaded to arrive at the file already on disk. A legacy directory is one
directly under the root holding a `manifest.json`; a platform directory holds
version directories and no manifest, which is what tells them apart.

That record is decoded with a plain `json.Unmarshal`, not `ParseManifest`.
`ParseManifest` is the validator for a manifest about to be *staged* — it
refuses unknown fields and applies rules invented since — and alpha.1 wrote no
`size`, so validating its record would fail and take a complete, verified server
with it: the release the migration is most for. Moving a set needs only where it
belongs. Nothing here is destructive on failure either: a move that cannot
happen is left for the next run, because a full disk says nothing about whether
the server is wanted, and deleting on one leaves an offline machine with neither
a server nor a way to get one. A set that is merely a *duplicate* — already
staged where it belongs — is renamed to `.replaced-` before being removed, the
same move `commit` makes for the same reason: a delete that stops at a locked
file leaves a directory with no `manifest.json` to identify it and no marker in
its name to sweep it by, and under a `.replaced-` name the sweep keeps
retrying.

`discobox admin server stage` is the download on its own — before a flight, in
an image build, on a machine being provisioned. Nothing requires it; a command
that needs a server stages one.

**On Windows a staged server runs from one fixed directory**,
`<root>/windows-<arch>/run` (`serverstage.RunDir`, ADR 26-11-24-372 §3), not
from its versioned one. Windows keys a Winsock LSP exemption by the
executable's path, and the server is what a VPN's layered provider breaks: it
unmarshals the sockets WSL hands it for each guest process's stdio. A fixed path
keeps one exemption across upgrades. `serverstage.Install` hard-links the
verified set into `run` (copying, stamped with the source's time, when a link
fails), moves out of the way what that version lacks — a DLL beside the
executable may be loaded — and does nothing for an asset that is already the
same file; that check also catches a half-finished refresh. Size and
modification time decide only for a copy, where no link can be made: two
versions' files can share both (CI staged them within one clock tick), so a
link to the previous version must never pass for the new one. A file that changes is renamed aside (`.replaced-`)
before the new one takes its name, never renamed over: an older server keeps
its image loaded while it drains, after it stops answering, and Windows will
rename a loaded file but not replace or delete it. A later `Install` removes the
aside files. One `Install` runs at a time per run directory, under `run.lock`
beside it: the autolaunch's launch lock does not cover `discobox admin server`
or `lsp-exempt`, and two refreshes at once remove each other's temporaries. The versioned
directory stays the record: staged, verified, rolled back to, holding
`manifest.json`. `run` has no manifest, so the legacy migration ignores it,
and neither it nor `run.lock` has a `.staging-`/`.replaced-` marker, so the
sweep does not touch them. No version may be called `run` or `run.lock`
(`isRunName`, in any case): a version directory at the lock's path would make
every `Install` fail to take the lock.

`serverResolver.resolve` returns the binary and, for a staged one, its manifest;
`runPath` maps that to what is executed. Only a staged set moves: `--binary` and
a sibling run where they are. The autolaunch refreshes `run` in the switch-over gap —
`endpoint.Command.Install`, which `EnsureRunning` calls once an older server has
stopped answering (it may still be draining, its image loaded, which the
move-aside above allows for) and before the launch; resolution, which can download for minutes, still happens first, while
the old server answers. `discobox admin server` in the foreground refreshes it
just before running. A refresh that fails is an error: running the versioned
path instead would silently drop the exemption.

`discobox admin server lsp-exempt` (Windows builds only, `server_lsp.go`) marks
the path the CLI would run with `LSP_SYSTEM`. Reading the category needs no
elevation; setting it does, so unless the prompt is already elevated it starts
the CLI's hidden `lsp-exempt-elevated set|remove PATH` through `runas`, passing
the path, because with another administrator's credentials that process is
another user. The elevated step marks only an existing absolute
`discobox-server.exe` (the parent checks the same before the prompt) and keeps
every other category bit. Its window is hidden, so what went wrong reaches the
parent as a distinct exit status (`lspExemptExit`); it writes nothing but the
category, because any file its unelevated parent could name, a program running
as that user could swap for a link to one only an administrator may write. The
parent reports that status and what it reads back, never what it expected. `--check` only reads; `--remove`
clears the bit. Only the server is marked: the CLI makes no WSL calls, and
marking it would take the VPN off its own traffic. `discobox admin uninstall`
does not elevate, so it lists each marked file in the run directory as kept
and says how to clear it.
Offering the command where the failure is recognised is the LSP detection's
(#1567).

The server's images are staged beside it (ADR 0113). The server names them:
`serverResolver.stageImages` runs `<staged server> images`, which prints the
VM guest on macOS and linux/amd64, libkrun's patched kernel on linux/amd64,
and the default sandbox image. The CLI stages those images through `imagecache`
into `<discobox state>/images` (`ImageCacheEnv` names another) for this
machine's platform, fetching only the blobs the layout lacks. Bundles are fetched
by the server rather than staged. Every server the
CLI runs is told that path in `DISCOBOX_IMAGE_CACHE_DIR`, so its providers
fetch through it and its pools load from it. Only a server staged from this
CLI's own manifest is asked — the same release, so it has the command; an older
binary named with `--binary`, a sibling, or another version's `--manifest`
would take the argument as nothing and start serving, so none of those stages
images. Only two things download them: the autolaunch, between resolving the
server and starting it, narrated on the launch line (`imagesStageText`, in
`stageLine`'s grammar), and `stage`. `discobox admin server` in the foreground
stages the binary alone. A failed image stage in the autolaunch is one warning
line and the launch goes on — the server fetches what is missing, as it always
did (ADR 0069) — while `stage` fails, since staging is what it was asked to do.

Local server auto-launch is a release capability. Normal and development builds
leave it disabled; release CLI binaries opt in at build time by setting
`cli.serverAutoLaunch` to `true` with the Go linker's `-X` flag.

`DISCOBOX_SERVER_AUTOLAUNCH` overrides that default in either direction, so the
behaviour can be exercised from a development build without cutting a release
one — otherwise the only way to test a change to it is to link a binary the way
a release links it. The development default stays off, because a developer runs
the server themselves under `task dev` and a second, quietly forked one would
race it for the same socket. `--auto-start-server` is the last word either way,
when it names one: `true` or `false` is the per-invocation override, and
nothing about the build or the environment outranks somebody typing it; `auto`
— the default, what an invocation that never passes the flag gets — leaves the
build and the environment's own answer standing. It is three-way rather than a
plain bool (`autoStartServer`, `server_autolaunch.go`) because a bool flag can
only ever veto autolaunch, never turn it on where the build has it off —
`--auto-start-server=true` is the flag-level way to do what otherwise needs
`DISCOBOX_SERVER_AUTOLAUNCH=1`. `App.globalFlags` forwards an invocation's
explicit `true` or `false` to a child it spawns (a local pty command, see
above); `auto` is not forwarded, so the child makes its own build and
environment answer rather than inheriting a stale one.

An invocation autolaunches at most once, at the first client it builds
(`App.ensureLocalServerOnce`). Starting a server is a startup step, not
something to reach for again whenever a request fails: everything that retries
asks for a client on every pass, so a command that outlived its server would
otherwise spend the rest of its life spawning replacements, each losing the race
for the data directory's singleton lock and exiting. Only the caller that made the
attempt is told how it went; a later one dials the endpoint and reports the
connection error, rather than being handed a stale failure it cannot act on.

That first check also compares release versions from `/healthz`. When the local
server is an older semantic version than the selected server manifest (or the
CLI version when no manifest is selected), the CLI resolves
its selected server first, then asks the old one to shut down, waits for the endpoint
to be released, and launches the one it resolved. It never downgrades a newer server, and development or
legacy responses without semantic versions are left alone because they do not
establish which process is older. An explicitly named local server binary has
no declared version, so it disables this replacement check.

`endpoint.LaunchOptions.Command` is a func, not a path, and `EnsureRunning`
calls it only when a server actually has to be started — under the launch lock,
after the last probe, and before an older server it is replacing is asked to
stop. Resolving is where a new version's server and images download, which on a
first run is minutes, and the old server goes on answering for all of it: the
only gap is the switch-over. Resolving one can mean downloading it, or failing outright
on a build that has no server to download, and neither is a price to pay for
finding out that the server you wanted was already running. It also means two
CLIs racing to start one do not both download it.

The wait for that lock is bounded and says who it waits on. The lock is an
`internal/filelock` lock, whose holder records its pid, program and start in
the file. A waiter polls it on the probe interval and draws "waiting for the
startup lock, held by <program> (pid <n>)" on the status line. It gives up when
its context ends or after `LockTimeout`, with an error naming the lock, the
holder and how to end it. The default timeout is the sum of the waits a holder
makes under the lock plus a download margin (about half an hour), so it never
fails a holder doing its job. The CLI's context carries no deadline here, so
for a command the wait ends at that timeout, or at Ctrl+C, which ends the
process. A record whose process is gone, or whose pid now names another
process, is not believed: whoever holds the lock then wrote none (an older
CLI), and the error says how to find it.

Waiting on it is two-stage, against `health.Status` from `/healthz`. A server
that never answers has died and is given `StartTimeout`; one that answers
`starting` is working and is given `ReadyTimeout`; one that answers
`upgrading_pools` has started and is bringing its pools onto its agent, and is
given `UpgradeTimeout` from when that is first seen: the server's own bound
(`health.PoolUpgradeWait`) and a minute (ADR 26-11-14-624). A server that cannot
listen yet because another still holds the data directory — most often one
`admin server shutdown` just stopped, still powering off its pools — writes
what it waits on to the launch's wait record (`endpoint.StartupWaitFileEnv`);
that is shown as its phase and is given the server's own bound on that wait
(`health.LockWait`) and a minute, from when it is first seen, so the server's
refusal through its error record arrives before the CLI gives up (see [the server singleton](../server/DESIGN.md#single-server-per-data-directory)). Each new phase is drawn on
one status line ("Upgrading pools: <n> left" for the second, followed by the
first failing pool's name and error, and how many have one, when health
carries `poolErrors`) — rewritten in place and taken back down before the command that
wanted the server writes anything — so the wait says what it is waiting for
without leaving a phase per line scrolled above unrelated output. The child's output goes to a log file
(`endpoint.ServerLogPath`), and the last launch's tail is what a failed wait
reports — discarding it would make a server dying on startup indistinguishable
from one that was merely slow.

A server too busy to answer is still a server, and "never answers" above means
nothing is listening. A probe that runs out its own timeout after its
connection was accepted — or, on a named pipe, while every instance is busy,
since a missing pipe fails at once — found a listener, and so does a unix
connect that Linux refuses because the accept backlog is full. `EnsureRunning`
waits on that server for `ReadyTimeout`, as on one starting, saying it waits
for the server to answer, and never launches beside it: a second server would
ask the first to shut down at the singleton lock. Once it answers, it is judged
like any other answer, so an older one is still replaced; one found under the
launch lock and waited out is otherwise left alone. To the probes that decide
whether to launch, two cases still read as absent: a TCP dial that times out (Windows refuses a closed loopback port only
after about two seconds, past the probe timeout, so reading that as a server
would stall every cold start there), and a full backlog on macOS, which refuses
it the same way as a socket whose server has exited.

Neither deadline is what ends the wait for a server that is already gone.
`EnsureRunning` watches the process it started and reports it the moment it
exits, and a server that answered `starting` and then stopped answering is
reported when it stops. Stopped means nothing listens any more — the
connection refused, the socket or pipe gone — never a probe that ran out its
own timeout: that reached a live server too busy to answer in time, which on a
loaded host can go on for minutes of an upgrade, so the wait goes on to its
deadline. Run out, that deadline is reported by what the last probe found: a
server still running that did not finish, one listening that never answered,
or one that stopped answering, with the step it was on either way. The probes
before a launch, and the wait for an older server to let go, read a timeout as
no server only where nothing was found listening, as the paragraph above says.
A server refusing to start — a Windows host with no WSL
Containers, a project with no harness — is a failure in milliseconds whose
explanation is already in the log, so nothing is gained by sitting out the rest
of `StartTimeout` on every command that autolaunches. A server started as a user
service is the exception: systemd owns that process and the CLI has no handle on
it, so only the probes speak for it.

That log is the launched server's only account of itself: it has no terminal,
and nothing else records what it did. So it lives with the server's state rather
than beside the socket, which sits in a runtime directory the system clears; it
is appended to across launches behind a banner line, so the run that failed
survives the restart that followed it; and it rotates once at a size cap so
appending forever cannot fill a disk. Both ways of starting the process write
there — the systemd user unit gets `StandardOutput=append:` onto the same file,
so where a server's output lives does not depend on whether this machine had
`systemd-run`. `discobox admin server logs` reads it back, with `--follow`,
`--tail`, `--previous`, and `--path`.

What a server launched as a systemd user unit sees of the CLI's environment is
the list `localServerEnv` sets and nothing else: the unit starts from the user
manager's environment, in the home directory. One executed directly inherits
the rest as well. The list is chosen,
not every setting the server reads. It carries `DISCOBOX_CONFIG_FILE` (made
absolute) and the `XDG_*_HOME` directories, so an autolaunched server looks for
`server.yaml` and resolves its default directories where `admin server` from
the same shell would. A shell that sets an `XDG_*_HOME` the user manager does
not have therefore moves an autolaunched server's defaults to it, and nothing
migrates what the old directories held. The list also carries every
`DISCOBOX_ENCRYPTION_*` setting and every `OTEL_*`
variable, so the shell's collector, sampler and resource reach the server
with its exporter switches, and `DISCOBOX_LOG_OUTPUT`, which says whether the
log records `OTEL_LOGS_EXPORTER` exports stay on the console too. `systemd-run` is given each variable's name and
reads its value from its own environment, so no value, some of them secrets,
appears on a command line another local user can read.

Advanced configuration and low-level resource commands are grouped beneath the
visible `discobox admin` command (`internal/cli/admin.go`): `project`, `box`,
`terminal`, `exec`, `service`, `provider`, `job`, `harness`, `skills`,
`hooks`, `server`, `remote`, `peer`, `gateway`, `ssh-key`, `ssh-config`,
`ssh-proxy` and `uninstall` are not root commands. `pool` is both
([ADR 26-12-15-029](../docs/adr/26-12-15-029-pools-get-a-console-page-and-the-top-level-lists-them.md)):
the root's `pool` (`pools`) only lists, bare or as `ls`, so somebody can find
the pool to pass to `run --pool`; making and changing a pool is
`admin pool`'s.

`admin gateway` manages the project's gateways (ADR 26-10-16-470 §6): `set`
is the API's `PUT`, so it replaces a gateway whole from its flags, which take
written header values only. `ls` and `get` show what manages each gateway; one
the server configuration file keeps is changed only there, and is the only
kind whose header comes from the server's environment, which `get` shows as
`env:VAR` — the value is the server's and never reaches the CLI
(ADR 26-10-17-271).

`admin server` runs the API server process; `admin remote` is the registry of
servers this client lists discoboxes from (ADR 0116 §3, spelled by ADR 0119).
The registry is spelled `remote`, git's name for the same thing — `add`,
`rename` and `rm` change it and running it bare lists it — because
`admin server` already names the process.

The global `--project` flag is the supported way for a program to choose the
project per invocation (a host tool driving `discobox run --from-json`, the
console), so help and the CLI reference offer it. `DISCOBOX_PROJECT` is its
default, and `default` its own; creating and configuring projects stays
under `discobox admin`.

`discobox admin project` is the only command group not scoped by the global
`--project` flag, so its help and reference entries leave the flag out
(`ignoresGlobalFlagsAnnotation`; it still parses): its arguments name the project being acted on, resolved by
`resolveProjectID` from the `default` alias, a full or short ID, or the
display name. The global `--project` is passed to the server as given, so it
takes only a full ID or `default`. `set-default` moves the flag
`default` resolves to, so it is how `--project`'s own default is chosen; there
is no unset. `create --from` copies an existing project's configuration
([ADR 0023](../docs/adr/0023-projects-are-created-by-copy-and-deleted-only-when-empty.md)),
with `--copy` selecting what comes across and `--copy none` taking nothing.

`discobox rm DISCOBOX...` (`internal/cli/rm.go`) is the everyday archive, with
`delete`, `remove` and `archive` as aliases, and `admin box rm` (aliased the
same) stays the raw form. Both post the
same DELETE — which archives rather than destroys
([ADR 0022](../docs/adr/0022-sandbox-deletion-is-archive-then-confirmed-purge.md) §2)
— and both report each argument independently through `runActionMany`, so one
failure neither stops nor hides the rest. Under `-o json` it writes one object
once every argument has run, `{"results": [...]}`, an entry per argument in
order: its `argument`, then `id` and `result` (the done word) or `error`. A
failure is also said on stderr and still fails the command, so the exit status
means the same under either format. Every caller of `runActionMany` writes
that shape — `rm`, `protect`, `unprotect`, `start|stop|restart|pause`, and under `admin` the box
archive, unarchive and purge, the skills add and remove, and every other
multi-argument delete, remove and revoke — and its help says so
(`actionManyJSONHelp`). `id` is what names the resource back to the CLI: for a
directory of client.yaml's skills, the directory as the file keeps it. `rm`
and `admin box rm` also say, on stderr after their results, when each
archived discobox is purged and the `admin box unarchive` command that restores
it until then (`archiveSandbox`), from the purge time the DELETE answers with;
the console's archive says the same on its report line, with `A` (the archived
row leaves the list at once) then `U` as the way back (`archiveKept`). None asks first: archiving is the reversible step, and whether a box's
state is safe to lose is not something the CLI can judge. What the root command adds is the
reference rule (`resolveSandboxReference`): an argument is a name from the
listing `discobox ls --archived` shows, or an ID. Its candidates are that whole listing, archived
discoboxes included, rather than the runtime candidates a picker offers —
archiving needs no runtime, and a name the listing still shows must not come
back as no such discobox. Purging has no root spelling: destroying data now is
not an everyday verb, and stays `admin box purge`.

`discobox start|stop|restart|pause DISCOBOX...` (`internal/cli/lifecycle.go`) are the
everyday power commands, and `admin box start|stop|restart|pause` stay the raw forms
that take one `DISCOBOX` (`selectSandbox`), accept `--force` (all but pause), and print the record the API answered with.
They resolve arguments by `rm`'s rule over the same listing, and report through
`runActionMany`. A discobox driving the ones it created runs them under the
sandbox role (ADR 26-10-02-478 §1, ADR 26-10-27-880 §9); when every argument
is a full ID the listing is not fetched, and the command makes only the call
it needs. The in-box skills teach these forms, all but pause, which the sandbox
role is refused.

`discobox protect|unprotect DISCOBOX...` (`internal/cli/protect.go`) set and
clear a discobox's protection from archive and purge
([ADR 26-12-21-993](../docs/adr/26-12-21-993-a-protected-box-is-archived-by-no-one-until-a-person-clears-it.md)).
They resolve arguments by `rm`'s rule over the same listing and report through
`runActionMany`. The server decides who may do either. A discobox may protect
a discobox it leads, and the server refuses its unprotect. `rm` of a protected
discobox fails that argument with the server's 409, which names `discobox
unprotect`, and the other arguments still run. `discobox ls` has a PROTECTED
column, `yes` for a protected discobox and `-` otherwise, and `discobox events`
adds the word `protected` to the line of a protected one.

**Pause is the CLI's word for the API's suspend** (ADR 26-10-20-317). `pause`
posts `.../suspend`, `admin box suspend` stays as a hidden second registration of `admin box pause`,
and the console's pause action (`Z`) posts the same. Everywhere the CLI writes a
state for a person — tables, the picker, completion, the console — the API's
`suspended` reads `paused` (`stateWord`, `internal/cli/output.go`; the console's
`tui.StatePaused`). `-o json` and `discobox events` print the API's
record and keep `suspended`.

A box down from a power-down it asked for itself says why beside that state
(`runtime.powerDown`): `stopped (idle)`, `paused (asleep)`, `stopped (shell
exited)` in tables, the picker and completion (`sandboxDisplayState`), and a
sentence in place of the name under the console's cursor
(`tui.Sandbox.Down`); there a reason this CLI does not know is left
unsaid. `discobox events` keeps the API's word, `why=idle|sleep|exit` after
`power=`, as it does for the state.

A box the server will start again says when, in the same places (`runtime.wake`,
`sandboxWakeSentence`): `paused (asleep, wakes in 2m)`, and `put to sleep,
wakes in 2m` under the console's cursor. The count is the API's `inSeconds`,
the server's own reckoning from the time it holds and its own clock, never the
wake's time against this machine's clock, so a wake set hours off reads as
hours.

A box a restart of its pool's VM stopped (`runtime.poolRestart`,
[ADR 26-12-02-200](../docs/adr/26-12-02-200-a-pool-restart-that-stops-boxes-is-recorded-and-each-box-says-why-it-stopped.md)
§5) says so until it runs again: `stopped: its pool's VM was restarted at
<time>: <reason>` in `ERROR` when there is no reconcile failure
(`sandboxMessage`), and in the same place under the console's cursor, the
later of it and a power-down (`downSentence`), with no warning on the row.
`discobox events` prints `why=pool-restart`. `wait` refused because the box
is not running adds the restart to its refusal. The pool's `lastRestart`
is `LAST RESTART` in `admin pool get` and a line on the console's pool card.
A pool's `applyFailure`, its box keeping what it last provisioned because
what moved did not apply (ADR 26-12-08-241), is `APPLY FAILING` there and
`Apply failing` on the card, and the pool's message in `admin pool ls` when
no error or wait comes first.

Which *name* that is, is `nameMatch` (`internal/cli/shell.go`), and `rm` is the
command that made the distinction necessary. The NAME column is
`name` (`model.Sandbox.ListedName`): the name the discobox
was given when it has one (`run --name` or `discobox rename`, ADR
26-11-16-207), else the primary terminal's
window title, and the configured name only until there is one of those. What
its program reports over OSC 7501 is `activity`, its own ACTIVITY column (in `ls` and `get`), never
part of the name (ADR 26-11-19-075) — and
the configured name is
generated (`randomname.Generate`; `run --name` sets the given name, never
this one), so it is a string the
listing has usually stopped printing.

- `configuredName` matches `Config.Name` alone. `cp` alone takes it: what
  stands before its colon may be a local path's, where a generated name cannot
  collide by accident but a free-form window title plainly could, and its help
  says which name it means rather than pointing at the listing.
- `listedName` also matches the box's name (`sandboxName`), for every DISCOBOX
  (`selectSandbox`) and `rm`, where an argument is a discobox and the name the
  user can see is the only one they can type. Because the box writes that
  name, one that is also a short ID of another discobox is refused
  (`matchSandboxName`) rather than taken over the ID, and so is an ID-shaped
  name while a server is silent. It
  matches the title as the table prints it as well as raw (`sandboxListedAs`):
  `writeSandboxes` escapes a rune that is not printable (`terminalSafe`),
  collapses whitespace and cuts past `sandboxNameColumnWidth`, and the
  escaped, cut form is the spelling on the user's screen. The given name alone
  matches too, as typed, since the server's name is it normalized. What the
  box's program is doing (`activity`) is never part of the name, so it
  resolves nothing, and a name copied from `ls` keeps resolving while the
  program works (ADR 26-11-19-075 §4).

A window title is not unique — two discoboxes running one agent commonly share
it — so `listedName` leans on `sandboxesNamed` returning *every* match:
ambiguity is refused, naming the IDs to choose between, and only that argument
fails. Archiving is reversible, but archiving the wrong discobox still takes a
running agent out from under somebody.

`discobox tag DISCOBOX [KEY[=VALUE]...] [--rm KEY]... [--description TEXT]`
(`internal/cli/tag.go`) writes a discobox's tags and description, over
`update-sandbox-meta` (ADR 0136), and `discobox rename DISCOBOX [NAME]`
(`internal/cli/rename.go`) writes its name over the same call
(ADR 26-10-12-026) — a command of its own because a name is not what anyone
looks under `tag` for. No `NAME` clears it. Both go through
`changeSandboxMeta`, and the console's rename is the same write. `tag` is a
root command beside `ls --tag`, which filters on what it sets, and has no `admin box` twin: there is no raw option
to carry, and `admin box get` already prints the record, meta included. It
resolves its one discobox by the power commands' rule, full ID skipping the
listing, because a lead tags its workers under the sandbox role
(ADR 26-10-08-447). Arguments are parsed with `sandboxmeta` (`ParseTag`,
`ValidateKey`, `Change.Check`) and refused before any call, the listing
included, naming the argument. The server checks the change again before it
reaches the discobox, so neither check stands in for the other. It prints
the tags the discobox holds afterwards, one per line, or its ID, description,
and tags as terminal-safe JSON.

`discobox exec` is the exception: the root command is the everyday one-shot "run
this in my sandbox" verb (it was `shell`, which still runs it as a hidden
second registration, ADR 26-11-04-204 §1), while `admin exec create` stays the raw, fully
configurable form (workdir, env, user, detach, explicit `-i`/`-t`). Both drive
the same exec create/attach/status sequence. Exec requests `wait=ready` on
create, since it cannot reach the waiting attach until an exec exists. Raw
`admin exec create` keeps the immediate API answer. The root form has no `-it`: stdin
is always attached, and a PTY is requested only when stdin, stdout, and stderr
are all terminals, so pipes and redirects behave like a local command. The attach
session writes stdout frames to stdout and stderr frames to stderr, with no
special case for the PTY: a TTY exec merges at the PTY and simply never sends a
stderr frame, which the client neither detects nor needs to.

`discobox exec [--workdir DIR] [DISCOBOX] [--] [CMD...]` and the tool and exec-create
commands read the first positional as DISCOBOX and the remaining words as the
command through `splitTargetCommand`. An optional `--` immediately after
DISCOBOX separates it explicitly; a leading `--` omits DISCOBOX and selects
one interactively. Later separators belong to the command. No argument's
contents are used to guess whether it is a discobox or a command.
CLI flags go before DISCOBOX; flag parsing stops at the first positional so
the command's flags pass through untouched. This relaxes the mandatory
separator described in ADR 26-10-24-254 section 1.

The discobox is `selectSandbox`'s, the same as every DISCOBOX
([Choosing a Sandbox Interactively](#choosing-a-sandbox-interactively)). A
full or short ID may also be spelled `sbx-…`, the way the discobox's hostname
spells it; `id.Canonical` reads it back as `sbx_…` (a short one only after the
name match), here and wherever else a discobox ID is resolved.

`discobox exec` with no command runs a shell. The CLI never names the run
user's shell: it sets `shell: true` on the exec create request and the sandbox
resolves it from its own passwd database, because the local `$SHELL` describes
this machine and says nothing about the identity the exec runs as. What `$SHELL`
does describe is the person, so when the streams are a terminal it — or a local
`DISCOBOX_SHELL`, read first, or `nu` when `NU_VERSION` says the CLI was run
from nushell, which leaves `$SHELL` naming the login shell — rides along as `DISCOBOX_SHELL` in the request env and the sandbox runs that shell instead
if it has one ([ADR 0138](../docs/adr/0138-a-shell-opened-for-a-person-is-their-own-shell-when-the-sandbox-has-it.md));
the console's shell pane does the same. It is read per request and stored nowhere.
`admin exec create --shell` is the same request in raw form, without the
preference.

`discobox tools` groups the everyday development tools run *against* a sandbox —
`git`, `ssh`, `vscode`, and `zed`. Each takes `[DISCOBOX] [--] [ARG...]` like
`exec`, and everything else belongs to the subcommand that means it,
including where the tool runs: `git` runs inside the sandbox and takes
`--source` (with no shorthand: `-s` is `--secret` on `run`), while `ssh`,
`vscode` and `zed` run on this machine and connect to the sandbox. Each then
drives the same exec create/attach/status sequence as `discobox exec`.

The default path sends no workdir and fetches no sandbox record: an exec with no
workdir already lands in the sandbox-agent's default exec directory, which is the
primary source's. Only `git --source` has to `GetSandbox` to turn a slug into a
directory. With a full ID as DISCOBOX the whole command is create + attach +
start + status, so a one-shot `discobox t git sbx_… -- status` costs no round
trip it does not need.

`discobox tools ssh` needs no SSH port on the server. ssh reaches the server's
in-process sshd the one way anything does — a `GET /ssh/connect` websocket,
whose byte stream the server hands to the sshd, which binds no listener of its
own (ADR 0057) — through the same `ProxyCommand` the emitted ssh_config names:
this executable, `--server` the server the discobox is on (the App resolution
returned), `admin ssh-proxy`. There is one path to the sshd, not a second one
for commands this CLI runs itself; ssh starts the proxy per connection, so
nothing listens and the connection does not depend on this process staying up.

Everything the session needs is passed on the command line, so nothing is
written down: `-o ProxyCommand=` quoted by `sshTarget.proxyCommandLine` and
percent-escaped exactly as the written config spells it, `-l` from the sandbox
ID, `-i` from the managed key, and `HostKeyAlias` — the project's
`<project>.discobox.internal`, the alias `admin ssh-config` pins under — with
`UserKnownHostsFile` naming a temp file holding the host key this run fetched.
The host argument is `<sandbox id>.discobox.internal`, which resolves to
nothing and only names the discobox in ssh's messages. `startSSHClientSession`
assembles those for `tools ssh` and `discobox cp` alike, which differ only in
how the client names the user. The proxy's command line carries only
`--server`; the token and iroh settings the App dials with reach it through
the environment (`childCLIEnv`), set outright so an App aimed at a registered
server — which carries no `--token` — does not hand it one inherited for the
primary. `-F none` keeps the user's own `ssh_config` out of it, since a
`Host *` block there could otherwise override the identity, user or proxy just
resolved. The enrolled key is the single persisted thing, and
`resolveSSHIdentity` reuses an already-enrolled one rather than adding
another.

Flag parsing is **off** for `tools ssh` (`DisableFlagParsing`): everything
after its `--` is ssh's, `discobox tools ssh -- -L 8080:localhost:3000`
included, and cobra would reject ssh's flags as unknown before the command ever
ran. An ssh option written where DISCOBOX goes is refused with the line that
puts it after the `--`, rather than looked for as a discobox.

Reaching ssh is not the same as being appended. `ssh [options] host [command]`
is positional and this command supplies the host, so `splitSSHArgs` separates
the user's options from their remote command and places them either side of it.
Appending everything after the host only works on glibc, whose getopt permutes
argv; anywhere else every option would be sent to the remote as a command.

`ssh -f` is passed through like any other option. The proxy is ssh's own child,
so a backgrounded ssh keeps its connection after this command returns. ssh
goes to the background only after the host key is verified and the user
authenticated, which is all the temporary known_hosts removed on the way out
was for.

`discobox cp` (alias `scp`) copies through the files API for every caller
(ADR 26-11-04-684). `internal/cli/cp.go` owns option and operand resolution;
`cp_transfer.go` owns the streaming transfer. It never starts scp, SSH, an
exec, or a key-enrollment request. Only `-r`, `-p` and `-q` are supported;
unsupported transport/scp flags fail before resolving or writing anything.
Global flags still belong before `cp`.

Operands retain `configuredName` resolution, IDs, bare `:`, explicit addresses,
one server per command, and local colon/Windows-drive rules. Remote paths are
literal and relative to the default user's home, while `exec` starts in the
source directory (#1548); rather than move the files API's base, which the
console and SSH share, each copy prints `SOURCE -> DESTINATION` with both ends
absolute (the remote one from the stat a write answers with) unless `-q`, and
`exec --workdir '~'` starts a command at that home. Existing destination directories
receive the source basename; multiple sources require an existing directory.
Type conflicts, same-path copies and copying a tree into itself fail.

Single files use stat/content/write and optional metadata. Both upload and
download bodies must match the stat size and reach their end before publication;
a proxy reporting a truncated body as clean EOF still fails the copy. Recursive copies use
one export and/or import archive request per tree, relayed through the CLI
between boxes. Raw HTTP bodies use the normal authenticated client transport;
the generated read client buffers content, so transfer bodies bypass its decoder.
Both local and remote archive operations use root `pkg/copyarchive`; see its
[format and confinement contract](../pkg/copyarchive/DESIGN.md).

## Declared Tools (ADR 0125)

`discobox tools git` and `tools ssh` are commands. Every other tool is a
declaration in the root [`tools`](../pkg/tools) package's model, and
`discobox tools <id>` runs whichever declaration wins.

```mermaid
flowchart LR
  B["builtin-tools/ (embedded)"] --> M[mergeTools]
  API["GET .../tools\n(image + source)"] --> M
  U["<config dir>/discobox/tools"] --> M
  M --> R{runs}
  R -->|sandbox| X["exec: program+args, script path,\nor deliverToolScript + runToolScript"]
  R -->|host| H["runHostTool: resolve program →\nssh_config refresh → Remote.Expand → exec"]
```

- **Catalog** (`tool_catalog.go`): layers merged lowest first — CLI builtin,
  image, source, user — by `tools.Merge`, which refuses a sandbox-side
  replacement of a host tool. `git`, `ssh`, `ls`, `list`, `help` are refused as
  ids. A tool is found by id, or by a name exactly one tool wears
  (`tools.Lookup`), so the image's `ai.discobox.diff` is still `tools diff`. `localTools` (builtin + user) needs no sandbox and becomes the static
  subcommands; a tool only the box declares is run by
  the `tools` command building the same subcommand on demand. A server or agent
  without the route (net/http's own plain-text 404, or 501) declares no tools
  rather than failing the CLI's own. Every entry from the API is run through
  `tools.Definition.Check` again here, and only the image and source layers are
  taken from it: anything with root in the box can answer that route.
- **Sandbox tools** (`sandboxToolCommand`): `.yaml` → `program[0]` + args; image
  or source script → its path; user script → `deliverToolScript`, which writes it
  through the discobox's files API (ADR 26-10-22-499) into a `/tmp/discobox-tool.<random>`
  directory it creates, mode 0700 and only if nothing is there, and
  `runToolScript`, the exec, runs it as a child and removes the directory — not
  the run user's `~/.cache`, which is a pool-shared volume another discobox as
  the same user could write into. Files are delivered first, each a files API
  write that fails where a file already is (`installToolFiles`, ADR 26-08-27-302
  §8–10); the local copy is
  `<config dir>/discobox/tools/<id>/<name>`, seeded from the declaration's
  default.
- **Host tools** (`tool_run.go`): the program is resolved *before* anything is
  written — `--program`, then `$<program-env>`, then the first of `program` on
  PATH (`tools.Definition.ResolveProgram`); a `.ps1` runs under `pwsh` or
  `powershell`. The resolved program decides which ssh the config must reach
  (`hostToolLaunch.sshTargets`): a Windows executable launched from WSL connects
  with Windows OpenSSH, so that target stops being `optional` (ADR 0074, 0102).
  Then `App.sandboxSSHRemote` refreshes the managed config — the same write
  `admin ssh-config --write` does — and yields the alias and working tree, which
  `tools.Remote` expands into `{ssh.host}`, `{ssh.url}`, `{git.url}`,
  `{workdir}`, `{workdir.urlpath}`, `{discobox.id}`, `{discobox.cli}`,
  `{discobox.server}`, `{discobox.project}` for a `.yaml` tool and exports
  as `DISCOBOX_*` to a script only (ADR 0125 §4): an editor's terminals inherit
  its environment, and `DISCOBOX_SERVER` there would aim every `discobox` in
  them at one box's server. A tool that runs the CLI (`RunsTheCLI`: a script,
  or a `.yaml` whose args name `{discobox.cli}` or `{discobox.server}`) starts
  from `childCLIEnv`, the ProxyCommand's, with the App's iroh settings and
  `DISCOBOX_TOKEN` set empty: the CLI it runs is authorized by its transport,
  and an inherited token, given for the primary, never reaches a box on a
  registered server. The last three values let a script drive the box with the
  CLI itself (ADR 26-11-03-982):
  the running binary (`os.Executable`), the App's `serverURL` (an address by
  then, never a registered name), and the project ID `concreteProjectID`
  resolved, never the `default` alias. `DISCOBOX_SERVER` and
  `DISCOBOX_PROJECT` are the variables the CLI reads, so
  `"$DISCOBOX_CLI" exec "$DISCOBOX_ID"` needs no flags. `discobox tools
  --help` is the reference for writing one; `TestToolsHelpNamesWhatAHostToolIsHanded`
  holds it to `Remote.Environ`. A box with no source has no working tree: `{workdir}` is the
  sandbox's working root, by its platform (`sandboxpath.Paths.WorkingRoot`), and `{git.url}` an
  error (ADR 0141). The args are expanded before "opening" is printed, so a
  tool that asked for what the box cannot give never claims to open. Nothing is
  held open afterwards (ADR 0057).
- **The builtins** (`builtin-tools/`): `vscode` passes a `vscode-remote://`
  folder URI and `zed` an `ssh://` URL, never a bare path — started from WSL,
  either editor is normally the Windows build and would resolve a path on the
  wrong side (ADR 0074 §4). VS Code gets `DONT_PROMPT_WSL_INSTALL=1`
  unconditionally. `zed` is looked for last among Zed's names, since nixpkgs
  ships a data lake under it. A user `vscode.yaml` replaces the builtin, which is
  how a setting like `--reuse-window` is made.
- **The console** (`apiDataSource.Tools`/`NewTool`/`RunHostTool`)
  re-resolves the catalog by id on every run and discards host-tool output,
  reporting only the error.

## Help

One writer draws every command's help (`internal/cli/help.go`, set as the
root's help and usage functions), the way rex draws it
([ADR 26-11-04-204](../docs/adr/26-11-04-204-help-is-grouped-and-colored-and-a-terminal-is-driven-from-the-top-level.md) §1):

- The root lists its commands under groups (`rootCommandGroups`, cobra's
  `AddGroup`), each command placed with `inGroup` where it is registered.
  A listed root command in no group falls under `Commands:`, and
  `TestRootHelpListsCommandsByGroup` fails on it. `help` is cobra's own,
  listed under Other.
- Section headers are bold and command and flag names cyan, when `--color`
  (`auto`, `always`, `never`) says so for the stream help lands on: `auto` is
  a terminal that shows color, `NO_COLOR` included (`streamHasColor`). The same
  flag decides the status line's color and `admin server status`'s
  (`colorWhen.writer`); it never reaches the console's
  screen or a box's output.
- A flag's value is an uppercase name: the word its usage backquotes, else
  one made from what it takes (`flagValueName`: `DURATION`, `N`, its own name
  for a string, a custom type's name). Its description is drawn as a
  lowercase fragment (`lowerFirst`), so a usage may still be written as a
  sentence. A command's own flags are under `Options:`, the persistent flags
  it inherits under `Global options:`, in one aligned column. A group that
  ignores a global flag names it in `ignoresGlobalFlagsAnnotation`, and its
  help and reference entries leave it out (`offeredInheritedFlags`).
- `--auto-start-server`, `--iroh-log` and `--iroh-relay` are hidden flags:
  they work, and help does not offer them. `--server`, `--project` and
  `--token` show no default: the first is this machine's socket path and the
  second this shell's `DISCOBOX_PROJECT`, both said in words, and the last may
  be a credential from `DISCOBOX_TOKEN`.
- A command that draws its own help (`admin provider create`/`update`) keeps
  its help function.

## Command Naming

One spelling per meaning across the tree ([ADR 26-10-23-600](../docs/adr/26-10-23-600-the-cli-is-spelled-one-way-run-takes-its-source-and-only-commits-go-in.md) §1);
`command_conventions_test.go` walks it and enforces what it can.

- **Removing is `rm`**, with `delete` and `remove` as aliases, on every group.
  `revoke` is an extra alias where it is the word for it (`trust rm`), and so is
  `archive` (`rm` and `admin box rm`, the counterpart of `admin box unarchive`). What `rm` does is the group's: `admin box rm` archives,
  and `purge` is the verb that destroys.
- **Listing is `ls`**, with `list` as an alias, and every `ls` takes `-q`. That
  prints one line per entry, and the line is what the group's other verbs take:
  an ID, a remote's name, a harness secret's env name, a skills entry as `rm`
  takes it, a record ID `admin audit get` takes.
- **A bare group prints its help**, except where the group exists only to
  list: the root's `pool` runs its listing bare, the same as `pool ls`, with
  the same flags ([ADR 26-12-15-029](../docs/adr/26-12-15-029-pools-get-a-console-page-and-the-top-level-lists-them.md) §1). It takes no
  argument, so a stray word, `pool create` included, is refused as an unknown
  command rather than read as a filter (`TestRootPoolOnlyListsThePools`).
- **Aliases are shown.** Help lists every spelling a command answers to, as
  `run`'s does (`new`, `create`, `r`, `n`). A spelling kept working but not
  taught is a hidden second registration instead (`hiddenSpelling`): `tui`
  for `console`, `ps` for `ls`, `shell` for `exec`, `id` for `admin id`,
  `admin box suspend` for `admin box pause`.
- **A group is named in the singular** (`harness`, `service`, `pool`), and the
  plural is an alias. `tools` is still plural, the in-box skills teaching it.
- **A placeholder says what resolves.** It is `DISCOBOX`, `POOL`, `PROJECT`,
  `HARNESS`, `SECRET` or `PROVIDER` where a name resolves as well as an ID
  (`resolvePoolID`, `resolveListedSandbox`, …). It is `X_ID` where only an ID
  or a short ID does: `admin box rm`, `unarchive` and `purge`, the
  `admin binding` forms, requests,
  jobs, execs, terminals, keys, peers and audit records. Arguments are written
  `UPPER`, never `<lower>`.
- **Short help is a sentence** starting with a capital letter. A declared
  tool's description is a lowercase fragment, written for the console's menu,
  so `newToolRunCommand` capitalizes it for help.
- **Short help tells commands apart.** A visible command has a `Short`, and it
  differs from its siblings' and its parent's. `command_descriptions_test.go`
  checks this. Its allow-list names each known repeat with the issue that
  tracks it, and the test fails on an entry that no longer repeats.
- **A discobox is a `DISCOBOX` argument**, resolved by `selectSandbox`, never
  `--discobox-id`; a filter over many keeps a flag, `--discobox`. A command
  that runs a command takes it after `--` ([Choosing a Sandbox
  Interactively](#choosing-a-sandbox-interactively), `discobox exec` above;
  [ADR 26-10-24-254](../docs/adr/26-10-24-254-a-discobox-is-one-positional-and-flags-take-one-type-each.md)).
  `pull` is the one exception: it reads git pull's own shape, options anywhere
  and DISCOBOX where git takes the repository ([ADR 26-12-02-789](../docs/adr/26-12-02-789-pull-fetches-a-boxs-branch-and-git-pull-merges-it-on-the-host.md)).
- **One kind of value, one type** (ADR 26-10-24-254 §2). A length of time is
  `lifetime.Flag` (`forever` only where it is allowed, `NewLapsingFlag`
  otherwise) and `--since` its words back from now; a size is
  `byteSizeFlag` (`8g`), which the console's size fields share through
  `bytesize.Parse`; switching off is `--disabled[=false]`; `--harness` is
  a slug, a name or an ID; a `--secret` is a name or an ID, except
  `admin provider`'s `--secret KEY=@path` (or `KEY=-`), which gives a
  provider's own credential field from a file or stdin and names no project
  secret (ADR 26-10-31-694 §2). Timeouts and poll intervals stay Go
  durations.
- **An update's list flag is emptied by `--clear-<flag>`** (`addClearFlag`),
  refused beside the flag it clears, never by an empty value.
- **A secret is bound, never granted** ([ADR 26-10-27-880](../docs/adr/26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md)).
  No command or flag says "grant". A binding is spelled one way, by the
  person's verbs and the raw ones alike: its variable `--as VAR`, its routes
  `--route ROUTE`, one per flag, its lifetime `--for LIFETIME`.
  `secret bind`, `unbind` and `bound` name their target as a
  `[DISCOBOX]` argument, `--harness` or `--project-wide`; `admin binding`
  names it by `--target-kind`/`--target` ID. `--ttl` is only a token's
  staleness (`secret create`) and a trust's lifetime. `--bind`'s
  `@ROUTE,…` stays a list, being one argument, so each route in it is
  hosts-only.
- **A route is typed one way** (ADR 26-10-27-880 §4):
  `[METHODS ]HOSTS[PATHS][ graphql=OPS[:FIELDS]][ mcp=TOOLS][ body=PLACES][ ws=PLACES][ ssh=auth[:PORTS]][ git=fetch,push]`, read
  by `secretroute.Parse` and printed by `secretroute.Format`, so a route reads
  back as it was typed. A host is exact; `*.h` is the hosts beneath h and `*`
  any host (ADR 26-10-27-939). A comma belongs to the route — between its
  methods, hosts, paths, fields or tools — so `--route` takes one route per
  flag and routes said on one line are joined by `; `. Every `--route` flag's
  usage says the syntax (`secretroute.Syntax`, never a copy; discobox-access, which cannot import it, keeps one the test holds to it) and its command's help explains it
  with examples (`routeHelp`, `route_help.go`). The API's route and
  `secretroute.Route` meet in one place, `internal/apiroute`; the console
  holds `secretroute.Route` itself. `--bind`'s and `--delegate`'s
  `@ROUTE,…` (and `--from-json`'s `routes`) are hosts-only — a host,
  `*.suffix` or `*` — and a richer route is refused
  there with `secret bind --route` named. `-s KEY@HOST`'s host is exact.
  A `--route` naming a method the HTTP Method Registry does not is sent as
  typed, with a `warning:` line on stderr (`routeFlagValues`,
  `secretroute.MethodWarning`; ADR 26-12-02-140); the command still succeeds.
- **A command's flag never takes a root flag's name.** `--project` is the root's
  "which project", so the project as a target is `--project-wide`
  (`command_conventions_test.go` checks every command).
- **A shorthand means one thing.** `-s` is `--secret`; `-o` is `--output`,
  which is why `admin box export` takes its FILE as an argument; `-q` is the
  quiet bool, which is why `terminal wait` waits `--idle`.

## Where a Global Flag Is Parsed

The root's persistent flags — `--server`, `--iroh-relay`, `--iroh-log`,
`--project`, `--token`, `--output`, `--debug`, `--color` and
`--auto-start-server` — are parsed by the command they are written in front of
(`TraverseChildren` on the root). Cobra's default is the other way round: it
finds the command first and hands it every flag, wherever it stood. The
commands that hand their arguments to another program parse none, so under the
default `discobox --server X cp …` reached the default endpoint and said
nothing. Those are exactly the commands that cannot sort it out for themselves:
`-o` is this CLI's `--output` and one of ssh's options, so which of
the two a flag belongs to is a question only its position answers
([ADR 0103](../docs/adr/0103-a-global-flag-belongs-to-the-command-it-is-written-in-front-of.md)).

Three things follow, all worth knowing before adding a command:

- The word that names no command is reported by `rootArgs`
  (`internal/cli/root.go`), not by cobra. Cobra's own check runs from `Find`,
  which `TraverseChildren` replaces, so without this `discobox lst` would reach
  the root's `RunE` as a stray argument rather than saying what it was near.
- What is written in front of a subcommand and belongs only to the root is
  refused by `refuseRootOnlyArguments`, from the root's `PersistentPreRunE`:
  the words a `--` hides from the command scan, which does not stop at one.
  `discobox -- please run the tests` would otherwise dispatch to a command
  found in the middle of a sentence. Keep the root's own local flags to the
  few that mean something with no command (`--version`): any other is parsed
  in front of every subcommand and silently dropped there.
- A flag belonging to a subcommand must be written after it. Cobra's default
  accepts `discobox --wait admin server shutdown`; here the root parses that
  `--wait` and does not know it.

`admin provider create` and `update` are the other side of the same coin: their
flags are the provider catalog's and are not known until the server answers, so
they parse their own arguments and pull the global flags back out of them
themselves (`consumeProviderCreateGlobalFlags`), wherever those stand. That is
safe there because nothing downstream of it is another program's flag table.
The set it consumes is its own — `--server`, `--project`, `--token`,
`--output`/`-o` and `--debug`, the ones a script points at another server with
— and not the nine above: written after those two commands, the rest are
passed through to the catalog. `--color` among them: it decides help's and the
status line's color, and is written in front of the command to reach these
two.

`-c` and `-C` are deliberately not shorthands for anything. `-C` was
`--clone`, the source every command acted on, until the source became `run`'s
first argument and the console stopped taking one; ADRs before that (0077,
0096, 0100, 0111) still spell it.

`-c` is left unclaimed on purpose. `exec` and the `tools` commands parse
their own flags up to the `--` that starts the command, so a shorthand written
before it is this CLI's, and `discobox exec -c 'go test ./...'` is a plausible
thing to type. A `-c` that meant `--clone` would take that command as a source
path and run a login shell with the command dropped. Unclaimed, it says
`unknown shorthand flag: 'c'` instead. The commands that turn flag parsing off outright (`cp`, `tools ssh`, `pull`,
`admin provider create|update`) are unaffected either way: a `-c` after those
is rejected by cp, or belongs to ssh, git pull or the provider catalog, and never reaches this flag
table.

## Listing Order

Every listing the CLI renders — tables, `-q` ID lists, shell completions, the
picker, and the console — is ordered most recently touched first by
`sortedByRecency` (`internal/cli/output.go`). "Touched" is `recencyTime`: the
resource's update time, or its creation time when the resource has no update
time, either unset or not tracked at all (`SandboxExec`). The whole CLI answers
"what have I been working on" with one order, so a listing and the picker built
from it can never disagree. The sort is stable: values touched in the same
second (the API's times are whole seconds) keep the order the server listed
them in, which is their true order (the built-in harnesses, seeded together,
stay in registry order).

The console's own box order is the one exception (`listHere`): newest first,
then by ID. A beat read from what the event stream keeps arrives in map order,
not the server's, so a stable sort let boxes created in the same second swap
rows from beat to beat; the ID makes whole listings and followed beats agree.

The sort happens before the output-mode branch, so `-o json` is ordered the same
as the table: the order is the CLI's answer, not a table-rendering detail.

## How a Session Comes Back

A command that holds a session open tells the terminal it runs in how to
bring it back, over OSC 7577, the Program Resume Protocol
(`pkg/programresume`, `internal/cli/programresume.go`). Like OSC 7501, which
the window speaks for its box (`internal/tui/DESIGN.md`), it goes from the
program to the terminal it runs in, but it speaks for the CLI itself. A
terminal that honors it runs the command again when it restarts.

- **What reports.** `attach` (the window, or `--raw`), `admin terminal
  attach` and `admin terminal create --attach` (as an attach of the terminal
  made) and `console`. Not `exec`, `admin pool console` (its shell ends with
  the session, so there is nothing to come back to), `run` or `configure`: running them again is
  another run, not this one resumed. A window opened on one box that becomes
  the console (`tui.WithConsoleResume`) reports the console's from then on.
- **What it says.** The argv names everything, since the protocol carries no
  environment: the box and terminal by full ID, the primary by address
  (`--server`) and its project (`--project`, the default included, which the
  resume's `DISCOBOX_PROJECT` would otherwise replace). A box on a
  registered server is found as `ls` finds it, by asking every server for the
  full ID: `--server <registered>` would make that server the resume's
  primary and send it the primary's `DISCOBOX_TOKEN` (`resumeArgv`). The
  console's names the server, project and leader only when they were chosen,
  by flag or environment. Every report carries `cwd`, the CLI's directory:
  the console takes its source, folder and branch from it.
- **No credential.** The resume authenticates from the terminal's
  environment, never from the argv: `--token` and `DISCOBOX_TOKEN` stay out.
  So a command whose token came from `--token` reports nothing, since the
  environment's token was not given for that server. A token set inline for
  one command (`DISCOBOX_TOKEN=… discobox attach`) cannot be told from an
  exported one, and is the same risk the user's own shell carries. A primary
  address with userinfo, or a query other than an iroh address's `addr`
  hints, gets no report.
- **When.** Only to a terminal that set `OSC7577_TOKEN`, and only when stdout
  is a terminal. `Execute` takes the token onto the App and out of the
  environment before anything runs, so nothing the CLI starts inherits it.
- **Clearing.** The session being over clears it: the detach chord, leaving
  the window (a quit, a detach, the box archived or deleted from it, an
  attach that failed), and an attached terminal's program exiting by itself
  (`programResume.settle`), since a terminal that cannot see its owner exit
  would resume a terminal that is gone. Input ending, SIGTERM, SIGHUP and a
  killed window do not, nor a program exiting after the attach forwarded it
  a SIGHUP or SIGTERM with nothing typed since (`Session.HungUp`), nor a
  terminal attach that detached on a SIGHUP (`DetachOnHangup`, which ends the
  session with `client.ErrHungUp`): that is the terminal closing, and the
  record is what it resumes. Input after a forwarded hangup means the terminal
  is still there (the signal ended only the program in front), so a later
  exit clears. The
  window, whose SIGTERM Bubble Tea swallows, watches for it itself whenever
  it has a reporter.
- **A raw attach relays the box's bytes.** A program in the box cannot
  report for the outer terminal through it: it never sees that terminal's
  token, and a report without its mac is ignored.

## What a Discobox's Agent Reports

`discobox ls`'s AGENT column, and the console row's agent glyph, are what the
program in the discobox's primary terminal last reported of itself over
OSC 7501 (`sandboxProgramStatus`, ADR 26-10-16-424 §5): `working`, `idle`,
`done`, `error`, or `blocked`, with what it is blocked on (`blocked:permission`),
and `-` with none. A box tagged `needs-input` or `blocked` whose program has
ended its turn is posted by its sandbox agent as blocked with that tag as its
kind (`blocked:blocked`, `blocked:needs-input`, ADR 26-12-04-064). `ls` and
the console's list read it as posted; the console's stream path, which can be
newer than the poll, repeats the join from the listed tags (see
`internal/tui/DESIGN.md`), the one place this client makes it. A listed row has the state and the kind, and no text, in
`runtime.agentSummary.program`. `summaryProgramStatus` reads them, and keeps only
the states and kinds that this client knows. The single-box read has the
agent report, so its program status also has text. That status is read from
`runtime.agentStatus.sessions[].programStatus` through a local struct, because
the payload is whatever the box's agent sent. It is none for a discobox that is not running, whose row keeps the last
status it posted, and a state this client does not know reads as none. The
program's text is made displayable before it is kept: no control characters,
bidirectional overrides or invisible formatting. `get` shows AGENT too. On
Linux a harness that ends is reported by the primary runner (ADR 26-12-01-895):
`done`, or `error` with a msg naming its status, which is the ACTIVITY column
`ls` and `get` show beside the name (ADR 26-11-19-075).

A running discobox whose primary terminal has ended shows how instead
(`sandboxPrimaryEnded`, ADR 26-12-01-242 §4): its exec status as posted
(`exited`, `failed`, or `lost`), or `oom-killed` when `runtime.oomKill` names that
terminal and is no older than its run. `sandboxPrimaryTerminal` finds the newest
primary terminal. It reads `runtime.agentSummary.primary` in a row of
`discobox ls`, and the report's sessions in a single box. The last kill is said by
`sandboxOOMKillSentence`: its command, its terminal, and whether the memory
that ran out was the box's own or what it shares with other boxes. It comes
after anything a person can act on in discobox, in one order owned by
`sandboxErrorColumn` (recorded error or repair cause, then provisioning, then
the kill) that `ls`, the single-box view and the console all read; the
console draws the kill as a running box's warning, never for a stopped box.
It is not in `sandboxMessage`, which
the image-gone dialog reads as the reason a box cannot start. The command is
the box's, escaped for the terminal; `discobox events` prints the kill's
count and quoted command (`oom-kills=`, `oom-killed=`).

The agent also reports the box's provisioning, its `provision.json` (ADR
26-10-16-423 §6). A single box has the state of every feature in `runtime.agentStatus.provision`, as
the server keeps it (`agentreport.Reduce`).
A row of `discobox ls` has the features that are not ready in
`runtime.agentSummary.provision`. A `view=summary` row, which the console lists,
has only `provisionFailed`. `sandboxProvisioning` turns them into one line: the features still provisioning, or the
ones that failed, and nothing once all are ready. A single feature in progress
also says how far its step has got, rendered as the wait for a box renders it
([`sandboxcreate`](internal/sandboxcreate/DESIGN.md), `ProgressText`). When the agent has a retry
scheduled, the summary says it is retrying (ADR 26-11-19-797). The ERROR
column in `discobox ls` uses this summary when there is no recorded error or
automatic repair cause. Under the console's cursor it takes the name's place, after an error and a blocked agent's text.

`discobox admin box reprovision` runs a running box's failed features again
in place (`reprovision.go`, [ADR 26-11-11-560](../docs/adr/26-11-11-560-reprovision-reruns-a-running-boxs-failed-features-in-place.md)).
It follows the run in that same recorded document, as a provisioning wait
does (ADR 0060): a record older than the agent's answer is the one before the
run and is passed over; the features the run provisions are each one seen not
done; it fails naming each that failed again. Two answers that are not the
agent's are said as such: net/http's plain 404, the route missing in the
server, the pool agent or the box's agent (all gained it in one release; a box
running through an upgrade keeps its old agent), names all three and
`discobox admin box upgrade`; a 502 with no body, a proxy on the way that
could not reach a restarting box, says so. The console offers no reprovision.

## Following State Changes (`discobox events`)

`discobox events [DISCOBOX]` prints the project's sandbox events as they
arrive, from the server's event stream
([ADR 26-10-29-316](../docs/adr/26-10-29-316-sandbox-state-changes-are-a-resumable-event-stream.md)):
first each discobox's state now, then each change (`events.go`).

- It reads the stream over the plain HTTP client, as `admin pool logs` does,
  since the generated client reads a response whole. `pkg/sse` parses it,
  shared with the `discobox-box` monitor; the command keeps the cursor, and
  decodes the data through
  a local struct: `SandboxEventData` is in `server.yaml` but has no generated
  type, since no operation's body is it.
- A dropped connection reconnects after the server's `retry:` with the last
  ID the stream gave in `Last-Event-ID` — an event's, or one the stream sent
  alone to say where it stands — so nothing prints twice and nothing is
  skipped. The first connection's failure is the command's, as is a 4xx on
  any later one; a later 5xx or network failure is waited out. A stream that
  sends nothing for `sse.QuietAfter` (three of the server's `sse.PingEvery`
  comments) is taken for a half-open connection and dropped.
- `DISCOBOX` filters client-side, by the ID `resolveListedSandbox` gives; the
  route has no filter. A `reset` is printed whatever the filter.
- A line is the time, what happened, the name (the event's: what `ls`
  calls the box without its program's msg, so the two match by name; ADR
  26-12-01-572; `-o json` carries the `handle` beside it) and ID, then
  `state=`,
  `desired=` when it is not `present`, `power=`, `agent=` with the
  program's state, what it is blocked on and its app, and `tags=` when it has
  any (ADR 26-11-01-560 §2). Then what raises a console band on the box, each
  only when present (ADR 26-12-02-358 §5): `approvals=N`, with the kinds in
  parentheses when any is not a credential request (`formatApprovals`),
  and `rejected=N`. The text line gives counts, never a request ID or
  secret. `-o json` carries the IDs, so a script can tell a new request from
  one it has seen. An older server may still send a `harnessChanges` field,
  and the CLI does not decode it. In a box with the discobox API, `discobox
  events` reads the box's whole project, as `ls` does. `-o json` is one line of
  JSON per event (`writeTerminalSafeJSONLine`): its `id`, `event` and `data`.
- The console reads the same stream through the same `readSandboxEvents`, to
  know which box to read again rather than to draw an event (`sandboxFollow`;
  "Many Servers" above).

## Telling the Host (`discobox notify`)

`discobox notify` raises a desktop notification when a discobox starts
waiting on its person, with no console open
([ADR 26-12-02-939](../docs/adr/26-12-02-939-discobox-notify-tells-the-host-when-a-box-waits-on-a-person.md);
`notify.go`).

- It follows the event stream of every server `ls` lists (`servers`), one
  goroutine each, over the same loop `discobox events` uses
  (`streamSandboxEvents`). A server down or refusing a connection is waited
  for, said once; one answering 4xx is no longer followed. It never starts a
  server (`autoStart` false).
- Each event's `approvals` and `rejections` go through
  `attention.Seen`. What is new raises one notification for the box, its
  lines in the console band's words (`CredentialRequest.Notice`,
  `SecretRejection.Notice`) from one inbox read and one refusals read
  through `apiDataSource`, the console's own decoding; a plainer line when a
  read fails. A refusal on several boxes (a harness's) is announced once.
  The stream's opening snapshot is not a baseline: what is already waiting
  is announced once.
- `desknotify` raises it. When that fails the bell rings on stderr (and
  always, with `--bell`), and the reason is printed when it differs from the
  last one printed. Every notification is also a line on stdout.
- A box is named as `ls` names it, its name (`sandboxName`) from one read of
  the box when announcing, else the event's `name`, which is the same name; a primary nobody
  registered by the name it offers, when more than one server is followed.
  Names are only said: what is remembered is keyed by the server's address,
  which a name resolving mid-run cannot change.
- One per user: `notify.lock` in the CLI state directory, the holder's pid
  named to a second.

## Sandbox Name and Activity

The NAME a sandbox listing shows is `Sandbox.name`, computed by the server
(`model.Sandbox.ListedName`) and read verbatim here (`sandboxName`) — `discobox
ls`, the console list, and any other client name a sandbox the same way because
the server names it. A name set with `discobox rename` (the discobox's meta
name, ADR 26-10-12-026) replaces the window title in it. What the program
reports over OSC 7501 while the box runs is `Sandbox.activity`: `ls`'s ACTIVITY
column, and dim after the name on the console's row, never part of the name
(ADR 26-11-19-075), so a name copied from `ls` keeps resolving while the
program works. A server from before `name` sends none, and `sandboxName` works
it out by the server's own rule (`sandboxmeta.Name`) from what that server does
send: the given name, else the primary terminal's window title, else the
configured name, else the ID. Never from that server's `displayName`, which
ends with the msg: the name is matched against arguments and prefilled into
the console's rename dialog. The console's window
title and primary tab join the two (`sandboxmeta.Title`) from the msg and title
the attached stream reported, which are newer than the poll's. The given name
resolves alone as any listed name does (`listedName`); `admin box update --name` still edits the configured name,
which `configuredName` arguments match.

The console's row therefore carries both: `Sandbox.Name` is the name
and `Sandbox.ConfigName` the configured one (`toTUISandbox`, trimmed the way
the server trims it before falling back to the id). Its status line says the
configured name under the cursor, since that is the handle the discobox was
created with and the row has usually stopped showing it. Rename sets the meta
name, which the row then shows, so it is offered on every row but an archived
one, which cannot be started to take the write.

## Choosing a Sandbox Interactively

Every command that acts on one discobox takes it as a positional `DISCOBOX`
and resolves it with `selectSandbox` (`internal/cli/picker.go`): an address,
or the NAME `discobox ls` prints, an ID or a short ID, on every server
([Many Servers](#many-servers-adr-0116)). One that names nothing is an error,
and so is a blank one: `selectSandbox` refuses it rather than take it for none.
Only zero arguments fall back to a pick (`pickSandbox`, through
`selectOptionalSandbox`), so a `[DISCOBOX]` is optional only
where nothing follows it but a `--` (`exec`, `tools`, `admin exec create`) or
nothing at all (`attach`, `push`, `proxy`, the `ls` of `admin exec`,
`terminal` and `service`, `audit ls|hooks|execs`); a command with another
positional requires it first (`admin terminal screen DISCOBOX TERMINAL_ID`)
([ADR 26-10-24-254](../docs/adr/26-10-24-254-a-discobox-is-one-positional-and-flags-take-one-type-each.md) §1). The pick:

- Candidates are what `discobox ls` shows, less the archived discoboxes, which
  have no runtime to act on (`listProjectSandboxCandidates`,
  `sandboxCandidates` across servers — see
  [Many Servers](#many-servers-adr-0116)): every discobox in the project,
  whichever directory and machine created it
  ([ADR 26-10-10-954](../docs/adr/26-10-10-954-ls-lists-every-discobox-and-narrows-by-on-source-and-tag.md) §3).
  Nothing a command acts on is scoped to the directory it is run in.
- One candidate is used without asking. Several with a terminal on stdin and
  stderr open the inline Bubble Tea picker; several without one is an error,
  since there is nobody to ask. None is an error too.
- Every row carries where its discobox came from — its source, or `no source`,
  and the machine when `Origin.hostId` is not this host's — because across
  folders that is the only thing telling two identically named discoboxes
  apart. A name is matched across the same candidates (`matchSandboxArg`), and
  one that more than one answers to is refused with the IDs to choose between.
- The origin is its own column, budgeted against the terminal width
  (`columnBudgets`) and dropped entirely when there is too little left to read
  — the picker is an inline program, so a card wider than the window does not
  merely wrap, it smears, the repaint counting lines it drew rather than lines
  the terminal made of them. Shortening elides the path's front and keeps the
  machine name whole, that being what the prefix is there to carry, and a
  shortened origin is drawn unhighlighted because the query's offsets were
  measured against the whole string.
- The picker prompts on stderr so the command's stdout stays a clean stream.
- Sandbox picker labels read the server's `Sandbox.name` (`sandboxName`), exactly like
  `discobox ls` and the console; configured-name and ID fallbacks only defend
  against an incomplete response. Name resolution still uses the configured
  name, as described above.
- A row's detail is `discobox ls`'s answer in the same words: the runtime state,
  the CHANGES word from `sandboxGitState.changes` (dirty, ready,
  partial, clean), and when it was last touched — so the choice between two discoboxes
  can be made on which one holds work. The git word is dropped rather than drawn
  as `-` when no agent has reported: a blank cell reads as a column, a dash
  mid-sentence reads as a value. The detail is fuzzy-matched like every other
  field, so `/dirty` and `/` plus a directory name both filter. The picker
  lists with the summary view: `sandboxGitStatus` reads a row's agent
  summary, served or derived from a full row (`agentsummary.Of`), so the
  picker, `discobox ls` and the console give the same CHANGES and DIFF.
- `pickOne` is resource-independent: callers supply `pickerItem`s, the wording
  for the empty and ambiguous cases, and optionally the wider list `a` offers.
- `/` opens the same search line the console's F1 help uses; it is absent
  until asked for. Typing there fuzzy-filters and re-ranks the list
  (`internal/cli/fuzzy.go`):
  a subsequence match over each item's title, ID, and detail, scored to favour
  contiguous, word-start, and early matches, with title weighted over ID over
  detail. Matched runes are highlighted; the list scrolls in a 20-row window.
  Enter closes the search line and leaves its filter applied; Escape abandons
  it. Outside search, arrows, `j`/`k`, and `ctrl+p`/`ctrl+n` navigate, Enter
  selects, and Escape cancels.
- Ordering with no query is the last sandbox picked for this project (marked
  `last used`), then most recently updated; the tie-break between equally scored
  matches is most recently updated. Typing hands ranking entirely to the query:
  the remembered pick gets no standing edge once the user says what they want.
- The last pick per `recentKey` is remembered in
  `<state>/recent-selections.json` (`internal/cli/recent.go`),
  keyed `sandbox:<projectID>` because the candidate list is per project. It is
  derived convenience state, not configuration, so it lives under state, is
  written atomically, is trimmed to the most recent entries, and every read and
  write is best-effort — a missing, unwritable, or corrupt file only costs the
  ordering, never the command.

## Attach Stream Pattern

Terminal and exec attach use the same framed stream protocol and the same
session, `pkg/execstream/client`.

- The session is not defined here either. `pkg/execstream/client` owns the attach
  session — output demux, resize tracking, signal forwarding, suspend — and
  `pkg/execstream/frame` owns the wire format. This module supplies transports
  (`directAttachFrames`, the reconnecting frames) and policy, and never
  re-declares a frame constant: the compiler cannot catch a mirror that has
  drifted, and a corrupted stream is the first symptom.
  See [ADR 0008](../docs/adr/0008-attach-stream-packages.md).
- An exec attach asks for the subprotocol `discobox-exec-keepalive`. When
  the agent agrees it, the attach is a `pkg/execstream/keepalive` `Conn`
  ([ADR 26-11-24-684](../docs/adr/26-11-24-684-an-exec-attachs-keepalive-is-a-frame-in-its-own-stream.md)):
  the keepalive is two frames in the attach's own stream, queued behind input
  and output with no deadline of its own, so neither a paused consumer nor
  stdin backed up behind a command can end the attach. It pings every 30s,
  answers the agent's pings with queued pongs, takes the agent for gone only
  when a read has waited 40s (plus the grace below) with nothing arriving,
  and closes the attach once it has read the exit frame. Its `Probe` is a
  keepalive ping, not skipped up front for a pending write, so a heartbeat's
  round trip includes the queue ahead of it; one whose ping could not even be
  written before its timeout, behind stdin a command is not reading, returns
  `execstream.ErrProbeSkipped`. No websocket ping is sent or answered.
- An attach whose agent does not agree it (an older agent) runs
  `pkg/wskeepalive`'s keepalive, the same one the sandbox agent's fallback
  runs (`shimproxy`): `websocketAttachFrames`
  marks its reads and input writes on the dial's `Watch`, the dial answers
  pings through `Watch.AnswerPing`, and the server is called dead only for a
  ping that failed or went unanswered while the attach was idle the whole
  time, a read waiting and no input write pending, begun or ended. A consumer
  that paused (`| less`) stops the reads, so a pong missed then is unread;
  stdin backed up behind a command not reading it holds the websocket's one
  writer, so no ping, pong or timing `Probe` is sent behind it (`Probe`
  returns `execstream.ErrProbeSkipped`). An unanswered ping is judged only
  once the read has waited as long as the reads were stopped (a paused or
  slow consumer), summed since the agent last answered a ping and capped at
  2 minutes; pings are still sent meanwhile, and an answer starts the count
  again: TCP
  may hold a segment it dropped meanwhile for that long while the agent's
  output write stays pending
  ([ADR 26-12-11-473](../docs/adr/26-12-11-473-a-keepalive-waits-out-the-quiet-a-stall-of-reads-leaves.md)).
  The cost: a server that vanishes while the attach is backed up is not
  found by the keepalive. Behind a
  blocked input write, TCP's retransmission timeout fails the write, many
  minutes on Linux defaults, and only then does a resumable attach reconnect;
  behind a paused consumer, it is found once the consumer reads again and
  that grace has passed. The
  30s/10s constants bound detection only for an idle attach whose agent has
  answered a ping since its reads last stopped; until then the grace above
  comes first.
- Everything the session does to this machine goes through `client.Console`:
  raw mode, terminal size, signal delivery, stopping and resuming, and putting
  the display back. The real one is `client.OSConsole`; it is the seam that lets
  suspend ordering, the signal set, and the reset be tested without a PTY,
  including on platforms this repository cannot run.
- A terminal lent to a remote program is handed back as it was lent. The attach
  ends where it stands — detached, disconnected, killed — so the program that
  turned on the alternate screen, mouse reporting or bracketed paste never
  turns them off, and the session does it instead, after the remote's last
  output and before the mode goes back. It undoes what the output stream turned
  on and left on (`client.displayState`), never a fixed reset: turning off a
  mode that was never on is not a no-op — leaving an alternate screen that was
  never entered and resetting the scrolling region both move the cursor — so a
  remote that changed nothing is handed back a terminal nothing is written to.
  The caller's screen and scrollback are never cleared.
- What that follows is `Options.Terminal` — the remote runs under a PTY, so
  what it writes is the caller's screen — and not `RawMode`, which is about
  whether this side's keys are taken. `exec -t` without `-i` is the case that
  separates them: a remote PTY drawing on a terminal whose keys stay cooked.
- Keep frame read/write, output frames, resize frames, signal forwarding,
  raw-terminal setup, close-input frames, and attach teardown in that session,
  never in a caller.
- Keep resource-specific behavior in the resource file: terminal detach
  filtering belongs with terminal commands, and exec interactive/non-interactive
  stdin behavior belongs with exec commands.
- If the attach websocket cannot be opened, fetch the exec once more and report
  terminal status, exit code, and runtime error when it already exited. A gone
  shim socket commonly means the command finished before attach, so the
  transport error alone is not the useful failure. When the sandbox-agent
  rejected the attach with a definitive status (`404`, `409`) its own message is
  reported verbatim instead: it knows why, and the client's inference would only
  repeat or contradict it.
- Nothing polls for readiness before attaching, on either path. `discobox run`
  creates, delivers the source if it must be pushed, and attaches — in the
  window or as a stream; the attach itself waits, at
  each tier for what only that tier can see — the control plane for the sandbox
  to be dispatched to a live pool and to be usable rather than mid-delivery, the
  pool agent for the container, the sandbox agent for the primary terminal's
  launch and install (ADR 0039). A client-side readiness poll — for
  `displayState: running`, then for a primary past `installing` — would cost a
  request per second of provisioning for facts the server knows the instant
  they change, and every client would reimplement it. `--wait` on
  `admin box create` is a different thing: there the wait *is* what was asked
  for.
- The wait is narrated, and the narration never gates it. `attachSandboxTerminal`
  starts `watchProvisioning` before the dial and takes it down the moment the
  dial returns — which is exactly when there is nothing left to wait for, since
  the sandbox agent accepts the websocket only once the primary terminal is
  launched and installed. It reads the discobox's recorded phase rather than
  deciding anything from it, and an unreadable discobox says nothing rather than
  saying something wrong. See "Saying What a Wait Is For".
- `primary` (`primaryExecID`) is accepted wherever a terminal/exec ID is: it is
  the sandbox-agent's virtual id for the current primary terminal, so it must
  bypass short-ID resolution and reach the agent unchanged. It is the only
  selector that relaunches a stopped primary terminal — attaching a real ID
  addresses one session and fails once that session has ended.
- Do not fork a second terminal/exec attach loop for a new stream feature. Add
  an option or callback to the shared session when the behavior is protocol
  plumbing; add resource-specific code only when the semantics differ.
- Harness-terminal attaches use the shared reconnecting framed transport in
  `pkg/execstream/resume`. It retries websocket failures with capped exponential
  backoff, restores resize/readiness state so the sandbox shim repaints the
  terminal, and stops retrying once the authoritative exec record is terminal.
- The reconnect decision (`sandboxExecAttachDone`, consulted before every redial)
  asks whether the command finished or the runtime disappeared underneath it. A
  recorded `exited` is the command's own result — Ctrl-D, the harness finishing —
  and ends the attach with its exit code; `failed` never started, so retrying is
  pointless. `lost` is an ungraceful disappearance (unit gone, no exit recorded):
  reconnect, because the redial's attach relaunches — but only for the virtual
  primary id, since nothing can ever revive a concrete one. The relaunched
  terminal is a new process, so the attach starts its resumable session over
  there instead of resuming (see the resumable-actions bullet below).
- Nothing in a reconnect loop starts a server. The redial and the reconnect
  decision both ask `App` for a client, and autolaunch happens at most once per
  invocation (see the auto-start section above), so a server that goes away
  mid-attach is reported rather than replaced.
- A terminal cannot outlive its sandbox. When the exec read fails and the
  sandbox is `stopping`, `stopped`, or `failed`, the attach ends rather than
  reconnecting forever — the stop is observable, so the client acts on it instead
  of looping against a runtime that is gone. No attach restarts the sandbox;
  `discobox attach --raw` (`internal/cli/attach.go`) is deliberately a thin wrapper
  over `attachSandboxTerminal` with the virtual primary id, after only the
  refusal of an archived discobox, and
  the client never starts a sandbox to keep an attach alive.
- The way out of a terminal attach is the leader then `d` (`detachFilter`,
  `internal/cli/sandbox_terminals.go`), matched over the raw input bytes and
  nothing else: `pkg/execstream/client` never learns the chord, and never learns
  where the leader came from. The leader is the console's
  (`internal/keys`, `App.leader`), resolved once from `DISCOBOX_LEADER` in
  `App.validate` so a misspelling is reported before a terminal is handed over,
  and `App.detachHint` is the one spelling the messages print. `d` with the
  leader's modifier still held (Ctrl-D, Alt-D) counts as the second key
  alongside a bare `d`, the leader typed twice sends one literal leader, and a
  leader that qualified nothing is delivered with the key that followed it —
  the same bargain `termpane` makes in a pane, so the keystrokes mean the same
  thing either way. Keys are byte sequences, held only while they could still
  become one the filter waits for, so an Alt leader is found across reads and
  an arrow key's `ESC [` goes straight through. An Escape that ends a read is
  the one undecided case: it is flushed after `escapeTime` (50 ms, Neovim's
  `ttimeoutlen`), tmux's `escape-time` pattern, so a lone Escape never waits
  on a next keystroke. An inner program that turns on the kitty keyboard
  protocol makes the outer terminal send `CSI … u` for a chord, which matches
  no leader, Ctrl or Alt. Docker's Ctrl-P Ctrl-Q is not used: it takes
  a key programs want (Ctrl-P is history-back everywhere) and matches nothing
  the console does.
- The other way out is repeated Ctrl-C, and it is the session's, not this
  module's: `pkg/execstream/client` owns the escape because the evidence it needs
  is the stream's own (`execstream.Delivery` acknowledgements), and because a
  stalled attach must be escapable from the signal path too, where no input
  copier runs. An interrupt counts when it is raised, not when its frame gets
  onto the wire, so a write stuck behind the caller's own input never holds
  back the interrupts that should end it, and one the transport has not
  accepted is unanswered whatever else arrives. Interrupts count only while
  the remote demonstrably has not applied them and only at human cadence, so
  hammering Ctrl-C at a healthy remote still reaches the remote; the second
  unanswered one prints `interruptNotice` and the third ends the attach with
  `client.ErrInterrupted`, which every attach call site turns into a silent
  exit 130 (`interruptedExit`), the status a shell reports for an interrupted
  command. The message is this module's because it names the thing that went
  quiet and ends its lines the way the attach's terminal mode requires.
  Contrast the detach chord: that one is a configurable key with no protocol
  meaning, so the session never learns it.
- Resumable actions (input, signals, and close-input) carry monotonically
  increasing positions. The client retains a bounded window until the shim
  acknowledges applying them; reconnect resends the unacknowledged suffix and
  the shim deduplicates it by logical-session token. When the reconnect lands
  on a replaced process — a terminal relaunched under the same exec id — the
  unacknowledged suffix, including input typed while disconnected, is
  abandoned rather than typed into the new process, and the replay repaints
  its screen. A full window backpressures
  stdin instead of silently dropping accepted input. Resize is idempotent state,
  so only its latest value is retained and restored.
- A plain exec attach (`attachSandboxExec`, `internal/cli/sandbox_execs.go`) —
  `discobox exec`, `admin exec create`, `discobox tools git`, everything that is not a
  harness terminal — follows the same PTY/no-PTY split as replay itself:
  `openExecAttachConn` picks the reconnecting transport, replay included, when
  `tty` is true, and the direct one otherwise. A TTY exec's screen can be
  repainted on reconnect exactly like a terminal's; a piped exec's output has
  no such buffer — resuming it would need byte-exact output positions, which
  the shim does not provide — so it stays direct and fails on disconnect.
  It sets `RequireExit`: a stream that ends without the exit frame (closed, or
  an Error frame) is a cut, never the command's success, and
  `execStreamCutError` reads the exec's record to say whether the command is
  still running or ended after the cut, and names `admin exec logs` for the
  rest of its output (#1831). Whichever transport, the command's result is
  then read from the exec's record (`sandboxExecOutcome`), and only `exited`
  with code 0 is a success: a record still running after the stream ended
  (a TTY attach's Error frame) is an error, not exit 0.
  `SignalReady` and `OtherErr` are set to match: they only make sense once
  replay is in play, and only exist on the TTY branch.
- Connection lifecycle notifications are transport events, not terminal output.
  CLI attach ignores them; the console, which draws the session in a pane,
  renders them as that pane's status (`framedTerminal.Events` →
  `tui.TerminalEvent`), because a reconnect never appears in the output — the
  stream simply carries on — so it is reported there or not at all.
- Resumable attaches can subscribe to timing events without parsing terminal
  output (`execAttachOptions.timing`); no CLI or console path subscribes, and
  only tests set it. A websocket heartbeat measures the physical proxy path to the
  sandbox-agent; an action-acknowledgement sample measures from client
  acceptance until the exec host applied the positioned input at the PTY
  boundary. These are separate sources because a healthy websocket alone does
  not prove the shim is applying input promptly. Terminal output remains opaque:
  a low delivery RTT can exonerate the attach path, but the client cannot
  reliably correlate an arbitrary output frame to one keystroke or claim that
  the application echoed it. Follow the status interpretation and hysteresis
  policy in [`pkg/execstream/resume/DESIGN.md`](../pkg/execstream/resume/DESIGN.md)
  when exposing these events in a CLI or TUI.

## Port Forwarding (ADR 0049)

`discobox proxy` holds a local port open for every port a sandbox reports: those
its user's processes listen on, and those a service declares (ADR 0076) — a
root-held port is forwarded only when declared or named with `--port`.
The mechanics are `internal/portforward`, which knows nothing about sandboxes:
it is given a `Dialer` and a set of `Target`s, and owns picking local ports,
accepting, splicing, and reporting. `internal/cli/proxy.go` supplies the two
sandbox-shaped halves — the listing (`fetchSandboxPortTargets`) and the transport
(`sandboxPortDialer`, `internal/cli/port_tunnel.go`) — and prints the events. The
console runs the same forwarder over the same transport and draws the events
instead (below).

- The ports come from the running sandbox, not from its row. `withLivePorts`
  (`internal/cli/live_ports.go`) asks `GET .../agent/status?only=ports` and puts
  the answer in the row it was given as `agentStatus.ports`, where the code that
  reads ports already looks. It asks nothing when the row already has ports,
  which an older server reports. A 404 means no ports, because the server has no
  such route, and so does the 409 of a sandbox that is not running
  (`sandboxcreate.NotRunning`). Any other 409, such as the one for a pool that
  cannot be reached, is a failed listing, which
  changes nothing that is forwarded. `discobox proxy` says a failure once while it
  stays the same. The console asks for the sandbox in
  focus, on each beat, and waits at most 2 seconds.
- The transport is the control plane's `/api/projects/{p}/sandboxes/{s}/tcp/attach`
  websocket, which is ADR 0024 §3's tunnel exposed at the HTTP edge. Each
  forwarded connection is one websocket, and `tunnelConn`
  (`internal/cli/port_tunnel.go`) presents its
  `Input`/`Stdout`/`CloseInput`/`CloseOutput` frames as a `net.Conn`, so
  everything above it is a plain TCP proxy and a half-close survives the trip
  in both directions (ADR 0024 §4): `CloseWrite` sends `CloseInput`, and an
  incoming `CloseOutput` is this conn's `io.EOF` — which says nothing about
  whether it can still be written to.
- A UDP port ([ADR 0109](../docs/adr/0109-a-bound-udp-port-is-listed-and-forwarded-as-datagrams.md))
  is the report's `protocol: udp` — the one value that is not a TCP port, and
  so the one `portNetwork` maps to `portforward.UDP`. It rides `/udp/attach`,
  and the same `tunnelConn` in datagram mode: one `Write` is one `Input`
  frame, one `Read` returns one `Stdout` frame and truncates rather than
  spilling into the next, the contract a connected UDP socket keeps. The
  forwarder binds it by the same nearest-number rule in UDP's own port space,
  and invents flows: each local peer address gets its own tunnel — so its own
  source port in the sandbox — ended after 60 seconds with nothing either way,
  and a peer whose tunnel would not open is held off a second before its next
  datagram tries again. A flow leaves its binding's table before teardown, and
  a quiet one never while a datagram is queued for it, so a datagram sent as a
  flow goes idle starts the next flow rather than being lost. A flow whose
  tunnel breaks, or never opened, drops what was queued for it — a loss UDP
  already allows for. It is dialed at a literal loopback address (`udpDialHost`), never
  `localhost`: a UDP connect never fails, so a name would pin whichever family
  resolved first. For the same reason a loopback UDP binding listens on both
  `127.0.0.1` and `::1`, at one port — a local client of `localhost` may send
  to either and cannot tell it chose wrong. Binding sockets ask for a send
  buffer of several maximum datagrams (`socketSendBuffer`): macOS refuses to
  send a datagram larger than the buffer and defaults UDP to 9216 bytes, so a
  larger reply would otherwise never reach the local client.
- A port is bound at its own number when that is free and at the nearest one
  above it when it is not, so a sandbox's 8080 is `localhost:8081` when
  something local already has 8080. A privileged port gets one try at its own
  number and then the search at its unprivileged twin — 80 becomes 8080, 443
  becomes 8443 — because scanning 80..144 as an ordinary user only ever ends at
  a random ephemeral port. The `Bound` event carries why a port moved
  (`Moved`), read from its own number's bind error rather than the number: a
  permission refusal says the port may not be bound here (below 1024, that it
  needs privileges), anything else says it was taken, which a root user's held
  80 still is.
- Bindings are sticky. A port that drops off the listing keeps its local port
  and is reported gone; the same number is reused when it comes back. A dev
  server restarting is the common case, and a URL the user has open must not
  move under them.
- A port a service declares (ADR 0076) is printed with the service's name and
  id. The declaration can arrive after the port is bound, so a bound port whose
  service changes emits its own event (`Renamed`) rather than staying unnamed.
- A forward is open to every program on this machine, so the desktop
  (`sandboxservices.DesktopID`), a shell in the box, refuses a request without
  its access token (`sandbox-agent/desktop/DESIGN.md`). When its port binds,
  `proxy` reads the token from the box's service listing and prints the link
  that carries it (`proxyDesktopLink`, built by `sandboxservices.DesktopURL`,
  as the console's is). A box that reports no token, one whose agent predates
  it, gets a link without one.
- `--port` narrows the set to the ports named — `8080`, `8080/tcp`, or
  `5353/udp` — and forwards them whether or not the listing mentions them yet.
  Naming a port asserts it is there, and the report is a poll behind
  (ADR 0046); a flag that waits for the listing to agree is useless in the
  minute after a server starts, which is the minute it is reached for. What the listing does say about a named port — the address to
  dial, what it speaks, the service it belongs to — is still used.
- The console runs the same forwarder. Opening a workspace opens one
  (`apiDataSource.Forward`, `internal/cli/tui_forward.go`) and detaching closes
  it, so the local ports live as long as the attach — a workspace switched away
  from keeps them (see `internal/tui/DESIGN.md`); the window
  sees only a `tui.Forward` — what is bound, and a wake-up when that changes —
  and draws the sandbox ports on its header as `8082->8080`, with the web ones
  linked to `http://localhost:8082`. A binding carries whether it is the UDP
  one, because the TCP and UDP ports of a number can land on different local
  ports. It binds loopback only, with no `--address` to widen it: a window has
  no business opening a sandbox's ports to the network on the strength of
  having been attached to.
- The listing is what the sandbox says it serves, not only what it was seen
  listening on: a service may declare a port the sandbox cannot discover — one
  a nested container published or a socket-activated unit bound, root's socket
  either way ([ADR 0076](../docs/adr/0076-a-service-may-declare-a-port-discovery-cannot-see.md))
  — and it arrives in the same array, with no addresses and a `declared` mark.
  Nothing here treats it specially: a port with no reported address is dialed at
  the default host, which is the answer for a published or activated one.
- The listing is polled rather than streamed. The project's event stream
  ([ADR 26-10-29-316](../docs/adr/26-10-29-316-sandbox-state-changes-are-a-resumable-event-stream.md))
  carries no ports, and the sandbox agent finds a port on its own cadence
  (ADR 0046), which bounds how fresh the answer is.

## Resource Views

`discobox admin pool resources [POOL]` and `discobox admin box resources
DISCOBOX` read the accounting the pool agent reports (ADR 0071). Both are
plain reads of `pool.resources` and `discobox.runtime.resources` — the CLI
computes no rates of its own, because the figures are only comparable when one
agent differenced them over one tick.

The pool view exists for its **totals**, not its rows. Per-discobox CPU is
additive and comparable within a pool, so the table sums it and subtracts it
from the pool's own load: what is left is overhead, and naming it (the pool
agent, BuildKit, the registry, the proxy) is what turns "the pool is busy and
every discobox is idle" from a mystery into a build in flight.

Three display rules follow from the contract rather than from taste:

- **Absent is not zero.** A discobox with no rate prints `-`, never `0.00`.
  "Not measured yet" and "idle" are different claims, and the first report after
  an agent restart has counters but no rate.
- **Memory is two columns.** CHARGED is the cgroup's; RESIDENT is the processes'
  summed, which double-counts shared pages. Neither substitutes for the other,
  so neither is dropped.
- **Cache appears once, at the pool.** It is one shared tree, so a per-discobox
  cache column would sum to N times the truth.

Processes are ranked by rate, which is the pool agent's ranking, not a
re-sort here. `--processes` folds the per-discobox process tables into the pool
view for the case where the ranking alone does not name the culprit.

Generated API types are held **by pointer** when they go into a `map[string]any`
for `--output json`. Their optional fields encode through their own
`MarshalJSON`, and a value inside an `any` is not addressable, so `encoding/json`
would reflect over the optionals instead and fail on every unset one.

## Pool Host Console

`discobox admin pool console [POOL] [--] [CMD...]` opens a root shell, or runs
one command as root, on the machine hosting a pool's runtime — a WSL guest, a
libkrun microVM, a vz VM, the local Docker host — for debugging that backend
([ADR 0051](../docs/adr/0051-the-pool-console-attaches-through-the-driver.md)).
A command runs over pipes
([ADR 26-12-04-307](../docs/adr/26-12-04-307-the-pool-console-runs-one-command-with-no-terminal.md));
the shell, and a command with `-t`, run on a terminal the agent makes on the
pool's host ([ADR 26-12-11-469](../docs/adr/26-12-11-469-the-pool-consoles-interactive-shell-runs-on-a-pty-the-agent-makes-over-the-execs-pipes.md)). Both need a terminal on stdin, and are refused
before anything is dialed without one.

It shares `splitTargetCommand` with exec: the first positional is the pool,
with an optional separator before its command; a leading `--` uses the default
pool. CLI flags go before the pool, and command flags pass through unchanged.

It reuses `pkg/execstream/client.Session` over a websocket to the control
plane's console route, and `RequireExit` makes a stream that ends without an
exit status an error either way. A command runs without raw mode, resize
tracking or the detach chord: stdin is attached and sends EOF, stdout and
stderr stay separate, and the terminal stays in cooked mode, so Ctrl-C reaches
the command as a Signal frame, which the route delivers. A terminal is raw,
sends its size in the query (`rows`, `cols`, and `tty=true` for a command) and
then as Resize frames, and leaves on the detach chord or a hangup
(`DetachOnHangup`), exiting 0; Ctrl-C is a byte the remote terminal turns into
a signal. The shell ends with the session: there is no exec to create first, no
reconnecting transport and nothing to reattach to, and no resume is reported.

## Pool Host Logs

`discobox admin pool logs [POOL]` prints what that pool's backend recorded
about its host — a guest's serial console, a Docker daemon's journal, whatever a
scripted backend prints — with `--tail` and `--follow`. It is the console's
companion for a host it cannot run a command on: the console needs the host's
Docker daemon, and this is what says why there isn't one.

It shares none of the attach machinery, because there is nothing to attach to:
it is a plain streaming `GET` copied to stdout. Two details make it usable as a
tool rather than only as a screenful:

- The log goes to stdout and everything the CLI has to say goes to stderr, so
  `discobox admin pool logs > console.txt` captures the host's log and nothing
  else. What the backend actually opened is named on that stderr line, since
  there is no uniform pool host log
  (`server/providers/DESIGN.md#pool-host-logs`) and the bytes do not say which
  record they are.
- `--tail` defaults to 200 rather than to everything. A guest console log spans
  every boot the pool has ever had, and the operator running this almost always
  means the most recent one; `--tail 0` asks for the whole thing.

## Terminal I/O (`send`, `send-key`, `capture`, `wait`; `admin terminal screen|input|wait`)

The terminal routes of [ADR 0137](../docs/adr/0137-a-terminal-can-be-read-typed-into-and-waited-on-without-attaching.md)
have two faces.

**The everyday commands** (`internal/cli/terminal_drive.go`), at the top level
and named as rex names them
([ADR 26-11-04-204](../docs/adr/26-11-04-204-help-is-grouped-and-colored-and-a-terminal-is-driven-from-the-top-level.md) §§2–5),
take `DISCOBOX` first and always — none picks a box — and the terminal by
`-t`, `primary` by default:

- `send` types its words, joined by spaces, as one text part (a paste where
  the program asked for one); it never presses Enter.
- `send-key` presses tmux-named keys (`terminalKeyNames`) and refuses a word
  that names none, rather than typing it.
- Both print nothing; `-o json` prints the route's answer.
- `capture` prints every row of the screen, blank ones included; `--trim`
  drops the blank rows below the last line written, as `admin terminal
  screen` does. It is a snapshot and never waits: a refused read reads the
  box (`captureRefused`), and one `starting` or `repairing`, which has no
  screen yet, ends with its state on stderr ("is still starting", "is still
  repairing") and exit 124, as `wait`'s `--for` does; `error` ends with
  `sandboxFailureReason`; any other refusal stands as the server answered it.
  `wait` reads the box the same way (`refusedTerminalBox`).
  While an exited terminal lingers, capture prints its final screen with
  `terminalExitedNote` on stderr. The terminal takes no further input.
- `wait --until` sends `blocked[:KIND]`, `idle`, `done` and `error` as
  individual OSC 7501 states and prints the state that held. A blocked kind
  can also be a waiting tag, `needs-input` or `blocked`, matched by the
  sandbox agent. An agent error ends any wait on a state. `idle[=D]` also
  requests terminal quiet for D (default 5s), gated by the effective report
  in the shim. The other conditions are `exit` and named hooks
  (`hook:NAME` for a reserved word, including the removed `finished`).
  See [ADR 26-12-07-631](../docs/adr/26-12-07-631-wait-names-the-states-an-agent-reports.md).
  A word that looks like a misspelled keyword (it, or its
  part before a `:` or `=`, one edit from a keyword or the keyword with up to
  two letters added, ignoring case: `nearWaitKeyword`) is refused with the keyword it suggests, since a hook no
  harness emits would wait out `--for`; a real hook named so is written
  `hook:NAME`. Any other bare word must be a hook the box's harness
  publishes, by its own or canonical name, read from the sandbox's harness
  config (`checkHarnessHooks`, one read made only for a bare word);
  `hook:NAME` and a harness declaring no list are not checked
  ([ADR 26-12-01-879](../docs/adr/26-12-01-879-wait-until-refuses-a-hook-the-boxs-harness-does-not-publish.md)).
  Its first call counts from the terminal's last input
  (`fromLastInput`. A terminal never sent input counts from the start of
  its run) unless `--after` names a point; one that runs out its 60s
  is made again from the resume point it answered, until something holds or
  `--for` passes (exit 124). A `--for` given is a limit even at `0s`, which
  makes one call at the route's shortest bound (1s) and gives up. Leaving
  `--for` out waits without a limit. A terminal whose program has exited ends
  any wait with exit, whatever `--until` named
  ([sandbox-agent Runtime Rules](../sandbox-agent/DESIGN.md#runtime-rules)).
  It prints what held as `--until` would write it (`error` for an agent's
  error), then the resume point (`waitAnswer`). An agent's error then exits
  1 with its message (`waitError`, ADR 26-12-01-895 §3). The route is an observe, refused
  while the box is not running ([ADR 26-10-12-711](../docs/adr/26-10-12-711-using-a-failed-discobox-with-no-container-repairs-it-once.md)
  §1), so a refused call reads the box (`awaitTerminalBox`): `starting` or
  `repairing` is waited out by `waitForSandboxCtx` within `--for` (exit 124,
  and the state on stderr, when it passes) and the call made again; `error`
  ends with `sandboxFailureReason`; any other state not running is named,
  never started, with the pool restart that stopped it when one did. A
  refusal is read from either form it comes in — the
  agent's JSON, or a hop's plain text such as the pool's 404, which the
  transport returns as `plainStatusError` (`refusal`, which `capture` shares). On a running
  box two refusals are called again. One is the pool not reached
  ([ADR 26-12-02-200](../docs/adr/26-12-02-200-a-pool-restart-that-stops-boxes-is-recorded-and-each-box-says-why-it-stopped.md)
  §6): the server's 409 `sandbox pool is not reachable` (its words for a
  pool whose agent is not there to ask, said while the pool may still read
  ready), its 502 `the discobox's pool could not be reached`, or a
  502, 503 or 504 in a hop's plain text (`poolNotReached`); or, while the
  box reads running on a pool that reads not ready (`awaitTerminalBox`'s
  `poolDown`), any 409, 502, 503 or 504, which covers the server's 409 once
  the pool's heartbeat is stale. The agent's own JSON 502 or 503 from a
  ready pool is lasting and is never called again. It is said once on stderr and called again
  after 1 s, backing off to 5 s, until it answers, the box reads otherwise,
  or `--for` passes (exit 124), with no bound of its own: a broken pool
  host is restarted only after minutes. The other is a 409 on the primary
  terminal (`primaryTerminalNotUp`), each second for at most `terminalStartGrace` and
  within `--for`. The primary may be starting or may have been lost with an
  earlier boot, so both cases get the same grace. A restarted box still lists
  its last run's primary until it revives it in place. If `--for` passes within
  that grace, including with `--for 0s`, wait returns the refusal so a lost
  primary's 409 stays visible. Any other refusal stands. A failure is the server's
  `errorMessage`, or else the agent's report by the server's own rule
  (`sandboxcreate.ProvisionFailure`).

**The raw commands** (`internal/cli/sandbox_terminal_io.go`), one API call
each, under `admin terminal` beside `attach` and `logs` and taking the same
`DISCOBOX TERMINAL_ID`:

- `screen` prints the rendered screen as text, optionally with scrollback.
- `input` reads its arguments as tmux `send-keys` does — a named key is that
  key, anything else text, `--literal` all text.
- `wait` is one wait call, held at most 60s. It prints the reason (with the
  hook's event and ID) and, last, the resume point; it exits 124 on timeout.
  `input` prints a resume point too. A longer wait is a series of calls, each
  passing the last resume point as `--after`, so nothing between them is
  missed. `--after` is also where `--idle` counts from (ADR 26-11-04-204
  §4). Quiet can answer at once after that interval if the effective
  agent status is neither working nor blocked.

Hooks are listed by `admin audit hooks`.
## Audit Reads (`discobox admin audit`)

The audit commands read what a discobox left behind (ADR 0130), under `admin`
per ADR 0112. Each trail is read where it is kept, through the control plane:

| Command | Trail | Kept | Record ID | Cursor |
| --- | --- | --- | --- | --- |
| `http` | `list-http-audit`, `get-http-audit`, and the hand-wired recording route for `--body` | each pool | `http_<row>` | row id, per pool |
| `socks` | `list-socks-audit`; `get` reads one row through it by `id` | each pool | `socks_<row>` | row id, per pool |
| `dns` | `list-dns-audit`; `get` reads one row through it by `id` | each pool | `dns_<row>` | row id, per pool |
| `refresh` | `list-secret-refreshes`; `get` reads a request's events through it by `id` | control plane | `sreq_…` | time |
| `hooks` | `list-harness-hooks` | inside the discobox | `evt_…` | time |
| `execs` | `list-exec-events` | inside the discobox | `evt_…` | time |
| `list` | every trail but `dns` unless `--source` names it, merged by time, for one discobox | | each trail's own | each trail's own |
| `get` | whichever trail the ID names | | | |

`refresh` is the asks for a new value of a token and how each closed
(ADR 26-09-25-122 §6), two events per request — `asked`, then `answered` or
`dismissed` — so a follower reading forward by time sees the answer arrive
rather than a record that changed behind it; its key is the request ID and the
event. An answer's record is attested `client`, the answering client's account
of how the value was made; the ask and a dismissal are `control-plane`'s.
`--discobox` matches the discobox that most recently needed the value.
`http`'s `SECRETS` column names the secrets swapped into a request
(ADR 26-10-01-240). Its `REFUSED BY` column says what refused a request the
proxy never sent — the host policy, a credential's routes, the discobox API's
gate, or a credential the control plane could not resolve (`httpAuditRefuser`, read from the start of `blockedReason`) — and `list`'s
line for one says why. `hooks`,
`execs` and `ls` take the discobox as `[DISCOBOX]`, picked when it is left out,
and the filters on the project-wide trails as `--discobox`; a stopped discobox
answers 409 rather than being started to read (ADR 0130 §5). `ls -q` prints
the record IDs `get` takes. Something that could not be
read — a pool, or a whole trail in `list` — is named on stderr, never folded
into the table, since the answer is short by it; `-o json` carries it beside the
records.

- **An exec's caller is shown by ID, with the name the reader may look up**
  (`callerNames`, ADR 26-12-21-903 §3). `exec ls` and `audit execs` have a
  `CALLER` column, `ls` puts a known caller before the record, and `get` names
  the user a discobox acted for. The record holds no name, so a discobox, an
  SSH key, and a peer are each looked up in their listing. A lookup that fails
  leaves the ID and never fails the read. A table cuts a long caller, and
  `-o json` has all of it with no names.
- **`--caller` is applied by whoever answers, and the answer must say so**
  (`checkCallerFilter`). An agent or a server from before the filter ignores it
  and returns every caller's records. Its answer has no `callerFilter`, so the
  CLI refuses it. An empty `--caller` is refused too.
- **The merge is the CLI's.** `list` reads each trail through its own route and
  merges them by time for printing. Each read keeps its own authorization and
  scope, a trail that fails is named without failing the rest, and no server
  route has to know every trail's cursors.
- **Every trail keeps its own position** (`auditPosition`, one per source). The
  trails are stamped by three different machines — the pool proxy, the
  control plane, the sandbox agent — so a shared position would read every
  trail from the clock of whichever is ahead: a pool a few minutes fast would
  leave the refresh trail permanently unread, silently. A trail's cursor, its
  lookback and its newest record are its own, and the merge only decides the
  order records print in.
- **A read back pages by time** (`readAuditBack`). An endpoint answers at most
  1000 records, so a one-off read or a backlog with a larger `--limit` reads
  each trail a page at a time, each up to the oldest record of the page before
  with an inclusive `until` sent to the nanosecond. The records sharing that
  instant are read again and recognized by key; a full page that adds nothing
  (more records share one instant than a page holds) ends the trail rather
  than looping. A page holding a record newer than its `until` came from a
  peer that predates it and answered its newest page again; that page is
  dropped and the trail ends, since on a trail still being written each such
  page adds a few records newer than everything read and the read would
  neither stop nor stay in order. The control plane names a pool that did
  this as unavailable rather than merging it. Every trail is read for the
  whole `--limit`, since the newest records across trails can all be one
  trail's. `-o json` reads the same way (`readAuditAll`), and a pool or trail
  every page reports as unreadable is reported once.
- **A merged batch is never cut.** Each trail is bounded by a page on its
  own, and a record dropped from a merged batch would already have moved its
  trail's position — lost, with nothing to say so. Where a cut is real, in the
  backlog and in a one-off read, it is made by taking heads from each page
  rather than by sorting everything and slicing, so what survives is a prefix
  of every page and no cursor is ever set past a dropped record. The server's
  merge across pools does the same thing for the same reason
  (`mergeAuditPages`).
- **`list` prints time, source, ID and the record.** Not the discobox, because
  every record in the listing is that one discobox's, and not the pool, because
  a discobox runs on one. `SOURCE` is also what says how much a record is worth
  (ADR 0130 §2): `http` and `socks` are the proxy's own observation, `hooks` and `execs` are
  the discobox's account of itself, and a `refresh` record reads `answered` with how the client says it made the value.
  The attestor stays a field in `-o json`.
- **`get DISCOBOX RECORD_ID` routes on the ID.** `http_…` is read from
  the pool the discobox runs on — resolved from the discobox, since a record ID
  is only unique on one pool, with `--pool` for a discobox that is gone — and
  shows the fields no listing carries. `sreq_…` is a refresh request's
  events. `evt_…` is a hook or an exec event, and since the sandbox
  agent numbers both from one sequence, both trails are asked; an ID is in at
  most one. A read that fails for a reason of its own (a stopped discobox
  answers 409) is reported as that, not as "no such record". Recorded bodies
  are not printed here — they are unbounded bytes — but the record says which
  exist, and a line on stderr says how to read them.
- **`--follow` reads forward from a cursor** (`readAudit`). It prints the last
  `--limit` oldest first, then reads forward, printing only what it has not
  printed. The pool trails are read by row id per pool, which is the write order;
  the other three number their records at random, so each is read by time from
  its own `auditWriterLookback` behind its own newest record. That lookback is
  not caution — a single writer committing as it records can still interleave
  two commits — and the pool trail needs none of it because its cursor is
  exact. A cursor is only taken where one can be established safely: from a
  page read in write order, or from a poll whose paging reached the end of its
  window, taking the highest ID the whole poll saw. Per page it would be wrong
  — a poll pages through its window, and the last page is only a sub-window, so
  a record an earlier page held with a higher ID would be handed back as new. A full page is read past at once, from its
  last record; a full page that nothing can get past (more records than a page
  holds share one instant) waits instead of spinning. Every poll asks for full
  pages (`auditFollowPageSize`), and `--limit` sizes only the first records
  printed. The API gives times in whole seconds, so records share a second
  often, and a page as small as `--limit` could be one that nothing gets past.
  For the same reason the first read takes at least a full page and prints the
  last `--limit` of it: a poll reads again from the second those records began
  in, and would print as new any record of that second it had not read.
- **Nothing is read from before the tail began.** A trail is anchored on its own
  newest backlog record and floored at its own oldest — everything it answered
  is admitted, printed or cut, so a trail the cut left out still has a position
  on its own machine's clock. Without the floor the first poll reads a whole
  lookback back from the newest record, and on a busy trail prints everything
  in it older than the backlog as new. A trail that answered with nothing takes
  the backlog's oldest printed record as its floor instead, because it has no
  time of its own to start from; a trail with no bound
  at all is read as "the oldest page of records I hold", and one busy pool can
  fill the whole backlog, so that is ordinary rather than exotic. The floor is
  deliberately not shared any wider than that: one time for every trail is a
  foreign clock to all but one of them, which is the thing the per-trail
  positions exist to avoid.
- **Records under a cursor are recognized by their row id, not by a key.** The
  key set (`auditRememberedKeys`) is what the time-read trails dedupe against,
  and those are the quiet ones; the busy trail costs nothing to remember
  because its cursor is exact.
- **A followed batch is paced** (`pace`). A poll that returns eight records
  prints them spread across the poll interval rather than as a block, so the
  output reads like the trail arriving. Never when catching up, since a full
  page means the reader is behind, and never when stdout is not a terminal or
  the output is JSON: a pipe gets every record the moment it is read. Pacing
  spends the interval rather than adding to it, so the poll cadence is
  unchanged. Paced printing is also why a followed table has declared column
  widths (`auditTable`): records print one at a time, and a tabwriter aligns
  only within one flush.
- **Text written inside a discobox is escaped before it reaches a terminal.**
  Every string field a row prints passes through `terminalSafe` (or
  `terminalSafeMultiline` for the prompt block), which prints every control and
  invisible format character (ESC, BEL, C1 controls, bidirectional overrides)
  as its Go escape; printed raw, an escape sequence could move the cursor and
  overwrite the row that said `deny`. `displayArgv` Go-quotes any argv element
  holding whitespace, a quote or a non-printing rune. `-o json` goes through
  `writeTerminalSafeJSON`, which writes the same runes as `\u` escapes, so JSON
  stays exact; a follow writes one such object per line. `http --body` writes a
  recording's bytes unchanged when stdout is not a terminal, so a redirect keeps
  it, and escaped (`copyTerminalSafe`) when it is.

A DISCOBOX or `--discobox` that is a full generated ID is taken as it stands
when nothing lists it — with one server without a lookup, with several on the
primary once none lists it — so a purged discobox's trail stays readable; a short ID resolves against the live
list, which a purged discobox is no longer in.

## SSH Keys and Config (ADR 0024)

`discobox admin ssh-key` and `discobox admin ssh-config` are the CLI-side counterpart
to the SSH control-plane ingress (`server/internal/sshd/DESIGN.md`); they
are advanced/low-level configuration in the same sense as `admin provider` or
`admin pool`, so they live under `discobox admin` rather than at the root command
level or layering on the attach transports above.

- `discobox admin ssh-key add` with an explicit file (or `-` for stdin) argument
  enrolls that key directly. With no argument it lists public keys from a
  running `SSH_AUTH_SOCK` agent (falling back to `~/.ssh/*.pub`) and reuses
  the shared picker (`internal/cli/picker.go`) for the "which key" choice
  when there is more than one candidate — the same picker `discobox exec`'s
  sandbox selection, `run`'s source picker and its directory-copy question use.
  This step is
  enrollment convenience only: listing an agent's public keys proves nothing
  about possession of the private half, and the actual authorization is the
  authenticated `CreateSSHKey` API call that follows, never agent presence
  itself (ADR 0024 §6).
- `discobox admin ssh-config` emits one `ssh_config(5)` `Host` stanza per sandbox in
  the current project plus a `known_hosts` line. The stanzas name **no address**
  (ADR 0057): they carry a `ProxyCommand` that runs this executable as `discobox
  --server <endpoint> admin ssh-proxy`, which splices its own stdio onto `GET
  /ssh/connect` — the same ProxyCommand `discobox tools ssh` and `cp` pass on
  the command line. There is no other way in: the
  server binds no SSH port. Everything built on `ssh` rather than on our client
  — Remote-SSH, `scp`, `git` — reaches a sandbox wherever this CLI reaches the
  API, and nothing has to be configured, published, or firewalled for it.
- The `ProxyCommand` records the absolute path from `os.Executable()` and the
  `--server` value, both shell-quoted: ssh runs it through a shell, with
  whatever environment its caller had — and that caller is often a GUI editor
  whose PATH and environment are not the shell's. The quoting is `/bin/sh`'s
  everywhere but Windows, where OpenSSH hands the line to `%COMSPEC%` — and it
  is the *target's* shell that decides, not `runtime.GOOS`, because a config
  written from WSL for Windows is read by a shell this process does not have.
- Every value ssh expands tokens in — `ProxyCommand`, `IdentityFile`,
  `UserKnownHostsFile`, `Include` — is written with its percent signs doubled
  (`escapeSSHPercent`), and read back unescaped. An unknown key there is not
  ignored: ssh fails the expansion and the connection with it, naming neither
  the keyword nor the line. An iroh endpoint carrying direct addresses spells
  them `?addr=192.0.2.7%3A11204`, so a config written against a remote server
  is exactly the case that contains one. `HostKeyAlias` is not expanded and is
  written as-is.
- `sshTarget` (`internal/cli/ssh_target.go`) is the OpenSSH installation an
  emitted config is written for: the state directory holding its files, the
  `ssh_config` that gains the `Include`, how a path inside it is spelled, and
  the `ProxyCommand` that reaches this CLI from it. Every managed path carries
  both spellings — the one this process opens and the one the reading ssh uses
  — because on WSL they are different files to look at and the same file in
  fact. `admin ssh-config` always writes for this machine's own ssh.
- The host key is verified under `HostKeyAlias`, one name per server/project
  (`<project-id>-<endpoint-hash>.discobox.internal`), which is also the `known_hosts` host
  field. A stanza with no address gives ssh nothing to derive a name from. The
  project ID is resolved for printing as well as writing; the alias combines it
  with the endpoint hash so independent servers never share a trust entry. (`knownHostsHost`'s bracketed `[host]:port` form survives for
  `tools ssh`'s temporary known_hosts, which really is per port.)
- `GET /ssh` carries the host key and nothing else — `sshHostKey` is the one
  reader — because there is no address to discover and nothing to enable.
- It also generates and enrolls the key it points at, so the emitted config
  works on its own: an ed25519 key under the CLI state directory
  (`<state>/ssh/id_ed25519`, private to this user), enrolled in the project when the project
  does not already list its fingerprint. Enrollment keys on the fingerprint,
  not on having just generated the key, so repeat runs and second projects do
  not pile up duplicates. The private key is written in OpenSSH's own format,
  not the PKCS#8 PEM the server uses for its host key, because this file is
  read by the `ssh` binary rather than by `x/crypto/ssh`.
- Each stanza carries five `Host` patterns, all from the sandbox ID: the ID
  and its hyphenated spelling (`sbx-…`, the discobox's own hostname, via
  `id.Hostname`), each bare and suffixed with `.discobox.internal`, plus the server/project-qualified
  tool alias. The bare
  ID remains a manual shortcut. Tools receive a qualified alias combining the
  box ID, resolved project ID and a hash of the server endpoint, so the first
  matching SSH block cannot route a cross-server selection elsewhere.
- **The sandbox's name is never a pattern.** A generated name is neither
  stable nor unique the way an ID is — a renamed discobox, a name that spells
  another's ID, two servers' discoboxes of one name — and ssh applies the
  *first* matching block, so a name would silently reach the wrong one. Bare aliases can collide across servers; qualified tool aliases cannot. No stanza is dropped. `User` carries the ID too, which is what `ResolveUsername` routes
  on. A write rewrites its own project's file wholesale, and re-keys every
  other project's managed file under the same target by the `User` each
  stanza carries (`rekeyManagedSSHConfigs`), since that project may never be
  written again: after any one write, no name an older CLI keyed a stanza by
  is left in any of them.
- `--write` writes the stanzas and the server's host key to two files under the
  CLI state directory, beside the generated key. An install's
  `ssh/include-preference` records permission to edit the user's SSH config.
  On the first interactive sync, the CLI asks with Yes selected. A sync without
  a terminal leaves the preference unset and prints the opt-in command. Generated
  files are refreshed regardless. With permission, the sync adds an `Include`
  of each project's file (two lines on Windows, below) to `~/.ssh/config` and normalizes the `Include` lines it owns
  (`normalizeManagedIncludes`, recognizing the
  `.../discobox/cli/ssh/<project>/config` shape it writes and nothing else
  does, a glob of that shape excepted — that is the user's own line): a stale one is removed, and the ones an older version wrote with an
  unescaped percent sign are rewritten rather than dropped, since the file they
  name is still the right one and the line may belong to a project this run
  cannot re-add. **A Windows target's `ssh_config` is read by two OpenSSH
  builds** — Windows' own and Git for Windows' MSYS build, which `git fetch`
  from a box's `ssh://` remote runs and which reads an Include path not
  starting with `/` or `~` as relative to `~/.ssh`. So a file under the
  profile is included twice (`includeSpellings`): by its drive path, the line
  Windows OpenSSH has always followed, and as `~/…`, which both builds expand
  into the user's home. The drive-path line stays because Windows OpenSSH
  expands `~` through `HOME` but reads its config from the profile. The MSYS
  drive spelling `/c/…` is never written: Windows OpenSSH reads it from the
  current drive's root, `C:\c\…`, which any local user can create. A file
  outside the profile keeps its one line, which Git for Windows' ssh cannot
  follow. Both lines are recognized as naming one file (`includeFile`); a line
  this target owns (`ownsInclude`) missing its second spelling, or naming its
  file more than once, is rewritten in place as the pair, while another
  install's line keeps its own spelling for its owner to complete. A CLI from
  before the `~/` line judges it by its stale rule, finds no file by that
  literal path, and drops it; two installs of different versions sharing one
  Windows `ssh_config` take it out and put it back by turns until both are
  upgraded, and the drive-path line, which Windows OpenSSH reads, stays
  throughout. Stale is narrow (`staleManagedInclude`): a line outside the
  current state directory whose file is gone — the rule `admin uninstall`
  follows. A line whose file is still there may be another install's (a dev
  build beside the release, each with its own `XDG_STATE_HOME`, sharing one
  `~/.ssh/config`), and where it sits cannot tell it from an older state
  directory of this one, so it stays; so do other projects' lines under the
  current state directory, since one per project is
  the design, and the user's own `Include`s are never touched. Both files are scoped to the resolved project and server endpoint —
  `<state>/ssh/<project-id>-<endpoint-hash>/{config,known_hosts}`, one `Include` of each — because a run only knows
  about the project it was given: a shared file would drop every other
  project's stanzas on each write, and two projects can live on different
  servers with different addresses and host keys. The ID is resolved first, so
  the same project reached as `default` and by ID does not end up owning two
  files. A WSL distribution scopes its copy of the project files and SSH key
  in Windows state by distribution so neither a native CLI nor another
  distribution can overwrite those copies. Older project-only generated files are retained; matching-route stanzas
  are retired with a migration note, while other routes remain untouched. Nothing else in `~/.ssh` is edited, and the one file
  added there is the lock that edit is made under (below): this command owns those
  two files and rewrites them wholesale, so it never has to parse or merge into
  a config the user maintains by hand. The `Include` goes at the *top*, because
  ssh takes the first value obtained for each keyword and an `Include` placed
  after an existing `Host *` block would lose every setting that block sets. It
  is idempotent — re-running after creating a sandbox refreshes the stanzas and
  leaves one `Include` of the file. `admin ssh-config enable` saves consent and refreshes Includes from the
  configured servers.
  `admin ssh-config disable` removes the install's Includes and keeps them disabled.
  Include removal preserves all remaining SSH config bytes.
- **Two locks, by who shares what.** The managed files are one install's own
  and are written under `config.lock` in its state directory
  (`sshConfigLockName`), around the write and the re-key of every other
  project's file. `~/.ssh/config` is shared by every install on the machine —
  a development build beside the release, each with its own state directory —
  so each edit of it (`ensureUserConfigInclude`, the uninstall's removal) is a
  read, a prepend or cut, and a rename under `.discobox-ssh-config.lock` beside
  that file (`lockUserConfig`); a lock in either state directory would let two
  installs each rename over the other and lose one's `Include`. The second is
  taken inside the first, never the other way round. A filesystem that will
  not give the lock costs only the race it closes, so any failure but another
  holder lets the edit go ahead unlocked. For WSL's Windows target the lock
  file sits on the drive mount, where a `flock` from the distribution
  serializes the distribution's own CLIs but is not known to exclude a native
  Windows CLI's `LockFileEx`: that pairing still races, and a lost `Include`
  comes back on its install's next write.
- A project with no sandboxes writes an *empty* config rather than skipping the
  write: these files mirror the server, so a project whose last sandbox is gone
  must stop offering stanzas for it. The `Include` and the `known_hosts` line
  stay — the host key belongs to the server, not to any sandbox — so the next
  populated run needs no further edit to `~/.ssh/config` and no second trip to
  re-pin the same server.
- A successful prompt sandbox create refreshes these files after its source has
  been delivered, from both `discobox run` and the console. This is the same
  operation as `admin ssh-config --write`, including key enrollment and WSL's
  two targets. With the Includes enabled, a newly created sandbox is available
  to OpenSSH clients after the sync.
- **WSL** is the one place where the ssh that connects is not on the same side
  of the machine as the CLI (ADR 0074). A Windows VS Code or Zed runs Windows
  `ssh.exe`, which reads `%USERPROFILE%\.ssh\config`, opens files by their
  drive path, and cannot execute a Linux binary. Such a machine has *two* ssh
  installations, so `machineSSHTargets` answers with both and every command that
  writes writes both — `admin ssh-config --write` as much as a host tool,
  since which side a tool drives is not something a writer can know
  (ADR 0078 §3). The stanzas are built once and rendered per target: what
  differs is how a path is spelled and what the `ProxyCommand` runs, not which
  sandboxes exist or which key authenticates. Printed output stays this side
  only — it is for pasting in by hand. The Windows side's own files are stanzas
  under
  `%LOCALAPPDATA%\discobox\cli\ssh\<scope>\`, an optional `Include` in
  the Windows user's `~/.ssh/config`, a `ProxyCommand` of `wsl.exe -d <distro> -e sh -c
  "exec '<linux discobox>' --server '…' admin ssh-proxy"`, and a copy of the
  enrolled private key beside them, refreshed on every run. Everything on that
  side runs through interop, a Windows profile and a Windows ACL, and any of it
  failing is a warning rather than an error: the Windows target carries
  `optional`, a failure to resolve, build or write it is reported through the
  note sink and that target is dropped, and this side's config is still written
  and still correct (ADR 0102 §3). *This* machine's own ssh is the other case
  and `machineSSHTargets` keeps the two apart: it returns a `machineTargets`
  beside an error that means only "there is no ssh here to write for", and
  `all` is empty only when that error is set. So a caller cannot mistake the
  second failure for the first and carry on with nothing to write — and one
  that reports the error and carries on anyway panics where it indexes and
  writes nothing where it does not, rather than writing a config to paths made
  of empty strings. A create that has already made a discobox does not fail over
  the other installation's config. An editor command launching a Windows editor
  clears the flag, because that editor connects with Windows OpenSSH and a
  window opening on a config that was never written is worse than the error.
  Windows is asked where its
  own folders are (`cmd.exe /c echo %LOCALAPPDATA%`, `wslpath -u`) rather than
  assumed — and `cmd.exe` itself is taken from PATH, or, in a distribution
  configured not to inherit the Windows one, translated from the Windows path it
  is always installed at. Whether the editor is a Windows program comes from `wslpath -w`
  rather than a `/mnt` prefix — the mount root is configurable, and a path
  inside the distribution answers as a `\\wsl.localhost` UNC share. What the
  boundary costs is in `internal/cli/wsl.go`, on the questions
  `internal/wsl` asks Windows; each write names the file it
  wrote, so which side is which is visible without knowing the layout.
- Two things about that boundary are counter-intuitive, and neither failure
  names itself. **Quoting** (ADR 0078): `wsl.exe` does not strip the double
  quotes `cmd.exe` leaves in place, so a word it reads itself carries none, and
  the command goes to `sh -c` as one double-quoted argument with POSIX quoting
  inside. Quoting each word the Windows way gets the Linux side an `execvp` of a
  program named `"…"`, and ssh a UTF-16 error message where the banner belongs
  — which it reports as "banner line contains invalid characters".
  **The ACL of every file written for that side**: set with `icacls` and read
  back, never inherited. A file written from WSL onto a drive mount carries an
  explicit `S-1-5-32` ACE, one created from Windows inherits whatever the
  profile grants below it, and `os.WriteFile` over an existing file keeps the
  old DACL. What is granted instead is what `privatefs.Restrict` grants natively and
  what Windows OpenSSH reads a file under — the user, SYSTEM and Administrators
  — the well-known two by SID, since their names are localized (ADR 0102 §1).
  `sshTarget.restrict` is the seam: the mode or the ACL this process can set
  itself on this side, `windowsTools.restrictFile` across the boundary.
  Every file, not only the mirrored key. ssh checks the `ssh_config` it opens
  and every file that config `Include`s by the rule it checks a key by, and
  refuses the *whole* config over any one of them — so a managed config left
  under what the drive mount gave it fails every host in the Windows user's
  `ssh_config`, this CLI's stanzas and the user's own hosts alike. That user
  config is narrowed as the temporary file it is written through, so what the
  rename lands is already readable; on a run with no edit to make to it, it is
  narrowed where it stands, because the `Include` in it is ours and a file an
  earlier CLI left inheriting stays refused until something repairs it — that
  one is best-effort and reported through the note sink, since it is a repair of
  a file that may well need none and no reason to end a run that has already
  made a discobox. The
  read-back counts: three ACEs with the user's among them is that grant and
  nothing else, and a fourth is an explicit entry that survived
  `/inheritance:r`, which is what reading back exists to catch — reported by
  principal, not removed, since `/grant:r` replaces only the grants of the three
  it names. The owner is left alone here, unlike `privatefs.Restrict`: a drive mount
  hands out one ssh accepts already, and taking ownership from this side needs a
  right over the file the user may not hold. A file this cannot vouch for is
  removed again — the mirrored key, and the managed config with its known_hosts
  — because the failure is only a warning and the caller carries on: what would
  be left is a key under permissions nothing confirmed, or an `Include`d config
  ssh refuses, which fails every host in the Windows user's `ssh_config` where
  an `Include` naming nothing is passed over without a word.
  What the boundary is asked for it is asked once: `windowsSSHTarget` resolves
  the icacls path and `%USERNAME%` with the folders that come from the same two
  programs and carries them on the target (`windowsTools`), because a run
  narrows four files and a Windows spawn under interop is not free.
- Paths are spelled for ssh's config parser, not printed: `sshConfigPath`
  quotes what contains a space and escapes what contains a percent sign, and
  `sshConfigFields` reads them back so a re-run recognizes its own line. It
  covers `IdentityFile`, `UserKnownHostsFile` and the `Include` line, and the
  `-o UserKnownHostsFile=` `tools ssh` and `cp` pass too — ssh reads a `-o` argument as a config
  line, so a value there is split on whitespace and expanded exactly as one in
  a file is. A Windows profile under a name with a space in it is ordinary, and
  unquoted ssh takes the first word as the whole filename. The `-i` beside it
  is neither split nor expanded, and is passed as it is.
- Only the written form carries `UserKnownHostsFile`, pointing at the
  known_hosts it just wrote. Pinning the host key there keeps
  `StrictHostKeyChecking` meaningful without editing the file that records the
  user's trust in every other host they use; printed output cannot name a file
  the run never wrote, so it keeps emitting the line as a comment instead.
- **This work says what it did through a `noteFunc`, never onto a stream.** It
  generates keys, enrolls them, and rewrites two files per ssh installation, and
  every one of those is worth a line — but who is listening differs by caller
  and none of it may pick a screen for itself. `admin ssh-config`, a host tool
  run from `discobox tools`, `tools ssh` and `cp` pass `printedNotes(stderr)`;
  `discobox run` passes its status line, so the lines are gone before the attach; the console
  passes its busy line, so nothing reaches the terminal it has drawn a window
  on. Everything below `writeProjectSSHConfig` therefore takes a `context.Context`
  and a sink rather than the `*cobra.Command`, which is what makes writing to
  the wrong screen impossible rather than merely discouraged.

## Signals and Job Control

Keystrokes reach the remote job, never this process. Two mechanisms, chosen by
whether the attach has a PTY — not by which command is running:

- **Raw mode (any TTY attach: `run`, `admin terminal attach`,
  `exec`/`admin exec create` with a PTY).** `MakeRaw` turns off ISIG, so Ctrl-C,
  Ctrl-Z, and Ctrl-\ are never signals here — they travel as the bytes 0x03,
  0x1a, 0x1c and the *remote* line discipline signals the remote foreground job.
  Nothing to forward, and the local CLI is never the target.
- **No PTY (`discobox exec` into a pipe or redirect).** The local terminal is still
  cooked, so those keys raise real signals here. `proxySignals` catches them and
  `forwardSignals` sends each as a Signal frame instead of acting on it.

A forwarded signal that ends a program reaches the terminal's foreground job,
not merely the process the exec started: a primary terminal is a login shell
that runs the harness as a job of its own, and the sandbox-agent signals the
PTY's foreground process group as a local terminal would
(`procio.ForegroundGroup`). So `timeout`'s SIGTERM to an attach ends the
harness, not the attach: the terminal carries on as the shell, as a local one
does, and the attach with it until it detaches or its stdin ends. A script that
must not outlive its timeout closes stdin or passes `timeout -k`.

SIGHUP is the exception for a session that outlives its attach: a terminal
attach (`attachSandboxTerminal`: `attach --raw`, `run --raw`, `admin terminal
attach`, `admin terminal create --attach`) set `client.Options.DetachOnHangup`,
so a hangup ends the attach as a detach (`client.ErrHungUp`, which they exit 0
on) and sends the remote nothing. The hangup is the attach's own terminal
closing or restarting, not a signal for the program it was showing, so the next
attach finds that program still running. A pool console's terminal sets it
too, though the hangup ends its shell, as a detach does. `discobox exec` and a
pool console command keep forwarding it, as ssh does: the remote process is the session and
ends with it.

The attach commands (`attach`, `admin terminal attach`, `admin terminal create
--attach`) also detach when stdin ends (`execAttachOptions.detachAtInputEnd`), so
a script's `attach --raw < <(sleep N)` ends when its input does; `run` does not,
because its stdin may have been the prompt (`run . -`) and the harness's work on
it is what is left to watch.

Ctrl-Z is handled, not merely forwarded: `Session.suspend` stops the remote job, hands
the terminal back in its pre-attach mode, stops this process, and on resume
takes the terminal back, sends CONT, and re-sends the window size (which may
have changed while stopped). Forwarding alone would leave the user attached to a
stopped job with no way to resume it; stopping alone would leave the remote
running unattended.

`OSConsole.Suspend` stops with **SIGSTOP**, not by resetting SIGTSTP's
disposition and re-raising it. A Go process that has notified SIGTSTP keeps a handler installed,
and the re-raised signal comes back to the handler instead of stopping — once
per suspend under job control, and in a livelock without it. SIGSTOP cannot be
caught and is never discarded for an orphaned process group. Only this process
is stopped, not the group, so a script that shares its process group is not
taken down with it.

Exit status follows the shell convention: a signal-killed command exits 128+N
(130 for Ctrl-C), decided by the sandbox-agent — see its `DESIGN.md` for why a
suspend request maps to SIGSTOP there too.

## Origin and Source Delivery

Every create carries an **origin**: this client's host identity, and nothing
about a directory. Where a discobox belongs on its client is its **origin key**
([ADR 0111](../docs/adr/0111-the-origin-is-the-client-and-its-key-names-where-the-source-came-from.md)):
the host and where the primary source came from — a local source's repository
root, or a remote URL in the form the request carries it — or the host alone for
a discobox with no source. The server derives it at create.

`discobox ls` lists every discobox in the project, on every server
([ADR 26-10-10-954](../docs/adr/26-10-10-954-ls-lists-every-discobox-and-narrows-by-on-source-and-tag.md),
`sandboxFilter`), and narrows by `--on` a server, `--source` the SOURCE column's
text matched exactly, and `--tag` a tag selector, repeated. `--source` is
matched here against what the column prints (`sandboxSource`), so it reads the
same on every machine and takes no origin key. The directory `ls` runs in is
not a filter there either. The archived discoboxes are left out by the
console's own test (displayed `archived` or `archiving`, `toTUIState`), as the
console leaves them out until `A`, so a failed archive, displayed `error`,
stays listed; `--archived` lists them too, in every output
([ADR 26-12-01-697](../docs/adr/26-12-01-697-ls-leaves-out-archived-discoboxes-unless-asked.md)).
That is `ls`'s alone: the shared listing (`listProjectSandboxes`) keeps them.

The JSON of `discobox ls` and `discobox admin box ls` has a reference in place
of each discobox's pool (`id` and `name`) and harness config (`id`, `slug`, and
`name`), as `discobox events` has (`sandboxListRow`). It has
`runtime.agentSummary` in place of the agent report, `runtime.agentStatus`,
`runtime.upgrade` has only `available`, and `usage` has no counts by model.
`--full` prints all of them whole. It asks the server for the listing without
`compact`, and it is an error without `-o json`. An older server sends the agent
report as the agent posted it, so `listSandboxes` reduces that report to what a
server keeps now (`agentreport.Reduce`).

The commands that take a discobox by name or offer a pick — the pickers
behind `attach`, `push`, `proxy` and `tools`, `exec`, `cp`, and `rm`,
`start`/`stop`/`restart`, `tag`, `rename` — list with no filter: the runtime
ones less the archived, the lifecycle and meta ones with them. Which servers
they ask is 0116 §4's and unchanged: the pickers, `exec`, `cp` and `tools`
every server; `rm`, the lifecycle commands, `tag` and `rename` the primary. The
origin key narrows nothing in the CLI. In the console it is the folder of a
discobox whose source is on no GitHub repository; one that is on GitHub sits in
that repository's folder instead (`tui/folder.go`,
[ADR 26-10-14-585](../docs/adr/26-10-14-585-a-console-folder-is-a-github-repository-and-servers-are-not-sections.md)). `push` finds the checkout a discobox came from by its
`Origin.HostId` and the source's `LocalDirectory`, not by the key.

Host identity comes from `internal/hostid` in the root module. The server does
not compare it with anything of its own: it files a discobox under its client,
and names the pool cache of a source that has no remote.

After create, `sandboxcreate.DeliverSource` is called unconditionally and is a
no-op unless the server recorded a source a client delivers. Every source
created now is `delivery: cache`: delivered into its pool's cache of its remote
([ADR 26-10-10-545](../docs/adr/26-10-10-545-git-reaches-a-pool-only-from-a-client-and-is-cached-there-per-remote.md)).
For each one the client:

1. **Pins.** It names every ref of the delivery and the object each points at
   — the source's branch at the commit the server recorded at create, the
   workspace snapshot ref when that workspace is dirty, and the remote's
   branches and tags — and the pool creates those its cache already holds.
   When that is all of them, nothing is transferred.
2. **Pushes the rest**, in one `git push --atomic`. A local checkout already
   holds the objects. A remote URL is fetched into this client's own bare cache
   of that remote (`<user cache dir>/discobox/client/git`) — first what the
   pool has, then the remote — and pushed from there.

It then reports the delivery complete, and records each local source's commit
under `refs/discobox/origin/<sandbox>/<slug>/<branch>` as the lease a later
`discobox push` holds.

A cache delivery does not wait for the sandbox: it starts when the create
returns and runs while the image is pulled, waiting only for a pool that is not
up yet. Sources are delivered together. A discobox created before pools cached
Git can hold a `delivery: push` source, whose repository is made with the
sandbox; that one still waits for `awaiting_source` before it is pushed.

The pool also tries each remote anonymously over HTTPS while creating the
sandbox (ADR 26-10-23-948). A client already holding the commit pushes at once.
Otherwise it waits for the recorded result: a delivered source needs nothing;
a failed pull falls back to the client fetch and push. For `needs_credential`,
`DeliveryOptions` carries the resolved typed `ask`/`lend`/`local` client policy
(ADR 26-11-04-253). `--git-credentials` overrides machine-wide
`git.credentials` in `client.yaml`, whose default is `ask`; the deprecated
`run --lend-git-credentials` input maps true to `lend` and false to `ask`,
and conflicts with the new flag. The invocation context carries the resolved
policy through run, attach, start, push and console (including configure and
one-command windows). Explicit overrides stay fixed until exit; console
delivering operations reread saved defaults, so revoking saved lend is effective.
`admin box create` does not consume it. A console's command preview includes
the effective policy, including an explicit ask override.

At `needs_credential`, ask requires a question callback; without one it fails
with the configuration path and an attach retry command before invoking any
helper. Local fetches here; lend runs `git credential fill` and the synchronous
pool request, approves on success and rejects on authentication failure. Retries
are finite; an unavailable helper or unfinished pool pull reports its fallback
to local fetch. Interactive questions and Git prompting are serialized across
sources. Both frontends explain the highlighted choice before confirmation;
cancel aborts, and console hover previews without confirming. Sandbox clients
fetch and push for ask/local and reject lend. The server still refuses lending
from a sandbox principal.

A source with `bindings` in its delivery record is bound: the pool pulled
it with one of the box's git route bindings, or did not because two
qualified (ADR 26-12-21-520 §4). A bound source that did not deliver gets no
lend and no local fetch, whatever the policy. The client reports it with the
binding, the remote's answer and, from the pool's `answer`, what to check
(`sourcecache.Delivery.BoundFailure`), as a
`sandboxcreate.BoundSourceError`. The retry command the client prints after
that error is a plain `attach`, with no `--git-credentials`, since this
machine's credential is never used for the source. A
client already holding the commit still pushes it. A delivery after the
create (attach, start, push) sets `DeliveryOptions.AskAgain`. For a bound
source, and for one that needed a credential, it asks the `pull` route once
more with no credential before it lends or fetches, since a person may have
fixed or given a binding. The server answers a bound pull that failed with
`424`, which the client reports. It never falls back to a local fetch for
that answer, including when it answers a lend. A `401` sends the source to
the policy, and a `409` to a fetch here, as for any unbound source. A bound
refresh that answers `missing_branch` gets the ordinary missing-branch error,
which names the branch: the binding worked. A lent credential is approved to
the credential helper only when the answer has no bindings, since with
bindings the pool fetched with a binding and never tried the credential.

Noninteractive invocations carry a shared execution policy through ref resolution,
credential fill and local transfers. `sandboxgit.Command` suppresses terminal,
askpass and GCM questions and runs SSH in batch mode with strict host-key checking;
its cancellation kills the Git process tree. Interactive IDE helpers remain intact.
Lending sends credentials through the control plane and pool for the request;
it does not narrow or revoke the original credential, and the client's helper
may save it locally. Server/pool resource intent, cache configuration and stores
do not save the lent credential.
Source completion is per slug; the server starts only after all sources arrive.

A local source is delivered out of the `sandboxcreate.LocalSources` create
returned. Non-Git sources are retained in the private pending-sources store
before create; `Close` releases resources without discarding recovery data.
Only confirmed aggregate delivery permits deletion. See "A Directory That Is
Not a Repository" below and ADR 26-11-05-928.

The delivery goes through the control plane's Git proxy, never directly to the
pool, which sits on a network the client cannot reach.
`internal/sandboxgit` owns that addressing for every direction it runs in — the
repository URLs (worktree, origin, pin, and the cache's record of a remote),
the bearer token as a config override rather than in the URL, and the
client-side ref names.

`CreatePromptSandbox` and `DeliverSource` both take a `sandboxcreate.Report` and
call it as they enter each step. These steps are this process's own work, so
nothing else can say which one is underway; the words live in `sandboxcreate`
so `discobox run` and the console cannot describe the same stage differently,
while where the line is drawn and when it is cleared stays each frontend's.

See [ADR 0001](../docs/adr/0001-sandbox-origin-and-remote-source-push.md),
[ADR 26-10-10-545](../docs/adr/26-10-10-545-git-reaches-a-pool-only-from-a-client-and-is-cached-there-per-remote.md) and
[`internal/sandboxcreate`](internal/sandboxcreate/DESIGN.md).

## Pulling a Discobox's Commits (`discobox pull`)

`discobox pull` (`internal/cli/pull.go`) is git pull with a discobox where git
takes the repository ([ADR 26-12-02-789](../docs/adr/26-12-02-789-pull-fetches-a-boxs-branch-and-git-pull-merges-it-on-the-host.md)).
git pull's options pass through untouched; DISCOBOX is the first word that is
not an option (`parsePullArgs`, with a table of git pull's value-taking options
as `splitSSHArgs` has for ssh), and the words after it are branches in the box.
`--source` is the command's own; a root flag written after `pull` is refused,
since the root reads its flags only before the command.

- **Two git steps.** `pullFromBox` finds the box's checked-out branch
  (`ls-remote --symref`) and fetches each branch into
  `refs/remotes/discobox-<ID>/<branch>` (no tags, no submodules); then
  `git pull <options> . <those refs>` merges or rebases them. Merge, rebase,
  conflicts and exit status are git's; those refs are the only record.
- **The box's ssh reaches the box's URL alone.** The URL is
  `tools.Remote.GitURL`, the user is `-l <ID>`, and `GIT_SSH_COMMAND` is built
  from the `startSSHClientSession` options (the CLI as ProxyCommand, the
  enrolled key, a pinned host key, `-F none`) and set on the box-facing
  processes only. The merge runs in the user's own environment, so submodules,
  LFS and every other remote reach their hosts as always. Nothing is written
  to ssh_config and no remote is added; the first pull enrolls a key, as
  `tools ssh` does.
- **What the box wrote is box text.** The box-facing steps' output goes
  through `terminalSafeWriter` (keeping `\r`; the fetch asks for `--progress`
  when stderr is a terminal, since its stderr is a pipe), and they run with no
  hooks, since their environment carries the token the ProxyCommand needs.
  The merge prints what it merges as it is, so before it starts
  `checkPulledText` refuses a fetched ref if what it brings holds a terminal
  control (`terminalControl`: C0, DEL, C1, bidi overrides; narrower than
  `terminalSafe`, so a no-break space or an emoji in a file name passes). What
  it brings is the paths changed since the merge base (every path with no
  HEAD or no history in common), listed with plumbing at the top of the work
  tree so no directory or `diff.relative` narrows them; the files among them
  git may open as `.gitattributes` or `.gitmodules` on some disk
  (`gitReadsAsConfig`: any case, HFS+-ignored characters, NTFS trailing dots
  and short names), since git quotes their values in its errors; and the
  messages of commits HEAD lacks. `checkPullBranch` holds every branch name,
  the box's own included, to `git check-ref-format --branch` and to
  `terminalControl`.
- The working tree is `sandboxSSHFolder`'s, the directory every host tool is
  handed, refused when the record's path is not absolute in the box.

## Re-delivering Source (`discobox push`)

`discobox push` (`internal/cli/push.go`, `internal/sandboxpush`) sends local commits
into the origin on its pool that a source's sandbox fetches from, so work done
here since create can be rebased onto there. It acts per source — every source
of the sandbox, or the one `--source` names. A source that is a remote URL has
no checkout to push from, and is **refreshed** instead (below). A directory
that was not a repository when the box was made (`noLocalRepository`, `-i
notes/`) has no commits to send, and is skipped unless `--source` names it.
Nothing in the sandbox moves: it gains
`discobox/<branch>` (`sandboxpush.PoolRemote` — `origin/<branch>` in a discobox
created before pools cached Git), and whoever is working in it rebases when
they choose. A sandbox no longer follows the developer's repository unattended
anywhere: a push is the only way it sees new local commits. It is transport only — no
phase, no completion call, no state change.

The ref update is a lease rather than a force or a plain fast-forward. A local
rebase or amend is the normal way a branch moves, so non-fast-forward has to be
possible; a stale second machine silently rewinding a sandbox's origin does not.
So the push is `--force-with-lease` against the commit this client last pushed;
with no such record git's own fast-forward rule stands and only `--force` can
rewind. Before pushing, a history sharing no merge base with the commit the
sandbox was created from is refused — nothing there could rebase onto it —
deliberately *not* requiring that commit to be an ancestor, which a local rebase
rewrites away routinely. Uncommitted changes are reported, never pushed.

`--branch` pushes another local branch under its own name, which the sandbox sees
as `origin/<that branch>`, leaving the branch it tracks alone.

**A remote source is refreshed**
([ADR 26-11-24-142](../docs/adr/26-11-24-142-a-push-refreshes-a-remote-sources-pool-copy-of-its-remote.md),
`refreshOneSource`, `sandboxcreate.RefreshSource`). Its pool copy of the
remote — the namespace's `refs/remotes/origin/*` and tags — is brought up to
the remote; the namespace's branches, the delivery and the sandbox's state are
not touched. The sandbox takes it in with
`git fetch discobox '+refs/remotes/origin/*:refs/remotes/origin/*'`
(`sandboxcreate.RefreshCommand`); its `discobox` remote's default refspec is
unchanged, so a plain fetch of it never rewinds an `origin/*` fetched from the
remote. The order is a first delivery's: the source's `pull` route, anonymous;
on `needs_credential` the `git.credentials` policy — `lend` fills a credential
and calls the route again with it, `local` fetches into this client's cache of
the remote (negotiating against the pool's copy first) and pushes what was
added or moved, `ask` asks, or with nobody to ask
reports the source skipped (failed when `--source` names it); `unreachable`
falls back to `local`. A refresh the pool made with a git route binding that
failed is an error naming the binding, with no lend and no local fetch (ADR
26-12-21-520 §5). Inside a discobox it is always `local`. `--branch B`
refreshes the remote's `B` and the tags; without it every branch is. Only the
pool's own refresh drops the branches the remote dropped: a refresh made here
is a push, and a pool takes no delete in a push (`receive.denyDeletes`), so it
adds and moves branches and drops none. `--force` means nothing to a refresh: it
is refused when `--source` names only a remote source. The console's
automatic push never refreshes: a refresh reaches the remote and may need a
credential decision, which only a person asking for it can make.

**A discobox still waiting for its source is delivered instead.** A create can
fail after the discobox is already provisioned — the push itself failed, or the
pool was wedged while it ran — and what is left is a discobox that is correct in
every way except that nobody handed it its source. It sits in `awaiting_source`
forever: the resume is `CompleteSandboxSourcePush`, which otherwise only the
create path calls, so a rebase-time push would send commits into its origin and
leave it exactly as parked as it found it.

So when the discobox is **owed** its delivery — push-delivered sources and no
`runtime.sourceDeliveredAt`, whatever its state (`sandboxOwedSource`, ADR
26-11-03-618 §1) — `discobox push` performs the create's own delivery instead
of the rebase-time one: each source is pushed at
the commit it was pinned to at create — not whatever the local branch points at
now — along with the workspace snapshot the create captured, and the whole set
is reported complete. That starts a discobox that has never run, unless
somebody stopped it while it waited. It leaves one that ran and went down as
it is. `sandboxcreate.DeliverSource`
does the work in both directions; what a later delivery has to rebuild is the
`LocalSources` a create carried in memory, which `NewLocalSources` files from
each source's recorded `localDirectory` (or a `--dir` override, as a
rebase-time push resolve it).

Every source is resolved and checked before any of them is pushed
(`CheckDeliverable`), because the discobox resumes only after delivery of all of
them: a delivery that cannot finish must not leave half of itself in an origin.
A missing pinned commit or workspace snapshot ref refuses delivery by name.
For a non-Git source, `RecoverSource` finds its retained snapshot before any
Git directory lookup, validating endpoint, project, host, sandbox/source identity
and captured objects. It never reads today's directory, and `--dir` cannot
substitute a new snapshot. Missing data explains recovery from the original
client or creating a new box. `--source`, `--branch` and `--force` describe a
rebase-time push and are refused here.

A discobox that failed while owed — the source-await timeout, or any other
failure — is **repaired first**,
after those checks and before any push (`repairOwedSandbox`, ADR 26-11-03-618
§3): the server takes a delivery only from a discobox that has never run, and a
repair parks an owed one as such again, with a fresh deadline and no start. The
repair is a step of its own on the status line. A discobox this machine cannot
deliver is never rebuilt for a delivery that will not follow.

A delivery can be owed to an origin this client has already pushed past the
pinned commit: a rebase-time push moved the branch, then the discobox came back
to `awaiting_source`. Pushing the pinned commit onto that branch is a
non-fast-forward the origin refuses on every attempt. So when the client's lease
is the pinned commit or a descendant of it, the branch is left alone, and so is
the lease. Only the snapshot is pushed, if there is one, and the delivery is
reported.

**Attaching delivers it too** (`internal/cli/push_attach.go`, ADR 26-09-24-005).
Attaching to a discobox is asking for it by name, and a parked one waits on a
push nobody is making. An attach runs the same delivery with no overrides
(`deliverParkedSource`) **before** it dials. It cannot run beside the dial: the
attach wait gives up after a stall budget, and nothing it watches moves while
the client pushes.

It delivers only when the delivery is owed and is this machine's to make
(`deliverableHere`): this machine created the discobox, or every source it
waits for is a remote, which is on no machine and any client that can read it
delivers (ADR 26-10-10-545 §1). A discobox that a discobox created is never
delivered by an attach: its origin is the creating sandbox's own claim, and
what a person's machine delivers — from their directories, with their Git
credentials — that sandbox could then read. It delivers its own, held to its
own reach by the pool (§7); an explicit `discobox push` naming the discobox
remains the person's to make. Owed means no `runtime.sourceDeliveredAt`, and
the attach delivers one that is parked or failed (ADR 26-11-03-618 §3); a
failed one is repaired first, as above. One still being created is its create's
to deliver. A discobox stays parked after its delivery is reported, until the
reconciler acts on the report, which is exactly what `new --raw` attaches to. The same
field ends `DeliverSource`'s wait early when somebody else's delivery was
reported.

`discobox start` and the console's start deliver first when the discobox is
owed and this machine's to deliver (`deliverAndStart`), because the server
refuses to start a discobox that is owed its source. The delivery runs a
discobox that has never run, unless somebody stopped it while it waited. That
discobox stays down, and so does one that ran and went down, so the client then
starts it
([ADR 26-12-22-301](../docs/adr/26-12-22-301-a-start-that-delivers-a-stopped-boxs-source-also-starts-the-box.md)):

- **It decides from a read made after the delivery.** It starts a discobox
  whose `runtimeState` is `stopping`, `stopped`, or `suspended`. It sends no
  start for any other value, or when the value is absent.
- **It waits for the create that the delivery caused**
  (`sandboxcreate.AwaitCreateFinished`). A start sent earlier would queue
  behind that create on the pool and run out of the server's time for a start.
  The wait ends with an error if the create fails, or if the create reports
  nothing new for five minutes.
- **A stop made in the meantime wins.** The start carries the `powerRevision`
  that the client read before the delivery (`ifPowerRevision`), or the one that
  its own repair answered with (`deliveryOutcome.startRevision`). The server
  answers 409 if the value has changed, with the problem type
  `apimodel.ErrorTypeStartSuperseded`. The command then succeeds only if the discobox
  reads `running` within ten seconds, because somebody else started it. A pool
  reports a start a moment after it happens, so one read is too early.
- **Every other refusal fails the command**, even when the discobox then reads
  `starting` or `running`. The server also answers 409 when it accepted this
  start and stopped waiting for it, and that start can still fail.

`discobox push` and an attach's delivery send no start.

The console's workspace delivers when the row says `AwaitsDelivery`
(`DataSource.DeliverSource`), and a raw attach delivers from
`attachSandboxTerminal`.

- **A refused push is not believed straight away.** Overlapping deliveries (a
  create and an attach, or two attaches) can refuse each other's ref update,
  and a delivery is idempotent. `DeliverSource` re-reads the discobox, stops if
  a delivery has been reported, and otherwise pushes once more.
- **Within a process, an attach joins another attach's delivery in flight**
  (`App.deliveries`) rather than pushing beside it.
- **A delivery that still cannot be made fails the attach** and names
  `discobox push --dir`.
- **A discobox created on another machine** is left to wait for that machine.

**An attached client pushes on its own** (`internal/cli/push_auto.go`). Going to
work in a discobox is when the commits made here belong in its origin, and
attaching a terminal is that moment — so for as long as an attach lasts, its
client pushes that discobox's local sources: at the start, and every
5s. What the command exists for is a discobox whose origin is stale because
nobody remembered, and that origin — a namespace of the pool's cache, or a
repository of its own — belongs to one discobox, which nothing else reads.

Both front ends run the same rule, over one resolver (`App.pushSandboxSources`,
`pushable`, and a per-discobox cache of what its sources resolve to here):

- the **console's workspace**, which attaches to the discobox's terminals when
  it opens, through `DataSource.PushSources` (`internal/cli/tui_push.go`) on a
  loop guarded by the workspace generation (`internal/tui/push.go`);
- a **raw attach** — `attach --raw`, `new --raw`, `admin terminal attach`,
  `admin terminal create --attach` — from the one choke point they share
  (`attachSandboxTerminal` → `App.autoPushWhileAttached`).

Only a source checked out at a **branch** is sent. One created from a tag or a
bare commit names no branch, so the push would fall back to whatever `HEAD` is
now — on a clock, whatever the developer switched to since — and those are left
to the command. What the resolver holds between beats is only what a create
fixed: a discobox that is not *yet* pushable is asked again rather than
remembered.

A discobox **owed its delivery** is never pushed, whatever its state — parked,
failed by the source-await timeout, or being repaired (`pushableNow`, ADR
26-11-03-618 §1). Until the delivery is reported only the delivery writes into
its origin; a push of later commits there moves the branch the delivery still
has to land on.

`sandboxpush.Resolve` is what makes the ordinary beat free — the branch tip
against the lease, no transport, and no loopback proxy stood up to reach one —
and neither front end passes `--force`, so every refusal ADR 0058 §6 produces is
still a person's to answer. A transfer that has started finishes even if the
attach ends under it, and whoever is leaving waits for it — killing `git push`
mid-pack can leave the origin ahead of the lease that guards it, which would
refuse the *next* push. What ends such a transfer is git giving up on a
connection that has stopped moving (`sandboxgit.StallArgs`), never a deadline: a
first push after attaching can be days of commits, and that is the one a
deadline would cut. Every push also runs with `GIT_TERMINAL_PROMPT=0`
(`sandboxgit.NoPromptEnv`), create's delivery included, because the terminal git
would prompt on belongs to whatever the caller is doing.
The window says what moved on its status line; a raw attach says nothing into a
stream that is the discobox's, and reports what could not be pushed once the
stream is over.

See [ADR 0058](../docs/adr/0058-a-push-delivered-source-has-a-pool-side-origin.md)
and [ADR 26-09-05-008](../docs/adr/26-09-05-008-an-attached-client-pushes-the-commits-made-where-it-runs.md).

## Saying What a Wait Is For

Creating a discobox and attaching to it can take minutes behind a cold image
pull, and neither the create nor the attach says anything while it does. Two
mechanisms fill that in, and they cover disjoint halves of the wait
([ADR 0060](../docs/adr/0060-provisioning-progress-is-a-recorded-phase-the-client-polls.md)).

**Client-side steps** are reported by `sandboxcreate` as it takes them, above.

**Provisioning** is the pool agent's work, recorded on the discobox as
`runtime.provisionProgress`. It is read by polling, deliberately: each read is
the current truth, so a missed update is not a lost one and there is no gap to
recover from. It is not a readiness poll (ADR 0039) — it gates nothing; it runs
beside a wait that is already correct, ends when that wait does, and its worst
failure is a late line.

`sandboxcreate.ProvisionStatus` turns one discobox into one line, most specific
answer first: a settled failure or a parked source push is an answer, a recorded
phase beats any inference from state, and a phase that has not been restated
within `ProvisionProgressFresh` is describing the past rather than the present —
the record is the last report and is never cleared. A discobox with nothing left
to provision reports **nothing**, so the caller keeps its own line: what remains
then is terminal installation and launch. Blocking agent provisioning is
projected through the server display state and remains narrated as preparation;
see [`sandboxcreate`](internal/sandboxcreate/DESIGN.md). A phase this build does not know is spelled out rather than dropped,
because a CLI is routinely older than the control plane it talks to.

A repair in flight (`displayState: repairing`, ADR 26-10-12-711 §8) is read
ahead of the state, which stays `failed` until the repair lands: the line is
`repairing the discobox`, followed by the rebuild's phase once there is a fresh
one, and otherwise — for a repair nobody typed — by what set it off and the
failure it answers (`sandboxcreate.AutomaticRepairCause`). Every wait that takes
`failed` for its answer asks `sandboxcreate.Repairing` first, or reads
`displayState`, where `repairing` is neither `running` nor `error` and is
waited through: `awaitSourceRequested`, `waitForSandboxCtx` (and `wait`'s
`awaitTerminalBox` through it), and the attach's reconnect decision
(`sandboxStoppedAttachDone`), which reconnects across the rebuild. `discobox ls`
shows the state as `repairing` and that cause in its ERROR column
(`sandboxMessage`), since recording the repair cleared the error the row had.
A box being deleted whose removal keeps failing has no error either (a purge is
retried, never settled), so `sandboxMessage` shows its `runtime.deleteError`
there when there is no `errorMessage` (ADR 26-12-05-146 §2).
A sandbox that settles failed on its automatic repair's generation, with that
repair never having landed (`landedAt` absent), has had its one: `sandboxFailureReason` adds the failure that repair was answering and
`discobox admin box repair <id>`, unless the message already names it.

Every narrated wait calls `sandboxcreate.Status` rather than `ProvisionStatus`
directly: when the discobox's own answer is `StepWaitingForPool` — the longest
stretch of a cold start — it reads the pool (`PoolReader`) and says what the
pool host is doing instead (`PoolProvisionStatus`). A pull on that line names a
layer being fetched again in the image download's words, so a guest image count
that pauses or steps back reads as the retry it is:

    ⠋ pulling discobox-vm:v1 — 120.0 MiB of 400.0 MiB, 2/9 layers, retrying layer 3 of 9 after its transfer ended at 172.0 MiB

Two waits narrate from it, and the difference between them is only where the
reads come from. The wait for a source is bounded by silence rather than total
time (`sandboxcreate.StallClock`): each new phase resets the clock, so a long
pull that keeps reporting is not cut off.

- **The attach** has `watchProvisioning`, a loop that exists to read. Its first
  read waits one interval, so an attach onto a running discobox connects inside
  it and asks the server nothing at all: narration costs a request only when
  there is a wait worth narrating. Once the record shows a wait on
  provisioning, and on a terminal only, it also follows the discobox's
  provisioning log stream until readiness is decided, and draws the items
  waited on and their log under the line
  ([ADR 26-11-25-752](../docs/adr/26-11-25-752-a-box-serves-its-provisioning-log-per-item-or-combined-and-a-client-waiting-on-it-tails-it.md) §7).
- **The wait for a discobox to park ready for its source** narrates out of the
  reads it is already making. `awaitSourceRequested` polls the discobox anyway,
  and everything it is waiting for — the image pull above all, since the
  container is created before the discobox parks — is on the record it already
  has. Its phases replace `StepAwaitingSource` on the line as they are recorded,
  so the longest step in a create is not a silent one.

`statusLine` is where it lands for the commands: one rewritable line on a
terminal, with up to a few rows under it while a provisioning wait draws them
(`setDetail`, bounded by the terminal's height), appended lines off one, and cleared before the stream is handed to
anything else. The console renders the same reports on its busy line instead;
see the console's design doc.

A first run reports server downloads and startup on this row. Launch-lock waits,
server preparation, image checks (including running the new binary to list its
images), replacement shutdown, and process launch report before blocking.
Image downloads and pool preload are labeled one-time setup per image version.
Once a sandbox
is requested, its normal pool wait reports `preloading images` from pool
provisioning progress, including image bytes. The console uses the same wait
status. There is no separate first-run staging wait or initialization feed.

    ⠋ Downloading server — 12.0 MiB of 94.0 MiB
    ⠋ Starting server: migrating the database
    ⠋ Downloading images (1 of 4): discobox-sandbox-agent — 213.0 MiB of 1.9 GiB, 4/41 layers

Byte counts are always a pair and never a percentage: the pool's totals grow
while a manifest is walked, so a percentage there visibly goes backwards
(`bytesSuffix`). The server download does know its total, and states it the same
way anyway, for the same reason the grammar is shared.

**That total is the manifest's, not the response's.** GitHub serves a release
asset with no `Content-Length` at all, so a download that asked the transport how
big the file was would get `-1` and could only count upwards — which `httptest`
hides, because it sets the header.
The size is declared beside the digest instead: the build knows it, having just
hashed the file, so it is known before the first byte and cannot be a different
claim about the same file. It is checked after the download too, before the
digest, because "is 41 bytes, not the 76312841 this build expects" is the legible
complaint for a truncated download or a URL that has started serving something
else.

An image's count is what is on disk. A layer whose transfer ended early is
resumed from its bytes, or, when the registry sends it whole again, counted
from zero again; while it is, the line names it, so a count that slows or steps
back is not a download that looks finished:

    ⠋ Downloading images (3 of 3): discobox-sandbox-base:v1 — 426.7 MiB of 463.4 MiB, retrying layer 3 of 9 after its transfer ended at 172.0 MiB

The download narrates before the console's window opens, not inside it. The
window needs a server to list from, so the download is already over by the time
there is a window. Pool preload is narrated by the sandbox create wait.

**While it is up it owns the rows it drew, so everything else the command
writes to that stream goes through it.** A line that stays goes through
`print`, which erases the row, writes the line where the scrollback keeps it,
and draws the status line again underneath; written past it instead, a report
comes out with the spinner glued to its front —
`⠧ preparing sourcesource x: /home/ada/src/x`. Anything that draws its own
screen on the stream — the create's two confirmation questions — takes the row
with `suspend`, whose returned func gives it back. Suspending is not clearing:
the wait carries on underneath, reports keep landing, and the last of them is
what the line says when it comes back.

**A run that ends in an attach leaves nothing above the terminal.** What a
declared source resolved to, which key was enrolled, which `ssh_config` was
written: each is a `noteFunc` line rather than a `Fprintln`, and `runPrompt`
picks the sink from what it does next. `-d` returns to the shell and prints them
(`statusLine.print`), because the scrollback is where they are read. Everything
else hands this terminal to the discobox's own full-screen program, and notes
them on the status line instead (`statusLine.note`), which takes its row back
before the terminal starts — a row left standing above that program is content
it never drew and will not redraw, so what it paints lands shifted. Off a
terminal `note` appends like `set` does, so a run in CI keeps the whole record
either way. The two lines a run does print are its own answer, not housekeeping:
the server-autolaunch notice, and "Created discobox …, attaching when it is
ready".

## Uncommitted Work at Create

See [ADR 26-10-23-600](../docs/adr/26-10-23-600-the-cli-is-spelled-one-way-run-takes-its-source-and-only-commits-go-in.md) §4.

A dirty local workspace becomes a snapshot commit on top of the checked-out
commit, kept under `refs/discobox/run/`, and reaches the sandbox as uncommitted
changes on that same commit. Whether that happens is `sandboxcreate.IncludeDirty`:

- **`discobox run` carries it only when asked.** `--include-dirty` is a plain
  bool, off by default, and the request goes in as `true` or `false`, so
  nothing in a run asks about it — inline or in the window. Off, the work left
  behind is said (`warnLeftOut`, through `Warn`): a forgotten flag is a warning
  naming how many changes stayed behind, not a silent loss. A `--from-json`
  request's `includeDirty` left out is off too.
- **The console still asks.** Its create card's row is `auto` (the default),
  `include` or `exclude`; `auto` is the window's own dialog
  (`Model.workspaceChecked`), asked only when the workspace is actually dirty,
  with "start from the last commit" leading. It asks about the primary source,
  the one it can see a working tree for, and the answer stands for every source
  that create cuts from.
- The shared create never asks: both frontends settle `IncludeDirty` before
  calling it. `auto` reaching it includes the work, which is what an `-i`
  source dirty while the console's primary is clean still gets.
- **A source with no commits is not this flag's to decide.** A directory in no
  repository is the copy question below, and a repository with no commits yet
  carries its files whatever the flag says ("A Repository With No Commits"):
  in both there is no committed history to start from instead.
- `true` is rejected for a local source with an explicit `@REF`, because a
  snapshot only ever sits on top of HEAD of a local working tree. A remote URL —
  primary, `-i`, or declared — ignores the flag: it has no working tree, so it
  has no uncommitted work to decide about, and one remote source does not stop
  `true` from applying to the local ones.
- The same flag settles the same question for a source directory in no
  repository, where the uncommitted work is the whole directory; that question
  is `sandboxcreate.ConfirmCopyDirectoryFunc`. See "A Directory That Is Not a
  Repository".

## Extra Sources

`discobox run -i DIR` brings more sources into the same sandbox, repeated for more
than one. They become the create request's `sourceCodeReferences`, and the
mechanism they use is the primary source's, not a second one:

- Each is resolved by the same `resolveRunSource` — a local repository, a
  directory in no repository, or a remote URL, with the same `@REF` handling —
  so a reference carries a checkout commit and, when its working tree is dirty,
  its own snapshot. The dirty question is per source, because a working tree is:
  each reference is asked about its own uncommitted work rather than inheriting
  the primary source's answer.
- A local source keeps its own absolute path inside the sandbox, exactly as the
  primary source does, so `-i ../foo` lands at what `readlink -f ../foo` prints
  and a path means the same thing on both sides of the boundary. That path is
  also the reference's key in the request. On a Windows client it is the path in
  WSL's spelling — `E:\src\foo` is `/mnt/e/src/foo` — which is the same mirror
  the primary source gets; see the sandbox creation design doc. A source with no
  host path a sandbox may hold — every remote one, and a local one from outside
  the mirrorable roots — goes under `/workspace/<name>` instead, which is also
  what keeps two of them from claiming one directory.
- The slug is the directory's own name — `-i ../foo` is the source `foo` — and
  is what addresses its Git repository in a push. Two references that would take
  the same name are numbered here rather than left to the server, so the slug
  the client pushes to is the slug the server records. The primary source sends
  no slug at all: the server names it `primary`.
- Only the primary source names a working directory. A reference says where it
  goes and nothing about where the harness starts.

## Declared Sources

A repository can name the others it is worked on with, in the `sources` of
`.discobox/settings.json` at the primary source's root
([ADR 26-10-16-423](../docs/adr/26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md) §11):

```json
{"sources": {"foo": "https://github.com/acme/foo"}}
```

`discobox run` and the console both bring them in, as source code references
resolved exactly like `--include`:

- **A local checkout wins.** `foo` is looked for at the sibling of the primary
  source — `../foo` — and used when it is a checkout, the root of its own
  repository, with its own delivery. A plain directory of that name is not one
  and is never copied: the declared URL is used instead. A declared name is
  one path element (`checkDeclaredSources`), because the file is repository
  content and the name is joined onto this machine's paths. It is used whatever its
  `origin` says: a fork checked out next door is the usual reason for a
  mismatch and is what the caller has. The disagreement is reported rather than
  resolved silently, because a directory that merely shares the name looks
  identical from here.
- **A fallback lands at the same path.** With no checkout, the declared URL is
  delivered to the sibling path the checkout would have occupied, not to
  `/workspace/<name>`. That is the point of declaring a source: `../foo` from
  the primary source resolves inside the sandbox whether or not the caller had
  foo checked out, so a script in the repository works for everyone.
- **The value is a Git URL, never a path.** Where a source is looked for locally
  is not the file's to say — the checkout is found by name, beside the primary
  source — so only the URL to fall back to belongs here. A path is refused
  rather than resolved: relative to the caller's working directory it would
  quietly bring in some other repository.
- `--include` outranks a declaration of the same source, and a declaration that
  resolves to something already brought in is skipped rather than refused.
- Only the primary source's file is read. There is no recursion, so a declared
  source's own declarations do nothing.
- For a local primary source the file is read from the working tree, not the
  checked-out commit. With
  `--include-dirty` left off the sandbox runs committed code from a source list the
  caller can see on disk, which is the less surprising of the two.
- A remote primary source declares sources too. Its file is read from the
  remote at the commit the source is pinned to, by fetching that commit alone
  with no trees or blobs — no clone. It has no directory on this machine to
  look beside, so each source it declares is its URL, placed beside where the
  primary lands
  ([ADR 26-10-10-545](../docs/adr/26-10-10-545-git-reaches-a-pool-only-from-a-client-and-is-cached-there-per-remote.md) §4).
- **A key the client does not read is warned about, not refused** — misspelled,
  or for a newer discobox — so an older client still creates boxes in a
  repository a newer one wrote settings for. The one refusal is a file in the
  shape of a `sources.json` — nothing but `$schema` and unknown keys, each a
  string — which is one moved into place without its `sources` wrapper and
  would otherwise bring the box up without its sources. Key names reach the
  warning quoted, and the warning is escaped: they are repository content.
- **The old file is still read.** A repository without `settings.json` is read
  through `.discobox/sources.json`, the file it replaces, which lives in
  repositories nobody here can migrate; the create warns, naming every old
  file there (`project.json` too, which the pool reads). A repository holding
  `settings.json` beside either is refused rather than merged.
- `--declared-sources=false` leaves them out, for a caller who wants only what
  they named — or does not want a large clone on every run. The settings are
  still read, for their `features`, so a malformed file fails the create
  either way.
- **The same file's `features` ride the create request** (`config.features`),
  whatever `--declared-sources` says: which of the box's features the
  repository turns off ([ADR 26-10-16-423](../docs/adr/26-10-16-423-a-harness-is-a-provisioning-bundle-and-the-agent-provisions-any-box.md)
  §§4, 11). The client is their only reader; the server checks the names and
  the box provisions every other feature.

`sandboxcreate` resolves them and reports through
`PromptOptions.ReportDeclaredSource`, and warns through `PromptOptions.Warn`;
`discobox run` prints one note per source, and the warning, on stderr, and the
console narrates the same lines on its busy line. See
[ADR 0056](../docs/adr/0056-a-repository-declares-the-sources-it-is-worked-on-with.md).

## A Directory That Is Not a Repository

Running against a directory in no Git repository is the same mechanism one step
further out: the directory's whole content is the uncommitted work of a
repository that does not exist yet.

`gitutil.InitOverWorkTree` builds that repository in a temporary directory whose
`core.worktree` points at the user's, so git acts on their files while writing
only into the temporary repository — no `.git` appears in the directory, and
deleting the repository leaves it as it was found. The base is a root commit of
the empty tree, the directory is snapshotted on top of it exactly as a dirty
workspace, and the sandbox comes up with the files as uncommitted changes.

- The source records `noLocalRepository`, and `localDirectory` still names the
  user's directory — never the retained repository. The server selects cache
  delivery; there is nothing at the original path to clone.
- The user is asked first, through `sandboxcreate.ConfirmCopyDirectoryFunc`,
  and copying leads: there is no commit to start from instead, so the content
  is what running against the directory asks for, and the size on the question
  is the reason to ask — a home directory run in by accident. Declining is an
  answer, not a cancel — it resolves to no source at all, the request "No
  Source At All" below describes, and nothing is built over the directory to
  reach it. `--include-dirty` does not answer it: that flag is about work on
  top of a commit. The console's dialog answers it as `RunRequest.CopyDirectory`,
  which reaches the create as `PromptOptions.CopyDirectory`. What declining
  does *not* produce is a checkout of nothing at the directory's own path: that
  put an empty repository over whatever lives at that path inside the discobox,
  which is `$HOME` in the case the question exists to catch.
- The question is asked before `gitutil.InitOverWorkTree`, because indexing the
  directory is the cost it exists to avoid. It carries a running size —
  `sandboxcreate.MeasureDirectory` walks the directory in the background and the
  frontend polls it, saying "calculating…" until the walk is done. The walk is a
  filesystem estimate: sizes on disk, symlinks counted as links, unreadable
  subtrees skipped, and no `.gitignore` applied. It never reads low, which is
  what the question needs.
- An explicit `@REF` is still rejected: there is no history to name.
- An empty directory is not asked about and not an error: it snapshots nothing
  and the sandbox starts on the empty commit at the directory's own path, which
  is the point of running in one — a project that does not exist yet, with
  a source to build and push to a Git remote. Nothing was declined
  there, so unlike a declined directory it keeps its source.
- With no terminal there is nobody to ask and the directory is copied, the same
  way a dirty workspace is. A run a program drives with `--machine` asks it as
  a `copy-directory` event, and copies when the program will not answer.

See [ADR 0045](../docs/adr/0045-a-directory-with-no-repository-is-delivered-by-push.md),
[ADR 0073](../docs/adr/0073-a-directory-with-no-repository-is-copied-only-when-asked.md)
and [ADR 0077](../docs/adr/0077-declining-a-directory-copy-creates-a-discobox-with-no-source.md).

Non-Git snapshots survive CLI and console exit in
`<os.UserConfigDir()>/discobox/client/pending-sources/`, with a private manifest
and repository per source. `sandboxcreate` publishes them before create and
binds them after its response; an interrupted binding requires an unambiguous
match of the complete recorded identity. Attach, explicit push and console
start/open share its resolver. They send the captured objects even if the
original directory changed or disappeared. Pending snapshots have no automatic
expiry. Aggregate completion or an authenticated delivery confirmation removes
them under the same file locks held by delivery. Failure output names the
retained paths and attach retry; manually deleting those paths forfeits
recovery. See ADR 26-11-05-928.

## A Repository With No Commits

`git init` and nothing since leaves an *unborn* HEAD — it names a branch that
does not exist yet — so there is no commit to check out and nothing in the
repository to clone. `gitunborn.HeadIsUnborn` tests for it before a base commit is
demanded, and the answer is the shape above one step back in: nothing has ever
been committed, so the working tree is uncommitted work on a base of nothing.

The difference from a directory in no repository is that no repository has to be
built. The base — a root commit of the empty tree — the snapshot, and their refs
are written into the repository the user made. `refs/heads/<branch>` is never
touched, so HEAD stays unborn and their first commit stays theirs.

- The source records `noLocalCommits`, and that is what makes the server choose
  `push`: a clone of the repository yields nothing, and the base commit lives
  only in objects this client wrote. It is deliberately not `noLocalRepository`,
  whose temporary capture is retained privately until delivery is confirmed. These are in the user's repository and stay there, so a later
  `discobox push` delivers this source out of it and `CheckDeliverable` finds
  both objects.
- The base commit gets a `refs/discobox/run/` ref of its own. It is what the
  sandbox checks out and what the snapshot is measured against on both ends, so
  it has to be a ref rather than a loose object — an empty repository's base is
  pointed at by nothing else at all.
- `sandboxcreate.captureWorkspaceTree` snapshots all workspaces through a
  temporary index seeded from their pinned base, which is the empty root commit
  here. It honors `.gitignore`, skips `.git`, and excludes the private pending
  source store even when a dotfiles repository encloses it. The person's real
  index is untouched.
- Nobody is asked, and `--include-dirty` does not decide it: the files are
  carried in either way. The directory question exists because a directory in
  no repository may be a home directory somebody ran in by accident, and `git
  init` is the user saying it is not; the dirty-workspace question has no
  alternative to offer, because there is no last commit, and leaving the work
  out would cut a discobox from nothing. The console's `Workspace` reports an
  unborn repository as carrying nothing to ask about, for the same reason.
- An explicit `@REF` is rejected with a message naming the repository and its
  missing history, rather than git's "Needed a single revision".

See [ADR 0083](../docs/adr/0083-a-repository-with-no-commits-is-uncommitted-work-on-an-empty-base.md).

## A Repository Whose `.git` Is Not Its Git Directory

A linked worktree or a submodule checkout has a *file* at `.git` naming a Git
directory elsewhere.

- The source records `noLocalGitDirectory` whenever `<repo root>/.git` is not a
  real directory (a file, a symlink, or absent). It sits beside
  `noLocalCommits` and can be set with it: an orphan worktree is both. It
  decides nothing now — every source is delivered by its client
  ([ADR 26-10-10-545](../docs/adr/26-10-10-545-git-reaches-a-pool-only-from-a-client-and-is-cached-there-per-remote.md)) —
  and is recorded as a fact about the client's filesystem.
- The commits are in the user's repository and stay there, so a later
  `discobox push` delivers the source as it would any other.

See [ADR 0093](../docs/adr/0093-a-local-sources-origin-is-its-git-directory.md).

## No Source At All

`discobox run --no-source` (`PromptOptions.NoSource`) creates a discobox with
nothing materialized in it. It is not "a source that resolved to nothing": no
`config.source` is sent at all, and the create request carries no local source
for delivery to push.

The flag is one of two ways in. The other is answering "do not copy" to a
directory in no repository (above): resolution itself answers "no source", and
everything below applies to it identically. An `--include` that answers the same
way is left out of the discobox rather than brought in empty.

`--no-source` takes SOURCE's place, so every positional argument is the
prompt. The directory `run` runs in still applies, for the Git authorship the
discobox commits under, read from the client's disk. It does not file the
discobox: with no source there is
no place it came from, so it is filed under this machine alone (ADR 0111). Only what would have been
checked out is left out. `-i` is unaffected:
`--no-source -i ../foo` is a discobox holding `foo` and nothing else.

A ref is refused rather than dropped: `@REF` names a commit to check out and
there is nothing to check it out of. Declared sources fall away on their own,
since the file that declares them lives in a checkout there is none of.

In the console this is the Source row's last entry rather than a flag of its
own; see the console design doc.

## Bindings, and a Request as JSON (ADR 26-09-24-630, ADR 26-10-27-880)

A binding makes a secret available to a target — every discobox of the
project, every discobox on a harness config, or one discobox — to use in a
variable, to give on, or both; existing is the whole of the permission
(ADR 26-10-27-880 §1). The CLI has two front ends over it:

- **The person's verbs** (`secret_bind.go`). `secret bind SECRET [DISCOBOX]
  [--harness HARNESS | --project-wide] [--as VAR] [--route ROUTE]… [--for LIFETIME]
  [--delegate]` binds and says what it did in a sentence — what the target now
  holds, where it may be sent, how long it lasts, and for a discobox the
  `eval "$(discobox-access env)"` a running shell takes it up with (for a
  value handed over in its variable, the file it names in `VAR_FILE`,
  ADR 26-12-01-794). `--as`
  defaults to `secretenv.Name`; `--delegate` alone binds only to give on.
  `--raw env|file` hands over the value itself (ADR 26-10-27-840), of a
  secret that `secret create/update --allow-raw` allows, and the sentence
  says that the value leaves the pool; `admin binding create/update --raw`
  sets the same delivery, and `secret request approve --raw env|file` grants
  a request the value itself: the approver's choice, since no request asks
  for it.
  `secret unbind` takes back the secret's variables on the target (or the one
  in `--as`), and `--delegate` the right to give it on; a binding holding both
  loses only that half (`UpdateSecretBinding` with `use` or `delegate` false),
  one holding only it is deleted with the handed-on bindings, which are named.
  A plain unbind of a binding that is only given on says to use `--delegate`.
  `secret bound [DISCOBOX]` is the server's resolved view (`bound-secrets`):
  per variable, the narrowest binding, or a harness config's sign-in where
  one applies, where it comes from by harness slug or
  discobox name, and every route list a request carrying it is held to,
  narrowest first. None of them print an ID, and a variable or route a
  discobox wrote is escaped.
- **The raw tools** (`admin_binding.go`): `admin binding ls|get|create|update|rm|events`,
  by ID, printing the records the API answered with; `update` also turns
  either half off with `--use=false` or `--delegate=false`; `events` is the
  append-only trail of every change, with its actor and cause.

`secret create` asks for at least one `--route`, `*` for anywhere
(ADR 26-10-27-939 §2): a secret with no routes is sent nowhere. Its binding
ceiling is `--max-binding-ttl`. `secret request approve REQUEST_ID [--secret
SECRET] [--route ROUTE]… [--for LIFETIME]` answers an agent's ask with a binding
on the asking discobox; refused, it exits non-zero with the server's reason. What it prints is
the binding the approval made, read back by the request's `bindingId` and
said as `secret bind` says one — variable, routes, lifetime — since those can
be narrower than the ask; `-o json` is the request record.
A refresh request is its own record (`secret-refresh-requests`) and kind in
the inbox: `secret refresh SECRET --run | --value | --dismiss` answers it.

`discobox run` and `admin box create` bind at create:
`--bind SECRET[:VAR][@ROUTE,…]` a use binding (VAR defaulting to
`secretenv.Name`), `--delegate SECRET[@ROUTE,…]` one to give on, each ROUTE
hosts-only (`sandboxcreate.ParseRoutes`), both through
`sandboxcreate.ParseBindings` into `CreateSandboxBody.bindings`. The secret is
sent as written; the server reads a name or an ID. A secret given by ID with
no VAR is looked up and named after its name (`NameBindingVariables`), so
`--bind` and `secret bind` agree. One variable is bound once. The window is handed the flags as given (`RunRequest.Bind`/`Delegate`)
and parses them in its own create. A discobox creating one binds only what a
delegate binding it holds covers; the server checks that.
`-s KEY[=VALUE|=@FILE][@HOST]` is always a new secret's value, never an
existing secret's name: an anonymous secret routed to HOST — exact, or
`*.suffix` — else `*`, and a use
binding in KEY (`sandboxcreate.EnvAndSecretsFromOptions`). The value is read
from where it already is — `$KEY` from the client's shell when nothing follows
KEY, a file after `=@` (one trailing newline dropped, `~` expanded) — and taken
from the argument itself only as the last resort, since a value on the command
line reaches shell history and the process list. The host is what follows the
last `@`; an `@` straight after `=` always means a file, since a host cannot
follow an empty value. Every create that succeeded says where each such secret is sent
(`InlineSecretLine`, "DB_PASS: stored, sent to corp.example"), on stderr for
`run` and `admin box create` and on the console's create narration, so a
value's own `@` read as a host is seen rather than discovered.

`--discobox-api` on both creates sets the new discobox's `discoboxApi`: it may
call the discobox API through its pool, acting only on the discoboxes it
leads (ADR 26-11-03-970; created or adopted). A person sets or clears it on an existing one
with `admin box update DISCOBOX --discobox-api[=false]`.

`--protect` on both creates sets the new discobox's `protected`, so archive
and purge are refused for it from the start. Any caller allowed to create the
discobox may set it. `run --from-json` takes it as `"protected"`, and the
console carries it on `run`'s request.

`--egress-allow`, `--egress-deny-by-default` and `--egress-passthrough` on both
creates (`addEgressFlags`) set the new discobox's own egress level in its
create request, so a restricted box is restricted from its first request
rather than once an update lands. `run` hands the level to the window as
`RunRequest.Egress`, like `--bind`, and `sandboxcreate` sends it as
`PromptOptions.Egress`.

`--from-json` (`runJSONRequest`, `run_json.go`) reads the whole request from stdin
as one object whose fields are the run flags', with bindings as `secret`,
`envVar`, `routes` and `delegate`, the API flag as `discoboxApi`, and the egress
level as `egress` (`allow`, `denyByDefault`, `passthrough`, as the API writes it). It fills the same
`runCommandOptions` the flags do, so one validation and one create path serve
both; it refuses any run flag or word beside it but `--machine` rather than
merging two answers, forces `-d`, asks nothing (stdin is the request), and
prints the created discobox as JSON. With `--machine` beside it, stdin goes on
past the request with answers, and the run asks (below). It exists for an agent in a discobox making another,
which would otherwise quote a prompt through a shell, and it is what the in-box
skills teach.

`--machine` (`machine.go`, ADR 26-12-03-272) makes `run` a conversation with
the program that started it, with flags or with `--from-json`. A
`machineSession` rides the command's context: stdout is JSON events, one per
line (`progress`, `note`, `question`, then exactly one `result` or `error`),
and stdin, past the request (one `json.Decoder` reads both), is answers.
`pickOne` asks the session instead of drawing a picker, so every question
`run` asks is an event; `pickerOptions.kind` names it (a question without one
is never sent) and `unanswered` is what stdin ending takes, the choice the
command makes without a terminal. There is no timeout. The SSH Include
question is not asked of a program (`inlineSSHIncludePrompt`): the config is
left alone and its hint is a note. The status line is sent to `io.Discard` and
its steps and notes go to the session; stderr stays human text. Every event
is written through `writeTerminalSafeJSON`, compacted to one line. Git's own
prompts are not relayed (the command stays `sandboxgit.WithNoninteractive`),
so lending reads the credential helper alone. An `error` event is an RFC 9457
problem: `sandboxcreate.ResponseError` keeps the server's as a
`ProblemError`, for the create's own calls and `cli`'s alike, and a
`createdSandboxError` names the box a run that failed after creating it left
behind. A run refused before it has a session — by the root's
`PersistentPreRunE` — is ended in its error event by `failMachineRun`, from
`Execute`.

The SSH sync every create ends with (`syncSSHConfigAfterCreate`) is skipped,
with a note, when the server refuses it with a 403: a discobox creating
another may not enroll a key, which would reach every discobox in the
project, and has no use for an `ssh_config`. `admin ssh-config --write` calls
`writeProjectSSHConfig` itself, where a refusal is the answer.

## The Two IDs an Enrollment Is Made Of (`discobox admin id`)

Enrolling a client is two peer IDs meeting: this machine's, which a server
admits, and the server's, which a client dials. `discobox admin id`
(`internal/cli/identity.go`) prints both, because comparing them against what
the other machine says is the whole of what a person does with them. It is
under `admin` with what exists for operating the system (ADR 0112); the
top-level `id` it was still runs it, hidden (ADR 26-11-04-204 §1).

- **The client half** is this machine's key file, generated on first use —
  the same file and the same generation `discobox admin peer id` performs, so
  the two commands can never mint different identities for one machine.
- **The server half** comes from `--server` when the address names a peer —
  a `discobox://` name whose `_discobox` record names one included (ADR 0116
  §1) — and from `GET /peer` otherwise (ADR 0098). The address first because it costs no
  round trip and answers while the server is down; the row says which source it
  was, since an ID read out of an address was never confirmed by the server
  that answers to it.
- **A half that is missing is still a row.** A server that answers with no
  peer ID has answered — only one from before every server had one does
  (ADR 0117) — and exits zero. A server that could not be *asked* has not, and that is a
  non-zero exit so a script does not proceed with one of the two IDs it wanted.
  Either way the client half is still printed: an unreachable server is often
  why somebody is asking.
- **It never starts a server**, for the reason `status` does not.

`--iroh` swaps both rows to iroh's own hex form, which is what iroh's tracing
prints (`endpoint{id=4afa25be01}`) and what `--iroh-log` therefore puts in
front of a reader who has no way to line it up with a `d1-` peer ID. It
replaces the peer ID rather than joining it: two spellings of one identity in
one output is what a single written form exists to prevent (ADR 0097 §5). The
`-o json` output carries both forms unconditionally, because a program reading
it is not comparing them by eye.

`discobox admin peer id` stays what it is: one value, no server needed, for a
script and for the machine that has no access yet.

## Reaching the Server, and Saying Where It Stops (`discobox admin server status`)

Reaching a server is a stack, and the error a client is handed names only the
top of it. Over iroh, `dial iroh endpoint d1-…: iroh: connect failed` is the
same sentence whether the native library never loaded, this machine cannot
reach a relay, the peer ID names a server that is switched off, or the server
is running and does not admit this machine — four problems with four fixes and
one message.

`discobox admin server status` (`internal/cli/status.go`) prints
`endpoint.Diagnose`'s answer: one row per layer, in the order a connection
passes through them, each with a status word beside its mark so a report
pasted into an issue still says which layer failed. The layers below the API
are the `endpoint` package's, because only that package can see them; this
command adds the one above — an authenticated `ListProjects`, which is what
proves the connection is usable rather than merely open. The header above the
rows names this client's version and the server's — the one its health answer
carried (`Diagnosis.ServerVersion`), or `unavailable` when none answered —
written the way `discobox version` writes them.

A command that cannot reach the server names this one in its own failure
(`withUnreachableServerHint`, `internal/cli/execute.go`). It fires only on
failures the control-plane transport marked as its own (`serverTransport`, the
outermost layer of the API client), because a `*url.Error` says nothing about
which endpoint it was for: a server that answered, a release asset that would
not download, a local port that would not bind, and an interrupted command are
all left alone. That is how somebody meets a diagnosis that is no longer a
top-level word, at the moment they need it.

It sits under `admin server` rather than at the top level
([ADR 0112](../docs/adr/0112-the-top-level-is-for-people-not-a-transport-diagnosis.md)):
what it prints is a transport diagnosis — relays, admission, routes — and the
top level is for the commands somebody uses a discobox with. The cheap half of
the question that used to send people here, whether a server is reachable and
which versions the two ends run, is `discobox version`. The retired word is an
unknown command like any other: no alias, and no hint naming the new path.

Its header says who the server is as well as how it was reached: a `peer` row
with the server's peer ID and where it came from, read the way `discobox admin id`
reads it. It is asked of the server only once the layers below have answered,
so an unreachable server costs no second wait, and a server with no peer ID
says so rather than leaving the row out.

Three properties are deliberate:

- **It never starts a server.** Most commands may autolaunch one; this one
  reports what is there, and a status that starts a server destroys the
  question it was asked.
- **A failure names the lowest layer, not the top one.** The failing layer
  carries the hint — enroll this peer, drop the `?addr=`, fix the relay — and
  nothing above it is reported as a second failure; it is reported as not
  reached.
- **An unreachable server is a non-zero exit**, so the command is usable as a
  check in a script. The message on stderr is one short line, because the
  report on stdout has already said everything.

The **route** layer is the last of the transport's own, below the `api` row
this command adds, and its position is deliberate. It says whether
traffic reaches the peer directly or through a relay, at what address, and at
what round trip — the first thing an operator asks and the one thing "connected"
never says, since the word is identical whether the packets go straight to the
machine or through a relay on another continent. It is last because its answer
settles last: iroh opens a connection on a relay and moves it onto a direct path
once hole punching succeeds, so a route read at the handshake reports where the
connection started rather than where it ended up. Reading it once the connection
has carried a full request attempt is what makes it the route traffic is taking.
Paths that are open but unselected are listed beside the selected one, because a
direct path sitting open and unused is a different situation from no direct path
at all.

Route is also the one row that can be green under a red one, which is a
deliberate exception to the property above. It is reported whenever the
connection is still open to be asked — including under a failed server row, when
the peer accepted the connection and then said nothing, and how this client
reached a server that will not answer is the next question — and skipped when
the peer closed the connection, because its paths went with it.

Admission is the layer that looks least like itself, and it is the reason the
command exists. A server refuses a peer by *accepting* the connection and then
closing it with the reason (ADR 0095 §4), so the handshake succeeds and the
refusal arrives under the first request. The diagnosis therefore reads the QUIC
close reason when the health request fails, reports it as admission rather than
as a broken stream, and turns the server's own wording into the enrollment
command to run.

`--iroh-log` (`DISCOBOX_IROH_LOG`) answers the same question for the command
that is failing rather than after the fact: `off`, `error`, `warn`, `info`,
`debug`, `trace`. It prints the transport's own events — bind, relay, connect,
stream, accept — and sets iroh's internal tracing to the same level. Both go to
stderr, and both are off unless asked for, because this is a trace of the
transport underneath whatever a command is printing rather than part of its
answer. The server has the same knob as `iroh.logLevel`.

## Git Transport to the Server

`git` is a subprocess that only understands URLs, so it cannot use the CLI's
transport. `App.gitServerURL` bridges the gap: for any endpoint that is not
`http(s)` (`Endpoint.DirectlyDialable`) — a unix socket, a named pipe, or a
`discobox://` peer — it starts `endpoint.StartLoopbackProxy`, a loopback HTTP
listener that reverse-proxies onto the same server the API client uses, and
returns that address for the duration of the command. An `http(s)` endpoint is
already addressable and is returned unchanged.

Everything that shells out to git through the server shares it — `sandboxcreate.DeliverSource`
(push at create), `sandboxpush.Push` (re-push); `pull` reaches the box over its
ssh session instead (see [Pulling a Discobox's Commits](#pulling-a-discoboxs-commits-discobox-pull)) — so neither the local socket, which is the default endpoint, nor a peer address
is a server only half the CLI can reach.

## Harnesses

There is no configure step (ADR 26-11-02-152). Every registered harness runs.
Nothing reads a harness's files out of a box (ADR 26-12-18-506), so a login
made inside a discobox is never saved, and a login delivered from the harness
config is put back over it (ADR 26-12-23-117). A login reaches every discobox
on a harness config in one of two ways: a sign-in from here (see below), or a
bound secret. A file reaches every discobox on the config as an override,
which `harnesses update --file` and `harnesses edit` write.

A config has two sets of files. The bundle's set is `files`, and the person's
own set is `fileOverrides`. When both sets have a file at the same path, the
person's file wins. `harnessEffectiveFiles` lists each path once, with the
winning file. `harnesses get` and the console's card say which set each file
comes from, and which bundle file an override hides. `harnesses edit` writes
every edit to `fileOverrides`, including an edit to a bundle file.

An older server may still send the deprecated `configuredFiles` and `saveBack`
fields. The CLI decodes them and never reads them. When the server is
upgraded, it moves the files that save-back saved into the config's
overrides.

`admin harness reset` (`internal/cli/harness.go`) signs out of every provider
that a client signed in to. Secrets that a person bound by hand stay bound.
A plain reset keeps the person's own files and environment. With
`--include-overrides`, the reset removes them too, which leaves only the
bundle's files (ADR 26-11-04-711 §1). A reset does not change the project
default, and a reset harness still runs.

`admin harness login HARNESS [PROVIDER]` (`internal/cli/harness_signin.go`)
signs in to a provider the config's bundle declares, without a box (ADR
26-12-15-359 §2). It runs the declared flow with `internal/signin`, or asks
for an API key with `--key` or `--key-stdin`, and sends the result to the config's sign-in
route; the server stores it and binds it at the provider's variable, where
it wins over every other binding. `admin harness logout HARNESS PROVIDER`
removes the stored login and its binding. A provider with `manualRoutes` has no fixed destination and is
refused: it is bound a secret with routes of the person's own.
`admin harness update --env` sets the person's own environment on the
config, by the same rules as the console's environment editor.

`discobox configure` (alias `config`) is the console opened on its harnesses
screen — `tui.WithHarnesses()`, reachable in the window itself on `F3` — and
nothing else. It is not a second menu over the same harnesses: managing them
and running something on one are the same job from two ends, and one list with
one set of keys is what the window already provides.

The window's half of the data seam lives in `internal/cli/tui_harnesses.go`:
`Harnesses`/`HarnessSecrets` map harness configs (plus the project's default
pointer and the harness config's secret bindings) onto `tui.Harness`,
`DoHarness` runs reset and set-default. `Harnesses` reads which providers each
config is signed in to (`harnessSignIns`) for the login picker. Three need the
real terminal, handed over with `tea.Exec`: `EditHarnessFile` reuses
`editHarnessFile`, with `create` for a new file of the person's own;
`EditHarnessEnv` edits the environment as `NAME=VALUE` lines; and
`SignInHarness` runs `admin harness login`'s flow on the plain terminal.
`SignOutHarness` needs none.

## Pool Health Display

Pool list/get output shows lifecycle `STATE` separately from `HEALTH` and
server-derived `READY`. Unknown health after server restart is a wait for the
pool agent, with current driver provisioning progress shown when available.
`UPDATED` remains the row update timestamp, not proof of a fresh heartbeat.

`admin box update DISCOBOX --harness HARNESS` uses `selectSandbox` and the App,
server and project it returns; the server resolves the harness slug, name or ID
as for `run -H` and import (ADR 26-10-24-650). An empty selector is refused,
omission leaves the selection unchanged, and selecting `shell` requests a shell.
Only changing the selected harness requires a stopped sandbox; name, egress and
`--discobox-api` updates keep their existing rules. The command does not stop, start or attach.
Terminal displays and completion prefer `currentHarnessId`, with `harnessId` as
the fallback for an older agent; creation metadata remains historical.

## Managed box skills

The root `skills` command publishes and inspects per-box managed skills.
`run --follow-skills` can include an initial snapshot. The publishing
client reads directories or fetches Git sources using its own credentials,
packages bounded skill content with provenance, and discards the temporary
checkout. `skills sync` and `push --skills-source … --skills …` use the
box's revision before reading the source to prevent an older publication
from overwriting a concurrent change.
Following and syncing default to the source identifier `followed`; direct
publications default to `local`.

Explicit `push --source SLUG --reset` publishes a work commit into the
source's pool origin and pins its object under a dedicated ref. It compares
the source's reset revision from before the push when recording the intent.
The output distinguishes recording the instruction from its application.
