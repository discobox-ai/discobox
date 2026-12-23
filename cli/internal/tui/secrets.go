package tui

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/discobox-ai/discobox/cli/internal/lifetime"
	"github.com/discobox-ai/discobox/cli/internal/refreshcmd"
	"github.com/discobox-ai/discobox/cli/internal/secretenv"
	"github.com/discobox-ai/discobox/cli/internal/termsafe"
	"github.com/discobox-ai/discobox/pkg/secretformat"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/pkg/visibletext"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// The secrets screen: the project's credentials, what stands on them, and what
// is waiting to. It is the operator's side of the credential inbox — the list's
// mark and the workspace's banner answer one discobox's question, and this
// answers "what does this project hold, and who may use it".
//
// It is the harnesses screen's shape on purpose: a list on a function key, one
// letter per action, and every action a call to the same API the `discobox
// secret` commands make. A window that could approve something the CLI could
// not would be a second policy.

// secretsKey opens the screen, after F1 help, F2 the editor and F3 the
// harnesses — the prompt takes every letter, so a screen of its own goes on a
// function key.
const secretsKey = "f4"

// SecretsKeyName is how that key is spelled to the user.
const SecretsKeyName = "F4"

// secretList is the screen's list: the project's secrets and where the cursor
// is in them.
type secretList struct {
	all      []Secret
	bindings []SecretBinding
	cursor   int
	offset   int

	// loaded distinguishes a project with no secrets from a listing that has
	// not landed, which look the same in all and mean opposite things.
	loaded bool

	// refused is which secrets an upstream has rejected, by ID. A credential
	// that does not work is the first thing to know about it on this screen —
	// ahead of what stands on it — because it is the answer to the question
	// that brought somebody here (ADR 0132).
	refused map[string]SecretRejection

	width, height int

	now func() time.Time

	// drawn is which rows the last render put on screen; see zones.go.
	drawn drawn
}

func newSecretList() *secretList { return &secretList{now: time.Now} }

// setAll takes a refreshed listing, keeping the cursor on the secret it was on
// rather than on the row number it was at.
// clear forgets the listing, for a server whose secrets have not been read yet.
func (l *secretList) clear() {
	l.all, l.bindings, l.loaded, l.cursor, l.offset = nil, nil, false, 0, 0
}

func (l *secretList) setAll(all []Secret) {
	l.loaded = true
	var onID string
	if s := l.current(); s != nil {
		onID = s.ID
	}
	l.all = all
	if onID != "" {
		for i := range l.all {
			if l.all[i].ID == onID {
				l.cursor = i
				break
			}
		}
	}
	l.clamp()
}

// setRefused takes the credentials an upstream has refused, so the rows can say
// which of them does not work.
func (l *secretList) setRefused(rejections []SecretRejection) {
	refused := make(map[string]SecretRejection, len(rejections))
	for _, rejection := range rejections {
		if _, seen := refused[rejection.SecretID]; !seen {
			refused[rejection.SecretID] = rejection
		}
	}
	l.refused = refused
}

// setBindings takes the project's bindings, which the rows count and the
// bindings dialog reads. They are listed for the project rather than per row:
// one read answers every row, and a count per row would be a call per row.
func (l *secretList) setBindings(bindings []SecretBinding) {
	l.bindings = bindings
}

// binding is one of the project's bindings, by its ID.
func (l *secretList) binding(id string) (SecretBinding, bool) {
	for _, b := range l.bindings {
		if b.ID == id {
			return b, true
		}
	}
	return SecretBinding{}, false
}

// bindingsFor is the live bindings of one secret. One that has lapsed is gone
// at the server's next sweep, and until then it carries nothing, so it is not
// listed: a list of what may use a credential is what may use it now.
func (l *secretList) bindingsFor(secretID string) []SecretBinding {
	now := l.now()
	var live []SecretBinding
	for _, b := range l.bindings {
		if b.SecretID == secretID && bindingLive(b, now) {
			live = append(live, b)
		}
	}
	return live
}

// liveBindings counts the bindings still standing on a secret. It is counted
// when drawn rather than when the listing lands: a binding lapses between
// reads, and a count taken at the read would go on saying a credential is in
// use after nothing may use it.
func (l *secretList) liveBindings(secretID string) int {
	return len(l.bindingsFor(secretID))
}

// bindingLive is whether a binding still carries anything: it never expires,
// or has not yet.
func bindingLive(b SecretBinding, now time.Time) bool {
	return b.Expires.IsZero() || b.Expires.After(now)
}

func (l *secretList) current() *Secret {
	if l.cursor < 0 || l.cursor >= len(l.all) {
		return nil
	}
	return &l.all[l.cursor]
}

func (l *secretList) move(delta int) {
	l.cursor += delta
	l.clamp()
}

func (l *secretList) moveTo(i int) {
	l.cursor = i
	l.clamp()
}

func (l *secretList) clamp() {
	if l.cursor >= len(l.all) {
		l.cursor = len(l.all) - 1
	}
	if l.cursor < 0 {
		l.cursor = 0
	}
	if l.height <= 0 {
		l.offset = 0
		return
	}
	if l.cursor < l.offset {
		l.offset = l.cursor
	}
	if l.cursor >= l.offset+l.height {
		l.offset = l.cursor - l.height + 1
	}
	// A window that grew shows the rows it now has room for, rather than
	// staying scrolled past them.
	if l.offset > len(l.all)-l.height {
		l.offset = len(l.all) - l.height
	}
	if l.offset < 0 {
		l.offset = 0
	}
}

func (l *secretList) view(st *styles, z *zones, focused bool) string {
	titleStyle := st.titleList
	if !focused {
		titleStyle = st.titleDim
	}
	blank := strings.Repeat(" ", max(l.width, 0))
	out := []string{renderTitle(titleStyle, "Secrets", plural(len(l.all), "secret", "secrets"), l.width)}

	body := make([]string, 0, l.height)
	if len(l.all) == 0 {
		body = append(body, st.dimText.Render(pad("  no secrets in this project yet — n stores one", l.width)))
	}
	l.drawn = drawn{top: len(out), first: l.offset}
	for i := l.offset; i < len(l.all) && len(body) < l.height; i++ {
		body = append(body, l.row(st, l.all[i], i, focused))
		l.drawn.count++
	}
	for len(body) < l.height {
		body = append(body, blank)
	}
	block := append(out, body...)
	z.markList(hitSecretRow, l.drawn, l.width, len(block))
	return lipgloss.JoinVertical(lipgloss.Left, block...)
}

// row draws one secret: what it is called, where it may be sent, and what
// stands on it. Columns drop off the right end as the terminal narrows; the
// name never goes.
//
// Its kind and its binding limit are not here. They are facts about a credential
// rather than ways to tell two of them apart, and a row carrying every field
// is a row nobody reads — Enter opens the secret, and they are there.
func (l *secretList) row(st *styles, s Secret, i int, focused bool) string {
	atCursor := i == l.cursor && focused

	tail := ""
	addCol := func(text string, w int) {
		if l.width-lipgloss.Width(tail)-w < 20 {
			return
		}
		tail += padANSI(text, w)
	}

	// Its routes, which are the whole of what limits where this credential
	// may travel. One with none says so rather than showing a blank: blank
	// reads as "not loaded", and this is a fact about the secret.
	where := routesText(s.Routes)
	whereStyle := st.name
	if len(s.Routes) == 0 {
		where, whereStyle = "sent nowhere", st.dimText
	}
	addCol(whereStyle.Render(pad(where, 22)), 23)
	bindings := "—"
	bindingStyle := st.dimText
	if n := l.liveBindings(s.ID); n > 0 {
		bindings, bindingStyle = plural(n, "binding", "bindings"), st.statusOK
	}
	if _, refused := l.refused[s.ID]; refused {
		// What stands on a credential matters less than whether it works. A
		// row saying "2 bindings" about a credential the upstream refuses is
		// answering a question nobody is asking.
		bindings, bindingStyle = "refused", st.statusER
	}
	addCol("  "+bindingStyle.Render(pad(bindings, 10)), 13)
	addCol(st.dimText.Render(pad(secretAge(s, l.now()), 8)), 9)

	marker := "  "
	if atCursor {
		marker = st.key.Render("❯") + " "
	}
	nameW := max(l.width-lipgloss.Width(marker)-lipgloss.Width(tail), 4)
	nameStyle := st.name
	if atCursor {
		nameStyle = st.cursorName
	}
	line := padANSI(marker+padANSI(nameStyle.Render(truncate(s.Name, nameW)), nameW)+tail, l.width)
	if atCursor {
		return highlight(st, line, colHighlightBG)
	}
	return line
}

// secretAge is the age column, the same shape the other screens use.
func secretAge(s Secret, now time.Time) string {
	return ago(s.Updated, now)
}

// bindingLimit is a secret's ceiling on binding lifetimes, said in the words it was
// chosen in — a limit set as "1 month" reads back as one, not as 720h — since
// the same limit is read on the credential dialog through the same package.
// Zero is not absence: it is the answer "no limit", so it is spelled "forever"
// rather than borrowing shortDuration's "never", which would read as the
// opposite of what it means.
func bindingLimit(d time.Duration) string {
	return lifetime.Label(d)
}

