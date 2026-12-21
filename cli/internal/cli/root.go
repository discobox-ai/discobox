package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
	"github.com/discobox-ai/discobox/cli/internal/sandboxgit"
	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/cli/internal/keys"
	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/pkg/health"
	"github.com/discobox-ai/discobox/pkg/imagecache"
	"github.com/discobox-ai/discobox/pkg/serverstage"
)

const defaultProjectAlias = "default"

// serverEnv names the server the way --server does, for every invocation in an
// environment.
const serverEnv = "DISCOBOX_SERVER"

type App struct {
	gitCredentials sandboxcreate.GitCredentials
	serverURL      string
	irohRelayURLs  string
	irohLogLevel   string
	projectID      string
	token          string
	tokenFile      string
	output         string
	quiet          bool
	debug          bool
	autoStart      autoStartServer
	color          colorWhen
	errOut         io.Writer
	// machine is the session a `run --machine` talks to its program through,
	// once it has one; Execute ends a run that failed before then with the
	// error event the session would have written.
	machine *machineSession

	// sandboxConfigPath is where the discobox this CLI runs in, if any, keeps
	// its sandbox config (see ownSandboxID). Only a test points it elsewhere.
	sandboxConfigPath string

	// serverSource is where the server binary comes from, as far as the flags
	// say. `admin server` is what sets it; everything else, the autolaunch
	// included, resolves from the environment and the machine.
	serverSource serverSource

	// leaderKey is the prefix key this invocation reserves in a terminal it
	// shows: the launcher's window commands, and the detach chord of an attach.
	// validate resolves it from the environment, so it is empty until then —
	// read it through leader() rather than directly.
	leaderKey string

	// resolveMu guards what carries --server: a name is looked up on the first
	// dial (ADR 0116 §1) and the answer reused, so nothing asks DNS again
	// mid-command. Only an answer is kept — see resolveServerAddress.
	resolveMu   sync.Mutex
	resolved    endpoint.Endpoint
	resolveDone bool

	// preserveHTTPErrorResponses lets the API proxy stream upstream responses.
	preserveHTTPErrorResponses bool

	// clientMu guards the client every request of this App goes through,
	// built on the first request and kept (see httpClientWithAutoStart).
	clientMu      sync.Mutex
	client        *http.Client
	clientBaseURL string

	// serverSet is every server this invocation lists discoboxes from, read
	// once (see App.servers).
	serversOnce  sync.Once
	serverSet    []*server
	serverSetErr error
	// aimedElsewhere is set on the primary's App once an App made from it for
	// another server (forServer) has built its client to send that server
	// something. A failure that reaches the top of the command may then be
	// that server's, and only the server that sent an answer can say whether
	// it is newer than this CLI (Execute). Making the App is not enough to
	// set it: the server set makes one per registered server whether or not
	// the command asks any of them.
	aimedElsewhere atomic.Bool
	// madeFrom is the primary's App this one was made from by forServer, nil
	// for the primary's own.
	madeFrom *App
	// resumeToken is the OSC 7577 token the terminal this process runs in
	// gave it, empty for none (Execute, programresume.go).
	resumeToken string

	// autoLaunchOnce guards the one autolaunch attempt this invocation gets.
	// See ensureLocalServerOnce.
	autoLaunchOnce sync.Once

	// pushCache is what an automatic push resolves to per discobox, guarded by
	// pushMu: which of its sources this machine may push and the repository
	// each one is pushed from, none of which can change while the discobox
	// exists. Every attached client in this invocation shares it. See
	// push_auto.go.
	pushMu    sync.Mutex
	pushCache map[string]*pushTargets
	// pushInFlight counts transfers that have started and cannot be
	// interrupted, so a front end can wait for them on the way out rather than
	// ending one between receive-pack and the lease that guards it. See
	// App.waitForPushes.
	pushInFlight sync.WaitGroup
	// deliveries are the deliveries to parked discoboxes in flight, by
	// discobox, guarded by pushMu, so a second attach to the same one joins
	// the first instead of pushing the same refs beside it. See
	// push_attach.go.
	deliveries map[string]*delivery
}

// commandName is the name this binary was invoked as, which is what every
// example, usage line, and generated completion script calls it.
//
// There is more than one, because Homebrew refuses to link two formulae that
// install the same file: the beta channel installs the same binary as
// `discobox-beta` so it can sit beside a stable `discobox` (ADR 0105, renamed
// from `discobox-dev` by ADR 26-11-16-249). One build, several names, and none
// is knowable until it runs — so this reads argv[0] rather than a linker
// stamp.
//
// Anything that is not a discobox name is one: a `go test` binary, `go run`'s
// temporary file, a copy someone renamed. Those get the real name back, so that
// output stays what a reader expects and does not depend on where the binary
// happens to live.
func commandName() string {
	name := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
	if name == "discobox" || strings.HasPrefix(name, "discobox-") {
		return name
	}
	return "discobox"
}

func NewRootCommand() *cobra.Command {
	cmd, _ := newRootCommand(true)
	return cmd
}

func init() {
	// Preserve command registration order in help. Set Cobra's process-wide
	// option before any goroutine can build or use a command tree.
	cobra.EnableCommandSorting = false
}

