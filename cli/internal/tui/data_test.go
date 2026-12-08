package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

// The base column prefers the reported position and marks dirt or commits ahead.
func TestSandboxBase(t *testing.T) {
	t.Parallel()
	spawn := Sandbox{Branch: "main", Commit: "1111111"}
	cases := []struct {
		name string
		s    Sandbox
		want string
	}{
		{"spawn position until a report", spawn, "main@1111111"},
		{"spawn snapshot star", Sandbox{Branch: "main", Commit: "1111111", Dirty: true}, "main@1111111*"},
		{"reported position displaces spawn",
			Sandbox{Branch: "main", Commit: "1111111", Git: GitState{Known: true, Branch: "feature", Commit: "1111111"}},
			"feature@1111111"},
		{"reported dirt stars even a clean spawn",
			Sandbox{Branch: "main", Commit: "1111111", Git: GitState{Known: true, Branch: "main", Commit: "2222222", Dirty: true}},
			"main@2222222*"},
		{"a report of clean clears the spawn star",
			Sandbox{Branch: "main", Commit: "1111111", Dirty: true, Git: GitState{Known: true, Branch: "main", Commit: "1111111"}},
			"main@1111111"},
		{"committed work ahead of spawn wears the up arrow",
			Sandbox{Branch: "main", Commit: "1111111", Git: GitState{Known: true, Branch: "main", Commit: "2222222"}},
			"main@2222222⇡"},
		{"clean on the spawn commit is unmarked",
			Sandbox{Branch: "main", Commit: "1111111", Git: GitState{Known: true, Branch: "main", Commit: "1111111"}},
			"main@1111111"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.s.base(); got != tc.want {
				t.Fatalf("base = %q, want %q", got, tc.want)
			}
		})
	}
}

// A working tree git calls clean but that lacks submodules the box never got
// is partial; dirt and committed work still say more.
func TestSandboxChangesNamesAPartialCheckout(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		git  GitState
		want string
	}{
		{GitState{Known: true, Commit: "1111111", Partial: true}, "partial"},
		{GitState{Known: true, Commit: "1111111", Partial: true, Dirty: true}, "dirty"},
		{GitState{Known: true, Commit: "2222222", Partial: true}, "ready"},
		{GitState{Known: true, Commit: "1111111"}, "clean"},
	} {
		if got := (Sandbox{Commit: "1111111", Git: tc.git}).changes(); got != tc.want {
			t.Errorf("changes(%+v) = %q, want %q", tc.git, got, tc.want)
		}
	}
}

// Attach asks the power axis, not the lifecycle one. The case that matters is
// the errored box with a healthy container: displayState reports `error` for a
// latched failure whatever the container is doing (ADR 0034 §5), and refusing
// on that made archive/unarchive the only way to reach work that was never
// unreachable.
func TestSandboxAttachable(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		s    Sandbox
		want bool
	}{
		{"running", Sandbox{State: StateRunning, HasRuntime: true}, true},
		{"stopped starts on demand", Sandbox{State: StateStopped, HasRuntime: true}, true},
		{"errored with a container", Sandbox{State: StateError, HasRuntime: true}, true},
		{"errored with no container", Sandbox{State: StateError}, false},
		{"starting, before any agent has reported", Sandbox{State: StateStarting}, true},
		{"repairing, with the container gone", Sandbox{State: StateRepairing}, true},
		{"archived, whatever a stale report said", Sandbox{State: StateArchived, HasRuntime: true}, false},
		{"nothing has reported at all", Sandbox{State: StateStopped}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.s.attachable(); got != tc.want {
				t.Fatalf("attachable = %t, want %t", got, tc.want)
			}
		})
	}
}

