package tui

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/cli/internal/bytesize"
)

// commandNamed is the palette's command with id, for box (nil for none).
func commandNamed(t *testing.T, m *Model, box *Sandbox, id string) consoleCommand {
	t.Helper()
	for _, c := range m.consoleCommands(box) {
		if c.id == id {
			return c
		}
	}
	t.Fatalf("no %s command", id)
	return consoleCommand{}
}

// The pool snapshots command reads the configured server's pools and puts what
// the data source wrote up as a card to read (ADR 26-11-17-316 §7).
func TestPoolSnapshotsCommandOpensItsCard(t *testing.T) {
	t.Parallel()
	ds := newFakeSource(testSandboxes()...)
	ds.poolSnapshots = "Pool Default (default)\nSnapshots: 1 held, 1 building, 0 failed"
	m := newTestModel(t, ds)
	send(t, m, sizeMsg(100, 30))

	c := commandNamed(t, m, nil, "pools")
	if !c.enabled || c.targeted || len(c.prefixKeys) != 0 {
		t.Fatalf("pools command = enabled %v, targeted %v, keys %v; want an enabled palette command with no key", c.enabled, c.targeted, c.prefixKeys)
	}
	drain(t, m, c.run(m, Sandbox{}), 0)
	if m.dialog == nil || m.dialog.title != poolSnapshotsTitle || !strings.Contains(m.dialog.body, "1 held, 1 building") {
		t.Fatalf("dialog = %+v, want the pool snapshots card", m.dialog)
	}
}

// A card read behind a wait card replaces only that card: one the person has
// closed, or moved past, is not brought back over what they are doing.
func TestPoolCardReplacesOnlyItsWaitCard(t *testing.T) {
	t.Parallel()
	ds := newFakeSource(testSandboxes()...)
	ds.poolSnapshots = "Pool Default"
	m := newTestModel(t, ds)
	send(t, m, sizeMsg(100, 30))

	read := commandNamed(t, m, nil, "pools").run(m, Sandbox{})
	if m.dialog == nil || m.dialog.kind != dlgStatus {
		t.Fatalf("dialog = %+v, want a wait card while the pools are read", m.dialog)
	}
	m.busy = "somebody else's line"
	m.dialog = nil // closed before the answer came
	send(t, m, run(t, read))
	if m.dialog != nil {
		t.Fatalf("a card went up after its wait card was closed: %+v", m.dialog)
	}
	if m.busy != "somebody else's line" {
		t.Errorf("busy line = %q, want it left alone", m.busy)
	}
}

// The started-from command asks about the chosen box on its own server, works
// on a stopped box too (it was made from something all the same), and titles
// the card with the box.
func TestStartedFromCommandAsksAboutTheBox(t *testing.T) {
	t.Parallel()
	ds := newFakeSource(testSandboxes()...)
	ds.poolSnapshots = "Started from: snapshot 3f2a91c0e4d1"
	m := newTestModel(t, ds)
	send(t, m, sizeMsg(100, 30))

	box := testSandboxes()[2]
	if box.State != StateStopped {
		t.Fatalf("test box is %s, want a stopped one", box.State)
	}
	c := commandNamed(t, m, &box, "startedfrom")
	if !c.enabled || !c.targeted {
		t.Fatalf("started from on a stopped box = enabled %v (%s), targeted %v", c.enabled, c.why, c.targeted)
	}
	if none := commandNamed(t, m, nil, "startedfrom"); none.enabled {
		t.Error("started from is enabled with no box")
	}
	drain(t, m, c.run(m, box), 0)
	if m.dialog == nil || m.dialog.title != startedFromTitle || m.dialog.titleRight != displayName(box) || !strings.Contains(m.dialog.body, "snapshot 3f2a91c0e4d1") {
		t.Fatalf("dialog = %+v, want the started-from card for %s", m.dialog, box.ID)
	}
	if !slices.Contains(ds.onServer, "StartedFrom@/"+box.ID) {
		t.Errorf("asked %v, want StartedFrom for %s", ds.onServer, box.ID)
	}
}

// A card that cannot be read says why, naming what it could not read.
func TestPoolCardFailureIsReported(t *testing.T) {
	t.Parallel()
	ds := newFakeSource(testSandboxes()...)
	ds.poolSnapshotsErr = errors.New("403 forbidden")
	m := newTestModel(t, ds)
	send(t, m, sizeMsg(100, 30))
	drain(t, m, commandNamed(t, m, nil, "pools").run(m, Sandbox{}), 0)
	if m.dialog == nil || !strings.Contains(m.dialog.body, "cannot read the pools: 403 forbidden") {
		t.Fatalf("dialog = %+v, want the pools' read failure", m.dialog)
	}
	box := testSandboxes()[0]
	m.dialog = nil
	drain(t, m, commandNamed(t, m, &box, "startedfrom").run(m, box), 0)
	if m.dialog == nil || !strings.Contains(m.dialog.body, "cannot read what "+displayName(box)+" started from: 403 forbidden") {
		t.Fatalf("dialog = %+v, want the box's read failure", m.dialog)
	}
}