// shortDuration renders the time left on a binding the way a column has room
// for: "1h", "30m", "never" for one that does not expire. It is for countdowns,
// not for a lifetime somebody chose — those are bindingLimit's.
func shortDuration(d time.Duration) string {
	switch {
	case d <= 0:
		return "never"
	case d >= time.Hour:
		return itoa(int(d/time.Hour)) + "h"
	case d >= time.Minute:
		return itoa(int(d/time.Minute)) + "m"
	default:
		return itoa(int(d/time.Second)) + "s"
	}
}

// ---------------------------------------------------------------------------
// the screen

type secretsLoadedListMsg struct {
	// server is the server the listing was read from; see harnessesLoadedMsg.
	server   string
	secrets  []Secret
	bindings []SecretBinding
	err      error
}

// secretsTable is which of the screen's tables has the keys: they are one
// screen read downwards, in this order.
type secretsTable int

const (
	tableSecrets secretsTable = iota
	tableRequests
)

// secretActionMsg carries a completed action back into the update loop, so the
// listing is re-read from one place however the action was started.
type secretActionMsg struct {
	did string
	err error
	// after is where a finished action goes on to, for one started from a
	// card that should come back. Nil leaves the screen.
	after func() tea.Cmd
}

func (m *Model) loadSecrets() tea.Cmd {
	server := m.configServer()
	return func() tea.Msg {
		secrets, err := m.ds.Secrets(m.ctx, server)
		if err != nil {
			return secretsLoadedListMsg{server: server, err: err}
		}
		bindings, err := m.ds.Bindings(m.ctx, server, BindingFilter{})
		if err != nil {
			return secretsLoadedListMsg{server: server, err: err}
		}
		return secretsLoadedListMsg{server: server, secrets: secrets, bindings: bindings}
	}
}

func (m *Model) openSecrets() tea.Cmd {
	m.recordConsoleUse("credentials")
	m.secretsOpen = true
	m.optionsOpen = false
	m.harnessesOpen = false
	m.poolsOpen = false
	m.layout()
	return m.loadSecrets()
}

func (m *Model) closeSecrets() {
	m.secretsOpen = false
	m.layout()
}

func (m *Model) secretsLoaded(msg secretsLoadedListMsg) tea.Cmd {
	if m.session.serverName(msg.server) != m.configServer() {
		// Read for a server the header has since moved off; see
		// harnessesLoaded.
		return nil
	}
	if msg.err != nil {
		return m.report(true, "cannot read secrets: %v", msg.err)
	}
	m.secrets.setAll(msg.secrets)
	m.secrets.setBindings(msg.bindings)
	m.layout()
	return nil
}

// updateSecrets handles the screen. A letter is a command here, the way it is
// on the discobox list.
func (m *Model) updateSecrets(msg tea.KeyPressMsg) tea.Cmd {
	// What both tables answer to.
	switch keyName(msg) {
	case "esc", "q":
		m.closeSecrets()
		return nil
	case "tab":
		m.table = m.nextTable()
		return nil
	case "?":
		m.dialog = m.helpDialog()
		return nil
	case "r":
		return tea.Batch(m.loadSecrets(), m.loadCredentialRequests(), status("refreshing"))
	case "left", "right":
		// The header's server, as on the harnesses screen.
		return m.cycleServer(serverStep(msg))
	case credentialsKey:
		return m.openWaitingRequest()
	}
	switch m.table {
	case tableRequests:
		return m.updateRequestTable(msg)
	}
	switch keyName(msg) {
	case "down", "j":
		// Off the bottom of the secrets is the requests table, the way off the
		// bottom of the discobox list is the prompt: the tables are one screen
		// read downwards, not two panes to be switched between.
		if below := m.tableBelow(tableSecrets); m.secrets.cursor >= len(m.secrets.all)-1 && below != tableSecrets {
			m.table = below
			return nil
		}
		m.secrets.move(1)
	case "up", "k":
		m.secrets.move(-1)
	case "pgdown":
		m.secrets.move(m.secrets.height)
	case "pgup":
		m.secrets.move(-m.secrets.height)
	case "home", "g":
		m.secrets.moveTo(0)
	case "end", "G":
		m.secrets.moveTo(len(m.secrets.all) - 1)
	case "n":
		return m.newSecretForm()
	case "h":
		return m.loadBindingHistory()
	case "enter", "v":
		return m.showBindings()
	case "e":
		if secret := m.secrets.current(); secret != nil {
			return m.editSecretForm(m.configServer(), *secret)
		}
		return nil
	case "d":
		return m.confirmDeleteSecret()
	case bindingCreateKey:
		return m.askForBinding()
	}
	return nil
}

// updateRequestTable handles the lower table: moving in it, and answering the
// request under the cursor.
func (m *Model) updateRequestTable(msg tea.KeyPressMsg) tea.Cmd {
	switch keyName(msg) {
	case "up", "k":
		// Off the top is the secrets, which is where the answer comes from.
		if m.requestRows.cursor <= 0 {
			m.table = tableSecrets
			return nil
		}
		m.requestRows.move(-1)
	case "down", "j":
		m.requestRows.move(1)
	case "pgup":
		m.requestRows.move(-m.requestRows.height)
	case "pgdown":
		m.requestRows.move(m.requestRows.height)
	case "home", "g":
		m.requestRows.moveTo(0)
	case "end", "G":
		m.requestRows.moveTo(len(m.requestRows.all) - 1)
	case "enter", "v":
		if req := m.requestRows.current(); req != nil {
			return m.openCredentialRequest(*req)
		}
	}
	return nil
}

// tableBelow is the table ↓ leaves from's last row for: the requests when
// there is one to land on, or from itself when there is none. An empty table
// says so in a line and has nothing to put a cursor on.
func (m *Model) tableBelow(from secretsTable) secretsTable {
	if from == tableSecrets && len(m.requestRows.all) > 0 {
		return tableRequests
	}
	return from
}

// nextTable is where Tab goes: down to the requests when there are any, and
// round to the secrets.
func (m *Model) nextTable() secretsTable {
	if below := m.tableBelow(m.table); below != m.table {
		return below
	}
	return tableSecrets
}

// tableName is a table as the key line names it.
func tableName(t secretsTable) string {
	if t == tableRequests {
		return "requests"
	}
	return "secrets"
}

// bindingCreateKey binds the secret under the cursor by hand: the binding an
// operator makes because they already know the answer, rather than waiting for
// an agent to ask and answering then.
const bindingCreateKey = "b"

// askForBinding opens the binding as one form: what it is on, what for, as
// which variable, where it may be sent, and for how long, read against each
// other on one card. The rows a given answer makes irrelevant are taken away
// rather than asked.
func (m *Model) askForBinding() tea.Cmd {
	secret := m.secrets.current()
	if secret == nil {
		return nil
	}
	targets := []choice{{key: BindingProject, label: "every discobox in this project",
		hint: "the widest of the three: anything the project runs gets the credential"}}
	if len(m.harnesses.all) > 0 {
		targets = append(targets, choice{key: BindingHarnessConfig, label: "one harness",
			hint: "every discobox running that harness gets the credential"})
	}
	// A binding names a discobox on the secret's own server: one on another
	// server is not one this secret can ever reach.
	var boxes []choice
	for _, box := range m.list.all {
		if m.session.serverName(box.Server) == m.configServer() {
			boxes = append(boxes, choice{key: box.ID, label: box.Name, hint: box.ID})
		}
	}
	if len(boxes) > 0 {
		targets = append(targets, choice{key: BindingSandbox, label: "one discobox",
			hint: "the narrowest, and what approving a request makes"})
	}

	harnesses := make([]choice, 0, len(m.harnesses.all))
	for _, h := range m.harnesses.all {
		harnesses = append(harnesses, choice{key: h.ID, label: h.Name, hint: h.ID})
	}

	const who, what, where = "what gets it", "what it is for", "where, and for how long"
	uses := func(f *form) bool { return f.chosen("purpose") != "delegate" }
	envVar := textRow("envVar", "as variable", "e.g. GITHUB_TOKEN", secretenv.Name(secret.Name))
	envVar.section = what
	envVar.hint = "the environment variable the discobox finds the credential's sentinel in; one variable holds one credential"
	rows := []formRow{
		withSection(who, pickRow("target", "bound to", targets...)),
		unless(withSection(who, pickRow("harness", "harness", harnesses...)),
			func(f *form) bool { return f.chosen("target") == BindingHarnessConfig }),
		unless(withSection(who, pickRow("sandbox", "discobox", boxes...)),
			func(f *form) bool { return f.chosen("target") == BindingSandbox }),
		withSection(what, pickRow("purpose", "purpose",
			choice{key: "use", label: "to use it", hint: "the discobox finds a sentinel for it in the variable below"},
			choice{key: "delegate", label: "to give it on", hint: "the discobox may bind it to the discoboxes it leads, and never uses it itself"},
			choice{key: "both", label: "to use it and give it on", hint: "both of the above"})),
		unless(envVar, uses),
	}

	routes := secretRouteRows(where, nil)
	for i := range routes {
		routes[i].hint = "narrows where the secret's own routes send it, for this binding alone · empty keeps the secret's: " + routesText(secret.Routes)
	}
	ttl := ttlRows("ttl", "lifetime", where, "never expires", lifetime.Presets, int64(secret.MaxTTL/time.Second))
	lasts := "it never expires: a credential nobody has to think about again, and one nothing takes away"
	if secret.MaxTTL > 0 {
		lasts = "this credential allows at most " + bindingLimit(secret.MaxTTL) + ", so it cannot be bound forever"
	}
	ttl[0].hint, ttl[1].hint = lasts, lasts

	rows = append(rows, routes...)
	rows = append(rows, ttl...)

	secretID, secretName := secret.ID, secret.Name
	d := formDialog("Bind "+secret.Name, newForm(rows...), func(f *form) tea.Cmd {
		seconds, ok := ttlSeconds(f, "ttl")
		if !ok {
			f.err = "a lifetime is 1h, 90m, 3d, 2w, 1mo, or forever"
			return nil
		}
		routes, why := formRoutes(f)
		if why != "" {
			f.err = why
			return nil
		}
		purpose := f.chosen("purpose")
		binding := NewBinding{
			SecretID:   secretID,
			TargetKind: f.chosen("target"),
			Use:        purpose != "delegate",
			Delegate:   purpose != "use",
			Routes:     routes,
			TTLSeconds: seconds,
		}
		if binding.Use {
			binding.EnvVar = strings.TrimSpace(f.value("envVar"))
			if binding.EnvVar == "" {
				f.err = "a credential to use needs a variable to be found in"
				return nil
			}
		}
		switch binding.TargetKind {
		case BindingHarnessConfig:
			binding.TargetID = f.chosen("harness")
		case BindingSandbox:
			binding.TargetID = f.chosen("sandbox")
		}
		return m.makeBinding(secretName, binding)
	})
	d.sections = []section{{lines: []line{
		{text: "a binding hands this credential over before anything asks for it", tone: toneDim},
	}}}
	d.keys = []hint{says("↑↓ moves"), says("←→ chooses"), pressing("enter binds", "enter"), pressing("esc leaves the secret alone", "esc")}
	m.dialog = d
	return nil
}

