// Package tui is the `discobox console` window: it opens on the sandboxes you
// already have, with a prompt for a new one a press of Esc away — and in that
// prompt when there are none.
//
// It runs on the alternate screen: it takes the whole terminal while it is up,
// and leaves what was on screen before exactly as it was when it exits. Actions
// that own the terminal, such as an editor, suspend the window, which
// drops back to the primary screen and hands them the real streams; attach and
// a shell are drawn in the window itself.
package tui

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/discobox-ai/discobox/cli/internal/attention"
	"github.com/discobox-ai/discobox/cli/internal/clipimage"
	"github.com/discobox-ai/discobox/cli/internal/clipwatch"
	"github.com/discobox-ai/discobox/cli/internal/keys"
	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
	"github.com/discobox-ai/discobox/pkg/version"
	"github.com/discobox-ai/discobox/termpane"
	"github.com/discobox-ai/x/selection"
)

type focusArea int

const (
	// The prompt is where the cursor starts. Nothing has to be pressed to
	// begin describing a new sandbox: typing is the default mode.
	focusPrompt focusArea = iota
	focusList
	// The filter, in the header: one line saying what the list is narrowed
	// to, which Enter opens as a card (filter.go). It sits above the list on
	// screen, so Up off the top of the list reaches it, and it is the top.
	focusFilter
	// A sandbox's terminal, drawn in place of everything else. While it has
	// focus every key belongs to the sandbox except the detach prefix.
	focusPane
)

// Model is the launcher window.
type Model struct {
	paletteReveal *paletteReveal

	palette       *palette
	paletteRecent map[boxRef]int
	paletteUsage  map[string]int
	paletteClock  int

	gitPolicyGen uint64
	// reviewEnds counts the files changed sessions being ended in their
	// discoboxes, which EndReviews waits for (pullreview.go).
	reviewEnds sync.WaitGroup

	// unreachable is the servers the last listing was missing, as last
	// reported, and unreachableIsPrimary whether that report was about the
	// primary and so went out as an error. Both are what a repeat is measured
	// against; see reportUnreachable.
	unreachable          string
	unreachableIsPrimary bool

	// statusTerminal is what the window's terminal answered the OSC 7501
	// probe, and statusSent the record last sent to it; see programstatus.go.
	statusTerminal statusSupport
	statusSent     string

	// attributesOwed is the DA1 requests the terminal has not answered yet,
	// and exitRounds how many the way out has asked; see queryreplies.go.
	attributesOwed int
	exitRounds     int

	// The three things the window re-reads on the beat, each one at a time:
	// the listing, the machine readout, and the credential inbox. See poll.
	//
	// The listing and the inbox are asked for by actions as well as by the
	// beat — an archive, an approval — so both send the follow-up a skipped
	// read earns. The readout is the beat's alone: a skipped one is simply the
	// next tick's, and re-reading a slow machine back to back would be churn
	// nobody is waiting on.
	// detailFor is the focus the window last read a box's detail for
	// (readFocusDetail): a move to another box reads that one's, once.
	// detailSeq numbers those reads, so only the latest one's answer is
	// taken, and detailCancel ends the one still out when the focus moves
	// on: at most one is outstanding however fast the cursor goes.
	detailFor    boxRef
	detailSeq    int
	detailCancel context.CancelFunc
	listPoll     poll
	readoutPoll  poll
	inboxPoll    poll
	// alertPoll is the refused credentials, on its own read for the reason the
	// readout is: a listing that fails or hangs must not cost the inbox its
	// beat, and the two answer different questions.
	alertPoll poll
	// poolPoll is the pools listing, which the Pools page re-reads on the beat
	// while it is up: one at a time, each on poolsTimeout (loadPools).
	poolPoll poll
	// configFor is the server the harness, secret and pool rows were read for,
	// and optionsFor the one the run options' pools are (syncConfigServer).
	configFor, optionsFor string
	// poolReadCancel ends the pools read that is out, for a change of server
	// (abandonPoolsRead).
	poolReadCancel context.CancelFunc

	// renewSession is the tokens this window may renew without asking, each
	// with the exact command it was allowed to run (sessionKey), for as long
	// as the window runs (ADR 26-09-25-122 §5). renewing is the refresh
	// requests a renewal is out for, so a beat does not start a second.
	renewSession map[string]bool
	renewing     map[string]bool

	ctx context.Context
	ds  DataSource
	st  *styles

	width, height int
	ready         bool

	// screenWidth is the terminal's width; width is what the window draws in,
	// which is less the workspace tree while it is up. See tree.go.
	screenWidth int
	// widthMethod is how Bubble Tea's renderer measures what the window
	// draws: WcWidth until the terminal answers the mode 2027 query, which the
	// Windows 10 console never does. Every frame is drawn for it; see
	// forWidthMethod.
	widthMethod ansi.Method
	// parked is every workspace switched away from, by server and discobox id, still
	// attached; wsOpening is a workspace on its way up, before its primary.
	parked    map[boxRef]*workspace
	wsOpening bool
	// treeZones is the tree's own hit map. listFront is the list in the tree
	// holding the keys while a workspace is open; treeExpanded is the list
	// drawn as the whole home screen over it.
	treeZones    zones
	listFront    bool
	treeExpanded bool
	// treeHidden is the tree put away by its [x]; the leader's h off the
	// leftmost pane brings it back.
	treeHidden bool
	// newOpen is whether the new discobox page is open. See tree.go.
	newOpen bool
	// createNarrating is whether the busy line is a create's (create), which
	// is not the screen's to end when the screen is parked or closed
	// (endLiveScreen). Any other narration taking the line clears it.
	createNarrating bool
	// cursorOn is the box syncListCursor last found in the list.
	cursorOn boxRef
	// treeHoverX and treeHoverY are where the pointer rests over the tree,
	// -1 when it is elsewhere.
	treeHoverX, treeHoverY int
	// filesOpen is the files panel asked for, filesFront the panel holding
	// the keys, and filesZones its own hit map; filesHoverX and filesHoverY
	// are where the pointer rests over it, -1 elsewhere, filesDrag a press
	// held on one of its rows, and filesDrop a drop waiting for Enter. What it
	// shows is each workspace's own (workspace.fileTree). See files.go.
	filesOpen                bool
	filesFront               bool
	filesZones               zones
	filesHoverX, filesHoverY int
	filesDrag                *fileDrag
	filesDrop                *filesDropMsg

	list *sandboxList
	// resources is what Discobox has on this machine and what it is using,
	// refreshed on the listing's beat and drawn in the header. Zero until the
	// first report arrives, which draws nothing rather than zeroes.
	resources Resources
	prompt    textarea.Model
	opts      *optionSet
	logo      logo

	// draft is the prompt as the store last had it. The window writes only
	// when the field has moved away from it, so an idle window writes nothing
	// and a window closed mid-sentence has the sentence. See saveDraft.
	draft string

	// savedView is the header's filters as the store last had them, written only
	// when they move away from it. See view.go.
	savedView ListView

	// edits is the composer's kill ring and undo history — the readline state
	// the textarea does not keep for itself. See readline.go.
	edits promptEditor

	// requests is the project's pending credential requests, indexed by the
	// discobox they were asked from. Read on the same poll as the listing —
	// there is no client-facing event stream (ADR 0061) and an approval is
	// answered on human time — and it is what both the row's mark and the
	// workspace's banner are drawn from. See credentials.go.
	requests map[string][]CredentialRequest

	// allRequests is every pending request, the ones no discobox owns
	// included. The secrets screen counts and answers from it; the map above
	// only exists to mark rows.
	allRequests []CredentialRequest

	// rejections is every credential in the project an upstream has refused
	// and the server cannot renew (ADR 0132). Read on its own beat beside the
	// inbox, and drawn as the workspace's first band. See rejections.go.
	rejections []SecretRejection

	// dismissed is the bands somebody has dismissed, per discobox, each with
	// the occurrence it was dismissed on. See banner.go.
	dismissed map[dismissal][]string

	// attention is what each listed discobox was last seen waiting on, and
	// attentionReads which of the reads that say so have landed: the bell
	// rings for what is new once all have. See bell.go.
	attention      attention.Seen
	attentionReads attentionRead

	// harnesses is the project's harnesses: the screen that manages them, and
	// the listing the run options' harness choices are built from. It is read
	// whether or not the screen is up. See harnesses.go.
	harnesses *harnessList
	// pools are the configured server's, as last listed, for the run options'
	// Pool row: kept here because the panel is rebuilt when the session lands.
	pools []Pool

	// secrets is the project's credentials and the bindings standing on them:
	// the screen that manages them, and the operator's side of the credential
	// inbox. See secrets.go.
	secrets *secretList

	// poolRows is the Pools page's list (ADR 26-12-15-029 §3). See pools.go.
	poolRows *poolList

	// requestRows is the credential requests waiting on a person, drawn under
	// the secrets on that screen: what the project holds, and what is waiting
	// on it. table is which of the two has the keys. See requests.go.
	requestRows *requestList
	table       secretsTable

	// workspace is the open workspace screen, its fields promoted: the
	// discobox's terminals on the left, the primary among them, and its shells
	// as tabs on the right, both following the server. A workspace switched
	// away from in the tree is the same value, parked. See workspace.go.
	workspace
	// connecting is the exec ids with an attach in flight, so a poll that
	// still lists them does not open a second pane onto the same session.
	connecting map[string]bool
	// wsGen numbers workspaces. Detaching bumps it, and a poll tick or an
	// open still in flight from the one that was left is stale and dropped.
	wsGen int
	// execsPoll and servicesPoll are the workspace's two listings, each read
	// one at a time on the workspace's beat (see poll): a listing still out
	// when the beat comes round is left to answer, and the skipped read is
	// simply the next tick's, as the readout's is.
	execsPoll    poll
	servicesPoll poll
	// toolOpening is the tools with an attach in flight, keyed by tool id, so
	// the poll and the picker cannot open two panes onto one session.
	toolOpening map[string]bool
	// addresses is what each discobox answers to from a shell on this
	// machine, keyed by server and sandbox id, once the picker has asked. An entry that
	// is present and empty is a lookup still running — which is what keeps
	// reopening the picker from starting a second one — so absence, not a
	// zero value, is what means "never asked". See tools.go.
	addresses map[boxRef]resolvedAddresses
	// toolCatalogs is each discobox's tools, keyed by server and sandbox id, as the
	// picker last found them. See tools.go.
	toolCatalogs map[boxRef]resolvedTools
	// toolWanted is a tool asked for before its discobox's catalog arrived.
	toolWanted toolWant
	// copied is the address last taken off that card, so the row it came from
	// can say so. It is cleared when the card opens; see openTools.
	copied string

	// pendingRun is the run this window was opened to make — `discobox run`'s
	// own request — held until the harness listing lands. It is started from
	// there rather than from Init because the question the window asks ahead
	// of a create (a project with no default harness) is asked off that
	// listing, and a run started before it arrived would meet the server's
	// refusal instead of the question.
	pendingRun *RunRequest
	// askSource is whether that run left its source unsaid (`discobox run`
	// with no SOURCE), so the create card asks it before anything is made. The
	// card waits for the session as well as the harnesses: it is the session
	// that says what there is to cut from.
	askSource bool
	// harnessesAnswered is whether the first harness listing has come back,
	// listed or refused: the moment a pending run may go. See pendingRun.
	harnessesAnswered bool
	// oneRun is whether the window was opened to make one discobox and show
	// it. It is what the window is for, so the window ends with it: the
	// workspace it opens on the discobox it made closes the window when it is
	// left, exactly as `discobox attach`'s does. See WithRun.
	oneRun bool

	// attach is the discobox this window was opened as an attach on, and nil
	// for the launcher proper. `discobox run` and `discobox attach` open the
	// window on that discobox's workspace rather than drawing a terminal of
	// their own, so the window is that attach: leaving the workspace —
	// detaching, or the session ending — leaves the window, because there is
	// no list behind it that anybody asked for. See WithAttach.
	attach *Sandbox
	// consoleResume makes the report that tells the window's terminal to
	// reopen the console; nil without one. See WithConsoleResume.
	consoleResume func() string
	// bareShown is whether the last layout was for the bare window.
	bareShown bool
	// exitErr is what an attach that never came up ends the window with. Run
	// returns it, so the command that opened the window fails the way a plain
	// attach fails rather than reporting on a status line nobody is left to
	// read. See Model.exit.
	exitErr error

	nextPaneID int

	// mouseSeized is whether the leader plus m has taken the mouse from the
	// box: while set, nothing is forwarded and every event drives the panes'
	// own selection. Selection needs no seizing while nothing in the box has
	// asked for the mouse — it simply works — so this is for vim and htop and
	// their kind, when you would rather copy a stack trace than click on it.
	mouseSeized bool

	// boxLinkPress is whether the left button went down on a box link in a
	// pane: the press was the window's, so its drag and release are too, and
	// the program in the pane hears of none of it. boxLinkClicked is whether
	// the last press counted (countClick) was one, which is how the second
	// press of a double click is told apart (boxLinkEcho). See boxlinks.go.
	boxLinkPress   bool
	boxLinkClicked bool

	// mouseCapture is the pane a left-button gesture started in, which owns
	// every mouse event until the button is released: a drag that crosses a
	// border must not change hands mid-gesture. Zero when no gesture is open.
	mouseCapture int

	// The chrome's own selection — header, hints, borders — behind the
	// panes' rich one; see chrome.go. lastFrame is the frame as last
	// composed, which is what a chrome press selects from, and chromeShot is
	// what the selection read when it was made.
	chromeGrid    *frameGrid
	chromeSel     *selection.Model
	chromeShot    string
	chromeCapture bool
	lastFrame     string

	// zones is where the last frame's controls landed, recorded as it was
	// drawn, so a press is a lookup rather than the layout computed a second
	// time. See zones.go and ADR 0088 §3.
	zones zones

	// primaryText is the last thing selected in the window, which is what the
	// middle button pastes — X11's primary selection, kept here because the
	// window took the terminal's over when it started reporting the mouse.
	primaryText string

	// promptCapture is a selection being dragged inside the composer, which
	// owns every event until the button comes up. The composer's selection is
	// the textarea's own rather than the chrome's: it is a field, and a
	// selection there has to be one typing replaces. See ADR 0088 §2.
	promptCapture bool
	// clicks counts a run of presses on one cell, so the second press on a row
	// can mean "open it" where the first meant "point at it".
	clicks         int
	clickX, clickY int
	clickAt        time.Time
	// clickBox is the box whose tree row the last press landed on: a second
	// press on the same cell is a double click only on the same box, since a
	// listing that reordered the tree between the two would otherwise start
	// one the first press never pointed at.
	clickBox boxRef
	// now is the clock the window counts elapsed time against: the
	// double-click window above, and how long a read has been out (see poll),
	// which is what decides whether the band says the listing is late. One
	// clock rather than one per reader, so a test that replaces it moves both
	// — a fake that jumps an hour a press, for two presses that mean two
	// gestures, also means every read it takes is late.
	now func() time.Time

	// hoverX and hoverY are where the pointer is resting, so a control can be
	// drawn as live before it is pressed. Off the window until it has moved
	// once: nothing is under a pointer that has not been seen.
	hoverX, hoverY int

	// tabSpans is where each visible tab label sits in the shell box's top
	// border, recorded as the strip is drawn (tabbedEdge) so a click on
	// [2 bash] can mean tab 2. Box-relative columns.
	tabSpans []tabSpan

	// banner is where the workspace's attention band sits, and which band it
	// is, recorded as it is drawn so a press can be matched against the frame
	// on screen. See banner.go.
	banner bannerSpan

	// buttonSpans is where the boxes' bracketed top-border controls sit,
	// recorded as their borders are drawn — the tool window's [-] and [x]
	// (toolControls), or a column's [+] and [x] (columnControls). Absolute
	// screen columns.
	buttonSpans []buttonSpan

	// leaderKey is the pane's prefix; empty takes the default. See Model.leader.
	leaderKey string

	// leaderArmed is the leader held open on one of the window's own screens,
	// where there is no termpane to own the prefix. It is set by the leader
	// and consumed by the very next key, so it can never outlive the sequence
	// that opened it.
	leaderArmed bool

	// shimmer is the frame the opening glint is on, or zero when there is none.
	// See shimmer.go.
	shimmer int
	noise   *rand.Rand

	// pulsing is whether the credential band's chip is throbbing, pulse the
	// beat it is on, and pulseGen which run of the clock owns it. See
	// armBannerPulse.
	pulsing  bool
	pulse    int
	pulseGen int

	focus       focusArea
	optionsOpen bool
	// secretsOpen is whether the secrets screen has the window, on the same
	// terms the harnesses screen has it.
	secretsOpen bool
	// poolsOpen is whether the Pools page has the window, on the same terms
	// again.
	poolsOpen bool

	// audit is the audit screen, drawn over the workspace while it is up, and
	// auditGen counts its openings. See audit.go.
	audit    *auditScreen
	auditGen int

	// harnessesOpen is whether the harnesses screen has the window. Like the
	// options panel it stands in place of the launcher rather than inside it, and
	// every key belongs to it while it is up.
	harnessesOpen bool
	dialog        *dialog

	session Session
	// sessionRead is whether the session has come back, read or not: the
	// filters the list is drawn through are as settled as they will get.
	sessionRead bool
	// opened is whether the window has decided where it opens — on the first
	// discobox, or in the composer when there is none. See openOnList.
	opened  bool
	status  string
	statusE bool
	// statusW marks status as a warning a create reported: it does not expire
	// with time, as a message does, and goes when the next key or click does.
	statusW bool
	quit    bool

	// busy is what the window is waiting on — creating a sandbox, running a
	// verb — shown in place of the key hints so a slow server does not read as
	// a dead window. An operation that can say more than "busy" replaces it as
	// it goes; see narration.go.
	busy string

	// submitting is a create sent and not yet answered: from Enter until the
	// server has taken it or turned it down. The composer is read-only for
	// that stretch — its text is what is being sent, and it is either about to
	// be spent or about to be handed back, so neither answer should land on an
	// edit made in between.
	submitting bool
	// composerStyles are the composer's own styles, which a submit greys
	// the text of and its answer puts back (setSubmitting).
	composerStyles textarea.Styles

	// busyGen numbers the operations that narrate themselves onto the busy
	// line, so a report from one the window has moved on from is dropped rather
	// than overwriting what replaced it.
	busyGen int

	// stopNarrating ends a narration that follows something other than a call —
	// the provisioning watch, which runs until it is told to stop.
	stopNarrating func()

	// provisionWait is the busy line's report while an attach waits on
	// provisioning, with the item rows and log drawn under it in the waiting
	// dialog and the opening workspace (watchProvisioning).
	provisionWait provisionWaitView

	// provisioning is the provisioning view whose log is being read
	// (openProvisioning), until its card goes.
	provisioning *provisionView

	// exec hands a terminal-owning action to the runtime, which releases the
	// terminal around it. It is a field only so a test can run one without a
	// terminal to release; nothing in the window ever replaces it.
	exec func(tea.ExecCommand, tea.ExecCallback) tea.Cmd

	// copyOS writes the OS clipboard. A field for the same reason exec is:
	// a test copy must not clobber the developer's actual clipboard.
	copyOS func(string) error

	// readClipboard reads the images on the OS clipboard, for an image paste
	// (imagepaste.go). A field for the same reason copyOS is: a test paste
	// must not read the developer's actual clipboard.
	readClipboard func(context.Context) ([]clipimage.Image, error)

	// clipWatch keeps up with the Windows clipboard, so a dictation tool's
	// Ctrl-V can be answered with the text it pasted before the tool puts the
	// clipboard back (imagepaste.go). Run starts it; nil, and never live,
	// everywhere else — a test included. clipWatchReported is set once the
	// window has said why a watch that should be running is not.
	clipWatch         *clipwatch.Watcher
	clipWatchReported bool

	// openOS hands a URL to this machine's URL handler, for the header's
	// links. A field for the same reason copyOS is: a test press must not
	// open a browser on the developer's screen.
	openOS func(string) error

	// statusGen counts messages, so a timer can tell whether it is the last one
	// out.
	statusGen int

	// copySize is the measurement behind the "copy this directory?" question:
	// the running total, the walk's stop, and the dialog the number is being
	// written into, which is what says the answer has not been given yet.
	copySize   func() DirectoryTotal
	copyStop   func()
	copyDialog *dialog
	copyDir    string
}

// Option configures the window at construction.
type Option func(*Model)

// WithLeader sets the pane's prefix key, as the keys package normalizes it.
// Empty takes the default.
func WithLeader(key string) Option {
	return func(m *Model) { m.leaderKey = key }
}

// WithHarnesses opens the window on the harnesses screen, which is what
// `discobox configure` is: the same window, opened on the screen that command is
// about.
func WithHarnesses() Option {
	return func(m *Model) { m.harnessesOpen = true }
}

// WithAttach opens the window on one discobox's workspace, which is what
// `discobox run` and `discobox attach` are: the window is that attach rather
// than a launcher that happens to have one open. Leaving the workspace closes the window
// instead of falling back to a list nobody asked for.
func WithAttach(sandbox Sandbox) Option {
	return func(m *Model) { m.attach = &sandbox }
}

// WithConsoleResume gives the window the OSC 7577 report that tells its
// terminal how to reopen the console (cli's programresume.go), made when it
// is sent, or empty when that terminal takes none. A window opened on one
// box or one run sends it as it becomes the whole console (showAllBoxes),
// since from then on reopening it means the console, not that one box.
func WithConsoleResume(report func() string) Option {
	return func(m *Model) { m.consoleResume = report }
}

// WithRun opens the window on one run: `discobox run` builds its request from
// its flags and hands it over rather than creating the discobox itself, so a
// question it left open — the source, or copying a directory in no repository;
// uncommitted work it has already answered — is the window's own dialog, the wait is the
// window's own screen, and what it lands on is the workspace. The window is
// that run, so it closes when the workspace it opened is left.
//
// askSource is a run whose source the command left unsaid: rather than cutting
// it from the directory the command ran in, the window puts the create card up
// first, holding every other flag the command was given.
func WithRun(req RunRequest, askSource bool) Option {
	return func(m *Model) { m.oneRun, m.pendingRun, m.askSource = true, &req, askSource }
}

func New(ctx context.Context, ds DataSource, options ...Option) *Model {
	color := detectColor()
	st := newStyles(color)

	ta := textarea.New()
	ta.ShowLineNumbers = false
	ta.CharLimit = 0
	// Emacs mode, the whole of it. See readline.go.
	ta.KeyMap = promptKeyMap()
	// The field is as tall as what is in it, wrapped rows counted, and stops
	// growing at promptMaxRows — past that it scrolls under the cursor.
	ta.DynamicHeight = true
	ta.MinHeight = 1
	ta.MaxHeight = promptMaxRows
	// Claude Code's composer: one chevron on the first line, continuation
	// lines aligned under the text rather than under the chevron.
	ta.SetPromptFunc(2, func(info textarea.PromptInfo) string {
		if info.LineNumber == 0 {
			return "❯ "
		}
		return "  "
	})
	// A colorless terminal gets the zero styles, which are the identity: what
	// it is shown is the text. Anywhere else the composer carries the window's
	// own accent on its chevron, and no cursor-line background — the composer is
	// one field, not a list with a row picked out.
	composer := textarea.Styles{}
	if st.color {
		composer = textarea.DefaultDarkStyles()
	}
	composer.Focused.Prompt = st.chipOn
	composer.Blurred.Prompt = st.dimText
	composer.Focused.CursorLine = lipgloss.NewStyle()
	ta.SetStyles(composer)
	ta.Focus()

	session := Session{DefaultProject: "default", PrimaryServer: ds.PrimaryServer()}
	m := &Model{
		ctx:            ctx,
		ds:             ds,
		st:             st,
		list:           newSandboxList(session),
		harnesses:      newHarnessList(),
		secrets:        newSecretList(),
		poolRows:       newPoolList(),
		requestRows:    newRequestList(),
		prompt:         ta,
		composerStyles: composer,
		logo:           newLogo(color),
		focus:          focusPrompt,
		session:        session,
		exec:           tea.Exec,
		copyOS:         func(text string) error { return osClipboard(ctx, text) },
		readClipboard:  clipimage.Clipboard,
		openOS:         func(url string) error { return OpenURL(context.WithoutCancel(ctx), url) },
		chromeGrid:     &frameGrid{},
		noise:          newNoise(),
		now:            time.Now,
		hoverX:         -1,
		treeHoverX:     -1,
		treeHoverY:     -1,
		filesHoverX:    -1,
		filesHoverY:    -1,
		hoverY:         -1,
	}
	m.chromeSel = selection.New(m.chromeGrid)
	// The label above the field already says what an empty prompt does, and the
	// placeholder is gone the moment you type.
	m.prompt.Placeholder = m.placeholder()
	for _, option := range options {
		option(m)
	}
	m.opts = newOptions(session)
	return m
}

// oneShot reports whether this window is one command's own — `discobox run` or
// `discobox attach` — rather than the launcher. Such a window opens on the
// discobox it is about, never shows the prompt or the list, and goes when the
// workspace does.
func (m *Model) oneShot() bool { return m.oneRun || m.attach != nil }

// made is the discobox a window opened on one run made, as the listing last
// had it — its name is the primary terminal's title once there is one, which
// the create could not know. It is nil for any other window, and for a run
// whose window was left before the create came back: that discobox may still
// come up, and nothing here knows what it is called. Such a run's window is
// the attach on what it made, so that is where it is kept (see created).
func (m *Model) made() *Sandbox {
	if !m.oneRun || m.attach == nil {
		return nil
	}
	for _, s := range m.list.all {
		if m.boxRef(s) == m.boxRef(*m.attach) {
			return &s
		}
	}
	return m.attach
}

// Init loads what the window is drawn from. The session comes first because the
// header and the filter are read from it; the listing and the harnesses follow
// on their own, so a slow server delays the rows rather than the window. The
// harnesses are read here rather than when their screen is opened because the
// run options offer them as the harness to run.
func (m *Model) Init() tea.Cmd {
	cmds := []tea.Cmd{textarea.Blink, m.probeProgramStatus(), m.loadSession(), m.refresh(), m.awaitListingChange(), m.loadResources(), m.loadCredentialRequests(), m.loadHarnesses(), m.loadPools(), m.tick(), m.startShimmer()}
	// An attach opens on its workspace rather than on the prompt, from the row
	// the command already has: waiting for the listing to come back would hold
	// the attach behind a request it does not need. The listing is still read,
	// because the header and the workspace's keys take the discobox off it as
	// it moves (currentBox).
	//
	// Until the terminal is up the window says what it is waiting for, on the
	// same screen a run's wait uses. A window that is one command's own has no
	// list to sit on while it waits, and the list of everything else is not
	// what somebody who named one discobox is looking at.
	if m.attach != nil {
		m.dialog = m.waitDialog("Opening "+sandboxLabel(*m.attach), "attaching")
		cmds = append(cmds, m.openWorkspace(*m.attach, false))
	}
	// A run is not started here — it waits for the harnesses, see pendingRun —
	// but the window says what it is for from the first frame rather than
	// showing the list of everything else while the run it was opened for gets
	// going.
	if m.oneRun {
		m.dialog = m.waitDialog(creatingTitle, "starting")
	}
	return tea.Batch(cmds...)
}

