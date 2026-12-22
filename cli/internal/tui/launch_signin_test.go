package tui

import (
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"

	tea "charm.land/bubbletea/v2"

	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
)

// signedOut is a harness needing one of two variables, to somebody who may
// sign in from here.
var signedOut = sandboxcreate.SignInState{
	State: sandboxcreate.SignInMissing, Unmet: [][]string{{"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN"}},
	ClientSignIn: true, MaySignIn: true, Warning: "no login is delivered",
}

// signedOutSource is a project whose default harness, Claude, is not signed
// in.
func signedOutSource() *fakeSource {
	ds := newFakeSource()
	ds.harnesses[0].SignIn = signedOut
	ds.harnesses[0].Providers = []HarnessProvider{
		{ID: "anthropic-key", EnvName: "ANTHROPIC_API_KEY", Key: true},
		{ID: "anthropic", EnvName: "CLAUDE_CODE_OAUTH_TOKEN", Account: "Claude"},
		{ID: "elsewhere", EnvName: "ELSEWHERE_KEY", Key: true},
	}
	return ds
}

func itemLabels(d *dialog) string {
	if d == nil {
		return ""
	}
	var labels []string
	for _, item := range d.items {
		labels = append(labels, item.label)
	}
	return strings.Join(labels, "|")
}

// submit types a prompt and creates from the card's first source.
func submit(t *testing.T, m *Model) {
	t.Helper()
	send(t, m, typeString("fix it")...)
	send(t, m, keyPress("enter"), keyPress("enter"))
}

// Launching on a harness that is not signed in asks before anything is made.
// Signing in leads, offers the providers that would meet the need and no other,
// and the discobox follows once the harness has its login.
func TestLaunchOffersASignInAndThenCreates(t *testing.T) {
	t.Parallel()
	ds := signedOutSource()
	m := newTestModel(t, ds)
	submit(t, m)

	if got := itemLabels(m.dialog); got != "Sign in|Launch anyway|Cancel" || m.dialog.title != "Claude is not signed in" {
		t.Fatalf("dialog = %s, want the sign-in question", describe(m.dialog))
	}
	if m.dialog.cursor != 0 || len(ds.runs) != 0 {
		t.Fatalf("cursor = %d, runs = %v; want Sign in selected and nothing made", m.dialog.cursor, ds.runs)
	}
	send(t, m, keyPress("enter"))
	if got := itemLabels(m.dialog); got != "anthropic-key|anthropic" {
		t.Fatalf("providers = %q, want those that meet the need", got)
	}
	send(t, m, keyPress("2"))
	if want := "in hc_claude anthropic login"; strings.Join(ds.signIns, "|") != want {
		t.Fatalf("sign-ins = %v, want %s", ds.signIns, want)
	}
	if len(ds.runs) != 1 || promptText(ds.runs[0]) != "fix it" || ds.runs[0].AnsweredWarning != "" {
		t.Fatalf("runs = %+v, want the interrupted run", ds.runs)
	}
}

// One way to sign in is not a choice to make.
func TestLaunchWithOneProviderSignsStraightIn(t *testing.T) {
	t.Parallel()
	ds := signedOutSource()
	ds.harnesses[0].Providers = ds.harnesses[0].Providers[1:]
	m := newTestModel(t, ds)
	submit(t, m)
	send(t, m, keyPress("enter"))
	if len(ds.signIns) != 1 || len(ds.runs) != 1 {
		t.Fatalf("sign-ins = %v, runs = %v; want one of each", ds.signIns, ds.runs)
	}
}

// Launching anyway makes the discobox, and hands on the warning the person has
// just answered so the create doesn't repeat it. It is asked again next time.
func TestLaunchAnyway(t *testing.T) {
	t.Parallel()
	ds := signedOutSource()
	m := newTestModel(t, ds)
	submit(t, m)
	send(t, m, keyPress("2"))
	if len(ds.runs) != 1 || ds.runs[0].AnsweredWarning != signedOut.Warning || len(ds.signIns) != 0 {
		t.Fatalf("runs = %+v, sign-ins = %v; want the run alone, with its warning answered", ds.runs, ds.signIns)
	}
	if !m.harnesses.all[0].SignIn.SignedOut() {
		t.Fatal("launching anyway should leave the harness marked")
	}
}

