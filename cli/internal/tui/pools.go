package tui

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/discobox-ai/discobox/cli/internal/bytesize"
)

// The Pools page is the project's pools and what you do to them: create one,
// rename or resize it, make it the project's default or stop it being one, and remove
// it (ADR 26-12-15-029 §3). It is the friendly way to make and change pools
// that the CLI keeps under `discobox admin pool`.
//
// It is the harnesses page's shape on purpose, as the secrets page is: a list
// on a function key, one letter per action, and every action the API call the
// matching `discobox admin pool` command makes. A page that could do to a pool
// what the CLI could not would be a second policy. Like those two it is one
// server's, the server the header names (ADR 0131 §2).

// poolsKey opens and closes the page, on the function key after the secrets'.
const poolsKey = "f5"

// PoolsKeyName is how that key is spelled to the user.
const PoolsKeyName = "F5"

// poolPageCommand is the page's palette command. "pools" is the pool
// snapshots card's, which had it first; see consoleCommands.
const poolPageCommand = "poolpage"

// poolList is the page's list: the pools, and where the cursor is in them.
type poolList struct {
	all    []Pool
	cursor int
	offset int

	// loaded is whether the listing has arrived at least once; see
	// harnessList.loaded.
	loaded bool
	// selectID is a pool just created, for the cursor to land on once a
	// listing holding it is in (poolCreated).
	selectID string
	// err is why the last read failed, drawn under the title until a read
	// lands (poolsLoaded); the rows are the last listing that did.
	err string

	width, height int

	// drawn is which rows the last render put on screen; see zones.go.
	drawn drawn
}

func newPoolList() *poolList { return &poolList{} }

// setAll takes a refreshed listing, keeping the cursor on the pool it was on
// rather than on the row number it was at: a pool created, renamed or removed
// moves the others, and the cursor acts on the one you were looking at.
func (l *poolList) setAll(all []Pool) {
	l.loaded = true
	var onID string
	if p := l.current(); p != nil {
		onID = p.ID
	}
	l.all = all
	if onID != "" {
		for i, p := range all {
			if p.ID == onID {
				l.cursor = i
				break
			}
		}
	}
	l.clamp()
}

// clear forgets the listing, for a server whose pools have not been read yet:
// the last server's failed read and a pool it just created go with it.
func (l *poolList) clear() {
	l.all, l.loaded, l.cursor, l.offset = nil, false, 0, 0
	l.err, l.selectID = "", ""
}

func (l *poolList) current() *Pool {
	if l.cursor < 0 || l.cursor >= len(l.all) {
		return nil
	}
	return &l.all[l.cursor]
}

func (l *poolList) move(delta int) {
	l.cursor += delta
	l.clamp()
}

func (l *poolList) moveTo(i int) {
	l.cursor = i
	l.clamp()
}

// room is how many rows the list has: its height, less the row a failed
// read's line takes.
func (l *poolList) room() int {
	if l.err != "" && l.height > 1 {
		return l.height - 1
	}
	return l.height
}

func (l *poolList) clamp() {
	if l.cursor >= len(l.all) {
		l.cursor = len(l.all) - 1
	}
	if l.cursor < 0 {
		l.cursor = 0
	}
	room := l.room()
	if room <= 0 {
		l.offset = 0
		return
	}
	if l.cursor < l.offset {
		l.offset = l.cursor
	}
	if l.cursor >= l.offset+room {
		l.offset = l.cursor - room + 1
	}
	if l.offset < 0 {
		l.offset = 0
	}
}

func (l *poolList) view(st *styles, z *zones) string {
	blank := strings.Repeat(" ", max(l.width, 0))
	out := []string{renderTitle(st.titleList, "Pools", plural(len(l.all), "pool", "pools"), l.width)}
	// A failed read is said under the title, taking a row from the list, so
	// the page is the same height either way.
	room := l.room()
	if room < l.height {
		out = append(out, st.stateErr.Render(pad("  "+truncate(l.err, max(l.width-2, 0)), l.width)))
	}

	body := make([]string, 0, room)
	if len(l.all) == 0 {
		empty := "  reading the pools…"
		if l.loaded {
			empty = "  no pools in this project yet — n creates one"
		}
		body = append(body, st.dimText.Render(pad(empty, l.width)))
	}
	l.drawn = drawn{top: len(out), first: l.offset}
	for i := l.offset; i < len(l.all) && len(body) < room; i++ {
		body = append(body, l.row(st, l.all[i], i))
		l.drawn.count++
	}
	for len(body) < room {
		body = append(body, blank)
	}
	// The row under the list says why the pool under the cursor is not well,
	// cut to the width; its menu has the whole of it (poolMenu).
	foot := blank
	if p := l.current(); p != nil && p.Message != "" {
		foot = st.stateErr.Render(pad("  "+truncate(p.Message, max(l.width-2, 0)), l.width))
	}
	block := append(append(out, body...), foot)
	z.markList(hitPoolRow, l.drawn, l.width, len(block))
	return lipgloss.JoinVertical(lipgloss.Left, block...)
}

