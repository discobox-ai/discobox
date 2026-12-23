package tui

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
)

// The harnesses screen is the project's harnesses and everything you do to
// them: make one the project default, read what it is set to, edit the files
// it carries, and reset it to its bundle's defaults. Every harness can run;
// there is no setup to pass first (ADR 26-11-02-152). A harness is signed in
// from here, for every discobox on it (ADR 26-12-15-359); a login made inside
// a discobox reaches no other discobox (ADR 26-12-18-506).
//
// It is `discobox configure`, folded into the window. That command is this
// screen opened directly (WithHarnesses), so there is one list of harnesses
// with one set of keys rather than a second program with its own idea of both.
//
// It is a list, drawn like the discobox list and acting like it: a chevron for
// the cursor, a colored glyph for the state, a letter per action, and the same
// modal layer for the menu, the confirmations and the card. The two screens are
// the same kind of thing — a list of things you act on one at a time — so
// nothing here invents a second idiom for it.

// harnessesKey opens and closes the screen. It is a function key because the
// prompt takes every letter as text and the discobox list has spent them on its
// own actions — which is the same reason help is on F1 and the editor on F2.
const harnessesKey = "f3"

// HarnessesKeyName is how that key is spelled to the user. It is exported
// because `discobox configure` opens the window on this screen and says so in its
// help, and a key named in two places is a key that ends up spelled two ways.
const HarnessesKeyName = "F3"

// harnessList is the screen's list: the harnesses, and where the cursor is in
// them.
type harnessList struct {
	all    []Harness
	cursor int
	offset int

	// loaded is whether the listing has arrived at least once. An empty listing
	// and one that has not landed yet look the same in `all` and mean opposite
	// things: the first says the project has no harnesses, the second says
	// nothing at all, and a prompt must not be refused on the strength of it.
	loaded bool

	width, height int

	// now is when the frame is being drawn, so the age column is a pure
	// function of the model and a test can render a fixed one.
	now func() time.Time

	// drawn is which rows the last render put on screen; see zones.go.
	drawn drawn
}

func newHarnessList() *harnessList { return &harnessList{now: time.Now} }

// setAll takes a refreshed listing, keeping the cursor on the harness it was on
// rather than on the row number it was at: nothing reorders the listing
// today, but a cursor that follows the harness is the cursor that acts on the
// one you were looking at.
func (l *harnessList) setAll(all []Harness) {
	l.loaded = true
	var onID string
	if h := l.current(); h != nil {
		onID = h.ID
	}
	l.all = all
	if onID != "" {
		for i, h := range all {
			if h.ID == onID {
				l.cursor = i
				break
			}
		}
	}
	l.clamp()
}

// clear forgets the listing, for a server whose harnesses have not been read
// yet: not loaded, so nothing is refused or asked on the strength of it.
func (l *harnessList) clear() {
	l.all, l.loaded, l.cursor, l.offset = nil, false, 0, 0
}

func (l *harnessList) current() *Harness {
	if l.cursor < 0 || l.cursor >= len(l.all) {
		return nil
	}
	return &l.all[l.cursor]
}

func (l *harnessList) move(delta int) {
	l.cursor += delta
	l.clamp()
}

func (l *harnessList) moveTo(i int) {
	l.cursor = i
	l.clamp()
}

func (l *harnessList) clamp() {
	if l.cursor >= len(l.all) {
		l.cursor = len(l.all) - 1
	}
	if l.cursor < 0 {
		l.cursor = 0
	}
	if l.height <= 0 {
		return
	}
	if l.cursor < l.offset {
		l.offset = l.cursor
	}
	if l.cursor >= l.offset+l.height {
		l.offset = l.cursor - l.height + 1
	}
	if l.offset < 0 {
		l.offset = 0
	}
}

func (l *harnessList) view(st *styles, z *zones) string {
	right := plural(len(l.all), "harness", "harnesses")
	blank := strings.Repeat(" ", max(l.width, 0))
	out := []string{renderTitle(st.titleList, "Harnesses", right, l.width)}

	body := make([]string, 0, l.height)
	if len(l.all) == 0 {
		body = append(body, st.dimText.Render(pad("  no harnesses in this project — register one with `discobox admin harness create`", l.width)))
	}
	l.drawn = drawn{top: len(out), first: l.offset}
	for i := l.offset; i < len(l.all) && len(body) < l.height; i++ {
		body = append(body, l.row(st, l.all[i], i))
		l.drawn.count++
	}
	for len(body) < l.height {
		body = append(body, blank)
	}
	block := append(append(out, body...), blank)
	z.markList(hitHarnessRow, l.drawn, l.width, len(block))
	return lipgloss.JoinVertical(lipgloss.Left, block...)
}