// newRootCommand is NewRootCommand with the App it wired, so a test can ask the
// app about the tree it is part of. The offline reference excludes user tools
// so constructing it neither reads local declarations nor exports their text.
func newRootCommand(includeUserTools bool) (*cobra.Command, *App) {
	app := &App{autoStart: autoStartServerAuto, sandboxConfigPath: "/etc/discobox/sandbox.json"}
	var showVersion bool
	name := commandName()
	cmd := &cobra.Command{
		Use:   name + " [flags]",
		Short: "Discobox command line client",
		Long: fmt.Sprintf(`Discobox runs coding agents in isolated sandboxes on this machine.

Make a discobox with "%[1]s run":

  %[1]s run . 'fix the failing tests'
  %[1]s run -H codex -d . 'fix the failing tests'

With no command it shows this help. Open the console with "%[1]s console".
See "%[1]s run --help" for everything run takes.`, name),
		SilenceUsage:  true,
		SilenceErrors: true,
		// The flags in front of a subcommand are parsed by the command they
		// were written on, which is the only way the ones whose own flag
		// parsing is off ever see them. cobra's default hands every flag,
		// wherever it stood, to the command it finally found; for `cp`,
		// `tools ssh` and `pull` that command parses none of them, so
		// `discobox --server ... cp` silently talked to the default endpoint
		// instead — and cannot simply parse them itself, since after the
		// command name they are scp's, ssh's and git's own (`-o` is one flag
		// on this CLI and another on all of those).
		TraverseChildren: true,
		// What rootArgs suggests a misspelled command from. Cobra fills this
		// in when it makes the suggestions itself, which under
		// TraverseChildren it does not.
		SuggestionsMinimumDistance: 2,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			app.errOut = cmd.ErrOrStderr()
			flags := cmd.Root().PersistentFlags()
			if err := app.selectBearerSource(flags.Changed("token"), flags.Changed("token-file")); err != nil {
				return err
			}
			if showVersion && cmd == cmd.Root() {
				return nil
			}
			if cmd.Parent() == cmd.Root() {
				switch cmd.Name() {
				case "run", "attach", "start", "console", "tui", "push", "configure":
					explicit := cmd.Flags().Changed("git-credentials") || cmd.Root().Flags().Changed("git-credentials")
					policy := app.gitCredentials
					if old := cmd.Flags().Lookup("lend-git-credentials"); old != nil && old.Changed {
						if explicit {
							return fmt.Errorf("--lend-git-credentials and --git-credentials cannot be used together")
						}
						explicit = true
						policy = sandboxcreate.GitCredentialsAsk
						if old.Value.String() == "true" {
							policy = sandboxcreate.GitCredentialsLend
						}
					}
					ctx := cmd.Context()
					if explicit {
						ctx = context.WithValue(ctx, gitCredentialOverrideKey{}, policy)
					}
					ctx, err := resolveGitCredentials(ctx)
					if err != nil {
						return err
					}
					// A program driving the command is asked its questions,
					// never git's own (ADR 26-12-03-272 §3).
					if !canAskInline(cmd) || machineRequested(cmd) {
						ctx = sandboxgit.WithNoninteractive(ctx)
					}
					cmd.SetContext(ctx)
				}

			}
			if err := refuseRootOnlyArguments(cmd, args); err != nil {
				return err
			}
			if err := app.validate(); err != nil {
				return err
			}
			if err := app.resolveServerName(serverChosen(cmd)); err != nil {
				return err
			}
			return nil
		},
		// The words a bare `discobox` is given are refused, so nothing below
		// has any to consider.
		Args: rootArgs,
		// Bare `discobox` is never a run: that is `discobox run` and nothing
		// else, so the only way to make a discobox is to name the command that
		// does (ADR 26-09-25-027).
		RunE: func(cmd *cobra.Command, _ []string) error {
			if showVersion {
				return app.printVersion(cmd)
			}
			return cmd.Help()
		},
	}
	cmd.Flags().Var(&app.gitCredentials, "git-credentials", "Git credential `strategy`: ask, lend, or local; overrides git.credentials in client.yaml (default ask)")
	cmd.PersistentFlags().StringVar(&app.serverURL, "server", envOrDefault(serverEnv, endpoint.DefaultEndpoint()), "connect to `SERVER`, an endpoint or a server's name as \"discobox admin api serve\" lists it; defaults to the primary \"discobox admin remote primary\" set, and to the local server when none is")
	// Its default is said in words: the endpoint it resolves to is this
	// machine's socket path, which is noise in help.
	cmd.PersistentFlags().Lookup("server").DefValue = ""
	// A client has to be told the same relays as the server it dials. An
	// address carries a peer ID and nothing else, so a server moved off n0's
	// public relays does not move its clients with it (ADR 0096 §6 on server
	// configuration).
	cmd.PersistentFlags().StringVar(&app.irohRelayURLs, "iroh-relay", envOrDefault("DISCOBOX_IROH_RELAY_URLS", ""), "Comma-separated iroh relay servers to use instead of the public ones; must match the server's")
	// Transport knobs few people need: they keep working, and help does not
	// offer them (ADR 26-11-04-204 §1).
	_ = cmd.PersistentFlags().MarkHidden("iroh-relay")
	// An iroh connection fails in layers and reports only the top one. This
	// prints each layer as it happens — the socket, the relay, the dial, the
	// stream — plus iroh's own tracing at the same level. `discobox admin
	// server status` answers the same question after the fact; this one answers
	// it for the command that is failing.
	cmd.PersistentFlags().StringVar(&app.irohLogLevel, "iroh-log", envOrDefault(endpoint.IrohLogEnv, ""), "Log the iroh transport as it connects: off, error, warn, info, debug, or trace")
	_ = cmd.PersistentFlags().MarkHidden("iroh-log")
	// Long form only: -p is run's prompt, and a persistent -p here would be
	// run's too.
	// The supported way for a program to pick the project per call: a host
	// tool that drives the CLI passes it on each invocation, so help and the
	// CLI reference offer it.
	cmd.PersistentFlags().StringVar(&app.projectID, "project", envOrDefault("DISCOBOX_PROJECT", defaultProjectAlias), "run against the project with this `ID`; defaults to DISCOBOX_PROJECT, and to \"default\", your default project, when that is unset")
	// Its default is said in words: one taken from DISCOBOX_PROJECT is this
	// shell's, and would differ between help and the CLI reference.
	cmd.PersistentFlags().Lookup("project").DefValue = ""
	// Not a chdir: nothing about this invocation's working directory changes.
	cmd.PersistentFlags().StringVar(&app.token, "token", os.Getenv("DISCOBOX_TOKEN"), "bearer `TOKEN` for API requests")
	cmd.PersistentFlags().StringVar(&app.tokenFile, "token-file", os.Getenv("DISCOBOX_TOKEN_FILE"), "Read the API bearer from this file for each request (overrides an environment token)")
	// A default taken from DISCOBOX_TOKEN is a credential, never printed.
	cmd.PersistentFlags().Lookup("token").DefValue = ""
	cmd.PersistentFlags().StringVarP(&app.output, "output", "o", "table", "output `FORMAT`: table or json")
	cmd.PersistentFlags().BoolVar(&app.debug, "debug", false, "print HTTP requests and the git commands run on this machine")
	app.color = colorAuto
	cmd.PersistentFlags().Var(&app.color, "color", "set color `WHEN` to auto, always, or never")
	cmd.PersistentFlags().Var(&app.autoStart, "auto-start-server", "Whether to start a local server when the endpoint is unavailable: true, false, or auto (the build and environment default, off for a development build)")
	cmd.PersistentFlags().Lookup("auto-start-server").NoOptDefVal = string(autoStartServerTrue)
	_ = cmd.PersistentFlags().MarkHidden("auto-start-server")
	// The root's own flag rather than the one cobra adds for a Version: cobra
	// prints that from a template, and the server's half of the answer is a
	// request. The spelling is cobra's, -v included, so nothing that asked
	// before has to ask differently now.
	cmd.Flags().BoolVarP(&showVersion, "version", "v", false, "print the client and server versions")
	_ = cmd.RegisterFlagCompletionFunc("project", app.completeProjects)

	// What help lists, by group (ADR 26-11-04-204 §1). A spelling kept working
	// but not taught is a hidden second registration.
	for _, group := range rootCommandGroups {
		cmd.AddGroup(group)
	}
	cmd.AddCommand(inGroup("basic", app.newRunCommand()))
	cmd.AddCommand(inGroup("basic", app.newListCommand()))
	cmd.AddCommand(inGroup("basic", app.newAttachCommand()))
	cmd.AddCommand(inGroup("basic", app.newExecCommand()))
	for _, action := range sandboxLifecycles {
		cmd.AddCommand(inGroup("basic", app.newLifecycleCommand(action)))
	}
	cmd.AddCommand(inGroup("basic", app.newRemoveCommand()))
	cmd.AddCommand(inGroup("basic", app.newProtectCommand()))
	cmd.AddCommand(inGroup("basic", app.newUnprotectCommand()))
	cmd.AddCommand(inGroup("basic", app.newRenameCommand()))
	cmd.AddCommand(inGroup("basic", app.newTagCommand()))
	cmd.AddCommand(inGroup("automation", app.newSendCommand()))
	cmd.AddCommand(inGroup("automation", app.newSendKeyCommand()))
	cmd.AddCommand(inGroup("automation", app.newCaptureCommand()))
	cmd.AddCommand(inGroup("automation", app.newWaitCommand()))
	cmd.AddCommand(inGroup("automation", app.newEventsCommand()))
	cmd.AddCommand(inGroup("automation", app.newProvisionCommand()))
	cmd.AddCommand(inGroup("automation", app.newAdoptCommand()))
	cmd.AddCommand(inGroup("automation", app.newAPIAccessCommand()))
	cmd.AddCommand(inGroup("automation", app.newReleaseCommand()))
	cmd.AddCommand(inGroup("interface", app.newConsoleCommand()))
	cmd.AddCommand(inGroup("interface", app.newNotifyCommand()))
	cmd.AddCommand(inGroup("files", app.newCPCommand()))
	cmd.AddCommand(inGroup("files", app.newPushCommand()))
	cmd.AddCommand(inGroup("files", app.newPullCommand()))
	cmd.AddCommand(inGroup("files", app.newManagedSkillsCommand()))
	cmd.AddCommand(inGroup("files", app.newProxyCommand()))
	cmd.AddCommand(inGroup("files", app.newToolsCommand(includeUserTools)))
	cmd.AddCommand(inGroup("resources", app.newRootPoolCommand()))
	cmd.AddCommand(inGroup("resources", app.newSecretCommand()))
	cmd.AddCommand(inGroup("resources", app.newTrustCommand()))
	cmd.AddCommand(inGroup("setup", app.newConfigureCommand()))
	cmd.AddCommand(inGroup("setup", newHostSkillCommand()))
	cmd.AddCommand(inGroup("setup", app.newAdminCommand()))
	cmd.AddCommand(inGroup("other", app.newCompletionCommand()))
	cmd.AddCommand(inGroup("other", app.newVersionCommand()))
	cmd.SetHelpCommandGroupID("other")
	// tui is the console's earlier name: it still opens it, and nothing lists
	// or teaches it.
	cmd.AddCommand(hiddenSpelling("tui", app.newConsoleCommand()))
	cmd.AddCommand(hiddenSpelling("ps", app.newListCommand()))
	cmd.AddCommand(hiddenSpelling("shell", app.newExecCommand()))
	cmd.AddCommand(hiddenSpelling("id", app.newIDCommand()))
	app.installHelp(cmd)
	for _, child := range cmd.Commands() {
		switch child.Name() {
		case "run", "attach", "start", "console", "tui", "push", "configure":
			child.Flags().Var(&app.gitCredentials, "git-credentials", "Git credential `strategy`: ask, lend, or local; overrides git.credentials in client.yaml (default ask)")
		}
	}
	return cmd, app
}