// rereadPools is the beat's and Ctrl-L's read of the pools, sent only while the
// page is up: a pool's readiness is its agent's to change, not anybody's
// action. It is reread's because it is a poll, unlike the harnesses' read.
func (m *Model) rereadPools() tea.Cmd {
	if !m.poolsOpen {
		return nil
	}
	return m.loadPools()
}

// row draws one pool, budgeted the way a harness row is: the columns are
// added in the order they matter and drop off the right end as the terminal
// narrows. The name never goes.
func (l *poolList) row(st *styles, p Pool, i int) string {
	atCursor := i == l.cursor

	tail := ""
	addCol := func(text string, w int) {
		if l.width-lipgloss.Width(tail)-w < 20 {
			return
		}
		tail += padANSI(text, w)
	}

	def := ""
	if p.Default {
		def = st.chipOn.Render("★ default")
	}
	addCol("  "+def, 13)
	state, stateStyle := poolStateText(p), st.statusWA
	switch {
	case poolStateText(p) == "failed" || p.State == "offline" && !p.Removing:
		stateStyle = st.statusER
	case p.Ready && !p.Removing:
		stateStyle = st.statusOK
	}
	addCol(stateStyle.Render(pad(state, 12)), 13)
	// The provider instance is what tells two pools apart after their names:
	// it is fixed when the pool is made, and it is where the pool runs.
	addCol(st.dimText.Render(pad(truncate(poolProvider(p), 16), 16)), 17)
	addCol(st.dimText.Render(pad(p.Platform, 14)), 15)
	// The sizes go last: the first column a narrow terminal gives up.
	// All three fit a wide one, and a narrower one cuts them with an ellipsis.
	sizesW := 24
	if l.width-lipgloss.Width(tail)-sizesW-1 < 20 {
		sizesW = 14
	}
	addCol(st.dimText.Render(pad(truncate(poolSizes(p), sizesW), sizesW)), sizesW+1)

	marker := "  "
	if atCursor {
		marker = st.key.Render("❯") + " "
	}
	nameW := max(l.width-lipgloss.Width(marker)-lipgloss.Width(tail), 4)
	nameStyle := st.name
	if atCursor {
		nameStyle = st.cursorName
	}
	line := padANSI(marker+padANSI(nameStyle.Render(truncate(p.Name, nameW)), nameW)+tail, l.width)
	if atCursor {
		return highlight(st, line, colHighlightBG)
	}
	return line
}

// poolStateText is the state column: "ready" for a pool that takes discoboxes,
// and otherwise the server's word for where it is, so an active pool whose
// host is not answering does not read as a working one. A pool keeps its last
// readiness and its last state while it is removed, and its readiness after it
// fails, so both of those are said first.
func poolStateText(p Pool) string {
	switch {
	case p.removalFailed():
		return "failed"
	case p.Removing:
		return "removing"
	case p.State == "failed":
		return "failed"
	case p.Ready:
		return "ready"
	case p.State == "active":
		return "not ready"
	case p.State == "":
		return "unknown"
	}
	return p.State
}

// poolProvider is the provider instance by name, or by ID where the listing
// did not carry its name.
func poolProvider(p Pool) string {
	if p.Provider != "" {
		return p.Provider
	}
	return p.ProviderID
}

// poolSizes is the sizes column: what the pool asks for, or that it leaves
// them to its provider.
func poolSizes(p Pool) string {
	var parts []string
	if p.CPUVCPUs > 0 {
		parts = append(parts, trimFloat(p.CPUVCPUs)+" vCPU")
	}
	if p.MemoryBytes > 0 {
		parts = append(parts, shortBytes(p.MemoryBytes))
	}
	if p.StorageBytes > 0 {
		parts = append(parts, shortBytes(p.StorageBytes)+" disk")
	}
	if len(parts) == 0 {
		return "default size"
	}
	return strings.Join(parts, " · ")
}