// The reason names the obstacle, not the row's state: the two ways to have no
// container are undone by different things.
func TestAttachWhyNamesTheObstacle(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		s    Sandbox
		want string
	}{
		{"archived points at unarchive", Sandbox{State: StateArchived}, "unarchive"},
		{"no container points at repair", Sandbox{State: StateError}, "repair"},
		{"attachable has nothing to say", Sandbox{State: StateError, HasRuntime: true}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := attachWhy(true, []Sandbox{tc.s})
			if tc.want == "" {
				if got != "" {
					t.Fatalf("why = %q, want none", got)
				}
				return
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("why = %q, want it to mention %q", got, tc.want)
			}
		})
	}
}

// repair is offered on every box but an archived one: a box can be broken
// behind any state, and only unarchive brings an archived one back.
func TestRepairableIsAnythingButArchived(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		s    Sandbox
		want bool
	}{
		{"errored with a container", Sandbox{State: StateError, HasRuntime: true}, true},
		{"errored with no container", Sandbox{State: StateError}, true},
		{"never reported on", Sandbox{State: StateStopped}, true},
		{"running", Sandbox{State: StateRunning, HasRuntime: true}, true},
		{"stopped, with a container", Sandbox{State: StateStopped, HasRuntime: true}, true},
		{"paused", Sandbox{State: StatePaused, HasRuntime: true}, true},
		{"starting", Sandbox{State: StateStarting}, true},
		{"repairing", Sandbox{State: StateRepairing}, true},
		{"archived is unarchived instead", Sandbox{State: StateArchived}, false},
		{"archived and errored is still unarchived", Sandbox{State: StateArchived, HasRuntime: true}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.s.repairable(); got != tc.want {
				t.Fatalf("repairable = %t, want %t", got, tc.want)
			}
		})
	}
}

// A discobox created under another client identity says so; one created under
// this one says nothing, and neither does any row when this window cannot say
// what identity it is itself.
func TestSandboxElsewhere(t *testing.T) {
	t.Parallel()
	const here = "host_0123456789abcdef"
	const there = "host_zzzz456789abcdef"
	me := Session{HostID: here, Host: "wilma"}
	cases := []struct {
		name    string
		s       Sandbox
		session Session
		want    string
	}{
		{"from this identity", Sandbox{OriginHostID: here, OriginHost: "wilma"}, me, ""},
		{"no origin recorded", Sandbox{}, me, ""},
		{"this identity unknown", Sandbox{OriginHostID: there, OriginHost: "betty"}, Session{Host: "wilma"}, ""},
		{"another machine", Sandbox{OriginHostID: there, OriginHost: "betty"}, me, "from betty (host_zzzz45)"},
		{"another machine with no hostname", Sandbox{OriginHostID: there}, me, "from host_zzzz45"},
		// Another identity on this very machine: a second account, or a
		// container that did not keep the id it generated last time. Naming
		// the hostname there would read as a mistake, so the id says it alone.
		{"another identity on this machine",
			Sandbox{OriginHostID: there, OriginHost: "wilma"}, me, "from host_zzzz45"},
		{"hostname compared case-insensitively",
			Sandbox{OriginHostID: there, OriginHost: "WILMA"}, me, "from host_zzzz45"},
		{"an unknown local hostname suppresses nothing",
			Sandbox{OriginHostID: there, OriginHost: "wilma"}, Session{HostID: here}, "from wilma (host_zzzz45)"},
		{"an identity somebody set themselves is said whole",
			Sandbox{OriginHostID: "ci", OriginHost: "runner"}, me, "from runner (ci)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.s.elsewhere(tc.session); got != tc.want {
				t.Fatalf("elsewhere = %q, want %q", got, tc.want)
			}
		})
	}
}

