package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/pkg/agentsummary"
	"github.com/discobox-ai/discobox/pkg/requestprogress"

	tea "charm.land/bubbletea/v2"
	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/gitunborn"
	"github.com/discobox-ai/discobox/cli/internal/keys"
	"github.com/discobox-ai/discobox/cli/internal/origin"
	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
	"github.com/discobox-ai/discobox/cli/internal/sandboxgit"
	"github.com/discobox-ai/discobox/cli/internal/tui"
	"github.com/discobox-ai/discobox/internal/hostid"
	"github.com/discobox-ai/discobox/internal/originkey"
	"github.com/discobox-ai/discobox/pkg/provisionspec"
	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
	"github.com/discobox-ai/discobox/pkg/sourceref"
	"github.com/discobox-ai/discobox/pkg/tools"
	"github.com/discobox-ai/x/gitutil"
)

// newConsoleCommand opens the console: one full-screen window that opens on
// the project's sandboxes, with a prompt for a new one a press of Esc away —
// and in that prompt when there are none yet.
//
// "tui", its earlier name, is a hidden second registration of it, so it keeps
// working without being offered (hiddenSpelling).
func (a *App) newConsoleCommand() *cobra.Command {
	var leaderFlag string
	cmd := &cobra.Command{
		Use:     "console",
		Aliases: []string{"c"},
		Short:   "Open the discobox console",
		Long: `Open the console.

The window opens on the list of discoboxes you already have, the first one
picked out, where every action is a single letter — Enter attaches, s opens a
shell, y applies, x archives. Esc moves to the prompt, which is where the
window opens when there are no discoboxes yet: type what the discobox
should do and press Enter to run it in a new one, or press Enter on an empty
prompt to create one with nothing given to the harness. Shift-Tab there opens
"discobox run"'s options.

Attaching or opening a shell draws the discobox's terminal in the window itself.
Every key then goes to the discobox, Ctrl-C included: it is the program's, so
what you interrupt is what is running rather than the window around it. The
window's own keys are behind the leader — leader q detaches, leader m hands the
mouse over or takes it back — and the leader is Ctrl-A unless --leader or
DISCOBOX_LEADER says otherwise, worth changing when it collides with something
you run in your discoboxes. It is the same leader "discobox attach" detaches behind.

A leader is a letter with Ctrl or Alt: "b" or "ctrl+b" is Ctrl-B, and "alt+g"
(or "meta+g", "option+g") is Alt-G, for when every Ctrl letter is spoken for.
Ctrl-C is never the leader. An Alt leader reaches discobox only from a terminal
that sends Alt as Meta (an Escape before the key): on a Mac, set Terminal's
"Use Option as Meta key", or iTerm2's Option key to "Esc+".

F3 opens the harnesses — the same screen "discobox configure" opens — where a
harness is made the project default, has its files edited, or is reset to its
bundle's defaults. A discobox whose harness changed its settings or signed in
shows a green band; saving that change shares it with every discobox on the
harness.

In a terminal that resumes programs (OSC 7577), the console tells it the
command that opens it again, with the server, project and leader chosen for
this one and never a credential, so restarting that terminal brings the console back.
Quitting takes it back.

The window takes the whole terminal while it is up, and puts back what was on
screen when it exits. Press F1 for the keys, and Ctrl-C to quit once no
discobox terminal is up.`,
		Example: `  discobox console
  discobox console --leader b
  discobox console --leader alt+g
  DISCOBOX_LEADER=b discobox console`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runConsole(cmd, leaderFlag, a.consoleResumeArgv(cmd, leaderFlag))
		},
	}
	cmd.Flags().StringVarP(&leaderFlag, "leader", "l", "",
		"Prefix key for the terminal pane's own commands: a letter taken as Ctrl-that (e.g. -l b for Ctrl-B), or ctrl+ or alt+ one (e.g. -l alt+g for Alt-G); defaults to "+keys.LeaderEnv+", then a")
	return cmd
}

// runConsole starts the console. It is reached four ways — `discobox console`,
// `discobox configure`, which is the console
// opened on its harnesses screen, `discobox run`, which is it opened on one run
// (`tui.WithRun`), and `discobox attach`, which is it opened on one discobox
// (`tui.WithAttach`) — so it lives here rather than inside any one's RunE.
//
// leaderFlag is --leader, empty when it was not given: the environment's leader
// is already resolved on the App, and only an explicit flag displaces it.
//
// resume is the command that opens this window again, told to a terminal
// that resumes programs (OSC 7577, programresume.go), or nil for a window
// that is not resumed: `run`'s, which would make another discobox, and
// `configure`'s. A window opened on one box that becomes the whole console
// tells the terminal the console's instead. Leaving the window takes it back;
// a window ended by a signal, or by its terminal going away, leaves it.
//
// The window needs a terminal on stdin and stdout. Without one (a script, CI,
// `ssh host discobox console`) it refuses plainly, before asking the server
// anything, rather than leaving Bubble Tea to try /dev/tty and fail with its
// own error. `run` and `attach` check this themselves and fall back to their
// byte stream, so only `console` and `configure` ever reach this refusal.
func (a *App) runConsole(cmd *cobra.Command, leaderFlag string, resumeArgv []string, options ...tui.Option) error {
	if !canOpenWindow(cmd) {
		return fmt.Errorf("%s needs a terminal on stdin and stdout", cmd.CommandPath())
	}
	leaderKey := a.leader()
	if leaderFlag != "" {
		var err error
		if leaderKey, err = keys.NormalizeLeader(leaderFlag); err != nil {
			return err
		}
	}
	refreshClientConfigExample()
	projectID, err := a.projectIDValue()
	if err != nil {
		return err
	}
	client, err := a.apiClient()
	if err != nil {
		return err
	}
	ds, err := newAPIDataSource(cmd.Context(), a, client, projectID)
	if err != nil {
		return err
	}
	// What the command line named, which a folder with no saved filters opens
	// narrowed to (tui.Session.ServerChosen).
	ds.serverChosen = cmd.Flags().Changed("server")
	resume := a.programResume(cmd.OutOrStdout())
	consoleArgv := a.consoleResumeArgv(cmd, leaderFlag)
	options = append([]tui.Option{
		tui.WithLeader(leaderKey),
		tui.WithConsoleResume(func() string { return resume.sequence(consoleArgv) }),
	}, options...)

	// Read the once-per-project harness explainer state before the first listing.
	project, err := a.getProject(cmd.Context(), client, projectID)
	if err != nil {
		return err
	}
	if !project.HarnessChangesExplained {
		options = append(options, tui.WithHarnessChangesUnexplained())
	}
	// The window's own loop does not wait for the commands it has in flight
	// when it quits, and one of them may be a push that cannot be interrupted
	// (App.waitForPushes). Leaving without it would end a transfer between
	// receive-pack and the lease that guards it — the thing the push path is
	// careful not to do.
	defer ds.waitForPushes(cmd.ErrOrStderr())
	// Started last, just before the window takes the terminal: the guard
	// saves the terminal's state as it finds it, and a crash before this
	// point leaves nothing to put back.
	guard := startConsoleGuard()
	terminated, stopWatching := resume.watchTerminate()
	resume.report(resumeArgv)
	made, err := tui.Run(cmd.Context(), ds, options...)
	stopWatching()
	resume.settleWindow(err, terminated())
	guard.Release()
	if made != nil {
		reportRunSandbox(cmd.ErrOrStderr(), made.ID, made.Name)
	}
	return err
}

// settleWindow clears what the window reported once it has closed with err,
// when the person closed it. A window terminated (SIGTERM, which it turns into
// a quit like the person's own), killed or interrupted keeps the record: that
// is the terminal or the system ending it, not the person.
func (r *programResume) settleWindow(err error, terminated bool) {
	if terminated || errors.Is(err, tea.ErrProgramKilled) || errors.Is(err, tea.ErrInterrupted) {
		return
	}
	r.clear()
}

// canOpenWindow reports whether this invocation can put a full-screen window
// on the terminal it was run from, which is what `discobox run` and `discobox
// attach` do unless --raw says otherwise. A pipe, a script, or CI has no
// terminal to draw one on, and
// there the attach is the byte stream it always was.
func canOpenWindow(cmd *cobra.Command) bool {
	return isTerminalStream(cmd.InOrStdin()) && isTerminalStream(cmd.OutOrStdout())
}

// canAskInline reports whether `discobox run` may ask its questions on the
// terminal without a window: where to cut from, whether to carry uncommitted
// work, whether to copy a directory that is no repository. It is the window's
// own test, so a run either has a person to ask or has not — `new | cat` is
// not one, however much of a terminal its stdin and stderr are — and stderr
// besides, which is where the picker draws.
func canAskInline(cmd *cobra.Command) bool {
	return canOpenWindow(cmd) && isTerminalStream(cmd.ErrOrStderr())
}

// apiDataSource is the launcher's one seam onto the rest of the CLI. Everything
// the window does goes through here, and every action it runs is the command a
// shell would run: the interactive ones by building and executing the very same
// Cobra command, the rest through the same API client.
type apiDataSource struct {
	primaryName string

	app       *App
	client    *apiclientgen.Client
	projectID string

	// serverChosen is whether --server was given.
	serverChosen bool

	// servers is every server the window lists, the primary first, when there
	// is more than one (ADR 0116 §4). Nil with one, and on the data source
	// aimed at one server, which routes nothing.
	servers []*tuiServer

	// follow is this server's copy of its sandboxes, which its event stream
	// keeps current (ADR 26-12-03-793). One per server for the window's
	// life: the source ForServer pins to a server shares that server's, so
	// what its calls change and read is the window's copy. Nil only on a
	// source a test builds by hand, which lists on every read.
	follow *sandboxFollow
	// changed wakes the window when any server's stream moved a box
	// (ListingChanged): one channel for them all, holding at most one wake.
	changed chan struct{}

	// mu guards what each tuiServer learns as the window runs.
	mu sync.Mutex
}

// tuiServer is one server the window lists, and what the window knows about
// it: what it last said, and whether it is being asked again.
type tuiServer struct {
	*server
	// source is the data source aimed at this server: the window's own for the
	// primary, and for a registered one made the first time it is asked for
	// (sourceFor).
	source *apiDataSource
	// listing is the poll of this server's discoboxes, and requests the poll
	// of its credential requests waiting on a person (ADR 0131 §1). They are
	// two polls rather than one because the inbox is re-read on its own the
	// moment a request is answered, and the listing has no reason to be.
	listing  serverPoll[tui.Sandbox]
	requests serverPoll[tui.CredentialRequest]
	// rejections is the poll of the credentials this server's upstreams have
	// refused (ADR 0132). Its own poll, beside the inbox's, for the reason the
	// inbox has one: a server that is slow to list what is refused must not
	// hold up what is waiting on a person.
	rejections serverPoll[tui.SecretRejection]
}