// poolsLoadedMsg is the configured server's pools, for the run options' Pool
// row and the Pools page.
type poolsLoadedMsg struct {
	// server is the server the listing was read from; see harnessesLoadedMsg.
	server string
	// read is the poll's number for this read (poll.sent). One that is not
	// the poll's latest was abandoned.
	read  uint64
	pools []Pool
	err   error
}

// poolsTimeout is how long one read of the pools may take. A read on the beat
// against a server that has stopped answering gives up rather than holding
// the poll for good.
const poolsTimeout = 15 * time.Second

// loadPools reads the configured server's pools. It is read at startup, on a
// change of server, whenever the run options or the Pools page are opened,
// after every action, and on the beat while the page is up, where a pool's
// readiness changes without anybody doing anything.
//
// Every one of those is the same poll (cli/internal/tui/REVIEW.md): while a
// read is out, another asked for is sent once that one lands, so a server
// that stops answering is never asked twice at once. A change of server is the
// exception: it ends the old server's read first (abandonPoolsRead).
func (m *Model) loadPools() tea.Cmd {
	if !m.poolPoll.start(m.now()) {
		return nil
	}
	server, read := m.configServer(), m.poolPoll.sent
	parent, end := context.WithCancel(m.ctx)
	m.poolReadCancel = end
	return func() tea.Msg {
		defer end()
		ctx, cancel := context.WithTimeout(parent, poolsTimeout)
		defer cancel()
		pools, err := m.ds.Pools(ctx, server)
		return poolsLoadedMsg{server: server, read: read, pools: pools, err: err}
	}
}

// abandonPoolsRead ends the read that is out, for a change of server: the new
// server's pools must not wait up to poolsTimeout for one that has stopped
// answering. The request is canceled, so changing servers back and forth
// leaves none behind.
func (m *Model) abandonPoolsRead() {
	if m.poolReadCancel != nil {
		m.poolReadCancel()
		m.poolReadCancel = nil
	}
	m.poolPoll.abandon()
}

// poolsLoaded takes a listing. It feeds the run options and the Pools page
// both, the way harnessesLoaded feeds the run options and its own page: one
// listing, so the two never disagree about which pools a server has. While a
// palette result has the page on another server than the options, the options
// keep their own (optionsFollow).
//
// A refused one leaves the options' row on the default without a word: a
// caller the server will not show its pools to creates on the default all the
// same, and the strip saying so on every start would be a complaint about
// something nobody asked for. On the page, where the pools are what was asked
// for, it is said.
func (m *Model) poolsLoaded(msg poolsLoadedMsg) tea.Cmd {
	if msg.read != m.poolPoll.sent || m.poolPoll.since.IsZero() {
		// Abandoned (abandonPoolsRead). It must not land the read sent since.
		return nil
	}
	var again tea.Cmd
	if m.poolPoll.landed() {
		again = m.loadPools()
	}
	if m.session.serverName(msg.server) != m.configServer() {
		// Read for a server the header is not on. The one it is on is asked
		// for when it moves (syncConfigServer).
		return again
	}
	if msg.err != nil {
		// Said on the page, under its title, not on the status line: the
		// beat would say it again every few seconds over whatever else the
		// line holds, an action's refusal included, and an error status never
		// expires. The page's line goes when a listing lands.
		m.poolRows.err = fmt.Sprintf("cannot list the pools: %v", msg.err)
		m.poolRows.clamp()
		return again
	}
	m.poolRows.err = ""
	m.pools = msg.pools
	if m.optionsFollow() {
		m.opts.setPools(msg.pools)
	}
	m.poolRows.setAll(msg.pools)
	if id := m.poolRows.selectID; id != "" {
		for i, p := range msg.pools {
			if p.ID == id {
				m.poolRows.moveTo(i)
				m.poolRows.selectID = ""
				break
			}
		}
	}
	m.layout()
	return again
}

// openPools brings the page up. The other pages are its peers, not what it
// is drawn over, so they go.
func (m *Model) openPools() tea.Cmd {
	m.recordConsoleUse(poolPageCommand)
	m.poolsOpen = true
	m.optionsOpen = false
	m.harnessesOpen = false
	m.secretsOpen = false
	m.layout()
	return m.loadPools()
}

func (m *Model) closePools() {
	m.poolsOpen = false
	m.layout()
}