// rootArgs refuses the words that follow a bare `discobox`, which are never a
// prompt and never anything else this command can run.
//
// Words after the bare command are not a prompt. Taking them as one (ADR 0089,
// superseded by ADR 0100) makes every subcommand name one typo away from a
// sandbox: `discobox lst` would create a discobox prompted "lst" rather than
// saying what was misspelled. Nothing can tell a typo from the first word of a
// prompt — a prompt is words — so a prompt goes after `run`, where the name in
// front of it says what the words are (ADR 26-09-25-027).
//
// The word that named no command is reported here rather than by cobra, whose
// own check runs from Find and so not at all under TraverseChildren. Two kinds
// of word arrive, and they are told different things. A word past a `--` is a
// prompt written the way run's help teaches with the name left out, and is
// answered with `run`. Anything else is a command that does not exist, and is
// answered with the ones it was near.
func rootArgs(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	if cmd.ArgsLenAtDash() == 0 {
		return wordsAreNotAPrompt(cmd, args)
	}
	suggestions := ""
	if found := cmd.SuggestionsFor(args[0]); len(found) > 0 {
		suggestions = "\n\nDid you mean this?\n\t" + strings.Join(found, "\n\t")
	}
	return fmt.Errorf("unknown command %q for %q%s", args[0], cmd.CommandPath(), suggestions)
}