// withSection and withWhen keep the picker rows above readable as a list.
func withSection(label string, row formRow) formRow {
	row.section = label
	return row
}

// unless is a row that only applies under a condition, and is not drawn when
// it does not (form.hidden).
func unless(row formRow, when func(f *form) bool) formRow {
	row.when = when
	return row
}

func (m *Model) makeBinding(secretName string, binding NewBinding) tea.Cmd {
	m.dialog = statusDialog("Secrets", "binding…")
	server := m.configServer()
	return func() tea.Msg {
		_, err := m.ds.CreateBinding(m.ctx, server, binding)
		did := "bound " + secretName
		if binding.Use {
			did += " as " + binding.EnvVar
		}
		return secretActionMsg{did: did, err: err}
	}
}

// openWaitingRequest answers a request from here, where there is no discobox
// under the cursor to take it from: the oldest one waiting on the server this
// screen shows, including the ones no discobox owns. Only that server's,
// because its secrets are the only ones that can answer it.
func (m *Model) openWaitingRequest() tea.Cmd {
	var oldest *CredentialRequest
	for i := range m.requestRows.all {
		if oldest == nil || m.requestRows.all[i].Created.Before(oldest.Created) {
			oldest = &m.requestRows.all[i]
		}
	}
	if oldest == nil {
		return m.report(false, "nothing is waiting")
	}
	return m.openCredentialRequest(*oldest)
}

// showBindings lists what stands on the secret under the cursor, and lets one
// be taken back. Unbinding is immediate — the credential stops resolving — so
// the row says what each binding covers before it offers to.
func (m *Model) showBindings() tea.Cmd {
	secret := m.secrets.current()
	if secret == nil {
		return nil
	}
	bindings := m.secrets.bindingsFor(secret.ID)
	// Making one is the first row, so a secret with no bindings is not a dead
	// end: this is where somebody looking at a credential decides who gets
	// it, and being told to go and use another command is not deciding.
	items := make([]action, 0, len(bindings)+1)
	items = append(items, action{
		key:     bindingCreateItem,
		press:   bindingCreateKey,
		label:   "Bind this secret…",
		detail:  "hand it over before anything asks",
		enabled: true,
	})
	for _, b := range bindings {
		items = append(items, action{
			key:     b.ID,
			label:   bindingLabel(b),
			detail:  m.bindingDetail(b, m.secrets.now()),
			enabled: true,
		})
	}
	// What the credential is, before what may use it. For an OAuth credential
	// that is most of what there is to know about it — where it renews, what
	// the grant may do, and when the access token goes stale — and none of it
	// is the credential.
	answer := "nothing is bound to it"
	if len(bindings) > 0 {
		answer = plural(len(bindings), "binding stands on it", "bindings stand on it")
	}
	// Enter reads, x takes back. The other way round put unbinding a credential
	// one keystroke from looking at one, on the key that means "open this"
	// everywhere else in the window.
	d := actionsDialog(secret.Name, "", items, func(result string) tea.Cmd {
		if result == bindingCreateItem {
			return m.askForBinding()
		}
		binding, ok := m.secrets.binding(result)
		if !ok {
			return m.report(true, "that binding is no longer there")
		}
		return m.reviewBinding(secret.Name, binding, m.showBindings)
	})
	d.titleRight = secretAge(*secret, m.secrets.now())
	d.sections = describeSecret(*secret, m.secrets.now())
	d.answerLabel = answer
	d.keys = []hint{pressing("enter reads", "enter"), keyed(unbindKey, unbindKey, "unbinds"), pressing("esc leaves them alone", "esc")}
	d.altKey = unbindKey
	d.alt = func(bindingID string) tea.Cmd {
		if bindingID == bindingCreateItem {
			return nil
		}
		binding, _ := m.secrets.binding(bindingID)
		return m.confirmUnbind(secret.Name, binding, m.showBindings, nil)
	}
	m.dialog = d
	return nil
}

// describeSecret is what a credential is, in the words that can be shown. The
// value is never among them; for an OAuth credential the renewal material is
// not either, and what is left — where it renews, whose OAuth grant it is, what it
// may do, when it goes stale — is the part somebody managing it needs.
func describeSecret(secret Secret, now time.Time) []section {
	limit := "none — bindings of it may last forever"
	if secret.MaxTTL > 0 {
		limit = "at most " + bindingLimit(secret.MaxTTL)
	}
	credential := section{label: "the credential", fields: []field{
		{label: "kind", value: secret.Type},
		{label: "binding limit", value: limit},
	}}
	// Where it may be sent, whoever holds it (ADR 26-10-27-880 §4). None is
	// nowhere, and says so: a credential no request may carry.
	if len(secret.Routes) == 0 {
		credential.fields = append(credential.fields, field{label: "may be sent to", value: "nowhere — it has no routes", tone: toneAlert})
	}
	for i, route := range secret.Routes {
		label := "route"
		if i > 0 {
			label = "or route"
		}
		value, tone := secretroute.Format(route), toneDim
		if len(route.Hosts) == 0 {
			value, tone = "nowhere", toneAlert
		}
		credential.fields = append(credential.fields, field{label: label, value: value, tone: tone})
		if warning := secretroute.MethodWarning(route); warning != "" {
			credential.fields = append(credential.fields, field{value: warning, tone: toneWarn})
		}
	}
	// How the value is renewed, for a token that has a lifetime
	// (ADR 26-09-25-122).
	if len(secret.RefreshCommand) > 0 {
		credential.fields = append(credential.fields, field{label: "renewed by", value: refreshcmd.Display(secret.RefreshCommand), tone: toneAccent})
	}
	if secret.ValueTTL > 0 {
		credential.fields = append(credential.fields, field{label: "a value lasts", value: lifetime.Label(secret.ValueTTL)})
	}
	// What stands in for it inside a discobox. A chosen shape is said as one,
	// since it is the one that outlives a new value.
	if secret.Format != "" {
		f := field{label: "sentinels look like", value: termsafe.EscapeHidden(secret.Format) + " · read from the value", tone: toneDim}
		if secret.FormatSet {
			f = field{label: "sentinels look like", value: termsafe.EscapeHidden(secret.Format) + " · set", tone: toneAccent}
		}
		credential.fields = append(credential.fields, f)
	}
	if !secret.StaleAt.IsZero() {
		stale := "stale " + ago(secret.StaleAt, now) + "; renewed when next needed"
		if secret.StaleAt.After(now) {
			stale = "stale at " + secret.StaleAt.Local().Format("15:04")
		}
		credential.fields = append(credential.fields, field{label: "value", value: stale, tone: toneDim})
	}
	if plan := secret.Plan; plan != nil && len(plan.Windows) > 0 {
		credential.fields = append(credential.fields, planField(*plan, now))
	}
	if secret.OAuth == nil {
		return []section{credential}
	}

	oauth := section{label: "oauth"}
	add := func(label, value string) {
		if value != "" {
			oauth.fields = append(oauth.fields, field{label: label, value: value})
		}
	}
	add("renews at", secret.OAuth.TokenURL)
	add("client", secret.OAuth.ClientID)
	add("may do", strings.Join(secret.OAuth.Scopes, " "))
	add("plan", secret.OAuth.SubscriptionType)
	if !secret.OAuth.AccessTokenExpiresAt.IsZero() {
		oauth.fields = append(oauth.fields, field{label: "token stale", value: accessTokenExpiry(secret.OAuth.AccessTokenExpiresAt, now)})
	}
	if !secret.OAuth.Refreshable {
		// The one thing worth saying loudly about an oauth credential: it
		// cannot renew, so it will expire and stay expired.
		oauth.lines = append(oauth.lines, line{text: "⚠ cannot renew itself: no refresh token or nowhere to spend it", tone: toneAlert})
	}
	return []section{credential, oauth}
}