// row draws one harness, budgeted the way a discobox row is: the columns are
// added in the order they matter and drop off the right end as the terminal
// narrows. The name never goes.
func (l *harnessList) row(st *styles, h Harness, i int) string {
	atCursor := i == l.cursor

	tail := ""
	addCol := func(text string, w int) {
		if l.width-lipgloss.Width(tail)-w < 20 {
			return
		}
		tail += padANSI(text, w)
	}

	def := ""
	if h.Default {
		def = st.chipOn.Render("★ default")
	}
	addCol("  "+def, 13)

	// Only what needs doing something about has a color; a harness that
	// needs no login says nothing.
	signIn := ""
	switch {
	case h.SignIn.SignedOut():
		signIn = st.statusWA.Render(h.SignIn.Label())
	case h.SignIn.State == sandboxcreate.SignInDone:
		signIn = st.dimText.Render(h.SignIn.Label())
	}
	addCol(signIn, 15)

	kind := ""
	if h.BuiltIn {
		kind = st.dimText.Render("built-in")
	}
	addCol(kind, 10)

	secrets := ""
	if n := len(h.Secrets); n > 0 {
		secrets = st.dimText.Render(plural(n, "secret", "secrets"))
	}
	addCol(secrets, 11)

	files := ""
	if n := len(h.Files); n > 0 {
		files = st.dimText.Render(plural(n, "file", "files"))
	}
	addCol(files, 9)

	addCol(st.dimText.Render(pad(harnessAge(h, l.now()), 8)), 9)
	// The bundle is what the harness actually runs, and the longest thing on
	// the row, so it goes last: it is the first column a narrow terminal gives
	// up.
	addCol(st.dimText.Render(truncate(h.Bundle, 34)), 34)

	marker := "  "
	if atCursor {
		marker = st.key.Render("❯") + " "
	}
	head := marker
	name := h.displayName()
	nameW := max(l.width-lipgloss.Width(head)-lipgloss.Width(tail), 4)
	nameStyle := st.name
	if atCursor {
		nameStyle = st.cursorName
	}

	line := padANSI(head+padANSI(nameStyle.Render(truncate(name, nameW)), nameW)+tail, l.width)
	if atCursor {
		return highlight(st, line, colHighlightBG)
	}
	return line
}

// harnessAge is how long ago the harness was last changed, in the discobox
// list's own spelling.
func harnessAge(h Harness, now time.Time) string {
	return ago(h.Updated, now)
}

// ---------------------------------------------------------------------------
// messages

// harnessesLoadedMsg is the listing, which is read at startup for the run
// options as well as for this screen.
type harnessesLoadedMsg struct {
	// server is the server the listing was read from, so one that lands after
	// the header has moved to another server is not drawn under its name.
	server    string
	selectID  string
	harnesses []Harness
	err       error
}

// harnessDefaultMsg carries a chosen default back to the live model.
type harnessDefaultMsg struct {
	harness Harness
	resume  *RunRequest
}

// resumeRunMsg is the run the question of which harness to run interrupted, now
// answered. It goes on to whether that harness is signed in, not back to the
// question: the listing has not necessarily caught up with the answer.
type resumeRunMsg struct{ req RunRequest }

// harnessVerbMsg is a confirmed verb on its way back to the live model.
type harnessVerbMsg struct {
	verb    HarnessVerb
	harness Harness
}

// harnessFileMsg is the file chosen out of the file picker, on its way back for
// the same reason.
type harnessFileMsg struct {
	harness Harness
	path    string
	// create is a new file of the person's own at path.
	create bool
}

// harnessEnvMsg is the environment editor, chosen from the file picker.
type harnessEnvMsg struct{ harness Harness }

// harnessNewFileMsg is a new file, chosen from the file picker, whose path
// is asked next.
type harnessNewFileMsg struct{ harness Harness }

// harnessSignInMsg is the provider chosen to sign in to, and whether with
// an API key.
type harnessSignInMsg struct {
	harness  Harness
	provider string
	key      bool
}

// harnessSignOutMsg is the provider chosen to sign out of.
type harnessSignOutMsg struct {
	harness  Harness
	provider string
}

// harnessDoneMsg reports an action that ran and returned, whichever kind it
// was.
type harnessDoneMsg struct {
	text string
	err  error
	// resume is the run that was waiting on this, once everything it was
	// waiting for has happened.
	resume *RunRequest
}

// harnessCardMsg is the config card, once the secret bindings behind it have
// arrived.
type harnessCardMsg struct {
	title string
	body  string
	err   error
}

// ---------------------------------------------------------------------------
// the screen

func (m *Model) loadHarnesses() tea.Cmd {
	server := m.configServer()
	return func() tea.Msg {
		harnesses, err := m.ds.Harnesses(m.ctx, server)
		return harnessesLoadedMsg{server: server, harnesses: harnesses, err: err}
	}
}