func wordsAreNotAPrompt(cmd *cobra.Command, words []string) error {
	return fmt.Errorf("%s takes no arguments; a prompt goes after run's SOURCE: %s run . %q", cmd.CommandPath(), cmd.Root().Name(), strings.Join(words, " "))
}

// commandWords is the command's name as it was typed, for putting back into a
// sentence a `--` split in half.
//
// The name is `CalledAs` rather than `Name` because the alias is what stands in
// the words — and it is the alias that reads like one of them: `c`, `r`,
// `init`, `ps` and `scp` are all commands here. Cobra fills `CalledAs` in for
// the command it ends at only, so a parent reached by an alias (`t` for
// `tools`) is still named canonically, and a flag written after the command
// name is not here at all — this is what reached the command, and its own flags
// were parsed out of it. Both are a word out of place in a line the reader can
// see their own sentence in, rather than a wrong answer, and neither is
// reachable from inside cobra's dispatch: what was actually typed is gone by
// the time any hook runs.
func commandWords(cmd *cobra.Command) []string {
	words := strings.Fields(strings.TrimPrefix(cmd.CommandPath(), cmd.Root().Name()))
	if called := cmd.CalledAs(); called != "" && len(words) > 0 {
		words[len(words)-1] = called
	}
	return words
}

// refuseRootOnlyArguments refuses the words written in front of a subcommand,
// which mean nothing there. They are a silent failure rather than a wrong
// answer, which is why they are worth a check of their own.
//
// A `--` in front of a subcommand ends the root's flags, and cobra's scan for
// the command name does not stop at one — it reads `--` as a flag awaiting a
// value, eats the word after it, and carries on looking. So `discobox --
// please run the tests` finds `run` in the middle of a sentence and creates a
// discobox prompted "the tests". What gives it away is that the root parsed a
// positional word while a subcommand was found, which nothing else does: the
// words in front of a command name are only ever this. They get the same answer
// `discobox -- fix the tests` gets, reassembled from the root's leftovers, the
// command path, and what reached the command.
//
// `version` carries its own PersistentPreRunE and so does not reach this, on
// purpose: what somebody diagnosing a broken environment asks first is what
// they are running, and printing it is not something a smuggled word can spoil.
func refuseRootOnlyArguments(cmd *cobra.Command, args []string) error {
	root := cmd.Root()
	if cmd == root {
		// rootArgs has already refused anything there is to refuse here.
		return nil
	}
	if words := root.Flags().Args(); len(words) > 0 {
		return wordsAreNotAPrompt(root, slices.Concat(words, commandWords(cmd), args))
	}
	return nil
}

func (a *App) addQuietFlag(cmd *cobra.Command) {
	cmd.Flags().BoolVarP(&a.quiet, "quiet", "q", false, "Only display resource IDs")
}

func (a *App) validate() error {
	switch a.output {
	case "table", "json":
	default:
		return fmt.Errorf("unsupported output format %q; expected table or json", a.output)
	}
	leaderKey, err := keys.NormalizeLeader(os.Getenv(keys.LeaderEnv))
	if err != nil {
		// Resolved once, for every command, rather than at the attach that
		// happens to need it: a leader the environment spells wrong is worth
		// hearing about before a terminal has been handed over.
		return fmt.Errorf("%s: %w", keys.LeaderEnv, err)
	}
	a.leaderKey = leaderKey
	return nil
}

// leader is the prefix key this invocation reserves, as a Bubble Tea key name.
//
// One key covers both terminals discobox shows you — the launcher's panes and a
// plain attach — so there is one thing to learn and one thing to change when it
// collides with what you run inside a sandbox.
func (a *App) leader() string {
	if a.leaderKey == "" {
		return keys.DefaultLeader
	}
	return a.leaderKey
}

func (a *App) projectIDValue() (string, error) {
	projectID := strings.TrimSpace(a.projectID)
	if projectID == "" {
		return "", errMissingProject
	}
	return projectID, nil
}

func (a *App) apiClient() (*apiclientgen.Client, error) {
	baseURL, client, err := a.httpClient()
	if err != nil {
		return nil, err
	}
	return newServerAPIClient(baseURL, client)
}

func (a *App) httpClient() (string, *http.Client, error) {
	return a.httpClientWithAutoStart(shouldAutoLaunchServer(a.autoStart))
}

// shouldAutoLaunchServer reports whether this invocation may start a server for
// itself. --auto-start-server is the last word when it names one: "true" or
// "false" is the per-invocation override, and nothing about how the binary was
// built or what the environment says outranks somebody typing it. "auto" —
// what an invocation that never passes the flag gets — leaves the build and
// the environment's own answer standing (autoLaunchConfigured).
func shouldAutoLaunchServer(autoStart autoStartServer) bool {
	switch autoStart {
	case autoStartServerTrue:
		return true
	case autoStartServerFalse:
		return false
	default:
		return autoLaunchConfigured()
	}
}

