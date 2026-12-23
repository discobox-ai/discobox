package tui

import (
	"context"
	"fmt"
	"io"

	tea "charm.land/bubbletea/v2"

	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
)

// A run on a harness that is not signed in is asked about before anything is
// created (ADR 26-12-22-640 §4): sign in, launch anyway, or neither. The
// question comes after the one about which harness to run and before those
// about the source, so a run turned down here has read nothing off the disk.

// launchHarnessMsg is what the check of a run's harness came back with. note
// is why the sign-in before it ended short, when one did.
type launchHarnessMsg struct {
	wait    *dialog
	req     RunRequest
	harness Harness
	note    string
	err     error
}

// launchAnswerMsg is the answer to the question, on its way back to the live
// model.
type launchAnswerMsg struct {
	req     RunRequest
	harness Harness
	answer  sandboxcreate.SignInAnswer
}

// launchSignInMsg is the provider chosen to sign in to for a run.
type launchSignInMsg struct {
	req     RunRequest
	harness Harness
	choice  signInChoice
}

// launchCheckMsg asks for the check again: after a sign-in, however it ended,
// and on the way back from the provider picker.
type launchCheckMsg struct {
	req  RunRequest
	note string
}

// checkLaunchSignIn reads whether the harness the run lands on has the login
// it needs. It is waited on behind a card of its own, which the question
// replaces and nothing else does; Esc on it gives the run up.
func (m *Model) checkLaunchSignIn(req RunRequest, note string) tea.Cmd {
	wait := statusDialog("Sign-in", "checking whether the harness is signed in…")
	if m.oneShot() {
		wait = m.launchWait("checking whether the harness is signed in")
	}
	m.dialog = wait
	return func() tea.Msg {
		harness, err := m.ds.LaunchHarness(m.ctx, req)
		return launchHarnessMsg{wait: wait, req: req, harness: harness, note: note, err: err}
	}
}

// launchWait is what a window that is one run shows while the question is
// between steps: its own wait screen, which the create carries on from. Each
// card of the question goes back to it, so an answer, a sign-in that has the
// terminal and the way back from the provider picker all have it under them.
// It is nil in the console, which has its list there.
func (m *Model) launchWait(body string) *dialog {
	if !m.oneShot() {
		return nil
	}
	wait := m.waitDialog(creatingTitle, body)
	wait.keys = []hint{pressing("Esc closes this window", "esc")}
	m.leavesTheRun(wait)
	return wait
}

func (m *Model) launchHarnessRead(msg launchHarnessMsg) tea.Cmd {
	if m.dialog != msg.wait {
		// Given up, or something else has the screen now.
		return nil
	}
	if msg.err != nil || !msg.harness.SignIn.SignedOut() {
		// A server that does not say has nothing to be asked about. Whatever
		// else is wrong is the create's to report.
		return m.launch(msg.req)
	}
	question := sandboxcreate.AskToSignIn(msg.harness.displayName(), msg.harness.Slug, msg.harness.SignIn)
	items := make([]action, 0, len(question.Choices))
	for i, choice := range question.Choices {
		items = append(items, action{key: string(choice.Answer), press: itoa(i + 1), label: choice.Label, detail: choice.Detail, enabled: true})
	}
	body := question.Body
	if msg.note != "" {
		body = msg.note + "\n\n" + body
	}
	var d *dialog
	d = actionsDialog(question.Title, body, items, func(key string) tea.Cmd {
		answer := sandboxcreate.SignInAnswer(key)
		if answer == sandboxcreate.AnswerCancel {
			return d.cancel()
		}
		return func() tea.Msg { return launchAnswerMsg{req: msg.req, harness: msg.harness, answer: answer} }
	})
	d.keys = []hint{pressing("Enter chooses", "enter"), pressing("Esc cancels", "esc")}
	d.back = m.launchWait("starting")
	m.leavesTheRun(d)
	m.dialog = d
	return nil
}

// launch is the run past this question. The window that is one run goes back
// to its wait screen, there being no list behind it to show meanwhile.
func (m *Model) launch(req RunRequest) tea.Cmd {
	m.dialog = nil
	if m.oneShot() {
		m.dialog = m.waitDialog(creatingTitle, "starting")
	}
	return m.startRun(req)
}

func (m *Model) launchAnswered(msg launchAnswerMsg) tea.Cmd {
	if msg.answer == sandboxcreate.AnswerLaunch {
		req := msg.req
		req.AnsweredWarning = msg.harness.SignIn.Warning
		return m.launch(req)
	}
	choices := signInChoices(msg.harness, msg.harness.SignIn.Needs)
	if len(choices) == 1 {
		return m.signInToLaunch(launchSignInMsg{req: msg.req, harness: msg.harness, choice: choices[0]})
	}
	items := make([]action, 0, len(choices))
	for i, choice := range choices {
		n := itoa(i + 1)
		items = append(items, action{key: n, press: n, label: choice.provider, detail: choice.detail, enabled: true})
	}
	d := actionsDialog("Sign in to "+msg.harness.displayName(), "Every discobox on it uses the login, starting with this one.", items, func(key string) tea.Cmd {
		for i, choice := range choices {
			if itoa(i+1) == key {
				return func() tea.Msg { return launchSignInMsg{req: msg.req, harness: msg.harness, choice: choice} }
			}
		}
		return nil
	})
	d.keys = []hint{pressing("Enter signs in", "enter"), pressing("Esc goes back", "esc")}
	d.onCancel = func() tea.Cmd { return func() tea.Msg { return launchCheckMsg{req: msg.req} } }
	d.back = m.launchWait("signing in")
	m.dialog = d
	return nil
}

// signInToLaunch hands the terminal to the sign-in, as the harnesses screen
// does, on the server the run goes to. The check runs again whichever way it
// ends: it is what says whether every login the harness needs is there now.
func (m *Model) signInToLaunch(msg launchSignInMsg) tea.Cmd {
	provider := msg.choice.provider
	m.busy = "signing in to " + provider + "…"
	exec := &harnessExec{
		title: "Signing " + msg.harness.displayName() + " in to " + provider,
		ctx:   m.ctx,
		run: func(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) error {
			return m.ds.SignInHarness(ctx, msg.req.Server, msg.harness.ID, provider, msg.choice.key, stdin, stdout, stderr)
		},
	}
	return m.exec(exec, func(err error) tea.Msg {
		again := launchCheckMsg{req: msg.req}
		if err != nil {
			again.note = fmt.Sprintf("The sign-in to %s did not finish: %v", provider, err)
		}
		return again
	})
}

// recheckLaunch runs the check again, with the listing re-read beside it so
// the rows that mark a harness say what it says.
func (m *Model) recheckLaunch(msg launchCheckMsg) tea.Cmd {
	m.busy = ""
	return tea.Batch(m.loadHarnesses(), m.checkLaunchSignIn(msg.req, msg.note))
}