// harnessesLoaded takes a listing. It feeds the screen and the run options
// both: what the panel offers as a harness to run is what this reports, so a
// harness registered while the window is up is selectable without reopening it.
func (m *Model) harnessesLoaded(msg harnessesLoadedMsg) tea.Cmd {
	if m.session.serverName(msg.server) != m.configServer() {
		// Read for a server the header has since moved off. The one it is on
		// now was asked for when it moved (syncConfigServer).
		return nil
	}
	m.harnessesAnswered = true
	if msg.err != nil {
		// A run waiting on this listing goes anyway: what the questions here
		// would have caught, the server catches, and a run held forever behind
		// a listing that will not come is worse than the refusal.
		return tea.Batch(m.report(true, "cannot list the harnesses: %v", msg.err), m.startPendingRun())
	}
	m.harnesses.setAll(msg.harnesses)
	if msg.selectID != "" {
		for i, h := range msg.harnesses {
			if h.ID == msg.selectID {
				m.harnesses.moveTo(i)
				break
			}
		}
	}
	if m.optionsFollow() {
		m.opts.setHarnesses(msg.harnesses)
	}
	m.layout()
	// `discobox run` handed its request to this window, and this is the first
	// moment the window can ask what it asks before a create. See pendingRun.
	return m.startPendingRun()
}

// openHarnesses brings the screen up.
func (m *Model) openHarnesses() tea.Cmd {
	m.recordConsoleUse("harnesses")
	m.harnessesOpen = true
	m.optionsOpen = false
	// The secrets screen is this one's peer, not what it is drawn over: one of
	// them is the window while it is up, and leaving it goes back to the
	// launcher rather than to the other one still standing behind it.
	m.secretsOpen = false
	m.poolsOpen = false
	m.layout()
	return m.loadHarnesses()
}

func (m *Model) closeHarnesses() {
	m.harnessesOpen = false
	m.layout()
}

// updateHarnesses handles the screen. A letter is a command here, the way it is
// in the discobox list: there is no text to type.
func (m *Model) updateHarnesses(msg tea.KeyPressMsg) tea.Cmd {
	switch keyName(msg) {
	case "esc", "q", "tab":
		m.closeHarnesses()
		return nil
	case "down", "j":
		m.harnesses.move(1)
	case "up", "k":
		m.harnesses.move(-1)
	case "pgdown":
		m.harnesses.move(m.harnesses.height)
	case "pgup":
		m.harnesses.move(-m.harnesses.height)
	case "home", "g":
		m.harnesses.moveTo(0)
	case "end", "G":
		m.harnesses.moveTo(len(m.harnesses.all) - 1)
	case "?":
		m.dialog = m.helpDialog()
	case "left", "right":
		// The header's server, which is what this screen is showing: the
		// keys the control itself answers to when the list has focus.
		return m.cycleServer(serverStep(msg))
	case ".":
		return m.harnessMenu()
	case "enter":
		return m.harnessAct("v")
	default:
		if harness := m.harnesses.current(); harness != nil {
			for _, a := range harnessActions(*harness) {
				if a.key == keyName(msg) {
					return m.harnessAct(a.key)
				}
			}
		}
	}
	return nil
}

// harnessMenu is every action the harness under the cursor can take, as a menu
// — what `.` opens on the discobox list, and what the right button opens on a
// row here. A screen whose actions are only reachable by knowing their letters
// is one the pointer cannot work.
func (m *Model) harnessMenu() tea.Cmd {
	harness := m.harnesses.current()
	if harness == nil {
		return status("no harnesses to act on")
	}
	m.dialog = actionsDialog(harness.displayName(), "", harnessActions(*harness),
		func(key string) tea.Cmd { return m.harnessAct(key) })
	return nil
}

// harnessActions is what can be done to one harness, filtered against what it
// can actually take. An action that does not apply stays on the menu with the
// reason, the way the discobox menu keeps upgrade.
func harnessActions(h Harness) []action {
	return []action{
		{key: "c", press: "c", label: "variant", detail: "create one following this bundle with an independent account", enabled: h.Parent == "",
			why: "a variant cannot be a parent; select its standalone parent instead"},
		{key: "s", press: "s", label: "default", detail: "run it when a discobox says no harness", enabled: !h.Default,
			why: "already the default"},
		{key: "v", press: "v", label: "config", detail: "everything the harness is set to", enabled: true},
		{key: "f", press: "f", label: "files", detail: "edit or add one of its files, or its environment, in $EDITOR", enabled: true},
		{key: "l", press: "l", label: "login", detail: "sign in to a provider from here, for every discobox on it, or sign out",
			enabled: slices.ContainsFunc(h.Providers, func(p HarnessProvider) bool { return p.CanSignIn() || p.SignedIn }),
			why:     "it declares no provider to sign in to from here"},
		{key: "r", press: "r", label: "reset", detail: "sign out of every provider signed in to from here", enabled: true},
	}
}