// serverPoll is what one server said to one of the window's polls the last
// time it answered, and whether it is being asked again.
type serverPoll[T any] struct {
	// asking is set while a request to this server is outstanding. A request
	// outlives the poll that started it, so a server that is slow is asked
	// once rather than once per tick, and its answer is drawn by whichever
	// poll comes after it.
	asking bool
	// last is what this server said the last time it answered, which is what
	// the window goes on showing until it answers again, and answered is
	// whether it ever has: a server with nothing to report has answered, and
	// is not one the window is still waiting on.
	last     []T
	answered bool
	// answeredAt is when last arrived. A server that answered once and is
	// now taking its time goes on showing those rows, and how old they are
	// is what the window says about them (Listing.Listed).
	answeredAt time.Time
	// failed is whether the last attempt ended in an error, which is what puts
	// the server under "not answering" instead of leaving its rows on screen.
	failed bool
	// newer is the last attempt's failure when it was this server answering
	// with what this CLI is too old to read, which puts it under "newer than
	// this CLI" instead (Listing.Newer).
	newer *newerServer
	// generation counts the answers this poll has been told are stale. A
	// request carries the generation it was sent in, and one that lands after
	// the count moved is discarded: it was taken before whatever made it
	// stale, and the poll that re-asks is already on its way (stale).
	generation int
	// retryAt is when a server that did not answer is asked again. Until then
	// it is left alone, so a server that is down is not dialed on every tick.
	retryAt time.Time
}

// unreachableServerRetry is how long the window leaves a server that did not
// answer before asking it again. Short, because asking again costs a poll
// nothing: a server that fails outright fails at once, and one that hangs is
// left in flight rather than waited on (listPatience).
const unreachableServerRetry = 10 * time.Second

// pollTimeout bounds one request the window polls with, the primary's
// included. It is a leash rather than a wait: nothing is sitting on the other
// end of it, since a poll gives up on a slow server after listPatience and
// draws its answer whenever it arrives. So it is long — a server that takes
// half a minute to list is a server whose answer is still wanted when it
// comes, and cutting it off at a listing's bound would mean it never landed at
// all, however often it was asked. What it is for is the request that will
// never end: without it a wedged connection would leave a server marked as
// still being asked for the life of the window, and it would never be asked
// again.
//
// A command that spans servers has someone waiting on it, so it drops a
// registered server silent for registeredServerTimeout. Its total limit,
// registeredServerTotalTimeout, is longer than this one, because it only ends
// a server that is still sending, whose answer the person waiting wants.
const pollTimeout = 2 * time.Minute

// listPatience is how long one poll waits for the servers it asked. A request
// outlives the poll that started it and its answer is drawn by whichever poll
// comes after, so waiting longer than this only keeps every other server's
// rows off the screen while one server thinks about it.
const listPatience = 2 * time.Second

// newAPIDataSource is the window's data source: the primary's, and, when other
// servers are registered, each of theirs beside it.
func newAPIDataSource(ctx context.Context, a *App, client *apiclientgen.Client, projectID string) (*apiDataSource, error) {
	ds := &apiDataSource{app: a, client: client, projectID: projectID, changed: make(chan struct{}, 1)}
	// The stream lives as long as the window's command does.
	ds.follow = newSandboxFollow(ctx, a, projectID, ds.wake)
	set, err := a.servers()
	if err != nil {
		return nil, err
	}
	if len(set) == 1 {
		ds.primaryName = set[0].name
		return ds, nil
	}
	// The primary's name is settled here, before the window opens, because two
	// things read it the moment it does: the listing stamps every row with it,
	// and the session publishes it as the name those rows are grouped under. A
	// name learned between them would file the primary's own rows under a
	// server the session does not list until the next poll.
	//
	// And it is only taken when no registered server has it already. Names are
	// how the window routes a server's configuration calls and its credential
	// requests (on, ADR 0131 §3), so two servers under one name would send one
	// server's approvals to the other; the primary keeps its address instead.
	if primary := set[0]; !primary.registered {
		if name := offeredName(ctx, client); name != "" && !registeredName(set[1:], name) {
			primary.name = name
		}
	}
	ds.primaryName = set[0].name
	for _, s := range set {
		entry := &tuiServer{server: s}
		if s.primary {
			entry.source = ds
		}
		ds.servers = append(ds.servers, entry)
	}
	return ds, nil
}

// registeredName reports whether one of the registered servers goes by name.
func registeredName(registered []*server, name string) bool {
	_, ok := serverNamed(registered, name)
	return ok
}

// sourceFor is the data source aimed at s. A registered server's is made the
// first time it is needed rather than when the window opens: making one can
// look a name up, and the window opening should not wait on DNS for a server
// it has not been asked about yet.
func (d *apiDataSource) sourceFor(ctx context.Context, s *tuiServer) (*apiDataSource, error) {
	d.mu.Lock()
	source := s.source
	d.mu.Unlock()
	if source != nil {
		return source, nil
	}
	// Under the caller's bound: making one looks a name up, and a resolver
	// that never answers must cost the refresh its bound rather than its own.
	if _, err := s.app.resolveServerAddress(ctx); err != nil {
		return nil, err
	}
	client, err := s.app.apiClient()
	if err != nil {
		return nil, err
	}
	projectID, err := s.app.projectIDValue()
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if s.source == nil {
		s.source = &apiDataSource{app: s.app, client: client, projectID: projectID, primaryName: s.name, changed: d.changed}
		if d.follow != nil {
			s.source.follow = newSandboxFollow(d.follow.ctx, s.app, projectID, d.wake)
		}
	}
	return s.source, nil
}

// changedBox tells this server's copy that the window just changed a box, so
// the next listing reads it rather than waiting for its event: an action is
// followed by a read (Model.refresh), and that read is owed the action's
// result (ADR 26-12-03-793 §2). A call that failed may still have changed
// it, so it is marked either way.
func (d *apiDataSource) changedBox(sandboxID string) {
	if d.follow != nil {
		d.follow.touch(sandboxID)
	}
}

// wake tells the window the listing moved, once however often it is told
// before the window reads it.
func (d *apiDataSource) wake() {
	select {
	case d.changed <- struct{}{}:
	default:
	}
}

// ListingChanged is the wake every server's stream shares.
func (d *apiDataSource) ListingChanged() <-chan struct{} {
	if d.changed == nil {
		return nil
	}
	return d.changed
}

func (d *apiDataSource) PrimaryServer() string { return d.primaryName }

// ForServer pins an operation to the server in its UI snapshot. A fresh
// single-server source prevents a newer listing from changing its ID route.
func (d *apiDataSource) ForServer(name string) tui.DataSource {
	d.mu.Lock()
	defer d.mu.Unlock()
	if name == "" {
		name = d.primaryName
	}
	source := d
	if len(d.servers) == 0 && name != "" && name != d.primaryName {
		return nil
	}
	if len(d.servers) > 0 && name != "" {
		source = nil
		for _, s := range d.servers {
			if s.name == name {
				source = s.source
				break
			}
		}
	}
	if source == nil {
		return nil
	}
	return &apiDataSource{app: source.app, client: source.client, projectID: source.projectID, primaryName: name, serverChosen: source.serverChosen, follow: source.follow, changed: source.changed}
}

// waitForPushes waits out every server's automatic pushes (App.waitForPushes):
// each is carried by the App aimed at the server it goes to.
func (d *apiDataSource) waitForPushes(out io.Writer) {
	d.app.waitForPushes(out)
	d.mu.Lock()
	var others []*App
	for _, s := range d.servers {
		if !s.primary && s.source != nil {
			others = append(others, s.source.app)
		}
	}
	d.mu.Unlock()
	for _, app := range others {
		app.waitForPushes(out)
	}
}

// Session is what the header, the origin filter and the run options are drawn
// from: where the window is running and what the project offers.
func (d *apiDataSource) Session(ctx context.Context) (tui.Session, error) {
	ctx, err := resolveGitCredentials(ctx)
	if err != nil {
		return tui.Session{}, err
	}
	policy, _ := sandboxcreate.GitCredentialPolicy(ctx)
	session := tui.Session{
		GitCredentials: string(policy),
		Project:        d.projectID,
		DefaultProject: defaultProjectAlias,
	}

	client, err := origin.Resolve()
	if err != nil {
		return session, err
	}
	dir, err := sandboxcreate.LocalProjectDirectory(ctx, ".")
	if err != nil {
		return session, err
	}
	session.Directory = dir
	// This machine's identity, which is what tells a row created here from one
	// created under another. It comes off the resolved origin rather than being
	// read again: the same value the create request carries is the one the
	// listing is compared against, hostname included — a row recording the
	// hostname the window is already sitting on is not worth naming.
	session.HostID = client.HostId
	// Where a directory under it is shown from as ~; none shows paths whole.
	session.Home, _ = os.UserHomeDir()
	session.Host = strings.TrimSpace(client.Hostname.Or(""))
	// Where the window's own source files its discoboxes, and where this
	// machine files the ones with no source: the window's own folder when
	// its checkout is not on GitHub (ADR 0111, 26-10-14-585).
	if session.OriginKey, session.HostKey, err = sandboxcreate.OriginKeys(ctx, "."); err != nil {
		return session, err
	}
	// The GitHub repository the window's own source belongs to, which is the
	// folder its discoboxes are in whichever clone or URL they were cut from.
	session.RepositoryKey = sourceref.GitHubKey(sandboxcreate.SourceGitHubRepository(ctx, "."))
	if branch, ok := gitutil.CurrentBranch(ctx, dir); ok {
		session.Branch = branch
	}
	// Whatever the last window on this machine was left holding: the prompt
	// left unsent, the header's filters and where the last create was cut
	// from. It is this machine's state, not the project's, and not the
	// directory's either. See consolestate.go.
	state := loadConsoleState()
	session.Draft, session.View, session.LastSource = state.Draft, state.View.listView(), state.LastSource
	session.ServerChosen = d.serverChosen
	session.PrimaryServer = d.primaryName
	// The harnesses are not here: they are read on their own by Harnesses,
	// which is what both the run options and the harnesses screen are drawn
	// from. See tui_harnesses.go.
	if d.servers != nil {
		// The names are read, never learned here: the primary's was settled
		// before the window opened (newAPIDataSource), so the listing and the
		// session agree on it from the first frame.
		d.mu.Lock()
		for _, s := range d.servers {
			session.Servers = append(session.Servers, s.name)
		}
		d.mu.Unlock()
	}
	return session, nil
}

