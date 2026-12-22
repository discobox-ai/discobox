package tui

import (
	"slices"
	"sort"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/discobox-ai/discobox/pkg/harnesscred"
)

// The refused credential: what the window says about a credential an upstream
// will not accept and the server cannot renew (ADR 0132).
//
// Its first job is attribution. From inside a discobox this failure looks
// exactly like Discobox failing to deliver a credential — the variable is set,
// the request went out, something on the other side said no — and the most
// useful sentence anybody can be handed is which credential was refused, and
// where. The second job is the remedy, where there is one. A harness's shared
// login has none this window can start (ADR 26-12-01-379 §5): the band warns,
// and the person dismisses it. Any other secret is replaced by giving it a new
// value out here, and its band opens that secret's card.
//
// The refusal is never taken down by a change the box reports (bannerWanted).
//
// It outranks every other band, including a credential request (see
// bannerKind), because an agent that has just taken a 401 asks for a credential
// — so the request and the refusal are one event, and the request is the half
// that cannot be usefully answered.

// rejectedKey is the band's key behind the leader: K, for the key that is not
// working — capital, because k and j move along the workspace tree. The
// letters this window already spends are elsewhere — g is the credential
// request.
const rejectedKey = "K"

// openRejectedMsg is the leader plus that key inside a pane.
type openRejectedMsg struct{}

// secretRejectionsLoadedMsg carries the refused credentials read on the poll.
type secretRejectionsLoadedMsg struct {
	rejections []SecretRejection
	err        error
}

// rejectionRemedyMsg carries what a press needs to act: the secret to
// replace.
type rejectionRemedyMsg struct {
	rejection SecretRejection
	secret    *Secret
	err       error
}

// loadSecretRejections re-reads the refused credentials, one read at a time —
// the rule every polled listing here follows, so a server that has stopped
// answering collects one request rather than one a tick.
func (m *Model) loadSecretRejections() tea.Cmd {
	if !m.alertPoll.start(m.now()) {
		return nil
	}
	return func() tea.Msg {
		rejections, err := m.ds.SecretRejections(m.ctx)
		return secretRejectionsLoadedMsg{rejections: rejections, err: err}
	}
}

// setSecretRejections keeps what came back, oldest first: the credential that
// has been failing longest is the one somebody has been living with.
func (m *Model) setSecretRejections(rejections []SecretRejection) {
	sort.SliceStable(rejections, func(i, j int) bool { return rejections[i].FirstSeen.Before(rejections[j].FirstSeen) })
	had := m.bannerCost()
	m.rejections = rejections
	// The secrets screen says which credential does not work from the same
	// read: one poll answers the band and the rows, the way the credential
	// inbox already does.
	m.secrets.setRefused(rejections)
	m.pruneDismissed()
	// The band takes a row from the panes rather than adding one to the frame,
	// so a credential dying — or being replaced — resizes them.
	if m.bannerCost() != had {
		m.layout()
	}
}

// hasRejection reports whether this discobox is affected by one.
func (m *Model) hasRejection(box Sandbox) bool {
	return len(m.rejectionsFor(box)) > 0
}

// shownRejection is the refusal the band is about: the oldest one a dismissal
// has not covered. A band back up for a second refusal is about that one — its
// name, its host, its remedy — and not the first, which somebody already
// dismissed; dismissing the band again then dismisses what it showed. With
// nothing dismissed, or everything (the key reaches a band that is not drawn),
// it is the oldest.
func (m *Model) shownRejection(box Sandbox) (SecretRejection, bool) {
	all := m.rejectionsFor(box)
	if len(all) == 0 {
		return SecretRejection{}, false
	}
	dismissed := m.dismissed[m.dismissalFor(bannerRejected, box)]
	for _, rejection := range all {
		if !slices.Contains(dismissed, rejection.occurrence()) {
			return rejection, true
		}
	}
	return all[0], true
}