// httpClientWithAutoStart is the client that reaches --server, autolaunching
// it first when autoStart says so.
//
// The client is built once and every caller shares it. What it is built from —
// the resolved server, the token, --debug — is settled for the App's life, and
// what it holds is not free to rebuild: its idle connections, which over iroh
// are streams on the endpoint's one connection to the peer. A client per
// request leaves every earlier one's idle streams open on that connection
// until they time out, and a console asking every two seconds keeps dozens of
// them open for nothing.
//
// A failure is not kept, for the reason resolveServerAddress gives.
func (a *App) httpClientWithAutoStart(autoStart bool) (string, *http.Client, error) {
	if a.madeFrom != nil {
		a.madeFrom.aimedElsewhere.Store(true)
	}
	parsed := a.serverEndpoint()
	if autoStart && parsed.AutoLaunchable() {
		if err := a.ensureLocalServerOnce(); err != nil {
			return "", nil, err
		}
	}
	a.clientMu.Lock()
	defer a.clientMu.Unlock()
	if a.client != nil {
		return a.clientBaseURL, a.client, nil
	}
	resolved, err := a.resolvedServer()
	if err != nil {
		return "", nil, err
	}
	if err := configureIrohForEndpoint(resolved, a.irohRelayURLs, a.irohLogLevel); err != nil {
		return "", nil, err
	}
	baseURL, client, err := endpoint.HTTPClient(resolved, http.DefaultTransport)
	if err != nil {
		return "", nil, err
	}
	// Innermost, so it sees the server's bytes as they arrive, whatever the
	// layers above do with the body.
	var transport http.RoundTripper = silenceTransport{base: client.Transport}
	if a.debug {
		transport = debugTransport{
			out:  a.errOut,
			base: transport,
		}
	}
	if !a.preserveHTTPErrorResponses {
		transport = textPlainErrorTransport{base: transport}
	}
	if strings.TrimSpace(a.token) != "" || a.tokenFile != "" {
		transport = requestHeaderTransport{
			token:     a.token,
			tokenFile: a.tokenFile,
			base:      transport,
		}
	}
	// Outermost, so everything underneath is marked before it reaches a caller:
	// the dial, the relay, a connection lost mid-request. There is no shortcut
	// to http.DefaultClient any more — an unmarked client would be a request
	// whose failure cannot be told from any other in the process.
	transport = serverTransport{
		base: transport,
	}
	a.client, a.clientBaseURL = &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if (a.tokenFile != "" || a.token != "") &&
				(req.URL.Host != via[0].URL.Host || req.URL.Scheme != via[0].URL.Scheme) {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}, baseURL
	return a.clientBaseURL, a.client, nil
}

// serverTransport marks what the control-plane transport could not do as this
// client's own failure.
//
// A *url.Error means the request never completed, and nothing in its shape says
// which endpoint it was for: `admin server stage` failing to download a release
// asset produces exactly the same type, and a local listener that will not bind
// produces the *net.OpError underneath it. Telling either of those to go and
// diagnose the control plane sends the reader after a server that is answering
// perfectly. The mark is the discriminator, and it belongs here because this is
// the layer that knows whose transport this is. See withUnreachableServerHint.
type serverTransport struct {
	base http.RoundTripper
}

func (t serverTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(req)
	if err != nil {
		// A plain-text error response is one the server answered, turned into
		// an error further down the chain: marking it would tell somebody to
		// diagnose a connection that worked.
		var answered *plainStatusError
		if errors.As(err, &answered) {
			return nil, err
		}
		return nil, serverUnreachable{err: err}
	}
	return resp, nil
}

// serverUnreachable is that mark. It carries the transport's own error and
// nothing of its own, so what a reader sees is unchanged and errors.Is still
// finds the syscall underneath.
type serverUnreachable struct {
	err error
}

func (e serverUnreachable) Error() string { return e.err.Error() }

func (e serverUnreachable) Unwrap() error { return e.err }

// Timeout forwards what the transport said about itself. url.Error.Timeout()
// asks its own Err, so a mark that did not answer this would make every
// control-plane timeout report net.Error.Timeout() as false: wrapping an error
// must not change what it says about itself.
func (e serverUnreachable) Timeout() bool {
	var timeout net.Error
	return errors.As(e.err, &timeout) && timeout.Timeout()
}

// gitServerURL is the base URL git commands address the server through, along
// with the func that releases it.
//
// git only speaks URLs, so a unix socket or named pipe endpoint has to be
// bridged: the returned URL is a loopback proxy onto the same local server the
// API client uses. An http(s) endpoint is already addressable and is returned
// as-is, with nothing to release.
func (a *App) gitServerURL(ctx context.Context) (string, func(), error) {
	resolved, err := a.resolvedServer()
	if err != nil {
		return "", nil, err
	}
	if resolved.DirectlyDialable() {
		return resolved.Value, func() {}, nil
	}
	proxy, err := endpoint.StartLoopbackProxy(ctx, resolved)
	if err != nil {
		return "", nil, err
	}
	return proxy.BaseURL(), func() { _ = proxy.Close() }, nil
}

// serverResolveTimeout bounds looking up a name --server gave. A resolver
// that has not answered by then will not, and the command should say so
// rather than sit on it.
const serverResolveTimeout = 10 * time.Second

// resolvedServer is --server with its transport settled, for a caller with no
// context to lend: the lookup gets serverResolveTimeout of its own.
//
// Anything working to a bound — every path that spans servers — calls
// resolveServerAddress with the context carrying that bound instead, so the lookup is
// inside it and an interrupt reaches it.
func (a *App) resolvedServer() (endpoint.Endpoint, error) {
	ctx, cancel := context.WithTimeout(context.Background(), serverResolveTimeout)
	defer cancel()
	return a.resolveServerAddress(ctx)
}