// harnessAct runs an action against the harness under the cursor.
func (m *Model) harnessAct(key string) tea.Cmd {
	current := m.harnesses.current()
	if current == nil {
		return status("no harnesses to act on")
	}
	harness := *current

	var chosen *action
	for _, a := range harnessActions(harness) {
		if a.key == key {
			chosen = &a
			break
		}
	}
	if chosen == nil {
		return nil
	}
	if !chosen.enabled {
		m.dialog = errorDialog("Cannot "+chosen.label+" "+harness.displayName(), chosen.why)
		return nil
	}

	switch key {
	case "c":
		return m.newHarnessVariantForm(harness)
	case "r":
		// Reset signs out every sign-in on the harness (ADR 26-12-18-506
		// §4). Nothing brings those back but signing in again, so it asks.
		question := fmt.Sprintf("Reset %s? Every provider signed in to from here is signed out, and its login deleted. Secrets you bound to it by hand are kept.",
			harness.displayName())
		if !harness.hasOverrides() {
			m.dialog = confirmDialog("Reset", question, func(string) tea.Cmd {
				return func() tea.Msg { return harnessVerbMsg{verb: HarnessReset, harness: harness} }
			})
			return nil
		}
		// A person's own files and environment are not a sign-in, so a reset
		// keeps them unless asked, and keeping them comes first (ADR
		// 26-11-04-711 §1, ADR 26-12-15-359 §4).
		items := []action{
			{key: "r", press: "r", label: "Reset, keep your files and environment", detail: "the files you added or overrode, and the environment variables you set, stay", enabled: true},
			{key: "a", press: "a", label: "Reset your files and environment too", detail: "nothing but the bundle's files and environment is left", enabled: true},
		}
		m.dialog = actionsDialog("Reset", question+"\n\n"+harness.overridesNote(), items, func(key string) tea.Cmd {
			verb := HarnessReset
			if key == "a" {
				verb = HarnessResetOverrides
			}
			return func() tea.Msg { return harnessVerbMsg{verb: verb, harness: harness} }
		})
		return nil
	case "s":
		return m.runHarnessVerb(HarnessSetDefault, harness, nil)
	case "v":
		return m.showHarnessCard(harness)
	case "f":
		m.dialog = m.harnessFilesDialog(harness)
		return nil
	case "l":
		m.dialog = harnessLoginDialog(harness)
		return nil
	}
	return nil
}

// harnessNewFileDialog asks for the path of a new file of the person's own.
func harnessNewFileDialog(harness Harness) *dialog {
	return inputDialog("New file — "+harness.displayName(),
		"The path in the home directory of every discobox on it. It is yours: a bundle update never changes it, and a reset keeps it unless you ask.",
		"notes/setup.md", "", func(path string) tea.Cmd {
			path = strings.TrimSpace(path)
			if path == "" {
				return nil
			}
			return func() tea.Msg { return harnessFileMsg{harness: harness, path: path, create: true} }
		})
}

// signInChoice is one way to sign in to a harness: a provider's own login, or
// an API key for it.
type signInChoice struct {
	provider string
	key      bool
	detail   string
}

// signInChoices are the ways to sign the harness in from here, in its bundle's
// order. needs, when set, keeps only the providers whose variable it takes.
func signInChoices(harness Harness, needs func(env string) bool) []signInChoice {
	var out []signInChoice
	for _, p := range harness.Providers {
		if !p.CanSignIn() || needs != nil && !needs(p.EnvName) {
			continue
		}
		state := ""
		if p.SignedIn {
			state = " (signed in)"
		}
		if p.Account != "" {
			out = append(out, signInChoice{provider: p.ID, detail: "Sign in with " + p.Account + state})
		}
		if p.Key {
			out = append(out, signInChoice{provider: p.ID, key: true, detail: "API key" + state})
		}
	}
	return out
}

// harnessLoginDialog picks the provider to sign in to and how, each
// provider's own login or an API key where it takes one, or one signed in
// to, to sign out of.
func harnessLoginDialog(harness Harness) *dialog {
	var items []action
	choices := map[string]tea.Msg{}
	for _, choice := range signInChoices(harness, nil) {
		key := itoa(len(items) + 1)
		items = append(items, action{key: key, press: key, label: choice.provider, detail: choice.detail, enabled: true})
		choices[key] = harnessSignInMsg{harness: harness, provider: choice.provider, key: choice.key}
	}
	for _, p := range harness.Providers {
		if !p.SignedIn {
			continue
		}
		key := itoa(len(items) + 1)
		items = append(items, action{key: key, press: key, label: p.ID, detail: "Sign out: remove its login from every discobox on it", enabled: true})
		choices[key] = harnessSignOutMsg{harness: harness, provider: p.ID}
	}
	return actionsDialog("Login — "+harness.displayName(),
		"Every discobox on it uses a login from its next harness launch, over any other login of the provider.", items,
		func(key string) tea.Cmd {
			msg, ok := choices[key]
			if !ok {
				return nil
			}
			return func() tea.Msg { return msg }
		})
}

// signInHarness hands the terminal to the sign-in, which asks the person to
// confirm where it goes, shows the page to open and reads what they paste.
func (m *Model) signInHarness(harness Harness, provider string, key bool) tea.Cmd {
	m.busy = "signing in to " + provider + "…"
	server := m.configServer()
	exec := &harnessExec{
		title: "Signing " + harness.displayName() + " in to " + provider,
		ctx:   m.ctx,
		run: func(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) error {
			return m.ds.SignInHarness(ctx, server, harness.ID, provider, key, stdin, stdout, stderr)
		},
	}
	return m.exec(exec, func(err error) tea.Msg {
		if err != nil {
			return harnessDoneMsg{err: fmt.Errorf("sign in to %s: %w", provider, err)}
		}
		return harnessDoneMsg{text: "signed " + harness.displayName() + " in to " + provider + "; each discobox on it uses the login from its next harness launch"}
	})
}

