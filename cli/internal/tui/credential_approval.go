package tui

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/discobox-ai/discobox/cli/internal/lifetime"
	"github.com/discobox-ai/discobox/pkg/bindingplan"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/secretroute"
)

type approvalBindingsMsg struct {
	wait     *dialog
	bindings []SecretBinding
	err      error
	done     func([]SecretBinding, error) tea.Cmd
}

// askCredentialApproval asks which credential answers req, and how. ghLogin
// is this machine's gh login command when it can answer (asksOnlyGitHub).
func (m *Model) askCredentialApproval(req CredentialRequest, secrets []Secret, held []HeldGrant, ghLogin []string) tea.Cmd {
	ttl := defaultRequestTTL(req)
	done := func(bindings []SecretBinding, err error) tea.Cmd {
		return m.credentialApproval(req, secrets, held, ghLogin, bindings, err, ttl)
	}
	if req.SandboxID == "" {
		return done(nil, nil)
	}
	wait := statusDialog("Credential request", "Reading existing bindings…")
	m.dialog = wait
	ctx, ds := m.ctx, m.ds
	return func() tea.Msg {
		bindings, err := ds.Bindings(ctx, req.Server, BindingFilter{SandboxID: req.SandboxID})
		// A variable the box's own binding holds may be rebound, and the
		// preview counts what was handed on under that binding, on the
		// boxes it leads: those are read too.
		if holder, pinned := heldBy(held); err == nil && req.Use != nil && pinned {
			var children []SecretBinding
			if children, err = ds.Bindings(ctx, req.Server, BindingFilter{ParentID: holder.BindingID}); err == nil {
				for _, b := range children {
					if !slices.ContainsFunc(bindings, func(have SecretBinding) bool { return have.ID == b.ID }) {
						bindings = append(bindings, b)
					}
				}
			}
		}
		return approvalBindingsMsg{wait: wait, bindings: bindings, err: err, done: done}
	}
}

