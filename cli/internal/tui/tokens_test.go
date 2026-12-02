package tui

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/discobox-ai/discobox/pkg/modelusage"
)

// A conversation re-sent whole reads as cache, so the reporter's case needs
// the share beside the count.
var reusedBox = modelusage.Counts{Input: 1_000_000, CacheRead: 38_316_000, CacheWrite: 1_500_000, Output: 384_000}

// The row carries a discobox's tokens under the "tokens" label, and a
// discobox no pool has counted draws a dot, never a zero.
func TestTheRowShowsADiscoboxsTokens(t *testing.T) {
	t.Parallel()
	sandboxes := testSandboxes()
	sandboxes[0].Tokens = Tokens{Known: true, Total: reusedBox}
	m := newTestModel(t, newFakeSource(sandboxes...))
	send(t, m, keyPress("tab"), sizeMsg(180, 40))

	row := ansi.Strip(rowFor(t, m, "fix flaky pool"))
	at := strings.Index(row, "41.2M")
	if at < 0 {
		t.Fatalf("row %q does not carry the tokens", row)
	}
	var header string
	for _, line := range frame(m) {
		if line = ansi.Strip(line); strings.Contains(line, "tokens") && strings.Contains(line, "disk") {
			header = line
		}
	}
	if header == "" {
		t.Fatalf("no tokens header in\n%s", frameText(m))
	}
	if got, want := lipgloss.Width(header[:strings.Index(header, "tokens")]), lipgloss.Width(row[:at]); got != want {
		t.Errorf("the tokens label is at %d, the figure at %d:\n%s\n%s", got, want, header, row)
	}

	other := ansi.Strip(rowFor(t, m, "exec/terminal"))
	if strings.Contains(other, " 0 ") {
		t.Errorf("row %q draws a zero for a discobox nothing counted", other)
	}

	// Narrower, the tokens are the first column the row gives up, and their
	// label goes with them.
	send(t, m, sizeMsg(120, 40))
	if row := ansi.Strip(rowFor(t, m, "fix flaky pool")); strings.Contains(row, "41.2M") || !strings.Contains(row, "+142") {
		t.Errorf("at 120 columns the row kept the tokens over the diff: %q", row)
	}
	if strings.Contains(frameText(m), "tokens") {
		t.Errorf("at 120 columns the tokens label outlived its column:\n%s", frameText(m))
	}
}

func TestTokenSplit(t *testing.T) {
	if got, want := tokenSplit(reusedBox), "41.2M (93% cached, 1.0M in, 1.5M written, 384.0K out)"; got != want {
		t.Fatalf("tokenSplit = %q, want %q", got, want)
	}
	if got := tokenSplit(modelusage.Counts{}); got != "0" {
		t.Fatalf("tokenSplit of nothing = %q", got)
	}
}

// The banner carries the focused discobox's tokens after its resources: the
// total and its split, the task since its latest send, and its login's plan
// windows, as the secret holds them. They are given up before the resources,
// the split first, then the plan.
func TestTheBannerCarriesTheDiscoboxsTokens(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		d, m, ds := busyWorkspace(t)
		counted := testSandboxes()
		counted[0].Ports = []Port{{Number: 5173, Protocol: "http"}, {Number: 8443, Protocol: "https"}}
		counted[0].Usage = Usage{Known: true, CPUPercent: 12, MemoryBytes: 1_288_490_189, MemoryPercent: 4, DiskKnown: true, DiskBytes: 3_650_722_202, DiskPercent: 10}
		task := modelusage.Counts{Input: 2_000, CacheRead: 120_000, Output: 3_000}
		counted[0].Tokens = Tokens{Known: true, Total: reusedBox, Task: &task, LoginIDs: []string{"sec_1"}, Plans: []SecretPlan{{
			ObservedAt: time.Now(),
			Windows: []modelusage.PlanWindow{{Name: "5h", Utilization: 0.42}, {Name: "7d", Utilization: 0.9},
				{Name: "overage", Utilization: 1, ResetsAt: time.Now().Add(-time.Minute)}},
		}}}
		ds.mu.Lock()
		ds.sandboxes = counted
		ds.mu.Unlock()
		d.dispatch(tickMsg{})
		nameRow := func() string { return ansi.Strip(windowLines(m)[0]) }

		d.dispatch(sizeMsg(640, 40))
		d.wait("the tokens", func() bool { return strings.Contains(nameRow(), "tokens 41.2M") })
		for _, want := range []string{"cpu 12% (4.2/24)", "tokens 41.2M (93% cached", "task 125.0K (96% cached", "plan 5h 42% · 7d 90%"} {
			if !strings.Contains(nameRow(), want) {
				t.Fatalf("the banner does not carry %q: %q", want, nameRow())
			}
		}
		// The plan says how old it is, and a window that has reset since is
		// not shown as current.
		if row := nameRow(); !strings.Contains(row, "7d 90% · "+ago(time.Now(), time.Now())) || strings.Contains(row, "overage") {
			t.Fatalf("the banner's plan = %q, want its age and no window past its reset", row)
		}

		// Narrower, the split goes before anything else does.
		d.dispatch(sizeMsg(420, 40))
		if row := nameRow(); strings.Contains(row, "in,") || !strings.Contains(row, "tokens 41.2M (93% cached)  task 125.0K (96% cached)") {
			t.Fatalf("at 420 columns the banner did not give up the split first: %q", row)
		}

		// Every narrower width gives the tokens up before the machine's
		// halves, and the plan before the task: no banner keeps the tokens
		// without the halves, or the plan without the task.
		for width := 400; width >= 200; width -= 10 {
			d.dispatch(sizeMsg(width, 40))
			row := nameRow()
			if strings.Contains(row, "tokens") && !strings.Contains(row, "cpu 12% (4.2/24)") {
				t.Fatalf("at %d columns the banner kept the tokens over the machine's halves: %q", width, row)
			}
			if strings.Contains(row, "plan") && !strings.Contains(row, "task") {
				t.Fatalf("at %d columns the banner kept the plan over the task: %q", width, row)
			}
		}
	})
}

// A credential's plan windows are on its detail, the account's place, with
// how old they are; a window nearly spent is an alert.
func TestTheCredentialShowsItsPlanUsage(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	secret := Secret{Type: "oauth", Plan: &SecretPlan{ObservedAt: now.Add(-4 * time.Minute), Windows: []modelusage.PlanWindow{
		{Name: "5h", Utilization: 0.42, ResetsAt: now.Add(2*time.Hour + 13*time.Minute)},
		{Name: "7d", Utilization: 0.9},
	}}}
	planOf := func(secret Secret) *field {
		for _, f := range describeSecret(secret, now)[0].fields {
			if f.label == "plan usage" {
				return &f
			}
		}
		return nil
	}
	got := planOf(secret)
	if got == nil {
		t.Fatalf("the credential's detail has no plan usage: %+v", describeSecret(secret, now))
	}
	if want := "5h 42% resets " + shortDuration(2*time.Hour+13*time.Minute) + " · 7d 90% · " + ago(now.Add(-4*time.Minute), now); got.value != want || got.tone != toneAlert {
		t.Fatalf("plan usage = %q (tone %v), want %q as an alert", got.value, got.tone, want)
	}
	if f := planOf(Secret{Type: "oauth"}); f != nil {
		t.Fatalf("a credential no response reported a plan for shows %q", f.value)
	}
}