// signOutHarness signs out of provider. Nothing takes the terminal.
func (m *Model) signOutHarness(harness Harness, provider string) tea.Cmd {
	m.busy = "signing out of " + provider + "…"
	server := m.configServer()
	return func() tea.Msg {
		if err := m.ds.SignOutHarness(m.ctx, server, harness.ID, provider); err != nil {
			return harnessDoneMsg{err: fmt.Errorf("sign out of %s: %w", provider, err)}
		}
		return harnessDoneMsg{text: "signed " + harness.displayName() + " out of " + provider}
	}
}

// editHarnessEnv hands the terminal to $EDITOR on the environment the person
// set on the harness, and saves back what it wrote.
func (m *Model) editHarnessEnv(harness Harness) tea.Cmd {
	m.busy = "editing the environment…"
	server := m.configServer()
	var changed bool
	exec := &harnessExec{
		title: "Editing the environment of " + harness.displayName(),
		ctx:   m.ctx,
		run: func(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) error {
			var err error
			changed, err = m.ds.EditHarnessEnv(ctx, server, harness.ID, stdin, stdout, stderr)
			return err
		},
	}
	return m.exec(exec, func(err error) tea.Msg {
		switch {
		case err != nil:
			return harnessDoneMsg{err: fmt.Errorf("edit the environment: %w", err)}
		case !changed:
			return harnessDoneMsg{text: "environment unchanged"}
		default:
			return harnessDoneMsg{text: "updated the environment"}
		}
	})
}

type harnessVariantCreatedMsg struct {
	server     string
	harness    Harness
	form, wait *dialog
	err        error
}

func (m *Model) newHarnessVariantForm(parent Harness) tea.Cmd {
	server := m.configServer()
	parentRow := textRow("parent", "Parent", "", parent.displayName())
	parentRow.locked, parentRow.why = true, parent.displayName()
	name := textRow("name", "Name", parent.Name+" (work)", "")
	name.required = "give the variant a name"
	slug := textRow("slug", "Slug", parent.Slug+"-work", "")
	slug.required = "give the variant a slug"
	var d *dialog
	d = formDialog("Create variant", newForm(parentRow, name, slug), func(f *form) tea.Cmd {
		variant := NewHarnessVariant{ParentID: parent.ID, Name: strings.TrimSpace(f.value("name")), Slug: strings.TrimSpace(f.value("slug"))}
		return m.createHarnessVariant(server, variant, d)
	})
	d.body = "Follows the parent's bundle updates. Starts with its own account: sign-ins, secret bindings and personal files are not copied."
	d.keys = []hint{says("↑↓ moves"), pressing("enter creates", "enter"), pressing("esc cancels", "esc")}
	m.dialog = d
	return nil
}

func (m *Model) createHarnessVariant(server string, variant NewHarnessVariant, form *dialog) tea.Cmd {
	wait := statusDialog("Create variant", "creating…")
	m.dialog = wait
	return func() tea.Msg {
		created, err := m.ds.CreateHarnessVariant(m.ctx, server, variant)
		return harnessVariantCreatedMsg{server: server, harness: created, form: form, wait: wait, err: err}
	}
}

func (m *Model) harnessVariantCreated(msg harnessVariantCreatedMsg) tea.Cmd {
	waiting := m.dialog == msg.wait
	if msg.err != nil {
		if waiting && m.session.serverName(msg.server) == m.configServer() {
			msg.form.form.err = fmt.Sprintf("not created: %v", msg.err)
			m.dialog = msg.form
			return nil
		}
		return m.report(true, "variant: %v", msg.err)
	}
	if waiting {
		m.dialog = nil
	}
	if m.session.serverName(msg.server) != m.configServer() {
		return nil
	}
	return tea.Batch(m.report(false, "created variant %q", msg.harness.Name), func() tea.Msg {
		harnesses, err := m.ds.Harnesses(m.ctx, msg.server)
		return harnessesLoadedMsg{server: msg.server, harnesses: harnesses, selectID: msg.harness.ID, err: err}
	})
}

// runHarnessVerb sends one verb to the API. Nothing takes the terminal, so the
// screen stays up and reports on its own status line.
func (m *Model) runHarnessVerb(verb HarnessVerb, harness Harness, resume *RunRequest) tea.Cmd {
	name := harness.displayName()
	m.busy = string(verb) + " " + name + "…"
	server := m.configServer()
	return func() tea.Msg {
		if err := m.ds.DoHarness(m.ctx, server, verb, harness.ID); err != nil {
			return harnessDoneMsg{err: fmt.Errorf("%s %s: %w", verb, name, err), resume: resume}
		}
		return harnessDoneMsg{text: verb.done(name), resume: resume}
	}
}

