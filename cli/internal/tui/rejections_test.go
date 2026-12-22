package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/discobox-ai/discobox/pkg/secretroute"
)

// The band's whole first job: say which credential was refused and where.
//
// From inside a discobox a refused credential is indistinguishable from
// Discobox failing to deliver one, so the bar has to answer "is this the
// product or is this my token" before it offers to do anything about it.
func TestTheRefusedBandNamesTheCredentialAndTheHost(t *testing.T) {
	t.Parallel()
	m, _ := workspaceWithRejection(t, harnessRejection())

	row := ansi.Strip(m.viewRejectedBanner(120))
	for _, want := range []string{"Claude Code", "refused", "api.anthropic.com"} {
		t.Run(want, func(t *testing.T) {
			if !strings.Contains(row, want) {
				t.Fatalf("band = %q, want it to say %q", row, want)
			}
		})
	}
}

// A harness warning includes the sign-in advice and the dismiss key.
func TestTheRefusedHarnessBandIsAWarningToDismiss(t *testing.T) {
	t.Parallel()
	m, _ := workspaceWithRejection(t, harnessRejection())

	row := ansi.Strip(m.viewRejectedBanner(160))
	if strings.Contains(row, "click") {
		t.Fatalf("band = %q, want no call to press", row)
	}
	// A box can provoke the refusal, so the band points away from it.
	if !strings.Contains(row, "sign in again with discobox admin harness login") {
		t.Fatalf("band = %q, want it to say to sign in again from a client", row)
	}
	if !strings.HasSuffix(strings.TrimRight(row, " "), m.leader()+" "+bannerDismissKey+"  ✕") {
		t.Fatalf("band = %q, want it to end on the dismiss key and its ✕", row)
	}
	if strings.Contains(row, m.leader()+" "+rejectedKey) {
		t.Fatalf("band = %q, want no key that does nothing", row)
	}
}

// The inert band offers only dismissal.
func TestTheRefusedHarnessBandHasNothingToPress(t *testing.T) {
	t.Parallel()
	m, ds := workspaceWithRejection(t, harnessRejection())
	before := len(ds.calls())

	row := ansi.Strip(m.viewRejectedBanner(120))
	if !strings.Contains(row, "Claude Code sign-in refused") || !strings.Contains(row, "api.anthropic.com") {
		t.Fatalf("band = %q, want it still to warn", row)
	}
	if strings.Contains(strings.ToLower(row), "click to") {
		t.Fatalf("band = %q, want no call to action on a harness's refused login", row)
	}

	drain(t, m, m.openRejectedRemedy(m.paneBox), 0)
	if m.dialog != nil {
		t.Fatalf("dialog = %s, want nothing opened for a harness's refused login", describe(m.dialog))
	}
	if calls := ds.calls(); len(calls) != before {
		t.Fatalf("calls = %v, want nothing read", calls[before:])
	}
	// The refusal key directs the person to a sign-in from a client.
	if m.status != signInElsewhere {
		t.Fatalf("status = %q, want %q", m.status, signInElsewhere)
	}
	if got := m.bannerShowing(); got != bannerRejected {
		t.Fatalf("banner = %v, want the warning still up", got)
	}

	// The palette agrees: its remedy is off, with the reason, rather than an
	// enabled command that does nothing.
	box := m.paneBox
	if c := commandNamed(t, m, &box, "rejections"); c.enabled || !strings.Contains(c.why, "nothing to open") {
		t.Fatalf("rejections command = enabled %v (%s), want it off with the reason", c.enabled, c.why)
	}
}

// A refused secret's remedy is still in the palette.
func TestTheRefusedSecretIsRemediedFromThePalette(t *testing.T) {
	t.Parallel()
	m, _ := workspaceWithRejection(t, secretRejection())
	box := m.paneBox
	if c := commandNamed(t, m, &box, "rejections"); !c.enabled {
		t.Fatalf("rejections command off (%s), want it on for a refused secret", c.why)
	}
}