// resolveServerAddress is --server with its transport settled: what is dialed.
// A name is looked up under the context of whoever asks (ADR 0116 §1), and an
// answer is kept, so nothing asks DNS twice in one command.
//
// A failure is not kept. The context it failed under belongs to that caller —
// a listing's bound, an interrupt — and says nothing about the name, while an
// App outlives the command that first asked: the launcher holds one per
// registered server for the life of the window, so a remembered failure would
// be a server that never comes back however healthy DNS became, with the
// thirty-second retry reading the cached error instead of asking.
func (a *App) resolveServerAddress(ctx context.Context) (endpoint.Endpoint, error) {
	a.resolveMu.Lock()
	defer a.resolveMu.Unlock()
	if a.resolveDone {
		return a.resolved, nil
	}
	resolved, err := endpoint.Resolve(ctx, a.serverURL)
	if err != nil {
		return endpoint.Endpoint{}, err
	}
	a.resolved, a.resolveDone = resolved, true
	return a.resolved, nil
}

// serverEndpoint parses --server so callers can ask what the endpoint supports
// rather than pattern-matching its scheme. A malformed endpoint answers "no" to
// every capability; the error itself surfaces from the call that goes on to use
// the endpoint, where it can say what failed.
func (a *App) serverEndpoint() endpoint.Endpoint {
	parsed, err := endpoint.Parse(a.serverURL)
	if err != nil {
		return endpoint.Endpoint{}
	}
	return parsed
}

// ensureLocalServerOnce autolaunches a server for this invocation, at most
// once.
//
// Starting one is a startup step, not something to reach for again every time a
// request fails. Anything that retries — a terminal attach reconnecting, a
// watch loop — asks for a client on every pass, and each of those asks would be
// a fresh chance to launch a server. A command that outlived its server would
// spend the rest of its life spawning replacements: one every few seconds, each
// of them losing the race for the data directory's singleton lock and exiting,
// for as long as the command ran. A server that was up and went away is a thing
// to report, not to paper over.
//
// Only the caller that made the attempt is told how it went. A later one is not
// handed a failure it did not cause and cannot act on; it goes on to dial the
// endpoint, where a server that never started shows up as the connection error
// it is.
func (a *App) ensureLocalServerOnce() error {
	var attempted bool
	var err error
	a.autoLaunchOnce.Do(func() {
		attempted = true
		err = a.ensureLocalServer(context.Background())
	})
	if !attempted {
		return nil
	}
	return err
}

func (a *App) ensureLocalServer(ctx context.Context) error {
	expectedVersion, err := a.serverResolver(nil).expectedVersion(ctx)
	if err != nil {
		return err
	}
	// One line for the whole start, rewritten in place and taken back down
	// before the command that wanted the server writes anything of its own.
	// A line per phase would leave a first run five of them scrolled above
	// output that had nothing to do with them.
	progress := a.serverStartupLine()
	shownWarnings := make(map[string]bool)
	started, err := endpoint.EnsureRunning(ctx, endpoint.LaunchOptions{
		Endpoint: a.serverURL,
		// Resolved only if a server actually has to be started, because
		// resolving one can mean downloading it (ADR 0099) — and a machine
		// whose server is already running, or a development build with no
		// server to download, must not pay for that to find out.
		Command: func(ctx context.Context) (endpoint.Command, error) {
			progress.set("Preparing the local server")
			server, err := a.resolveServer(ctx, func(report serverstage.Progress) {
				progress.set(serverStageText(report))
			})
			if err != nil {
				return endpoint.Command{}, err
			}
			// Between resolving the server and starting it, so the pools it
			// brings up load the images from disk rather than pulling them
			// (ADR 0113) — and, because EnsureRunning resolves before it stops
			// an older server, while that server is still answering.
			a.stageServerImages(ctx, progress, server.path)
			return endpoint.Command{Path: server.path, Install: func() (string, error) {
				return a.serverResolver(nil).runPath(server)
			}}, nil
		},
		Env:             localServerEnv(a.serverURL),
		ExpectedVersion: expectedVersion,
		OnProgress: func(status health.Status) {
			for _, warning := range status.Warnings {
				if progress != nil && !shownWarnings[warning] {
					progress.print("Warning: %s", terminalSafe(warning))
					shownWarnings[warning] = true
				}
			}
			if status.Waiting() {
				progress.set(serverStartupText(status))
			}
		},
	})
	progress.clear()
	if err != nil {
		return err
	}
	if started {
		// A server started this way outlives the command that wanted it, which
		// is the point and also something the user did not ask for. Say that it
		// happened, where its output went — it has no terminal, so the file is
		// the only place it exists — and how to undo it. A caller that found one
		// already up says nothing.
		a.notify("started the discobox server in the background (logs: discobox admin server logs; stop it with: discobox admin server shutdown)")

	}
	return nil
}

// stageServerImages stages the images the server about to start runs,
// narrating on the launch line.
//
// A failure costs the head start and nothing else (ADR 0069): the images are
// pulled when a pool first needs one, which is where they came from before any
// of this, and a registry that is briefly down must not stop a server from
// starting. So it is said, once, on a line that stays, and the launch goes on.
func (a *App) stageServerImages(ctx context.Context, progress *statusLine, server string) {
	progress.set("Checking images for the local server")
	resolver := a.serverResolver(nil)
	resolver.onImageProgress = func(report imagecache.Progress) {
		progress.set(imagesStageText(report))
	}
	if _, err := resolver.stageImages(ctx, server); err != nil && progress != nil {
		progress.print("could not download the images discobox runs, so each is downloaded when first needed: %v", err)
	}
}

// serverStartupLine is where a launch narrates, or nothing when there is
// nowhere to narrate to. --quiet asked for identifiers and nothing else, and a
// status line is the "nothing else".
//
// A nil line is the no-op: every statusLine method takes one, so the launch
// path has no reporting to switch on.
func (a *App) serverStartupLine() *statusLine {
	if a.quiet || a.errOut == nil {
		return nil
	}
	return newStatusLine(a.errOut, a.color)
}