// rejectionsFor is every refused credential this discobox is affected by,
// oldest first. Which of them the band is about is shownRejection's to say.
//
// A harness's credential is refused for every discobox running that harness at
// once, so it matches by harness rather than by where it happened to be seen.
// Anything else matches the discobox that ran into it: a project secret that
// failed in one box says nothing about a box that has never used it.
func (m *Model) rejectionsFor(box Sandbox) []SecretRejection {
	var out []SecretRejection
	for _, rejection := range m.rejections {
		// A credential belongs to one server, and IDs are only unique within
		// one: a box on another server is running something else entirely.
		if m.session.serverName(rejection.Server) != m.session.serverName(box.Server) {
			continue
		}
		if rejection.harnessOwned() && box.HarnessID != "" &&
			(rejection.HarnessConfigID == box.HarnessID || slices.Contains(rejection.HarnessConfigIDs, box.HarnessID)) ||
			!rejection.harnessOwned() && rejection.SandboxID == box.ID && box.ID != "" {
			out = append(out, rejection)
		}
	}
	return out
}

// viewRejectedBanner is the workspace's line about a credential that does not
// work. Empty when this discobox has none.
//
// The chip does not throb, where the credential request's does. That animation
// is for an agent stopped mid-sentence with a person in the loop; this is a
// credential that has been dead for a while and will still be dead in a minute,
// and a second moving bar would spend the attention the first one is for.
func (m *Model) viewRejectedBanner(width int) string {
	// The listing's row, as bannerShowing reads it: the band that is chosen
	// and the band that is drawn must be about the same row, or the panes give
	// up two rows to a band that draws nothing.
	box := m.currentBox()
	rejection, ok := m.shownRejection(box)
	if !ok {
		return ""
	}
	st := m.st
	subject := st.attentionText.Render(m.rejectionHeadline(rejection))
	if rejection.Host != "" {
		subject += st.attentionHint.Render("  ·  ") + st.attentionText.Render(rejection.Host)
	}
	// A request waiting behind this one is usually the same event: the agent
	// took the 401 and asked for a credential. Saying so is what stops the
	// queued request being a mystery — and stops it being answered, which
	// would leave the dead credential bound to the harness and the new one
	// belonging to nobody. It is last in the sentence because it is the first
	// thing a narrow window should drop.
	waiting := ""
	if n := len(m.pendingFor(box)); n > 0 {
		waiting = plural(n, "request", "requests") + " waiting behind it"
	}
	// A harness's refused login has nothing to press, so its band names the
	// key that dismisses it, beside the ✕ that does the same, and no chip.
	//
	// A box can provoke a refusal of its harness's login (a 403 the harness
	// declared, for a model or policy it may not use), so the band never
	// leaves a person to sign in again in the box it shows on: a login typed
	// there is readable by the code running there, and stays in that box. It
	// names the sign-in from a client instead. Its parts are dropped whole on
	// a narrow window, never cut: "sign in again" alone would read as "here".
	if m.signInReplaces(rejection) {
		key := m.leader() + " " + bannerDismissKey
		sep := st.attentionHint.Render("  ·  ")
		fields := []string{subject, st.attentionHint.Render(signInElsewhere)}
		if waiting != "" {
			fields = append(fields, st.attentionHint.Render(waiting))
		}
		subject = strings.Join(fitFields(fields, sep, bannerSubjectRoom(st, width, key)), sep)
		return bannerRow(st, width, subject, "", key, 0)
	}
	if waiting != "" {
		subject += st.attentionHint.Render("  ·  " + waiting)
	}
	call := bannerChip(st, "click to replace it on this machine", colAlertChip)
	return bannerRow(st, width, subject, call, m.leader()+" "+rejectedKey, 0)
}

// rejectionHeadline is the bar's sentence: what was refused, and by whom.
//
// It says "refused" rather than "expired" or "invalid" because refused is what
// is actually known — the upstream said no to a credential this side could not
// renew — and because the two words a reader might otherwise supply for
// themselves, *your login inside this box*, are the ones that send them
// somewhere nothing can be fixed.
func (m *Model) rejectionHeadline(rejection SecretRejection) string {
	if m.signInReplaces(rejection) {
		return rejection.HarnessConfigName + " sign-in refused"
	}
	return rejection.name() + " refused"
}

const signInElsewhere = "sign in again with discobox admin harness login"