// A sign-in that fails, one that leaves another login unmet, and leaving the
// provider picker all come back to the question, with nothing made.
func TestLaunchAsksAgainUntilTheHarnessIsSignedIn(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		prepare func(*fakeSource)
		key     string
		note    string
	}{
		"failed":             {prepare: func(ds *fakeSource) { ds.signInErr = errors.New("the page was closed") }, key: "2", note: "the page was closed"},
		"another need":       {prepare: func(ds *fakeSource) { ds.signInLeavesNeed = true }, key: "2"},
		"left at the picker": {prepare: func(*fakeSource) {}, key: "esc"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ds := signedOutSource()
			tt.prepare(ds)
			m := newTestModel(t, ds)
			submit(t, m)
			send(t, m, keyPress("enter"), keyPress(tt.key))
			if got := itemLabels(m.dialog); got != "Sign in|Launch anyway|Cancel" || len(ds.runs) != 0 {
				t.Fatalf("dialog = %s, runs = %v; want the question again", describe(m.dialog), ds.runs)
			}
			if !strings.Contains(m.dialog.body, tt.note) {
				t.Fatalf("body = %q, want it to say %q", m.dialog.body, tt.note)
			}
		})
	}
}

// Cancel and Esc make nothing, and the prompt is still there to send.
func TestCancelingTheSignInQuestionKeepsThePrompt(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"3", "esc"} {
		ds := signedOutSource()
		m := newTestModel(t, ds)
		submit(t, m)
		send(t, m, keyPress(key))
		if m.dialog != nil || len(ds.runs) != 0 || m.prompt.Value() != "fix it" {
			t.Fatalf("%s: dialog = %v, runs = %v, prompt = %q; want the composer as it was", key, m.dialog, ds.runs, m.prompt.Value())
		}
	}
}

// Somebody who can't sign in from here is offered no sign-in, and Launch
// anyway is the default.
func TestLaunchWithoutASignInToOffer(t *testing.T) {
	t.Parallel()
	member, unavailable := signedOut, signedOut
	member.MaySignIn = false
	unavailable.ClientSignIn = false
	for want, state := range map[string]sandboxcreate.SignInState{
		"project admin":        member,
		"discobox secret bind": unavailable,
	} {
		ds := signedOutSource()
		ds.harnesses[0].SignIn = state
		m := newTestModel(t, ds)
		submit(t, m)
		if got := itemLabels(m.dialog); got != "Launch anyway|Cancel" || !strings.Contains(m.dialog.body, want) {
			t.Fatalf("dialog = %s, want no sign-in and %q", describe(m.dialog), want)
		}
		send(t, m, keyPress("enter"))
		if len(ds.runs) != 1 {
			t.Fatalf("runs = %v, want Enter to launch", ds.runs)
		}
	}
}

// Nothing is asked when the server can't say.
func TestLaunchGoesOnWhenTheServerCannotSay(t *testing.T) {
	t.Parallel()
	ds := signedOutSource()
	ds.launchErr = errors.New("404 page not found")
	m := newTestModel(t, ds)
	submit(t, m)
	if len(ds.runs) != 1 {
		t.Fatalf("dialog = %s, runs = %v; want the run", describe(m.dialog), ds.runs)
	}
}

// Choosing a default harness that is not signed in goes on to the sign-in.
func TestChoosingASignedOutDefaultAsksToSignIn(t *testing.T) {
	t.Parallel()
	ds := signedOutSource()
	ds.harnesses[0].Default = false
	m := newTestModel(t, ds)
	submit(t, m)
	if m.dialog == nil || m.dialog.items[0].detail != "set project default · not signed in" {
		t.Fatalf("dialog = %s, want the harness marked in the picker", describe(m.dialog))
	}
	// The fake keeps no default, so make it one as the server would.
	ds.harnesses[0].Default = true
	send(t, m, keyPress("1"))
	if m.dialog == nil || m.dialog.title != "Claude is not signed in" || len(ds.runs) != 0 {
		t.Fatalf("dialog = %s, runs = %v; want the sign-in question", describe(m.dialog), ds.runs)
	}
}

// `discobox run`'s own window ends when the question is turned down, and
// carries on from its wait screen when it is answered.
func TestARunsWindowAsksToSignIn(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ds := signedOutSource()
		d, m := openRun(t, ds, RunRequest{IncludeDirty: "false"})
		d.wait("the sign-in question", func() bool { return strings.HasPrefix(itemLabels(m.dialog), "Sign in|") })
		d.key("esc")
		d.wait("the window to close", func() bool { return m.quit })
		if !errors.Is(m.exitErr, errNothingCreated) || len(ds.runRequests()) != 0 {
			t.Fatalf("exitErr = %v, runs = %+v; want nothing created", m.exitErr, ds.runRequests())
		}
	})
	synctest.Test(t, func(t *testing.T) {
		ds := signedOutSource()
		d, m := openRun(t, ds, RunRequest{IncludeDirty: "false"})
		d.wait("the sign-in question", func() bool { return strings.HasPrefix(itemLabels(m.dialog), "Sign in|") })
		d.key("2")
		d.wait("the workspace", func() bool { return m.primary() != nil && m.dialog == nil })
	})
}