// accessTokenExpiry says when the access token goes stale, and whether it
// already has — the control plane refreshes it on the way past, so a stale one
// is ordinary rather than broken.
func accessTokenExpiry(at, now time.Time) string {
	if left := lifetime.Left(at, now); left > 0 {
		return "in " + shortDuration(left)
	}
	return "expired " + ago(at, now) + ", renewed on next use"
}

// bindingCreateItem is the row that starts a binding from inside the bindings
// list, which is where somebody is already looking at what may use a secret.
const bindingCreateItem = "binding:new"

// unbindKey takes the highlighted binding back from the review list.
const unbindKey = "x"

// bindingTarget is what a binding is on, as it is said to a person: the
// project, a harness by name, or a discobox by name. The wire word for a
// harness is harnessConfig, because that is the resource; a person calls it
// the harness, and a window that says both teaches two names for one thing.
func (m *Model) bindingTarget(b SecretBinding) string {
	switch b.TargetKind {
	case BindingProject:
		return "every discobox in the project"
	case BindingHarnessConfig:
		for _, h := range m.harnesses.all {
			if h.ID == b.TargetID {
				return "harness " + h.Name
			}
		}
		return "harness " + b.TargetID
	case BindingSandbox:
		for _, box := range m.list.all {
			if box.ID == b.TargetID {
				return "discobox " + box.Name
			}
		}
		return "discobox " + b.TargetID
	}
	return b.TargetKind + " " + b.TargetID
}

// bindingLabel is what a binding's row is named by: the variable it is in,
// which is what two bindings of one secret differ by most often, or that it
// is only given on.
func bindingLabel(b SecretBinding) string {
	switch {
	case b.Use && b.Delegate:
		return b.EnvVar + ", and given on"
	case b.Use && b.RawDelivery != "":
		return b.EnvVar + ", the value itself"
	case b.Use:
		return b.EnvVar
	default:
		return "given on"
	}
}

// bindingDetail is the rest of the row: what it is on, where it may be sent,
// and how long it has left.
func (m *Model) bindingDetail(b SecretBinding, now time.Time) string {
	parts := []string{m.bindingTarget(b)}
	if len(b.Routes) > 0 {
		parts = append(parts, "to "+routesText(b.Routes))
	}
	if b.ParentID != "" {
		parts = append(parts, "handed on")
	}
	return strings.Join(append(parts, bindingExpiry(b, now)), " · ")
}

// reviewBinding is the binding read in full: what it is on, where it may go,
// who made it, and how long it lasts. back is the list it was opened from.
func (m *Model) reviewBinding(secretName string, b SecretBinding, back func() tea.Cmd) tea.Cmd {
	where, tone := "where the secret's routes send it", toneDim
	if len(b.Routes) > 0 {
		where, tone = routeRows(b.Routes)+"\n(within the secret's routes)", toneAccent
	}
	covers := section{label: "the binding", fields: []field{
		{label: "secret", value: secretName, tone: toneAccent},
		{label: "bound to", value: m.bindingTarget(b)},
	}}
	if b.Use {
		if b.SSHIdentity {
			covers.fields = append(covers.fields, field{label: "delivery", value: "SSH key, used by the pool", tone: toneAccent})
		} else {
			covers.fields = append(covers.fields, field{label: "as variable", value: b.EnvVar, tone: toneAccent})
		}
	}
	if b.RawDelivery != "" {
		covers.fields = append(covers.fields, field{label: "hands over", value: rawDeliveryText(b.RawDelivery), tone: toneAccent})
	}
	if b.Delegate {
		covers.fields = append(covers.fields, field{label: "purpose", value: delegationPurpose, tone: toneAccent})
	}
	covers.fields = append(covers.fields, field{label: "may go to", value: where, tone: tone})
	if b.ParentID != "" {
		covers.fields = append(covers.fields, field{label: "handed on under", value: b.ParentID, tone: toneDim})
	}
	if b.CreatedBy != "" {
		covers.fields = append(covers.fields, field{label: "bound by", value: b.CreatedBy})
	}
	covers.fields = append(covers.fields, field{label: "expires", value: bindingLifeLeft(b, m.secrets.now())})

	d := actionsDialog("Binding", "", nil, func(string) tea.Cmd { return back() })
	d.titleRight = b.ID
	d.sections = []section{covers}
	d.wrapDetails = true
	d.keys = []hint{pressing("esc goes back", "esc")}
	// Back to the bindings you were reading, not to the list behind them. The
	// common next move after reading one is reading the next, or taking this
	// one back, and both are in the list this came from.
	d.onCancel = back
	m.dialog = d
	return nil
}

// confirmUnbind asks before taking a binding back, and says what stops
// working. back is the list the question was asked from, which No returns to,
// and after where a finished unbind goes on to (secretActionMsg.after).
func (m *Model) confirmUnbind(secretName string, b SecretBinding, back, after func() tea.Cmd) tea.Cmd {
	d := confirmDialog("Unbind", "", func(string) tea.Cmd { return m.unbind(b.ID, after) })
	d.titleRight = b.ID
	stops := line{text: "the credential stops resolving at once, wherever it is being used", tone: toneAlert}
	if !b.Use {
		stops = line{text: "it can no longer be given on, and what was given on under it goes too", tone: toneAlert}
	}
	fields := []field{
		{label: "secret", value: secretName, tone: toneAccent},
		{label: "bound to", value: m.bindingTarget(b)},
	}
	if b.Use {
		if b.SSHIdentity {
			fields = append(fields, field{label: "delivery", value: "SSH key, used by the pool"})
		} else {
			fields = append(fields, field{label: "as variable", value: b.EnvVar})
		}
	}
	d.sections = []section{{
		label:  "what goes",
		fields: fields,
		lines: []line{
			stops,
			{text: "the request that produced it stays approved, because it is history", tone: toneDim},
		},
	}}
	d.answerLabel = "take this binding back?"
	d.defaultNo = true
	// No goes back to the bindings, the way leaving a binding you were
	// reading does: a question answered "not that one" should leave you where
	// the question was asked, not on the screen behind it.
	d.onCancel = back
	m.dialog = d
	return nil
}

// bindingLifeLeft is how long a binding has, for a field already labeled with
// what it is: "expires  expires in 47m" is the row's phrasing put under the
// row's own heading.
func bindingLifeLeft(b SecretBinding, now time.Time) string {
	if b.Expires.IsZero() {
		return "never"
	}
	if left := lifetime.Left(b.Expires, now); left > 0 {
		return "in " + shortDuration(left)
	}
	return "expired"
}

func bindingExpiry(b SecretBinding, now time.Time) string {
	if b.Expires.IsZero() {
		return "never expires"
	}
	if left := lifetime.Left(b.Expires, now); left > 0 {
		return "expires in " + shortDuration(left)
	}
	return "expired"
}

func (m *Model) unbind(bindingID string, after func() tea.Cmd) tea.Cmd {
	m.dialog = statusDialog("Secrets", "unbinding…")
	server := m.configServer()
	return func() tea.Msg {
		handedOn, err := m.ds.DeleteBinding(m.ctx, server, bindingID)
		did := "unbound"
		if handedOn > 0 {
			did += ", and " + plural(handedOn, "binding", "bindings") + " handed on under it"
		}
		return secretActionMsg{did: did, err: err, after: after}
	}
}

// A lifetime is asked as the answers people actually give, with a way out to
// any other: an hour, a day, a week, a month, forever, or one typed in behind
// "custom". Seconds alone was a field nobody could answer without arithmetic,
// and 604800 is not a week to anyone reading it back.
//
// The presets and their spelling come from the lifetime package, which is also
// what the `discobox secret` flags parse: a window offering a month that the
// flags could not express would be a second vocabulary for one decision.
//
// The presets are the picker's keys — a lifetime in seconds — so reading one
// back is parsing what was chosen rather than remembering which index meant
// what.
const (
	ttlNever  = "0"
	ttlCustom = "custom"
)

// ttlDefault is what a new credential limits its bindings to when nobody says
// otherwise: nothing. A limit is a decision about how long consent may last,
// and a default one is a decision nobody made — it expires bindings mid-task,
// in a place far from this form, and teaches people to bind again rather than to
// pick a limit. The row is right here, on the card, for whoever wants one.
const ttlDefault = ttlNever

// ttlRows is a lifetime as two rows: the presets, and the seconds behind
// custom. The second only applies while the first is on custom, so the number
// is there to be edited when it is wanted and out of the way when it is not.
func ttlRows(key, label, section, forever string, presets []time.Duration, seconds int64) []formRow {
	choices := make([]choice, 0, len(presets)+1)
	for _, d := range presets {
		// Forever is named by the caller: on a binding it never expires, and on
		// a credential's ceiling it is no limit — the same zero, saying two
		// different things about two different fields.
		name := lifetime.Label(d)
		if d == lifetime.Forever {
			name = forever
		}
		choices = append(choices, choice{key: itoa(int(lifetime.Seconds(d))), label: name})
	}
	choices = append(choices, choice{key: ttlCustom, label: "custom…"})

	pick := pickRow(key, label, choices...)
	pick.section = section
	pick.at = len(pick.choices) - 1
	for i, c := range pick.choices {
		if c.key == itoa(int(seconds)) {
			pick.at = i
		}
	}
	// The typed row reads as a continuation of the picker above it rather than
	// as a second field with the same name.
	custom := textRow(key+"Custom", "…how long", "e.g. 90m, 3d, 6mo", lifetime.Label(time.Duration(seconds)*time.Second))
	custom.section = section
	custom.when = func(f *form) bool { return f.chosen(key) == ttlCustom }
	return []formRow{pick, custom}
}