// updatePools handles the page. A letter is a command here, the way it is on
// the harnesses page.
func (m *Model) updatePools(msg tea.KeyPressMsg) tea.Cmd {
	switch keyName(msg) {
	case "esc", "q", "tab":
		m.closePools()
		return nil
	case "down", "j":
		m.poolRows.move(1)
	case "up", "k":
		m.poolRows.move(-1)
	case "pgdown":
		m.poolRows.move(m.poolRows.height)
	case "pgup":
		m.poolRows.move(-m.poolRows.height)
	case "home", "g":
		m.poolRows.moveTo(0)
	case "end", "G":
		m.poolRows.moveTo(len(m.poolRows.all) - 1)
	case "?":
		m.dialog = m.helpDialog()
	case "r":
		return tea.Batch(m.loadPools(), status("refreshing"))
	case "left", "right":
		// The header's server, as on the harnesses page.
		return m.cycleServer(serverStep(msg))
	case ".", "enter":
		return m.poolMenu()
	case "n":
		return m.poolAct("n")
	default:
		if pool := m.poolRows.current(); pool != nil {
			for _, a := range poolActions(*pool) {
				if a.key == keyName(msg) {
					return m.poolAct(a.key)
				}
			}
		}
	}
	return nil
}

// poolMenu is every action the pool under the cursor can take, as a menu: what
// `.` and Enter open, and what the right button opens on a row.
func (m *Model) poolMenu() tea.Cmd {
	pool := m.poolRows.current()
	if pool == nil {
		return m.poolAct("n")
	}
	m.dialog = actionsDialog(pool.Name, pool.Message, poolActions(*pool),
		func(key string) tea.Cmd { return m.poolAct(key) })
	return nil
}

// poolActions is what can be done to one pool, filtered against what it can
// take. An action that does not apply stays on the menu with the reason.
//
// A pool being removed is not edited or made the default: the server still
// lists it, and would still take both, until what its provider runs is gone.
// One whose removal failed can be removed again, which has the server retry at
// once rather than when its backoff ends. The default can always be cleared,
// since removing it waits on that.
func poolActions(p Pool) []action {
	going := "it is being removed"
	switch {
	case p.removalFailed() && p.Default:
		going = "its removal failed; to retry, clear the default (c), then remove it again (d)"
	case p.removalFailed():
		going = "its removal failed; remove it again (d) to retry"
	}
	why := func(reason string) string {
		if p.Removing {
			return going
		}
		return reason
	}
	return []action{
		{key: "n", press: "n", label: "new pool", detail: "create a pool on one of the project's provider instances", enabled: true},
		{key: "e", press: "e", label: "edit", detail: "rename or resize it", enabled: !p.Removing,
			why: going},
		{key: "s", press: "s", label: "default", detail: "where a discobox that names no pool is created", enabled: !p.Default && !p.Removing,
			why: why("already the default")},
		{key: "c", press: "c", label: "clear default", detail: "leave the project with no default pool", enabled: p.Default,
			why: "not the default"},
		// The server refuses to delete the project's default pool, so the
		// page says so before asking rather than after.
		{key: "d", press: "d", label: "remove", detail: "delete it, and what its provider runs for it", enabled: !p.Default && (!p.Removing || p.removalFailed()),
			why: whyNotRemove(p)},
	}
}

// whyNotRemove is why d is off, which for the default is always that it is the
// default: that is the one the person can do something about.
func whyNotRemove(p Pool) string {
	if p.Default {
		return "it is the project's default pool; clear the default first (c)"
	}
	return "it is being removed"
}

// poolAct runs an action against the pool under the cursor; n needs none.
func (m *Model) poolAct(key string) tea.Cmd {
	if key == "n" {
		return m.readPoolProviders()
	}
	current := m.poolRows.current()
	if current == nil {
		return status("no pools to act on")
	}
	pool := *current

	var chosen *action
	for _, a := range poolActions(pool) {
		if a.key == key {
			chosen = &a
			break
		}
	}
	if chosen == nil {
		return nil
	}
	if !chosen.enabled {
		body := chosen.why
		if pool.Message != "" {
			body += "\n\n" + pool.Message
		}
		m.dialog = errorDialog("Cannot "+chosen.label+" "+pool.Name, body)
		return nil
	}
	server := m.configServer()
	switch key {
	case "e":
		return m.editPoolForm(server, pool)
	case "s":
		return m.runPoolAction(pool.Name+" is the default pool", "making "+pool.Name+" the default…", func() error {
			return m.ds.SetDefaultPool(m.ctx, server, pool.ID)
		})
	case "c":
		return m.runPoolAction(pool.Name+" is no longer the default; a discobox must name its pool", "clearing the default…", func() error {
			return m.ds.UnsetDefaultPool(m.ctx, server, pool.ID)
		})
	case "d":
		return m.confirmRemovePool(server, pool)
	}
	return nil
}