// MarkHarnessChangesExplained records on the project that saving a discobox's
// harness changes has been explained, through the same project update
// project commands use.
func (d *apiDataSource) MarkHarnessChangesExplained(ctx context.Context) error {
	body := &apimodel.UpdateProjectBody{HarnessChangesExplained: apiclientgen.NewOptBool(true)}
	res, err := d.client.UpdateProject(ctx, body, apiclientgen.UpdateProjectParams{ProjectId: d.projectID})
	if err != nil {
		return err
	}
	_, err = expectResponse[apimodel.Project](res)
	return err
}

// SaveDraft keeps the composer's contents for the next window.
//
// The context is not used and is not wanted: this is a local file, and the
// window's last call is the one it makes on the way out, when the context it
// is holding may already be on its way down with the program.
func (d *apiDataSource) SaveDraft(_ context.Context, prompt string) error {
	return savePromptDraft(prompt)
}

// SaveView keeps the header's filters for the next window. The context is
// unused, for the reason SaveDraft's is.
func (d *apiDataSource) SaveView(_ context.Context, view tui.ListView) error {
	return saveConsoleView(view)
}

// SaveLastSource keeps where the last create was cut from, which the next
// window's Source row opens on. The context is unused, for the reason
// SaveDraft's is.
func (d *apiDataSource) SaveLastSource(_ context.Context, source string) error {
	return saveLastSource(source)
}

// List is every sandbox in the project, newest-created first — the same
// order `discobox ls` prints, for the same reason: creation is the one
// timestamp a user's action put there. The window
// filters to the ones started here itself, on a key, so the listing is not
// narrowed before it gets there.
//
// focus is read afresh from its server however that server's listing is
// kept (ADR 26-12-03-793 §2).
func (d *apiDataSource) List(ctx context.Context, focus tui.ListFocus) (tui.Listing, error) {
	if d.servers == nil {
		// One server, so its failure is the listing's failure and there is
		// nothing to draw without it: this is the one poll that does wait for
		// its answer, however long the server takes. The leash is there for
		// the request that would otherwise never end.
		ctx, cancel := context.WithTimeout(ctx, pollTimeout)
		defer cancel()
		sandboxes, err := d.listHere(ctx, focus.ID)
		if err != nil {
			return tui.Listing{}, d.app.explainUndecodable(ctx, "the server", err)
		}
		return tui.Listing{Sandboxes: sandboxes, Listed: map[string]time.Time{"": time.Now()}}, nil
	}
	return d.listEveryServer(ctx, focus)
}

// listEveryServer is List across servers, asked concurrently (ADR 0116 §4).
//
// A poll is a snapshot of what every server last said, not a round trip to all
// of them: it asks the ones that are not already being asked, waits
// listPatience for the answers, and reports what it has. So no server — the
// primary included — can hold the window's rows back, stack requests on itself
// tick after tick, or take the listing down with it when it goes: one that
// failed is reported as not answering, and the rest are the listing.
//
// A discobox two servers both list is one server registered under two
// addresses, and is listed once.
func (d *apiDataSource) listEveryServer(ctx context.Context, focus tui.ListFocus) (tui.Listing, error) {
	pollEveryServer(ctx, d, func(s *tuiServer) *serverPoll[tui.Sandbox] { return &s.listing },
		func(ctx context.Context, source *apiDataSource) ([]tui.Sandbox, error) {
			// The focus is its server's to read: a row names its server as
			// the source aimed at it is named, and no server is the primary.
			id := ""
			if focus.Server == source.primaryName || focus.Server == "" && source == d {
				id = focus.ID
			}
			return source.listHere(ctx, id)
		})

	d.mu.Lock()
	defer d.mu.Unlock()
	listing := tui.Listing{Listed: map[string]time.Time{}}
	seen := map[string]bool{}
	for _, s := range d.servers {
		if s.listing.failed {
			listing.Unreachable = append(listing.Unreachable, s.name)
			if newer := s.listing.newer; newer != nil {
				if listing.Newer == nil {
					listing.Newer = map[string]string{}
				}
				listing.Newer[s.name] = newer.version
			}
			continue
		}
		// A server still being asked with nothing to show is slow, not
		// missing, and the window says so where its rows would be. It is only
		// worth saying because a request that is still in flight here has been
		// in flight for at least the patience this poll just spent: anything
		// quicker than that had answered before the wait ended. A server that
		// has rows keeps them while it is asked again, with when it last
		// answered, so the window can say how old they have got.
		if s.listing.asking && !s.listing.answered {
			listing.Waiting = append(listing.Waiting, s.name)
			continue
		}
		listing.Listed[s.name] = s.listing.answeredAt
		for _, box := range s.listing.last {
			identity := s.id
			if identity == "" {
				identity = s.name
			}
			key := identity + "\x00" + box.ID
			if seen[key] {
				continue
			}
			seen[key] = true
			box.Server = s.name
			listing.Sandboxes = append(listing.Sandboxes, box)
		}
	}
	// Newest first across servers, the order each one's listing already is.
	sort.SliceStable(listing.Sandboxes, func(i, j int) bool {
		return listing.Sandboxes[i].Created.After(listing.Sandboxes[j].Created)
	})
	return listing, nil
}

// pollEveryServer is one poll across the servers: it asks each one that is not
// already being asked and is not resting after a failure, waits listPatience
// for the answers, and leaves what arrived in each server's poll. What has not
// arrived by then lands on its own, for the poll after this one to read.
func pollEveryServer[T any](ctx context.Context, d *apiDataSource, poll func(*tuiServer) *serverPoll[T], fetch func(context.Context, *apiDataSource) ([]T, error)) {
	now := time.Now()
	var asked sync.WaitGroup
	for _, s := range d.servers {
		p := poll(s)
		d.mu.Lock()
		ask := !p.asking && !now.Before(p.retryAt)
		if ask {
			p.asking = true
		}
		generation := p.generation
		d.mu.Unlock()
		if !ask {
			continue
		}
		asked.Add(1)
		go func() {
			defer asked.Done()
			got, err := fetchFrom(ctx, d, s, fetch)
			d.mu.Lock()
			defer d.mu.Unlock()
			if p.generation != generation {
				// Taken before the poll was told its answers were stale; the
				// request sent since is the one to believe.
				return
			}
			p.asking = false
			if err != nil {
				p.last, p.answered, p.failed, p.newer = nil, false, true, nil
				errors.As(err, &p.newer)
				p.retryAt = time.Now().Add(unreachableServerRetry)
				return
			}
			p.last, p.answered, p.failed, p.newer, p.answeredAt = got, true, false, nil, time.Now()
		}()
	}
	waitForAnswers(ctx, &asked)
}

// stale tells a poll that what it holds, and what it has in flight, was taken
// before something changed it: the answer to a request in flight is discarded
// when it lands, and the next poll asks again rather than waiting on it. drop
// takes out of what it holds anything the change is already known to have
// removed, so a poll that has to show the old answer meanwhile does not show
// that.
func stale[T any](p *serverPoll[T], drop func(T) bool) {
	p.generation++
	p.asking = false
	p.retryAt = time.Time{}
	kept := p.last[:0:0]
	for _, v := range p.last {
		if !drop(v) {
			kept = append(kept, v)
		}
	}
	p.last = kept
}

// fetchFrom is one server's part of one poll, bounded so that it ends whether
// or not the server answers.
func fetchFrom[T any](ctx context.Context, d *apiDataSource, s *tuiServer, fetch func(context.Context, *apiDataSource) ([]T, error)) ([]T, error) {
	ctx, cancel := context.WithTimeout(ctx, pollTimeout)
	defer cancel()
	source, err := d.sourceFor(ctx, s)
	if err != nil {
		return nil, err
	}
	got, err := fetch(ctx, source)
	if err != nil {
		return nil, source.app.explainUndecodable(ctx, s.called(), err)
	}
	return got, nil
}

// on is the data source for the server the window lists as name: this one for
// the primary, and for a window with one server, whatever the name. It is how
// the server-scoped calls — harnesses, secrets, bindings, answering a request —
// reach the server the window said (ADR 0131 §3), where the calls about one
// discobox find theirs from its ID (at).
func (d *apiDataSource) on(ctx context.Context, name string) (*apiDataSource, error) {
	if d.servers == nil || name == "" {
		return d, nil
	}
	for _, s := range d.servers {
		if s.name == name {
			if s.primary {
				return d, nil
			}
			return d.sourceFor(ctx, s)
		}
	}
	return nil, fmt.Errorf("%s is not a server this window lists", name)
}

// waitForAnswers waits for the requests one poll started, for listPatience.
// What has not arrived by then arrives on its own and is drawn by the poll
// after this one, which is why giving up here costs nothing.
func waitForAnswers(ctx context.Context, asked *sync.WaitGroup) {
	done := make(chan struct{})
	go func() {
		asked.Wait()
		close(done)
	}()
	timer := time.NewTimer(listPatience)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	case <-ctx.Done():
	}
}

// listHere is this data source's own server's discoboxes, with focus, a box
// ID or "", read afresh.
func (d *apiDataSource) listHere(ctx context.Context, focus string) ([]tui.Sandbox, error) {
	sandboxes, read, err := d.readListing(ctx, focus)
	if err != nil {
		return nil, err
	}
	// Newest first, ties by ID. Not sortedByRecency, whose stable sort keeps
	// the input's order for ties: a beat read from what the event stream keeps
	// (sandboxFollow) arrives in map order, and the API's times are whole
	// seconds, so boxes created in the same second would swap rows from beat
	// to beat, and a whole listing and a followed beat would disagree.
	sandboxes = slices.SortedFunc(slices.Values(sandboxes), func(a, b apimodel.Sandbox) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), strings.Compare(a.ID, b.ID))
	})
	// This machine's identity, resolved once for the listing rather than per
	// row: it is what decides whether a discobox's origin is this window's to
	// push into. A machine that cannot resolve one pushes nothing (pushable).
	hostID, _ := hostid.Get()
	out := make([]tui.Sandbox, 0, len(sandboxes))
	for _, sb := range sandboxes {
		out = append(out, toTUISandbox(sb, hostID))
	}
	d.refreshHarnessChanges(ctx, out, read)
	d.attachLoginPlans(ctx, out, read)
	return out, nil
}