func (m *Model) credentialApproval(req CredentialRequest, secrets []Secret, held []HeldGrant, ghLogin []string, bindings []SecretBinding, bindingErr error, ttl time.Duration) tea.Cmd {
	holder, pinned := heldBy(held)
	rebindable := ownDelivers(held)
	answers := map[string]requestAnswer{}
	var credentials []choice
	ordered := secretsForRequest(secrets, req)
	if holder.SecretID != "" && !slices.ContainsFunc(ordered, func(s Secret) bool { return s.ID == holder.SecretID }) {
		ordered = append([]Secret{heldSecret(secrets, holder)}, ordered...)
	}
	// F4 shows the header's server, which need not be the request's.
	otherServer := ""
	if server := m.session.serverName(req.Server); server != m.configServer() {
		otherServer = server
	}
	// Every saved secret is listed: one that cannot answer is marked, and
	// picking it says why. Those go last, except the one named what was
	// asked for, which keeps its place at the head.
	var unable []choice
	fits := false
	for _, secret := range ordered {
		readable := slices.ContainsFunc(secrets, func(s Secret) bool { return s.ID == secret.ID })
		var refused []section
		switch {
		// The wrong kind first: no route or lifetime makes it answer.
		case wrongKind(secret, req) != "":
			refused = []section{refusal(secret, wrongKind(secret, req))}
		// Held elsewhere next: nothing done to the secret changes that.
		case heldElsewhere(req, held, secret.ID):
			holding := heldSecret(secrets, holder)
			known := slices.ContainsFunc(secrets, func(s Secret) bool { return s.ID == holding.ID })
			refused = heldElsewhereSections(secret, req, holding, cannotAnswer(holding, req, holder, known) == "")
		case cannotAnswer(secret, req, holder, readable) != "":
			refused = uncoveredSections(secret, req, otherServer)
		}
		if refused != nil {
			// The routes still preview under a wider scope.
			answers[secret.ID] = requestAnswer{credential: secret.Name, secret: secret, credentialRoutes: secret.Routes, refused: refused}
			option := choice{key: secret.ID, label: secret.Name + " ✗"}
			if secret.Name == req.Name {
				credentials = append(credentials, option)
			} else {
				unable = append(unable, option)
			}
			continue
		}
		fits = true
		ans := requestAnswer{credential: secret.Name, secret: secret, credentialRoutes: secret.Routes, maxTTL: secret.MaxTTL, held: held, holderID: holder.SecretID}
		for _, b := range bindings {
			if b.SecretID == secret.ID && b.TargetKind == BindingSandbox && b.TargetID == req.SandboxID {
				ans.standing = append(ans.standing, b)
			}
		}
		// Another secret than the one the box's own binding holds the
		// variable with rebinds it (ADR 26-11-19-927).
		if req.Use != nil && pinned && rebindable && secret.ID != holder.SecretID {
			ans.rebind = &rebindPreview{holder: holder, from: heldSecret(secrets, holder)}
			ans.rebind.read(bindings, req)
		}
		answers[secret.ID] = ans
		credentials = append(credentials, choice{key: secret.ID, label: secret.Name})
	}
	// With nothing that fits and none by the name asked for, the picker
	// opens on no secret rather than on why some other one cannot answer.
	if len(credentials) == 0 {
		credentials = append(credentials, choice{label: "No compatible saved credential"})
	}
	credentials = append(credentials, unable...)
	noneFits := !fits
	durations := lifetimeChoices(req.AskedTTL)
	if !slices.Contains(durations, ttl) {
		durations = append(slices.Clone(durations), ttl)
	}
	var lifetimes []choice
	for _, duration := range durations {
		key := lifetime.Label(duration)
		label := key
		if duration > 0 && duration == req.AskedTTL {
			label += " · requested"
		}
		lifetimes = append(lifetimes, choice{key: key, label: label})
	}
	lifetimes = append(lifetimes, choice{key: "custom", label: "Custom…"})
	customTTL := textRow("custom-ttl", "Custom lifetime", "90m, 3d or forever", "")
	customTTL.when = func(f *form) bool { return f.chosen("ttl") == "custom" }
	selectedLifetime := func(f *form) (time.Duration, error) {
		value := f.chosen("ttl")
		if value == "custom" {
			value = f.value("custom-ttl")
		}
		return lifetime.Parse(value)
	}
	var d *dialog
	rows := []formRow{pickRow("credential", "Credential", credentials...), pickRow("ttl", "Lifetime", lifetimes...), customTTL}
	if req.Use != nil {
		rows = append(rows, pickRow("binding", "Existing bindings",
			choice{key: string(bindingplan.Replace), label: "Replace existing bindings"},
			choice{key: string(bindingplan.Add), label: "Append to existing bindings"}))
		rows[len(rows)-1].when = func(f *form) bool {
			ans, ok := answers[f.chosen("credential")]
			return ok && ans.refused == nil && f.chosen("use-decision") == PartApprove && ans.canAdd() && ans.replaceUnavailable() == ""
		}
	}
	// A variable held by a secret takes only that secret, which a new one
	// never is. An SSH key is not a line typed here: it is stored on its own
	// first (sshKeyHowTo), and then picked.
	newAllowed := (req.Use == nil || !pinned) && !req.SSHIdentity
	// enterNew opens the new-credential card; ghLogin fills it in with this
	// machine's gh login. Either way what comes back is the one new answer.
	enterNew := func(command []string) func() tea.Cmd {
		return func() tea.Cmd {
			back := func() tea.Cmd { m.dialog = d; return nil }
			return m.enterNewCredential(req, secrets, held, holder.SecretID, command, back, func(ans requestAnswer) tea.Cmd {
				answers["new"] = ans
				options := slices.DeleteFunc(slices.Clone(credentials), func(c choice) bool { return c.key == "" })
				d.form.rows[0].choices = append(options, choice{key: "new", label: ans.credential + " (new)"})
				d.form.choose("credential", "new")
				d.reviewState = ""
				return back()
			})
		}
	}
	// The gh login is a new credential too, offered by name because nothing
	// else on this card says it can be used.
	offerGH := newAllowed && len(ghLogin) > 0
	if offerGH {
		rows = append(rows, formRow{key: "gh", label: "gh login", show: func(*form) string { return "Use this machine's gh login (gh auth token)…" }, open: enterNew(ghLogin)})
	}
	if newAllowed {
		rows = append(rows, formRow{key: "new", label: "New credential", show: func(*form) string { return "Enter a value…" }, open: enterNew(nil)})
	}
	parts := []struct {
		key, label string
		part       *RequestPart
	}{{"use", "Access for this box", req.Use}, {"delegate", "Access for its workers", req.Delegate}}
	advanced := false
	rows = append(rows, formRow{
		key: "advanced", label: "Advanced Options", openOnClick: true,
		show: func(*form) string {
			if advanced {
				return "Hide"
			}
			return "Show"
		},
		open: func() tea.Cmd {
			advanced = !advanced
			return nil
		},
	})
	editedRoutes := map[string][]secretroute.Route{}
	for _, part := range parts {
		if part.part == nil {
			continue
		}
		decision := pickRow(part.key+"-decision", part.label,
			choice{key: PartApprove, label: "Approve"}, choice{key: PartDeny, label: "Deny"})
		decision.when = func(*form) bool { return advanced }
		scopes := []choice{{key: "routes", label: "Requested routes"}}
		if len(secretroute.RouteHosts(part.part.Routes)) > 0 {
			scopes = append(scopes, choice{key: "hosts", label: "Requested hosts · any method and path"})
		}
		scopes = append(scopes, choice{key: "anywhere", label: "Anywhere · limited by credential scope"},
			choice{key: "edited", label: "Edited routes"})
		scope := pickRow(part.key+"-scope", "Route scope", scopes...)
		scope.when = func(f *form) bool {
			return advanced && f.chosen(part.key+"-decision") == PartApprove
		}
		edit := formRow{key: part.key + "-edit", label: "Edited routes", show: func(*form) string { return "Open route editor…" }}
		edit.when = func(f *form) bool { return scope.when(f) && f.chosen(part.key+"-scope") == "edited" }
		edit.open = func() tea.Cmd {
			routes := editedRoutes[part.key]
			if len(routes) == 0 {
				routes = part.part.Routes
			}
			back := func() tea.Cmd { m.dialog = d; return nil }
			name := cmp.Or(answers[d.form.chosen("credential")].credential, "the credential")
			return m.editRoutes(req, part.label, routesForEditor(routes, part.label, name), back, func(routes []secretroute.Route) tea.Cmd {
				editedRoutes[part.key] = routes
				d.reviewState = ""
				return back()
			})
		}
		rows = append(rows, decision, scope, edit)
	}
	if req.Raw != "" {
		rows = append(rows, formRow{
			key: "raw", label: "Raw JSON", openOnClick: true,
			show: func(*form) string { return "View request" },
			open: func() tea.Cmd {
				return m.showRawRequest(req, func() tea.Cmd { m.dialog = d; return nil })
			},
		})
	}
	f := newForm(rows...)
	f.choose("ttl", lifetime.Label(ttl))
	// With no saved secret that fits, the gh login is the likeliest answer.
	if offerGH && noneFits {
		f.moveTo(slices.IndexFunc(f.rows, func(r formRow) bool { return r.key == "gh" }))
	}
	if req.Use != nil && req.Use.Add {
		f.choose("binding", string(bindingplan.Add))
	}
	answer := func(f *form) (requestAnswer, string) {
		ans, ok := answers[f.chosen("credential")]
		ans.use, ans.delegate = partAnswer(req.Use, f.chosen("use-decision")), partAnswer(req.Delegate, f.chosen("delegate-decision"))
		ans.useChoice = partChoice{scope: f.chosen("use-scope"), routes: editedRoutes["use"], as: bindingplan.As(f.chosen("binding"))}
		ans.delegateChoice = partChoice{scope: f.chosen("delegate-scope"), routes: editedRoutes["delegate"]}
		var err error
		ans.ttl, err = selectedLifetime(f)
		switch {
		case !ok:
			return ans, "Choose a credential to accept."
		case ans.refused != nil:
			return ans, "“" + ans.credential + "” cannot answer this request."
		case bindingErr != nil && !ans.fresh && (ans.use == PartApprove || ans.delegate == PartApprove):
			return ans, fmt.Sprintf("Cannot preview existing bindings: %v. Reopen the request to try again.", bindingErr)
		case err != nil:
			return ans, err.Error()
		case !withinLimit(ans.secret, ans.ttl):
			return ans, "This credential allows at most " + lifetime.Label(ans.maxTTL) + "."
		case (ans.use == PartApprove && ans.useChoice.scope == "edited" && len(ans.useChoice.routes) == 0) ||
			(ans.delegate == PartApprove && ans.delegateChoice.scope == "edited" && len(ans.delegateChoice.routes) == 0):
			return ans, "Enter the edited routes before approving."
		case ans.use == PartApprove && ans.useAs(req) == bindingplan.Replace && ans.replaceUnavailable() != "":
			return ans, ans.replaceUnavailable()
		case ans.use == PartApprove && ans.rebind != nil && bindingErr == nil && ans.rebind.unavailable(req, ans) != "":
			return ans, ans.rebind.unavailable(req, ans)
		}
		return ans, ""
	}
	d = approvalDialog("Credential request", f, func(f *form) tea.Cmd {
		if d.formActions[d.formActionAt].key == "deny" {
			return m.denyCredential(req, "")
		}
		ans, why := answer(f)
		if why != "" {
			f.err = why
			return nil
		}
		return m.partsAnswered(req, ans)
	})
	m.offerDenyWithMessage(d, req)
	d.titleRight = "approval"
	d.body = m.credentialSentence(req)
	if req.SSHIdentity {
		d.body += "\n\n" + sshKeyHowTo(req)
	}
	d.refreshSections = func() {
		ans, why := answer(f)
		d.formActions[0].enabled = why == ""
		d.sections = nil
		if req.Server != "" {
			d.sections = append(d.sections, section{fields: []field{{label: "Server", value: req.Server, tone: toneAccent}}})
		}
		// First, so it is on screen without scrolling.
		d.sections = append(d.sections, ans.refused...)
		for _, item := range parts {
			if item.part == nil {
				continue
			}
			decision, selected := ans.use, ans.useChoice
			if item.key == "delegate" {
				decision, selected = ans.delegate, ans.delegateChoice
			}
			if decision == PartDeny {
				d.sections = append(d.sections, section{label: item.label, lines: []line{{text: "Deny this part"}}})
			} else {
				d.sections = append(d.sections, choiceSection(item.label, item.part, selected, ans))
			}
			if len(item.part.Roles) > 0 {
				roles := section{label: "the roles it asked for · the discobox's words"}
				for _, role := range item.part.Roles {
					roles.lines = append(roles.lines, roleLines(role)...)
				}
				if decision == PartDeny || selected.scope != "routes" {
					roles.lines = append(roles.lines, line{text: "These roles describe the request.", tone: toneDim})
				}
				d.sections = append(d.sections, roles)
			}
		}
		if reason := strings.TrimSpace(req.Justification); reason != "" {
			d.sections = append(d.sections, section{fields: []field{{label: "Purpose", value: reason}}})
		}
		if why != "" {
			d.sections = append(d.sections, section{lines: []line{{text: why, tone: toneAlert}}})
			return
		}
		if ans.use == PartApprove {
			effect := "Approving replaces any existing rules for “" + ans.credential + "” in this box, across all variables."
			if ans.useAs(req) == bindingplan.Add {
				effect = "Approving adds these routes alongside the existing rules for “" + ans.credential + "” in this box."
			}
			d.sections = append(d.sections, section{lines: []line{{text: effect}}})
		}
		if ans.delegate == PartApprove {
			d.sections = append(d.sections, section{lines: []line{{text: "Approval " + ans.delegateMode() + "."}}})
		}
		d.sections = append(d.sections, approvalConsequences(req, ans)...)
	}
	d.refreshSections()
	m.withRawRequest(d, req)
	m.dialog = d
	return nil
}