// exit ends an attached window, carrying whatever ended it back to the command
// that opened it. Nothing is reported on screen: the window is going, and the
// command it belongs to is what reports.
func (m *Model) exit(err error) tea.Cmd {
	// The first way out is the one the command reports: an answer that lands
	// after the window has already gone must not write over it.
	if m.quit {
		return nil
	}
	m.exitErr = err
	return m.closeWindow()
}

// ---------------------------------------------------------------------------
// commands

// tick is how the window sets every timer it sets. It is tea.Tick; it is
// named here so a timer is one thing a test can tell from a command doing
// work: a test waits for work to finish, and a timer, which by design fires
// later than anything a test waits for, it does not (testsupport_test.go).
var tick = tea.Tick

// listen wraps every command that waits by design for something to happen —
// a terminal's next output or event, an audit or narration feed's next line,
// a follow — rather than doing work and returning. It is the command itself;
// it is named here so a test can tell a listener from work, as tick tells it
// a timer: a test waits for work to finish, and runs a listener only when it
// has queued what the listener waits for (testsupport_test.go).
var listen = func(cmd tea.Cmd) tea.Cmd { return cmd }

// refreshEvery is how often the listing is re-read. A sandbox's state changes
// without anything here asking it to — it starts, it stops, an upgrade appears
// — so the window follows the server rather than waiting to be told. Where a
// server streams its events, the data source decides what a beat costs: the
// box in focus, the boxes an event marked, and a whole listing only now and
// then (ADR 26-12-03-793); an event also wakes the window between beats
// (awaitListingChange).
const refreshEvery = 5 * time.Second

// listingSlowAfter is how long a refresh may be out before the window says it
// is still listing: one refresh apart, so what is called late is a refresh
// still out when the next one was due — the point at which the rows on screen
// have stopped keeping up. Anything quicker than that is an ordinary poll and
// is worth saying nothing about; a threshold shorter than a refresh would put
// the band up and take it down again on every cycle against a server that is
// merely not local, which is the always-on indicator this is written to avoid.
//
// A registered server slow enough to matter is named where its rows go
// (Listing.Waiting) rather than here; this is the whole listing being late,
// which is what a window with one server has instead.
const listingSlowAfter = refreshEvery

// listingStaleAfter is how old the rows on screen may get before they say how
// old they are (sandboxList.listedAgo). Three refreshes: an ordinary poll
// leaves them at most one refresh and a round trip old, and a server that
// takes a few seconds to list is merely remote — but rows that have missed
// two refreshes in a row are rows that have stopped following the server,
// and drawn as though they had not, they are a window that looks stuck.
const listingStaleAfter = 3 * refreshEvery

// poll is one thing the window re-reads on the beat: when the request still
// out was sent, and whether another read was asked for while it was out.
//
// One at a time is the rule every one of them follows. A second request while
// the first has not landed asks a server that is not answering to answer twice,
// and against one that has stopped it is how a window open for an hour ends up
// holding hundreds of them. The rule lives here rather than as a flag beside
// each load because the three copies it replaced had already drifted apart:
// one of them dropped the read an action asked for, and one called a refresh
// late that had gone out a moment earlier.
type poll struct {
	// since is when the request still out was sent, zero when none is.
	since time.Time
	// again records a read asked for while one was out. The answer in flight
	// was taken before the asking, so it does not answer it.
	again bool
	// sent counts the reads sent, so the one out is read number sent. It is
	// what says whether a read went out before or after something happened
	// here: a count, never a clock, whose ticks two moments a few
	// milliseconds apart can share.
	sent uint64
}

// start reports whether to send a request now, recording that another was
// wanted when one is already out.
func (p *poll) start(now time.Time) bool {
	if !p.since.IsZero() {
		p.again = true
		return false
	}
	p.since, p.again = now, false
	p.sent++
	return true
}

// landed takes the answer, and reports whether a read asked for while it was
// out is still owed. Whoever acts on that sends exactly one more, however many
// were asked for.
func (p *poll) landed() bool {
	p.since = time.Time{}
	owed := p.again
	p.again = false
	return owed
}

// abandon gives up on the request still out, so the next start sends one at
// once. The caller ends that request, and tells its late answer from the next
// one's by its number (sent).
func (p *poll) abandon() {
	p.since, p.again = time.Time{}, false
}

// late reports whether the request still out has been out longer than after.
// It is elapsed time rather than a timer firing, because nothing ties a timer
// to the request that armed it: one left over from a request that landed in
// milliseconds would otherwise pass judgement on whatever is out when it goes
// off, and every coalesced follow-up arms another.
func (p *poll) late(now time.Time, after time.Duration) bool {
	return !p.since.IsZero() && now.Sub(p.since) >= after
}

// reread is the reads the beat makes one at a time (poll), and what Ctrl-L
// re-reads on the press: pressing it while a read is out asks for another the
// moment that one lands rather than stacking a second on a server that has not
// answered the first.
func (m *Model) reread() tea.Cmd {
	return tea.Batch(m.refresh(), m.loadResources(), m.loadCredentialRequests(), m.loadSecretRejections(), m.rereadPools())
}

// rereadNow is Ctrl-L's re-read. A press is a question — is this current? —
// so a listing that is already out and late (listingSlowAfter, the same
// threshold the band says "still listing" at) is answered in words rather than
// by a read that quietly waits behind it. A read out for less than that is an
// ordinary poll, which with several servers can spend listPatience waiting.
func (m *Model) rereadNow() tea.Cmd {
	out := m.listPoll.since
	cmd := m.reread()
	if out.IsZero() || !m.listPoll.late(m.now(), listingSlowAfter) {
		return cmd
	}
	return tea.Batch(cmd, m.report(false, "still listing — the last read went out %s ago", m.now().Sub(out).Round(time.Second)))
}

func (m *Model) tick() tea.Cmd {
	return tick(refreshEvery, func(time.Time) tea.Msg { return tickMsg{} })
}

func (m *Model) loadSession() tea.Cmd {
	return func() tea.Msg {
		session, err := m.ds.Session(m.ctx)
		return sessionLoadedMsg{session: session, err: err}
	}
}

// refresh re-reads the listing, unless one is already out — then it is asked
// for again the moment that one lands (poll.landed). A second request while
// the first has not landed asks a server that is not answering to answer
// twice, and against one that has stopped it is how a window open for an hour
// ends up holding hundreds of them; but dropping it outright would lose the
// read an action asked for, since the answer already in flight was taken
// before the action happened.
func (m *Model) refresh() tea.Cmd {
	if !m.listPoll.start(m.now()) {
		return nil
	}
	focus := m.listFocus()
	return tea.Batch(
		func() tea.Msg {
			listing, err := m.ds.List(m.ctx, focus)
			return listLoadedMsg{listing: listing, focus: focus, err: err}
		},
		tick(listingSlowAfter, func(time.Time) tea.Msg { return listingSlowMsg{} }),
	)
}

// listFocus is the box a listing reads afresh (DataSource.List): the open
// workspace's box, or else the row under the list's cursor. It is the box
// whose title, diff stat and ports somebody is reading, so it is the one
// that must not wait for the data source's next whole listing.
func (m *Model) listFocus() ListFocus {
	if m.hasWorkspace() || m.wsOpening {
		return ListFocus{Server: m.paneBox.Server, ID: m.paneBox.ID}
	}
	if s := m.list.current(); s != nil {
		return ListFocus{Server: s.Server, ID: s.ID}
	}
	return ListFocus{}
}

// awaitListingChange waits for the data source to say the listing moved — an
// event on a server's stream — and reads it then, rather than on the next
// beat. It is a listener (listen): it waits by design, and is set again each
// time it fires. A data source with nothing to tell it waits on the beat.
func (m *Model) awaitListingChange() tea.Cmd {
	changed := m.ds.ListingChanged()
	if changed == nil {
		return nil
	}
	ctx := m.ctx
	return listen(func() tea.Msg {
		select {
		case <-changed:
			return listingChangedMsg{}
		case <-ctx.Done():
			return nil
		}
	})
}

// loadResources rides the same beat as refresh but is its own command, so a
// machine readout that fails or is slow costs the listing nothing. One at a
// time, for the reason refresh is.
func (m *Model) loadResources() tea.Cmd {
	if !m.readoutPoll.start(m.now()) {
		return nil
	}
	return func() tea.Msg {
		resources, err := m.ds.Resources(m.ctx)
		if err != nil {
			// Silent by design. This is ambient, and a machine that cannot be
			// measured should draw nothing rather than push an error at
			// somebody who did not ask a question.
			return resourcesLoadedMsg{}
		}
		return resourcesLoadedMsg{resources: resources}
	}
}

// ---------------------------------------------------------------------------
// messages

type sessionLoadedMsg struct {
	session Session
	err     error
}

type listLoadedMsg struct {
	listing Listing
	// focus is the box the listing read afresh: the focus when it was
	// asked for, which a cursor move since may have left.
	focus ListFocus
	err   error
}

// detailLoadedMsg is one box's detail, read for the focus it names by the
// read numbered seq.
type detailLoadedMsg struct {
	seq   int
	ref   boxRef
	box   Sandbox
	found bool
	err   error
}

// readFocusDetail reads the focus's detail when the focus has moved to a row
// a summary listing served (ADR 26-12-07-683 §2): selecting a box, or
// opening its workspace, shows its ports and program text now rather
// than on the next beat. The beat goes on reading the focus with the
// listing (DataSource.List), so this is one read per move, never one per row,
// and a move back to a row already read in detail reads nothing. A move
// cancels the read still out for the box it left, so a cursor run down the
// list holds one read at a time, not one per row it passed.
func (m *Model) readFocusDetail() tea.Cmd {
	focus := m.listFocus()
	ref := boxRef{focus.Server, focus.ID}
	if ref == m.detailFor {
		return nil
	}
	m.detailFor = ref
	m.detailSeq++
	if m.detailCancel != nil {
		m.detailCancel()
		m.detailCancel = nil
	}
	// ref is the row's own key, as the list indexes it; boxByRef takes the
	// window's, which names a one-server window's rows by its primary.
	if focus.ID == "" || !m.boxByRef(m.boxRef(Sandbox{Server: focus.Server, ID: focus.ID})).Summary {
		return nil
	}
	ctx, cancel := context.WithCancel(m.ctx)
	m.detailCancel = cancel
	seq := m.detailSeq
	return func() tea.Msg {
		box, found, err := m.ds.Detail(ctx, focus)
		return detailLoadedMsg{seq: seq, ref: ref, box: box, found: found, err: err}
	}
}

// detailLoaded puts a read box's detail on its row, unless a later read has
// been asked for since or the focus has moved on: that box is no longer the
// one being read, and the next move back reads it again. A read that failed
// leaves the row as the listing drew it.
func (m *Model) detailLoaded(msg detailLoadedMsg) {
	if msg.seq != m.detailSeq {
		return
	}
	if m.detailCancel != nil {
		m.detailCancel()
		m.detailCancel = nil
	}
	focus := m.listFocus()
	if msg.err != nil || !msg.found || msg.ref != (boxRef{focus.Server, focus.ID}) {
		return
	}
	m.list.setDetail(msg.ref, msg.box)
}

type resourcesLoadedMsg struct {
	resources Resources
}

type tickMsg struct{}

// listingChangedMsg is the data source saying the listing has moved since it
// was read (awaitListingChange).
type listingChangedMsg struct{}

// listingSlowMsg comes due listingSlowAfter after a refresh went out, and says
// nothing on its own: whether the refresh is still out is what decides.
type listingSlowMsg struct{}

type statusMsg struct {
	text string
	err  bool
}

// workspaceCheckedMsg answers what the source directory
// would carry into the discobox, and so what there is to ask about.
type workspaceCheckedMsg struct {
	req       RunRequest
	workspace SourceWorkspace
	err       error
}

// directorySizeMsg is the copy question's measurement coming due for another
// read.
type directorySizeMsg struct{}

// createdMsg reports the sandbox Enter asked for, or why there is none.
type createdMsg struct {
	sandbox Sandbox
	req     RunRequest
	create  *createWatch
	// accepted is whether the server took the create before err: a run that
	// fails after that has still made a discobox.
	accepted bool
	err      error
}

// verbDoneMsg reports a lifecycle verb that ran against the API and returned.
type verbDoneMsg struct {
	verb    Verb
	targets []Sandbox
	errs    []error
	// notes are, per id, what the answer left that sandbox doing beyond what
	// the verb says (DataSource.Do).
	notes []string
	then  verbThen
}

// verbThen is what a verb's answer does beyond being reported, which only
// archiveWorkspace asks for.
type verbThen struct {
	// leave is whether the window goes with the answer: an archive that left
	// the workspace of a window that is one command's own.
	leave bool
	// next is the box an archive beside the tree goes on to once it is
	// answered: the archived box's neighbor in the tree.
	next boxRef
}

// runActionMsg carries a choice out of the action menu. The menu cannot run the
// action itself: a dialog closes over the model by value, so it emits the
// choice and the update loop runs it against the live model.
type runActionMsg struct {
	key     string
	targets []Sandbox
}

// statusHolds is how long a message sits there when nothing else is pressed.
// An error is not timed out; see the statusMsg case in Update.
const statusHolds = 4 * time.Second

type statusExpiredMsg struct{ generation int }

func status(format string, args ...any) tea.Cmd {
	return func() tea.Msg { return statusMsg{text: fmt.Sprintf(format, args...)} }
}

// ---------------------------------------------------------------------------
// update

// Update is the window's one entry point for a message. Everything it does is
// in update below; what is here is what has to happen around every message
// rather than in any handler.
func (m *Model) Update(msg tea.Msg) (_ tea.Model, cmd tea.Cmd) {
	// Whatever this message did may have moved the header to another server,
	// whose rows the harnesses, secrets and pools pages then have to show.
	// Here, on every way out, no new way to move it can forget them.
	defer func() {
		if reload := m.syncConfigServer(); reload != nil {
			cmd = tea.Batch(cmd, reload)
		}
	}()
	// A drop waiting for Enter is confirmed only where it was pasted, so
	// whatever this message did, on whichever way out of here, a drop the
	// panel no longer has the keys for is let go (syncFilesDrop).
	defer m.syncFilesDrop()
	// A provisioning view no longer on screen, nor under a card that goes
	// back to it, stops reading its box's log (syncProvisioning).
	defer m.syncProvisioning()
	// Every DA1 the window asks is counted, and every answer settles one,
	// whichever asked it (queryreplies.go).
	if isProbeSettled(msg) && m.attributesOwed > 0 {
		m.attributesOwed--
	}
	// A window on its way out waits only for its terminal's answers.
	if m.quit {
		return m, m.updateExiting(msg)
	}
	// The terminal's answers to the program-status probe are the window's,
	// not input for anything on screen.
	if isProgramStatusReply(msg) {
		m.statusTerminal = statusSpoken
		return m, m.syncProgramStatus()
	}
	if isProbeSettled(msg) {
		if m.statusTerminal == statusUnanswered {
			m.statusTerminal = statusTitled
		}
		return m, nil
	}
	// The files panel reads the mouse in the window's own cells before the
	// tree shifts them, since it is right of everything the tree shifts.
	if mouse, ok := msg.(tea.MouseMsg); ok && m.palette == nil {
		if cmd, taken := m.filesMouse(mouse); taken {
			if m.syncWidth() {
				m.layout()
			}
			return m, cmd
		}
	}
	if mouse, ok := msg.(tea.MouseMsg); ok && m.palette == nil && m.treeShown() {
		shifted, cmd, taken := m.treeMouse(mouse)
		if taken {
			if m.syncWidth() {
				m.layout()
			}
			return m, cmd
		}
		msg = shifted
	}
	optionsWereOpen := m.optionsOpen
	cmd = m.update(msg)
	// The run options are about the next create, as the composer is, so
	// opening them puts back the filter a palette result was shown past: the
	// panel, its harness questions and the header are then on one server.
	if m.optionsOpen && !optionsWereOpen {
		m.restorePaletteView()
	}
	// The new discobox card is modal: nothing walks off its composer.
	if m.newOpen && m.focus == focusList {
		m.listFront = false
		m.backToPrompt()
	}
	// The compact tree draws no prompt, so a key that would have walked off
	// the list into one stays on the list.
	if m.listFront && !m.treeExpanded && m.focus == focusPrompt {
		m.prompt.Blur()
		m.focus = focusList
	}
	// The chrome comes and goes with the panes (bare.go), and the primary's
	// size with it.
	if bare := m.bare(); m.syncWidth() || bare != m.bareShown {
		m.bareShown = bare
		m.layout()
	}
	// Whatever just happened may have changed which pane is on screen, and a
	// pane on screen is one being read. Doing it here rather than at each of
	// the several places focus can move means no new way to move it can forget.
	m.markSeen()
	// Same reasoning for the band's clock: it runs while the credential band is
	// up and stops with it, and here is the one place that sees every way it
	// can come and go. See armBannerPulse.
	if pulse := m.armBannerPulse(); pulse != nil {
		cmd = tea.Batch(cmd, pulse)
	}
	// And for the box the window is looking at: a move to a row the listing
	// served as a summary reads that box's detail, whichever way it moved.
	if detail := m.readFocusDetail(); detail != nil {
		cmd = tea.Batch(cmd, detail)
	}
	// And for what the window tells its terminal about the box it is on:
	// focus and that box's status both move here, whichever way they moved.
	if status := m.syncProgramStatus(); status != nil {
		cmd = tea.Batch(cmd, status)
	}
	return m, cmd
}