// readListing is the server's sandboxes as they stand, and which of them were
// read from the server just now: nil when all of them were. With no stream
// to follow that is every time; with one, it is the boxes the stream marked
// and the focus, or a whole listing when one is due (ADR 26-12-03-793 §2).
//
// A whole listing is a summary one, which carries no box's agent report; the
// focus's detail is read beside it, so the box somebody is reading keeps its
// title, ports and program text (ADR 26-12-07-683 §2).
func (d *apiDataSource) readListing(ctx context.Context, focus string) ([]apimodel.Sandbox, map[string]bool, error) {
	f := d.follow
	if f == nil {
		sandboxes, err := d.listSandboxes(ctx)
		if err != nil {
			return nil, nil, err
		}
		return d.withFocusDetail(ctx, sandboxes, focus), nil, nil
	}
	whole, ids := f.read(time.Now(), focus)
	if whole {
		at := time.Now()
		sandboxes, err := d.listSandboxes(ctx)
		if err != nil {
			f.failed(true, nil)
			return nil, nil, err
		}
		sandboxes = d.withFocusDetail(ctx, sandboxes, focus)
		f.listed(sandboxes, at)
		return sandboxes, nil, nil
	}
	read := make(map[string]bool, len(ids))
	for _, id := range ids {
		sb, err := d.readSandbox(ctx, id)
		if err != nil {
			f.failed(false, ids)
			return nil, nil, err
		}
		f.got(id, sb)
		read[id] = true
	}
	return f.sandboxes(), read, nil
}

// withFocusDetail is a whole listing with the focus's row replaced by its
// detail, read with the single-sandbox GET. One read, of one box, whatever
// the listing's size: a row nobody has focused keeps its summary. A row that
// already carries its agent report, from a server older than summary
// listings, needs no read. A read that fails keeps the summary row, which is
// still a row to draw, and the next poll asks again.
func (d *apiDataSource) withFocusDetail(ctx context.Context, sandboxes []apimodel.Sandbox, focus string) []apimodel.Sandbox {
	if focus == "" {
		return sandboxes
	}
	i := slices.IndexFunc(sandboxes, func(sb apimodel.Sandbox) bool { return sb.ID == focus })
	if i < 0 || sandboxes[i].Runtime.AgentStatus.IsSet() {
		return sandboxes
	}
	sb, err := d.readSandbox(ctx, focus)
	if err != nil || sb == nil {
		return sandboxes
	}
	sandboxes[i] = *sb
	return sandboxes
}

// listSandboxes is one whole listing of the project, each record taken as the
// server's confirmation of what it says (CleanupConfirmedSources). It is a
// summary listing: a row's agent report is the focus's to read
// (withFocusDetail), and a server older than the view serves it anyway.
func (d *apiDataSource) listSandboxes(ctx context.Context) ([]apimodel.Sandbox, error) {
	res, err := d.client.ListSandboxes(ctx, apiclientgen.ListSandboxesParams{ProjectId: d.projectID, View: apiclientgen.NewOptListSandboxesView(apiclientgen.ListSandboxesViewSummary)})
	if err != nil {
		return nil, err
	}
	body, err := expectResponse[apimodel.ListSandboxesBody](res)
	if err != nil {
		return nil, err
	}
	sandboxes := body.GetSandboxes()
	for i := range sandboxes {
		if err := sandboxcreate.CleanupConfirmedSources(ctx, d.app.serverURL, &sandboxes[i]); err != nil {
			return nil, err
		}
	}
	return sandboxes, nil
}

// Detail is one box read with its whole agent report, from the server the
// window lists it on, on the listing's leash.
func (d *apiDataSource) Detail(ctx context.Context, box tui.ListFocus) (tui.Sandbox, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, pollTimeout)
	defer cancel()
	source, err := d.on(ctx, box.Server)
	if err != nil {
		return tui.Sandbox{}, false, err
	}
	sb, err := source.readSandbox(ctx, box.ID)
	if err != nil || sb == nil {
		return tui.Sandbox{}, false, err
	}
	hostID, _ := hostid.Get()
	row := toTUISandbox(*sb, hostID)
	row.Server = box.Server
	return row, true, nil
}

// readSandbox is one box as the server has it now, nil when it has it no
// longer.
func (d *apiDataSource) readSandbox(ctx context.Context, id string) (*apimodel.Sandbox, error) {
	res, err := d.client.GetSandbox(ctx, apiclientgen.GetSandboxParams{ProjectId: d.projectID, SandboxId: id})
	if err != nil {
		return nil, err
	}
	if problem, ok := res.(*apiclientgen.ErrorModelStatusCode); ok && problem.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	sb, err := expectResponse[apimodel.Sandbox](res)
	if err != nil {
		return nil, err
	}
	if err := sandboxcreate.CleanupConfirmedSources(ctx, d.app.serverURL, sb); err != nil {
		return nil, err
	}
	return sb, nil
}

// attachLoginPlans adds to each discobox the plan windows of its logins, as
// their secrets hold them: the account's newest, whichever discobox's response
// reported them. Only when a row names a login.
//
// read is the boxes this listing read from the server, nil when it read them
// all. A whole listing reads every secret in one listing. A followed beat
// reads only the logins of the rows it read, a secret each, as
// refreshHarnessChanges reads their harness changes (one deadline, a few at
// a time), and every other login keeps the plan last read for it. Nothing
// marks a box when its usage is reported (usage is not on the event stream),
// so a login only boxes out of focus spend lags as their other unmarked
// fields do, until the next whole listing (relistEvery). A read that fails
// leaves what was kept, or, with none kept, the plans out this beat.
func (d *apiDataSource) attachLoginPlans(ctx context.Context, sandboxes []tui.Sandbox, read map[string]bool) {
	if !slices.ContainsFunc(sandboxes, func(sb tui.Sandbox) bool { return len(sb.Tokens.LoginIDs) > 0 }) {
		return
	}
	var plans map[string]tui.SecretPlan
	switch {
	case read == nil || d.follow == nil:
		listed, ok := d.listLoginPlans(ctx)
		switch {
		case ok && d.follow != nil:
			d.follow.keepPlans(listed)
		case !ok && d.follow != nil:
			listed = d.follow.keepLoginPlans(nil)
		case !ok:
			return
		}
		plans = listed
	default:
		plans = d.follow.keepLoginPlans(d.readLoginPlans(ctx, sandboxes, read))
	}
	for i := range sandboxes {
		for _, id := range sandboxes[i].Tokens.LoginIDs {
			if plan, ok := plans[id]; ok {
				sandboxes[i].Tokens.Plans = append(sandboxes[i].Tokens.Plans, plan)
			}
		}
	}
}