// editHarnessFile hands the terminal to $EDITOR on one of the harness's files,
// and saves back what it wrote.
func (m *Model) editHarnessFile(harness Harness, path string, create bool) tea.Cmd {
	m.busy = "editing " + path + "…"
	server := m.configServer()
	var changed bool
	exec := &harnessExec{
		title: "Editing " + path,
		ctx:   m.ctx,
		run: func(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) error {
			var err error
			changed, err = m.ds.EditHarnessFile(ctx, server, harness.ID, path, create, stdin, stdout, stderr)
			return err
		},
	}
	return m.exec(exec, func(err error) tea.Msg {
		switch {
		case err != nil:
			return harnessDoneMsg{err: fmt.Errorf("edit %s: %w", path, err)}
		case !changed:
			return harnessDoneMsg{text: path + " unchanged"}
		default:
			return harnessDoneMsg{text: "updated " + path}
		}
	})
}

// harnessDone takes an action's outcome, whichever kind it was, and re-reads
// the listing: every one of them changes what the rows say.
func (m *Model) harnessDone(msg harnessDoneMsg) tea.Cmd {
	m.busy = ""
	if msg.err != nil {
		if msg.resume != nil {
			// The run this was answering cannot go on, so it ends as a run
			// does — in a window that is one command's own, the window with it.
			return tea.Batch(m.loadHarnesses(), m.runFailed(msg.err))
		}
		return tea.Batch(m.loadHarnesses(), m.report(true, "%v", msg.err))
	}
	done := tea.Batch(m.loadHarnesses(), m.refresh(), m.report(false, "%s", msg.text))
	if msg.resume == nil {
		return done
	}
	// The run that asked the question, now that it has an answer. It resumes
	// past the questions rather than at the top: they have been answered, and
	// the listing this just re-read has not necessarily caught up yet.
	req := *msg.resume
	return tea.Batch(done, func() tea.Msg { return resumeRunMsg{req: req} })
}

// harnessFilesDialog is the file picker: the harness's files, the ones saved
// from discoboxes first, since those are the ones worth editing by hand.
func (m *Model) harnessFilesDialog(harness Harness) *dialog {
	items := make([]action, 0, len(harness.Files))
	for i, file := range harness.Files {
		n := itoa(i + 1)
		items = append(items, action{
			// The key is the row's index, so the first nine files can be picked
			// by number as well as by moving to them.
			key:     n,
			press:   n,
			label:   file.Path,
			detail:  harnessFileDetail(file),
			enabled: true,
		})
	}
	// A new file and the environment follow the files, on letters, so the
	// numbers stay the files'.
	items = append(items,
		action{key: "n", press: "n", label: "new file", detail: "add a file of your own", enabled: true},
		action{key: "e", press: "e", label: "environment", detail: "the environment variables you set, one NAME=VALUE a line", enabled: true})
	files := harness.Files
	menu := actionsDialog("Files — "+harness.displayName(), "", items, func(key string) tea.Cmd {
		switch key {
		case "n":
			return func() tea.Msg { return harnessNewFileMsg{harness: harness} }
		case "e":
			return func() tea.Msg { return harnessEnvMsg{harness: harness} }
		}
		for i, file := range files {
			if itoa(i+1) == key {
				path := file.Path
				return func() tea.Msg { return harnessFileMsg{harness: harness, path: path} }
			}
		}
		return nil
	})
	menu.keys = []hint{pressing("Enter opens it in $EDITOR", "enter"), pressing("Esc cancels", "esc")}
	return menu
}

// hasOverrides is whether a person added or overrode any of the harness's
// files, or set any of its environment, which a plain reset keeps.
func (h Harness) hasOverrides() bool {
	return h.hasFileOverrides() || h.EnvOverrides > 0
}

func (h Harness) hasFileOverrides() bool {
	for _, file := range h.Files {
		if file.Source == HarnessFileOverride {
			return true
		}
	}
	return false
}

// overridesNote says what of the person's own the harness holds, for the
// reset dialog that offers to remove it.
func (h Harness) overridesNote() string {
	switch {
	case h.hasFileOverrides() && h.EnvOverrides > 0:
		return "It has files you added or overrode, and environment variables you set, yourself."
	case h.EnvOverrides > 0:
		return "It has environment variables you set yourself."
	}
	return "It has files you added or overrode yourself."
}

func harnessFileDetail(file HarnessFile) string {
	notes := []string{humanBytes(int64(len(file.Content)))}
	if file.Source == HarnessFileOverride {
		notes = append(notes, "yours")
	} else {
		notes = append(notes, "from the image")
	}
	if len(file.Shadows) > 0 {
		notes = append(notes, "over the image's")
	}
	if file.CreateOnly {
		notes = append(notes, "create-only")
	}
	return strings.Join(notes, " · ")
}

