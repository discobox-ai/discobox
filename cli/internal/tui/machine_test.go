package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

// A machine short of memory says so first on the machine row, before the
// agent's figures are known too (ADR 26-12-02-595 §3).
func TestMachineTextLeadsWithAHostMemoryWarning(t *testing.T) {
	st := newStyles(true)
	reason := "1.1 GiB of 32.0 GiB available; swap 7.8 GiB used"
	known := Resources{Known: true, CPUVCPUs: 2, CPUCapacity: 8, MemoryBytes: 4 << 30, MemoryCapacity: 16 << 30, HostMemory: reason}

	if text := ansi.Strip(machineText(st, known, 200)); !strings.HasPrefix(text, "⚠ short of memory: "+reason+" · cpu 2/8") {
		t.Fatalf("machine row = %q, want it to lead with the warning", text)
	}
	if text := ansi.Strip(machineText(st, Resources{HostMemory: reason}, 200)); text != "⚠ short of memory: "+reason {
		t.Fatalf("machine row with no figures known = %q, want the warning alone", text)
	}
	if text := machineText(st, Resources{}, 200); text != "" {
		t.Fatalf("machine row with nothing to say = %q", text)
	}
}

// As the row narrows, the figures behind the warning go first, then the
// warning's own figures, whole and from the right, then its label is cut. No
// figure is ever cut: "1.1 GiB of 3…" reads as a machine of 3 GiB.
func TestMachineTextShortensTheWarningByWholeFigures(t *testing.T) {
	st := newStyles(true)
	reason := "1.1 GiB of 32.0 GiB available; swap 7.8 GiB used"
	known := Resources{Known: true, CPUVCPUs: 2, CPUCapacity: 8, HostMemory: reason}
	full := "⚠ short of memory: " + reason
	for _, tc := range []struct {
		avail int
		want  string
	}{
		{ansi.StringWidth(full), full},
		{ansi.StringWidth(full) - 1, "⚠ short of memory: 1.1 GiB of 32.0 GiB available"},
		{40, "⚠ short of memory"},
		{10, "⚠ short o…"},
	} {
		if got := ansi.Strip(machineText(st, known, tc.avail)); got != tc.want {
			t.Errorf("at %d cells: %q, want %q", tc.avail, got, tc.want)
		}
	}
	if text := ansi.Strip(machineText(st, Resources{Known: true, CPUVCPUs: 4.25, CPUCapacity: 2}, 5)); text != "" {
		t.Fatalf("a figure too wide for the row was drawn as %q, want nothing", text)
	}
}