// defaultValueLifetime is what a value got from a command lasts when nobody
// chooses otherwise, as the server gives one (model.DefaultRefreshTTL).
const defaultValueLifetime = 5 * time.Minute

// valueLifetimes are the lifetimes a token's value is offered: a value got from
// a command is short-lived by assumption, so these are minutes and hours, not
// the days and months a binding is given (ADR 26-09-25-122 §1).
var valueLifetimes = []time.Duration{5 * time.Minute, 15 * time.Minute, time.Hour, 8 * time.Hour, lifetime.Day, lifetime.Forever}

// ttlSeconds reads a lifetime back off the two rows, refusing what is not a
// lifetime rather than quietly meaning something else. The typed row takes
// anything the flags take — 90m, 3d, 6mo, forever, or a bare number of seconds.
func ttlSeconds(f *form, key string) (int64, bool) {
	chosen := f.chosen(key)
	if chosen != ttlCustom {
		seconds, err := strconv.ParseInt(chosen, 10, 64)
		return seconds, err == nil
	}
	d, err := lifetime.Parse(f.value(key + "Custom"))
	if err != nil {
		return 0, false
	}
	return lifetime.Seconds(d), true
}

// secretForm is a credential on one card: the same rows for storing a new one
// and for editing what an existing one says about itself.
//
// Everything an OAuth credential needs is on the card from the start, dim and
// stepped over until the kind calls for it, so choosing "an OAuth credential"
// reveals nothing that was not already visible as something it would want. The
// difference is not cosmetic: an access token stored as a token expires and
// stays expired, while an oauth secret is refreshed server-side as it ages out
// (ADR 0011), and the four rows that make that possible are the reason.
//
// On an existing secret the rows that cannot change are the same rows again,
// locked: what the credential is, said in the place the form would have asked
// for it. Only the routes and the binding limit are editable, because they are
// the only two the server takes — and the value is not among them, since
// nothing here can read one back.
//
// routes are the routes the card opens on: an existing secret's own, or the
// ones a request asks for.
func secretForm(existing *Secret, routes []secretroute.Route) *form {
	const what, value = "the credential", "what it is"
	editing := existing != nil
	oauth := func(f *form) bool { return f.chosen("kind") == "oauth" }
	token := func(f *form) bool { return !oauth(f) }

	name := textRow("name", "name", "e.g. github", "")
	name.section = what
	name.hint = "how you pick it out when a request asks for a credential"
	name.required = "a secret needs a name"

	// The kind is the one thing an existing credential cannot be told. A token
	// and an oauth credential are stored and renewed differently, and the
	// server has no answer for a secret that changes from one to the other:
	// that is a new credential, and deleting the old one is somebody's decision
	// rather than a side effect of an edit.

	kind := pickRow("kind", "kind",
		choice{key: "token", label: "a token", hint: "one opaque string, however it is presented"},
		choice{key: "oauth", label: "an OAuth credential", hint: "renews itself: an access token, a refresh token, and where to spend it"})
	kind.section = what

	routeRows := secretRouteRows(what, routes)

	// The shape of the sentinels that stand in for it, for a client that
	// checks a key's prefix. Empty is the ordinary answer: the shape is read
	// from the value, and re-read whenever the value changes.
	format := textRow("format", "sentinels look like", "read from the value", "")
	format.section = "inside a discobox"
	const formatSlots = "{charset:length} slots, charset one of digits hex HEX lower upper alnum base62 base32 base64 base64url"
	format.hint = formatSlots + " · e.g. sk-ant-oat01-{base64url:95}"

	seconds := int64(0)
	if editing {
		seconds = int64(existing.MaxTTL / time.Second)
	} else if v, err := strconv.ParseInt(ttlDefault, 10, 64); err == nil {
		seconds = v
	}
	// "binding limit" rather than "bindings last": the value is a ceiling, and
	// a row reading "bindings last ‹ 1 day ›" states it as the lifetime every
	// binding gets, which is the opposite of what it does.
	limit := ttlRows("ttl", "binding limit", what, "no limit", lifetime.Presets, seconds)
	limit[0].hint = "the longest a binding of this credential may last: a longer one is refused, and nothing else about it changes"
	limit[1].hint = limit[0].hint

	// A token is either typed in or got from a command on this machine, which
	// is run now for the first value and offered to whoever renews it when it
	// goes stale (ADR 26-09-25-122 §2).
	fromCommand := func(f *form) bool { return token(f) && f.chosen("source") == "command" }
	source := pickRow("source", "the value",
		choice{key: "value", label: "enter a value", hint: "type or paste it below"},
		choice{key: "command", label: "get it from a command", hint: "run on this machine now, and again when it goes stale — with your say-so"})
	source.section = value
	source.when = token

	command := textRow("command", "command", "e.g. gh auth token", "")
	command.section = value
	command.hint = "prints the token; run without a shell, as you, on the machine renewing it"
	command.required = "a token got from a command needs the command"
	command.when = fromCommand

	valueTTL := int64(defaultValueLifetime / time.Second)
	if editing {
		valueTTL = int64(existing.ValueTTL / time.Second)
	}
	lasts := ttlRows("lasts", "a value lasts", value, "never goes stale", valueLifetimes, valueTTL)
	lasts[0].hint = "how long a value is trusted before a new one is asked for · a stale value is still used until one arrives"
	lasts[1].hint = lasts[0].hint
	for i := range lasts {
		row := &lasts[i]
		base := row.when
		row.when = func(f *form) bool { return fromCommand(f) && (base == nil || base(f)) }
	}

	plain := textRow("token", "token", "the value itself", "")
	plain.section = value
	plain.masked = true
	plain.hint = "stored encrypted, and never shown again"
	plain.required = "a secret is the value: nothing was stored"
	plain.when = func(f *form) bool { return token(f) && !fromCommand(f) }

	access := textRow("access", "access token", "the value itself", "")
	access.section = value
	access.masked = true
	access.hint = "the one that travels, and the one that expires · stored encrypted, and never shown again"
	access.required = "an oauth credential needs an access token"
	access.when = oauth

	refresh := textRow("refresh", "refresh token", "spent to renew the access token", "")
	refresh.section = value
	refresh.masked = true
	refresh.hint = "only the control plane ever spends it: it is never delivered to a discobox, and never leaves in a response"
	refresh.required = "an oauth credential needs a refresh token"
	refresh.when = oauth

	tokenURL := textRow("tokenURL", "renews at", "e.g. https://console.anthropic.com/v1/oauth/token", "")
	tokenURL.section = value
	tokenURL.hint = "where the refresh token is exchanged for a new access token"
	tokenURL.required = "an oauth credential needs somewhere to renew"
	tokenURL.when = oauth

	client := textRow("client", "client", "client id (optional)", "")
	client.section = value
	client.hint = "which OAuth client the grant belongs to · leave it empty if the token endpoint does not ask"
	client.when = oauth

	scopes := textRow("scopes", "may do", "e.g. user:profile user:inference", "")
	scopes.section = value
	scopes.hint = "space separated, as the authorization server returned them — a client may gate features on these, so record them rather than guess"
	scopes.when = oauth

	if editing {
		// A stored credential opens on what it is. Only the kind is locked; a
		// value cannot be read back, but it can be replaced, and a card that
		// showed the rows for it greyed out was telling people to delete a
		// credential and store it again to rotate a token.
		name.input = valued(name.input, existing.Name)
		kind.locked = true
		if existing.Type == "oauth" {
			kind.at = 1
		}
		// Only a chosen shape opens filled in: one read from the value is
		// shown as what empty gives, so saving the card untouched does not
		// turn it into a choice nobody made.
		if existing.FormatSet {
			format.input = valued(format.input, withoutHidden(existing.Format))
			format.hint = "empty reads it from the value · " + formatSlots
		} else if existing.Format != "" {
			format.input.Placeholder = "read from the value: " + termsafe.EscapeHidden(existing.Format)
		}
		if existing.OAuth != nil {
			tokenURL.input = valued(tokenURL.input, existing.OAuth.TokenURL)
			client.input = valued(client.input, existing.OAuth.ClientID)
			scopes.input = valued(scopes.input, strings.Join(existing.OAuth.Scopes, " "))
		}
		// The value is replaced whole or left alone: the server stores one
		// value per secret, so a new refresh token without the access token
		// beside it would drop the rest. Nothing is required, because leaving
		// every one of these empty is the ordinary answer — the credential
		// stays as it is.
		plain.required, access.required, refresh.required, tokenURL.required = "", "", "", ""
		// An existing token keeps its value unless one is typed; its command
		// is edited in place, and emptied to remove it.
		command.when = token
		command.required = ""
		command.input = valued(command.input, withoutHidden(refreshcmd.Join(existing.RefreshCommand)))
		command.hint = "offered to whoever renews it when it goes stale · empty removes it"
		// An existing token's lifetime is its own, command or not: one typed in
		// can go stale too.
		for i := range lasts {
			row := &lasts[i]
			if i == 0 {
				row.when = token
			} else {
				row.when = func(f *form) bool { return token(f) && f.chosen("lasts") == ttlCustom }
			}
		}
		plain.when = token
		plain.input.Placeholder = keepStored
		access.input.Placeholder = keepStored
		refresh.input.Placeholder = keepStored
		plain.hint = "typing here replaces the credential · leave it empty and the stored one stays"
		access.hint = "replacing an oauth credential means both tokens and where it renews: the stored ones cannot be read back"
		refresh.hint = access.hint
		tokenURL.hint = access.hint
	}
	// Where it may be sent comes straight after what it is: a secret with no
	// routes is sent nowhere, so it is the one question every new secret has
	// to answer.
	rows := append(append([]formRow{name, kind}, routeRows...), limit...)
	if editing {
		rows = append(rows, plain, command)
		if visibletext.FirstHidden(refreshcmd.Join(existing.RefreshCommand)) >= 0 {
			rows = append(rows, cleanRow(cleanCommand, command))
		}
		rows = append(rows, lasts...)
		rows = append(rows, access, refresh, tokenURL, client, scopes, format)
		if existing.FormatSet && visibletext.FirstHidden(existing.Format) >= 0 {
			rows = append(rows, cleanRow(cleanFormat, format))
		}
		return newForm(rows...)
	}
	rows = append(rows, source, command)
	rows = append(rows, lasts...)
	rows = append(rows, plain)
	rows = append(rows, access, refresh, tokenURL, client, scopes, format)
	return newForm(rows...)
}