// showHarnessCard opens the config card. The bindings behind it are a request
// of their own, so the card is built when it is asked for rather than kept up
// to date for every row.
func (m *Model) showHarnessCard(harness Harness) tea.Cmd {
	m.busy = "reading " + harness.displayName() + "…"
	st, server := m.st, m.configServer()
	return func() tea.Msg {
		secrets, err := m.ds.HarnessSecrets(m.ctx, server, harness.ID)
		if err != nil {
			return harnessCardMsg{err: err}
		}
		return harnessCardMsg{title: harness.displayName(), body: harnessCard(st, harness, secrets)}
	}
}

// harnessCardFileLines is how much of a file the card shows before saying how
// much is left. A card is something to glance at; a file long enough to page
// through is one to open in the editor, which f does.
const harnessCardFileLines = 40

// harnessCardLabel is the width of the card's label column, which every value
// on it is lined up against.
const harnessCardLabel = 13

// harnessCard is everything the harness is set to, as one readable block: what
// it is, what it runs, which secret answers each variable it needs, and the
// files it carries.
//
// Nothing here pads inside a style: the card goes into the modal layer, which
// wraps lines too long for it, and a padded label that got wrapped would leave
// its spaces behind on the previous line.
func harnessCard(st *styles, h Harness, secrets []HarnessSecret) string {
	label := func(text string) string {
		return "  " + st.dimText.Render(text) + strings.Repeat(" ", max(harnessCardLabel-2-len(text), 1))
	}
	// A file's contents sit one step in from the path they belong to, so a card
	// with several files reads as a list of files rather than as one block.
	indent := strings.Repeat(" ", harnessCardLabel+2)
	var b strings.Builder

	var role []string
	if h.Default {
		role = append(role, st.chipOn.Render("★ default"))
	}
	if h.BuiltIn {
		role = append(role, st.dimText.Render("built-in"))
	}
	if len(role) > 0 {
		fmt.Fprintln(&b, label("Role"), strings.Join(role, "  "))
	}
	if h.Slug != "" && h.Slug != h.displayName() {
		fmt.Fprintln(&b, label("Run as"), h.Slug)
	}
	if line := harnessSignInLine(st, h.SignIn); line != "" {
		fmt.Fprintln(&b, label("Sign-in"), line)
	}
	fmt.Fprintln(&b, label("ID"), h.ID)
	if h.Bundle != "" {
		fmt.Fprintln(&b, label("Bundle"), h.Bundle)
	}
	if h.Digest != "" {
		fmt.Fprintln(&b, label("Digest"), h.Digest)
	}
	if len(h.Run) > 0 {
		fmt.Fprintln(&b, label("Run"), st.command.Render(strings.Join(h.Run, " ")))
	}
	if len(h.Relaunch) > 0 {
		fmt.Fprintln(&b, label("Relaunch"), st.command.Render(strings.Join(h.Relaunch, " ")))
	}

	name := "Secrets"
	for _, secret := range secrets {
		fmt.Fprintln(&b, label(name), harnessSecretLine(st, secret))
		name = ""
	}
	name = "Files"
	for _, file := range h.Files {
		fmt.Fprintln(&b, label(name), file.Path+st.dimText.Render("  ("+harnessFileDetail(file)+")"))
		name = ""
		for _, line := range harnessFileLines(file) {
			fmt.Fprintln(&b, indent+st.dimText.Render(line))
		}
	}
	if !h.Updated.IsZero() {
		fmt.Fprintln(&b, label("Updated"), h.Updated.Format(time.RFC3339))
	}
	return strings.TrimRight(b.String(), "\n")
}

// harnessSignInLine is whether the harness has the login it needs, and what
// would deliver one it lacks. Empty when the server did not say.
func harnessSignInLine(st *styles, state sandboxcreate.SignInState) string {
	if !state.SignedOut() {
		return state.Label()
	}
	needs := make([]string, 0, len(state.Unmet))
	for _, need := range state.Unmet {
		// Pi and omp take any of some thirty: enough to recognize them by.
		names := summarizeNames(need)
		if len(need) > 1 {
			names = "one of " + names
		}
		needs = append(needs, names)
	}
	line := st.statusWA.Render(state.Label()) + st.dimText.Render(" · needs "+strings.Join(needs, ", and "))
	if state.ClientSignIn && state.MaySignIn {
		line += st.dimText.Render(" · l signs in")
	}
	return line
}

// harnessSecretLine is one environment variable and whatever answers it.
func harnessSecretLine(st *styles, secret HarnessSecret) string {
	var notes []string
	if secret.Required {
		notes = append(notes, "required")
	}
	if secret.OneOf != "" {
		notes = append(notes, "one of "+secret.OneOf)
	}
	if !secret.Declared {
		notes = append(notes, "bound by hand")
	}
	line := secret.Name
	if len(notes) > 0 {
		line += st.dimText.Render(" (" + strings.Join(notes, ", ") + ")")
	}
	if secret.SecretID == "" {
		return line + st.dimText.Render(" → nothing bound")
	}
	var about []string
	if secret.SecretType != "" {
		about = append(about, secret.SecretType)
	}
	if secret.SecretName != "" && secret.SecretName != secret.SecretID {
		about = append(about, secret.SecretName)
	}
	if secret.Anonymous {
		about = append(about, "anonymous")
	}
	line += " → " + secret.SecretID
	if len(about) > 0 {
		line += st.dimText.Render(" (" + strings.Join(about, ", ") + ")")
	}
	return line
}