// readLoginPlans reads the logins of the rows this beat read, each once, under
// one 3s deadline and at most 8 at a time. A login whose read failed or did
// not finish is nil.
func (d *apiDataSource) readLoginPlans(ctx context.Context, sandboxes []tui.Sandbox, read map[string]bool) map[string]*tui.SecretPlan {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	slots := make(chan struct{}, 8)
	var (
		asked sync.WaitGroup
		mu    sync.Mutex
		fresh = map[string]*tui.SecretPlan{}
	)
	for _, sb := range sandboxes {
		if read[sb.ID] {
			for _, id := range sb.Tokens.LoginIDs {
				fresh[id] = nil
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(fresh)) {
		asked.Add(1)
		go func() {
			defer asked.Done()
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-ctx.Done():
				return
			}
			plan := d.readLoginPlan(ctx, id)
			mu.Lock()
			fresh[id] = plan
			mu.Unlock()
		}()
	}
	asked.Wait()
	return fresh
}

// listLoginPlans is every secret's plan windows, by secret ID, in one listing.
func (d *apiDataSource) listLoginPlans(ctx context.Context) (map[string]tui.SecretPlan, bool) {
	res, err := d.client.ListSecrets(ctx, apiclientgen.ListSecretsParams{ProjectId: d.projectID})
	if err != nil {
		return nil, false
	}
	body, err := expectResponse[apimodel.ListSecretsBody](res)
	if err != nil {
		return nil, false
	}
	plans := map[string]tui.SecretPlan{}
	for _, secret := range body.GetSecrets() {
		if plan, ok := tuiSecretPlan(secret); ok {
			plans[secret.ID] = plan
		}
	}
	return plans, true
}

// readLoginPlan is one secret's plan windows: nil when the read failed, and
// an empty plan when the secret holds none (or is gone).
func (d *apiDataSource) readLoginPlan(ctx context.Context, secretID string) *tui.SecretPlan {
	res, err := d.client.GetSecret(ctx, apiclientgen.GetSecretParams{ProjectId: d.projectID, SecretId: secretID})
	if err != nil {
		return nil
	}
	if problem, ok := res.(*apiclientgen.ErrorModelStatusCode); ok && problem.StatusCode == http.StatusNotFound {
		return &tui.SecretPlan{}
	}
	secret, err := expectResponse[apimodel.Secret](res)
	if err != nil {
		return nil
	}
	plan, _ := tuiSecretPlan(*secret)
	return &plan
}

// Resources is what Discobox has on this machine and what it is using of it.
//
// It reads the pools rather than the discoboxes, because it is true with none:
// somebody deciding whether to start their first one still wants to know what
// room there is. The agent already added the two halves — its own services and
// every discobox — at one tick, so nothing is summed across rows here.
//
// Capacity is what is dedicated to Discobox. The agent can only measure the
// host, so the size an operator set on the pool is preferred here, where
// both numbers are known; a size of zero means "sized by the host".
//
// It rides the listing's beat, so it is on the same leash the listing puts its
// requests on (pollTimeout) rather than leaving one outstanding for the life
// of the window against a server that has stopped answering.
func (d *apiDataSource) Resources(ctx context.Context) (tui.Resources, error) {
	ctx, cancel := context.WithTimeout(ctx, pollTimeout)
	defer cancel()
	res, err := d.client.ListPools(ctx, apiclientgen.ListPoolsParams{ProjectId: d.projectID})
	if err != nil {
		return tui.Resources{}, err
	}
	body, err := expectResponse[apimodel.ListPoolsBody](res)
	if err != nil {
		return tui.Resources{}, err
	}
	out := tui.Resources{HostMemory: hostMemoryReason(body.GetPools())}
	for _, pool := range body.GetPools() {
		report, ok := poolResourceReport(&pool)
		if !ok {
			continue
		}
		total, ok := report.Total.Get()
		if !ok {
			continue
		}
		// Summed across pools, because what somebody wants to know is what
		// Discobox has in total. A project with one pool — which is every
		// project today — sums one.
		out.CPUCapacity += dedicated(pool.CpuVcpus, total.CapacityVcpus)
		out.MemoryCapacity += int64(dedicated(float64(pool.MemoryBytes), float64(total.CapacityBytes)))
		out.MemoryBytes += total.MemoryBytes
		if vcpus, ok := total.CpuVcpus.Get(); ok {
			out.CPUVCPUs += vcpus
			out.Known = true
		}
		if free := report.Storage.Filesystem.FreeBytes; free > 0 {
			out.DiskFreeBytes += free
			out.DiskKnown = true
		}
		// The walk lags the statfs above, so free space can be known before the
		// breakdown of what is taken is. The breakdown is added only once it
		// exists rather than being carried as zeroes.
		if walk, ok := report.Storage.Walk.Get(); ok {
			out.DiskDataBytes += walk.DataBytes.Or(0)
			// The builder's store and the proxy's response cache are
			// disposable and shared, like the cache beside them, and none
			// belongs to any one discobox — so a reader deciding what could
			// be reclaimed reads them as one figure.
			out.DiskCacheBytes += walk.CacheBytes + walk.BuildBytes + walk.ProxyCacheBytes.Or(0)
		}
	}
	return out, nil
}

// dedicated prefers the size an operator set on the pool over the host's own
// capacity. Zero is not a smaller size, it is the absence of one
// (model.PoolManifest).
func dedicated(size, capacity float64) float64 {
	if size > 0 {
		return size
	}
	return capacity
}

// toTUIUsage is what the row's usage column draws: the sandbox's share of the
// host it runs on, from the pool agent's resource report (ADR 0071 on resource
// accounting).
//
// The denominators come from the sandbox's own pool, which the listing already
// carries, so drawing the column costs no extra request. They are the host's
// capacity rather than the pool's own size because that is usually
// zero, meaning "sized by the host" — a share of zero is not a share.
//
// Everything here is absent-or-measured, never defaulted. A share needs both a
// measured figure and a denominator to divide it by, and when either is missing
// the row draws a dot: a zero share would say the sandbox is idle, which is a
// claim about it rather than about what we know.
func toTUIUsage(sb apimodel.Sandbox) tui.Usage {
	consumption, ok := sandboxResourceConsumption(sb)
	if !ok {
		return tui.Usage{}
	}
	var usage tui.Usage
	pool, hasPool := sb.Pool.Get()
	var report apimodel.PoolResourceReport
	if hasPool {
		report, hasPool = poolResourceReport(&pool)
	}

	// CPU and memory arrive together, so one flag covers both — but only when
	// the rate itself was measured. The first report after an agent starts
	// carries counters and no rate at all.
	if cpu, ok := consumption.CPU.Get(); ok && hasPool {
		if vcpus, ok := cpu.Vcpus.Get(); ok {
			if capacity := report.CPU.CapacityVcpus.Or(0); capacity > 0 {
				usage.CPUPercent = percentOf(vcpus, capacity)
				usage.Known = true
			}
		}
	}
	// Resident rather than the cgroup's charge, and rather than virtual size.
	// Virtual is address space reserved, not memory held, so it tells one
	// discobox's weight from another's not at all; the charge includes
	// reclaimable page cache, which is the right thing to read against the
	// machine's capacity and the wrong thing to read against another discobox.
	if memory, ok := consumption.Memory.Get(); ok && usage.Known {
		usage.MemoryBytes = memory.ResidentBytes
		if capacity := report.Memory.CapacityBytes.Or(0); capacity > 0 {
			usage.MemoryPercent = percentOf(float64(memory.ResidentBytes), float64(capacity))
		}
	}
	// Disk is walked on the agent's own slower schedule, so it is known
	// separately and lags the counters on a newly created sandbox.
	if storage, ok := consumption.Storage.Get(); ok {
		usage.DiskBytes = storage.TotalBytes
		usage.DiskKnown = true
		if hasPool {
			if total := report.Storage.Filesystem.TotalBytes; total > 0 {
				usage.DiskPercent = percentOf(float64(storage.TotalBytes), float64(total))
			}
		}
	}
	return usage
}

// toTUITokens is a discobox's model tokens for its row and banner, unknown
// until a pool has reported a count.
func toTUITokens(sb apimodel.Sandbox) tui.Tokens {
	usage, ok := sandboxModelUsage(sb)
	if !ok {
		return tui.Tokens{}
	}
	tokens := tui.Tokens{Known: true, Total: tokenTotals(usage.Total), LoginIDs: usage.PlanSecretIds}
	if task, ok := usage.Task.Get(); ok {
		counts := tokenTotals(task.Total)
		tokens.Task = &counts
	}
	return tokens
}

// percentOf rounds a share to whole percent and clamps it to 0..100. A rate
// sampled a moment apart from its denominator can exceed it slightly, and a
// row reading "103%" is a measurement artifact rather than a finding.
func percentOf(value, of float64) int {
	if of <= 0 {
		return 0
	}
	return min(max(int(value/of*100+0.5), 0), 100)
}

func toTUISandbox(sb apimodel.Sandbox, hostID string) tui.Sandbox {
	row := tui.Sandbox{
		ID:       sb.ID,
		Name:     terminalSafe(sandboxName(sb)),
		Activity: terminalSafe(sb.Activity.Or("")),
		// The name the box is configured with, beside the name the server
		// says it is called — which is the name it was given, else the
		// primary terminal's title once there is one, and the id when there
		// is no name at all. Trimmed the way the
		// server trims it before falling back, so blank and unset are the
		// same answer on both ends.
		ConfigName: terminalSafe(strings.TrimSpace(sb.Config.Name)),
		State:      toTUIState(string(sb.Runtime.DisplayState.Or(""))),
		// The presence of runtimeState is the signal, not its value: the API
		// omits the field entirely until the pool agent has reported on this
		// sandbox, and empty is not `stopped` (ADR 0034 §2). displayState folds
		// that axis into a presentation state, including running with a warning
		// (ADR 26-11-07-519); presence also includes stopped containers.
		HasRuntime: sb.Runtime.RuntimeState.IsSet(),
		Message:    sandboxReconcileMessage(sb),
		Down:       downSentence(sb),
		Created:    sb.CreatedAt,
	}
	row.PoolID = sb.PoolId.Or("")
	if pool, ok := sb.Pool.Get(); ok {
		row.Pool = terminalSafe(pool.Name)
	}
	// The discobox that created it, which the list nests it under.
	row.CreatedBy = strings.TrimSpace(sb.CreatedBySandboxId.Or(""))
	// Where the discobox is filed: what the header filter's folder matches it
	// against (ADR 0111). Read, not derived, so the window never files a row
	// somewhere the server did not.
	row.OriginKey = strings.TrimSpace(sb.OriginKey.Or(""))
	if origin, ok := sb.Origin.Get(); ok {
		// Which machine it was created on, so the row can say so when that is
		// not this one. The hostname is display only and often absent; the
		// host id is what identifies the machine.
		row.OriginHostID = strings.TrimSpace(origin.HostId)
		row.OriginHost = strings.TrimSpace(origin.Hostname.Or(""))
	}
	row.Tags = sandboxmeta.TagStrings(sandboxTags(sb))
	if meta, ok := sb.Meta.Get(); ok {
		row.Description = sandboxmeta.Summary(meta.Description.Or(""))
		row.GivenName = strings.TrimSpace(meta.Name.Or(""))
	}
	if cfg, ok := sb.HarnessConfig.Get(); ok {
		row.Harness = cfg.Slug
		if row.Harness == "" {
			row.Harness = terminalSafe(cfg.Name)
		}
		row.HarnessID = cfg.ID
		row.HarnessName = terminalSafe(strings.TrimSpace(cfg.Name))
	}
	if upgrade, ok := sb.Runtime.Upgrade.Get(); ok {
		row.Upgrade = upgrade.Available
	}
	// The last repair nobody typed, once it is over. One still running is the
	// row's state and its message; this is the record that outlives it, which
	// is the only thing left saying the box was rebuilt once the repair has
	// cleared the failure it answered (ADR 26-10-12-711 §8).
	if repair, ok := sb.Runtime.AutomaticRepair.Get(); ok && row.State != tui.StateRepairing {
		// A repair that landed says when. One that did not, on a box settled
		// in error on the generation it was recorded as, failed. Anything
		// else was overtaken by newer intent before it finished, and is not
		// worth a line.
		_, landed := repair.LandedAt.Get()
		failed := !landed && row.State == tui.StateError && repair.Generation == sb.Runtime.Generation
		if landed || failed {
			row.Repaired = tui.AutomaticRepair{
				At:      repair.LandedAt.Or(repair.StartedAt),
				Trigger: sandboxcreate.OneLine(repair.Trigger),
				Failure: sandboxcreate.OneLine(repair.Failure.Or("")),
				Failed:  failed,
			}
		}
	}
	row.ImageUnavailable = sb.Runtime.ErrorReason.Or("") == apiclientgen.SandboxRuntimeErrorReasonImageUnavailable
	row.Usage = toTUIUsage(sb)
	row.Tokens = toTUITokens(sb)
	if source, ok := sb.Config.Source.Get(); ok {
		// What the run options offer to cut a new discobox from, spelled the
		// way SOURCE takes it. A remote source is the URL the discobox clones; a
		// local one is the client directory it was cut from, which is a path on
		// the machine that created it.
		if url, ok := source.URL.Get(); ok {
			row.Source, row.SourceRemote = url.String(), true
		} else {
			row.Source = strings.TrimSpace(source.LocalDirectory.Or(""))
		}
		// The GitHub repository the work belongs to, which is what an
		// `issue=` or `pr=` tag is numbered in: the URL a remote source
		// clones, or the upstream a local one's branch tracked when it was
		// cut — its origin is the client's directory, which is no repository
		// on GitHub.
		if row.SourceRemote {
			row.Repository = sourceref.GitHubURL(row.Source)
		} else {
			row.Repository = sourceref.GitHubURL(source.UpstreamUrl.Or(""))
		}
		row.RepositoryKey = sourceref.GitHubKey(row.Repository)
		if checkout, ok := source.Checkout.Get(); ok {
			row.Branch = terminalSafe(strings.TrimSpace(checkout.RefName.Or("")))
			row.Commit = shortCommit(terminalSafe(strings.TrimSpace(checkout.Commit.Or(""))))
		}
		// A snapshot ref is the record of uncommitted work carried in at create,
		// which is exactly what the starred commit on the row means.
		row.Dirty = sourceSnapshotRef(source) != ""
	}
	// Where a discobox cut from the same source on this machine is filed: what
	// the Source row follows the list to when it is set to this one. For a
	// discobox created here, that is its own key.
	if row.Source != "" {
		row.SourceOriginKey = originkey.Of(hostID, row.Source)
	}
	row.Pushable = pushable(sb, hostID)
	row.AwaitsDelivery = deliverableHere(sb, hostID)
	row.Ports = sandboxListeningPorts(sb)
	if agent, ok := sandboxProgramStatus(sb); ok {
		row.Agent = agent
	}
	row.Provisioning, row.ProvisionFailed = sandboxProvisioning(sb)
	// A running box's last out-of-memory kill is drawn as its warning, when
	// the ERROR column would say it (ADR 26-12-01-242 §4). A stopped box's is
	// not: its row says why it is down, and a box that cannot start is
	// offered what it needs, not an old kill as the reason. A summary row
	// has no provisioning text to defer to and no sessions to find the
	// primary terminal in, so its warning is the kill in rougher words; the
	// focus's detail read replaces it (Sandbox.mergeDetail).
	if text, oomKill := sandboxErrorColumn(sb); oomKill && sb.Runtime.RuntimeState.Or("") == apiclientgen.SandboxRuntimeRuntimeStateRunning {
		row.Message = text
	}
	if summary, ok := agentsummary.Of(sb); ok {
		row.HarnessConfigCandidate = terminalSafe(summary.HarnessConfigCandidate.Or(""))
	}
	row.AgentObservedAt = sb.Runtime.AgentStatusObservedAt.Or(time.Time{})
	// A summary listing's row carries agentSummary in place of the report
	// whenever the box has one; any other row is all there is to read.
	row.Summary = sb.Runtime.AgentSummary.IsSet()
	if git := sandboxGitStatus(sb); git.Known {
		row.Git = tui.GitState{
			Known:   true,
			Branch:  git.Branch,
			Commit:  shortCommit(git.Commit),
			Dirty:   !git.Clean,
			Partial: git.Partial,
		}
		if git.DiffKnown {
			row.Diff = tui.DiffStat{
				Known:   true,
				Files:   git.DiffFiles,
				Added:   git.DiffAdded,
				Deleted: git.DiffDeleted,
			}
		}
	}
	return row
}

// toTUIState narrows the server's lifecycle states to the seven the launcher
// draws. The transitional ones read as the state they are heading for, because
// that is the one that answers "can I act on this": a stopping sandbox takes
// the same actions a running one does until it is off. Repairing is the
// exception and keeps its own: where it is heading is a box that works, where
// it came from is one that had failed, and neither is what it is.
func toTUIState(state string) tui.State {
	switch state {
	case "running":
		return tui.StateRunning
	case "degraded":
		return tui.StateDegraded
	case "starting":
		return tui.StateStarting
	case "stopping":
		return tui.StateRunning
	case "repairing":
		return tui.StateRepairing
	case "suspended":
		// The console's paused, as the CLI's tables say it (stateWord).
		return tui.StatePaused
	case "archived", "archiving":
		return tui.StateArchived
	case "error":
		return tui.StateError
	default:
		return tui.StateStopped
	}
}

func shortCommit(commit string) string {
	if len(commit) > 7 {
		return commit[:7]
	}
	return commit
}

// Workspace reports what the source directory would carry into a discobox
// beyond its committed history, which is what the window's questions are about.
func (d *apiDataSource) Workspace(ctx context.Context, source string) (tui.SourceWorkspace, error) {
	if strings.TrimSpace(source) == "" {
		source = "."
	}
	parsed, err := sandboxcreate.ParseSource(source)
	if err != nil {
		return tui.SourceWorkspace{}, err
	}
	// A repository the discobox clones for itself has no working tree here, so
	// there is nothing it could carry and nothing to ask about.
	if parsed.Kind == sourceref.Git {
		return tui.SourceWorkspace{Directory: source}, nil
	}
	dir := sandboxcreate.SourceDirectory(parsed)
	// Outside a repository there is no commit to fall back to, so what the
	// directory carries is the whole of it — and an empty one carries nothing,
	// which is the same discobox either answer would have produced.
	root, inRepo := gitRoot(ctx, dir)
	if !inRepo {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return tui.SourceWorkspace{}, err
		}
		return tui.SourceWorkspace{Directory: dir, Carries: len(entries) > 0}, nil
	}
	// A repository with no commits carries its files whatever is answered —
	// there is no last commit to start from instead — so there is nothing to
	// ask about it.
	if gitunborn.HeadIsUnborn(ctx, root) {
		return tui.SourceWorkspace{Directory: root, Repository: true}, nil
	}
	changes, err := gitutil.StatusChanges(ctx, root)
	if err != nil {
		return tui.SourceWorkspace{}, err
	}
	// The paths as well as the count: the question about them names a few, so
	// what is being carried in is recognizable rather than a number.
	paths := make([]string, 0, len(changes))
	for _, change := range changes {
		paths = append(paths, change.Path)
	}
	return tui.SourceWorkspace{Directory: root, Repository: true, Carries: len(paths) > 0, Changes: paths}, nil
}

