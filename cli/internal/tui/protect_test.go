package tui

import (
	"strings"
	"testing"
)

// protectedSandbox is wedgedSandbox's running sibling, protected.
func protectedSandbox() Sandbox {
	return Sandbox{
		ID: "sbx_guarded", Name: "guarded", State: StateRunning, HasRuntime: true, Protected: true,
		Harness: "claude", OriginKey: testKey("/src/disco2"), Branch: "main", Commit: "a3f9c21",
	}
}

// L protects the box under the cursor, and on a protected box it is
// unprotect instead (ADR 26-12-21-993).
func TestProtectKeyProtectsAndUnprotects(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		box  Sandbox
		want string
	}{
		{wedgedSandbox(), "protect sbx_wedged"},
		{protectedSandbox(), "unprotect sbx_guarded"},
	} {
		ds := newFakeSource(tc.box)
		m := newTestModel(t, ds)
		send(t, m, keyPress("tab"), keyPress(protectKey))
		if got := strings.Join(ds.did, ","); got != tc.want {
			t.Fatalf("did = %q, want %q", got, tc.want)
		}
	}
}

// Archive and purge on a protected box say why they cannot proceed and send
// nothing, and the status line says the box under the cursor is protected
// (ADR 26-12-21-993 §5).
func TestAProtectedBoxRefusesArchiveAndSaysSo(t *testing.T) {
	t.Parallel()
	ds := newFakeSource(protectedSandbox())
	m := newTestModel(t, ds)
	send(t, m, keyPress("tab"))
	if !strings.Contains(m.statusIdentity(), "protected") {
		t.Fatalf("status identity = %q, want it to say the box is protected", m.statusIdentity())
	}
	for _, a := range m.actions(m.list.targets()) {
		switch a.label {
		case "archive", "purge":
			if a.enabled {
				t.Fatalf("%s is offered on a protected box", a.label)
			}
			if !strings.Contains(a.why, "protected") || !strings.Contains(a.why, "unprotect") {
				t.Fatalf("%s why = %q, want it to say the box is protected and how to clear it", a.label, a.why)
			}
		case "protect":
			t.Fatal("a protected box is offered protect, not unprotect")
		}
	}
	send(t, m, keyPress("x"))
	if len(ds.did) != 0 {
		t.Fatalf("did = %v, want no archive sent", ds.did)
	}
	if m.dialog == nil {
		t.Fatal("archive of a protected box put up no reason")
	}
}