// poolsFixture is a project with two pools, the first the default, on the
// Pools page.
func poolsFixture(t *testing.T) (*Model, *fakeSource) {
	t.Helper()
	ds := newFakeSource(testSandboxes()...)
	ds.pools = []Pool{
		{ID: "pool-local", Name: "local", Platform: "linux/amd64", Default: true, State: "active", Ready: true, ProviderID: "prov-1", Provider: "lab"},
		{ID: "pool-gpu", Name: "gpu", State: "registering", ProviderID: "prov-2", CPUVCPUs: 8, MemoryBytes: 16 << 30},
	}
	ds.providers = []ProviderInstance{
		{ID: "prov-1", Name: "lab", Type: "docker"},
		{ID: "prov-off", Name: "retired", Type: "docker", Disabled: true},
		{ID: "prov-2", Name: "cloud", Type: "do"},
	}
	m := newTestModel(t, ds)
	send(t, m, sizeMsg(140, 30), keyPress("f5"))
	if !m.poolsOpen {
		t.Fatal("F5 should open the Pools page")
	}
	return m, ds
}

// F5 opens the Pools page, which lists the project's pools with the default
// marked and each one's state, and F5 or Esc put it away (ADR 26-12-15-029 §3).
func TestPoolsPageOpensListsAndCloses(t *testing.T) {
	t.Parallel()
	m, _ := poolsFixture(t)
	out := plainFrame(m)
	for _, want := range []string{"Pools", "2 pools", "local", "gpu", "★ default", "ready", "registering", "linux/amd64", "lab", "8 vCPU · 16G", "prov-2"} {
		if !strings.Contains(out, want) {
			t.Fatalf("pools frame is missing %q:\n%s", want, out)
		}
	}
	send(t, m, keyPress("f5"))
	if m.poolsOpen {
		t.Fatal("F5 should close the Pools page it opened")
	}
	send(t, m, keyPress("f5"), keyPress("esc"))
	if m.poolsOpen {
		t.Fatal("Esc should leave the Pools page")
	}
	// The pages are peers: opening another puts this one away.
	send(t, m, keyPress("f5"), keyPress("f3"))
	if m.poolsOpen || !m.harnessesOpen {
		t.Fatal("F3 from the Pools page should leave it for the harnesses")
	}
}

// The page's palette command opens it; the snapshot cards keep theirs.
func TestPoolsPageHasItsOwnPaletteCommand(t *testing.T) {
	t.Parallel()
	m := newTestModel(t, newFakeSource(testSandboxes()...))
	send(t, m, sizeMsg(100, 30))
	c := commandNamed(t, m, nil, poolPageCommand)
	if c.label != "pools" || c.key != poolsKey {
		t.Fatalf("page command = %q on %q, want \"pools\" on %s", c.label, c.key, poolsKey)
	}
	drain(t, m, c.run(m, Sandbox{}), 0)
	if !m.poolsOpen {
		t.Fatal("the palette command should open the Pools page")
	}
}

// A refreshed listing keeps the cursor on the pool it was on, not the row.
func TestPoolsPageKeepsTheCursorOnThePool(t *testing.T) {
	t.Parallel()
	m, ds := poolsFixture(t)
	send(t, m, keyPress("j"))
	ds.pools = append([]Pool{{ID: "pool-new", Name: "new"}}, ds.pools...)
	send(t, m, keyPress("r"))
	if got := m.poolRows.current(); got == nil || got.ID != "pool-gpu" {
		t.Fatalf("cursor on %+v, want pool-gpu", got)
	}
}

// Create reads the provider instances, offers only those taking new pools,
// and sends the name, the instance and the OS; the pool made is selected.
func TestPoolsPageCreatesAPool(t *testing.T) {
	t.Parallel()
	m, ds := poolsFixture(t)
	send(t, m, keyPress("n"))
	if m.dialog == nil || m.dialog.kind != dlgForm {
		t.Fatalf("dialog = %s, want the create form", describe(m.dialog))
	}
	f := m.dialog.form
	var offered []string
	for _, row := range f.rows {
		if row.key == "provider" {
			for _, c := range row.choices {
				offered = append(offered, c.key)
			}
		}
	}
	if !slices.Equal(offered, []string{"prov-1", "prov-2"}) {
		t.Fatalf("providers offered = %v, want the two open to new pools", offered)
	}
	if f.chosen("os") != "linux" {
		t.Fatalf("os = %q, want linux by default", f.chosen("os"))
	}
	// A name is required.
	send(t, m, keyPress("enter"))
	if len(ds.createdPools) != 0 || m.dialog == nil || !strings.Contains(m.dialog.form.err, "name") {
		t.Fatal("a pool with no name was sent")
	}
	f.set("name", "mac")
	f.choose("provider", "prov-2")
	f.choose("os", "darwin")
	send(t, m, keyPress("enter"))
	want := NewPool{Name: "mac", ProviderID: "prov-2", SandboxOS: "darwin"}
	if len(ds.createdPools) != 1 || ds.createdPools[0] != want {
		t.Fatalf("creates = %+v, want %+v", ds.createdPools, want)
	}
	if m.dialog != nil {
		t.Fatalf("dialog = %s, want none after the create", describe(m.dialog))
	}
	if got := m.poolRows.current(); got == nil || got.ID != "pool-created" {
		t.Fatalf("cursor on %+v, want the pool just made", got)
	}
}