func (m *Model) update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {

	case tea.WindowSizeMsg:
		// A size that changes the window's is read again, because the one
		// the runtime opened with can be wrong twice over. Bubble Tea reads
		// it, draws the first frame, and only then starts listening for
		// SIGWINCH, so a terminal still settling as the window opens resizes
		// into that gap unheard. And it hands that first size over from a
		// goroutine of its own, so on a loaded machine it can arrive after a
		// size read later and put the stale one back. Either way the renderer
		// draws a full-screen frame for rows that are not there: the
		// alternate screen scrolls, everything drawn in place afterwards
		// lands that many rows off, and the composer's glint was left two
		// rows under the prompt. The read is answered from the event loop,
		// after the listener has started, and a late stale size is itself a
		// change, so it is read past too. A read that finds the size the
		// window has asks nothing further, so this ends as soon as the
		// terminal holds still. Closing the gap is Bubble Tea's to do, by
		// listening before it first reads the size and sending that size in
		// order.
		var reread tea.Cmd
		if msg.Width != m.screenWidth || msg.Height != m.height {
			reread = tea.RequestWindowSize
		}
		m.width, m.height = msg.Width, msg.Height
		m.screenWidth = msg.Width
		m.syncWidth()
		m.ready = true
		// Columns mean nothing across a resize; see the panes' own clearing.
		m.chromeSel.Clear()
		m.layout()
		return reread

	case tea.ModeReportMsg:
		// The same answer Bubble Tea switches its renderer to grapheme width
		// on, read the same way, so the frame switches with it.
		if msg.Mode == ansi.ModeUnicodeCore {
			switch msg.Value {
			case ansi.ModeReset, ansi.ModeSet, ansi.ModePermanentlySet:
				m.widthMethod = ansi.GraphemeWidth
			}
		}

	case gitCredentialPolicyMsg:
		if msg.gen != m.gitPolicyGen {
			return nil
		}
		m.opts.gitPolicyLoading = false
		m.opts.gitPolicyError = msg.err != nil
		if msg.err != nil {
			return m.report(true, "cannot read Git credential preference: %v", msg.err)
		}
		m.session.GitCredentials = msg.policy
		m.opts.session.GitCredentials = msg.policy
		return nil
	case sessionLoadedMsg:
		if msg.err != nil {
			m.sessionRead = true
			m.openOnList()
			// The card has nothing to offer without the session, so a run
			// waiting to ask goes on without asking, from where the command
			// was run.
			m.askSource = false
			return tea.Batch(m.report(true, "cannot read the session: %v", msg.err), m.startPendingRun())
		}
		m.session = msg.session
		m.list.session = msg.session
		m.sessionRead = true
		cmd := m.restoreDraft(msg.session.Draft)
		// The window opens on the filters the last window was left on, and on
		// every server, folder and tag when nothing has been narrowed: seeing
		// everything side by side is the listing ADR 0116 §4 describes. See
		// view.go.
		m.restoreView(msg.session.View)
		m.opts = newOptions(msg.session)
		m.opts.setFolder(m.list.folder.source)
		m.opts.openOnLastCut(msg.session.LastSource)
		m.opts.setServer(m.list.server)
		// Before a waiting run fills the options in: a saved view can open on
		// another server than the first reads asked, and moving the options to
		// it clears their pool.
		reload := m.syncConfigServer()
		// The listing can land first, and what it says the project was cut
		// from is what the Source row and the create card offer.
		m.opts.setSources(m.list.sources())
		// The two loads race, and either order has to end with the panel
		// offering the harnesses that are actually there.
		m.opts.setHarnesses(m.harnesses.all)
		m.opts.setPools(m.pools)
		m.openOnList()
		return tea.Batch(cmd, reload, m.startPendingRun())

	case resourcesLoadedMsg:
		// The follow-up a skipped read earns is not taken here; see the fields.
		m.readoutPoll.landed()
		m.resources = msg.resources
		m.list.resources = msg.resources
		return nil

	case listingSlowMsg:
		// What decides is how long the refresh that is out has been out, not
		// that this timer went off: the timer may belong to a refresh that
		// landed long ago. See poll.late.
		m.list.slow = m.listPoll.late(m.now(), listingSlowAfter)
		return nil

	case listLoadedMsg:
		m.list.slow = false
		// Which read this listing is, which says whether it knows of an
		// archive answered here (sandboxList.settleArchives). One listing is
		// out at a time, so the poll's last is this one.
		asked := m.listPoll.sent
		// Whatever was asked for while this was out is asked for now, on an
		// answer that is known to be older than the asking.
		var again tea.Cmd
		if m.listPoll.landed() {
			again = m.refresh()
		}
		if msg.err != nil {
			return tea.Batch(again, m.report(true, "cannot list discoboxes: %v", msg.err))
		}
		m.list.settleArchives(asked)
		m.list.setAll(msg.listing.Sandboxes)
		// A listing asked for before the cursor moved read the box it left,
		// and has just put the new focus back as a summary row over the
		// detail its own read gave it: forget that read, so the focus is
		// read again (readFocusDetail). A listing for this focus has read it
		// already, and one that failed to is not asked twice a beat.
		if focus := m.listFocus(); msg.focus != focus {
			m.detailFor = boxRef{}
		}
		// Before the layout below: a dismissal whose occurrence the listing
		// shows is over goes, and its band — if it has happened again — is
		// drawn at the right size.
		m.pruneDismissed()
		// The servers that did not answer, so their sections say so rather
		// than their rows simply being missing.
		m.list.setUnreachable(msg.listing.Unreachable, msg.listing.Newer)
		// And the ones it is still asking, which say so where their rows go.
		m.list.setWaiting(msg.listing.Waiting)
		m.list.setListed(msg.listing.Listed)
		// The rows are replaced wholesale, so the marks are stamped back onto
		// them: the two reads land independently and either can be the later.
		m.list.setPending(m.requests)
		// A box opened before the listing had it — one just created — gets
		// the tree's cursor once it lands. Only while it is open: the box a
		// closed workspace leaves in paneBox is no longer the cursor's to
		// follow, and an archive beside the tree has put it on another.
		if (m.hasWorkspace() || m.wsOpening) && !m.listFront && m.cursorOn != m.boxRef(m.paneBox) {
			m.syncListCursor()
		}
		// What the project has been cut from is read off the same listing the
		// filter's folders are, for the same reason: the sources worth offering
		// are exactly the ones something is already sitting in.
		m.opts.setSources(m.list.sources())
		m.openOnList()
		m.layout()
		return tea.Batch(again, m.reportUnreachable(msg.listing.Unreachable, msg.listing.Newer), m.ringForAttention(attentionListing))

	case bindingHistoryMsg:
		return m.bindingHistoryLoaded(msg)

	case secretsLoadedListMsg:
		return m.secretsLoaded(msg)

	case secretActionMsg:
		return m.secretActed(msg)

	case credentialsLoadedMsg:
		// An approval or a denial re-reads the inbox itself, to take the
		// request it just answered out of it; if the beat's read was out at
		// the time, that read goes now.
		var again tea.Cmd
		if m.inboxPoll.landed() {
			again = m.loadCredentialRequests()
		}
		if msg.err != nil {
			// Reported quietly: the inbox is polled, and a window that shouts
			// every five seconds about a server it cannot reach is a window
			// you stop reading.
			return again
		}
		m.setCredentialRequests(msg.requests)
		return tea.Batch(again, m.renewBySession(msg.requests), m.ringForAttention(attentionRequests))

	case secretRejectionsLoadedMsg:
		// Nothing asks for this read but the beat, so a landed one is simply
		// released rather than followed up: unlike the inbox, no action here
		// changes what it answers.
		m.alertPoll.landed()
		if msg.err != nil {
			// Quietly, like the inbox: this is polled, and a window that
			// shouts every few seconds about a server it cannot reach is one
			// you stop reading.
			return nil
		}
		m.setSecretRejections(msg.rejections)
		return m.ringForAttention(attentionRefusals)

	case openRejectedMsg:
		return m.openRejectedRemedy(m.currentBox())

	case rejectionRemedyMsg:
		return m.rejectionRemedy(msg)

	case dismissBannerMsg:
		return m.dismissBanner()

	case secretsLoadedMsg:
		if msg.err != nil {
			m.dialog = errorDialog("Credential request", fmt.Sprintf("Cannot read the project's secrets, or what the discobox holds: %v\n\nThe request is still waiting.", msg.err))
			return nil
		}
		req, ok := m.credentialRequestByID(msg.requestID)
		if !ok {
			// Answered elsewhere while the secrets were being read.
			m.dialog = nil
			return m.report(false, "that request is no longer waiting")
		}
		return m.askAboutCredential(req, msg.secrets, msg.held, msg.ghLogin)

	case credentialAnsweredMsg:
		return m.credentialAnswered(msg)

	case renewalAnsweredMsg:
		return m.renewalAnswered(msg)

	case renewalSkippedMsg:
		delete(m.renewing, msg.requestID)
		return nil

	case listingChangedMsg:
		// One read however many events woke it: refresh is one at a time,
		// and a change while one is out asks for exactly one more.
		return tea.Batch(m.refresh(), m.awaitListingChange())

	case tickMsg:
		cmds := []tea.Cmd{m.reread(), m.tick()}
		if m.optionsOpen || m.dialog != nil && m.dialog.kind == dlgCreate {
			cmds = append(cmds, m.refreshGitCredentialPreview())
		}
		// Harnesses change when somebody changes them, which is here — so they are
		// re-read after every action rather than on a clock. The exception is
		// the screen itself, where a listing going stale under the cursor is
		// exactly what a stale listing costs. It is the beat's and not
		// reread's, because it is not one at a time: on a key, every press
		// against a server that has stopped answering would be another
		// request out.
		if m.harnessesOpen {
			cmds = append(cmds, m.loadHarnesses())
		}
		// The draft is written on the same clock the listing is read on, so a
		// window killed outright — a closed terminal, a lost ssh session —
		// loses at most the last few seconds of what was typed. The keys that
		// close the window save it themselves; see closeWindow.
		if cmd := m.saveDraft(); cmd != nil {
			cmds = append(cmds, cmd)
		}
		// And the header's filters with it, on the same terms.
		if cmd := m.saveView(); cmd != nil {
			cmds = append(cmds, cmd)
		}
		return tea.Batch(cmds...)

	case narrationMsg:
		return m.narrated(msg)

	case boxLinkServerMsg:
		return m.boxLinkServer(msg)

	case statusMsg:
		// A message is an answer to the last key, so it goes when the next
		// one is pressed — and if none is, it still goes: a line that stays
		// green all afternoon stops meaning "just happened".
		//
		// An error is the exception, and stays until something is done. It
		// is often not an answer to a key at all: a create fails a minute
		// after the Enter that started it, with the pull's progress gone and
		// nothing else on screen saying why, and a reason that has gone by
		// the time anyone looks up is no report.
		m.status, m.statusE, m.statusW = msg.text, msg.err, false
		m.statusGen++
		if msg.err {
			return nil
		}
		expires := m.statusGen
		return tick(statusHolds, func(time.Time) tea.Msg {
			return statusExpiredMsg{generation: expires}
		})

	case statusExpiredMsg:
		if msg.generation == m.statusGen && !m.statusE && !m.statusW {
			m.status, m.statusE, m.statusW = "", false, false
		}
		return nil

	case workspaceCheckedMsg:
		return m.workspaceChecked(msg)

	case directorySizeMsg:
		return m.directorySized()

	case createMsg:
		return m.create(msg.req)

	case createdMsg:
		return m.created(msg)

	case promptSpentMsg:
		m.setSubmitting(false)
		m.promptSpent(msg.req)
		return m.watchCreate(msg)

	case auditUpdateMsg:
		return m.auditUpdated(msg)

	case issueLoadedMsg:
		return m.issueLoaded(msg)

	case issueTickMsg:
		return m.issueTicked(msg)

	case issuePostedMsg:
		return m.issuePosted(msg)

	case issueEditedMsg:
		return m.issueEdited(msg)

	case issueStateMsg:
		return m.issueStateSet(msg)

	case pullMergedMsg:
		return m.pullMerged(msg)

	case pullSettleMsg:
		return m.pullSettled(msg)

	case auditEndedMsg:
		return m.auditEnded(msg)

	case auditDetailMsg:
		return m.auditDetail(msg)

	case auditBodyMsg:
		return m.auditBody(msg)

	case provisionViewMsg:
		return m.provisionViewed(msg)

	case provisioningDoneMsg:
		// The attach can finish, so the report on it goes and what is
		// underneath — the pane it was covering — comes forward.
		m.provisionWait.rows = nil
		if m.windowWaiting() {
			m.dialog = nil
		}
		return nil

	case runVerbMsg:
		return m.runVerb(msg.verb, msg.targets, verbThen{})

	case imageReadMsg:
		return m.imagesRead(msg)

	case imagePutMsg:
		return m.imagesPut(msg)

	case imageOfferListedMsg:
		m.imageOfferListed(msg)
		return nil

	case verbDoneMsg:
		return m.verbDone(msg)

	case renameMsg:
		return m.rename(msg.box, msg.name)

	case detailLoadedMsg:
		m.detailLoaded(msg)
		return nil

	case renameDoneMsg:
		return m.renameDone(msg)

	case boxSettingsReadMsg:
		return m.settingsRead(msg)

	case boxSettingsSaveMsg:
		return m.saveSettings(msg)

	case boxSettingsDoneMsg:
		return m.settingsDone(msg)

	case hostToolRanMsg:
		return m.hostToolRan(msg)

	case toolsMsg:
		return m.toolsResolved(msg)

	case filterChosenMsg:
		return m.applyFilter(msg.server, msg.folder, msg.tags)

	case sourceChosenMsg:
		if msg.enter {
			m.askForSource(m.opts.typedSource(), "", msg.card)
			return nil
		}
		if msg.typed {
			return m.resolveSource(msg)
		}
		if msg.card != nil {
			return m.cutFrom(msg.card, msg.source)
		}
		m.opts.chooseSource(msg.source)
		return m.followSource()

	case sourceResolvedMsg:
		if msg.err != nil {
			// Back into the field, holding what was typed and saying what is
			// wrong with it: a path off by one character is corrected there,
			// where a dismissed dialog would mean typing the whole of it again.
			m.askForSource(msg.typed, msg.err.Error(), msg.card)
			return nil
		}
		if msg.card != nil {
			m.opts.named = msg.source
			return m.cutFrom(msg.card, msg.source.Value)
		}
		m.opts.nameSource(msg.source)
		return m.followSource()

	case createServerMsg:
		return m.followServer()

	case createItemMsg:
		m.askForItem(msg.opt, "", "", msg.card)
		return nil

	case itemResolvedMsg:
		if msg.err != nil {
			m.askForItem(msg.opt, msg.typed, msg.err.Error(), msg.card)
			return nil
		}
		msg.opt.items = append(msg.opt.items, msg.source.Value)
		return nil

	case workspaceExecsMsg:
		return m.workspaceExecs(msg)

	case endExecFailedMsg:
		return m.endExecFailed(msg)

	case workspaceTermMsg:
		return m.workspaceTermOpened(msg)

	case sourceDeliveredMsg:
		return m.sourceDelivered(msg)

	case toolTermMsg:
		return m.toolOpened(msg)

	case runToolMsg:
		if m.boxRef(m.currentBox()) != msg.box {
			return status("the tools target is no longer on screen")
		}
		return m.runTool(msg.id)

	case toolFilesMsg:
		if m.boxRef(m.currentBox()) != msg.box {
			return status("the tools target is no longer on screen")
		}
		return m.openToolFiles(msg.id)

	case toolFileMsg:
		return m.editToolFile(msg.file)

	case toolFileDoneMsg:
		return m.toolFileEdited(msg)

	case addressesMsg:
		return m.addressesResolved(msg)

	case copyAddressMsg:
		return m.addressCopied(msg)

	case workspaceTickMsg:
		if msg.gen != m.wsGen {
			return nil
		}
		return tea.Batch(m.listExecs(msg.gen), m.listServices(msg.gen), m.workspaceTick(msg.gen), m.filesGitTick())

	case autoPushTickMsg:
		return m.autoPush(msg.box, msg.gen)

	case autoPushedMsg:
		return m.autoPushed(msg)

	case workspaceServicesMsg:
		return m.workspaceServices(msg)

	case serviceTermMsg:
		return m.serviceTermOpened(msg)

	case workspaceForwardMsg:
		return m.workspaceForward(msg)

	case workspaceForwardChangedMsg:
		return m.forwardChanged(msg)

	case paneMsg:
		// Addressed to the pane it came from, which may exist before the
		// screen does: a tab can connect while the primary is still opening.
		return m.updatePaneMsg(msg)

	case reviewMsg:
		return m.updateReview(msg)

	case runActionMsg:
		return m.actOn(msg.key, msg.targets)

	case boxMenuChoiceMsg:
		switch msg.key {
		case paneServicesKey:
			return m.openServices()
		case auditKey:
			return m.openAudit(m.currentBox())
		case provisioningKey:
			return m.openProvisioning(m.currentBox())
		case allBoxesKey:
			return m.showAllBoxes()
		case filesPanelKey:
			return m.filesFromMenu()
		}
		return m.openTools(m.currentBox())

	case harnessesLoadedMsg:
		return m.harnessesLoaded(msg)

	case poolsLoadedMsg:
		return m.poolsLoaded(msg)

	case poolActionMsg:
		return m.poolActed(msg)

	case poolProvidersMsg:
		return m.poolProvidersRead(msg)

	case poolCreatedMsg:
		return m.poolCreated(msg)

	case harnessDefaultMsg:
		return m.chooseDefaultHarness(msg)

	case resumeRunMsg:
		return m.checkLaunchSignIn(msg.req, "")
	case launchHarnessMsg:
		return m.launchHarnessRead(msg)
	case launchAnswerMsg:
		return m.launchAnswered(msg)
	case launchSignInMsg:
		return m.signInToLaunch(msg)
	case launchCheckMsg:
		return m.recheckLaunch(msg)

	case harnessVerbMsg:
		return m.runHarnessVerb(msg.verb, msg.harness, nil)

	case harnessFileMsg:
		return m.editHarnessFile(msg.harness, msg.path, msg.create)
	case harnessNewFileMsg:
		m.dialog = harnessNewFileDialog(msg.harness)
		return nil
	case harnessEnvMsg:
		return m.editHarnessEnv(msg.harness)
	case harnessSignInMsg:
		return m.signInHarness(msg.harness, msg.provider, msg.key)
	case harnessSignOutMsg:
		return m.signOutHarness(msg.harness, msg.provider)

	case harnessVariantCreatedMsg:
		return m.harnessVariantCreated(msg)
	case harnessDoneMsg:
		return m.harnessDone(msg)

	case servicesMsg:
		return m.showServices(msg)

	case serviceMenuMsg:
		return m.showServiceMenu(msg.service)

	case serviceOutputMsg:
		if p := m.terminals.byExec(servicePaneID(msg.id)); p != nil {
			m.focusPane(p)
			return nil
		}
		return status("service output is no longer available")

	case serviceVerbMsg:
		return m.runServiceVerb(msg.verb, msg.service)

	case serviceDoneMsg:
		return m.serviceDone(msg)

	case harnessCardMsg:
		m.busy = ""
		if msg.err != nil {
			return m.report(true, "cannot read the harness: %v", msg.err)
		}
		m.dialog = m.readableDialog(msg.title, msg.body)
		return nil

	case poolCardMsg:
		return m.poolCard(msg)

	case editorDoneMsg:
		m.promptEdited(msg)
		return nil

	case routesEditedMsg:
		return m.routesEdited(msg)

	case approvalBindingsMsg:
		if m.dialog == msg.wait {
			return msg.done(msg.bindings, msg.err)
		}
		return nil

	case commandRanMsg:
		return m.commandRan(msg)

	case shimmerTickMsg:
		return m.advanceShimmer(msg)

	case bannerPulseMsg:
		return m.advanceBannerPulse(msg)

	case tea.PasteMsg:
		m.touched()
		return m.updatePaste(msg)

	case filesListedMsg:
		return m.filesListed(msg)

	case filesChangedMsg:
		return m.filesChanged(msg)

	case filesDropMsg:
		return m.filesDropped(msg)

	case filesGitMsg:
		return m.filesGitRead(msg)

	case filesDownloadedMsg:
		return m.filesDownloaded(msg)

	case tea.MouseMsg:
		// The layout the press was aimed at is the one the last frame left
		// behind, and the composer's height can change under a click, so
		// geometry is recomputed after one exactly as it is after a key.
		if _, ok := msg.(tea.MouseClickMsg); ok {
			m.touched()
		}
		cmd := m.updateMouse(msg)
		m.layout()
		return cmd

	case tea.KeyPressMsg:
		if keyName(msg) != repaintKey {
			m.touched()
		}
		// Ctrl-L repaints, and is not consumed doing it. The redraw here is
		// the window's own — Bubble Tea throws its picture of the screen away
		// and draws every cell again, which is what clears clutter written
		// over the window by something that was not the window. It cannot
		// clear what a pane is showing, because that is drawn from the
		// emulator's grid and would be drawn from it again identically, so the
		// key goes on to whatever is focused as well.
		//
		// A pane does more with it than pass it on: it re-asserts its size to
		// the sandbox and asks for the screen back, because the size the
		// sandbox's terminal is at may be another client's (updatePane, and
		// termpane.Model.Repaint). One press, three repaints where they are all
		// available: the window's own, the sandbox's picture of the screen, and
		// the program's own redraw behind it.
		//
		// And it re-reads what the beat re-reads (rereadNow). A person who
		// reaches for a repaint is asking whether what is on screen is
		// current, and a fresh paint of a five-second-old listing is half an
		// answer.
		var repaint tea.Cmd
		if keyName(msg) == repaintKey {
			repaint = tea.Batch(tea.ClearScreen, m.rereadNow())
		}
		cmd := m.updateKey(msg)
		// The composer's height is a function of its contents, so geometry is
		// recomputed after every key rather than only on a resize.
		m.layout()
		return tea.Batch(repaint, cmd)
	}

	// Anything the window itself does not handle goes to whatever is focused.
	// For a pane that is most of what it needs: the terminal's output arrives
	// as the pane library's own messages, which nothing here can name, and
	// holding any of them back stops the pane dead.
	if m.inPanes() {
		return m.updatePane(msg)
	}
	var cmd tea.Cmd
	m.prompt, cmd = m.prompt.Update(msg)
	return cmd
}

// updatePaste routes pasted text the way updateKey routes a key press.
//
// A terminal reports a bracketed paste as a message of its own, not as the keys
// it would have taken to type it, so it reaches nothing that only handles key
// presses. It goes where typing would go: to the modal in front of everything
// else, then to the pane that owns every key while one is focused, and
// otherwise to the composer. On a screen drawn in place of the composer —
// the secrets and harnesses lists, the options — there is
// nothing on screen a paste could land in, and text pushed into a composer
// nobody can see is worse than a paste that does nothing.
func (m *Model) updatePaste(msg tea.PasteMsg) tea.Cmd {
	if m.palette != nil {
		return m.palettePaste(msg)
	}
	switch {
	case m.dialog != nil:
		return m.dialog.paste(msg)
	case m.optionsOpen:
		return nil
	// The audit screen's only field is its search; the pane under it is not
	// on screen to take a paste.
	case m.audit != nil && m.inPanes():
		return m.pasteQuery(msg)
	// The files panel with the keys takes a paste as files dropped on it.
	// See files.go.
	case m.filesHasKeys():
		return m.filesPaste(msg)
	// Before the two screens, not after: a pane opened from one of them is
	// drawn over it and owns every key, paste included. See updateKey.
	case m.inPanes():
		return m.updatePane(msg)
	// Nor does the list in the tree, or the screen it has the keys from: the
	// composer behind them is not drawn (updateKey, listHasKeys).
	case m.harnessesOpen, m.secretsOpen, m.poolsOpen, m.submitting, m.listHasKeys():
		return nil
	}
	before := m.promptState()
	var cmd tea.Cmd
	m.prompt, cmd = m.prompt.Update(msg)
	// A paste into the composer is one change, and usually a large one, so
	// Ctrl-_ takes the whole of it back. See readline.go.
	if m.prompt.Value() != before.value {
		m.pushUndo(before, false)
	}
	return cmd
}

// repaintKey redraws the window and re-reads the listing. It is Ctrl-L because that is the repaint on
// every terminal there has been — readline's, vi's, screen's, tmux's — and a
// window drawn over by something outside it is exactly the moment a person
// reaches for it without thinking.
const repaintKey = "ctrl+l"

// reportUnreachable says which servers the list is missing, once, when that
// changes (ADR 0116 §4). The list is polled, and a window that repeats the
// same complaint every refresh is a window you stop reading — but rows that
// vanish with nothing said look like discoboxes that are gone.
//
// The primary among them is an error rather than a note, and so stays on
// screen: everything else the window does is its — creating a discobox, the
// harnesses, the secrets, the credential inbox — and each of those fails on
// its own while it is down. A line said once, quietly, underneath all of that
// would read as the smaller problem, when it is the reason for the rest.
//
// A server newer than this CLI answered, with a listing the CLI cannot read,
// and is said as that, with both versions and the upgrade that fixes it.
func (m *Model) reportUnreachable(servers []string, newer map[string]string) tea.Cmd {
	// The primary is the name the session lists first (ADR 0116 §4). A window
	// with one server lists none, and reports that server's failure as the
	// listing's own error rather than through here.
	primaryDown := len(m.session.Servers) > 0 && slices.Contains(servers, m.session.Servers[0])
	// Said again when the level changes as well as when the names do. The
	// first listing can land before the session says which server is the
	// primary — a refused connection comes back while the session is still
	// asking git what branch this is — so the window's opening report about a
	// primary that was never up would otherwise be a note, once, and the level
	// never looked at again.
	var silent, outdated []string
	for _, name := range servers {
		if reported, ok := newer[name]; ok {
			if reported != "" {
				name += " (" + reported + ")"
			}
			outdated = append(outdated, name)
			continue
		}
		silent = append(silent, name)
	}
	names := strings.Join(silent, ", ") + "\x00" + strings.Join(outdated, ", ")
	if names == m.unreachable && primaryDown == m.unreachableIsPrimary {
		return nil
	}
	m.unreachable, m.unreachableIsPrimary = names, primaryDown
	var said []string
	switch len(silent) {
	case 0:
	case 1:
		said = append(said, fmt.Sprintf("%s is not answering, so its discoboxes are not listed", silent[0]))
	default:
		said = append(said, fmt.Sprintf("%s are not answering, so their discoboxes are not listed", strings.Join(silent, ", ")))
	}
	switch len(outdated) {
	case 0:
	case 1:
		said = append(said, fmt.Sprintf("%s is newer than this CLI (%s), so its discoboxes are not listed; upgrade the CLI", outdated[0], version.String()))
	default:
		said = append(said, fmt.Sprintf("%s are newer than this CLI (%s), so their discoboxes are not listed; upgrade the CLI", strings.Join(outdated, ", "), version.String()))
	}
	if len(said) == 0 {
		return nil
	}
	return m.report(primaryDown, "%s", strings.Join(said, "; "))
}

// report sets the status line. It is the one path a handler uses to say what
// happened, so a message can never outlive the key that produced it.
func (m *Model) report(isErr bool, format string, args ...any) tea.Cmd {
	return func() tea.Msg { return statusMsg{text: fmt.Sprintf(format, args...), err: isErr} }
}

// keyName is what a handler matches on: the key as the key list spells it.
//
// Bubble Tea reports the keystroke rather than the character, so a typed "V"
// arrives as "shift+v" and a space as "space". The key list promises letters —
// "V range", "Space select" — so the text the terminal actually sent wins
// wherever there is any, and only the keys with no text of their own (enter,
// tab, the arrows) and the modified ones fall back to the keystroke.
func keyName(msg tea.KeyPressMsg) string {
	if msg.Text != "" && msg.Mod&^tea.ModShift == 0 {
		return msg.Text
	}
	if name := msg.String(); name != "space" {
		return name
	}
	return " "
}

// unshiftBackspace folds Shift-Backspace onto Backspace.
//
// A terminal that speaks the Kitty keyboard protocol reports the two as
// different keys, and nothing binds the shifted one — not the handlers here,
// not the textarea's key map — so on those terminals a key that deletes a
// character everywhere else does nothing at all. Shift is not a modifier
// Backspace has a meaning for; it is the same key with a finger left on Shift.
// Ctrl and Alt are left alone, because Alt-Backspace is delete-word.
func unshiftBackspace(msg tea.KeyPressMsg) tea.KeyPressMsg {
	if msg.Code == tea.KeyBackspace {
		msg.Mod &^= tea.ModShift
	}
	return msg
}

// windowWalks reports whether a leaderless walk chord is the window's to
// answer rather than a pane's (paneOptions binds it there) or nobody's.
func (m *Model) windowWalks() bool {
	if m.modalUp() || m.focus == focusPrompt {
		return false
	}
	return m.focus != focusPane || m.focusedPane() == nil
}

func (m *Model) updateKey(msg tea.KeyPressMsg) tea.Cmd {
	if m.palette != nil {
		return m.paletteKey(msg)
	}
	msg = unshiftBackspace(msg)

	// The opening flourish is over the moment there is anything to do.
	m.stopShimmer()

	// Whatever was reported was about the previous key. Clearing here rather
	// than in each handler means a message cannot outlive its moment, and the
	// handlers that report something simply report it again.
	//
	// Except an error under typing. The failure that arrives while the next
	// prompt is being written is exactly the one that would otherwise be
	// wiped by the first letter of it, unread.
	typing := m.typingIntoPrompt(msg)
	if !m.statusE || !typing {
		m.status, m.statusE, m.statusW = "", false, false
		m.statusGen++
	}

	// A copy chord over a selection the window is drawing is that copy,
	// wherever the selection was made: the window took the terminal's own
	// selection when it started reporting the mouse, and its chords with it.
	if cmd, taken := m.copyChord(msg); taken {
		return cmd
	}

	// Ctrl-C quits the window, but never from inside a pane: there it belongs
	// to whatever is running, and a key that sometimes interrupts an agent and
	// sometimes closes the window it is running in is a key nobody can press
	// with any confidence. See detachHint.
	if keyName(msg) == "ctrl+c" && (m.focus != focusPane || m.dialog != nil) {
		return m.closeWindow()
	}

	if m.dialog != nil {
		// The dialog that was answered is the one taken down. An action may
		// have put the next question up on its way out — a new secret asks for
		// a name, then a host, then the value, and an approval reports what it
		// is doing while it does it — and nilling the field afterwards would
		// wipe it, leaving a chain that answers its first question and then
		// silently goes back to the list.
		answered := m.dialog
		cmd, closed := m.dialog.update(msg)
		if closed && m.dialog == answered {
			m.dialog = answered.back
		}
		return cmd
	}
	// The leaderless walk along the tree, from the list or a page beside it,
	// or while a workspace opens and no pane is there to take it — under
	// nothing modal, and never from the composer, where the leader is not
	// armed either. A pane binds the same chords itself (paneOptions).
	if delta, ok := boxStepBare(msg); ok && m.windowWalks() {
		m.leaderArmed = false
		return m.switchBox(delta)
	}
	// The leader is the window's own prefix outside a pane, where there is no
	// termpane to own one. It exists so the way out is the same key sequence
	// on every screen: the workspace already quits on leader-q, and a window
	// that quits differently depending on which screen you are looking at is
	// one you have to think about before leaving.
	//
	// Not in the prompt. Ctrl-A is the composer's own "start of line", and
	// taking an editing key away to save a quit that Ctrl-C already does there
	// is the wrong trade. Ctrl-C still quits on every one of these screens; it
	// is simply not what the window advertises.
	if m.leaderArmed {
		m.leaderArmed = false
		// The leader's modifier still held on the second key is tolerated,
		// and only that one, as termpane.afterPrefix tolerates it in a pane:
		// letting go precisely between the two keystrokes is not something
		// to have to learn. The leader itself is matched in full first, as
		// termpane matches it, so the leader twice is not its bare letter's
		// command: it falls through below as a mistyped leader.
		key := keyName(msg)
		if key != m.leader() {
			key = strings.TrimPrefix(key, keys.Modifier(m.leader()))
		}
		if key == paletteKey {
			return m.openPalette()
		}
		if key == paneQuitKey {
			return m.closeWindow()
		}
		// The tree's entries — the new card and the pages — open behind the
		// leader from every screen beside the tree, as they do from a pane.
		if a, ok := treePageFor(key); ok {
			if cmd, taken := m.treeEntry(a); taken {
				return cmd
			}
		}
		// The list in the tree has the keys: the leader's l goes back to the
		// panes, and z swaps it for the whole home screen and back.
		if m.listFront {
			switch key {
			case paneRightKey, "right":
				m.backToPanes()
				return nil
			case paneZoomKey:
				m.toggleTreeExpanded()
				return nil
			}
			// A walk the leader's ↑↓ stopped on a stopped box (switchBox)
			// carries on from it.
			if delta, ok := boxStep(key); ok && !m.treeExpanded {
				return m.switchBox(delta)
			}
		}
		// A page right of the tree has no pane to own the leader either: h is
		// the way to the tree, and ↑↓ switch boxes, as they do from a pane.
		if m.pageOpen() && !m.listFront && m.treeShown() {
			if delta, ok := boxStep(key); ok {
				return m.switchBox(delta)
			}
			switch key {
			case paneLeftKey, "left":
				m.focusTree()
				return nil
			case boxMenuKey:
				if m.hasWorkspace() {
					return m.boxMenu(m.paneBox)
				}
			}
		}
		// A workspace on its way up has no pane to own the leader, so the
		// tree's keys are answered here until it does.
		if m.wsOpening {
			if delta, ok := boxStep(key); ok {
				return m.switchBox(delta)
			}
			switch key {
			case paneLeftKey, "left":
				if m.treeShown() {
					m.focusTree()
					return nil
				}
			case paneDetachAlt:
				if !m.detaches() {
					return nil
				}
				m.closeWorkspace()
				m.layout()
				return m.refresh()
			}
		}
		// Over the audit screen the workspace's banner is still drawn, and it
		// names its keys behind the leader; they mean here what they mean in
		// the panes the screen covers, or the band would be a sentence rather
		// than a button and its key would move the list instead.
		if m.audit != nil && m.inPanes() {
			switch key {
			case credentialsLeaderKey:
				return m.openCredentialDialog(m.paneBox)
			case rejectedKey:
				return m.openRejectedRemedy(m.currentBox())
			case bannerDismissKey:
				return m.dismissBanner()
			}
		}
		// The files panel has no termpane to own the leader either. F puts it
		// away and h goes back to the panes; every other leader key is the
		// workspace's, and the focused pane takes it as its own chord, as
		// though it had been typed there.
		if m.filesHasKeys() {
			switch key {
			case filesPanelKey:
				return m.toggleFiles()
			case paneLeftKey, "left":
				m.filesFront = false
				return nil
			}
			m.filesFront = false
			if p := m.focusedPane(); p != nil && !p.exited && p.issue == nil {
				p.term.SetPrefixArmed(true)
				return m.updatePane(msg)
			}
			return nil
		}
		// A mistyped leader costs nothing: the key it preceded is handled as
		// though the leader had never been pressed, the way it is in a pane.
	} else if m.focus != focusPrompt && (!m.inPanes() || m.audit != nil || m.filesHasKeys()) && keyName(msg) == m.leader() {
		m.leaderArmed = true
		return nil
	}
	// The files panel beside the workspace takes every other key while it has
	// them; none of them is the pane's. See files.go.
	if m.filesHasKeys() {
		return m.filesKeyPress(msg)
	}
	if keyName(msg) == ":" && (m.focus == focusList || m.listHasKeys()) && !m.modalUp() && !m.newOpen {
		return m.openPalette()
	}
	if cmd, taken := m.treeKey(msg); taken {
		return cmd
	}
	if keyName(msg) == "f1" {
		return m.dispatchConsoleCommand("help", Sandbox{})
	}
	// The audit screen is drawn over the workspace and takes its keys: none of
	// the panes under it is on screen to be typed at. See audit.go.
	if m.audit != nil && m.inPanes() {
		return m.updateAudit(msg)
	}
	// The harnesses screen is on a function key because the prompt takes every
	// letter and the list has spent them on its own actions — the same reason
	// help is on F1 and the editor on F2. It is a toggle: the key that opened
	// it puts it away, wherever the screen was reached from.
	//
	// Not from a pane, where every key is the sandbox's: a window key that
	// reached past a terminal would be a key the program in it could never
	// receive. The leader's keys are the way to the window from there.
	//
	// These are answered before every screen's own keys and before the run
	// options panel, because they are the way *between* the screens as much as
	// the way in: the header offers F3, F4 and F5 from everywhere and the panel's
	// harness row names F3 in its hint, and a surface that swallowed the key
	// to its neighbor would make those offers a lie for as long as it was up —
	// which is exactly where somebody reads them. The screens are peers, so
	// opening one closes the other and Esc from either goes back to the
	// launcher, rather than to a screen left open underneath.
	if keyName(msg) == harnessesKey && !m.inPanes() {
		if m.harnessesOpen {
			m.closeHarnesses()
			return nil
		}
		return m.openHarnesses()
	}
	// The secrets screen, on the next function key along and on the same terms.
	if keyName(msg) == secretsKey && !m.inPanes() {
		if m.secretsOpen {
			m.closeSecrets()
			return nil
		}
		return m.openSecrets()
	}
	// The Pools page, on the function key after that (ADR 26-12-15-029 §3).
	if keyName(msg) == poolsKey && !m.inPanes() {
		if m.poolsOpen {
			m.closePools()
			return nil
		}
		return m.openPools()
	}
	// The run options on the same terms again: one key that opens the panel and
	// closes it, from every screen the window has of its own.
	//
	// It is a peer of the two screens rather than a layer over one, so
	// opening it puts them away the same way openHarnesses and openSecrets
	// put it away. A screen left standing underneath would take its own key back
	// while nothing could see it: F3 over the panel would reach the harnesses
	// dispatch above, close a screen that was already covered, and leave the
	// frame exactly as it was — one press of the key the panel's own harness
	// row advertises, doing nothing.
	if keyName(msg) == optionsKey && !m.inPanes() {
		m.recordConsoleUse("options")
		m.optionsOpen = !m.optionsOpen
		if m.optionsOpen {
			m.harnessesOpen, m.secretsOpen, m.poolsOpen = false, false, false
			m.layout()
			return tea.Batch(m.loadPools(), m.refreshGitCredentialPreview())
		}
		m.layout()
		return nil
	}
	if m.optionsOpen {
		return m.updateOptions(msg)
	}
	// Neither screen while a pane is on screen. They are drawn *under* a pane,
	// never over one — View reaches `case m.inPanes()` first, and the mouse
	// leaves them out of modalUp for the same reason — so a key taken here is
	// one the program in the pane could never receive.
	if !m.inPanes() && !m.listHasKeys() {
		if m.harnessesOpen {
			return m.updateHarnesses(msg)
		}
		if m.secretsOpen {
			return m.updateSecrets(msg)
		}
		if m.poolsOpen {
			return m.updatePools(msg)
		}
	}

	switch m.focus {
	case focusPane:
		return m.updatePane(msg)
	case focusList:
		return m.updateList(msg)
	case focusFilter:
		return m.updateFilter(msg)
	default:
		return m.updatePrompt(msg)
	}
}