// poolActionMsg carries a finished action back into the update loop, so the
// listing is re-read from one place however the action was started.
type poolActionMsg struct {
	wait *dialog
	did  string
	err  error
}

// runPoolAction sends one call behind a wait card titled for the page.
func (m *Model) runPoolAction(did, doing string, call func() error) tea.Cmd {
	wait := statusDialog("Pools", doing)
	m.dialog = wait
	return func() tea.Msg {
		return poolActionMsg{wait: wait, did: did, err: call()}
	}
}

// poolActed says what happened and re-reads: every action changes what the
// rows say, and guessing at the new state is how a page and a server drift.
// The wait card is replaced only while it is still up (REVIEW.md).
func (m *Model) poolActed(msg poolActionMsg) tea.Cmd {
	waiting := m.dialog == msg.wait
	if msg.err != nil {
		if waiting {
			// Shown, not reported: a refusal carries its remedy, and the
			// status line clears itself before it has been read.
			m.dialog = errorDialog("Pools", fmt.Sprintf("%v", msg.err))
			return m.loadPools()
		}
		return tea.Batch(m.loadPools(), m.report(true, "%v", msg.err))
	}
	if waiting {
		m.dialog = nil
	}
	return tea.Batch(m.loadPools(), m.report(false, "%s", msg.did))
}

// poolProvidersMsg is the provider instances the create form picks from, read
// behind its wait card.
type poolProvidersMsg struct {
	server    string
	wait      *dialog
	providers []ProviderInstance
	err       error
}

// readPoolProviders reads the provider instances before the create form opens:
// a pool is made on one of them, and a form offering none would be a form
// that cannot be answered.
func (m *Model) readPoolProviders() tea.Cmd {
	server := m.configServer()
	wait := statusDialog("New pool", "reading the provider instances…")
	m.dialog = wait
	ctx, ds := m.ctx, m.ds
	return func() tea.Msg {
		providers, err := ds.ProviderInstances(ctx, server)
		return poolProvidersMsg{server: server, wait: wait, providers: providers, err: err}
	}
}

// poolProvidersRead opens the create form over its wait card, and only that
// card: one given up, or replaced by something else, is left as it is.
func (m *Model) poolProvidersRead(msg poolProvidersMsg) tea.Cmd {
	if m.dialog != msg.wait {
		return nil
	}
	if msg.err != nil {
		m.dialog = errorDialog("New pool", fmt.Sprintf("cannot read the provider instances: %v", msg.err))
		return nil
	}
	var open []ProviderInstance
	for _, p := range msg.providers {
		// The server refuses a pool on a disabled instance, so it is not
		// offered.
		if !p.Disabled {
			open = append(open, p)
		}
	}
	if len(open) == 0 {
		m.dialog = errorDialog("New pool", "no provider instance in this project takes new pools; register one with `discobox admin provider create`")
		return nil
	}
	return m.newPoolForm(msg.server, open)
}

// newPoolForm is the create form: a name, a provider instance, the OS and the
// sizes, what `discobox admin pool create` asks for. A size left blank is not
// sent, so the provider's default holds.
func (m *Model) newPoolForm(server string, providers []ProviderInstance) tea.Cmd {
	name := textRow("name", "Name", "work", "")
	name.required = "give the pool a name"
	choices := make([]choice, 0, len(providers))
	for _, p := range providers {
		choices = append(choices, choice{key: p.ID, label: p.Name, hint: p.Type})
	}
	provider := pickRow("provider", "Provider", choices...)
	osRow := pickRow("os", "Sandbox OS",
		choice{key: "linux", label: "linux", hint: "every provider"},
		choice{key: "darwin", label: "darwin", hint: "a VM provider whose driver boots macOS"})
	rows := append([]formRow{name, provider, osRow}, poolSizeRows(Pool{})...)
	var d *dialog
	d = formDialog("New pool", newForm(rows...), func(f *form) tea.Cmd {
		cpus, memory, storage, why := readPoolSizes(f)
		if why != "" {
			f.err = why
			return nil
		}
		pool := NewPool{Name: f.value("name"), ProviderID: f.chosen("provider"), SandboxOS: f.chosen("os"), CPUVCPUs: cpus, MemoryBytes: memory, StorageBytes: storage}
		return m.createPool(server, pool, d)
	})
	d.body = "The provider and the OS cannot change once the pool is made. A size left blank is the provider's default."
	d.keys = []hint{says("↑↓ moves"), says("←→ chooses"), pressing("enter creates", "enter"), pressing("esc cancels", "esc")}
	m.dialog = d
	return nil
}