// A refused create reopens the form with what was typed and why.
func TestPoolsPageCreateRefusalReopensTheForm(t *testing.T) {
	t.Parallel()
	m, ds := poolsFixture(t)
	ds.poolErr = errors.New("a pool named mac already exists")
	send(t, m, keyPress("n"))
	m.dialog.form.set("name", "mac")
	send(t, m, keyPress("enter"))
	if m.dialog == nil || m.dialog.kind != dlgForm || m.dialog.form.value("name") != "mac" ||
		!strings.Contains(m.dialog.form.err, "already exists") {
		t.Fatalf("dialog = %s, want the form back with the refusal", describe(m.dialog))
	}
}

// With no provider instance open to new pools there is nothing to create on,
// and the page says how to get one.
func TestPoolsPageCreateWithNoProviderSaysSo(t *testing.T) {
	t.Parallel()
	m, ds := poolsFixture(t)
	ds.providers = []ProviderInstance{{ID: "prov-off", Name: "retired", Disabled: true}}
	send(t, m, keyPress("n"))
	if m.dialog == nil || !m.dialog.err || !strings.Contains(m.dialog.body, "admin provider create") {
		t.Fatalf("dialog = %s, want an error naming the remedy", describe(m.dialog))
	}
}

// An edit sends only what changed, and an edit that changes nothing is
// reported, not written.
func TestPoolsPageEditSendsOnlyWhatChanged(t *testing.T) {
	t.Parallel()
	m, ds := poolsFixture(t)
	send(t, m, keyPress("e"), keyPress("enter"))
	if len(ds.poolUpdates) != 0 || m.dialog != nil || !strings.Contains(m.status, "unchanged") {
		t.Fatalf("updates %+v, status %q; want nothing written and \"unchanged\" said", ds.poolUpdates, m.status)
	}
	send(t, m, keyPress("e"))
	m.dialog.form.set("name", "home")
	send(t, m, keyPress("enter"))
	if len(ds.poolUpdates) != 1 || ds.poolUpdates[0].Name == nil || *ds.poolUpdates[0].Name != "home" {
		t.Fatalf("updates = %+v, want the new name only", ds.poolUpdates)
	}
	if !strings.Contains(plainFrame(m), "home") {
		t.Fatal("the listing should be re-read after the edit")
	}
}

// s makes the pool under the cursor the default; c clears it again.
func TestPoolsPageSetsAndClearsTheDefault(t *testing.T) {
	t.Parallel()
	m, ds := poolsFixture(t)
	send(t, m, keyPress("j"), keyPress("s"))
	if !slices.Equal(ds.poolCalls, []string{"set-default pool-gpu"}) {
		t.Fatalf("calls = %v, want gpu made the default", ds.poolCalls)
	}
	if got := m.poolRows.current(); got == nil || !got.Default {
		t.Fatalf("cursor on %+v, want the new default after the re-read", got)
	}
	send(t, m, keyPress("c"))
	if !slices.Equal(ds.poolCalls, []string{"set-default pool-gpu", "unset-default pool-gpu"}) {
		t.Fatalf("calls = %v, want the default cleared", ds.poolCalls)
	}
	// c on a pool that is not the default has nothing to clear.
	send(t, m, keyPress("c"))
	if len(ds.poolCalls) != 2 || m.dialog == nil || !m.dialog.err {
		t.Fatalf("calls = %v, dialog %s; want a refusal and no call", ds.poolCalls, describe(m.dialog))
	}
}

// Remove asks first, with No the default answer, and then deletes. The
// default pool cannot be removed: the server refuses it, so the page says to
// clear the default first.
func TestPoolsPageRemoveConfirmsAndRefusesTheDefault(t *testing.T) {
	t.Parallel()
	m, ds := poolsFixture(t)
	send(t, m, keyPress("d"))
	if len(ds.poolCalls) != 0 || m.dialog == nil || !m.dialog.err || !strings.Contains(m.dialog.body, "clear the default first") {
		t.Fatalf("calls %v, dialog %s; want the default's removal refused with the remedy", ds.poolCalls, describe(m.dialog))
	}
	send(t, m, keyPress("esc"), keyPress("j"), keyPress("d"))
	if m.dialog == nil || m.dialog.kind != dlgConfirm || !m.dialog.defaultNo {
		t.Fatalf("dialog = %s, want a confirmation defaulting to No", describe(m.dialog))
	}
	send(t, m, keyPress("enter"))
	if len(ds.poolCalls) != 0 {
		t.Fatalf("calls = %v, want Enter to answer No", ds.poolCalls)
	}
	send(t, m, keyPress("d"))
	drain(t, m, m.dialog.action("yes"), 0)
	if !slices.Equal(ds.poolCalls, []string{"delete pool-gpu"}) {
		t.Fatalf("calls = %v, want gpu deleted", ds.poolCalls)
	}
	if len(m.poolRows.all) != 1 || m.poolRows.all[0].ID != "pool-local" {
		t.Fatalf("rows = %+v, want the listing re-read without gpu", m.poolRows.all)
	}
}

// A refused action is shown in a card, since its message carries the remedy.
func TestPoolsPageShowsARefusal(t *testing.T) {
	t.Parallel()
	m, ds := poolsFixture(t)
	ds.poolErr = errors.New("pool is busy")
	send(t, m, keyPress("j"), keyPress("s"))
	if m.dialog == nil || !m.dialog.err || !strings.Contains(m.dialog.body, "pool is busy") {
		t.Fatalf("dialog = %s, want the refusal shown", describe(m.dialog))
	}
}