// A discobox's tags follow its name on its row, as many as leave the name room
// to be read, and none on a window too narrow for even one (ADR 0136).
func TestARowShowsTheTagsItHasRoomFor(t *testing.T) {
	t.Parallel()
	box := Sandbox{ID: "sbx_one", Name: "fix the reaper", State: StateRunning, Tags: []string{"ticket=ENG-12", "wip"}}
	row := func(width int) string {
		l := newSandboxList(Session{})
		l.width = width
		line, _ := l.row(newStyles(false), &zones{}, box, 0, 0, false)
		return ansi.Strip(line)
	}
	if wide := row(160); !strings.Contains(wide, "fix the reaper #ticket=ENG-12 #wip") {
		t.Fatalf("wide row = %q, want the name followed by both tags", wide)
	}
	narrow := row(40)
	if strings.Contains(narrow, "#") {
		t.Fatalf("narrow row = %q, want the tags dropped before the name is squeezed", narrow)
	}
	if !strings.Contains(narrow, "fix the") {
		t.Fatalf("narrow row = %q, want the name kept", narrow)
	}
}

// A row draws what the box's program is doing after its name, as the
// server's activity, never part of the name (ADR 26-11-19-075 §3): the name
// is drawn whole first, and the activity takes only the room left over.
func TestARowDrawsTheActivityAfterTheName(t *testing.T) {
	t.Parallel()
	box := Sandbox{ID: "sbx_one", Name: "fix the reaper", Activity: "1 shell still running", State: StateRunning}
	row := func(width int) string {
		l := newSandboxList(Session{})
		l.width = width
		line, _ := l.row(newStyles(false), &zones{}, box, 0, 0, false)
		return ansi.Strip(line)
	}
	if wide := row(160); !strings.Contains(wide, "fix the reaper: 1 shell still running") {
		t.Fatalf("wide row = %q, want the name followed by the activity", wide)
	}
	if narrow := row(56); !strings.Contains(narrow, "fix the reaper: 1") || strings.Contains(narrow, "still") {
		t.Fatalf("narrow row = %q, want the name whole and the activity cut", narrow)
	}
}

// A row tagged with a status draws the tag in the status's color, blocked
// over ready, and leaves the row itself unpainted — as it does
// a row waiting on a credential request, which says so with its red `!`.
func TestAStatusTagColorsItsTagNotItsRow(t *testing.T) {
	t.Parallel()
	st := newStyles(true)
	for _, tc := range []struct {
		tags    []string
		pending int
		want    string
	}{
		{[]string{"ready", "issue=4"}, 0, st.readyText.Render("#ready")},
		{[]string{"blocked"}, 0, st.blockedText.Render("#blocked")},
		{[]string{"blocked", "ready"}, 0, st.blockedText.Render("#blocked")},
		{nil, 1, st.statusER.Render("!")},
	} {
		l := newSandboxList(Session{})
		l.width = 160
		box := Sandbox{ID: "sbx_one", Name: "fix the reaper", State: StateRunning, Tags: tc.tags, PendingRequests: tc.pending}
		line, _ := l.row(st, &zones{}, box, 0, 0, false)
		if strings.HasPrefix(line, "\x1b[48;5;") {
			t.Errorf("tags %v: row = %q, want it unpainted", tc.tags, line)
		}
		if !strings.Contains(line, tc.want) {
			t.Errorf("tags %v: row = %q, want it to draw %q", tc.tags, line, tc.want)
		}
	}
}

// The status is the last tag a narrowing row gives up: the tag is the only
// place the row says it.
func TestARowKeepsItsPullRequestStatusLongest(t *testing.T) {
	t.Parallel()
	box := Sandbox{ID: "sbx_one", Name: "fix the reaper", State: StateRunning, Tags: []string{"issue=4", "ticket=ENG-12", "ready"}}
	shown := 0
	for width := 40; width <= 160; width++ {
		l := newSandboxList(Session{})
		l.width = width
		line, _ := l.row(newStyles(false), &zones{}, box, 0, 0, false)
		line = ansi.Strip(line)
		if strings.Contains(line, "#") {
			shown++
			if !strings.Contains(line, "fix the reaper #ready") {
				t.Fatalf("width %d: row = %q, want #ready first among the tags it shows", width, line)
			}
		}
	}
	if shown == 0 {
		t.Fatal("no width showed a tag")
	}
}