// poolCreatedMsg is a create's answer, with the form it was sent from so a
// refusal reopens it with what was typed.
type poolCreatedMsg struct {
	server     string
	pool       Pool
	form, wait *dialog
	err        error
}

func (m *Model) createPool(server string, pool NewPool, form *dialog) tea.Cmd {
	wait := statusDialog("New pool", "creating "+pool.Name+"…")
	m.dialog = wait
	return func() tea.Msg {
		created, err := m.ds.CreatePool(m.ctx, server, pool)
		return poolCreatedMsg{server: server, pool: created, form: form, wait: wait, err: err}
	}
}

// poolCreated takes a create's answer the way harnessVariantCreated does: a
// refusal reopens the form over its own wait card, and a pool made is the one
// the cursor lands on.
func (m *Model) poolCreated(msg poolCreatedMsg) tea.Cmd {
	waiting := m.dialog == msg.wait
	if msg.err != nil {
		if waiting && m.session.serverName(msg.server) == m.configServer() {
			msg.form.form.err = fmt.Sprintf("not created: %v", msg.err)
			m.dialog = msg.form
			return nil
		}
		// The header has moved to another server, so the form is not
		// reopened over it; its wait card goes all the same, since what it
		// says is being waited for is over.
		if waiting {
			m.dialog = nil
		}
		return m.report(true, "pool: %v", msg.err)
	}
	if waiting {
		m.dialog = nil
	}
	if m.session.serverName(msg.server) != m.configServer() {
		return nil
	}
	// The pool made is where the cursor lands, once a listing holding it is
	// in; the read is the page's poll like any other.
	m.poolRows.selectID = msg.pool.ID
	return tea.Batch(m.report(false, "created pool %q", msg.pool.Name), m.loadPools())
}

// editPoolForm renames and resizes a pool. Its provider is shown and locked:
// the server never changes it.
func (m *Model) editPoolForm(server string, pool Pool) tea.Cmd {
	name := textRow("name", "Name", "", pool.Name)
	name.required = "a pool needs a name"
	provider := poolProvider(pool)
	providerRow := textRow("provider", "Provider", "", provider)
	providerRow.locked, providerRow.why = true, provider
	rows := append([]formRow{name, providerRow}, poolSizeRows(pool)...)
	d := formDialog("Edit "+pool.Name, newForm(rows...), func(f *form) tea.Cmd {
		cpus, memory, storage, why := readPoolSizes(f)
		if why != "" {
			f.err = why
			return nil
		}
		update := PoolUpdate{}
		if n := f.value("name"); n != pool.Name {
			update.Name = &n
		}
		if cpus != pool.CPUVCPUs {
			update.CPUVCPUs = &cpus
		}
		if memory != pool.MemoryBytes {
			update.MemoryBytes = &memory
		}
		if storage != pool.StorageBytes {
			update.StorageBytes = &storage
		}
		if update.CPUVCPUs != nil || update.MemoryBytes != nil || update.StorageBytes != nil {
			return m.confirmResizePool(server, pool, update)
		}
		return m.savePool(server, pool, update)
	})
	d.body = "The provider is fixed when the pool is made. A size left blank is the provider's default."
	d.keys = []hint{says("↑↓ moves"), pressing("enter saves", "enter"), pressing("esc leaves it alone", "esc")}
	m.dialog = d
	return nil
}

// confirmResizePool asks before a size change (ADR 26-12-15-029 §3): a
// provider that cannot resize a machine in place replaces it, which stops the
// boxes on it. A rename asks nothing, so one typed with the sizes is saved
// whatever the answer: with the sizes on yes, and alone on no.
func (m *Model) confirmResizePool(server string, pool Pool, update PoolUpdate) tea.Cmd {
	what := section{label: "what changes", fields: []field{
		{label: "pool", value: pool.Name, tone: toneAccent},
	}}
	what.lines = []line{{text: "its machine may be replaced to take the new size, which stops the boxes on it", tone: toneAlert}}
	// The card asks about the size alone, so it says what happens to a
	// rename typed with it: saved whatever the answer, Esc included.
	if update.Name != nil {
		what.lines = append(what.lines, line{text: "the new name " + strconv.Quote(*update.Name) + " is saved either way"})
	}
	d := confirmDialog("Resize pool", "", func(string) tea.Cmd {
		return m.savePool(server, pool, update)
	})
	d.sections = []section{what}
	d.answerLabel = "resize " + pool.Name + "?"
	// The costly answer is yes.
	d.defaultNo = true
	// No is no to the resize, not to the edit: a rename asks nothing (ADR
	// 26-12-15-029 §3), so one typed beside the sizes is still saved.
	if update.Name != nil {
		d.onCancel = func() tea.Cmd {
			return m.savePool(server, pool, PoolUpdate{Name: update.Name})
		}
	}
	m.dialog = d
	return nil
}