// A listing read for a server the header has since moved off is dropped, and
// the page is read on the server it moved to.
func TestPoolsPageDropsAnOldServersListing(t *testing.T) {
	t.Parallel()
	m, ds := poolsFixture(t)
	m.list.server = "alpha"
	_ = m.syncConfigServer()
	m.abandonPoolsRead()
	read := m.loadPools()
	m.list.server = "beta"
	_ = m.poolsLoaded(run(t, read).(poolsLoadedMsg))
	if m.poolRows.loaded || len(m.poolRows.all) != 0 {
		t.Fatalf("rows = %+v, want alpha's listing dropped under beta", m.poolRows.all)
	}
	if !slices.Contains(ds.onServer, "Pools@alpha") {
		t.Fatalf("calls = %v, want the read made on alpha", ds.onServer)
	}
}

// A create sends the sizes given, read the way the CLI's flags read them, and
// leaves a blank one to the provider; a size that cannot be read keeps the
// form up with what was typed.
func TestPoolsPageCreatesAPoolWithSizes(t *testing.T) {
	t.Parallel()
	m, ds := poolsFixture(t)
	send(t, m, keyPress("n"))
	f := m.dialog.form
	f.set("name", "big")
	f.choose("provider", "prov-1")
	f.set("memory", "eight")
	send(t, m, keyPress("enter"))
	if len(ds.createdPools) != 0 || m.dialog == nil || !strings.Contains(m.dialog.form.err, "memory") {
		t.Fatalf("creates %+v, dialog %s; want the bad size refused on the form", ds.createdPools, describe(m.dialog))
	}
	f.set("cpus", "2")
	f.set("memory", "8g")
	send(t, m, keyPress("enter"))
	want := NewPool{Name: "big", ProviderID: "prov-1", SandboxOS: "linux", CPUVCPUs: 2, MemoryBytes: 8 << 30}
	if len(ds.createdPools) != 1 || ds.createdPools[0] != want {
		t.Fatalf("creates = %+v, want %+v", ds.createdPools, want)
	}
}

// A new size asks first, defaulting to No, since the pool's machine may be
// replaced to take it (ADR 26-12-15-029 §3); only the size that changed is
// sent, and a rename asks nothing.
func TestPoolsPageResizeAsksFirst(t *testing.T) {
	t.Parallel()
	m, ds := poolsFixture(t)
	send(t, m, keyPress("e"))
	m.dialog.form.set("memory", "16g")
	send(t, m, keyPress("enter"))
	if len(ds.poolUpdates) != 0 || m.dialog == nil || m.dialog.kind != dlgConfirm || !m.dialog.defaultNo {
		t.Fatalf("updates %+v, dialog %s; want a confirmation defaulting to No", ds.poolUpdates, describe(m.dialog))
	}
	if !strings.Contains(plainFrame(m), "replaced") {
		t.Fatalf("the confirmation should say the machine may be replaced:\n%s", plainFrame(m))
	}
	send(t, m, keyPress("enter"))
	if len(ds.poolUpdates) != 0 {
		t.Fatalf("updates = %+v, want Enter to answer No", ds.poolUpdates)
	}
	send(t, m, keyPress("e"))
	m.dialog.form.set("memory", "16g")
	send(t, m, keyPress("enter"))
	drain(t, m, m.dialog.action("yes"), 0)
	u := ds.poolUpdates
	if len(u) != 1 || u[0].MemoryBytes == nil || *u[0].MemoryBytes != 16<<30 || u[0].Name != nil || u[0].CPUVCPUs != nil || u[0].StorageBytes != nil {
		t.Fatalf("updates = %+v, want the memory alone", u)
	}
}

// A size reads back as the field writes it, so an edit that touches nothing
// sends nothing.
func TestSizeFieldRoundTrips(t *testing.T) {
	t.Parallel()
	for _, n := range []int64{0, 512, 64 << 10, 512 << 20, 8 << 30, 3 << 29, 2 << 40} {
		text := sizeField(n)
		if text == "" {
			if n != 0 {
				t.Errorf("sizeField(%d) is blank", n)
			}
			continue
		}
		got, err := bytesize.Parse(text)
		if err != nil || got != n {
			t.Errorf("sizeField(%d) = %q, which reads back as %d, %v", n, text, got, err)
		}
	}
}

// The page's reads are one poll: while a read is out, the beat sends no
// second one, and a read asked for meanwhile goes out once the first lands
// (cli/internal/tui/REVIEW.md).
func TestPoolsPageReadsOneAtATime(t *testing.T) {
	t.Parallel()
	m, ds := poolsFixture(t)
	before := len(ds.onServer)
	first := m.loadPools()
	if first == nil {
		t.Fatal("no read went out with none in flight")
	}
	if again := m.loadPools(); again != nil {
		t.Fatal("a second read went out while the first was in flight")
	}
	_, cmd := m.Update(run(t, first))
	if cmd == nil {
		t.Fatal("the read asked for while the first was out was dropped")
	}
	drain(t, m, cmd, 0)
	if got := len(ds.onServer) - before; got != 2 {
		t.Fatalf("reads = %d, want the first and the one owed", got)
	}
	if !m.poolPoll.since.IsZero() {
		t.Fatal("the poll should be free once both landed")
	}
}