// cleanCommand and cleanFormat are the keys of the edit card's cleanRow rows.
const (
	cleanCommand = "cleanCommand"
	cleanFormat  = "cleanFormat"
)

// cleanRow asks what saving does with the hidden characters that row's stored
// text holds and the row leaves out. The row untouched looks the same whether
// the person means to keep the stored text or to replace it with the row's, so
// the card asks, and keeps it unless told otherwise.
func cleanRow(key string, row formRow) formRow {
	clean := pickRow(key, "hidden characters",
		choice{key: "keep", label: "keep what is stored", hint: "unless you edit the row above"},
		choice{key: "remove", label: "save the row without them", hint: "stores the row above as it reads"})
	clean.section, clean.when = row.section, row.when
	return clean
}

// secretRouteRows are the rows a secret's routes are typed in: one per route
// it has, and one empty for another. A route is typed as secretroute.Parse
// reads one (secretroute.Syntax), each on its own row; emptying a row removes that
// route.
func secretRouteRows(section string, routes []secretroute.Route) []formRow {
	rows := make([]formRow, 0, len(routes)+1)
	for i := range len(routes) + 1 {
		label := "route"
		if i > 0 {
			label = "or route"
		}
		value := ""
		if i < len(routes) {
			value = secretroute.Format(routes[i])
		}
		row := textRow(secretRouteKey+strconv.Itoa(i), label, "e.g. GET api.github.com/repos/*/*/pulls/**", value)
		row.section = section
		row.hint = secretroute.Syntax + " · a host is exact, *.h is beneath h, * for any host · with none it is sent nowhere"
		row.note = routeNote
		if i == len(routes) && i > 0 {
			row.input.Placeholder = "another route (optional)"
		}
		rows = append(rows, row)
	}
	return rows
}

// routeNote is what a typed route is warned of: a method the HTTP Method
// Registry does not name, which the route keeps and matches only requests
// using (ADR 26-12-02-140 §3). Text that is not a route yet says nothing
// here; submitting it says why.
func routeNote(text string) string {
	route, err := secretroute.Parse(text)
	if err != nil {
		return ""
	}
	return secretroute.MethodWarning(route)
}

// secretRouteKey prefixes the keys of the route rows.
const secretRouteKey = "route:"

// formRoutes are the routes typed on the card, in order, empty rows dropped.
// why is set, naming the row, when one is not a route.
func formRoutes(f *form) (routes []secretroute.Route, why string) {
	for _, row := range f.rows {
		if !strings.HasPrefix(row.key, secretRouteKey) {
			continue
		}
		text := strings.TrimSpace(row.input.Value())
		if text == "" {
			continue
		}
		route, err := secretroute.Parse(text)
		if err != nil {
			return nil, err.Error()
		}
		routes = append(routes, route)
	}
	return routes, ""
}

// keepStored is what an untouched value row says on an existing credential: a
// value nobody can read back, and one nothing has to be typed to keep.
const keepStored = "unchanged — type to replace it"

// valued is a row's input opened on what it already holds.
func valued(ti textinput.Model, value string) textinput.Model {
	ti.SetValue(value)
	return ti
}

// withoutHidden is stored text as an edit row opens on it. A row draws its text
// as it is and cannot show an escape, which would be saved as typed. A line
// break or a tab stays, since the text input makes each a space.
func withoutHidden(value string) string {
	return strings.Map(func(r rune) rune {
		if visibletext.Hidden(r) && !unicode.IsControl(r) {
			return -1
		}
		return r
	}, value)
}

// newSecretForm stores a credential the project does not have yet.
func (m *Model) newSecretForm() tea.Cmd {
	d := formDialog("New secret", secretForm(nil, nil), func(f *form) tea.Cmd {
		secret, ok := secretFromForm(f)
		if !ok {
			return nil
		}
		return m.storeSecret(secret)
	})
	d.keys = []hint{says("↑↓ moves"), says("←→ chooses"), pressing("enter stores it", "enter"), pressing("esc cancels", "esc")}
	m.dialog = d
	return nil
}

// secretFromForm is the secret the new-secret form says, or false with why on
// the form: the screen's own new secret, and one stored to answer a request.
func secretFromForm(f *form) (NewSecret, bool) {
	seconds, ok := ttlSeconds(f, "ttl")
	if !ok {
		f.err = "a limit is 1h, 90m, 3d, 2w, 1mo, or no limit"
		return NewSecret{}, false
	}
	format, why := formFormat(f)
	if why != "" {
		f.err = why
		return NewSecret{}, false
	}
	routes, why := formRoutes(f)
	if why != "" {
		f.err = why
		return NewSecret{}, false
	}
	// A secret with no routes is sent nowhere (ADR 26-10-27-880 §1), so one
	// is asked for, as `discobox secret create` asks: `*` is how a person
	// says anywhere (ADR 26-10-27-939).
	if len(routes) == 0 {
		f.err = "say where it may be sent: a host on a route row, or * for anywhere"
		return NewSecret{}, false
	}
	secret := NewSecret{
		Name:          f.value("name"),
		Type:          f.chosen("kind"),
		MaxTTLSeconds: seconds,
		Routes:        routes,
		Format:        format,
		Value:         formSecretValue(f),
	}
	if secret.Type == "token" && f.chosen("source") == "command" {
		command, err := refreshcmd.Split(f.value("command"))
		if err != nil {
			f.err = err.Error()
			return NewSecret{}, false
		}
		if len(command) == 0 {
			f.err = "a token got from a command needs the command"
			return NewSecret{}, false
		}
		secret.RefreshCommand, secret.Value = command, SecretValue{}
		lasts, ok := ttlSeconds(f, "lasts")
		if !ok {
			f.err = "a value lasts 5m, 90m, 8h, or never goes stale"
			return NewSecret{}, false
		}
		secret.ValueTTLSeconds = &lasts
	}
	return secret, true
}

// formSecretValue is the credential's material as the card holds it. An oauth
// credential is the several fields the control plane renews with; a token is
// the one field that travels.
func formSecretValue(f *form) SecretValue {
	if f.chosen("kind") != "oauth" {
		return SecretValue{Token: f.value("token")}
	}
	return SecretValue{
		Token:        f.value("access"),
		RefreshToken: f.value("refresh"),
		TokenURL:     f.value("tokenURL"),
		ClientID:     f.value("client"),
		Scopes:       strings.Fields(f.value("scopes")),
	}
}

// formFormat is the sentinel format the card asks for, empty for "read it from
// the value", and why it cannot be sent. It is checked here with the parser
// the server uses, so a mistyped template is refused on the card that holds
// it rather than after the card has closed.
func formFormat(f *form) (string, string) {
	format := strings.TrimSpace(f.value("format"))
	if format == "" {
		return "", ""
	}
	t, err := secretformat.ParseChosen(format)
	if err != nil {
		return "", "the sentinel format does not read (" + err.Error() + ") · it is text with {charset:length} slots"
	}
	// The format is stored in the clear: it may not carry the value it
	// stands for (secretformat.CheckValue), whichever card it was typed on.
	if _, err := secretformat.CheckValue(t, f.value("token")); err != nil {
		return "", err.Error()
	}
	return format, ""
}

func (m *Model) storeSecret(secret NewSecret) tea.Cmd {
	m.dialog = statusDialog("Secrets", "storing "+secret.Name+"…")
	server := m.configServer()
	return func() tea.Msg {
		_, err := m.ds.CreateSecret(m.ctx, server, secret)
		return secretActionMsg{did: "stored " + secret.Name, err: err}
	}
}