// ResolveSource checks a source the window was given by hand and reports it the
// way the create path will take it. A repository the discobox clones for itself
// is not on this machine, so there is nothing here to check it against and it
// comes back as typed; a local directory has ~ expanded and is made absolute,
// so what the window says it is cutting from is the directory it will actually
// cut from rather than whatever relative fragment was quickest to type.
//
// The refusal is the point of it. A SOURCE that is not there fails
// the create a few seconds later, by which time the field it was typed into is
// gone and the path has to be remembered rather than corrected.
func (d *apiDataSource) ResolveSource(ctx context.Context, source string) (tui.Source, error) {
	parsed, err := resolveSourceValue(source)
	if err != nil {
		return tui.Source{}, err
	}
	value := parsed.String()
	// Where a discobox cut from it here is filed, so the list can follow the
	// source there (ADR 0111). A directory's key is its repository root's,
	// which what was typed need not be.
	key, _, err := sandboxcreate.OriginKeys(ctx, value)
	if err != nil {
		return tui.Source{}, err
	}
	resolved := tui.Source{
		Value:         value,
		Remote:        parsed.Kind == sourceref.Git,
		OriginKey:     key,
		RepositoryKey: sourceref.GitHubKey(sandboxcreate.SourceGitHubRepository(ctx, value)),
	}
	if !resolved.Remote {
		resolved.Directory = parsed.Location
	}
	return resolved, nil
}

// resolveSourceValue is ResolveSource's check of the value itself, read as
// SOURCE reads it (ADR 26-10-15-664): GitHub shorthand expanded, ~ expanded, a
// directory made absolute and required to be there — with its //PATH, which
// is where the harness starts — and a ref carried through untouched.
func resolveSourceValue(source string) (sourceref.Ref, error) {
	if strings.TrimSpace(source) == "" {
		return sourceref.Ref{}, fmt.Errorf("name a directory, a repository URL, or owner/repo, with @REF and //PATH as SOURCE takes them")
	}
	parsed, err := sandboxcreate.ParseSource(source)
	if err != nil {
		return sourceref.Ref{}, err
	}
	// The ref is carried through untouched: which commit to cut from is the
	// create path's question, and asking it of a directory that is not there
	// answers nothing.
	if parsed.Kind == sourceref.Git {
		return parsed, nil
	}
	dir := sandboxcreate.SourceDirectory(parsed)
	info, err := os.Stat(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return sourceref.Ref{}, fmt.Errorf("%s does not exist", dir)
	case err != nil:
		return sourceref.Ref{}, err
	case !info.IsDir():
		return sourceref.Ref{}, fmt.Errorf("%s is not a directory", dir)
	}
	return parsed, nil
}

// MeasureDirectory is the shared create path's directory walk, in the shape the
// window polls it in. The two frontends count the same thing the same way; only
// where the number is drawn differs.
func (d *apiDataSource) MeasureDirectory(ctx context.Context, dir string) (func() tui.DirectoryTotal, func()) {
	walk := sandboxcreate.MeasureDirectory(ctx, dir)
	return func() tui.DirectoryTotal { return tui.DirectoryTotal(walk.Total()) }, walk.Stop
}

// gitRoot is gitutil.Root asked as a question rather than for an error: not
// being in a repository is an answer here, not a failure, which is the same
// shape gitutil.CurrentBranch already takes for the same reason.
func gitRoot(ctx context.Context, dir string) (string, bool) {
	root, err := gitutil.Root(ctx, dir)
	return root, err == nil
}

// Run creates the sandbox Enter asked for and delivers its source, which is
// exactly what `discobox run` does before it attaches — including saying which of
// those steps is underway, on the same words the command uses (ADR 0060).
func (d *apiDataSource) Run(ctx context.Context, req tui.RunRequest, report, warn func(string), accepted func(tui.Sandbox)) (tui.Sandbox, error) {
	if d.servers == nil {
		if req.Server != "" {
			return tui.Sandbox{}, fmt.Errorf("there is no server %s to create on; there is only the primary", req.Server)
		}
		return d.create(ctx, req, report, warn, accepted)
	}
	// Empty is the primary, which is `--server` unset (ADR 0116 §5).
	target := d.servers[0]
	if req.Server != "" {
		// A name picks among the registered servers, whose names are unique
		// and are what --server takes. The primary's is whatever it offers,
		// and may be one of theirs.
		d.mu.Lock()
		target = nil
		for _, s := range d.servers[1:] {
			if s.name == req.Server {
				target = s
			}
		}
		d.mu.Unlock()
		if target == nil {
			return tui.Sandbox{}, fmt.Errorf("there is no server named %s to create on", req.Server)
		}
	}
	source, err := d.sourceFor(ctx, target)
	if err != nil {
		return tui.Sandbox{}, err
	}
	// A box the server took is on this server whether or not the rest of
	// the run goes through, and is known to be from the moment it is taken:
	// the window goes to it then, and asks after it here.
	locate := func(box tui.Sandbox) tui.Sandbox {
		box.Server = target.name
		return box
	}
	box, err := source.create(ctx, req, report, warn, func(box tui.Sandbox) {
		if accepted != nil {
			accepted(locate(box))
		}
	})
	if box.ID == "" {
		return tui.Sandbox{}, err
	}
	return locate(box), err
}