// wrongKind says why secret cannot answer req whatever its routes: an SSH
// identity request takes an SSH key, and any other request anything but one.
// The server refuses either; the picker says so before anything is sent.
// A secret of no known type, one this window cannot read, is the server's to
// judge.
func wrongKind(secret Secret, req CredentialRequest) string {
	sshKey := secret.Type == "ssh-key"
	switch {
	case secret.Type == "":
		return ""
	case req.SSHIdentity && !sshKey:
		return "the box asked for an SSH key, which the pool authenticates with, and this is not one"
	case !req.SSHIdentity && sshKey:
		return "this is an SSH key, which the pool authenticates with on SSH alone; the box asked for a value to send"
	}
	return ""
}

// sshKeyHowTo is how a person stores an SSH key for an SSH identity request:
// a private key is no line to type on a card, so it is stored with the CLI,
// held to SSH routes, and then picked here. The command is one to paste, and
// the request's hosts are the box's words: a route host may hold quotes and
// shell punctuation, so one is put in only when it is a plain host name
// (sandboxconfig.SSHHostToken), and HOST stands in for anything else.
func sshKeyHowTo(req CredentialRequest) string {
	host := "HOST"
	if hosts := newCredentialHosts(req); len(hosts) > 0 && sandboxconfig.SSHHostToken(hosts[0]) {
		host = hosts[0]
	}
	return "To answer with a key the project does not hold yet, store it first, then pick it here:\n" +
		"discobox secret create --name NAME --type ssh-key --token \"$(cat KEY_FILE)\" --route '" + host + " ssh=auth'"
}
