package tui

import (
	"strings"
	"testing"
)

// Every approval card offers "Deny with message…" beside Deny: it asks for the
// message and denies with it, while Deny stays one choice that sends none
// (ADR 26-12-04-993 §5).
func TestEveryApprovalCardDeniesWithAMessage(t *testing.T) {
	for _, kind := range []string{"credential", "API access", "adoption", "trust"} {
		for _, withMessage := range []bool{false, true} {
			name := kind + "/plain"
			if withMessage {
				name = kind + "/message"
			}
			t.Run(name, func(t *testing.T) {
				m, ds := sourceWithRequest(t)
				req := waitingRequest()
				switch kind {
				case "credential":
					openApproval(t, m, "sec_gh")
				case "API access":
					req.APIAccess = true
					m.askAboutAPIAccess(req)
				case "adoption":
					req.Adoption = &AdoptionAsk{ChildID: "child", RequesterID: "requester", CurrentParentID: "parent"}
					m.askAboutAdoption(req)
				case "trust":
					req = waitingTrust()
					m.askAboutTrust(req)
				}
				if !withMessage {
					answerApproval(t, m, "deny")
				} else {
					answerApproval(t, m, "deny-message")
					if m.dialog == nil || m.dialog.form == nil {
						t.Fatalf("dialog = %s, want the message form", describe(m.dialog))
					}
					// An empty message is not a denial: the person is asked
					// again, and nothing is sent.
					send(t, m, keyPress("enter"))
					if m.dialog == nil || m.dialog.form == nil || m.dialog.form.err == "" {
						t.Fatalf("an empty message was sent; dialog = %s", describe(m.dialog))
					}
					typeInto(t, m, "message", "too wide: ask for read-only")
					send(t, m, keyPress("enter"))
				}
				denied := len(ds.denials) + len(ds.trustDenials) + len(ds.adoptionDecisions)
				if denied != 1 || len(ds.approvals) != 0 || len(ds.trustApprovals) != 0 {
					t.Fatalf("denials %v, trust denials %v, decisions %v, approvals %v", ds.denials, ds.trustDenials, ds.adoptionDecisions, ds.approvals)
				}
				if got, want := ds.denyMessages[req.ID], map[bool]string{true: "too wide: ask for read-only"}[withMessage]; got != want {
					t.Fatalf("message = %q, want %q", got, want)
				}
			})
		}
	}
}

// Esc on the message form goes back to the approval card, where Deny is, and
// a message over the server's byte limit is refused with what was typed kept.
func TestTheDenyMessageFormGoesBackAndCountsBytes(t *testing.T) {
	m, ds := sourceWithRequest(t)
	req := waitingRequest()
	req.APIAccess = true
	m.askAboutAPIAccess(req)
	card := m.dialog
	answerApproval(t, m, "deny-message")
	send(t, m, keyPress("esc"))
	if m.dialog != card {
		t.Fatalf("Esc left %s, want the approval card", describe(m.dialog))
	}
	answerApproval(t, m, "deny-message")
	// 1500 three-byte characters: under the field's character limit, over
	// the server's 4096 bytes.
	long := strings.Repeat("…", 1500)
	m.dialog.form.set("message", long)
	send(t, m, keyPress("enter"))
	if m.dialog == nil || m.dialog.form == nil || !strings.Contains(m.dialog.form.err, "bytes") || m.dialog.form.value("message") != long {
		t.Fatalf("an over-long message was not refused in the form: %s", describe(m.dialog))
	}
	if len(ds.adoptionDecisions) != 0 {
		t.Fatalf("sent %v", ds.adoptionDecisions)
	}
}

// A denial whose message was not kept (a server from before denial messages),
// or could not be checked, is reported as the denial it is: the person is told
// what became of the message, never that the denial failed.
func TestADenialWhoseMessageWasNotKeptSaysSo(t *testing.T) {
	for name, tc := range map[string]struct {
		drops, readFails bool
		want             string
	}{
		"not kept":    {drops: true, want: "Denied without your message"},
		"unconfirmed": {readFails: true, want: "could not be read back"},
	} {
		t.Run(name, func(t *testing.T) {
			m, ds := sourceWithRequest(t)
			ds.dropsDenyMessages, ds.denyReadBackFails = tc.drops, tc.readFails
			req := waitingTrust()
			m.askAboutTrust(req)
			answerApproval(t, m, "deny-message")
			typeInto(t, m, "message", "use the proxy")
			send(t, m, keyPress("enter"))
			if len(ds.trustDenials) != 1 {
				t.Fatalf("trust denials = %v", ds.trustDenials)
			}
			if text := dialogText(m); !strings.Contains(text, tc.want) || strings.Contains(text, "Could not deny") {
				t.Fatalf("dialog = %s", text)
			}
		})
	}
}