// create is Run on this data source's own server.
func (d *apiDataSource) create(ctx context.Context, req tui.RunRequest, report, warn func(string), accepted func(tui.Sandbox)) (tui.Sandbox, error) {
	ctx, err := resolveGitCredentials(ctx)
	if err != nil {
		return tui.Sandbox{}, err
	}
	opts := sandboxcreate.PromptOptions{
		Source:   strings.TrimSpace(req.Source),
		NoSource: req.NoSource,
		Harness:  strings.TrimSpace(req.Harness),
		Env:      req.Env,
		Secret:   req.Secret,
		// Both only ever come from `discobox run`'s own request, which the
		// window is opened on: the panel offers no way to name an extra source
		// or to leave the declared ones out. See tui.WithRun.
		Include:             req.Include,
		SkipDeclaredSources: req.SkipDeclaredSources,
		// Likewise --name, --description and --tag, which the panel has no
		// row for.
		Name:        req.Name,
		Description: req.Description,
		Tags:        req.Tags,
	}
	// A Skills or User skills row left alone is nil, so what client.yaml says
	// stands; one that was set, or `discobox run`'s own flags, replace it.
	if opts.SkillDirs, opts.UserSkills, err = newSkills(req.SkillDirs, req.UserSkills); err != nil {
		return tui.Sandbox{}, err
	}
	// What each declared source resolved to, in the window's own form: it has
	// no scrollback to keep a line in, so the report is narrated as it happens
	// beside the step that is making it.
	if report != nil {
		opts.ReportDeclaredSource = func(source sandboxcreate.DeclaredSource) {
			report(declaredSourceLine(source))
		}
		opts.ReportInlineSecret = func(line string) { report(terminalSafe(line)) }
	}
	// A warning is its own line, which the window keeps on screen: escaped,
	// since a repository's files can be what it is about (cli/REVIEW.md).
	if warn != nil {
		opts.Warn = func(warning string) { warn(terminalSafe(warning)) }
	}
	// An unset source is where the window is running, and with no source that
	// is still where the create came from.
	if opts.Source == "" {
		opts.Source = "."
	}
	// The window settles both questions before it gets here, so the create
	// never has to ask one there is nobody to answer.
	switch req.IncludeDirty {
	case "true":
		opts.IncludeDirty = sandboxcreate.IncludeDirtyAlways
	case "false":
		opts.IncludeDirty = sandboxcreate.IncludeDirtyNever
	}
	if req.CopyDirectory != "" {
		copyDirectory := req.CopyDirectory == "true"
		opts.CopyDirectory = &copyDirectory
	}
	// The prompt goes in as the positional arguments, which is where the shared
	// parse takes it from.
	opts, err = sandboxcreate.ParsePromptOptions(opts, req.Prompt)
	if err != nil {
		return tui.Sandbox{}, err
	}
	// A remote source git cannot look up without asking gets the terminal the
	// way lending's credential fill does: the window steps aside while git
	// asks. Nobody is asked in an operation that asks nothing.
	if !sandboxgit.Noninteractive(ctx) {
		opts.RunGit = req.Credentials.Run
	}
	if opts.Bindings, err = sandboxcreate.ParseBindings(req.Bind, req.Delegate); err != nil {
		return tui.Sandbox{}, err
	}
	opts.DiscoboxAPI = req.DiscoboxAPI
	if req.Egress != nil {
		level := egressLevel(*req.Egress)
		opts.Egress = &level
	}
	opts.CPUVCPUs, opts.MemoryBytes = req.CPUVCPUs, req.MemoryBytes
	if err := d.app.newSandboxSettings(ctx, d.client, d.projectID, req.Pool, !req.NoProjectSkills, func() (*apimodel.Project, error) {
		return d.app.getProject(ctx, d.client, d.projectID)
	}, &opts); err != nil {
		return tui.Sandbox{}, err
	}

	step := func(step sandboxcreate.Step) {
		if report != nil {
			report(string(step))
		}
	}
	sandbox, local, err := sandboxcreate.CreatePromptSandbox(ctx, d.client, d.projectID, d.app.serverURL, opts, step)
	if sandbox == nil {
		return tui.Sandbox{}, err
	}
	// From here the discobox exists, so a failure still returns it: the
	// window names what it made either way (tui.DataSource.Run).
	hostID, _ := hostid.Get()
	made := toTUISandbox(*sandbox, hostID)
	if accepted != nil {
		accepted(made)
	}
	// Close releases temporary resources and delivery locks. Pending directory
	// snapshots survive every failure until their aggregate delivery is confirmed.
	defer local.Close()
	projectID := sandbox.ProjectId
	if err != nil {
		return made, fmt.Errorf("discobox %s is awaiting source%s; retry with %s: %w", sandbox.ID, local.RetainedSources(), d.app.sourceRetryCommand(projectID, sandbox.ID), err)
	}
	// A server that cannot reach this directory waits for us to push it.
	gitServerURL, releaseGitServerURL, err := d.app.gitServerURL(ctx)
	if err != nil {
		return made, fmt.Errorf("discobox %s is awaiting source%s; retry with %s: %w", sandbox.ID, local.RetainedSources(), d.app.sourceRetryCommand(projectID, sandbox.ID), err)
	}
	token, err := readBearerToken(d.app.token, d.app.tokenFile)
	if err == nil {
		err = sandboxcreate.DeliverSource(ctx, d.client, projectID, sandbox, local, gitServerURL, token, step, tuiCredentialDeliveryOptions(ctx, req.Credentials))
	}
	releaseGitServerURL()
	local.Close()
	if err != nil {
		return made, fmt.Errorf("discobox %s is awaiting source%s; retry with %s: %w", sandbox.ID, local.RetainedSources(), d.app.sourceRetryCommand(projectID, sandbox.ID), err)
	}
	if report != nil {
		report("syncing SSH config")
	}
	// Which key it enrolled and which files it wrote go on the busy line with
	// everything else this create says. Nothing reaches the terminal: the
	// window is a full-screen program on it, and a line written past the
	// renderer draws over the frame, which is what a "wrote …/config" on the
	// terminal's own stream would do.
	notes := noteFunc(func(format string, args ...any) {
		if report != nil {
			report(fmt.Sprintf(format, args...))
		}
	})
	if err := d.app.syncSSHConfigAfterCreate(ctx, d.client, projectID, func(ctx context.Context) (sshIncludePreference, error) {
		if req.ConfirmSSHInclude == nil {
			return "", nil
		}
		yes, err := req.ConfirmSSHInclude(ctx)
		return sshIncludeAnswer(yes), err
	}, notes); err != nil {
		return made, err
	}
	return made, nil
}

// WatchProvisioning says what a discobox that is not usable yet is being made
// to do, on the same reading of the same record `discobox run` narrates from.
func (d *apiDataSource) WatchProvisioning(ctx context.Context, sandboxID string, report func(string), ui tui.ProvisionWaitUI) {
	wait := provisionWait{line: report, detail: ui.Rows, pick: ui.Pick}
	if ui.Failed != nil {
		wait.print = func(format string, args ...any) { ui.Failed(strings.Split(fmt.Sprintf(format, args...), "\n")) }
	}
	d.app.watchProvisioning(ctx, d.projectID, sandboxID, wait)
}

// ProvisionLogs reads a discobox's provisioning log stream, the one
// `discobox provision` reads. A discobox that cannot serve it, stopped or
// older, gives what it last reported in its place, and why there is no log.
func (d *apiDataSource) ProvisionLogs(ctx context.Context, sandboxID string, items []string, tail int, follow bool, onStatus func(provisionspec.Status), onLine func(provisionspec.LogRecord)) error {
	err := d.app.readProvisionLogs(ctx, d.projectID, sandboxID, provisionLogQuery{items: items, tail: tail, follow: follow}, func(status provisionspec.Status) error {
		onStatus(status)
		return nil
	}, func(record provisionspec.LogRecord) error {
		onLine(record)
		return nil
	})
	if !provisionLogsUnavailable(err) {
		return err
	}
	client, clientErr := d.app.apiClient()
	if clientErr != nil {
		return err
	}
	if status, ok, readErr := recordedProvision(ctx, client, d.projectID, sandboxID); readErr == nil && ok {
		onStatus(status)
	}
	return err
}

// DeliverSource delivers the source a parked discobox is waiting for before
// the workspace attaches to it (ADR 26-09-24-005); see deliverBeforeAttach.
func (d *apiDataSource) DeliverSource(ctx context.Context, sandboxID string, report func(string), credentials tui.CredentialUI) error {
	defer d.changedBox(sandboxID)
	ctx, err := resolveGitCredentials(ctx)
	if err != nil {
		return err
	}
	return d.app.deliverBeforeAttach(ctx, d.client, d.projectID, sandboxID, report, tuiCredentialDeliveryOptions(ctx, credentials))
}