// editSecretForm is the same card over a credential that already exists.
//
// Everything but the kind may be told: the name, the binding, the limit, and
// the credential itself. A value cannot be read back — nothing here can — but
// it can be replaced, and a card that would not take one made rotating a token
// a matter of deleting the secret and storing it again, taking every binding that
// stood on it along with it.
//
// Lowering the limit holds what is bound next, not what already stands: a
// live binding is somebody's decision, and it is taken back rather than quietly
// shortened.
// editSecretForm opens the card that replaces a credential, saving to the server
// named. It takes the secret and the server rather than reading the cursor and
// the header, because the same card answers a refused credential raised in a
// workspace, where there is no cursor to read and the header may name a
// different server from the one the credential lives on (rejections.go,
// ADR 0131 §2).
func (m *Model) editSecretForm(server string, secret Secret) tea.Cmd {
	was, id := secret, secret.ID
	card := secretForm(&secret, secret.Routes)
	// Stored text that holds a hidden character opens as other text
	// (withoutHidden). An edit is a difference from the text the card opened
	// with, never from what is stored.
	openedCommand, openedFormat := card.value("command"), card.value("format")
	d := formDialog("Edit "+secret.Name, card, func(f *form) tea.Cmd {
		seconds, ok := ttlSeconds(f, "ttl")
		if !ok {
			f.err = "a limit is 1h, 90m, 3d, 2w, 1mo, or no limit"
			return nil
		}
		update := SecretUpdate{}
		if name := f.value("name"); name != was.Name {
			update.Name = &name
		}
		if time.Duration(seconds)*time.Second != was.MaxTTL {
			update.MaxTTLSeconds = &seconds
		}
		routes, why := formRoutes(f)
		if why != "" {
			f.err = why
			return nil
		}
		if routesText(routes) != routesText(was.Routes) {
			if routes == nil {
				routes = []secretroute.Route{}
			}
			update.Routes = &routes
		}
		// Only a format being changed is held to the rules: one stored under
		// older ones keeps working, and an edit that leaves it alone is not
		// refused for it (secretformat.ParseChosen checks writes only).
		wasFormat := ""
		if was.FormatSet {
			wasFormat = was.Format
		}
		if format := f.value("format"); (format != openedFormat || f.chosen(cleanFormat) == "remove") && format != wasFormat {
			if _, why := formFormat(f); why != "" {
				f.err = why
				return nil
			}
			update.Format = &format
		}
		value, why := replacementValue(f, was)
		if why != "" {
			f.err = why
			return nil
		}
		update.Value = value
		if was.Type == "token" {
			if typed := f.value("command"); typed != openedCommand || f.chosen(cleanCommand) == "remove" {
				command, err := refreshcmd.Split(typed)
				if err != nil {
					f.err = err.Error()
					return nil
				}
				if refreshcmd.Join(command) != refreshcmd.Join(was.RefreshCommand) {
					update.RefreshCommand = &command
				}
			}
			lasts, ok := ttlSeconds(f, "lasts")
			if !ok {
				f.err = "a value lasts 5m, 90m, 8h, or never goes stale"
				return nil
			}
			if time.Duration(lasts)*time.Second != was.ValueTTL {
				update.ValueTTLSeconds = &lasts
			}
		}
		return m.saveSecret(server, id, was, update)
	})
	lines := []line{
		{text: "the kind is the one thing it cannot be told: a token and an oauth credential renew differently, so that is a new credential rather than an edit", tone: toneDim},
	}
	// The rows cannot show a hidden character, so the card says what is stored.
	if visibletext.FirstHidden(refreshcmd.Join(was.RefreshCommand)) >= 0 {
		lines = append(lines, line{text: "the stored command holds characters its row leaves out: " + refreshcmd.Display(was.RefreshCommand), tone: toneAlert})
	}
	if was.FormatSet && visibletext.FirstHidden(was.Format) >= 0 {
		lines = append(lines, line{text: "the stored sentinel format holds characters its row leaves out: " + termsafe.EscapeHidden(was.Format), tone: toneAlert})
	}
	if rejection, refused := m.secrets.refused[id]; refused {
		// Why the card was opened, for the card opened from the band: the
		// upstream's refusal is the reason a value is being replaced at all.
		lines = append([]line{{text: rejectionSummary(rejection), tone: toneAccent}}, lines...)
	}
	d.sections = []section{{lines: lines}}
	d.keys = []hint{says("↑↓ moves"), pressing("enter saves", "enter"), pressing("esc leaves it alone", "esc")}
	m.dialog = d
	return nil
}

// replacementValue is the credential the card is replacing the stored one with,
// nil when it is replacing nothing, and the reason when it cannot.
//
// The server stores one value per secret and replaces it whole, so half an
// oauth credential is not a smaller change — it is the rest of it dropped.
// Touching any part of one therefore means typing all of it, and the two tokens
// are the part nobody can copy off the card, which is exactly what makes this
// worth refusing rather than sending.
func replacementValue(f *form, was Secret) (*SecretValue, string) {
	value := formSecretValue(f)
	if was.Type != "oauth" {
		if value.Token == "" {
			return nil, ""
		}
		return &value, ""
	}
	opened := SecretOAuth{}
	if was.OAuth != nil {
		opened = *was.OAuth
	}
	renewalChanged := value.TokenURL != opened.TokenURL ||
		value.ClientID != opened.ClientID ||
		strings.Join(value.Scopes, " ") != strings.Join(opened.Scopes, " ")
	if value.Token == "" && value.RefreshToken == "" && !renewalChanged {
		return nil, ""
	}
	switch {
	case value.Token == "":
		return nil, "replacing an oauth credential means its access token too: the stored one cannot be read back"
	case value.RefreshToken == "":
		return nil, "replacing an oauth credential means its refresh token too: the stored one cannot be read back"
	case value.TokenURL == "":
		return nil, "an oauth credential needs somewhere to renew"
	}
	restoreUnedited(&value, opened)
	return &value, ""
}

// restoreUnedited puts back the stored form of each renewal field, and each scope,
// that value still holds as the card opened it. The card opens on escaped
// text, and saving that would change a value nobody edited.
func restoreUnedited(value *SecretValue, opened SecretOAuth) {
	if value.TokenURL == opened.TokenURL {
		value.TokenURL = opened.Stored.TokenURL
	}
	if value.ClientID == opened.ClientID {
		value.ClientID = opened.Stored.ClientID
	}
	// Whole when the field is unchanged: it splits on spaces, so a stored scope
	// that holds one matches none of its pieces.
	if strings.Join(value.Scopes, " ") == strings.Join(opened.Scopes, " ") {
		value.Scopes = slices.Clone(opened.Stored.Scopes)
		return
	}
	for i, scope := range value.Scopes {
		if at := slices.Index(opened.Scopes, scope); at >= 0 {
			value.Scopes[i] = opened.Stored.Scopes[at]
		}
	}
}

// saveSecret writes the edit back and says what it did, naming each part that
// changed. Nothing changed is not an error and not a write: it closes and says
// so, rather than reporting a save that saved nothing.
func (m *Model) saveSecret(server, id string, was Secret, update SecretUpdate) tea.Cmd {
	var did []string
	if update.Name != nil {
		did = append(did, "renamed "+was.Name+" to "+*update.Name)
	}
	if update.MaxTTLSeconds != nil {
		limit := bindingLimit(time.Duration(*update.MaxTTLSeconds) * time.Second)
		did = append(did, "bindings of "+was.Name+" now last at most "+limit)
	}
	if update.Routes != nil {
		switch len(*update.Routes) {
		case 0:
			did = append(did, was.Name+" is sent nowhere")
		default:
			did = append(did, was.Name+" is sent to "+routesText(*update.Routes))
		}
	}
	if update.Value != nil {
		did = append(did, "replaced "+was.Name+"'s value")
	}
	if update.Format != nil {
		switch *update.Format {
		case "":
			did = append(did, was.Name+"'s sentinels are read from its value again")
		default:
			did = append(did, was.Name+"'s sentinels now look like "+termsafe.EscapeHidden(*update.Format))
		}
	}
	if update.ValueTTLSeconds != nil {
		switch *update.ValueTTLSeconds {
		case 0:
			did = append(did, was.Name+"'s value never goes stale")
		default:
			did = append(did, "a value of "+was.Name+" now lasts "+lifetime.Label(time.Duration(*update.ValueTTLSeconds)*time.Second))
		}
	}
	if update.RefreshCommand != nil {
		switch len(*update.RefreshCommand) {
		case 0:
			did = append(did, "removed "+was.Name+"'s refresh command")
		default:
			did = append(did, was.Name+" now renews with "+refreshcmd.Display(*update.RefreshCommand))
		}
	}
	if len(did) == 0 {
		m.dialog = nil
		return m.report(false, "%s is unchanged", was.Name)
	}
	m.dialog = statusDialog("Secrets", "saving "+was.Name+"…")
	return func() tea.Msg {
		if err := m.ds.UpdateSecret(m.ctx, server, id, update); err != nil {
			return secretActionMsg{err: err}
		}
		return secretActionMsg{did: strings.Join(did, ", ")}
	}
}