// savePool writes an edit back, naming what changed. Nothing changed is not an
// error and not a write: it closes and says so, as saveSecret does.
//
// A rename and new sizes are two writes, the rename first. The server refuses
// a whole update over one size it does not take, and the resize card has said
// the name is saved either way (confirmResizePool). A refused rename stops
// there, and the pool keeps its sizes.
func (m *Model) savePool(server string, was Pool, update PoolUpdate) tea.Cmd {
	var did []string
	var writes []PoolUpdate
	if update.Name != nil {
		did = append(did, "renamed "+was.Name+" to "+*update.Name)
		writes = append(writes, PoolUpdate{Name: update.Name})
	}
	if update.CPUVCPUs != nil || update.MemoryBytes != nil || update.StorageBytes != nil {
		did = append(did, "resized "+was.Name)
		sizes := update
		sizes.Name = nil
		writes = append(writes, sizes)
	}
	if len(did) == 0 {
		m.dialog = nil
		return m.report(false, "%s is unchanged", was.Name)
	}
	return m.runPoolAction(strings.Join(did, ", "), "saving "+was.Name+"…", func() error {
		for i, write := range writes {
			err := m.ds.UpdatePool(m.ctx, server, was.ID, write)
			switch {
			case err == nil:
			case i > 0:
				return fmt.Errorf("%s, but did not resize it: %w", did[0], err)
			case len(writes) > 1:
				return fmt.Errorf("neither renamed nor resized %s: %w", was.Name, err)
			default:
				return err
			}
		}
		return nil
	})
}

// poolSizeRows are the size fields of the create and edit forms, holding
// pool's sizes; a blank one is the provider's default, as a flag left off
// `discobox admin pool create` is.
func poolSizeRows(pool Pool) []formRow {
	value := ""
	if pool.CPUVCPUs > 0 {
		value = strconv.FormatFloat(pool.CPUVCPUs, 'f', -1, 64)
	}
	cpus := textRow("cpus", "CPUs", "provider default", value)
	cpus.hint = "vCPUs, such as 2 or 0.5; blank is the provider's default"
	memory := textRow("memory", "Memory", "provider default", sizeField(pool.MemoryBytes))
	memory.hint = "a size such as 512m or 8g; blank is the provider's default"
	storage := textRow("storage", "Storage", "provider default", sizeField(pool.StorageBytes))
	storage.hint = "a size such as 20g; no provider takes one today, so leave it blank"
	return []formRow{cpus, memory, storage}
}

// readPoolSizes reads the size fields, zero for a blank one, or why one cannot be
// read: the sizes are read as the CLI's flags read them (bytesize.Parse).
func readPoolSizes(f *form) (cpus float64, memory, storage int64, why string) {
	if text := strings.TrimSpace(f.value("cpus")); text != "" {
		n, err := strconv.ParseFloat(text, 64)
		if err != nil || n <= 0 || math.IsInf(n, 0) || math.IsNaN(n) {
			return 0, 0, 0, fmt.Sprintf("CPUs: %q is not a positive number of vCPUs", text)
		}
		cpus = n
	}
	for _, size := range []struct {
		key, label string
		to         *int64
	}{{"memory", "memory", &memory}, {"storage", "storage", &storage}} {
		text := strings.TrimSpace(f.value(size.key))
		if text == "" {
			continue
		}
		n, err := bytesize.Parse(text)
		if err != nil {
			return 0, 0, 0, size.label + ": " + err.Error()
		}
		*size.to = n
	}
	return cpus, memory, storage, ""
}

// sizeField writes a size so bytesize.Parse reads back exactly the same bytes:
// in the largest binary unit it is a whole number of, blank for none.
func sizeField(n int64) string {
	if n <= 0 {
		return ""
	}
	for _, unit := range []struct {
		letter string
		bytes  int64
	}{{"t", 1 << 40}, {"g", 1 << 30}, {"m", 1 << 20}, {"k", 1 << 10}} {
		if n%unit.bytes == 0 {
			return strconv.FormatInt(n/unit.bytes, 10) + unit.letter
		}
	}
	return strconv.FormatInt(n, 10)
}