// A failed read is said on the page under its title, not on the status line,
// over the last listing; the next read that lands takes it away.
func TestPoolsPageSaysAFailedReadUntilOneLands(t *testing.T) {
	t.Parallel()
	m, ds := poolsFixture(t)
	ds.mu.Lock()
	ds.poolsListErr = errors.New("connection refused")
	ds.mu.Unlock()
	m.status = ""
	send(t, m, keyPress("r"))
	out := plainFrame(m)
	if !strings.Contains(out, "cannot list the pools: connection refused") || !strings.Contains(out, "gpu") {
		t.Fatalf("want the failure under the title over the last rows:\n%s", out)
	}
	if strings.Contains(m.status, "cannot list") {
		t.Fatalf("status = %q, want the failure kept off the status line", m.status)
	}
	ds.mu.Lock()
	ds.poolsListErr = nil
	ds.mu.Unlock()
	send(t, m, keyPress("r"))
	if strings.Contains(plainFrame(m), "cannot list the pools") {
		t.Fatal("the failure should go once a read lands")
	}
}

// A create refused after the header moved to another server does not reopen
// the form over that server, but its wait card still goes: what it waits for is
// over.
func TestPoolsPageCreateRefusedAfterAServerMoveClosesItsWaitCard(t *testing.T) {
	t.Parallel()
	m, ds := poolsFixture(t)
	ds.poolErr = errors.New("refused")
	m.list.server = "alpha"
	send(t, m, keyPress("n"))
	m.dialog.form.set("name", "mac")
	_, cmd := m.Update(keyPress("enter"))
	if m.dialog == nil || m.dialog.kind != dlgStatus {
		t.Fatalf("dialog = %s, want the wait card", describe(m.dialog))
	}
	m.list.server = "beta"
	drain(t, m, cmd, 0)
	if m.dialog != nil {
		t.Fatalf("dialog = %s, want the wait card gone", describe(m.dialog))
	}
	if !strings.Contains(m.status, "refused") {
		t.Fatalf("status = %q, want the refusal reported", m.status)
	}
}

// A move to another server forgets the last one's failed read and the pool it
// just created: neither is about the server the header now names.
func TestPoolsPageServerMoveForgetsTheLastServersErrorAndSelection(t *testing.T) {
	t.Parallel()
	m, _ := poolsFixture(t)
	m.list.server = "alpha"
	_ = m.syncConfigServer()
	m.poolRows.err = "cannot list the pools: connection refused"
	m.poolRows.selectID = "pool-made-on-alpha"
	m.list.server = "beta"
	_ = m.syncConfigServer()
	if m.poolRows.err != "" || m.poolRows.selectID != "" {
		t.Fatalf("err %q, selectID %q; want both forgotten", m.poolRows.err, m.poolRows.selectID)
	}
	if strings.Contains(plainFrame(m), "cannot list the pools") {
		t.Fatal("the old server's failure is still drawn")
	}
}

// A change of server does not wait for the old server's read: that one is
// canceled, the new server's goes out at once, and the old answer, landing
// late, neither ends the new read nor touches the page.
func TestPoolsPageServerMoveAbandonsTheOldRead(t *testing.T) {
	t.Parallel()
	m, ds := poolsFixture(t)
	m.list.server = "alpha"
	if m.syncConfigServer() == nil || m.poolPoll.since.IsZero() {
		t.Fatal("alpha's read did not go out")
	}
	alpha := poolsLoadedMsg{server: "alpha", read: m.poolPoll.sent, err: errors.New("context canceled")}
	canceled := false
	end := m.poolReadCancel
	m.poolReadCancel = func() { canceled = true; end() }
	_ = m.loadPools() // owed behind alpha's, and dropped with it

	m.list.server = "beta"
	_ = m.syncConfigServer()
	if !canceled {
		t.Error("alpha's read was left running")
	}
	if m.poolPoll.since.IsZero() || m.poolPoll.sent != alpha.read+1 || m.poolPoll.again {
		t.Fatalf("poll = %+v, want beta's read out at once", m.poolPoll)
	}
	if cmd := m.poolsLoaded(alpha); cmd != nil {
		t.Error("the abandoned read's answer sent another")
	}
	if m.poolPoll.since.IsZero() || m.poolRows.err != "" {
		t.Fatalf("poll %+v, err %q; want the late answer to change nothing", m.poolPoll, m.poolRows.err)
	}
	m.poolsLoaded(poolsLoadedMsg{server: "beta", read: m.poolPoll.sent, pools: ds.pools[:1]})
	if !m.poolPoll.since.IsZero() || len(m.pools) != 1 {
		t.Fatalf("poll %+v, pools %d; want beta's answer taken", m.poolPoll, len(m.pools))
	}
	if cmd := m.poolsLoaded(alpha); cmd != nil || len(m.pools) != 1 {
		t.Error("the abandoned answer was taken after beta's landed")
	}
}