// The key a harness's band names is the one that does something to it: the
// dismiss, not the refusal's own key, which opens nothing there. A secret's
// band still names its own key, which opens the card.
func TestTheRefusedHarnessBandNamesTheDismissKey(t *testing.T) {
	t.Parallel()
	m, _ := workspaceWithRejection(t, harnessRejection())
	row := ansi.Strip(m.viewRejectedBanner(120))
	if want := m.leader() + " " + bannerDismissKey + "  ✕"; !strings.HasSuffix(strings.TrimRight(row, " "), want) {
		t.Fatalf("band = %q, want it to end %q", row, want)
	}

	m, _ = workspaceWithRejection(t, secretRejection())
	row = ansi.Strip(m.viewRejectedBanner(120))
	if want := m.leader() + " " + rejectedKey + "  ✕"; !strings.HasSuffix(strings.TrimRight(row, " "), want) {
		t.Fatalf("band = %q, want it to end %q", row, want)
	}
}

// A credential no harness owns is replaced out here: replacing a value is not
// something that can be done from inside the box.
func TestTheRefusedBandPlacesEveryRemedyOutsideTheBox(t *testing.T) {
	t.Parallel()
	m, _ := workspaceWithRejection(t, secretRejection())

	row := strings.ToLower(ansi.Strip(m.viewRejectedBanner(120)))
	if !strings.Contains(row, "on this machine") {
		t.Fatalf("band = %q, want it to say where the credential is replaced", row)
	}
}

// A harness credential is refused for every discobox running that harness, not
// only the one that happened to send the request that found out.
func TestARefusedHarnessCredentialMarksEveryBoxOnThatHarness(t *testing.T) {
	t.Parallel()
	m, _ := workspaceWithRejection(t, harnessRejection())

	onHarness := Sandbox{ID: "sbx_elsewhere", Name: "another box", HarnessID: "harness_claude"}
	if !m.hasRejection(onHarness) {
		t.Fatal("a second box on the same harness was not marked")
	}
	other := Sandbox{ID: "sbx_other", Name: "codex box", HarnessID: "harness_codex"}
	if m.hasRejection(other) {
		t.Fatal("a box on a different harness was marked")
	}
}

// A credential every config holding it shares is refused for each of their
// boxes, as the server's events say, not only for the config the band names.
func TestARefusedSharedCredentialMarksTheBoxesOfEveryHarnessHoldingIt(t *testing.T) {
	t.Parallel()
	rejection := harnessRejection()
	rejection.HarnessConfigIDs = []string{rejection.HarnessConfigID, "harness_variant"}
	m, _ := workspaceWithRejection(t, rejection)

	if !m.hasRejection(Sandbox{ID: "sbx_variant", HarnessID: "harness_variant"}) {
		t.Fatal("a box on a variant holding the credential was not marked")
	}
	if m.hasRejection(Sandbox{ID: "sbx_other", HarnessID: "harness_codex"}) {
		t.Fatal("a box on a harness not holding it was marked")
	}
}

// Anything else is about the discobox that ran into it: a project token that
// failed in one box says nothing about a box that has never used it.
func TestARefusedProjectSecretMarksOnlyTheBoxThatSawIt(t *testing.T) {
	t.Parallel()
	m, _ := workspaceWithRejection(t, secretRejection())

	if !m.hasRejection(Sandbox{ID: "sbx_one", HarnessID: "harness_claude"}) {
		t.Fatal("the box that saw the rejection was not marked")
	}
	if m.hasRejection(Sandbox{ID: "sbx_two", HarnessID: "harness_claude"}) {
		t.Fatal("a box that never used the credential was marked")
	}
}