// serverStartupText says what the server this CLI just launched is doing.
//
// Starting one can take a while on a first run — a database to migrate, a
// registry to reach for the built-in harness images — and were the whole of
// that silent, the only two outcomes a user would see are a prompt that comes
// back late and a timeout that explains nothing.
//
// The shape is the window's, and so is the grammar: sentence case, and the
// phase after a colon as a detail of the one thing being narrated rather than a
// second thing alongside it. One first run draws three of these on this one
// line — the server downloading (serverStageText), the server starting, the
// images staging (stageLine) — and three ways of writing the same sentence read
// as three unrelated programs taking turns. A server that reports no phase says
// only what it is, because "Starting server: starting" is the same word twice.
//
// A server upgrading pools has started, and says how many pools it is waiting
// on: progress of its own, not a step of starting. When some of them have
// failed, the line shows the first one's error (ADR 26-12-02-231), and how
// many have one, before it rather than after, so a narrow line cuts the error
// and not the count. A pool still on its way is in the log only.
func serverStartupText(status health.Status) string {
	if status.UpgradingPools() {
		if status.PoolsUpgrading <= 0 {
			return "Upgrading pools"
		}
		if len(status.PoolErrors) == 0 {
			return fmt.Sprintf("Upgrading pools: %d left (`discobox admin server logs` says which)", status.PoolsUpgrading)
		}
		failing := ""
		switch n := len(status.PoolErrors); {
		case n >= health.MaxPoolErrors && status.PoolsUpgrading > n:
			failing = fmt.Sprintf(", at least %d failing", n)
		case n > 1:
			failing = fmt.Sprintf(", %d failing", n)
		}
		first := status.PoolErrors[0]
		return fmt.Sprintf("Upgrading pools: %d left%s; %s: %s",
			status.PoolsUpgrading, failing, terminalSafe(first.Pool), terminalSafe(first.Error))
	}
	if phase := strings.TrimSpace(status.Phase); phase != "" {
		return "Starting server: " + phase
	}
	return "Starting server"
}

// notify writes one line about something done on the user's behalf.
func (a *App) notify(text string) {
	if a.quiet || a.errOut == nil {
		return
	}
	fmt.Fprintln(a.errOut, text)
}

// localServerEnv configures the server this CLI launches for itself. It listens
// on the endpoint the CLI is about to dial and nothing else: an autolaunched
// server is this user's, and opening a TCP port on their machine is not
// something running `discobox` should imply. An operator who needs HTTP names it
// in DISCOBOX_SERVER_LISTEN and runs the server themselves.
//
// The launch does not always inherit the rest of this process's environment:
// on Linux the server runs as a systemd user unit, which starts from the user
// manager's environment and in the home directory. So what the list below names
// is all the unit sees of this shell, and it is a chosen list, not every
// setting the server can read. It includes the configuration file the shell
// names and the XDG directories the server's default paths are resolved under,
// so a server autolaunched from a shell that set them reads the server.yaml,
// and uses the directories, that `admin server` from that shell would. The
// file is made absolute for the same reason `admin server --config-file` makes
// its own so: a relative one would name a different file from the unit's
// working directory.
func localServerEnv(listen string) []string {
	env := []string{
		"DISCOBOX_SERVER_LISTEN=" + listen,
		"DISCOBOX_SERVER=" + listen,
		// Where the autolaunch staged the server's images, so its pools load
		// them rather than pull them (ADR 0113).
		ImageCacheEnv + "=" + stagedImagesRoot(),
	}
	for _, key := range []string{
		// Preserve server routing independently from pool mode. Inherit mode
		// resolves these only when selected; explicit/direct pools ignore them.
		"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy",
		"ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR",
		"DISCOBOX_POOLS_PROXY_MODE", "DISCOBOX_POOLS_PROXY_HTTP", "DISCOBOX_POOLS_PROXY_HTTPS",
		"DISCOBOX_POOLS_PROXY_NO_PROXY", "DISCOBOX_POOLS_PROXY_CA_FILE",
		// The server resolves its own default endpoint too (its pool providers
		// hand it to guests), so it must resolve the one this CLI dials.
		endpoint.AddressEnv,
		"DATABASE_DSN",
		"DATABASE_READ_DSN",
		"DISCOBOX_CACHE_DIR",
		ServerConfigFileEnv,
		"DISCOBOX_CONFIG_DIR",
		"DISCOBOX_DATA_DIR",
		"DISCOBOX_DEFAULT_DISCOBOX_IMAGE",
		"DISCOBOX_ENCRYPTION_KEY",
		"DISCOBOX_ENV_FILE",
		// Where the server's log records go once OTEL_LOGS_EXPORTER, which
		// the OTEL_* loop below forwards, turns their export on. Without it a
		// shell that asked for the collector alone gets a server that also
		// keeps every record on its console.
		"DISCOBOX_LOG_OUTPUT",
		"DISCOBOX_STATE_DIR",
		"PATH",
		"PORT",
		"XDG_CACHE_HOME",
		"XDG_CONFIG_HOME",
		"XDG_DATA_HOME",
		"XDG_STATE_HOME",
	} {
		value, ok := os.LookupEnv(key)
		if !ok {
			continue
		}
		// Empty stays empty: that is how the server is told to read no file.
		if (key == ServerConfigFileEnv || key == "DISCOBOX_POOLS_PROXY_CA_FILE" || key == "SSL_CERT_FILE") && strings.TrimSpace(value) != "" {
			if absolute, err := filepath.Abs(strings.TrimSpace(value)); err == nil {
				value = absolute
			}
		}
		if key == "SSL_CERT_DIR" && value != "" {
			directories := filepath.SplitList(value)
			for i, directory := range directories {
				if directory == "" {
					continue
				}
				if absolute, err := filepath.Abs(directory); err == nil {
					directories[i] = absolute
				}
			}
			value = strings.Join(directories, string(os.PathListSeparator))
		}
		env = append(env, key+"="+value)
	}
	// Every encryption setting, so a server configured by the environment
	// is configured the same autolaunched: a provider, the one it moves away
	// from, and their keys (ADR 26-11-02-902 §3).
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "DISCOBOX_ENCRYPTION_") && !strings.HasPrefix(kv, "DISCOBOX_ENCRYPTION_KEY=") {
			env = append(env, kv)
		}
	}
	// Every OpenTelemetry variable, for the same reason: the exporter
	// switches alone would turn export on toward the SDK's default collector,
	// with the default sampler and resource, rather than the ones this shell
	// names.
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "OTEL_") {
			env = append(env, kv)
		}
	}
	return env
}