// A window whose saved view is on another server than the primary reads that
// server's pools and harnesses, without waiting for the reads that went to the
// primary before the view was known.
func TestSavedViewOnAnotherServerReadsItsConfig(t *testing.T) {
	t.Parallel()
	ds := newFakeSource()
	ds.session.Servers = []string{"alpha", "beta"}
	ds.session.View = ListView{Server: "beta"}
	ds.pools = []Pool{{ID: "pool_b", Name: "beta pool"}}
	m := New(t.Context(), ds)
	_ = m.loadHarnesses()
	if m.loadPools() == nil {
		t.Fatal("the startup read did not go out")
	}
	_, cmd := m.Update(sessionLoadedMsg{session: ds.session})
	drain(t, m, cmd, 0)
	if m.configServer() != "beta" || !slices.Contains(ds.onServer, "Pools@beta") || !slices.Contains(ds.onServer, "Harnesses@beta") {
		t.Fatalf("config server %q, asked %v; want beta's pools and harnesses read", m.configServer(), ds.onServer)
	}
	if len(m.pools) != 1 || len(m.opts.pools) != 1 {
		t.Fatalf("pools = %+v, options = %+v; want beta's on both", m.pools, m.opts.pools)
	}
}

// `discobox run` with its source given creates on the primary, so its window
// opens there whatever server the last one was left on, and the harness
// question is asked of the primary's harnesses.
func TestARunWithItsSourceOpensOnThePrimary(t *testing.T) {
	t.Parallel()
	ds := newFakeSource()
	ds.session.Servers = []string{"alpha", "beta"}
	ds.session.View = ListView{Server: "beta"}
	ds.harnessesOn = map[string][]Harness{
		"":      {{ID: "har_a", Name: "alpha harness"}},
		"alpha": {{ID: "har_a", Name: "alpha harness"}},
		"beta":  {{ID: "har_b", Name: "beta harness", Default: true}},
	}
	m := New(t.Context(), ds, WithRun(RunRequest{NoSource: true}, false))
	_, cmd := m.Update(sessionLoadedMsg{session: ds.session})
	drain(t, m, cmd, 0)
	if m.configServer() != "alpha" {
		t.Fatalf("header = %q, want the primary the run creates on", m.configServer())
	}
	drain(t, m, m.loadHarnesses(), 0)
	if m.dialog == nil || !slices.ContainsFunc(m.dialog.items, func(a action) bool { return a.label == "alpha harness" }) {
		t.Fatalf("dialog = %s, want alpha's harnesses asked about", describe(m.dialog))
	}
}

// The card a run asks its source on opens on the saved server, and waits for
// that server's harnesses: filled in before them, it would drop the harness
// the command named.
func TestARunCardWaitsForTheSavedServersHarnesses(t *testing.T) {
	t.Parallel()
	ds := newFakeSource()
	ds.session.Servers = []string{"alpha", "beta"}
	ds.session.View = ListView{Server: "beta"}
	ds.harnessesOn = map[string][]Harness{
		"":     {{ID: "har_a", Name: "alpha harness", Default: true}},
		"beta": {{ID: "har_b", Name: "beta harness", Default: true}},
	}
	m := New(t.Context(), ds, WithRun(RunRequest{Harness: "typo"}, true))
	drain(t, m, m.loadHarnesses(), 0)
	_, cmd := m.Update(sessionLoadedMsg{session: ds.session})
	if m.pendingRun == nil {
		t.Fatal("the card was filled in before beta's harnesses were read")
	}
	drain(t, m, cmd, 0)
	if m.pendingRun != nil || m.dialog == nil || m.dialog.kind != dlgCreate {
		t.Fatalf("dialog = %s, want the create card", describe(m.dialog))
	}
	if row := m.opts.opts[optHarness]; row.choices[row.idx] != "typo" {
		t.Fatalf("harness = %q of %v, want the one the command named", row.choices[row.idx], row.choices)
	}
}

// The resize card says a rename typed with the size is saved either way, so
// yes saves it even when the server refuses the size, and the failure says
// which half did not happen.
func TestPoolsPageRefusedResizeStillRenames(t *testing.T) {
	t.Parallel()
	m, ds := poolsFixture(t)
	ds.poolSizeErr = errors.New("this provider does not take a storage size")
	send(t, m, keyPress("e"))
	m.dialog.form.set("name", "home")
	m.dialog.form.set("storage", "100g")
	send(t, m, keyPress("enter"), keyPress("y"))
	u := ds.poolUpdates
	if len(u) != 2 || u[0].Name == nil || *u[0].Name != "home" || u[0].StorageBytes != nil || u[1].Name != nil || u[1].StorageBytes == nil {
		t.Fatalf("updates = %+v, want the rename and then the size", u)
	}
	if ds.pools[0].Name != "home" {
		t.Fatalf("pool = %q, want the rename kept", ds.pools[0].Name)
	}
	if m.dialog == nil || !m.dialog.err || !strings.Contains(m.dialog.body, "to home, but did not resize it: this provider does not take") {
		t.Fatalf("dialog = %s, want what was saved and what was refused", describe(m.dialog))
	}
}