// typingIntoPrompt is whether a key reaches the composer as an edit of its
// text: a character typed or one deleted. Everything else — Enter, Esc, a
// motion, a chord, a key some other screen takes first — counts as doing
// something.
func (m *Model) typingIntoPrompt(msg tea.KeyPressMsg) bool {
	return !m.modalUp() && m.composerHasKeys() && editsText(msg)
}

// composerHasKeys is whether the composer is what a key reaches, cards and
// the run options aside: it has the focus and no screen is drawn over it.
func (m *Model) composerHasKeys() bool {
	return m.focus == focusPrompt && !m.inPanes() && !m.harnessesOpen && !m.secretsOpen && !m.poolsOpen
}

// editsText is whether a key is an edit of the text it is typed into: a
// character, or one deleted.
func editsText(msg tea.KeyPressMsg) bool {
	switch keyName(msg) {
	case "backspace", "delete":
		return true
	}
	return inserting(msg)
}

// promptEdited takes back what the editor saved. The buffer is replaced
// wholesale, including with nothing: an editor left empty is how you throw a
// prompt away.
func (m *Model) promptEdited(msg editorDoneMsg) {
	defer os.Remove(msg.path)

	if msg.err != nil {
		m.status, m.statusE, m.statusW = fmt.Sprintf("editor exited: %v", msg.err), true, false
		return
	}
	edited, err := os.ReadFile(msg.path)
	if err != nil {
		m.status, m.statusE, m.statusW = fmt.Sprintf("cannot read the prompt back: %v", err), true, false
		return
	}
	// The editor's whole round trip is one Ctrl-_: an editor left empty is how
	// you throw a prompt away, and throwing one away by accident should be
	// takeable back.
	m.pushUndo(m.promptState(), false)
	m.prompt.SetValue(strings.TrimRight(string(edited), "\n"))
	m.promptEnd()
	m.layout()
	m.status, m.statusE, m.statusW = "", false, false
}

// updatePrompt handles the default mode. Every key is text, except the ones
// that leave or act on the composer: Up walks out of the top of the field,
// Enter launches, modified Enter inserts a newline, Tab moves to the list, and
// Shift-Tab cycles the harness.
func (m *Model) updatePrompt(msg tea.KeyPressMsg) tea.Cmd {
	// While the prompt is being sent the only keys that reach it are the ones
	// that leave it.
	if m.submitting {
		if keyName(msg) == "tab" {
			m.leavePrompt(landFirst)
		}
		return nil
	}
	switch keyName(msg) {
	case "up":
		// Up is a line motion first, and only walks out of the field from the
		// row it cannot move off. On that row it goes to the start of the
		// line, and only from there — already at the start — does it leave
		// for the list. Editing never costs you your place by accident, and a
		// multi-line prompt still moves a line at a time.
		if !m.onFirstPromptRow() {
			break
		}
		if m.prompt.LineInfo().ColumnOffset > 0 {
			m.prompt.CursorStart()
			return nil
		}
		// A prompt with something in it is one you are still writing, and
		// holding Up to walk back through it should stop at the top rather
		// than throw the window open behind what you typed. Tab is the way
		// out; it is a key you press once and mean.
		if m.prompt.Value() != "" {
			return status("Tab for the discoboxes")
		}
		m.leavePrompt(landLast)
		return nil

	case "down":
		// Down goes to the end of the last line and stops there. The prompt is
		// the bottom of the window, so there is nothing below it to move to —
		// and a Down that jumped to the top of the list would be moving up the
		// screen, which is not what the key says.
		if !m.onLastPromptRow() {
			break
		}
		m.prompt.CursorEnd()
		return nil

	case "tab":
		// Tab is the one key that moves between the halves of the window, in
		// both directions.
		m.leavePrompt(landFirst)
		return nil

	case "shift+tab":
		m.opts.opts[optHarness].cycle(1)
		return nil

	case "alt+e", "f2":
		// Alt-E, and F2 for the terminals where Option is not Meta.
		return editPrompt(m.ctx, m.prompt.Value())

	case "enter":
		return m.run()

	case "shift+enter", "alt+enter", "ctrl+enter", "ctrl+j":
		// A terminal that can tell Ctrl-Enter apart sends ctrl+enter; most
		// send it as ctrl+j, which is the same byte as Ctrl-J. Terminals with
		// key disambiguation report Shift-Enter directly.
		m.prompt.InsertString("\n")
		return nil

	case "ctrl+d":
		// EOF on an empty line quits, the way a shell does. With text in the
		// buffer it is the shell's other meaning, delete forward, which the
		// textarea already implements — so it is passed through.
		if strings.TrimSpace(m.prompt.Value()) == "" {
			return m.closeWindow()
		}

	case "esc":
		return nil
	}

	return m.promptKey(msg)
}

// onFirstPromptRow and onLastPromptRow ask about displayed rows, not lines: a
// line long enough to wrap occupies several, and Up has to walk through them
// the way it walks through separate lines.
func (m *Model) onFirstPromptRow() bool {
	return m.prompt.Line() == 0 && m.prompt.LineInfo().RowOffset == 0
}

func (m *Model) onLastPromptRow() bool {
	info := m.prompt.LineInfo()
	return m.prompt.Line() == m.prompt.LineCount()-1 && info.RowOffset == info.Height-1
}

func (m *Model) promptEnd() {
	for m.prompt.Line() < m.prompt.LineCount()-1 {
		m.prompt.CursorDown()
	}
	m.prompt.CursorEnd()
}

// updateList handles the sandbox pane. A letter is a command here, the way it
// is in discobox-review's file lists, because there is no text to type.
func (m *Model) updateList(msg tea.KeyPressMsg) tea.Cmd {
	switch keyName(msg) {
	case "down", "j":
		// Visual mode holds you in the list: falling out of the bottom of a
		// range you are still drawing would throw the range away.
		if m.list.cursor >= len(m.list.rows())-1 && !m.list.visual {
			m.backToPrompt()
			return nil
		}
		m.list.move(1)
	case "up", "k":
		// Off the top is the filter, which is drawn above the list; off
		// the bottom is the prompt, which is drawn below it. Neither edge is a
		// dead stop, and both lead where the eye is already going.
		if m.list.cursor == 0 && !m.list.visual {
			m.focus = focusFilter
			return nil
		}
		m.list.move(-1)
	case "left", "h":
		// A long name is ellipsized; the row under the cursor can be walked
		// sideways to read the rest of it.
		m.list.scrollName(-4)
	case "right", "l":
		if !m.list.scrollName(4) {
			return status("nothing more to the right")
		}
	case "pgdown":
		m.list.move(m.list.height)
	case "pgup":
		m.list.move(-m.list.height)
	case "home", "g":
		m.list.moveTo(0)
	case "end", "G":
		m.list.moveTo(len(m.list.rows()) - 1)

	case "esc":
		if m.list.visual {
			m.list.visual = false
			return status("visual select canceled")
		}
		m.backToPrompt()
		return nil
	case "tab":
		if m.list.visual {
			m.list.visual = false
			return status("visual select canceled")
		}
		// Tab goes round the window in the order Up climbs it: the prompt, the
		// discoboxes, the filter over them, and back to the prompt. Esc is the
		// way straight out.
		m.focus = focusFilter
		return nil
	case "shift+tab":
		m.optionsOpen = true
		return m.refreshGitCredentialPreview()
	case "V":
		m.list.toggleVisual()
		if !m.list.visual {
			return status("visual select canceled")
		}
		return nil
	case " ":
		if m.list.visual {
			return status("selected %s", plural(m.list.commitVisual(), "box", "boxes"))
		}
		m.list.toggleSelect()
	case "c":
		m.list.clearSelection()
		m.list.visual = false
		return status("selection cleared")
	case "A":
		return m.dispatchConsoleCommand("archived", Sandbox{})
	case "r":
		return tea.Batch(m.dispatchConsoleCommand("refresh", Sandbox{}), status("refreshing"))
	case "?":
		return m.dispatchConsoleCommand("help", Sandbox{})
	case "enter":
		return m.act("a")
	case "delete":
		// Del is where a hand reaches to be rid of a row, and being rid of a
		// discobox here means archiving it: reversible, disk and all. It is
		// the same key as x, filtered and refused the same way. Purge, which
		// is not reversible, stays typed for.
		return m.act("x")
	case ".":
		targets := m.list.targets()
		m.recordConsoleUse("actions")
		m.dialog = actionsDialog(actionTitle(targets), "", m.actions(targets), chooseAction(targets))
	default:
		for _, c := range m.consoleCommands(m.list.current()) {
			if c.key == keyName(msg) && c.key != "" {
				if c.targeted {
					for _, a := range m.actions(m.list.targets()) {
						if a.key == c.key {
							return m.act(c.key)
						}
					}
					if box := m.list.current(); box != nil {
						return m.dispatchConsoleCommand(c.id, *box)
					}
					return status("nothing selected")
				}
				return m.executeConsoleCommand(c, Sandbox{})
			}
		}
	}
	return nil
}

// openOnList decides where the window opens: on the first discobox when there
// is one, and in the composer only when there is nothing to pick.
//
// It is decided once, on the first listing rather than in New, because until
// then nobody knows which of the two it is — and the rows that count are the
// ones the session's saved filters leave, so it waits for the session as well.
// The two loads race; whichever lands second decides. A listing still waiting
// on a server with nothing from the others is not an answer yet: the rows may
// all be on the slow one. Anything typed, pasted or clicked into the window
// before that has already said where the keys should go (touched), and a
// listing that arrived a moment later must not take them somewhere else.
func (m *Model) openOnList() {
	if m.opened || !m.sessionRead || !m.list.loaded {
		return
	}
	if len(m.list.rows()) == 0 && len(m.list.waiting) > 0 {
		return
	}
	m.opened = true
	if m.oneShot() || m.focus != focusPrompt || len(m.list.rows()) == 0 {
		return
	}
	m.leavePrompt(landFirst)
}

// touched settles where the window opens as wherever it is now: a key, paste
// or press has reached the prompt or the list. A dialog's answer, or a
// screen over both — the harnesses, the secrets, the pools, a workspace or
// its audit — went to that, not to either, and leaves the decision to the listing.
func (m *Model) touched() {
	if m.modalUp() || m.onConfigScreen() || m.inPanes() || m.audit != nil {
		return
	}
	m.opened = true
}

func (m *Model) backToPrompt() {
	m.restorePaletteView()
	m.focus = focusPrompt
	if !m.submitting {
		m.prompt.Focus()
	}
}

// setSubmitting marks a create sent or answered. The composer is blurred for
// the stretch, which is what shows it read-only — no cursor, its text greyed
// as the hints under a field are — and focused again after if focus is still
// on it. Blurred alone is not enough to read as read-only: it is also what
// the composer is when the list has the keys, where the draft is still
// yours and drawn as text, so the grey is the submit's own.
func (m *Model) setSubmitting(on bool) {
	m.submitting = on
	styles := m.composerStyles
	if on {
		// The line the cursor was on is drawn in its own style, which is
		// every line of a one-line prompt.
		styles.Blurred.Text = m.st.dimText
		styles.Blurred.CursorLine = m.st.dimText
	}
	m.prompt.SetStyles(styles)
	switch {
	case on:
		m.prompt.Blur()
	case m.focus == focusPrompt:
		m.prompt.Focus()
	}
}

// leavePrompt moves focus up out of the composer: to the sandboxes, or to the
// filter when there are none.
//
// An empty list is exactly when the filter is the thing you want — the folder
// you are standing in has nothing in it, and the sandboxes are somewhere else —
// so landing on it beats refusing to move and leaving no way to reach it.
func (m *Model) leavePrompt(landing listLanding) {
	m.prompt.Blur()
	if len(m.list.rows()) == 0 {
		m.focus = focusFilter
		return
	}
	m.focus = focusList
	// Where you were beats where the key points: leaving the list to type
	// something and coming back should put the cursor back on the sandbox you
	// left it on, whichever key brings you back.
	if m.list.visited {
		return
	}
	if landing == landLast {
		m.list.moveTo(len(m.list.rows()) - 1)
		return
	}
	m.list.moveTo(0)
}

// listLanding is where the cursor goes the first time focus enters the list,
// before it has been anywhere of its own.
type listLanding int

const (
	// The top, for the keys that are not a direction into the list: Tab, and
	// Down off the end of the prompt, which has wrapped round to the top.
	landFirst listLanding = iota
	// The row nearest the prompt, for Up — which is a cursor moving up out of
	// the composer into the row directly above it.
	landLast
)

// followSource points the list at the folder the chosen source files its
// discoboxes under, so what is listed is what the next Enter will join. The
// header and the Source row are one control in both directions: the header
// moves the source (applyFilter), and the source moves the header here.
func (m *Model) followSource() tea.Cmd {
	if f, ok := m.opts.followSource(); ok && f.key != m.list.folder.key {
		m.list.folder = f
		m.list.resetCursor()
		m.layout()
	}
	return status("cutting from %s", m.opts.opts[optSource].display())
}

// updateOptions handles the run options panel.
func (m *Model) updateOptions(msg tea.KeyPressMsg) tea.Cmd {
	opt := m.opts.current()
	switch keyName(msg) {
	case "esc", "tab", "shift+tab":
		m.optionsOpen = false
		return nil
	case "up", "k":
		m.opts.move(-1)
	case "down", "j":
		m.opts.move(1)
	case "left", "h":
		if m.opts.cursor == optSource {
			m.opts.cycleSource(-1)
			return m.followSource()
		}
		opt.cycle(-1)
		if m.opts.cursor == optServer {
			return m.followServer()
		}
	case "right", "l", " ":
		if m.opts.cursor == optSource {
			m.opts.cycleSource(1)
			return m.followSource()
		}
		opt.cycle(1)
		if m.opts.cursor == optServer {
			return m.followServer()
		}
	case "enter":
		if m.opts.cursor == optSource {
			// The whole list: left and right are for the two or three you
			// switch between, and everything else — including a path the
			// listing has never seen — is behind Enter.
			m.dialog = m.opts.sourceDialog()
			return nil
		}
		switch opt.kind {
		case optMulti:
			m.askForItem(opt, "", "", nil)
		default:
			opt.cycle(1)
			if m.opts.cursor == optServer {
				return m.followServer()
			}
		}
	case "backspace", "-":
		if opt.kind == optMulti && len(opt.items) > 0 {
			opt.items = opt.items[:len(opt.items)-1]
		}
	case "ctrl+r":
		m.optionsOpen = false
		return m.run()
	}
	return nil
}

// ---------------------------------------------------------------------------
// actions

// actions is the base level CLI, filtered against what the current targets can
// actually do. Unavailable actions stay on the menu with the reason, rather
// than disappearing and leaving you wondering where upgrade went.
func (m *Model) actions(targets []Sandbox) []action {
	one := len(targets) == 1
	anyUpgrade, anyRepair, anyRunning, anyStopped, anyPausable := false, false, false, false, false
	anyArchived, allArchived := false, len(targets) > 0
	var protected []Sandbox
	for _, s := range targets {
		if s.Protected {
			protected = append(protected, s)
		}
		anyUpgrade = anyUpgrade || s.Upgrade
		anyRepair = anyRepair || s.repairable()
		// A paused box takes both: stop powers it off, start resumes it.
		anyRunning = anyRunning || s.State == StateRunning || s.State == StateDegraded || s.State == StatePaused
		anyPausable = anyPausable || s.pausable()
		anyStopped = anyStopped || s.startable()
		anyArchived = anyArchived || s.State == StateArchived
		allArchived = allArchived && s.State == StateArchived
	}
	attachable := one && targets[0].attachable()
	// The name is written into the box (ADR 26-10-12-026), which is started to
	// take it. An archived one has nothing to start.
	renameable, renameWhy := one, "takes exactly one box"
	if one && targets[0].State == StateArchived {
		renameable, renameWhy = false, "an archived box cannot be started to take a name — unarchive it first"
	}
	settable, settableWhy := one, "takes exactly one box"
	if one && targets[0].State == StateArchived {
		settable, settableWhy = false, "an archived box is unarchived before its settings change"
	}
	// One box's request, never a selection's: approving a credential for
	// several boxes at once is not a thing anyone means to do (ADR 0131 §1).
	waiting, waitingWhy := one && len(m.pendingFor(targets[0])) > 0, "nothing is waiting on this box"
	if !one {
		waitingWhy = "takes exactly one box"
	}
	// A protected box is archived and purged by no one until a person clears
	// its protection (ADR 26-12-21-993 §4), so both say so rather than send
	// what the server would refuse. A selection with one in it is refused
	// whole, as the protection is the point of asking twice.
	archivable, archiveWhy := !allArchived && len(protected) == 0, "already archived"
	purgeable, purgeWhy := allArchived && len(protected) == 0, "archive it first — purge only takes archived boxes"
	if len(protected) > 0 {
		archiveWhy = protectedWhy(protected, "archived")
		purgeWhy = protectedWhy(protected, "purged")
	}
	protection := protectAction(targets, protected, anyArchived)
	return []action{
		{key: "a", press: "a", label: "attach", detail: "join the harness terminal", enabled: attachable,
			why: attachWhy(one, targets)},
		{key: "s", press: "s", label: "shell", detail: "open a shell in the box", enabled: attachable,
			why: attachWhy(one, targets)},
		{key: credentialsKey, press: credentialsKey, label: "answer request", detail: "answer the credential request waiting on the box", enabled: waiting,
			why: waitingWhy},
		{key: renameKey, press: renameKey, label: "rename", detail: "type a new name for the box", enabled: renameable,
			why: renameWhy},
		{key: settingsKey, press: settingsKey, label: "settings", detail: "edit its configured name, harness, egress and discobox API access", enabled: settable,
			why: settableWhy},
		{key: "u", press: "u", label: "upgrade", detail: "re-pin to the current harness image", enabled: anyUpgrade,
			why: "already on the current image"},
		{key: repairKey, press: repairKey, label: "repair", detail: "rebuild the box on the current image, keeping its work", enabled: anyRepair,
			why: "an archived box is unarchived, not repaired"},
		{key: "t", press: "t", label: "stop", detail: "power the box off, keeping its disk", enabled: anyRunning,
			why: "not running"},
		{key: "T", press: "T", label: "start", detail: "power a stopped box back on, or resume a paused one", enabled: anyStopped,
			why: "already on, or archived"},
		{key: pauseKey, press: pauseKey, label: "pause", detail: "freeze the box, keeping its memory, until it is started or used", enabled: anyPausable,
			why: "not running"},
		{key: "x", press: "x", label: "archive", detail: "put it away, disk and all, reversibly", enabled: archivable,
			why: archiveWhy},
		{key: "U", press: "U", label: "unarchive", detail: "bring an archived box back", enabled: anyArchived,
			why: "not archived"},
		{key: "P", press: "P", label: "purge", detail: "destroy it and its data, for good", enabled: purgeable,
			why: purgeWhy},
		protection,
	}
}

// protectKey is the letter protect and unprotect answer to: L, for the lock
// it puts on archive and purge.
const protectKey = "L"

// protectAction is protect, or unprotect when every target is protected
// already: one key that does what the boxes under it can take. Protecting is
// refused an archived box, which the server would refuse too; clearing is a
// person's alone, which the server decides, since the window cannot tell who
// it runs as.
func protectAction(targets, protected []Sandbox, anyArchived bool) action {
	if len(targets) > 0 && len(protected) == len(targets) {
		return action{key: protectKey, press: protectKey, label: "unprotect", detail: "let the box be archived and purged again; a person's to do", enabled: true}
	}
	return action{key: protectKey, press: protectKey, label: "protect", detail: "refuse archive and purge, from anyone, until a person unprotects it", enabled: !anyArchived,
		why: "an archived box cannot be protected — unarchive it first"}
}

// protectedWhy is why archive or purge cannot proceed on a selection holding
// protected boxes, naming them and the way out.
func protectedWhy(protected []Sandbox, done string) string {
	names := make([]string, len(protected))
	for i, box := range protected {
		names[i] = sandboxLabel(box)
	}
	if len(names) == 1 {
		return names[0] + " is protected, so it cannot be " + done + " until a person clears the protection with " + protectKey + " (unprotect)"
	}
	return strings.Join(names, ", ") + " are protected, so they cannot be " + done + " until a person clears the protection with " + protectKey + " (unprotect)"
}

// attachWhy names what is missing, which for the two ways a box can have no
// container is not the same thing. Archived is reversible by intent and says
// so. Anything else with nothing to attach to is a create or rebuild that never
// produced a container, and a settled failure is never retried on its own
// (ADR 0017 §4) — repair is the intent that rebuilds it (ADR 0035).
//
// The state name is not the reason. "the box is error" described the row rather
// than the obstacle, and it was wrong as often as not: the boxes it refused
// mostly had a container and a stale error latched over it.
func attachWhy(one bool, targets []Sandbox) string {
	if !one {
		return "takes exactly one box"
	}
	box := targets[0]
	if box.ImageUnavailable {
		if box.Upgrade {
			return "its image is no longer available on its pool — upgrade moves it to its harness's current image"
		}
		return "its image is no longer available on its pool, and its harness has no newer image"
	}
	if box.attachable() {
		return ""
	}
	if box.State == StateArchived {
		return "the box is archived — unarchive it first"
	}
	return "the box has no container; repair rebuilds it"
}

func actionTitle(targets []Sandbox) string {
	if len(targets) == 1 {
		return targets[0].Name
	}
	return plural(len(targets), "box", "boxes") + " selected"
}

// chooseAction is the action menu's callback: it turns the chosen key into a
// message, which the update loop runs against the live model.
func chooseAction(targets []Sandbox) func(string) tea.Cmd {
	return func(key string) tea.Cmd {
		return func() tea.Msg { return runActionMsg{key: key, targets: targets} }
	}
}

func (m *Model) act(key string) tea.Cmd {
	// A command acts on the visual range and ends the mode, the way staging a
	// visual selection does in discobox-review.
	targets := m.list.targets()
	m.list.visual = false
	return m.actOn(key, targets)
}

// actOn runs one action against the given sandboxes.
//
// The two kinds part here: a verb goes to the API and comes back, leaving the
// window up; an interaction owns the terminal, so the window suspends and hands
// over the real streams until it returns.
func (m *Model) actOn(key string, targets []Sandbox) tea.Cmd {
	if len(targets) == 0 {
		return status("nothing selected")
	}
	var chosen *action
	for _, a := range m.actions(targets) {
		if a.key == key {
			chosen = &a
			break
		}
	}
	if chosen == nil {
		return nil
	}
	// Checked ahead of the guard: a box whose image is gone has no container to
	// attach to, and the guard's answer — repair — is the heavier of the two
	// ways out when an upgrade will do.
	if len(targets) == 1 && targets[0].ImageUnavailable && opensBox(key) {
		m.offerImageUpgrade(targets[0])
		return nil
	}
	if !chosen.enabled {
		m.dialog = errorDialog("Cannot "+chosen.label, chosen.why)
		return nil
	}

	for _, s := range targets {
		if m.ds.ForServer(s.Server) == nil {
			return status("server %q is no longer available", s.Server)
		}
	}
	m.recordConsoleUse(chosen.label)

	if key == renameKey {
		return m.askRename(targets[0])
	}
	if key == settingsKey {
		return m.askSettings(targets[0])
	}
	if key == credentialsKey {
		return m.openCredentialDialog(targets[0])
	}
	if action, ok := interactions[key]; ok {
		// Every interaction is drawn in the window, and a pane shows one
		// discobox. The enabled check has already said so with the reason; this
		// is the menu's own path, where the key was not offered.
		if len(targets) != 1 {
			return status("%s takes exactly one box", action)
		}
		box := targets[0]
		switch action {
		case InteractAttach:
			// On the workspace screen the terminal is already there — back to
			// the primary, which is what attach means there: it is the session
			// the workspace is a view onto. From the list it is the screen to
			// open.
			if m.inPanes() && m.boxRef(box) == m.boxRef(m.paneBox) {
				// By pointer rather than by number: the primary is 0 in the
				// digits, but the services sit ahead of it in the strip and a
				// jump by position would land on one of those.
				if primary := m.primary(); primary != nil {
					m.focusPane(primary)
				}
				return nil
			}
			return m.openFromList(action, box)
		case InteractShell:
			if m.inPanes() && m.boxRef(box) == m.boxRef(m.paneBox) {
				return m.newShell()
			}
			return m.openFromList(action, box)
		default:
			return nil
		}
	}

	verb, ok := verbs[key]
	if key == protectKey {
		verb, ok = VerbProtect, true
		if chosen.label == "unprotect" {
			verb = VerbUnprotect
		}
	}
	if !ok {
		return nil
	}
	if verb == VerbPurge {
		// Archiving is reversible and needs no ceremony. Purging is not.
		question := fmt.Sprintf("Purge %s? The disk and everything on it goes, and unarchive cannot bring it back.",
			actionTitle(targets))
		d := confirmDialog("Purge", question, func(string) tea.Cmd {
			return func() tea.Msg { return runVerbMsg{verb: VerbPurge, targets: targets} }
		})
		// Enter means no: a destruction nobody can undo has to be typed for,
		// not fallen into by answering the dialog the way every other one is.
		d.defaultNo = true
		m.dialog = d
		return nil
	}
	if verb == VerbPause {
		// Only a running box can be paused: the rest of a selection is left
		// as it is, rather than sent a pause the server would refuse.
		targets = slices.DeleteFunc(slices.Clone(targets), func(s Sandbox) bool { return !s.pausable() })
	}
	if verb == VerbArchive && m.inPanes() && len(targets) == 1 && m.boxRef(targets[0]) == m.boxRef(m.paneBox) {
		// From the workspace the one target is the discobox it shows.
		return m.archiveWorkspace(targets[0])
	}
	return m.runVerb(verb, targets, verbThen{})
}