// harnessFileLines is the file's contents as the card shows them: the first
// screenful, and how much was left.
func harnessFileLines(file HarnessFile) []string {
	if strings.TrimSpace(file.Content) == "" {
		return nil
	}
	lines := strings.Split(strings.TrimRight(file.Content, "\n"), "\n")
	if len(lines) <= harnessCardFileLines {
		return lines
	}
	out := append([]string(nil), lines[:harnessCardFileLines]...)
	return append(out, fmt.Sprintf("… %d more lines — f opens it in your editor", len(lines)-harnessCardFileLines))
}

// ---------------------------------------------------------------------------
// view

// harnessesChrome is what the screen costs in rows before a single harness is
// drawn: the box's two edges, the header and the blank under it, the title bar,
// the blank below the rows, and the message and keys rows.
const harnessesChrome = 8

func (m *Model) viewHarnesses() string {
	m.zones.push(bodyLeft+m.logoColumn(), m.pageBodyTop())
	body := m.harnesses.view(m.st, &m.zones)
	m.zones.pop()
	if m.showLogo() {
		body = lipgloss.JoinHorizontal(lipgloss.Top, m.logo.view(lipgloss.Height(body)), body)
	}
	if m.treeShown() {
		return m.pageFrame(strings.Split(body, "\n"))
	}

	m.zones.push(bodyLeft, headerTop)
	rows := []string{m.viewHeader(m.inner()), ""}
	m.zones.pop()
	rows = append(rows, strings.Split(body, "\n")...)

	m.zones.push(bodyLeft, headerTop+len(rows))
	rows = append(rows, strings.Split(m.viewStatus(), "\n")...)
	m.zones.pop()
	return m.box(rows)
}

// harnessHints is the bottom line here: only the actions the harness under the
// cursor can actually take, the way the discobox list does it.
func (m *Model) harnessHints() []hint {
	var out []hint
	if harness := m.harnesses.current(); harness != nil {
		for _, a := range harnessActions(*harness) {
			if a.enabled {
				out = append(out, keyed(a.key, a.key, a.label))
			}
		}
	}
	if m.manyServers() {
		out = append(out, says("←→ server"))
	}
	return append(out, pressing("Esc back", "esc"))
}

// ---------------------------------------------------------------------------
// exec

// harnessExec hands the terminal to an action that needs a real one: $EDITOR
// on one of a harness's files, and $EDITOR on a tool's config (tools.go).
//
// Bubble Tea releases the terminal — the alternate screen, raw mode, its own
// input reader — for as long as the action runs and takes it back when it
// returns, so both run on the screen the window was started from and the window
// comes back over the top of them.
type harnessExec struct {
	// title names what is taking the terminal, printed at the top of the
	// screen this clears.
	title string
	// ctx is the window's, and the parent of the one the action is given.
	ctx context.Context
	run func(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) error

	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
}

func (c *harnessExec) SetStdin(r io.Reader)  { c.stdin = r }
func (c *harnessExec) SetStdout(w io.Writer) { c.stdout = w }
func (c *harnessExec) SetStderr(w io.Writer) { c.stderr = w }

// Run gives the action a screen of its own.
//
// tea.Exec puts the window back on the primary screen and steps aside, and the
// primary screen still holds whatever was on it before the window opened — the
// shell prompt, the command line, whatever the CLI printed on its way here. The
// action then draws into the middle of all that, which reads as two screens
// drawn over each other. Clearing first is what makes the handover
// look like one.
func (c *harnessExec) Run() error {
	clearScreen(c.stdout, c.title)
	// And ^C has to work while it does.
	//
	// Bubble Tea keeps its SIGINT handler installed while it steps aside —
	// ReleaseTerminal only sets ignoreSignals, so the signal is still delivered
	// to it and then dropped. A registered handler is also what turns off Go's
	// default terminate-on-interrupt. So without this nothing is listening,
	// and ^C during the action does nothing at all.
	//
	// Notifying here puts a second listener on the same signal, which Go
	// delivers to both, and this one cancels the action.
	ctx := c.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	return c.run(ctx, c.stdin, c.stdout, c.stderr)
}

// clearScreen wipes the terminal, its scrollback, and homes the cursor, then
// names what is about to use it.
//
// The scrollback goes too (\x1b[3J). Without it the cleared rows are still
// there to scroll back into, and what a user finds above a fresh action is the
// window that was supposed to have stepped aside.
func clearScreen(out io.Writer, title string) {
	if out == nil {
		return
	}
	fmt.Fprint(out, "\x1b[H\x1b[2J\x1b[3J")
	if title != "" {
		fmt.Fprintf(out, "%s\r\n\r\n", title)
	}
}