// A refused rename stops the edit: the size is not sent, and the failure says
// neither was saved.
func TestPoolsPageRefusedRenameSendsNoSize(t *testing.T) {
	t.Parallel()
	m, ds := poolsFixture(t)
	ds.poolErr = errors.New("a pool with that name exists")
	send(t, m, keyPress("e"))
	m.dialog.form.set("name", "home")
	m.dialog.form.set("memory", "16g")
	send(t, m, keyPress("enter"), keyPress("y"))
	if len(ds.poolUpdates) != 1 || ds.poolUpdates[0].MemoryBytes != nil {
		t.Fatalf("updates = %+v, want the rename alone", ds.poolUpdates)
	}
	if m.dialog == nil || !m.dialog.err || !strings.Contains(m.dialog.body, "neither renamed nor resized") {
		t.Fatalf("dialog = %s, want it to say neither was saved", describe(m.dialog))
	}
}

// A pool with sizes opens its edit form holding them, so an untouched edit
// sends nothing; blanking one sends zero, the provider's default, after the
// resize question.
func TestPoolsPageEditsAPoolWithSizes(t *testing.T) {
	t.Parallel()
	m, ds := poolsFixture(t)
	send(t, m, keyPress("j"), keyPress("e"))
	f := m.dialog.form
	if f.value("cpus") != "8" || f.value("memory") != "16g" || f.value("storage") != "" {
		t.Fatalf("sizes = %q %q %q, want gpu's 8 and 16g and no storage", f.value("cpus"), f.value("memory"), f.value("storage"))
	}
	send(t, m, keyPress("enter"))
	if len(ds.poolUpdates) != 0 || !strings.Contains(m.status, "unchanged") {
		t.Fatalf("updates = %+v, status %q; want an untouched edit to send nothing", ds.poolUpdates, m.status)
	}
	send(t, m, keyPress("e"))
	m.dialog.form.set("memory", "")
	send(t, m, keyPress("enter"), keyPress("y"))
	u := ds.poolUpdates
	if len(u) != 1 || u[0].MemoryBytes == nil || *u[0].MemoryBytes != 0 || u[0].CPUVCPUs != nil {
		t.Fatalf("updates = %+v, want memory cleared to the provider's default alone", u)
	}
}

// No to the resize question is no to the resize alone: a rename typed beside
// it asks nothing and is still saved.
func TestPoolsPageNoToResizeStillRenames(t *testing.T) {
	t.Parallel()
	m, ds := poolsFixture(t)
	send(t, m, keyPress("e"))
	m.dialog.form.set("name", "home")
	m.dialog.form.set("memory", "16g")
	send(t, m, keyPress("enter"))
	if !strings.Contains(plainFrame(m), `the new name "home" is saved either way`) {
		t.Fatalf("the card should say the rename is saved whatever the answer:\n%s", plainFrame(m))
	}
	send(t, m, keyPress("n"))
	u := ds.poolUpdates
	if len(u) != 1 || u[0].Name == nil || *u[0].Name != "home" || u[0].MemoryBytes != nil {
		t.Fatalf("updates = %+v, want the rename alone", u)
	}
}

// Esc on the resize question is the question's default, No: the resize goes
// and the rename typed with it is saved, as the card says.
func TestPoolsPageEscOnResizeStillRenames(t *testing.T) {
	t.Parallel()
	m, ds := poolsFixture(t)
	send(t, m, keyPress("e"))
	m.dialog.form.set("name", "home")
	m.dialog.form.set("memory", "16g")
	send(t, m, keyPress("enter"), keyPress("esc"))
	u := ds.poolUpdates
	if len(u) != 1 || u[0].Name == nil || *u[0].Name != "home" || u[0].MemoryBytes != nil {
		t.Fatalf("updates = %+v, want the rename alone after Esc", u)
	}
}

// CPUs that are not a finite positive number are refused on the form.
func TestPoolsPageRefusesCPUsThatAreNotANumber(t *testing.T) {
	t.Parallel()
	m, ds := poolsFixture(t)
	for _, bad := range []string{"NaN", "Inf", "-1", "0"} {
		send(t, m, keyPress("n"))
		f := m.dialog.form
		f.set("name", "x")
		f.set("cpus", bad)
		send(t, m, keyPress("enter"))
		if len(ds.createdPools) != 0 || m.dialog == nil || !strings.Contains(m.dialog.form.err, "CPUs") {
			t.Fatalf("cpus %q: creates %+v, dialog %s; want it refused", bad, ds.createdPools, describe(m.dialog))
		}
		send(t, m, keyPress("esc"))
	}
}

// enabledPoolActions is the keys of what can be done to p, in menu order.
func enabledPoolActions(p Pool) string {
	var keys string
	for _, a := range poolActions(p) {
		if a.enabled {
			keys += a.key
		}
	}
	return keys
}

// A pool the server is still tearing down keeps the readiness it last had, so
// the row says removing, and nothing is done to it. Once its removal failed the
// row says so ahead of that readiness, and it can be removed again: the server
// retries a second delete at once.
func TestPoolsPageShowsAPoolBeingRemoved(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		pool          Pool
		state, enable string
	}{
		{"being removed", Pool{State: "active", Ready: true, Removing: true}, "removing", "n"},
		{"removal failed", Pool{State: "failed", Ready: true, Removing: true, Message: "no route"}, "failed", "nd"},
		{"creation failed", Pool{State: "failed", Message: "no image"}, "failed", "nesd"},
		{"being removed after its creation failed", Pool{State: "failed", Removing: true}, "removing", "n"},
		{"removal failed on the default", Pool{State: "failed", Removing: true, Default: true, Message: "no route"}, "failed", "nc"},
	} {
		if got := poolStateText(tc.pool); got != tc.state {
			t.Errorf("%s: state = %q, want %q", tc.name, got, tc.state)
		}
		if got := enabledPoolActions(tc.pool); got != tc.enable {
			t.Errorf("%s: actions on = %q, want %q", tc.name, got, tc.enable)
		}
	}
}