func (m *Model) confirmDeleteSecret() tea.Cmd {
	secret := m.secrets.current()
	if secret == nil {
		return nil
	}
	id, name := secret.ID, secret.Name
	goes := section{label: "what goes", fields: []field{
		{label: "secret", value: name, tone: toneAccent},
		{label: "live bindings", value: itoa(m.secrets.liveBindings(id)) + ", all taken back"},
	}}
	goes.lines = []line{{
		text: "a discobox holding a sentinel for it keeps a placeholder that now resolves to nothing",
		tone: toneAlert,
	}}
	server := m.configServer()
	d := confirmDialog("Delete secret", "", func(string) tea.Cmd {
		m.dialog = statusDialog("Secrets", "deleting "+name+"…")
		return func() tea.Msg {
			err := m.ds.DeleteSecret(m.ctx, server, id)
			return secretActionMsg{did: "deleted " + name, err: err}
		}
	})
	d.sections = []section{goes}
	d.answerLabel = "delete " + name + "?"
	// The costly answer is yes.
	d.defaultNo = true
	m.dialog = d
	return nil
}

// secretActed closes the dialog, says what happened, and re-reads: every action
// here changes what the list shows, and guessing at the new state is how a
// screen and a server drift.
func (m *Model) secretActed(msg secretActionMsg) tea.Cmd {
	if msg.err != nil {
		// Shown, not reported: these refusals carry the remedy, and the status
		// line clears itself before it has been read.
		m.dialog = errorDialog("Secrets", fmt.Sprintf("%v", msg.err))
		return m.loadSecrets()
	}
	m.dialog = nil
	cmds := []tea.Cmd{m.loadSecrets(), m.loadCredentialRequests(), m.report(false, "%s", msg.did)}
	if msg.after != nil {
		cmds = append(cmds, msg.after())
	}
	return tea.Batch(cmds...)
}

func (m *Model) viewSecrets() string {
	// The credentials the project holds, and under them what is waiting on a
	// person. They are read together: which secret answers this request is the
	// question, and the answer is in the table above it.
	m.zones.push(bodyLeft+m.logoColumn(), m.pageBodyTop())
	body := m.secrets.view(m.st, &m.zones, m.table == tableSecrets)
	// Each lower table is pushed past everything drawn above it and the two
	// blank rows between, so its rows are marked where they are actually
	// drawn.
	under := func(view func() string) {
		m.zones.push(0, lipgloss.Height(body)+2)
		table := view()
		m.zones.pop()
		body = lipgloss.JoinVertical(lipgloss.Left, body, "", "", table)
	}
	under(func() string { return m.requestRows.view(m.st, &m.zones, m.table == tableRequests) })
	m.zones.pop()
	// The secrets take only the rows they have, so what is left over falls
	// below the lower table rather than between the two: the window keeps its
	// full height, and the tables stay next to each other where they are read
	// together.
	//
	// Filled to what the frame leaves the body — the box's two edges, the
	// header and the blank under it, and the message and keys rows — rather
	// than to secretsChrome, which also counts the tables' own title rows
	// and so left the window two rows short of the terminal.
	body = fillRows(body, max(m.pageHeight()-6, 0))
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

// secretsChrome is what this screen costs in rows before a single secret is
// drawn: the box's edges, the header and the blank under it, the list title,
// the blank after the rows, and the message and keys rows.
const secretsChrome = 8

// requestsChrome is what the lower table costs beside its rows: its title, and
// the two blank rows between the tables.
const requestsChrome = 3

// secretHints is the bottom line here: what the secret under the cursor can
// take, most reached-for first.
func (m *Model) secretHints() []hint {
	tab := keyed("tab", "tab", tableName(m.nextTable()))
	switch m.table {
	case tableRequests:
		return []hint{
			says("↑↓ move"),
			keyed("enter", "enter", "answer it"),
			tab,
			keyed("esc", "esc", "back"),
		}
	}
	hints := []hint{
		says("↑↓ move"),
		keyed("n", "n", "new"),
		keyed("enter", "enter", "bindings"),
		keyed(bindingCreateKey, bindingCreateKey, "bind"),
		keyed("e", "e", "edit"),
		keyed("d", "d", "delete"),
	}
	if m.nextTable() != tableSecrets {
		hints = append(hints, tab)
	}
	if m.manyServers() {
		hints = append(hints, says("←→ server"))
	}
	return append(hints, keyed("esc", "esc", "back"), keyed("h", "h", "history"))
}

type bindingHistoryMsg struct {
	wait           *dialog
	server, secret string
	entries        []BindingDecision
	err            error
}

func (m *Model) loadBindingHistory() tea.Cmd {
	secret := m.secrets.current()
	if secret == nil {
		return nil
	}
	server, id := m.configServer(), secret.ID
	wait := statusDialog("Binding history", "reading decisions…")
	m.dialog = wait
	return func() tea.Msg {
		entries, err := m.ds.BindingHistory(m.ctx, server, id)
		return bindingHistoryMsg{wait: wait, server: server, secret: id, entries: entries, err: err}
	}
}

func (m *Model) bindingHistoryLoaded(msg bindingHistoryMsg) tea.Cmd {
	if m.dialog != msg.wait || msg.server != m.configServer() || !m.secretsOpen {
		return nil
	}
	m.dialog = nil
	if msg.err != nil {
		return m.report(true, "cannot read binding history: %v", msg.err)
	}
	return m.showBindingHistory(msg)
}
func (m *Model) showBindingHistory(msg bindingHistoryMsg) tea.Cmd {
	if len(msg.entries) == 0 {
		return m.report(false, "no binding history")
	}
	var items []action
	for _, entry := range msg.entries {
		items = append(items, action{key: entry.ID, enabled: true, label: entry.At.Format(time.RFC3339) + " · " + entry.Event + " · " + entry.Actor})
	}
	d := actionsDialog("Binding history and answered requests", "Latest 100 changes", items, func(id string) tea.Cmd {
		for _, entry := range msg.entries {
			if entry.ID == id {
				return m.showBindingDecision(entry, func() tea.Cmd { return m.showBindingHistory(msg) })
			}
		}
		return nil
	})
	d.keys = []hint{pressing("enter reads", "enter"), pressing("esc goes back", "esc")}
	m.dialog = d
	return nil
}

func (m *Model) showBindingDecision(e BindingDecision, back func() tea.Cmd) tea.Cmd {
	label := "Bound by"
	if e.RequestID != "" {
		label = "Approved by"
	}
	expiry := "forever"
	if !e.Expires.IsZero() {
		expiry = e.Expires.Format(time.RFC3339)
	}
	grantor, grantedAt := e.GrantedBy, e.GrantedAt
	if grantor == "" {
		grantor, grantedAt = e.Actor, e.At
	}
	fields := []field{{label: "event", value: e.Event}, {label: "event actor", value: e.Actor}, {label: "event at", value: e.At.Format(time.RFC3339)}, {label: label, value: grantor}, {label: "granted at", value: grantedAt.Format(time.RFC3339)}, {label: "target ID", value: e.TargetID}, {label: "variable", value: e.EnvVar}, {label: "binding ID", value: e.BindingID}, {label: "delegation ID", value: e.ParentID}, {label: "expires", value: expiry}}
	if e.RequestID != "" {
		fields = append(fields, field{label: "answered request", value: e.RequestID})
	}
	// A rebound names the binding and the credential it took the variable
	// from, beside this one's.
	if e.ReplacedID != "" {
		fields = append(fields, field{label: "rebound from", value: "“" + e.ReplacedSecret + "” (binding " + e.ReplacedID + ") to “" + e.SecretName + "”", tone: toneAlert})
	}
	if len(e.RouteLists) == 0 {
		fields = append(fields, field{label: "effective limits", value: "not recorded for this historical change"})
	}
	for _, list := range e.RouteLists {
		fields = append(fields, field{label: "within", value: routeRows(list), tone: toneAccent})
	}
	d := actionsDialog("Credential decision", "", nil, func(string) tea.Cmd { return back() })
	d.sections = []section{{label: "the decision", fields: fields}}
	d.wrapDetails = true
	d.onCancel = back
	d.keys = []hint{pressing("esc goes back", "esc")}
	if parent, ok := m.secrets.binding(e.ParentID); ok {
		d.altKey = "d"
		d.alt = func(string) tea.Cmd {
			return m.reviewBinding(parent.SecretName, parent, func() tea.Cmd { return m.showBindingDecision(e, back) })
		}
		d.keys = append(d.keys, keyed("d", "d", "reads delegation"))
	}
	m.dialog = d
	return nil
}

// planField is a secret's plan windows, each window's share used and when it
// resets, then how old they are: "5h 42% resets 2h · 7d 90% · 4m ago". A
// window nearly spent is said as an alert.
func planField(plan SecretPlan, now time.Time) field {
	windows := make([]string, 0, len(plan.Windows)+1)
	f := field{label: "plan usage", tone: toneDim}
	for _, window := range plan.Windows {
		text := fmt.Sprintf("%s %d%%", window.Name, int(window.Utilization*100+0.5))
		if window.ResetsAt.After(now) {
			text += " resets " + shortDuration(window.ResetsAt.Sub(now))
		}
		windows = append(windows, text)
		if window.Utilization >= 0.9 {
			f.tone = toneAlert
		}
	}
	windows = append(windows, ago(plan.ObservedAt, now))
	f.value = strings.Join(windows, " · ")
	return f
}