// Whatever step the question is at, the window that is one run shows its wait
// screen or a card, and never the list: after an answer, while a sign-in has
// the terminal, and on the way back from the provider picker. Ctrl-C at any of
// them says nothing was created.
func TestARunsWindowNeverShowsTheListAroundASignIn(t *testing.T) {
	t.Parallel()
	step := func(t *testing.T, d *driver, m *Model, key string) {
		t.Helper()
		_, cmd := m.Update(keyPress(key))
		if m.dialog == nil {
			t.Fatalf("%q left the window on the list:\n%s", key, frameText(m))
		}
		if !errors.Is(m.exitErr, errNothingCreated) {
			t.Fatalf("after %q exitErr = %v, want Ctrl-C here to say nothing was created", key, m.exitErr)
		}
		d.run(cmd)
	}
	synctest.Test(t, func(t *testing.T) {
		ds := signedOutSource()
		d, m := openRun(t, ds, RunRequest{IncludeDirty: "false"})
		m.exec = func(c tea.ExecCommand, done tea.ExecCallback) tea.Cmd {
			if m.dialog == nil {
				t.Errorf("the terminal is handed over with the list behind it")
			}
			return func() tea.Msg {
				c.SetStdin(strings.NewReader(""))
				c.SetStdout(io.Discard)
				c.SetStderr(io.Discard)
				return done(c.Run())
			}
		}
		question := func() bool { return strings.HasPrefix(itemLabels(m.dialog), "Sign in|") }
		picker := func() bool { return strings.HasPrefix(itemLabels(m.dialog), "anthropic-key|") }
		d.wait("the sign-in question", question)
		step(t, d, m, "1")
		d.wait("the providers", picker)
		step(t, d, m, "esc")
		d.wait("the question again", question)
		step(t, d, m, "1")
		d.wait("the providers again", picker)
		step(t, d, m, "2")
		d.wait("the workspace", func() bool { return m.primary() != nil && m.dialog == nil })
		if m.exitErr != nil {
			t.Fatalf("exitErr = %v, want none once the discobox is made", m.exitErr)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		ds := signedOutSource()
		d, m := openRun(t, ds, RunRequest{IncludeDirty: "false"})
		d.wait("the sign-in question", func() bool { return strings.HasPrefix(itemLabels(m.dialog), "Sign in|") })
		d.key("ctrl+c")
		if !m.quit || !errors.Is(m.exitErr, errNothingCreated) || len(ds.runRequests()) != 0 {
			t.Fatalf("quit = %v, exitErr = %v, runs = %+v; want nothing created", m.quit, m.exitErr, ds.runRequests())
		}
	})
}

// The question fits the smallest terminal the window is drawn for.
func TestTheSignInQuestionFits(t *testing.T) {
	t.Parallel()
	ds := signedOutSource()
	ds.harnesses[0].SignIn.MaySignIn = false
	m := newTestModel(t, ds)
	send(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	submit(t, m)
	frame := plainFrame(m)
	for _, want := range []string{"Claude is not signed in", "Launch anyway", "Cancel", "Esc cancels"} {
		if !strings.Contains(frame, want) {
			t.Errorf("the frame lacks %q:\n%s", want, frame)
		}
	}
}

// A harness that is not signed in is marked wherever a harness is shown.
func TestASignedOutHarnessIsMarked(t *testing.T) {
	t.Parallel()
	ds := signedOutSource()
	ds.harnesses[1].SignIn = sandboxcreate.SignInState{State: sandboxcreate.SignInDone}
	m := newTestModel(t, ds)
	send(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})

	send(t, m, keyPress("enter"))
	if m.dialog == nil || m.dialog.kind != dlgCreate || !strings.Contains(plainFrame(m), "not signed in") {
		t.Errorf("the folded create card does not mark it:\n%s", plainFrame(m))
	}
	send(t, m, keyPress("tab"))
	if !strings.Contains(plainFrame(m), "(not signed in)") {
		t.Errorf("the create card's harness row does not mark it:\n%s", plainFrame(m))
	}
	send(t, m, keyPress("esc"), keyPress(harnessesKey))
	if frame := plainFrame(m); strings.Count(frame, "not signed in") != 1 || !strings.Contains(frame, "signed in  ") {
		t.Errorf("the harnesses screen should mark each harness's state:\n%s", frame)
	}
	send(t, m, keyPress("v"))
	if frame := plainFrame(m); !strings.Contains(frame, "Sign-in") || !strings.Contains(frame, "ANTHROPIC_API_KEY") {
		t.Errorf("the harness's card does not say what it needs:\n%s", frame)
	}

	choices := harnessChoices("hc_other", Sandbox{}, ds.harnesses)
	marked := 0
	for _, c := range choices {
		if strings.HasSuffix(c.label, "not signed in") {
			marked++
		}
	}
	if marked != 1 {
		t.Errorf("settings choices = %+v, want the one harness marked", choices)
	}
}