// A refused credential outranks everything, the request an agent makes about it
// above all: the agent took the 401 and asked for a credential, so the two are
// one event and the request is the half that cannot be usefully answered.
func TestARefusedCredentialOutranksTheRequestItProvoked(t *testing.T) {
	t.Parallel()
	ready := readySandboxes()
	ds := newFakeSource(ready...)
	ds.rejections = []SecretRejection{{
		SecretID: "sec_claude", SecretName: "claude-code", Host: "api.anthropic.com",
		Reason: "unrefreshable", HarnessConfigID: "harness_claude", HarnessConfigName: "Claude Code",
		EnvName: "ANTHROPIC_API_KEY", FirstSeen: time.Now().Add(-time.Hour),
	}}
	m := newTestModel(t, ds)
	ready[0].HarnessID = "harness_claude"
	m.list.setAll(ready)
	box := ready[0]
	m.paneBox = box
	m.toolShown = &pane{tool: "diff"}
	m.setSecretRejections(ds.rejections)

	if got := m.bannerShowing(); got != bannerRejected {
		t.Fatalf("banner = %v, want the refused credential", got)
	}

	// The agent's own reaction to the 401 must not displace it.
	m.requests = map[string][]CredentialRequest{box.ID: {waitingRequest()}}
	if got := m.bannerShowing(); got != bannerRejected {
		t.Fatalf("banner = %v, want the refusal to stay up with a request behind it", got)
	}
	// With room after the sign-in advice, the band also explains the queued request.
	row := ansi.Strip(m.viewRejectedBanner(160))
	if !strings.Contains(row, "waiting behind it") {
		t.Fatalf("band = %q, want it to say a request is queued", row)
	}

	// Dealt with, and the queue moves on: the request is next, then nothing.
	m.setSecretRejections(nil)
	if got := m.bannerShowing(); got != bannerCredential {
		t.Fatalf("banner = %v, want the request once the refusal is cleared", got)
	}
	m.requests = nil
	if got := m.bannerShowing(); got != bannerNone {
		t.Fatalf("banner = %v, want no band once both are gone", got)
	}
}

// The refusal is the one thing to act on, so the request queued behind it does
// not throb either: one moving thing on a screen, and it is not this.
func TestAQueuedRequestBehindARefusalDoesNotThrob(t *testing.T) {
	t.Parallel()
	m, _ := workspaceWithRejection(t, harnessRejection())
	m.st = newStyles(true)
	m.requests = map[string][]CredentialRequest{m.paneBox.ID: {waitingRequest()}}

	if cmd := m.armBannerPulse(); cmd != nil || m.pulsing {
		t.Fatal("a request behind a refusal started the throb")
	}
}

// The throb is for an agent stopped mid-sentence with somebody in the loop. A
// credential that has been dead for an hour will still be dead in a minute, and
// a second moving bar would spend the attention the first one is for.
func TestTheRefusedBandDoesNotThrob(t *testing.T) {
	t.Parallel()
	m, _ := workspaceWithRejection(t, harnessRejection())
	m.st = newStyles(true)

	if cmd := m.armBannerPulse(); cmd != nil || m.pulsing {
		t.Fatal("the refused credential's band got a clock")
	}
}

// On a narrow window the harness band drops its advice whole rather than cut
// it: "sign in again" alone would read as the box the refusal showed in.
func TestTheRefusedHarnessBandNeverCutsItsAdvice(t *testing.T) {
	t.Parallel()
	m, _ := workspaceWithRejection(t, harnessRejection())
	m.requests = map[string][]CredentialRequest{m.paneBox.ID: {waitingRequest()}}
	for width := 60; width <= 200; width++ {
		row := ansi.Strip(m.viewRejectedBanner(width))
		if strings.Contains(row, "sign in") && !strings.Contains(row, signInElsewhere) {
			t.Fatalf("band at %d = %q, want the advice whole or not at all", width, row)
		}
		if strings.Contains(row, "waiting") && !strings.Contains(row, "waiting behind it") {
			t.Fatalf("band at %d = %q, want the waiting note whole or not at all", width, row)
		}
	}
	if row := ansi.Strip(m.viewRejectedBanner(90)); !strings.Contains(row, "sign-in refused") || strings.Contains(row, "sign in") {
		t.Fatalf("band at 90 = %q, want the headline and no advice", row)
	}
}

// The report a press gives is cut from the middle on a narrow status line, and
// no cut may leave "sign in again" without where: a box can provoke the
// refusal, so the advice never reads as "sign in again" here.
func TestTheRefusedHarnessReportNeverLosesWhereToSignIn(t *testing.T) {
	t.Parallel()
	for room := 1; room <= 80; room++ {
		got := truncateMiddle(signInElsewhere, room)
		if strings.Contains(got, "sign in again") && !strings.Contains(got, "harness login") {
			t.Fatalf("report at %d = %q, want where to sign in kept with it", room, got)
		}
	}
}

// Pressing it for any other secret opens the card that replaces the value —
// which is the whole of that remedy.
func TestPressingTheRefusedBandOpensTheSecretCard(t *testing.T) {
	t.Parallel()
	m, ds := workspaceWithRejection(t, secretRejection())
	ds.projectSecrets = []Secret{{ID: "sec_gh", Name: "GitHub token", Type: "token", Routes: []secretroute.Route{{Hosts: []string{"api.github.com"}}}}}

	drain(t, m, m.openRejectedRemedy(m.paneBox), 0)

	if m.dialog == nil || !strings.Contains(m.dialog.title, "GitHub token") {
		t.Fatalf("dialog = %s, want the card for the refused credential", describe(m.dialog))
	}
}