// Do runs a lifecycle verb against one sandbox. These go straight to the API
// rather than through their Cobra commands: the commands print a sandbox table
// on success, and the window reports on its own status line instead.
func (d *apiDataSource) Do(ctx context.Context, verb tui.Verb, sandboxID string, credentials tui.CredentialUI) (string, error) {
	defer d.changedBox(sandboxID)
	ctx = requestprogress.Observe(ctx, credentials.Report)
	switch verb {
	case tui.VerbStart:
		var err error
		ctx, err = resolveGitCredentials(ctx)
		if err != nil {
			return "", err
		}
		delivered, err := d.app.deliverInsteadOfStart(ctx, d.client, d.projectID, sandboxID, nil, tuiCredentialDeliveryOptions(ctx, credentials))
		if err != nil || delivered {
			return "", err
		}
		res, err := d.client.StartSandbox(ctx, &apimodel.StartSandboxBody{},
			apiclientgen.StartSandboxParams{ProjectId: d.projectID, SandboxId: sandboxID})
		if err != nil {
			return "", err
		}
		_, err = expectResponse[apimodel.Sandbox](res)
		return "", err

	case tui.VerbStop:
		res, err := d.client.StopSandbox(ctx, &apimodel.StopSandboxBody{},
			apiclientgen.StopSandboxParams{ProjectId: d.projectID, SandboxId: sandboxID})
		if err != nil {
			return "", err
		}
		_, err = expectResponse[apimodel.Sandbox](res)
		return "", err

	case tui.VerbPause:
		res, err := d.client.SuspendSandbox(ctx, &apimodel.SuspendSandboxBody{},
			apiclientgen.SuspendSandboxParams{ProjectId: d.projectID, SandboxId: sandboxID})
		if err != nil {
			return "", err
		}
		_, err = expectResponse[apimodel.Sandbox](res)
		return "", err

	case tui.VerbUpgrade:
		res, err := d.client.UpgradeSandbox(ctx, &apimodel.UpgradeSandboxBody{},
			apiclientgen.UpgradeSandboxParams{ProjectId: d.projectID, SandboxId: sandboxID})
		if err != nil {
			return "", err
		}
		_, err = expectResponse[apimodel.Sandbox](res)
		return "", err

	case tui.VerbRepair:
		// Repair converges in the request (ADR 0035), so this call is as long
		// as the rebuild is — the window shows its busy line meanwhile.
		res, err := d.client.RepairSandbox(ctx, apiclientgen.RepairSandboxParams{ProjectId: d.projectID, SandboxId: sandboxID})
		if err != nil {
			return "", err
		}
		record, err := expectResponse[apimodel.Sandbox](res)
		if err != nil {
			return "", err
		}
		// A discobox still owed its delivery is rebuilt parked, not started
		// (ADR 26-11-03-618 §2): opening it from here delivers it.
		if sandboxOwedSource(*record) {
			return "waiting for its source", nil
		}
		return "", nil

	case tui.VerbArchive:
		// The way back is said as the console's own keys, as rm says it as the
		// command (archiveSandbox). The archived row leaves the list at once,
		// hidden until archived boxes are shown, so U alone would act on the
		// row the cursor fell to: A comes first.
		archive, err := deleteSandbox(ctx, d.client, d.projectID, sandboxID)
		if err != nil {
			return "", err
		}
		kept, ok := archiveKept(archive)
		if !ok {
			return kept, nil
		}
		return kept + "; until then A lists archived boxes and U unarchives it", nil

	case tui.VerbUnarchive:
		res, err := d.client.UnarchiveSandbox(ctx, apiclientgen.UnarchiveSandboxParams{ProjectId: d.projectID, SandboxId: sandboxID})
		if err != nil {
			return "", err
		}
		return "", expectNoContent[apiclientgen.UnarchiveSandboxAccepted](res)

	case tui.VerbPurge:
		res, err := d.client.PurgeSandbox(ctx, apiclientgen.PurgeSandboxParams{ProjectId: d.projectID, SandboxId: sandboxID})
		if err != nil {
			return "", err
		}
		return "", expectNoContent[apiclientgen.PurgeSandboxNoContent](res)

	default:
		return "", fmt.Errorf("unknown action %q", verb)
	}
}

// Rename gives a sandbox a new name, through the meta write `discobox rename`
// makes (ADR 26-10-12-026): the name is the sandbox's own, in its meta file,
// and is what a listing shows for it from then on. It is not the configured
// name, which `discobox admin box update --name` edits and a row stops showing
// as soon as the harness titles its terminal.
func (d *apiDataSource) Rename(ctx context.Context, sandboxID, name string) error {
	defer d.changedBox(sandboxID)
	body := &apimodel.UpdateSandboxMetaBody{Name: apiclientgen.NewOptString(name)}
	res, err := d.client.UpdateSandboxMeta(ctx, body, apiclientgen.UpdateSandboxMetaParams{ProjectId: d.projectID, SandboxId: sandboxID})
	if err != nil {
		return err
	}
	_, err = expectResponse[apimodel.Sandbox](res)
	return err
}

// AddressedServer matches an address's server half against the servers the
// window lists: by endpoint first, the way serverKey makes one server of two
// spellings, and then by the peer ID the address names, against each
// server's — recorded, or asked of it once (ADR 26-11-03-113 §4). Only the
// servers already listed are asked, all at once, so one that is slow costs
// the press its bound rather than every server after it its turn.
func (d *apiDataSource) AddressedServer(ctx context.Context, address string) (string, bool, error) {
	set, err := d.app.servers()
	if err != nil {
		return "", false, err
	}
	named := func(s *server) (string, bool, error) {
		// A window with one server names none on its rows.
		if len(set) == 1 {
			return "", true, nil
		}
		return s.name, true, nil
	}
	key := serverKey(address)
	for _, s := range set {
		if serverKey(s.address) == key {
			return named(s)
		}
	}
	peer := addressPeerID(address)
	if peer == "" {
		return "", false, nil
	}
	ids := make([]string, len(set))
	answered := make([]bool, len(set))
	var wg sync.WaitGroup
	for i, s := range set {
		wg.Go(func() { ids[i], answered[i] = d.serverPeerID(ctx, s) })
	}
	wg.Wait()
	var silent []string
	for i, s := range set {
		if samePeer(peer, ids[i]) {
			return named(s)
		}
		if !answered[i] {
			silent = append(silent, s.name)
		}
	}
	if len(silent) > 0 {
		return "", false, fmt.Errorf("%s did not say what peer ID it has", strings.Join(silent, ", "))
	}
	return "", false, nil
}

// serverPeerID is a listed server's peer ID: the one it was registered with,
// or the one its address names, or else what it says when asked, kept for the
// next time. answered is false only for a server that could not be asked in
// time; one that answered that it has none (a server from before ADR 0117)
// answered, with an empty ID.
func (d *apiDataSource) serverPeerID(ctx context.Context, s *server) (id string, answered bool) {
	d.mu.Lock()
	id = s.id
	d.mu.Unlock()
	if id != "" {
		return id, true
	}
	if id = addressPeerID(s.address); id == "" {
		ctx, cancel := context.WithTimeout(ctx, serverInfoTimeout)
		defer cancel()
		identity := s.app.serverIdentity(ctx)
		if identity.Failed {
			return "", false
		}
		id = identity.PeerID
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if s.id == "" {
		s.id = id
	}
	return s.id, true
}

// Addresses is how to reach one discobox from a shell on this machine: the ssh
// command that opens a session in it, and the git URL of its primary source.
//
// Resolving them writes the project's managed ssh_config, which is the only
// thing that makes either of them true: the server binds no SSH port, so the
// host in both strings exists nowhere but that file and the ProxyCommand in it
// (ADR 0057, ADR 0074). The window prints them so that reaching a discobox
// stops looking like something only this window can do — and printing an
// address that would not have connected would be worse than printing none.
//
// It writes for every ssh installation on this machine, which on WSL is two.
// The Windows one failing is not fatal here, the way it is for a Windows VS
// Code: what is being printed is a command for a shell, and the shell someone
// is reading this in is this side's.
//
// The notes go nowhere. Every other caller of this work has a screen for them —
// a shell's scrollback, a status line, the launcher's busy line — and this one
// has a card up over the window, whose rows are the answer being waited on:
// "wrote …/config" is not what someone opening the picker is reading for. What
// went wrong still comes back as the error, which the card puts on the row it
// could not fill.
func (d *apiDataSource) Addresses(ctx context.Context, sandboxID string) (tui.Addresses, error) {
	// A Windows ssh that cannot be resolved from WSL leaves this side's, which
	// is the one the shell reading this is running, and machineSSHTargets errors
	// only when that one is missing too.
	targets, err := machineSSHTargets(ctx)
	if err != nil {
		return tui.Addresses{}, err
	}
	silent := noteFunc(func(string, ...any) {})
	remote, err := d.app.sandboxSSHRemote(ctx, targets.all, d.client, d.projectID, sandboxID, "", nil, silent)
	if err != nil {
		return tui.Addresses{}, err
	}
	return tui.Addresses{SSH: "ssh " + remote.host, Git: tools.Remote{Host: remote.host, Workdir: remote.folder, WorkingRoot: remote.workingRoot}.GitURL()}, nil
}

// Tools is every tool one sandbox can be worked on with (ADR 0125).
func (d *apiDataSource) Tools(ctx context.Context, sandboxID string) ([]tui.Tool, error) {
	catalog, _, err := d.app.toolCatalog(ctx, d.client, d.projectID, sandboxID)
	if err != nil {
		return nil, err
	}
	return tuiTools(catalog), nil
}

func tuiTools(catalog []tools.Definition) []tui.Tool {
	out := make([]tui.Tool, 0, len(catalog))
	for _, def := range catalog {
		t := tui.Tool{
			ID:      def.ID,
			Key:     def.Key,
			Label:   terminalSafe(def.Label()),
			Detail:  terminalSafe(def.Description),
			Host:    def.Runs == tools.RunsHost,
			Problem: terminalSafe(def.Problem),
		}
		for _, file := range def.Files {
			t.Files = append(t.Files, tui.ToolFile{Tool: def.ID, Name: file.Name, Home: file.Home, Default: file.Default})
		}
		out = append(out, t)
	}
	return out
}

// RunHostTool hands one sandbox to a tool that runs on this machine: the same
// run `discobox tools <id>` makes, with its own program discovery and its own
// ssh_config handling.
//
// Nothing it writes reaches the screen. The window is a full-screen program
// that a stray line of stderr would draw over, and the progress reporting —
// which key it enrolled, which config it wrote — is not what someone pressing a
// key in a list is waiting to read. What went wrong still comes back as the
// error, which the status line reports.
func (d *apiDataSource) RunHostTool(ctx context.Context, sandboxID, toolID string) error {
	catalog, _, err := d.app.toolCatalog(ctx, d.client, d.projectID, sandboxID)
	if err != nil {
		return err
	}
	def, err := findTool(catalog, toolID)
	if err != nil {
		return err
	}
	if def.Runs != tools.RunsHost {
		return fmt.Errorf("tool %s runs in the discobox, not here", toolID)
	}
	target := toolTarget{app: d.app, client: d.client, projectID: d.projectID, sandboxID: sandboxID}
	silent := noteFunc(func(string, ...any) {})
	return d.app.runHostTool(ctx, def, target, "", nil, strings.NewReader(""), io.Discard, io.Discard, nil, silent)
}

func tuiCredentialDeliveryOptions(ctx context.Context, ui tui.CredentialUI) sandboxcreate.DeliveryOptions {
	policy, path := sandboxcreate.GitCredentialPolicy(ctx)
	options := sandboxcreate.DeliveryOptions{Credentials: policy, ConfigPath: path}
	if !sandboxgit.Noninteractive(ctx) {
		options.ConfirmCredential, options.RunCredential = ui.Confirm, ui.Run
	}
	return options
}

func (d *apiDataSource) GitCredentialPolicy(ctx context.Context) (string, error) {
	ctx, err := resolveGitCredentials(ctx)
	if err != nil {
		return "", err
	}
	policy, _ := sandboxcreate.GitCredentialPolicy(ctx)
	return string(policy), nil
}