func (a *App) selectBearerSource(explicitToken, explicitFile bool) error {
	if explicitToken && explicitFile {
		return errors.New("--token and --token-file cannot be used together")
	}
	if explicitToken {
		a.tokenFile = ""
	}
	return nil
}

func readBearerToken(token, tokenFile string) (string, error) {
	if tokenFile == "" {
		return strings.TrimSpace(token), nil
	}
	data, err := os.ReadFile(tokenFile)
	if err != nil {
		return "", fmt.Errorf("read API token file: %w", err)
	}
	token = strings.TrimSpace(string(data))
	if token == "" {
		return "", errors.New("API token file is empty")
	}
	return token, nil
}

type requestHeaderTransport struct {
	token     string
	tokenFile string
	base      http.RoundTripper
}

func (t requestHeaderTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	token, err := readBearerToken(t.token, t.tokenFile)
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	cloned := req.Clone(req.Context())
	if token != "" {
		cloned.Header.Set("Authorization", "Bearer "+token)
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(cloned)
}

type textPlainErrorTransport struct {
	base http.RoundTripper
}

func (t textPlainErrorTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(req)
	if err != nil || resp == nil || resp.StatusCode < 400 {
		return resp, err
	}
	// A failure answered with no content type at all is plain too: a proxy
	// on the way that could not reach what it fronts answers a bare 502, and
	// handed on it is a decode error about a media type rather than a status.
	contentType := resp.Header.Get("Content-Type")
	ct, _, parseErr := mime.ParseMediaType(contentType)
	plain := contentType == "" || parseErr == nil && ct == "text/plain"
	if !plain || resp.Body == nil {
		return resp, err
	}
	body, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if readErr != nil {
		return resp, readErr
	}
	if closeErr != nil {
		return resp, closeErr
	}
	return nil, &plainStatusError{status: resp.Status, code: resp.StatusCode, body: strings.TrimSpace(string(body))}
}

// plainStatusError is a failed response whose body was plain text rather than
// the API's JSON: most often a route the server has never heard of, which a
// caller asking something newer than the server may treat as "not here".
type plainStatusError struct {
	status string
	code   int
	body   string
}

func (e *plainStatusError) Error() string {
	if e.body == "" {
		return "request failed: " + e.status
	}
	return fmt.Sprintf("request failed: %s: %s", e.status, e.body)
}

type debugTransport struct {
	out  io.Writer
	base http.RoundTripper
}

func (t debugTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	out := t.out
	if out == nil {
		out = os.Stderr
	}
	fmt.Fprintf(out, "> %s %s\n", req.Method, req.URL.Redacted())
	for name, values := range req.Header {
		for _, value := range values {
			if strings.EqualFold(name, "Authorization") {
				value = "[REDACTED]"
			}
			fmt.Fprintf(out, "> %s: %s\n", name, value)
		}
	}
	req, err := logRequestBody(out, req)
	if err != nil {
		fmt.Fprintf(out, "> body error: %v\n", err)
		return nil, err
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(req)
	if err != nil {
		fmt.Fprintf(out, "< error: %v\n", err)
		return nil, err
	}
	fmt.Fprintf(out, "< %s\n", resp.Status)
	// A 101 hands the connection itself back as resp.Body, and the websocket
	// client takes it over by asserting io.ReadWriteCloser. Wrapping it fails
	// that assertion — every attach under --debug dies with "101 Switching
	// Protocols" — and would dump binary frames into the log besides.
	if resp.StatusCode == http.StatusSwitchingProtocols {
		return resp, nil
	}
	if resp.Body != nil && resp.Body != http.NoBody {
		fmt.Fprintln(out, "< body:")
		resp.Body = &debugBody{out: out, base: resp.Body}
	}
	return resp, nil
}

func logRequestBody(out io.Writer, req *http.Request) (*http.Request, error) {
	// This request lends a real credential. Even --debug must never read or
	// render its body; the body still goes to the transport unchanged.
	if req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/sandboxes/") && strings.Contains(req.URL.Path, "/sources/") && strings.HasSuffix(req.URL.Path, "/pull") {
		fmt.Fprintln(out, "> body: [REDACTED Git credential]")
		return req, nil
	}

	if req.Body == nil || req.Body == http.NoBody {
		return req, nil
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return req, err
	}
	if err := req.Body.Close(); err != nil {
		return req, err
	}
	cloned := req.Clone(req.Context())
	cloned.Body = io.NopCloser(bytes.NewReader(body))
	cloned.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
	cloned.ContentLength = int64(len(body))
	if len(body) > 0 {
		fmt.Fprintln(out, "> body:")
		_, _ = out.Write(body)
		if body[len(body)-1] != '\n' {
			fmt.Fprintln(out)
		}
	}
	return cloned, nil
}

type debugBody struct {
	out       io.Writer
	base      io.ReadCloser
	wroteBody bool
	lastByte  byte
}

func (b *debugBody) Read(p []byte) (int, error) {
	n, err := b.base.Read(p)
	if n > 0 {
		_, _ = b.out.Write(p[:n])
		b.wroteBody = true
		b.lastByte = p[n-1]
	}
	return n, err
}

func (b *debugBody) Close() error {
	if b.wroteBody && b.lastByte != '\n' {
		fmt.Fprintln(b.out)
	}
	return b.base.Close()
}

func envOrDefault(key, defaultValue string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return defaultValue
}