// While a pool whose removal failed is still the default, d is off, so the
// other refusals point to clearing the default first.
func TestPoolRemovalFailedOnTheDefaultPointsToClear(t *testing.T) {
	t.Parallel()
	for _, a := range poolActions(Pool{State: "failed", Removing: true, Default: true, Message: "no route"}) {
		if !a.enabled && !strings.Contains(a.why, "clear the default") {
			t.Errorf("%s: why = %q, want it to say to clear the default first", a.key, a.why)
		}
	}
}

// Clearing the default depends only on the pool being it, so that is the
// reason c gives on any other pool, one being removed included.
func TestPoolClearDefaultSaysItIsNotTheDefault(t *testing.T) {
	t.Parallel()
	for _, a := range poolActions(Pool{State: "failed", Removing: true, Message: "no route"}) {
		if a.key == "c" && (a.enabled || a.why != "not the default") {
			t.Errorf("c: enabled = %v, why = %q, want it off as not the default", a.enabled, a.why)
		}
	}
}

// A failed removal says why on the page, on its menu and on a refused action,
// and d sends the delete again.
func TestPoolsPageRetriesAFailedRemoval(t *testing.T) {
	t.Parallel()
	const reason = "delete machine: 403 from the provider"
	m, ds := poolsFixture(t)
	ds.pools[1].State, ds.pools[1].Removing, ds.pools[1].Message = "failed", true, reason
	send(t, m, keyPress("r"))
	if strings.Contains(plainFrame(m), reason) {
		t.Fatalf("the reason belongs to the pool under the cursor only:\n%s", plainFrame(m))
	}
	send(t, m, keyPress("j"))
	if !strings.Contains(plainFrame(m), reason) {
		t.Fatalf("the page should say why the pool under the cursor failed:\n%s", plainFrame(m))
	}
	for _, key := range []string{"e", "s"} {
		send(t, m, keyPress(key))
		if len(ds.poolCalls) != 0 || m.dialog == nil || !m.dialog.err || !strings.Contains(m.dialog.body, reason) {
			t.Fatalf("%s: calls %v, dialog %s; want it refused with the reason", key, ds.poolCalls, describe(m.dialog))
		}
		send(t, m, keyPress("esc"))
	}
	send(t, m, keyPress("."))
	if m.dialog == nil || !strings.Contains(m.dialog.body, reason) {
		t.Fatalf("dialog = %s, want the menu to have the reason", describe(m.dialog))
	}
	send(t, m, keyPress("esc"), keyPress("d"), keyPress("y"))
	if !slices.Equal(ds.poolCalls, []string{"delete pool-gpu"}) {
		t.Fatalf("calls = %v, want the delete sent again", ds.poolCalls)
	}
}

// A pool that sets only its storage does not read as leaving every size to its
// provider.
func TestPoolSizesNamesEverySizeSet(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		pool Pool
		want string
	}{
		{Pool{}, "default size"},
		{Pool{StorageBytes: 100 << 30}, "100G disk"},
		{Pool{CPUVCPUs: 8, MemoryBytes: 16 << 30, StorageBytes: 100 << 30}, "8 vCPU · 16G · 100G disk"},
	} {
		if got := poolSizes(tc.pool); got != tc.want {
			t.Errorf("poolSizes(%+v) = %q, want %q", tc.pool, got, tc.want)
		}
	}
}

// Ctrl-L asks whether the screen is current, so on the page it re-reads the
// pools, and off it does not.
func TestCtrlLRereadsThePoolsOnTheirPage(t *testing.T) {
	t.Parallel()
	m, ds := poolsFixture(t)
	ds.pools[1].Name = "renamed"
	send(t, m, keyPress("ctrl+l"))
	if !strings.Contains(plainFrame(m), "renamed") {
		t.Fatalf("Ctrl-L should re-read the pools:\n%s", plainFrame(m))
	}
	m.closePools()
	if m.rereadPools() != nil {
		t.Fatal("the pools should not be re-read with their page away")
	}
}

// The header's row is cut to its width, never dropped whole: every offer is on
// an 80 column window, and a narrower one keeps help and the way out.
func TestHeaderOffersFitANarrowWindow(t *testing.T) {
	t.Parallel()
	m, _ := poolsFixture(t)
	send(t, m, sizeMsg(80, 24))
	header := func() string { return strings.Split(plainFrame(m), "\n")[headerTop] }
	for _, want := range []string{"F1 help", "F3 harnesses", "F4 secrets", "F5 pools", "quit"} {
		if !strings.Contains(header(), want) {
			t.Errorf("80 columns: no %q in %q", want, header())
		}
	}
	send(t, m, sizeMsg(60, 24))
	if h := header(); !strings.Contains(h, "F1 help") || !strings.Contains(h, "quit") || strings.Contains(h, "F5") {
		t.Errorf("60 columns: %q, want help and quit kept and the last page cut", h)
	}
}