// The secrets screen answers the same question from the same read: which of
// these credentials does not work. What stands on a credential matters less
// than whether it works at all.
func TestTheSecretsScreenMarksARefusedCredential(t *testing.T) {
	t.Parallel()
	m, _ := workspaceWithRejection(t, secretRejection())
	m.secrets.setAll([]Secret{
		{ID: "sec_gh", Name: "GitHub token", Routes: []secretroute.Route{{Hosts: []string{"api.github.com"}}}},
		{ID: "sec_openai", Name: "OpenAI key", Routes: []secretroute.Route{{Hosts: []string{"api.openai.com"}}}},
	})
	m.secrets.width, m.secrets.height = 100, 4

	var zones zones
	view := ansi.Strip(m.secrets.view(m.st, &zones, true))
	lines := strings.Split(view, "\n")
	var refused, working string
	for _, row := range lines {
		switch {
		case strings.Contains(row, "GitHub token"):
			refused = row
		case strings.Contains(row, "OpenAI key"):
			working = row
		}
	}
	if !strings.Contains(refused, "refused") {
		t.Fatalf("row = %q, want the refused credential to say so", refused)
	}
	if strings.Contains(working, "refused") {
		t.Fatalf("row = %q, want an unaffected credential left alone", working)
	}
}

// A credential that has been replaced stops being news: the band goes, and the
// panes get their rows back.
func TestClearingARejectionTakesTheBandAway(t *testing.T) {
	t.Parallel()
	m, _ := workspaceWithRejection(t, harnessRejection())

	if m.bannerShowing() != bannerRejected {
		t.Fatalf("banner = %v, want the refused credential", m.bannerShowing())
	}
	m.setSecretRejections(nil)
	if got := m.bannerShowing(); got != bannerNone {
		t.Fatalf("banner = %v, want none once the credential was replaced", got)
	}
}

func harnessRejection() SecretRejection {
	//nolint:gosec // G101: an environment variable name, which is what this
	// whole feature is about naming; there is no credential in this package.
	return SecretRejection{
		SecretID:          "sec_claude",
		SecretName:        "claude-code oauth",
		SecretType:        "oauth",
		Host:              "api.anthropic.com",
		Reason:            "refresh-failed",
		EnvName:           "ANTHROPIC_API_KEY",
		SandboxID:         "sbx_one",
		HarnessConfigID:   "harness_claude",
		HarnessConfigName: "Claude Code",
		FirstSeen:         time.Now().Add(-time.Hour),
		LastSeen:          time.Now().Add(-time.Minute),
	}
}

func secretRejection() SecretRejection {
	return SecretRejection{
		SecretID:   "sec_gh",
		SecretName: "GitHub token",
		SecretType: "token",
		Host:       "api.github.com",
		Reason:     "unrefreshable",
		SandboxID:  "sbx_one",
		FirstSeen:  time.Now().Add(-time.Hour),
		LastSeen:   time.Now().Add(-time.Minute),
	}
}

// workspaceWithRejection is a window looking at a discobox with one refused
// credential against it.
func workspaceWithRejection(t *testing.T, rejection SecretRejection) (*Model, *fakeSource) {
	t.Helper()
	boxes := testSandboxes()
	ds := newFakeSource(boxes...)
	ds.rejections = []SecretRejection{rejection}
	m := newTestModel(t, ds)
	// The band reads the listing's row, which carries the harness as the
	// workspace's does.
	boxes[0].HarnessID = "harness_claude"
	m.list.setAll(boxes)
	m.paneBox = boxes[0]
	// A tool window is a workspace as far as the band is concerned: the bar is
	// drawn over whatever the screen is showing.
	m.toolShown = &pane{tool: "diff"}
	m.setSecretRejections(ds.rejections)
	return m, ds
}

