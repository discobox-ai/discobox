package tui

import (
	"errors"
	"slices"
	"strings"
	"testing"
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