// confirmRemovePool asks before deleting: a pool goes with what its provider
// runs for it, and nothing brings that back.
func (m *Model) confirmRemovePool(server string, pool Pool) tea.Cmd {
	goes := section{label: "what goes", fields: []field{
		{label: "pool", value: pool.Name, tone: toneAccent},
	}}
	goes.lines = []line{{text: "what its provider runs for it is removed with it", tone: toneAlert}}
	d := confirmDialog("Remove pool", "", func(string) tea.Cmd {
		// The server takes the delete and tears the pool down after it, so
		// the row stays, as removing, until that is done.
		return m.runPoolAction("removing "+pool.Name+"; it leaves the list once what its provider runs is gone", "removing "+pool.Name+"…", func() error {
			return m.ds.DeletePool(m.ctx, server, pool.ID)
		})
	})
	d.sections = []section{goes}
	d.answerLabel = "remove " + pool.Name + "?"
	// The costly answer is yes.
	d.defaultNo = true
	m.dialog = d
	return nil
}

func (m *Model) viewPools() string {
	m.zones.push(bodyLeft+m.logoColumn(), m.pageBodyTop())
	body := m.poolRows.view(m.st, &m.zones)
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

// poolsChrome is what the page costs in rows before a single pool is drawn,
// the same as the harnesses page: see harnessesChrome.
const poolsChrome = 8

// poolHints is the bottom line here: the actions the pool under the cursor can
// take.
func (m *Model) poolHints() []hint {
	var out []hint
	if pool := m.poolRows.current(); pool != nil {
		for _, a := range poolActions(*pool) {
			if a.enabled {
				out = append(out, keyed(a.key, a.key, a.label))
			}
		}
	} else {
		out = append(out, keyed("n", "n", "new pool"))
	}
	if m.manyServers() {
		out = append(out, says("←→ server"))
	}
	return append(out, pressing("Esc back", "esc"))
}

// The pool cards are the console's view of a pool's snapshots (ADR
// 26-11-17-316 §7): what each pool holds, builds and failed to build, and what
// one discobox was made from. Both are palette commands with no key: they are
// a diagnosis of snapshot builds, not something a person managing pools needs
// on a key (ADR 26-12-15-029 §3). The Pools page lists the pools themselves;
// whether the cards ever move onto it is that ADR's open question. The text is
// the data source's, written by the commands' own code.

// Their titles.
const (
	poolSnapshotsTitle = "Pool snapshots"
	startedFromTitle   = "Started from"
)

// poolCardMsg is one pool card read, with the wait card it was read behind.
type poolCardMsg struct {
	wait              *dialog
	title, titleRight string
	body              string
	err               error
}

// openPoolSnapshots reads the configured server's pools for their card.
func (m *Model) openPoolSnapshots() tea.Cmd {
	server := m.configServer()
	wait := statusDialog(poolSnapshotsTitle, "reading the pools…")
	m.dialog = wait
	ctx, ds := m.ctx, m.ds
	return func() tea.Msg {
		body, err := ds.PoolSnapshots(ctx, server)
		if err != nil {
			err = fmt.Errorf("cannot read the pools: %w", err)
		}
		return poolCardMsg{wait: wait, title: poolSnapshotsTitle, body: body, err: err}
	}
}

// openStartedFrom reads what one discobox was made from, on its own server.
func (m *Model) openStartedFrom(box Sandbox) tea.Cmd {
	name := displayName(box)
	wait := statusDialog(startedFromTitle, "reading what "+name+" started from…")
	m.dialog = wait
	ctx, ds, server, id := m.ctx, m.ds.ForServer(box.Server), box.Server, box.ID
	return func() tea.Msg {
		body, err := ds.StartedFrom(ctx, server, id)
		if err != nil {
			err = fmt.Errorf("cannot read what %s started from: %w", name, err)
		}
		return poolCardMsg{wait: wait, title: startedFromTitle, titleRight: name, body: body, err: err}
	}
}

// poolCard replaces the wait card with what was read, and only that card:
// one given up, or replaced by something else, is left as it is (REVIEW.md).
func (m *Model) poolCard(msg poolCardMsg) tea.Cmd {
	if m.dialog != msg.wait {
		return nil
	}
	if msg.err != nil {
		m.dialog = errorDialog(msg.title, msg.err.Error())
		return nil
	}
	d := m.readableDialog(msg.title, cardText(msg.body))
	d.titleRight = msg.titleRight
	m.dialog = d
	return nil
}