// The fix goes where the credential lives. The harnesses and secrets screens act
// on the server the header names; a refused credential's band acts on the
// credential's own server, which need not be the same one — and replacing the
// other server's secret of the same name is the mistake ADR 0131 §2 exists to
// prevent.
func TestTheRefusedBandsRemedyGoesToTheCredentialsServer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		rejection SecretRejection
		want      string
	}{
		{"secret", secretRejection(), "Secrets@beta"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rejection := tc.rejection
			rejection.Server = "beta"
			m, ds := workspaceWithRejection(t, rejection)
			m.session.Servers = []string{"alpha", "beta"}
			// The header is on the primary; the box and its credential are on
			// beta.
			m.list.server = ""
			m.paneBox.Server = "beta"
			m.setSecretRejections([]SecretRejection{rejection})
			ds.secretsOn = map[string][]Secret{"beta": {{ID: "sec_gh", Name: "GitHub token", Type: "token"}}}

			drain(t, m, m.openRejectedRemedy(m.paneBox), 0)

			calls := strings.Join(ds.calls(), " ")
			if !strings.Contains(calls, tc.want) {
				t.Fatalf("calls = %s, want %s", calls, tc.want)
			}
			if strings.Contains(calls, "@alpha") {
				t.Fatalf("calls = %s, want nothing sent to the server the header names", calls)
			}
		})
	}
}

// A box on one server is not affected by a credential refused on another: IDs
// are only unique within a server.
func TestARejectionOnlyMarksBoxesOnItsOwnServer(t *testing.T) {
	t.Parallel()
	rejection := harnessRejection()
	rejection.Server = "beta"
	m, _ := workspaceWithRejection(t, rejection)
	m.session.Servers = []string{"alpha", "beta"}
	m.setSecretRejections([]SecretRejection{rejection})

	onBeta := Sandbox{ID: "sbx_b", HarnessID: "harness_claude", Server: "beta"}
	onAlpha := Sandbox{ID: "sbx_a", HarnessID: "harness_claude", Server: "alpha"}
	if !m.hasRejection(onBeta) {
		t.Fatal("a box on the credential's own server was not marked")
	}
	if m.hasRejection(onAlpha) {
		t.Fatal("a box on another server was marked by a harness ID that only means something on beta")
	}
}

// A key bound by hand for a provider with routes of a person's own is its
// harness's all the same, and shows on the harness's boxes, but no sign-in
// replaces it: its band offers the new value, not a sign-in that refuses the
// provider. A key at a variable a sign-in covers keeps the sign-in advice.
func TestTheRemedyFollowsWhatTheRefusedSecretIs(t *testing.T) {
	t.Parallel()
	pi := Harness{
		ID: "harness_claude", Name: "pi",
		Secrets: []HarnessSecret{{Name: "ANTHROPIC_API_KEY", OneOf: "anthropic"}, {Name: "ANTHROPIC_AUTH_TOKEN", OneOf: "anthropic"}},
		Providers: []HarnessProvider{
			{ID: "anthropic", EnvName: "ANTHROPIC_AUTH_TOKEN", Account: "Claude"},
			{ID: "custom", EnvName: "CUSTOM_API_KEY", Key: true, Manual: true},
		},
	}
	for _, tc := range []struct {
		name, envName string
		signIn        bool
	}{
		{"a key a sign-in covers", "ANTHROPIC_API_KEY", true},
		{"its numbered account", "ANTHROPIC_API_KEY_2", true},
		{"a key for manual routes", "CUSTOM_API_KEY", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rejection := harnessRejection()
			rejection.EnvName = tc.envName
			rejection.SandboxID = "sbx_other"
			m, _ := workspaceWithRejection(t, rejection)
			m.harnesses.setAll([]Harness{pi})

			if !m.hasRejection(m.paneBox) {
				t.Fatal("the refusal is not shown on a box of the harness that owns it")
			}
			if got := m.signInReplaces(rejection); got != tc.signIn {
				t.Fatalf("signInReplaces = %v, want %v", got, tc.signIn)
			}
			row := ansi.Strip(m.viewRejectedBanner(160))
			if got := strings.Contains(row, signInElsewhere); got != tc.signIn {
				t.Fatalf("band = %q, sign-in advice shown %v, want %v", row, got, tc.signIn)
			}
			if !tc.signIn && !strings.Contains(row, tc.envName+" refused") {
				t.Fatalf("band = %q, want it to name the key by its variable", row)
			}
		})
	}
}