// runVerbMsg is a confirmed verb on its way back to the live model, for the
// same reason the action menu emits a message rather than running anything.
type runVerbMsg struct {
	verb    Verb
	targets []Sandbox
}

// repairKey is the letter repair answers to. It is R rather than r, which
// refreshes the list — and the shift is no loss on an action that rebuilds a
// container, next to one that redraws a table.
const repairKey = "R"

// pauseKey is the letter pause answers to (ADR 26-10-20-317 §3). The
// lowercase letters a pause would reach for are taken in the list, p by the
// pull request and z by Zed; Z is free on the list and after the leader, and
// reads as the box going to sleep.
const pauseKey = "Z"

var verbs = map[string]Verb{
	"u":       VerbUpgrade,
	repairKey: VerbRepair,
	"t":       VerbStop,
	"T":       VerbStart,
	pauseKey:  VerbPause,
	"x":       VerbArchive,
	"U":       VerbUnarchive,
	"P":       VerbPurge,
}

var interactions = map[string]Interaction{
	"a": InteractAttach,
	"s": InteractShell,
}

// runVerb applies a lifecycle verb to every target, in one command: the window
// reports once, on the whole batch, rather than flickering a line per sandbox.
//
// An archive takes its boxes off the list as it is sent, as archived boxes
// are (sandboxList.markArchiving): the server takes it at once, but the list
// would otherwise say so only once it had answered and been read again,
// seconds in which the row looks untouched.
//
// then is what the answer does beyond being reported (verbThen).
func (m *Model) runVerb(verb Verb, targets []Sandbox, then verbThen) tea.Cmd {

	feed, next := m.narrate()
	m.busy = string(verb) + "…"
	if verb == VerbArchive {
		m.list.markArchiving(targets)
	}
	run := func() tea.Msg {
		defer feed.close()
		errs := make([]error, len(targets))
		notes := make([]string, len(targets))
		for i, box := range targets {
			source := m.ds.ForServer(targets[i].Server)
			if source == nil {
				errs[i] = fmt.Errorf("server %q is no longer available", targets[i].Server)
				continue
			}
			notes[i], errs[i] = source.Do(m.ctx, verb, box.ID, feed.credentials())
		}
		return verbDoneMsg{verb: verb, targets: targets, errs: errs, notes: notes, then: then}
	}
	return tea.Batch(run, next)
}

// archiveWorkspace archives the discobox whose workspace is open, leaving the
// workspace as the request starts: putting the discobox away takes away what
// the workspace was a view onto. The launcher lands on its list, where the
// answer is reported.
//
// Where the tree walks (treeAvailable) it goes on to the row after the
// archived one instead — the one before, from the last. The list's cursor is
// put on that row as the request starts, and once the archive is answered a
// live or parked box there is switched to, its panes in front (archivedOnTo).
// Not before: the archive owns the busy line and what it narrates — a
// credential it asks for included — until it is answered, and an attach
// started beside it would take both. Any other box is only pointed at, since
// attaching to it would start it; with no workspace left there is no tree,
// so that is the list's cursor on the home screen.
//
// A window that is one command's own has no list behind it, so it waits for
// the answer on a screen of its own and then goes, as its detach does. Esc
// does not take that wait down: the window going takes the process with it,
// and an archive cut off on its way to the server is one nobody can say
// happened.
func (m *Model) archiveWorkspace(box Sandbox) tea.Cmd {
	// Read before the workspace closes: the tree is drawn only beside one.
	var next *Sandbox
	if m.treeAvailable() {
		next = m.list.neighbor(box)
	}
	m.closeWorkspace()
	m.layout()
	if next != nil {
		m.listCursorTo(*next)
		return m.runVerb(VerbArchive, []Sandbox{box}, verbThen{next: m.boxRef(*next)})
	}
	leave := m.attach != nil
	if leave {
		d := statusDialog("Archiving "+sandboxLabel(box), "archiving the discobox")
		d.windowWait = true
		// Nothing here is pressed: the line says what happens, and names no
		// key, rather than the status card's "Esc stops watching".
		d.keys = []hint{says("this window closes when the archive is answered")}
		// Closing a card puts up the one it came from, so a card that is its
		// own back is one Esc leaves where it is.
		d.back = d
		m.dialog = d
	}
	return m.runVerb(VerbArchive, []Sandbox{box}, verbThen{leave: leave})
}

// archivedOnTo goes on from an archive beside the tree to the box it picked
// (verbThen.next), once the archive is answered. A failed archive leaves the
// box where it was, so the cursor goes back to it. A window that has moved on
// meanwhile — the cursor moved off the picked row, another box opened, a card
// up — keeps where it is.
func (m *Model) archivedOnTo(msg verbDoneMsg, failed bool) tea.Cmd {
	cur := m.list.current()
	if cur == nil || m.boxRef(*cur) != msg.then.next || m.hasWorkspace() || m.wsOpening || m.dialog != nil || m.focus != focusList {
		return nil
	}
	if failed {
		m.listCursorTo(msg.targets[0])
		return nil
	}
	if box := *cur; box.live() || m.parked[m.boxRef(box)] != nil {
		return m.switchTo(box)
	}
	return nil
}