// openRejectedRemedy answers a press on the band: the refused secret's card,
// over the workspace, ending back on the discobox you were watching.
//
// A harness's refused login has no remedy here (ADR 26-12-01-379 §5): its band
// is not pressed (bannerSpan.inert), the palette's command is off, and its key
// opens nothing and says so on the status line.
func (m *Model) openRejectedRemedy(box Sandbox) tea.Cmd {
	rejection, ok := m.shownRejection(box)
	if !ok {
		return m.report(false, "nothing refused on this discobox")
	}
	if m.signInReplaces(rejection) {
		// The band above names the harness; the report is only the advice.
		// A status line too narrow for it is cut from the middle, keeping
		// two thirds from the end, so the advice ends on how to sign in: any
		// cut that keeps "sign in again" keeps that too.
		return m.report(false, "%s", signInElsewhere)
	}
	m.busy = "reading " + rejection.name() + "…"
	// The credential's own server, not the one the header names: the fix goes
	// where the credential lives (ADR 0131 §2).
	ctx, ds, server := m.ctx, m.ds, m.session.serverName(rejection.Server)
	return func() tea.Msg {
		secrets, err := ds.Secrets(ctx, server)
		if err != nil {
			return rejectionRemedyMsg{rejection: rejection, err: err}
		}
		for _, secret := range secrets {
			if secret.ID == rejection.SecretID {
				return rejectionRemedyMsg{rejection: rejection, secret: &secret}
			}
		}
		return rejectionRemedyMsg{rejection: rejection, err: errNoSecret}
	}
}

// signInReplaces reports whether signing the refused credential's harness in
// again from a client is the remedy, which the band then names in place of
// replacing the value here (ADR 26-12-01-379 §5). It is when a provider of the
// owning harness takes a sign-in or a key, has no routes of a person's own,
// and a sign-in of it covers the variable the credential is bound at. A key
// bound by hand for a provider with manual routes is owned by its harness all
// the same, and shows on its boxes, but only a new value replaces it.
//
// Without the owner in the harnesses listing (another server's, or not read
// yet), a harness's credential is taken as its sign-in.
func (m *Model) signInReplaces(rejection SecretRejection) bool {
	if !rejection.harnessOwned() {
		return false
	}
	if rejection.EnvName == "" || !m.harnesses.loaded || m.session.serverName(rejection.Server) != m.configServer() {
		return true
	}
	i := slices.IndexFunc(m.harnesses.all, func(h Harness) bool { return h.ID == rejection.HarnessConfigID })
	if i < 0 {
		return true
	}
	owner := m.harnesses.all[i]
	declared := make([]harnesscred.Variable, 0, len(owner.Secrets))
	for _, secret := range owner.Secrets {
		declared = append(declared, harnesscred.Variable{Name: secret.Name, OneOf: secret.OneOf})
	}
	return slices.ContainsFunc(owner.Providers, func(p HarnessProvider) bool {
		return p.CanSignIn() && p.EnvName != "" && harnesscred.SignInCovers(declared, p.EnvName, rejection.EnvName)
	})
}

// rejectionNoRemedy says why a harness's refused login opens nothing, and the
// one thing to do about the band: dismiss it.
func (m *Model) rejectionNoRemedy(rejection SecretRejection) string {
	return rejection.HarnessConfigName + " sign-in refused: nothing to open here; dismiss it with its ✕ or " + m.leader() + " " + bannerDismissKey
}

// rejectionRemedy opens whichever remedy came back.
func (m *Model) rejectionRemedy(msg rejectionRemedyMsg) tea.Cmd {
	m.busy = ""
	switch {
	case msg.err != nil:
		return m.report(true, "%s: %v", msg.rejection.name(), msg.err)
	case msg.secret != nil:
		return m.editSecretForm(m.session.serverName(msg.rejection.Server), *msg.secret)
	}
	return nil
}

type rejectionError string

func (e rejectionError) Error() string { return string(e) }

const (
	// The remedy has nothing to open when the listing no longer holds the
	// secret: the thing that was refused is gone, which is reported rather
	// than swallowed, since the band is still on screen saying otherwise.
	errNoSecret = rejectionError("the credential is gone")
)

// rejectionSummary is one line about a refused credential for the secrets
// screen's rows, where the reason is worth more room than a band has.
func rejectionSummary(rejection SecretRejection) string {
	parts := []string{"refused at " + rejection.Host}
	switch rejection.Reason {
	case "unrefreshable":
		parts = append(parts, "nothing to renew")
	case "refresh-failed":
		parts = append(parts, "renewal refused")
	case "rejected-after-refresh":
		parts = append(parts, "refused again after renewing")
	}
	return strings.Join(parts, " · ")
}