func (m *Model) verbDone(msg verbDoneMsg) tea.Cmd {
	m.busy = ""
	// A verb that acted on anything is worth clearing the selection for: the
	// marks were put there to run this, and leaving them invites running it
	// twice.
	failed := 0
	var firstErr error
	for _, err := range msg.errs {
		if err != nil {
			failed++
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	done := len(msg.targets) - failed
	if done > 0 {
		m.list.clearSelection()
	}
	// Before anything puts the cursor back on a box whose archive failed:
	// its row is listed again first.
	if msg.verb == VerbArchive {
		var answered, refused []Sandbox
		for i, box := range msg.targets {
			if msg.errs[i] != nil {
				refused = append(refused, box)
			} else {
				answered = append(answered, box)
			}
		}
		m.list.answeredArchives(answered, m.listPoll.sent)
		m.list.unmarkArchiving(refused)
	}
	// The archive that left a one-command window's workspace was waiting for
	// this answer to close the window, with the failure if there was one —
	// the way an attach that fails ends. See archiveWorkspace.
	if msg.then.leave {
		if firstErr != nil {
			return m.exit(fmt.Errorf("%s: %w", msg.verb, firstErr))
		}
		return m.exit(nil)
	}
	var onTo tea.Cmd
	if msg.then.next.id != "" {
		onTo = m.archivedOnTo(msg, failed > 0)
	}
	switch {
	case failed == 0:
		return tea.Batch(m.refresh(), m.report(false, "%s: %s%s", msg.verb, plural(done, "box", "boxes"), m.verbNotes(msg)), onTo)
	case done == 0 && len(msg.targets) == 1:
		return tea.Batch(m.refresh(), m.report(true, "%s: %v", msg.verb, firstErr), onTo)
	default:
		return tea.Batch(m.refresh(), m.report(true, "%s: %d of %d failed: %v", msg.verb, failed, len(msg.targets), firstErr), onTo)
	}
}

// verbNotes is what a verb's answer left its sandboxes doing beyond what the
// verb says, for the line that reports it: the note alone for one sandbox,
// and each noted sandbox by name for several.
func (m *Model) verbNotes(msg verbDoneMsg) string {
	var noted []string
	for i, note := range msg.notes {
		if note == "" || msg.errs[i] != nil {
			continue
		}
		if len(msg.targets) == 1 {
			return ", " + note
		}
		noted = append(noted, sandboxLabel(msg.targets[i])+" "+note)
	}
	if len(noted) == 0 {
		return ""
	}
	return "; " + strings.Join(noted, "; ")
}

// ---------------------------------------------------------------------------
// rename

// renameKey is the letter rename answers to: in the list, in the box menu, and
// behind the leader in a pane. It is not in verbs or interactions, because
// rename needs a name typed into a dialog first. actOn handles it before both.
const renameKey = "e"

// renameMsg is an accepted name on its way back to the live model, the same way
// the action menu and a confirmation hand their answers back.
type renameMsg struct {
	box  Sandbox
	name string
}

type renameDoneMsg struct {
	name string
	err  error
}

// askRename opens the input dialog on the name the discobox already has, so the
// common edit — a word added to a name that is nearly right — is a word typed
// rather than a name retyped.
func (m *Model) askRename(box Sandbox) tea.Cmd {
	// Enter on what is shown asks for nothing, whichever name that is: on a
	// box nobody has named it is the title its harness set, and accepting it
	// would freeze that as the box's name. An empty line takes a
	// given name away, which puts the title back; on a box with none there is
	// nothing to take.
	question := "What should this discobox be called?"
	if box.GivenName != "" {
		question += " An empty name gives back the title its harness set."
	}
	// The box's name holds nothing its program is doing, which is its
	// activity (ADR 26-11-19-075 §4), so it is offered as it is.
	current := displayName(box)
	m.dialog = inputDialog("Rename", question, "name", current,
		func(name string) tea.Cmd {
			if name == current || (name == "" && box.GivenName == "") {
				return status("name unchanged")
			}
			return func() tea.Msg { return renameMsg{box: box, name: name} }
		})
	return nil
}

func (m *Model) rename(box Sandbox, name string) tea.Cmd {
	m.busy = "rename…"
	return func() tea.Msg {
		return renameDoneMsg{name: name, err: m.ds.ForServer(box.Server).Rename(m.ctx, box.ID, name)}
	}
}

func (m *Model) renameDone(msg renameDoneMsg) tea.Cmd {
	m.busy = ""
	if msg.err != nil {
		return m.report(true, "rename: %v", msg.err)
	}
	if msg.name == "" {
		return tea.Batch(m.refresh(), m.report(false, "name cleared"))
	}
	return tea.Batch(m.refresh(), m.report(false, "renamed to %s", msg.name))
}

// ---------------------------------------------------------------------------
// run

// run is Enter in the prompt: the whole point of the window.
//
// An empty prompt is not an error. It means the other thing you come here for:
// a sandbox of your own to work in, with no harness given anything to do.
func (m *Model) run() tea.Cmd {
	if m.submitting {
		return nil
	}
	// "/exit" and "/quit" are what a harness's own prompt takes to leave, and
	// somebody who types one here means to leave too — not to cut a discobox
	// and hand it a slash command. It closes the window the way leader-q does,
	// with the composer emptied so the next window does not open on it.
	if v := strings.TrimSpace(m.prompt.Value()); v == "/exit" || v == "/quit" {
		m.prompt.Reset()
		return m.closeWindow()
	}
	if m.askHowToCreate() {
		return m.refreshGitCredentialPreview()
	}
	return m.runRequest(m.opts.request(m.prompt.Value(), m.opts.opts[optSource].selected()))
}

// askHowToCreate stops a create and puts the create card up: where this
// discobox is cut from, and under that the harness, the server and what is
// brought in beside the source. It reports whether the run was stopped.
//
// It is asked of every create, whatever the header says. The card opens with
// its cursor on the Source row's choice: the last create's answer, kept across
// windows, until the header or the row is moved to name another place. Asking
// only when the header named none was a card that sometimes appeared, and the
// one place to look at the harness before a create was a panel that had to be
// remembered.
//
// The source answered is where this one discobox is cut from, not a filter:
// the header stays where it was (cutFrom), so the list shows what it showed
// once the create is done. The settings under it are the run options' own
// rows, and stay as they are left.
//
// A window whose session has not landed yet has no directory or sources to
// offer. It is left to `discobox run`'s own resolution, the way a prompt
// submitted before the harnesses land is.
func (m *Model) askHowToCreate() bool {
	if m.session.Directory == "" {
		return false
	}
	m.dialog = m.createDialog(m.opts.newCreateCard(m.prompt.Value(), nil))
	return true
}

// askForSource opens the field a source is typed into. problem is what was
// wrong with the last thing typed, which the field opens holding: a path that
// is not there is corrected in place rather than retyped from memory. A field
// opened off the create card goes back to it when it is left unanswered.
func (m *Model) askForSource(value, problem string, card *createCard) {
	body := sourceHint
	if problem != "" {
		body = problem
	}
	d := inputDialog("Source", body, m.opts.sourceLabel(), value,
		func(v string) tea.Cmd {
			return func() tea.Msg {
				return sourceChosenMsg{source: strings.TrimSpace(v), typed: true, card: card}
			}
		})
	d.err = problem != ""
	if card != nil {
		d.onCancel = func() tea.Cmd {
			m.dialog = m.createDialog(card)
			return nil
		}
	}
	m.dialog = d
}

// resolveSource checks a source typed by hand before the window takes it. The
// list's own choices are places the project has already been cut from and need
// no checking; a path typed into the field is vouched for by nothing, and the
// create is the wrong place to find out — it fails on it seconds later with the
// field gone.
func (m *Model) resolveSource(msg sourceChosenMsg) tea.Cmd {
	if msg.source == "" {
		// Nothing typed is the folder the field offered as its placeholder,
		// which is where the window was cutting from already.
		if msg.card != nil {
			return m.cutFrom(msg.card, m.opts.sourceDir())
		}
		m.opts.chooseSource("")
		return m.followSource()
	}
	return func() tea.Msg {
		resolved, err := m.ds.ResolveSource(m.ctx, msg.source)
		return sourceResolvedMsg{typed: msg.source, source: resolved, card: msg.card, err: err}
	}
}

// sourceResolvedMsg is what the check came back with: the source as the create
// path will take it, or what is wrong with what was typed.
type sourceResolvedMsg struct {
	// typed is what was in the field, which a refusal puts back into it.
	typed  string
	source Source
	card   *createCard
	err    error
}

// askForItem opens the field one more value of a repeated flag is typed into:
// an env, a secret, a skills directory, another source. problem is what was
// wrong with the last thing typed, which the field opens holding. card is the
// create card the row was on, which the field goes back to however it closes;
// nil is the run options panel, which is still up underneath.
//
// A row whose values name sources has each one checked before it takes it
// (option.checked), for the reason a source typed by hand is: a directory that
// is not there fails the create seconds later, with the field gone.
func (m *Model) askForItem(opt *option, value, problem string, card *createCard) {
	body := opt.hint
	if problem != "" {
		body = problem
	}
	d := inputDialog("Add "+opt.label, body, opt.example, value, func(v string) tea.Cmd {
		switch {
		case v == "":
			return nil
		case opt.commas:
			entries, ok := commaEntries(v)
			if !ok {
				m.askForItem(opt, v, "an entry is empty: separate entries with one comma", card)
				return nil
			}
			opt.items = append(opt.items, entries...)
			return nil
		case !opt.checked:
			opt.items = append(opt.items, v)
			return nil
		}
		return func() tea.Msg {
			resolved, err := m.ds.ResolveSource(m.ctx, v)
			return itemResolvedMsg{opt: opt, typed: v, source: resolved, card: card, err: err}
		}
	})
	d.err = problem != ""
	if card != nil {
		d.back = m.createDialog(card)
	}
	m.dialog = d
}

// commaEntries is a comma-separated value as its flag reads it, each entry
// trimmed; ok is false when one is empty, which the flag refuses too.
func commaEntries(v string) ([]string, bool) {
	var out []string
	for _, entry := range strings.Split(v, ",") {
		if entry = strings.TrimSpace(entry); entry == "" {
			return nil, false
		}
		out = append(out, entry)
	}
	return out, true
}

// itemResolvedMsg is what the check of a repeated row's source came back with.
type itemResolvedMsg struct {
	opt    *option
	typed  string
	source Source
	card   *createCard
	err    error
}

// cutFrom carries on the create a card was answered for. Its answer is where
// this one discobox comes from, not a filter: the header is not moved, so the
// list still shows what it showed once the create is done. The Source row is,
// and the answer is kept for the next window too, so the same place is one
// Enter away from now on.
func (m *Model) cutFrom(card *createCard, source string) tea.Cmd {
	m.opts.cutFrom(source)
	if card.base != nil {
		// The card stood in for the window's wait screen (startPendingRun),
		// and the run it answered goes back to it rather than to the list.
		m.dialog = m.waitDialog(creatingTitle, "starting")
	}
	ds, ctx := m.ds, m.ctx
	save := func() tea.Msg {
		if err := ds.SaveLastSource(ctx, source); err != nil {
			return statusMsg{text: "cannot save where this was cut from: " + err.Error(), err: true}
		}
		return nil
	}
	return tea.Batch(save, m.runRequest(card.requestFrom(source)))
}

// runRequest is a run past the questions about the harness it lands on, from
// wherever the request came: the composer, or the command the window was opened
// by (WithRun). Both take the same path, which is the point of handing the
// command's request to the window rather than having it create for itself.
func (m *Model) runRequest(req RunRequest) tea.Cmd {
	if cmd, stop := m.askForRunHarness(req); stop {
		return cmd
	}
	return m.checkLaunchSignIn(req, "")
}

// startPendingRun starts the run the window was opened on, once there is a
// harness listing to ask its questions against. It is a no-op for every window
// that was not opened on one, and for the second listing of one that was.
func (m *Model) startPendingRun() tea.Cmd {
	if m.pendingRun == nil || !m.harnessesAnswered {
		return nil
	}
	req := *m.pendingRun
	if m.askSource {
		if m.session.Directory == "" {
			// The session is still out, and it is what the card offers.
			return nil
		}
		m.pendingRun, m.askSource = nil, false
		m.opts.prefill(req)
		m.dialog = m.createDialog(m.opts.newCreateCard("", &req))
		// The window is this run, so leaving it any way at all before the
		// create is asked for — Ctrl-C included — is leaving with nothing made.
		m.exitErr = errNothingCreated
		return m.refreshGitCredentialPreview()
	}
	m.pendingRun = nil
	return m.runRequest(req)
}

// errNothingCreated is how `discobox run` ends when its create card is turned
// down: an error, because a command that made nothing should not say it
// succeeded.
var errNothingCreated = errors.New("no discobox was created")

// startRun is the run itself, past the questions about which harness it lands
// on and whether that harness is signed in.
func (m *Model) startRun(req RunRequest) tea.Cmd {
	// A discobox with no source has no working tree to carry anything out of,
	// so there is nothing either question could be about; and both answered
	// leaves nothing to ask.
	if req.NoSource || (req.IncludeDirty != "" && req.CopyDirectory != "") {
		return m.create(req)
	}
	// There is only something to ask about when the working tree has something
	// in it, and which question depends on whether it is a repository's.
	m.setSubmitting(true)
	m.waiting("checking the working tree")
	return func() tea.Msg {
		workspace, err := m.ds.Workspace(m.ctx, req.Source)
		return workspaceCheckedMsg{req: req, workspace: workspace, err: err}
	}
}

// askForRunHarness stops a run with no explicit harness or project default.
// The picker can set a default or run this box with the built-in Shell.
func (m *Model) askForRunHarness(req RunRequest) (tea.Cmd, bool) {
	if strings.TrimSpace(req.Harness) != "" || m.projectDefaultHarness() != nil {
		return nil, false
	}
	if !m.harnesses.loaded {
		// The listing has not landed yet, so there is nothing to ask about with
		// any confidence. The server refuses a create it cannot resolve, which
		// is the answer this would only be guessing at.
		return nil, false
	}
	candidates := m.harnesses.all
	if len(candidates) == 0 {
		return m.runFailed(errors.New(sandboxcreate.NoRunHarness)), true
	}

	items := make([]action, 0, len(candidates))
	choices := make([]sandboxcreate.HarnessChoice, 0, len(candidates))
	for i, harness := range candidates {
		choice := sandboxcreate.RunHarnessChoice(harness.ID, harness.Name, harness.Slug, harness.Parent, harness.SignIn)
		choices = append(choices, choice)
		n := itoa(i + 1)
		items = append(items, action{
			key: n, press: n, label: choice.Label, detail: choice.Detail, enabled: true,
		})
	}
	menu := actionsDialog(sandboxcreate.RunHarnessPrompt,
		"This project has no default harness. Use discobox run -H <harness> for one box. "+
			"Change the default in discobox configure.",
		items, func(key string) tea.Cmd {
			for i, harness := range candidates {
				if itoa(i+1) == key {
					if override := choices[i].Override; override != "" {
						req.Harness = override
						return func() tea.Msg { return resumeRunMsg{req: req} }
					}
					return func() tea.Msg { return harnessDefaultMsg{harness: harness, resume: &req} }
				}
			}
			return nil
		})
	menu.keys = []hint{pressing("Enter chooses", "enter"), pressing("Esc cancels", "esc")}
	m.leavesTheRun(menu)
	m.dialog = menu
	return nil, true
}

// chooseDefaultHarness acts on that choice: the harness becomes the default,
// and the run that asked the question runs when it is answered.
func (m *Model) chooseDefaultHarness(msg harnessDefaultMsg) tea.Cmd {
	return m.runHarnessVerb(HarnessSetDefault, msg.harness, msg.resume)
}

// projectDefaultHarness is the harness the project runs when nothing says
// otherwise, or nil when it has named none.
func (m *Model) projectDefaultHarness() *Harness {
	for _, harness := range m.harnesses.all {
		if harness.Default {
			return &harness
		}
	}
	return nil
}

// leavesTheRun makes turning down a question a run stopped to ask end the
// run's own window, as turning down its create card does (createDialog):
// nothing was made, and there is no list behind the question to land on. The
// launcher's question just closes, back to the list it was asked from.
//
// Ctrl-C closes the window without asking the question's onCancel, so the
// window is left saying nothing was made until the create says otherwise.
func (m *Model) leavesTheRun(d *dialog) {
	if m.oneShot() {
		m.exitErr = errNothingCreated
		d.onCancel = func() tea.Cmd { return m.exit(errNothingCreated) }
	}
}

func (m *Model) workspaceChecked(msg workspaceCheckedMsg) tea.Cmd {
	m.busy = ""
	// Not sent yet: a question may come first, and a question is modal. The
	// create sets it again when it goes.
	m.setSubmitting(false)
	if msg.err != nil {
		return m.runFailed(fmt.Errorf("cannot read the working tree: %w", msg.err))
	}
	if !msg.workspace.Carries {
		return m.create(msg.req)
	}
	if !msg.workspace.Repository {
		if msg.req.CopyDirectory != "" {
			return m.create(msg.req)
		}
		return m.askToCopyDirectory(msg.req, msg.workspace.Directory)
	}
	if msg.req.IncludeDirty != "" {
		return m.create(msg.req)
	}
	// Excluding leads, the way it does in `discobox run`: the default answer is
	// the one that changes nothing about what the sandbox sees. The repository
	// named is the one the run is cut from, which is not the window's own
	// directory when the source option names another.
	m.dialog = m.includeDirtyDialog("Uncommitted changes", msg.workspace.Directory, dirtyWorkspaceBody(msg.workspace), true, msg.req)
	return nil
}

// dirtyWorkspaceBody says what the question is about under the directory it
// names: how many paths differ from the checked-out commit, and enough of them
// to recognize the change by. A listing that reported no paths still asks the
// question — what it is about is the working tree, not the count.
func dirtyWorkspaceBody(workspace SourceWorkspace) string {
	changes := "It has uncommitted changes"
	if n := len(workspace.Changes); n > 0 {
		changes = fmt.Sprintf("It has %s (%s)",
			plural(n, "uncommitted change", "uncommitted changes"), summarizeNames(workspace.Changes))
	}
	return changes + ". Carry them into the discobox as a snapshot on top of the checked-out commit?"
}

// summarizeNames is a few of the names and then how many more there are: enough
// to recognize a change by its paths, or a login by its variables, without
// turning the line into a listing.
func summarizeNames(names []string) string {
	const shown = 3
	summary := strings.Join(names[:min(shown, len(names))], ", ")
	if len(names) > shown {
		summary = fmt.Sprintf("%s and %d more", summary, len(names)-shown)
	}
	return summary
}

// askToCopyDirectory is the same question for a source directory that is in no
// Git repository: there is no commit to fall back to, so what it decides is
// whether the directory itself is copied in. Answering no still creates the
// discobox — with nothing checked out in it, the way --no-source does
// (ADR 0077 §1).
//
// The size is counted while the question is up rather than before it: a home
// directory takes long enough to walk that waiting for the number would be the
// thing the question exists to avoid.
func (m *Model) askToCopyDirectory(req RunRequest, dir string) tea.Cmd {
	total, stop := m.ds.MeasureDirectory(m.ctx, dir)
	m.copySize, m.copyStop, m.copyDir = total, stop, dir
	m.dialog = m.includeDirtyDialog("Copy this directory?", dir, copyDirectoryBody, false, req)
	m.dialog.emphasis = directoryCopySize(total())
	m.copyDialog = m.dialog
	return m.pollDirectorySize()
}

// includeDirtyDialog is the two-answer question about what local content
// reaches the discobox. It uses the same two descriptive rows as the standalone
// run prompt. Both answers are answers — the discobox is created either way —
// so an explicit no still creates. Canceling the copy question stops the run;
// the dirty-work question keeps its default of excluding local changes.
//
// The two questions differ in what they decide and which answer leads. About
// a repository's uncommitted work, excluding leads, so Enter means the
// discobox sees the committed history; the answer is IncludeDirty. About a
// directory in no repository there is no commit to start from instead, so
// copying leads — the size on the dialog is the reason to ask — and the answer
// is CopyDirectory. The directory is the dialog's subject, on a row of its own
// above the body.
func (m *Model) includeDirtyDialog(title, dir, body string, repository bool, req RunRequest) *dialog {
	answer := func(yes string) tea.Cmd {
		req := req
		if repository {
			req.IncludeDirty = yes
		} else {
			req.CopyDirectory = yes
		}
		return func() tea.Msg { return createMsg{req: req} }
	}
	items := []action{
		{key: "true", press: "y", label: "Copy the directory in", detail: "Everything in it arrives as uncommitted changes", enabled: true},
		{key: "false", press: "n", label: "Do not copy the directory", detail: "Create the discobox with nothing checked out in it", enabled: true},
	}
	if repository {
		items = []action{
			{key: "false", press: "n", label: "Start from the last commit", detail: "Leave the uncommitted changes here", enabled: true},
			{key: "true", press: "y", label: "Include uncommitted changes", detail: "Start the discobox from a snapshot of the working tree", enabled: true},
		}
	}
	d := actionsDialog(title, body, items, answer)
	d.subject = dir
	if repository {
		d.onCancel = func() tea.Cmd { return answer("false") }
	} else {
		m.leavesTheRun(d)
	}
	return d
}

// directorySized writes the walk's latest total into the question it belongs
// to. A dialog that is no longer up has been answered, and the walk behind it
// is stopped rather than left reading the disk for nobody.
func (m *Model) directorySized() tea.Cmd {
	if m.copyDialog == nil || m.dialog != m.copyDialog {
		m.endDirectorySize()
		return nil
	}
	total := m.copySize()
	m.copyDialog.emphasis = directoryCopySize(total)
	if total.Done {
		m.endDirectorySize()
		return nil
	}
	return m.pollDirectorySize()
}

func (m *Model) pollDirectorySize() tea.Cmd {
	return tick(directorySizeInterval, func(time.Time) tea.Msg { return directorySizeMsg{} })
}

// endDirectorySize stops the walk and forgets it. It is safe on a question that
// was never asked, and on one whose walk already finished.
func (m *Model) endDirectorySize() {
	if m.copyStop != nil {
		m.copyStop()
	}
	m.copySize, m.copyStop, m.copyDialog, m.copyDir = nil, nil, nil, ""
}

// directorySizeInterval is how often the copy question re-reads its walk: often
// enough that the number is visibly climbing, and no more than that.
const directorySizeInterval = 200 * time.Millisecond

// copyDirectoryBody is the copy question, under the directory it names. What it
// would cost is not in here: it is the dialog's emphasis, on a line of its own
// under this one, because it is the whole of what the answer turns on and it is
// still arriving.
const copyDirectoryBody = "It is not a Git repository, so copying it into the discobox means copying all of it. " +
	"Answering no creates the discobox anyway, with nothing checked out in it."

// directoryCopySize is that line, with as much of the count as the walk behind
// the question has reached. Nothing counted yet says so rather than reporting a
// zero that is about to be wrong.
func directoryCopySize(total DirectoryTotal) string {
	if total.Files == 0 && !total.Done {
		return "calculating…"
	}
	counted := fmt.Sprintf("%s in %s", humanBytes(total.Bytes), plural(int(total.Files), "file", "files"))
	if !total.Done {
		counted += ", still counting…"
	}
	return counted
}

// createMsg carries a settled request back to the live model.
type createMsg struct{ req RunRequest }

// creatingTitle is the wait's title before there is a discobox to name. It
// becomes "Starting <name>" the moment the create comes back with one.
const creatingTitle = "Creating a discobox"

// windowWaiting is whether the card up is the window's own wait (windowWait).
func (m *Model) windowWaiting() bool {
	return m.dialog != nil && m.dialog.windowWait
}

// waitDialog is the screen a window that is one command's own waits on: what
// it is waiting for, with the newest report under it. The console has none;
// it watches a create in the discobox's opening workspace (watchCreate).
//
// Such a window has no list behind it, so leaving the wait leaves the window —
// and leaves the discobox alone: it was created before this screen went up, or
// is being created by a request the server has already taken, and it carries
// on coming up either way. Nothing is stopped and nothing is attached to.
func (m *Model) waitDialog(title, body string) *dialog {
	d := statusDialog(title, body)
	d.windowWait = true
	// What the key does, and then what it does not do: the second half is
	// the reassurance, not an offer, so it names no key.
	d.keys = []hint{pressing("Esc closes this window", "esc"), says("the discobox carries on")}
	d.onCancel = func() tea.Cmd { return m.exit(nil) }
	d.shortcuts = map[string]func() tea.Cmd{provisionItemKey: func() tea.Cmd {
		m.provisionWait.pick.next()
		return nil
	}}
	return d
}

func (m *Model) create(req RunRequest) tea.Cmd {
	if m.oneShot() {
		// The window is this run, so the wait is the screen: there is no list
		// behind it for a busy line to sit under. The launcher's own runs keep
		// the list they were started from and report on the busy line there.
		m.dialog = m.waitDialog(creatingTitle, "")
		// From here a discobox may exist, and leaving is not a failure.
		m.exitErr = nil
	}
	m.setSubmitting(true)
	m.waiting("creating the discobox")
	// Create resolves a source, may snapshot a dirty tree, and may push the
	// whole thing to a server that cannot reach this directory. Which of those
	// is underway is knowable only here, so the shared creation path reports it
	// and the busy line follows along (ADR 0060).
	feed, next := m.narrate()
	m.createNarrating = true
	// Both answers below are about this one create, and arrive on goroutines
	// of their own in either order; this is where each learns what the other
	// did (watchCreate, created).
	watch := &createWatch{}
	// The prompt is let go of as soon as the server has the create, not when
	// the whole run is over: delivering the source and bringing the discobox
	// up take a while, and a composer still holding a prompt that is already
	// running reads as one that was not sent. Not before, either — a create
	// the server refuses leaves the prompt where it was, to be sent again.
	accepted := make(chan Sandbox, 1)
	create := func() tea.Msg {
		defer feed.close()
		defer close(accepted)
		// Run calls accepted on this goroutine, so the flag needs no lock.
		var taken bool
		deliveryRequest := req
		deliveryRequest.Credentials = feed.credentials()
		deliveryRequest.ConfirmSSHInclude = func(ctx context.Context) (bool, error) {
			return feed.confirm(ctx, narrationQuestion{
				title: "Enable SSH aliases?",
				body:  "Add Discobox Include lines to your SSH config (~/.ssh/config and Windows SSH config under WSL)?",
				choices: []action{
					{key: "yes", label: "Yes", enabled: true},
					{key: "no", label: "No", enabled: true},
				},
				yes: "yes",
			})
		}
		sandbox, err := m.ds.Run(m.ctx, deliveryRequest, feed.report, feed.warn, func(box Sandbox) {
			taken = true
			select {
			case accepted <- box:
			default:
			}
		})
		return createdMsg{sandbox: sandbox, req: req, create: watch, accepted: taken, err: err}
	}
	spent := func() tea.Msg {
		if box, ok := <-accepted; ok {
			return promptSpentMsg{req: req, sandbox: box, create: watch}
		}
		return nil
	}
	return tea.Batch(create, next, spent)
}

// promptSpentMsg says the server has taken a create, so the prompt it carried
// is running and no longer the composer's, and the discobox it made exists.
type promptSpentMsg struct {
	req     RunRequest
	sandbox Sandbox
	create  *createWatch
}

// createWatch is what one create's two answers — the server taking it
// (promptSpentMsg) and the create finishing (createdMsg) — know of each
// other. They are sent from goroutines of their own, so either can arrive
// first; it is read and written only in Update. One to a create, since a
// second can be started while the first is still delivering its source.
type createWatch struct {
	// shown is whether the window went to the discobox when the server took
	// it (watchCreate).
	shown bool
	// answered is whether the create has finished (created), after which
	// there is nothing for the window to go to the discobox and wait for.
	answered bool
}

// watchCreate takes the window to the discobox a create has just made, the
// moment the server has it, rather than leaving the composer — or the new
// discobox card — on screen while the source is delivered. Its workspace is
// shown on its way up, and the create's steps are narrated in its frame
// (viewOpening); the attach starts once the create is done (created).
//
// Not in a window that is one run's own, whose wait screen already is the
// run; not for a detached create, which asked to stay where it was; and not
// once the create has answered (createWatch), which either opened the attach
// itself or found nothing to attach to.
func (m *Model) watchCreate(msg promptSpentMsg) tea.Cmd {
	box := msg.sandbox
	if m.oneShot() || msg.req.Detach || box.ID == "" || msg.create.answered {
		return nil
	}
	// Parking leaves the create's own narration running (endLiveScreen): its
	// steps carry on in the frame of the workspace it is going to.
	m.parkWorkspace()
	m.paneBox = box
	m.showOpening()
	msg.create.shown = true
	m.syncWidth()
	m.layout()
	return m.refresh()
}

// createShowing reports whether the screen is still the workspace watchCreate
// went to for this discobox, opening: nobody has walked off it since.
func (m *Model) createShowing(id string) bool {
	return m.wsOpening && m.paneBox.ID == id
}

// promptSpent empties the composer. Clearing it is what makes the window
// usable twice in a row without reaching for a delete key, and resetting the
// history is what keeps undo from reaching behind a prompt already sent.
//
// Only while the composer still holds the prompt that was sent. It is
// read-only until the answer (submitting), but a draft can still land in it:
// Enter on an empty composer creates a discobox with no prompt, and the draft
// the session brings is not what was sent.
func (m *Model) promptSpent(req RunRequest) {
	if strings.TrimSpace(m.prompt.Value()) != strings.Join(req.Prompt, " ") {
		return
	}
	m.prompt.SetValue("")
	m.edits.reset()
	m.layout()
}

func (m *Model) created(msg createdMsg) tea.Cmd {
	m.endNarration()
	m.busy = ""
	// Whether the window went to this discobox when the server took it
	// (watchCreate), and is still there.
	msg.create.answered = true
	shown := msg.create.shown
	stillShown := shown && m.createShowing(msg.sandbox.ID)
	// An accepted create gave the composer back on promptSpentMsg, and by now
	// may be a later create's to hold; one turned down gives it back here.
	if !msg.accepted {
		m.setSubmitting(false)
	}
	if msg.err != nil {
		// The wait is over and there is nothing to wait for, so it goes: the
		// report belongs on a screen somebody can read it on. Only this
		// window's own wait is taken down; a dialog the user opened is theirs.
		if m.windowWaiting() {
			m.dialog = nil
		}
		if msg.accepted {
			// The server has the discobox, and the prompt is already gone from
			// the composer. Saying it could not be created would send somebody
			// to type it again and make a second one; it is on the list, as
			// far as it got. A window that is the run ends, and still hands
			// back the discobox it made, for the command to name (made).
			if m.oneRun && msg.sandbox.ID != "" {
				box := msg.sandbox
				m.attach = &box
			}
			// The workspace it went to on the way has nothing coming to it.
			if stillShown {
				m.closeWorkspace()
				m.layout()
			}
			return tea.Batch(m.refresh(), m.runFailed(fmt.Errorf("created the discobox, but could not finish setting it up: %w", msg.err)))
		}
		return m.runFailed(fmt.Errorf("cannot create the discobox: %w", msg.err))
	}
	if msg.req.Detach {
		// A warning the create reported is about this discobox, and stands
		// until a key or a click answers it: "created" on top of it would take
		// it down the moment the create it is about finished. Every other
		// message still replaces it, since some are said only once.
		if m.statusW && m.status != "" {
			return m.refresh()
		}
		return tea.Batch(m.refresh(), m.report(false, "created %s", msg.sandbox.ID))
	}
	if m.oneRun {
		// The window was opened to make this discobox and show it, so from
		// here it is the attach on it: leaving the workspace leaves the
		// window, and there is no list behind it to fall back to.
		box := msg.sandbox
		m.attach = &box
	}
	if shown && !stillShown {
		// The window went to it, and somebody has walked off it since — to
		// another box, back to the list. Taking the screen back from them now
		// is what they just said not to do; it is on the list, a press away.
		if m.statusW && m.status != "" {
			return m.refresh()
		}
		return tea.Batch(m.refresh(), m.report(false, "created %s", sandboxLabel(msg.sandbox)))
	}
	if m.oneShot() {
		// The window is this run, so its wait screen carries on until the
		// attach can take over: a pool coming up, an image arriving, a
		// container starting report here, and it takes itself down when the
		// attach does.
		m.dialog = m.waitDialog("Starting "+sandboxLabel(msg.sandbox), "creating the discobox")
	}
	// Anywhere else the window is on the discobox's workspace already, or
	// goes to it now, and the same wait is narrated in its frame
	// (viewOpening) with the tree beside it.
	return tea.Batch(m.refresh(), m.openFromList(InteractAttach, msg.sandbox))
}

// runFailed is how a run ends short of a workspace: a create, or a question on
// the way to one, that failed. The launcher reports it on the status line under
// the list it was started from. A window that is one command's own has no list
// behind it — the list is a screen only the box menu's "all discoboxes" asks
// for (showAllBoxes) — so it ends with the failure, the way an attach that
// never came up ends it, and the command reports it on the terminal.
func (m *Model) runFailed(err error) tea.Cmd {
	if m.oneShot() {
		return m.exit(err)
	}
	// The command's full instructions lose the remedy when the status row
	// cuts out the middle. Here a pool is chosen in the run options.
	switch {
	case errors.Is(err, sandboxcreate.ErrNoPools):
		return m.report(true, "no pools. A project admin can add one in Pools (%s)", PoolsKeyName)
	case errors.Is(err, sandboxcreate.ErrNoDefaultPool):
		return m.report(true, "no default pool. Press Ctrl-O, move down to Pool and choose one")
	case errors.Is(err, sandboxcreate.ErrPoolsUnknown):
		return m.report(true, "no default pool. A project admin can add or set one in Pools (%s)", PoolsKeyName)
	}
	return m.report(true, "%v", err)
}

// ---------------------------------------------------------------------------
// layout and view

// inner is the width the window has to lay out in: everything sits inside the
// box, so the two border columns and the one cell of breathing room on each
// side of them come off the top before anything is measured.
func (m *Model) inner() int {
	return max(m.width-boxChrome, 1)
}

// bodyWidth is what a full-window list gets: everything inside the box, less
// the mark when there is width to spare for one beside it. The mark gives its
// columns back on a terminal narrow enough that the rows need them more.
func (m *Model) bodyWidth() int {
	if m.showLogo() {
		return m.inner() - m.logo.column()
	}
	return m.inner()
}

// boxPad is the breathing room between the border and the content. Content
// butted straight against a border reads as spilling out of it.
const boxPad = 1

// boxChrome is what the border costs a row: the two edges and the padding.
const boxChrome = 2 + 2*boxPad

// bodyLeft and headerTop are where a screen's content begins inside the box:
// past the border and its padding, and under the top edge. They are what the
// hit map's origins are pushed by, so a control is marked where it is drawn.
const (
	bodyLeft  = 1 + boxPad
	headerTop = 1
)

// logoColumn is how far the mark pushes the body to the right, or nothing when
// there is no room for one.
func (m *Model) logoColumn() int {
	if !m.showLogo() {
		return 0
	}
	return m.logo.column()
}

// windowChrome is what the window costs in rows before any sandbox is in it.
// See layout, which is the only place it is used and where it is counted out.
const windowChrome = 12

// promptMaxRows is how far the composer grows before it scrolls instead. Three
// rows is enough to see the sentence you are still writing, and little enough
// that the list is still a list underneath it — a field that grew with the
// text would take the window over for a prompt you are only halfway through.
const promptMaxRows = 3

func (m *Model) layout() {
	m.syncWidth()
	if m.width <= 0 || m.height <= 0 {
		return
	}
	// The harnesses screen is a window of its own, and is measured whether or not
	// it is up: it is opened by a key that can be pressed on any frame, and a
	// list sized on the frame after that would open with no rows in it.
	m.harnesses.width, m.harnesses.height = m.bodyWidth(), max(m.pageHeight()-harnessesChrome, 0)
	m.harnesses.clamp()
	// The lower table takes what its rows need, up to a third of the screen:
	// what is waiting is usually a line or two, and a fixed split would spend
	// half the screen on "nothing is waiting".
	secretsRoom := max(m.pageHeight()-secretsChrome, 0)
	waiting := min(len(m.requestRows.all), max(secretsRoom/3, 1))
	if waiting == 0 {
		waiting = 1 // the empty state is a row too
	}
	m.requestRows.width, m.requestRows.height = m.bodyWidth(), waiting
	m.requestRows.clamp()
	// The secrets take only the rows they have, up to what is left. Sized to
	// the room instead, a short list would pad itself to the foot of the window
	// and push the requests down with it — two tables read together, with a
	// screen of nothing in between.
	secretsLeft := max(secretsRoom-waiting-requestsChrome, 1)
	m.secrets.width, m.secrets.height = m.bodyWidth(), min(max(len(m.secrets.all), 1), secretsLeft)
	m.secrets.clamp()
	// The Pools page is measured the way the harnesses page is, for the same
	// reason.
	m.poolRows.width, m.poolRows.height = m.bodyWidth(), max(m.pageHeight()-poolsChrome, 0)
	m.poolRows.clamp()
	// The workspace takes the whole window: a terminal wants every row it can
	// get, and the list underneath is not what you are looking at. Every pane
	// is sized for the box it is drawn in, the hidden tabs included — flipping
	// to one must show a screen drawn at the size it is shown at.
	if m.workspaceShown() {
		for _, p := range m.allPanes() {
			p.term.SetSize(m.paneCells(m.paneWidthOf(p)))
		}
		return
	}
	// The composer grows with what is typed, one row at a time, the way
	// Claude Code's does — and the list gives up a row for each one it takes.
	// The width comes first: how tall the text is depends on where it wraps.
	// The new discobox card holds it at a dialog's width.
	if m.newOpen {
		m.prompt.SetWidth(max(newCardInner(m.width)-2, 10))
	} else {
		m.prompt.SetWidth(max(m.inner()-2, 10))
	}
	promptH := m.prompt.Height()
	// What the window costs before a single sandbox is drawn: the box's two
	// edges, the header and the blank under it, the list title and the blank
	// below the rows, the composer's label, its own two rules, the mode line,
	// and the message and keys rows under it. The floor is no rows at all rather than one: on a
	// terminal this short the composer is the whole point.
	room := max(m.height-promptH-windowChrome, 0)

	// The window fills the terminal, so the list takes every row the composer
	// and the chrome leave it and pads the rest. A list shorter than its pane
	// is a pane with space at the bottom, which is what a full-screen window
	// looks like — not a reason to shrink the frame.
	m.list.width, m.list.height = m.bodyWidth(), room
	m.list.inTree = false
	m.list.clamp()
}

// View draws the window.
func (m *Model) View() tea.View {
	view := m.view()
	if m.palette != nil {
		view.Content = m.viewPalette(view.Content)
		view.Cursor = nil
	}
	// The attributes that are the terminal's rather than the frame's are
	// stamped here, at the one place every frame leaves by, rather than by each
	// builder that makes one: every frame owns the whole terminal, reports the
	// mouse, and names the window.
	//
	// Stamped once because the alternative was tried and drifted: builders set
	// AltScreen and nothing else, so every modal — the dialogs, the options
	// panel — asked the terminal for MouseModeNone, the zero
	// value, and went unclickable while its own key handling carried on
	// working. A builder cannot forget what it does not set.
	//
	// All-motion because a control the pointer rests on is drawn live before
	// it is pressed, and a pointer that has not moved reports nothing; a bare
	// move is answered here and forwarded to a sandbox only when that sandbox
	// asked for motion (Model.hover).
	view.AltScreen = true
	view.MouseMode = tea.MouseModeAllMotion
	view.WindowTitle = m.windowTitle()
	// Measured the way the renderer will measure it, here for the same
	// reason: every pane, title and label a box wrote leaves by this one
	// place, and none of their builders has to know. See widthMethod.
	view.Content = forWidthMethod(view.Content, m.widthMethod)
	return view
}

func (m *Model) view() tea.View {
	// Every frame starts with an empty hit map and fills it as it draws. A
	// control that forgets to mark itself is one the mouse cannot reach. The
	// pointer's resting place goes in with it, so a renderer can ask whether
	// what it is drawing is under it in the same coordinates, and at the same
	// moment, as the mark it makes for it.
	m.zones.reset()
	m.zones.setHover(m.hoverX, m.hoverY)
	if m.quit {
		return tea.NewView("")
	}
	if !m.ready {
		return tea.NewView("Loading…")
	}

	// A modal is drawn in place of the window rather than over it, and closing
	// it puts the window back. It carries its own border, so it needs none of
	// the frame below.
	if m.dialog != nil {
		return tea.NewView(m.withSides(m.place(func() string { return m.dialog.view(m.st, &m.zones, m.width, m.height) })))
	}
	if m.optionsOpen {
		return tea.NewView(m.withSides(m.place(func() string { return m.opts.view(m.st, &m.zones, m.width, m.height, m.prompt.Value()) })))
	}

	// The new discobox card stands in place of the window the way a dialog
	// does; a dialog it opens (the create card) stands in place of it.
	if m.newOpen {
		return tea.NewView(m.withSides(m.place(m.viewNewCard)))
	}
	// The header names the session; what is under it is a different kind of
	// thing, and butted together they read as one block.
	// A page beside the tree is drawn a row down (below), so what it marks
	// is too.
	if m.treeShown() && !m.workspaceShown() {
		m.zones.push(0, 1)
		defer m.zones.pop()
	}
	var content string
	switch {
	case m.workspaceShown():
		// A pane wears the border itself. Everything else — the header, what
		// the sandbox is called, the keys — sits outside it, the way a caption
		// sits outside the thing it captions.
		content = m.viewPaneWindow()
		if m.treeShown() || m.filesShown() {
			// The tree and the files panel go on after the chrome is
			// painted, so the window's own selection keeps the coordinates it
			// measured in.
			view := tea.NewView(m.withSides(m.paintChrome(content)))
			if cursor := m.paneCursor(); cursor != nil && !m.listFront && !m.filesHasKeys() {
				cursor.X += m.treeCost()
				view.Cursor = cursor
			}
			return view
		}
	case m.harnessesOpen:
		// The harnesses screen is the window while it is up, drawn in the same box
		// with the same header: it is another list of things you act on, not a
		// panel over the launcher.
		content = m.viewHarnesses()
	case m.secretsOpen:
		content = m.viewSecrets()
	case m.poolsOpen:
		content = m.viewPools()
	default:
		// The header spans the window; under it the mark stands beside the
		// list, and the composer spans both again. Each block is drawn with
		// the origin it is being placed at pushed, so what it marks lands
		// where it is drawn. See zones.go.
		m.zones.push(bodyLeft, headerTop)
		rows := []string{m.viewHeader(m.inner()), ""}
		m.zones.pop()

		m.zones.push(bodyLeft+m.logoColumn(), headerTop+2)
		body := m.list.view(m.st, &m.zones, m.focus == focusList)
		m.zones.pop()
		if m.showLogo() {
			// The mark is centered against whatever the list came out at, so
			// it follows the window rather than the window working around it.
			body = lipgloss.JoinHorizontal(lipgloss.Top, m.logo.view(lipgloss.Height(body)), body)
		}
		rows = append(rows, strings.Split(body, "\n")...)

		m.zones.push(bodyLeft, headerTop+2+len(strings.Split(body, "\n")))
		rows = append(rows, strings.Split(m.viewPrompt(), "\n")...)
		m.zones.pop()

		content = m.box(rows)
	}
	if m.treeShown() {
		return tea.NewView(m.withSides(m.paintChrome(content)))
	}
	view := tea.NewView(m.paintChrome(content))
	// The cursor belongs to whatever is drawing one. A pane places it where the
	// sandbox put it; everywhere else the composer's own virtual cursor does
	// the job and there is nothing to place.
	if cursor := m.paneCursor(); cursor != nil {
		view.Cursor = cursor
	}
	return view
}

// withSides puts the workspace tree left of a frame drawn for the window
// between them, and the files panel right of it, when they are up. See
// tree.go and files.go.
func (m *Model) withSides(frame string) string {
	if m.filesShown() {
		// The frame is padded to its width first: a frame that comes up
		// short of it would pull the panel in off the right edge, where its
		// hit zones are not.
		lines := strings.Split(frame, "\n")
		for i, line := range lines {
			lines[i] = padANSI(line, m.width)
		}
		frame = lipgloss.JoinHorizontal(lipgloss.Top, strings.Join(lines, "\n"), m.viewFiles())
	}
	if !m.treeShown() {
		return frame
	}
	return lipgloss.JoinHorizontal(lipgloss.Top, m.viewTree(), frame)
}

// box draws the window's border around content already laid out at inner()
// cells wide.
//
// It is drawn by hand rather than with a bordered style because such a style
// re-wraps any line as wide as the box — and a terminal grid that gets
// re-wrapped shifts every row below the wrap, desyncing the hardware cursor
// from the screen the sandbox believes it is drawing on. Every row is fitted to
// the cell here instead, so the frame is fixed and the cursor offsets in
// paneCursor are exact.
func (m *Model) box(rows []string) string {
	inner := m.inner()
	pad := strings.Repeat(" ", boxPad)
	// Beside the tree, a page whose keys the list has taken is framed as an
	// unfocused pane is.
	frame := m.st.frame
	if m.listHasKeys() {
		frame = m.st.rule
	}
	side := frame.Render("│")
	edge := inner + 2*boxPad

	out := make([]string, 0, len(rows)+2)
	// The expanded workspace tree is this screen, and wears the controls that
	// put it back. See tree.go.
	controls := ""
	if m.treeExpanded {
		controls = m.treeControls(frame, edge+2, 0)
	}
	out = append(out, titledEdge(m.st, frame, "", controls, edge))
	for _, row := range rows {
		out = append(out, side+pad+padANSI(row, inner)+pad+side)
	}
	out = append(out, frame.Render("╰"+strings.Repeat("─", edge)+"╯"))
	return strings.Join(out, "\n")
}

// titledEdge draws a box's top edge with a title laid into it, and the box's
// already-rendered controls — a column's `[+][x]`, a tool window's `[-][x]`, or
// nothing — laid into its right end.
//
// It goes on the border rather than above it because the border is a line the
// eye already follows, so a word set into it costs no row at all — and because
// it is a line with nothing else on it, which is the one place a title can be
// centered without being squeezed out by whatever is beside it.
//
// The brackets are what make it read as set into the line rather than as a gap
// in it: bare text with space either side leaves the border looking broken where
// the title sits. A title with no room for rule on both sides is dropped.
func titledEdge(st *styles, edge lipgloss.Style, title, control string, width int) string {
	// The controls keep a cell of rule between them and the corner, the way the
	// title keeps rule on both sides, and the title is centered in what they
	// leave rather than in the whole edge — a title that slid under them as the
	// box narrowed would read as one label. What they cost is measured rather
	// than assumed: there may be one of them or two.
	tail := edge.Render("╮")
	if control != "" {
		tail = control + edge.Render("─╮")
		width = max(width-lipgloss.Width(control)-1, 0)
	}
	rule := strings.Repeat("─", width)
	if title = strings.TrimSpace(title); title == "" {
		return edge.Render("╭"+rule) + tail
	}
	label := edge.Render("[") + st.headerBar.Render(" "+title+" ") + edge.Render("]")
	labelW := lipgloss.Width(label)
	if labelW > width-4 {
		return edge.Render("╭"+rule) + tail
	}
	left := (width - labelW) / 2
	return edge.Render("╭"+strings.Repeat("─", left)) + label +
		edge.Render(strings.Repeat("─", width-left-labelW)) + tail
}

// center puts a modal surface in the middle of the terminal. A dialog is the
// only thing on screen while it is up, so the window it is drawn over is empty
// space, and hanging it off the top-left corner leaves all of that space on two
// sides of it.
func (m *Model) center(content string) string {
	if m.width <= 0 || m.height <= 0 {
		return content
	}
	return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, content)
}

// place draws a modal surface in the middle of the window.
//
// It draws it twice: once to measure, and once at the origin that measurement
// gives it. A card is centered on whatever it comes out at, so where it lands
// is not known until it has been drawn — and a renderer that shades the row
// the pointer is on has to know before it draws, which no amount of moving the
// marks afterwards can give it. The first pass's marks are dropped; the
// second's are the frame's. Styling costs no cells, so the two passes are the
// same size whatever the pointer is doing.
func (m *Model) place(render func() string) string {
	marked := m.zones.count()
	content := render()
	if m.width <= 0 || m.height <= 0 {
		return m.paintChrome(content)
	}
	m.zones.drop(marked)
	m.zones.push(centerOffset(m.width, lipgloss.Width(content)), centerOffset(m.height, lipgloss.Height(content)))
	content = render()
	m.zones.pop()
	return m.paintChrome(m.center(content))
}

// centerOffset is where lipgloss.Place puts a block of this size: the leading
// half of the gap, rounded the way Place rounds it, so a hit map and a frame
// cannot disagree by a cell on an odd one.
func centerOffset(outer, inner int) int {
	gap := outer - inner
	if gap <= 0 {
		return 0
	}
	return gap - int(math.Round(float64(gap)/2))
}

// showLogo reports whether there is width to spare for the mark. Below the
// threshold the list takes the whole row: decoration is the first thing a
// narrow terminal should lose.
func (m *Model) showLogo() bool {
	// Beside the tree the mark is the tree's, under the boxes. See viewTree.
	return m.logo.height() > 0 && m.inner() >= minWidthForLogo && !m.treeShown()
}

func (m *Model) viewHeader(width int) string {
	left := m.viewHeaderLeft()
	hints := m.headerHints()
	// The keys sit hard against the far end, which is where spread pins them,
	// so where they will land is known before they are drawn. A row with no
	// room even for what fitHeaderHints keeps drops them whole — spread would
	// too — and an offer that is not on screen is not marked.
	hints, sep := fitHeaderHints(hints, width-lipgloss.Width(left)-1)
	keys := hintsWidth(hints, sep)
	if width-lipgloss.Width(left)-keys < 1 {
		return spread(left, "", width)
	}
	return spread(left, viewHints(m.st, &m.zones, hints, width-keys, sep), width)
}

// fitHeaderHints is the header's offers cut to room, and the separator they
// are drawn with: the narrow one first, then whole offers from the end of the
// row back, never the first or the last. Those are help and the way out, and
// help names the keys the cut offers would have.
func fitHeaderHints(hints []hint, room int) ([]hint, string) {
	if hintsWidth(hints, headerSep) <= room {
		return hints, headerSep
	}
	for len(hints) > 2 && hintsWidth(hints, headerSepNarrow) > room {
		last := len(hints) - 1
		hints = append(slices.Clone(hints[:last-1]), hints[last])
	}
	return hints, headerSepNarrow
}

// viewHeaderLeft is where you are: the project when it is not the usual one,
// and what the list is narrowed to — the server, the folder and the tag, widest
// scope first, which is the order the eye reads them in.
//
// Over every screen that shares this header. The harnesses, secrets and
// pools screens are one server's, and this is where they say which (ADR 0131 §2): the server
// the list is narrowed to, or the primary while it shows every server.
func (m *Model) viewHeaderLeft() string {
	out := m.viewHeaderBrand()
	// Beside the tree the list's filter is the tree's; a config page's
	// server picker stays here.
	if m.treeShown() && !m.onConfigScreen() {
		return out
	}
	// The filter opens when it is clicked. It is measured before it is shaded
	// because styling costs no cells: the width the mark takes is the width
	// either way, so the mark and the shading come off one walk.
	field := m.viewFilter(false)
	if field == "" {
		return out
	}
	x, width := lipgloss.Width(out), lipgloss.Width(field)
	m.zones.mark(hit{kind: hitFilter}, x, 0, width, 1)
	if m.zones.hovering(x, 0, width, 1) {
		field = m.viewFilter(true)
	}
	return out + field
}

// viewHeaderBrand is the program's own name, and the project it is pointed at
// when that is not the one you are almost always in — a header that says
// "default" every time teaches you to skip it.
//
// It is a piece of its own rather than the head of viewHeaderLeft because the
// workspace's banner gives it up separately from the folder beside it when the
// row runs out of room (viewPaneHeader).
func (m *Model) viewHeaderBrand() string {
	brand := m.st.headerLabel.Render("discobox  ")
	if m.session.Project != "" && m.session.Project != m.session.DefaultProject {
		brand += m.st.headerBar.Render(m.session.Project) + m.st.headerLabel.Render("  ")
	}
	return brand
}

// headerSep sets the header's own offers further apart than the status line's:
// there are up to five of them against a whole row, where the status line
// is a list that has to fit.
const headerSep = "  ·  "

// headerSepNarrow is the separator on a row too short for headerSep: with it,
// every offer still fits an 80 column window.
const headerSepNarrow = " · "

// headerHints is the row's right end: the keys that work wherever you are.
//
// A pane owns the keyboard, so the ones the header offers everywhere else are
// not among them; the one that is, is the way out.
func (m *Model) headerHints() []hint {
	// A workspace under the expanded list or a page is not what this header
	// is over, so its keys are not the ones offered.
	if p := m.focusedPane(); p != nil && m.workspaceShown() {
		out := "detach"
		if m.hasScreen(p) && p.tool != "" {
			// The leader's way out of a screen is the same key; what it does
			// here is put this window away, not leave the workspace.
			out = "put away"
		}
		var hints []hint
		if out != "detach" || m.detaches() {
			hints = append(hints, pressing(m.detachHint()+" "+out, m.leader(), paneDetachAlt))
		}
		// Quit is only worth its half of the row where it differs from detach.
		// In a window that is one command's own the two do the same thing —
		// the window goes, the discobox and everything in it carries on — and a
		// row offering both reads as a choice between them.
		if !m.oneShot() {
			hints = append(hints, pressing(m.leader()+" "+paneQuitKey+" quit", m.leader(), paneQuitKey))
		}
		return hints
	}
	// The harnesses screen is advertised here rather than on the status line
	// because it is reachable from every one of the window's own screens, and
	// the status line says what the screen you are on can do.
	//
	// The quit is whichever one works where you are: leader-q everywhere the
	// leader is armed, so it reads the same as the workspace's, and Ctrl-C in
	// the prompt, where Ctrl-A belongs to the composer. Ctrl-C still quits on
	// both; this is what the window offers, not all it accepts.
	quit := pressing(m.leader()+" "+paneQuitKey+" quit", m.leader(), paneQuitKey)
	if m.focus == focusPrompt {
		quit = pressing("Ctrl-C quit", "ctrl+c")
	}
	return []hint{
		keyed("F1", "f1", "help"),
		keyed(HarnessesKeyName, harnessesKey, "harnesses"),
		keyed(SecretsKeyName, secretsKey, "secrets"),
		keyed(PoolsKeyName, poolsKey, "pools"),
		quit,
	}
}

// windowTitle is what the terminal running this window should call itself.
//
// The primary terminal's title goes here as well as into the header: the header
// says what is in the window, and the terminal's own title bar is how you find
// the window among the others you have open — a tab reading "go test ./..." is
// worth more than one reading the name of the program that launched it.
//
// It is the primary rather than whatever has focus because the title bar is
// read from outside the window, where the point is which discobox this is and
// what its agent is doing. A shell tab opened to look something up, or a report
// on the screen for as long as it takes to read, is a thing you are doing
// inside this window and already looking at; renaming the window after it would
// churn the tab you find it by.
//
// What the box is called here is primaryTitle, as on the primary's tab
// (paneName): its name — the name it was given, else the terminal's title,
// else its configured name, else its ID (ADR 26-11-19-075) — followed by the
// msg its program reports while it has one (sandboxmeta.Title). The name is read off
// the listing, so a rename reaches the title bar without waiting on the
// program to retitle itself.
//
// With no primary it is empty, which leaves the title as whatever started this
// window set it: a launcher with nothing running in it has nothing to say that
// the terminal's own title does not already.
//
// On a terminal that does not know OSC 7501 the box's status leads the title
// as its one glyph (statusTitlePrefix): the program in the box was told the
// protocol is there, and a program told that may stop putting its activity in
// its title, so the title alone would say less than the program meant to.
func (m *Model) windowTitle() string {
	p := m.primary()
	if p == nil {
		return ""
	}
	return m.statusTitlePrefix() + m.primaryTitle()
}

// viewPrompt draws the composer the way Claude Code draws its own: a rule
// above and below the text, a chevron in front of it, and one dim line under
// the rule for the mode you are in. The rule brightens when the prompt has
// focus, which is the only thing that has to be visible from across the room.
func (m *Model) viewPrompt() string {
	// What the field does sits against the field; the keys are keys, and
	// belong on the status line with everything else transient.
	composer := m.viewComposer(m.inner())
	m.zones.push(0, lipgloss.Height(composer))
	status := m.viewStatus()
	m.zones.pop()
	return composer + "\n" + status
}

// viewComposer is the field and everything that describes it, at the given
// width: the label above, a rule either side of the text, and the chip strip
// saying what Enter will do.
func (m *Model) viewComposer(width int) string {
	// A composer that is not taking input — focus elsewhere, or a prompt
	// being sent — draws its rules and chips muted.
	live := m.focus == focusPrompt && !m.submitting
	ruleStyle := m.st.ruleOn
	if !live {
		ruleStyle = m.st.rule
	}
	// The composer's own rules stop short of its edges on both sides: run into
	// the border and they read as the box broken in half rather than as a
	// separator inside it.
	rule := "  " + ruleStyle.Render(strings.Repeat("─", max(width-4, 1)))
	chips := m.opts.chips(m.st)
	if !live {
		chips = m.opts.mutedChips(m.st)
	}
	mode := padANSI("  "+chips, width)

	// The field is two rows down, under its label and its rule, and it is as
	// tall as the text has made it. A press in it is the caret moving and a
	// drag is a selection, both handed to the textarea in its own coordinates
	// — which is why the whole field is marked rather than its rows.
	m.zones.mark(hit{kind: hitPrompt}, 0, 2, width, m.prompt.Height())
	// The strip under it names the run options, so it is the way into them.
	m.zones.mark(hit{kind: hitChips}, 2, 3+m.prompt.Height(), lipgloss.Width(chips), 1)

	return lipgloss.JoinVertical(lipgloss.Left,
		m.viewLabel(width), padANSI(rule, width), m.prompt.View(), padANSI(rule, width), mode)
}

// viewLabel is the line above the composer, and says what pressing Enter in it
// does. It does not change with focus: it is a label on the field, not a hint
// about the moment.
func (m *Model) viewLabel(width int) string {
	label := "Enter runs the prompt in a new discobox, or just creates one when it is empty"
	if width < lipgloss.Width(label)+4 {
		// Too narrow to say it all; the field speaks for itself at this size.
		label = "Enter runs the prompt in a new discobox"
	}
	if m.focus != focusPrompt {
		return padANSI("  "+m.st.dimText.Render(label), width)
	}
	return padANSI("  "+m.st.chip.Render(label), width)
}

// viewStatus is the foot of a screen, two rows: what just happened, and under
// it the keys. The message row is kept whether or not there is anything on
// it, so a message coming and going moves nothing else on the screen.
//
// The keys row's right end is what is true rather than what was said — which
// discobox the cursor is on, and how many are selected. It is pinned there
// (`spreadPin`): the keys are a list with a tail worth losing and F1 spells all
// of them out anyway, while the identity is the one thing on the row that is
// written down nowhere else.
func (m *Model) viewStatus() string {
	message := padANSI("  "+m.statusMessage(max(m.inner()-2, 1)), m.inner())
	var fields []string
	if id := m.statusIdentity(); id != "" {
		fields = append(fields, id)
	}
	if n := m.list.selectionCount(); n > 0 {
		fields = append(fields, m.st.statusWA.Render(plural(n, "selected", "selected")))
	}
	// The identity opens with the line's usual two spaces, so the room the
	// keys are fitted into stops short of it: a key line that fills its room
	// exactly still leaves a gap before the id, and an offer that would close
	// that gap is dropped like any other that does not fit.
	right := ""
	if len(fields) > 0 {
		right = "  " + strings.Join(fields, "   ") + "  "
	}
	// The two spaces the line opens with, one row under the message, are the
	// origin its offers are marked against.
	m.zones.push(2, 1)
	keys := m.statusKeys(max(m.inner()-lipgloss.Width(right)-2, 1))
	m.zones.pop()
	return message + "\n" + spreadPin("  "+keys, right, m.inner())
}

// statusIdentity is the discobox under the cursor, named the two ways the row
// itself cannot name it — its id, and the name it is configured with — and
// followed by its description when it has one.
//
// Neither is on the row. The name a row shows is the display name, which is
// the primary terminal's window title as soon as the harness has set one — so
// the configured name, the handle the box was created with and a `discobox`
// command still takes, is exactly the thing that goes missing while a box is
// working. The id
// is nowhere on this screen at all; the workspace banner carries it, and
// getting to it meant attaching.
//
// The id leads and the name follows it, the same order and the same colors as
// the workspace banner (`paneHeaderFields`): muted for the id, which is there
// to be looked up rather than read, and the plain text for the name. A box
// that was never named has no second half — the server names it by its id, so
// the id has already said it.
//
// Only while the list has focus, because only then is there a cursor drawn on
// a row: naming a discobox nothing on screen is pointing at would be an answer
// to a question nobody asked.
func (m *Model) statusIdentity() string {
	if m.harnessesOpen || m.poolsOpen || m.focus != focusList {
		return ""
	}
	box := m.list.current()
	if box == nil {
		return ""
	}
	out := m.st.dimText.Render(box.ID)
	if box.ConfigName != "" {
		out += "  " + m.st.name.Render(box.ConfigName)
	}
	// Nothing on the row says it, and it is what stops an archive.
	if box.Protected {
		out += "  " + m.st.dimText.Render("protected")
	}
	// What the box is for, in the words of whoever described it — the one
	// thing about it no column has room for (ADR 0136).
	if box.Description != "" {
		out += "  " + m.st.dimText.Render(box.Description)
	}
	// The repair nobody typed. It is said here because a repair that worked
	// cleared the failure from the row, and this is all that is left of it
	// (ADR 26-10-12-711 §8).
	if note := box.Repaired.note(m.now()); note != "" {
		out += "  " + m.st.dimText.Render(note)
	}
	return out
}

// repairFailureWidth is how much of the failure a repair answered the
// identity says. It shares a row with the keys, and a failure is as long as
// whatever failed made it: enough to recognize it by, and `discobox ls -o json`
// has the rest.
const repairFailureWidth = 40

// note is the automatic repair in a clause, or "" when there was none.
func (r AutomaticRepair) note(now time.Time) string {
	if r.At.IsZero() {
		return ""
	}
	note := "repaired automatically"
	if r.Failed {
		note = "automatic repair failed"
	}
	if when := ago(r.At, now); when != "" {
		note += " " + when
	}
	if r.Failure != "" {
		note += "; it had failed with: " + truncate(r.Failure, repairFailureWidth)
	}
	return note
}

// statusMessage is what the message row of any screen says, in the room it
// has: what just happened, or what is under way, or nothing.
//
// Every screen draws it, the workspace included. A command that failed there —
// a command that could not start, a key that could not do what it was pressed
// for — has nowhere else to say so, and a report the screen it was made on
// cannot show is a key that looks like it did nothing at all.
//
// It has a row of its own rather than taking the keys' row while it is up, so
// an error that stays until something is done does not also hide what there
// is to do. A message has nothing to drop, so one too long for the row is cut
// out of the middle (`truncateMiddle`), keeping what failed and why: cut from
// the end it would lose the cause, which is where an error keeps it.
func (m *Model) statusMessage(room int) string {
	switch {
	case m.statusE:
		return m.st.statusER.Render(truncateMiddle("✗ "+m.status, room))
	case m.statusW && m.status != "":
		return m.st.statusWA.Render(truncateMiddle("! "+m.status, room))
	case m.status != "":
		return m.st.statusOK.Render(truncateMiddle(m.status, room))
	case m.busy != "":
		return m.st.statusWA.Render(truncateMiddle(m.busy, room))
	}
	return ""
}

// statusKeys is the keys row of any screen, in the room it has.
//
// The keys give up whole offers to fit, from the tail, where the least of them
// is (`fitFields`): half a key hint is not one.
//
// Each offer that survives is marked where it landed, because a hint that
// names a key is a button for that key: the press is handled as the key press
// itself, so the pointer and the keyboard cannot come to mean two different
// things. See ADR 0088 §5.
func (m *Model) statusKeys(room int) string {
	return viewHints(m.st, &m.zones, fitHints(m.hints(), hintSep, room), 0, hintSep)
}

// viewHints draws a row of key hints, marks the pressable ones where they
// land, and picks out whichever the pointer is resting on. x is where the row
// starts, in the coordinates the caller has pushed.
//
// Drawing and marking are the same walk because they are the same arithmetic:
// a hint highlighted somewhere other than where it is pressed would be a
// button that lies about itself.
func viewHints(st *styles, z *zones, hints []hint, x int, sep string) string {
	parts := make([]string, 0, len(hints))
	for _, h := range hints {
		width := lipgloss.Width(h.text)
		style := st.dimText
		if len(h.keys) > 0 {
			z.mark(keyHit(h.keys...), x, 0, width, 1)
			if z.hovering(x, 0, width, 1) {
				// A control the pointer is on says so before it is pressed.
				style = st.hover
			}
		}
		parts = append(parts, style.Render(h.text))
		x += width + lipgloss.Width(sep)
	}
	return strings.Join(parts, st.dimText.Render(sep))
}

// fitHints is a key line cut to the room it has, from the tail, where the
// least of it is: half a hint is not one. See fitFields.
func fitHints(hints []hint, sep string, room int) []hint {
	text := make([]string, 0, len(hints))
	for _, h := range hints {
		text = append(text, h.text)
	}
	return hints[:len(fitFields(text, sep, room))]
}

// hintsWidth is how wide that row comes out, for the callers that have to
// place it before they can draw it. Styling costs no cells, so the answer is
// the same either way.
func hintsWidth(hints []hint, sep string) int {
	width := 0
	for i, h := range hints {
		if i > 0 {
			width += lipgloss.Width(sep)
		}
		width += lipgloss.Width(h.text)
	}
	return width
}

// hintSep is what a key hint is separated from the next by, and so what a row
// of them is joined with.
const hintSep = " · "

// detachDescription is what the leader's d does, which depends on what the
// window is: the launcher goes back to its list, and a window that is one
// command's own — `discobox run`, `discobox attach` — has no list behind it and
// goes. Neither stops anything: what follows this in the key list is "leaving
// every session running", which is true of both.
func (m *Model) detachDescription() string {
	if m.oneShot() {
		return "detach, which closes this window"
	}
	return "detach from the whole workspace"
}

// hint is one offer on a key line: what it says, and the keys that pressing it
// stands for. The two travel together rather than being formatted into a line
// and parsed back out of it, because the renderer is what knows where each
// offer landed and the mouse needs both halves. Empty keys is an offer that
// names no one key — a pair of arrows, a statement about the screen — and is
// text and nothing more.
type hint struct {
	text string
	keys []string
}

// keyed is the common shape: the key as it is spelled to the reader, the
// keystroke that is, and what it does.
func keyed(spelling, press, label string) hint {
	return hint{text: spelling + " " + label, keys: []string{press}}
}

// says is an offer with no key behind it.
func says(text string) hint { return hint{text: text} }

// pressing is an offer whose text is written out in full — a chord, or a key
// named in the middle of a sentence — with the keystrokes it stands for.
func pressing(text string, keys ...string) hint { return hint{text: text, keys: keys} }

func (m *Model) hints() []hint {
	// Only while the screen is the one on screen. A pane drawn over it takes
	// the keys (updateKey), so offering the list's own keys under one would be
	// offering keys that no longer do what they say. The list beside a page takes them the same way, so the
	// keys offered are the list's (updateKey, listHasKeys).
	if !m.inPanes() && !m.listHasKeys() {
		if m.harnessesOpen {
			return m.harnessHints()
		}
		if m.secretsOpen {
			return m.secretHints()
		}
		if m.poolsOpen {
			return m.poolHints()
		}
	}
	if m.audit != nil && m.inPanes() {
		return m.auditHints()
	}
	if m.filesHasKeys() {
		return m.filesHints()
	}
	switch m.focus {
	case focusPane:
		return m.paneHints()
	case focusFilter:
		return []hint{
			pressing("Enter changes the filter", "enter"),
			pressing("↓ boxes", "down"),
			pressing("Tab or Esc prompt", "esc"),
		}
	case focusList:
		if m.list.visual {
			lo, hi := m.list.visualRange()
			return []hint{
				says(fmt.Sprintf("VISUAL  %s", plural(hi-lo+1, "box", "boxes"))),
				says("↑/↓ extend"),
				pressing("Space selects", " "),
				says("a letter acts on the range"),
				pressing("V or Esc cancel", "V"),
			}
		}
		out := []hint{keyed(":", ":", "find box or command")}
		if m.list.nameFull > m.list.nameWidth {
			// Only worth saying on a row that has more name than column.
			out = append(out, says("←→ read the rest of the name"))
		}
		// The line is cut from the tail, so order is priority, and a box
		// waiting on a person is the most pressing thing it can point at: the
		// answer on this row first, then the way to the next row waiting, then
		// everything else this row can do.
		acts := m.actions(m.list.targets())
		for _, a := range acts {
			if a.key == credentialsKey && a.enabled {
				out = append(out, keyed(a.key, a.key, a.label))
			}
		}
		if m.list.pendingElsewhere() {
			out = append(out, keyed(nextRequestKey, nextRequestKey, "next request"))
		}
		// Only the actions the sandboxes under the cursor can actually take:
		// a key list that offers purge on a running sandbox is a key list you
		// stop reading.
		for _, a := range acts {
			if a.enabled && a.key != credentialsKey {
				out = append(out, keyed(a.key, a.key, a.label))
			}
		}
		out = append(out, keyed("Space", " ", "select"), keyed("V", "V", "range"))
		if m.list.showArchived {
			out = append(out, keyed("A", "A", "hide archived"))
		} else if m.list.archivedCount() > 0 {
			out = append(out, keyed("A", "A", "show archived"))
		}
		return append(out, pressing("↑ or Tab filter", "tab"), pressing("Esc prompt", "esc"))
	default:
		// ↑ is only a way out of an empty prompt; with text in it, it walks
		// the text and Tab is the way to the list.
		out := pressing("Tab or ↑ discoboxes", "tab")
		if m.prompt.Value() != "" {
			out = pressing("Tab discoboxes", "tab")
		}
		return []hint{
			out,
			keyed("Shift-Tab", "shift+tab", "harness"),
			keyed("Ctrl-O", "ctrl+o", "options"),
			keyed("Alt-E", "alt+e", "editor"),
			says("Shift/Ctrl-Enter newline"),
			keyed("Ctrl-D", "ctrl+d", "quit"),
		}
	}
}

// paneHints is the workspace's key line: what the screen you are looking at
// can do, and the way out of it.
//
// Its offers are mostly the leader's, so they carry two keystrokes rather than
// one — a click on `ctrl+a s` arms the leader and then presses s, which is
// exactly what the two presses would have done.
func (m *Model) paneHints() []hint {
	p := m.focusedPane()
	if p == nil {
		return nil
	}
	leader := m.leader()
	if p.issue != nil {
		// The issue's own keys, then the way back to the panes beside it.
		hints := issueHints(p.issue)
		if !p.issue.composing {
			hints = append(hints, says(leader+" ←/→ pane"))
			if m.detaches() {
				hints = append(hints, pressing(leader+" "+paneDetachAlt+" detach", leader, paneDetachAlt))
			}
		}
		return hints
	}
	if p.exited {
		// Use the same completed-session status as the banner.
		done := p.status
		if done == "" {
			done = "finished"
		}
		out := []hint{says(done)}
		if p.term.ScrollbackLen() > 0 {
			out = append(out, says("↑↓ pgup/pgdn scroll"))
		}
		out = append(out, keyed("q", "q", "closes"))
		if !m.hasScreen(p) {
			out = append(out, says("←/→ pane"))
		}
		return out
	}
	if m.hasScreen(p) && p.tool != "" {
		return m.toolHints(p)
	}
	// A workspace terminal is the discobox's own and you detach from the
	// whole workspace. Beside the tree there is no list to detach to: the
	// workspace is left by switching boxes, and the window by quitting.
	leave := []hint{pressing(m.detachHint()+" detach", leader, paneDetachAlt)}
	if !m.detaches() {
		leave = nil
	}
	// What can be done to the box itself — stop, rename, archive — is a
	// menu away, offered where the reader is looking.
	hints := append([]hint{pressing(leader+" "+boxMenuKey+" actions", leader, boxMenuKey), pressing(leader+" "+paletteKey+" palette", leader, paletteKey)}, leave...)
	// A screen over the workspace — a tool — has the leader's
	// menu key for itself (underScreen), so the menu is not offered there.
	if m.hasScreen(p) {
		hints = append([]hint{says("every key goes to the box")}, leave...)
	}
	if p.service != "" {
		// A service reads no input, so the line does not open by promising
		// it every key. What it offers instead is what can be done to the
		// service from the pane you are looking at — the two verbs that
		// mean this service here rather than the discobox.
		hints = append(append([]hint{says("read-only")}, leave...),
			pressing(leader+" t stop", leader, "t"),
			pressing(leader+" T start", leader, "T"),
			// The one place the services menu is advertised. It is where
			// restart lives, and where the services with no tab are, and
			// a pane onto one is where you would think to look.
			pressing(leader+" "+paneServicesKey+paneServicesMenuKey+" services", leader, paneServicesKey, paneServicesMenuKey),
		)
	}
	if m.screenPane() != nil {
		return hints
	}
	// Restoring outranks everything below it, because it is the way out of a
	// state the screen is in right now — the same thing that keeps detach at
	// the front — while maximizing is only something on offer. So the one key
	// changes place depending on which of the two it currently is.
	//
	// Either way it is only there with two columns to choose between: more
	// terminals are more tabs in the one box.
	var zoom []hint
	switch {
	case p.tool != "" && !m.maximized:
		// A tool put away beside the shells is one key from its window again,
		// and that is what the zoom key means on its tab. See zoomPaneMsg.
		zoom = []hint{pressing(leader+" "+paneZoomKey+" maximize", leader, paneZoomKey)}
	case m.shells.len() > 0:
		zoom = []hint{pressing(leader+" "+paneZoomKey+" maximize", leader, paneZoomKey)}
		if m.maximized {
			hints = append(hints, pressing(leader+" "+paneZoomKey+" restore", leader, paneZoomKey))
			zoom = nil
		}
	}
	// Only the shell is offered here. Another terminal is the advanced one of
	// the two — a second harness session, next to a shell it sounds exactly
	// like — and a hints line that names both spends its scarcest row teaching
	// a distinction most people never need. It is in the help, under the key
	// that opens it.
	if p.service == "" {
		hints = append(hints, pressing(leader+" s shell", leader, "s"))
	}
	// Beside it, because they are the pair: one opens a session and the other
	// ends the one in front of you. Only on a pane that has one to end, so the
	// offer and the [x] on its border appear and go together.
	if _, ok := m.endablePane(p); ok {
		hints = append(hints, pressing(leader+" "+paneEndKey+" end", leader, paneEndKey))
	}
	// The tools sit here for the same reason the services menu sits on a
	// service's line: this is the only place they are advertised, and a picker
	// nothing points at is a picker nobody opens.
	hints = append(hints, pressing(leader+" "+toolsKey+" tools", leader, toolsKey))
	hints = append(hints, pressing(leader+" "+auditKey+" audit", leader, auditKey))
	// The issue and the pull request are offered where there is one to show:
	// an issue= or a pr= tag on a GitHub repository.
	if _, ok := m.currentBox().workNumber(false); ok {
		hints = append(hints, pressing(leader+" "+issueKey+" issue", leader, issueKey))
	}
	if _, ok := m.currentBox().workNumber(true); ok {
		hints = append(hints, pressing(leader+" "+pullKey+" PR", leader, pullKey))
	}
	if len(m.panes()) > 1 {
		hints = append(hints, says(leader+" ←/→ pane"))
		if len(m.numbered()) > 1 {
			hints = append(hints, says(leader+" 0-9 jump"))
		}
		// The services' own alphabet is only worth a row when there are
		// services to jump to; when there are none the chord is still how the
		// menu opens, which the service pane's own line already says.
		if len(m.services()) > 0 {
			hints = append(hints, says(leader+" "+paneServicesKey+"1-9 service"))
		}
	}
	hints = append(hints, zoom...)
	// The seize toggle only matters while something in the box has the mouse;
	// the rest of the time selection simply works.
	switch {
	case m.mouseSeized:
		hints = append(hints, pressing(m.paneMouseHint()+" mouse back", leader, paneMouseKey))
	case p.term.MouseMode() != termpane.MouseNone:
		hints = append(hints, pressing(m.paneMouseHint()+" take mouse", leader, paneMouseKey))
	}
	return hints
}

// readableDialog is a scrolling card the window put up to be read rather than
// answered: the help, a harness's configuration, an audit record and its bodies,
// the pool cards, and the provisioning card. Each can be longer than the
// terminal drawing it, so each is searched with / and taken whole with c.
//
// The copy is wired here rather than into textDialog because the clipboard is
// the window's, and it strips the color on the way out: the config card is
// rendered through styles, and what belongs on a clipboard is the text rather
// than a screenshot of it. The help is plain, so stripping it costs nothing.
func (m *Model) readableDialog(title, body string) *dialog {
	d := textDialog(title, body)
	d.copy = func(body string) tea.Cmd { return m.copyText(ansi.Strip(body), "copied") }
	return d
}

// helpDialog is the F1 card, wherever the key was pressed.
func (m *Model) helpDialog() *dialog { return m.readableDialog("Keys", m.helpText()) }

// helpText is the F1 card: a key reference, not a tour. Every screen's keys in
// a fixed order, one line each, with prose only where a key list cannot say it
// — what a glyph means, what a column counts. Why a key is the key it is
// belongs in DESIGN.md; someone who opened this is looking for the key.
func (m *Model) helpText() string {
	leader := m.leader()
	// Beside the tree there is no list to detach to, so the key is not on
	// offer (detaches).
	detach := []string{}
	if m.detaches() {
		detach = []string{
			"    " + leader + " " + paneDetachAlt + "       " + m.detachDescription() + ", leaving every",
			"                   session running",
		}
	}
	return strings.Join(slices.Concat([]string{
		"The window opens on the first discobox, or in the prompt when there",
		"are none. Tab cycles through the prompt, the discobox list, and the",
		"filter above it, and ↑ climbs them in the same order.",
		"",
		"  This help scrolls. / searches it, Enter keeps the matches, n and N",
		"  walk them, c copies the whole of it to the clipboard, and Esc",
		"  closes.",
		"",
		"───────────────────────────────────────────────────────────────",
		"Anywhere",
		"",
		"    F1             this help (? does the same on the lists)",
		"    Ctrl-L         repaint and re-read the list; inside a pane, the",
		"                   program in it is repainted too",
		"    Ctrl-C         quit, from every screen but a pane, where it goes",
		"                   to the program running there. " + leader + " " + paneQuitKey + " is the quit",
		"                   inside one",
		"",
		"  Everywhere but inside a pane, where every key goes to the program:",
		"",
		"    " + HarnessesKeyName + "             the harnesses",
		"    " + SecretsKeyName + "             the project's secrets",
		"    " + PoolsKeyName + "             the project's pools",
		"    Ctrl-O         run options",
		"",
		"───────────────────────────────────────────────────────────────",
		"The prompt",
		"",
		"    Enter          run the prompt in a new discobox. Empty, it just",
		"                   creates one and attaches to it. It first asks",
		"                   where to cut it from, and Enter there creates.",
		"                   Tab on that card shows its options: the harness,",
		"                   the server where there are several, and",
		"                   additional sources",
		"    Shift-Enter    newline. Ctrl-Enter, Alt-Enter and Ctrl-J too",
		"    Alt-E or F2    edit the prompt in $EDITOR",
		"    Tab            to the discobox list",
		"    Shift-Tab      switch the harness",
		"    Ctrl-D         quit, when the prompt is empty",
		"    /exit, /quit   quit, when that is all the prompt holds",
		"    ↑ ↓            move a line, wrapped rows included. On the first",
		"                   or last line, to the start or end of it",
		"",
		"  ↑ on an empty prompt goes to the discobox list, to the row the",
		"  cursor was last on. With text in the prompt it stays put, and Tab",
		"  is the way out. ↓ never leaves the prompt.",
		"",
		"  The field is an emacs-mode readline:",
		"",
		"    Ctrl-A / Ctrl-E    start / end of the line",
		"    Ctrl-B / Ctrl-F    back / forward a character (← → too)",
		"    Ctrl-← / Ctrl-→    back / forward a word (Alt-B and Alt-F too)",
		"    Ctrl-P / Ctrl-N    up / down a line",
		"    Alt-< / Alt->      start / end of the whole prompt",
		"    Ctrl-W             kill the word behind the cursor",
		"    Alt-D              kill the word ahead of it",
		"    Ctrl-K / Ctrl-U    kill to the end / start of the line",
		"    Ctrl-Y             yank the last kill back. A run of kills is",
		"                       one yank",
		"    Ctrl-_             undo. A run of typing is one change",
		"    Ctrl-T / Alt-T     transpose characters / words",
		"    Alt-U / Alt-L / Alt-C   upper / lower / capitalize the next word",
		"",
		"  The prompt is remembered: what is in it when the window closes is",
		"  there the next time one opens, wherever it is opened. Running it",
		"  or clearing it discards it.",
		"",
		"───────────────────────────────────────────────────────────────",
		"The discobox list",
		"",
		"    : or " + m.leader() + " k    find a box or command",
		"    In the palette: Tab composes a box or command, Enter chooses.",
		"    Esc drops the chip, clears the text, then closes.",
		"",
		"    ↑ ↓ / k j      move",
		"    g / G          first / last (pgup and pgdn move a screen)",
		"    ← →            read the rest of a name too long for its column",
		"    Space          select, for acting on several at once",
		"    V              draw a range: ↑ ↓ extend it, Space selects the",
		"                   whole of it, V or Esc cancels",
		"    c              clear the selection",
		"    Tab            to the filter",
		"    Esc            back to the prompt, and so does ↓ past the end",
		"",
		"    Enter  attach          s  shell",
		"    v      open it in VS Code, in its own window",
		"    z      open it in Zed, in its own window",
		"    u      upgrade to the current image",
		"    R      repair — rebuild the discobox in place on the",
		"           current image, keeping its workspace and changes",
		"    " + credentialsKey + "      answer the credential request waiting on it",
		"    " + nextRequestKey + "      to the next discobox with a credential request waiting",
		"    e      rename          E  settings",
		"    t      stop            " + pauseKey + "  pause",
		"    T      start           x  archive (Del too)",
		"    U      unarchive       P  purge",
		"    " + protectKey + "      protect, or unprotect a protected discobox",
		"    A      show or hide archived discoboxes",
		"    r      refresh now (the list also refreshes on its own)",
		"    .      every action, as a menu",
		"",
		"  The bottom line offers only the keys the discoboxes under the",
		"  cursor accept. Archiving is reversible and asks nothing; purge",
		"  destroys the disk and asks first.",
		"",
		"  attach and shell open a workspace on one discobox. vscode and zed",
		"  edit the box over SSH in a separate window.",
		"",
		"  settings edits what `discobox admin box update` does: the",
		"  configured name, the harness (on a stopped box), the box's own",
		"  egress level and its discobox API access.",
		"",
		"  rename opens the current name for editing. Enter accepts, Esc",
		"  cancels. The name you give a box replaces the title its harness",
		"  set, and emptying a name you gave gives the title back.",
		"",
		"  A row is: state, name, harness, git position, age, cpu, memory and",
		"  disk use, and lines changed.",
		"",
		"      ● running    ◐ starting    ‖ paused    ○ stopped    ▪ archived",
		"      ✗ error — the message shows under the cursor",
		"      ↑ an upgrade to the current harness image is available",
		"      ! an agent is waiting on a credential; " + credentialsKey + " answers it, " + nextRequestKey + " goes to the next",
		"",
		"  Without color, the glyph is replaced by the state spelled out in a",
		"  column.",
		"",
		"  main@a3f9c21 is the branch and commit the discobox's agent last",
		"  reported, or the commit it was cut from until it reports. The mark",
		"  beside it is the state of the work, most losable first:",
		"",
		"      *  dirty      uncommitted changes, held only by the discobox.",
		"                    Archiving now loses them",
		"      ⇡  ready      clean committed work ahead of the spawn commit",
		"         partial    clean, but a submodule is not checked out",
		"         clean      as it was cut",
		"         -          the agent has not reported yet",
		"",
		"  +N −N is lines added and deleted against the commit it was cut",
		"  from, not counting pulled upstream work.",
		"",
		"───────────────────────────────────────────────────────────────",
		"The filter",
		"",
		"  The header says what the list is narrowed to: the server, when",
		"  there is more than one, the folder — the directory or repository",
		"  URL the discoboxes were cut from — and the tags, once anything is",
		"  tagged. It names only what is narrowed; `all discoboxes` is",
		"  everything. The window's own folder lists this machine's",
		"  discoboxes with no source too. Whatever is left open, the list is",
		"  in a section per value: per folder, per server, or per",
		"  `folder on server`.",
		"",
		"  The server and folder on screen are where the prompt creates: a",
		"  run goes where you are looking, and `all servers` creates on the",
		"  primary — the server `--server`, DISCOBOX_SERVER or the local",
		"  default points at. The run options' Server and Source rows are the",
		"  same choices from the other side: changing them moves the list",
		"  too. The harnesses, secrets and pools screens are that server's,",
		"  or the primary's while every server is showing; ← → there moves",
		"  it. A credential request is marked wherever its discobox is, and",
		"  answered on its server.",
		"",
		"  The filters are remembered on this machine: the next window opens",
		"  where the last one left them, wherever it is opened, or on every",
		"  server, folder and tag when nothing was narrowed. --server, when",
		"  given, opens on the server it names instead.",
		"",
		"    ↑              reach it, from the top of the discobox list",
		"    Enter          open it: every server, folder and tag, with how",
		"                   many discoboxes each would list",
		"    ↓              back down into the discoboxes",
		"",
		"  On the card, ↑ ↓ move, Space marks a choice in its group, and",
		"  Enter picks the one under the cursor and shows everything marked.",
		"  Tags are boxes rather than dots: Space turns each on and off, and",
		"  the list shows the discoboxes carrying every tag marked.",
		"",
		"───────────────────────────────────────────────────────────────",
		"The list beside the workspace",
		"",
		"  On a window wide enough for it, the discobox list stays down the",
		"  left of the workspace, and the box on the right is switched in",
		"  place. A box switched away from keeps running and stays attached,",
		"  so switching back is instant. Under the list are the harnesses",
		"  and secrets, which open on the right, and + new discobox.",
		"",
		"    " + leader + " h       to the list, from the leftmost pane; Esc back",
		"    " + leader + " ↑ / ↓   the discobox above or below; j also moves down",
		"    Ctrl-Shift-K / Ctrl-Shift-J",
		"                   the same, with no leader, in a terminal that",
		"                   speaks the Kitty keyboard protocol",
		"  A stopped discobox is not started by passing it: the walk, or a",
		"  click on its row, stops there, and Enter or a double click",
		"  starts it.",
		"    " + leader + " " + paneZoomKey + "       on the list, the whole home screen and back",
		"    n              on the list, a new discobox",
		"    " + leader + " n / F3 / F4 / F5",
		"                   the same as the list's entries, from anywhere",
		"                   beside it: a new discobox, the harnesses, the",
		"                   secrets, the pools",
		"",
		"  Beside the list there is nothing to detach to: a box is left by",
		"  switching to another, and the window by quitting.",
		"",
		"───────────────────────────────────────────────────────────────",
		"The files panel",
		"",
		"  The box's files, as a tree down the right of the workspace,",
		"  rooted at its source.",
		"",
		"    " + leader + " " + filesPanelKey + "       open the panel with the keys; again, put it away",
		"    ↑ ↓ ← →        move, open and close folders; Enter opens a",
		"                   folder, or pastes a file's path into the pane",
		"    p / y          paste the path into the pane / copy it",
		"    d              download it into this machine's Downloads",
		"    r              read the folders again and what git says",
		"    Esc            back to the panes",
		"  Drag a row onto a folder to move it there, with Ctrl or Alt held",
		"  to copy it; onto a pane to paste its path. Files dragged in from",
		"  this machine's file manager while the panel has the keys are",
		"  copied into the folder under its cursor.",
		"  A changed file ends with git's letter (M, A, D, R, ?, U) and a",
		"  folder with a change beneath it with a dot.",
		"",
		"───────────────────────────────────────────────────────────────",
		"The workspace screen",
		"",
		"  One discobox as the server has it: terminals on the left, shells",
		"  on the right, one of each visible at a time. The primary terminal",
		"  is the first one. Attaching joins every session, including ones",
		"  started from another window or another machine; harness terminals",
		"  go on the left, everything else on the right.",
		"",
		"  Each pane shows the key that reaches it. Terminals and shells are",
		"  numbered from the primary, which is always 0. Services are",
		"  numbered separately, S1, S2, in the order the repository declares",
		"  them.",
		"",
	}, detach, []string{
		"    " + leader + " " + paneQuitKey + "       quit the window, leaving every session running",
		"    " + leader + " " + boxMenuKey + "       the discobox's actions: tools, audit, rename,",
		"                   stop, archive and the rest",
		"    " + leader + " a       back to the primary terminal",
		"    " + leader + " " + paneTerminalKey + "       another terminal beside the primary: a fresh",
		"                   session of the harness this discobox runs",
		"    " + leader + " s       a new shell, in a new tab",
		"    " + leader + " " + paneEndKey + "       end the shell or terminal you are looking at and",
		"                   take its tab off the screen. Same as the [x]",
		"                   button on its top border, and only ever the one",
		"                   pane: the tabs beside it keep running. The",
		"                   primary and the services have no [x] — detach or",
		"                   quit leaves the workspace, and a service is",
		"                   stopped with " + leader + " t",
		"    " + leader + " ← / " + leader + " →  move along the screen — services, terminals,",
		"                   then shells — or h and l. Hold Ctrl to keep",
		"                   going: " + leader + " ^→ ^→ walks across without",
		"                   pressing the leader again",
		"    " + leader + " 0-9     jump to a terminal or shell by its number",
		"    " + leader + " " + paneServicesKey + "1-9    jump to a service by its number",
		"    " + leader + " " + paneServicesKey + paneServicesMenuKey + "      every service, running or not, with start,",
		"                   stop and restart for each",
		"    " + leader + " " + toolsKey + "       the tools, as a picker",
		"    " + leader + " " + auditKey + "       the audit trail: everything recorded about this",
		"                   discobox, followed as it is recorded. ↑ ↓ move,",
		"                   Enter opens a record in full, End follows the",
		"                   newest again, Esc goes back to the box. Calls in",
		"                   a row with one method, status, scheme and host fold into",
		"                   one line with a count: Enter or → opens it, ←",
		"                   folds it. On an http record, b r and s read its",
		"                   response body, request body and stream. / filters",
		"                   as you type, fzf-style — the letters in order, not",
		"                   together — and lights what matched; ↑ ↓ move",
		"                   while typing, Enter keeps the filter, Esc clears it",
		"    " + leader + " " + issueKey + "       the GitHub issue the discobox is tagged issue=N",
		"                   with, as a tab on the right — a plain click on the",
		"                   header's issue #N does the same, Ctrl-click opens",
		"                   the page. ↑ ↓ scroll, c writes a comment (Ctrl-S",
		"                   posts it, Alt-E edits it in $EDITOR), x closes or",
		"                   reopens the issue, o opens the page, r reads it",
		"                   again, q closes the tab",
		"    " + leader + " " + pullKey + "       the pull request it is tagged pr=N with, the same",
		"                   way and with the same keys — and its reviewers,",
		"                   checks and reviews, and whether it is ready to",
		"                   merge. m merges it, asking which way: squash, a",
		"                   merge commit, or rebase. f turns to the files",
		"                   changed and back: a list, where ↑ ↓ move, Enter",
		"                   opens a file's diff, n and p turn to the next and",
		"                   the one before, and Esc goes back to the list",
		"    " + leader + " " + credentialsLeaderKey + "       answer the credential request in the banner",
		"    " + leader + " " + bannerDismissKey + "       dismiss the banner, like its ✕; it comes back",
		"                   when what it says happens again",
		"    " + leader + " " + paneZoomKey + "       give the focused column the whole window, or",
		"                   give the window back. Same as the [+] / [-]",
		"                   button on its top border. What is hidden stays",
		"                   connected and running",
		"    " + m.paneMouseHint() + "       take the mouse from a box that is using it, to",
		"                   select and copy; press again to give it back",
		"    " + leader + " u       upgrade      " + leader + " t / T   stop / start",
		"    " + leader + " x / U   archive / unarchive",
		"    " + leader + " " + protectKey + "       protect / unprotect",
		"    " + leader + " R       repair       " + leader + " " + pauseKey + "       pause",
		"",
		"  Every other key goes to the focused pane, Ctrl-C included: there it",
		"  belongs to the program, in a harness as much as in a shell.",
		"",
		"  Images paste from this machine. Ctrl-V or Alt-V in a harness",
		"  terminal with an image on the clipboard, or a dragged image file,",
		"  copies the image into the discobox and pastes its path there.",
		"",
		"  A shell or terminal that exits leaves its last screen up to be",
		"  read. ↑ ↓, pgup, pgdn, g and G scroll output longer than the pane,",
		"  and q, Esc or Enter dismisses it. When the primary exits, the",
		"  screen closes.",
		"",
		"  Services are tabs on the left, after the terminals: the scripts",
		"  under .discobox/services, started when the discobox booted. A",
		"  service pane is read-only. One that failed, ended, or cannot run",
		"  still has a tab, marked, with the reason and its output; one you",
		"  stopped yourself has no tab. A tab is marked • when the service",
		"  has printed something since you last looked.",
		"",
		"  On a service pane, " + leader + " t and " + leader + " T stop and start that",
		"  service instead of the discobox, and restart is on " + leader + " " + paneServicesKey + paneServicesMenuKey + ".",
		"  Every other key still acts on the discobox.",
		"",
		"───────────────────────────────────────────────────────────────",
		"The tools (" + leader + " " + toolsKey + ")",
		"",
		"  Programs that run beside the agent, each declared in a file: by",
		"  this CLI, by the discobox's image, by its .discobox/tools, or by",
		"  you. The picker lists the ones this discobox offers, each on the",
		"  key it asks for; discobox tools ls lists them from a shell.",
		"",
		"    " + toolFileKey + "              the highlighted tool's config, in $EDITOR",
		"    " + addressSSHKey + "              copy the ssh command for this discobox",
		"    " + addressGitKey + "              copy its git url",
		"",
		"  A tool that runs in the discobox opens a window over the workspace,",
		"  which keeps running underneath:",
		"",
		"    [-]            put it away, into a tab after the shells. The",
		"                   session keeps running and stays attached. " + m.detachHint(),
		"                   does the same, and the tab's [+] or " + leader + " " + paneZoomKey,
		"                   gives it the window again",
		"    [x]            close it, ending the session. " + leader + " " + paneEndKey + " does the",
		"                   same, in the window or on its tab",
		"",
		"  A tool that runs here — vscode, zed — is handed the box over SSH",
		"  and opens on its own.",
		"",
		"  Tool sessions live in the discobox, not in this window. Quit the",
		"  console with a diff open and the next attach picks it back up,",
		"  put away beside the shells.",
		"",
		"  A tool can carry a config, kept on this machine and copied into a",
		"  discobox the first time that tool runs in one without it. fresh",
		"  does this, and " + toolFileKey + " in the picker edits it. It is a default, not",
		"  a sync: a copy already in a discobox is never overwritten, so an",
		"  edit only affects the next discobox.",
		"",
		"───────────────────────────────────────────────────────────────",
		"The harnesses (" + HarnessesKeyName + ")",
		"",
		"  The harnesses a discobox can run on, and everything you do to",
		"  them. `discobox configure` opens the window here.",
		"",
		"    ↑ ↓ / k j      move            g / G   first / last",
		"    s              make it the project default, used by any",
		"                   discobox without a harness of its own",
		"    v or Enter     its full configuration: what it runs, which",
		"                   secret answers each variable it needs, and the",
		"                   files it carries",
		"    f              edit one of those files in $EDITOR",
		"    l              sign in to a provider from here, for every",
		"                   discobox on it, or sign out",
		"    r              reset it: sign out of every provider signed",
		"                   in to from here. It asks first",
		"    .              every action, as a menu",
		"    Esc or " + HarnessesKeyName + "      leave this screen",
		"",
		"      ★ the project default",
		"",
		"  Every harness runs: one with no login starts signed out. Sign",
		"  in here to give a login to every discobox on the harness. It",
		"  replaces one made inside a discobox, except in Copilot. The",
		"  default is listed first.",
		"",
		"───────────────────────────────────────────────────────────────",
		"The secrets (" + SecretsKeyName + ")",
		"",
		"  Two tables: the project's secrets, and the requests waiting on",
		"  you. Tab crosses between them, and ↓ off the bottom of one",
		"  reaches the next.",
		"",
		"    n              a new secret",
		"    " + bindingCreateKey + "              bind it before anything asks",
		"    h              binding history and answered requests",
		"    e              edit it: its name, routes, limit, value",
		"    d              delete it",
		"    Enter          what is bound to it. There, Enter reads a binding,",
		"                   " + unbindKey + " takes one back, and the first row binds the",
		"                   secret. On a request, Enter answers it",
		"    r              refresh",
		"    Esc or " + SecretsKeyName + "      leave this screen",
		"",
		"───────────────────────────────────────────────────────────────",
		"The pools (" + PoolsKeyName + ")",
		"",
		"  The project's pools: where its discoboxes run. Each is on one",
		"  of the project's provider instances, which never changes.",
		"",
		"    ↑ ↓ / k j      move            g / G   first / last",
		"    n              a new pool: a name, a provider instance and",
		"                   the OS; blank sizes are the provider's",
		"    e              edit its name and sizes; a new size asks",
		"                   first, as the machine may be replaced",
		"    s              make it the project default, used by any",
		"                   discobox that names no pool",
		"    c              stop it being the default",
		"    d              remove it. It asks first; the default pool",
		"                   cannot be removed until the default is cleared",
		"    . or Enter     every action, as a menu",
		"    r              refresh",
		"    Esc or " + PoolsKeyName + "      leave this screen",
		"",
		"      ★ the project default",
		"",
		"───────────────────────────────────────────────────────────────",
		"Run options (Ctrl-O)",
		"",
		"    ↑ ↓            move            ← →   change the value",
		"    Enter          on Source, the whole list of them and a path of",
		"                   your own; on env or secrets, add one; on any other",
		"                   row the same as →",
		"    Backspace      drop the last env / secret (- too)",
		"    Ctrl-R         run with these options",
		"    Esc            put the panel away (Tab and Ctrl-O too)",
		"",
		"  The source follows the folder in the header: switching folders",
		"  also switches where a new discobox is cut from. Setting it here",
		"  overrides that.",
		"",
		"  The strip below the prompt always shows what is set. The panel",
		"  shows the equivalent `discobox run` command, live.",
		"",
		"───────────────────────────────────────────────────────────────",
		"The mouse",
		"",
		"  Everything on screen responds to it. A press on a row points at",
		"  it, a second press opens it. The right button opens that row's",
		"  menu, the same one . opens. The wheel scrolls whatever is under",
		"  the pointer without moving the keyboard focus.",
		"",
		"  Anything that names a key is a button for that key: the " + HarnessesKeyName + " in the",
		"  header, the a attach on the status line, the ‹ › on a run option.",
		"  Controls highlight under the pointer.",
		"",
		"  The window reads the mouse, so your terminal does not: drag to",
		"  select here rather than there, double-click for a word,",
		"  triple-click for a line, middle button pastes the last selection.",
		"  A finished selection goes to the clipboard; the right button over",
		"  one copies it again and clears it, as do Ctrl-Shift-C and ⌘-C.",
		"  Hold Shift for your terminal's own selection, as in tmux.",
		"",
		"  Inside a pane the box only sees the mouse while a program there",
		"  has asked for it; " + m.paneMouseHint() + " takes it back.",
		"",
		"  Press Esc to close.",
	}), "\n")
}

// sandboxLabel is what to call a discobox on screen: its name when it has one,
// its id when it does not — a freshly created one may be reported before the
// name it was given comes back.
func sandboxLabel(sandbox Sandbox) string {
	if name := strings.TrimSpace(sandbox.Name); name != "" {
		return name
	}
	return sandbox.ID
}

type gitCredentialPolicyMsg struct {
	gen    uint64
	policy string
	err    error
}

// Refresh only consent defaults; replaying Session would reset the draft,
// filters and options that the person is editing.
func (m *Model) refreshGitCredentialPreview() tea.Cmd {
	m.gitPolicyGen++
	gen := m.gitPolicyGen
	m.opts.gitPolicyLoading = true
	return func() tea.Msg {
		policy, err := m.ds.GitCredentialPolicy(m.ctx)
		return gitCredentialPolicyMsg{gen: gen, policy: policy, err: err}
	}
}
