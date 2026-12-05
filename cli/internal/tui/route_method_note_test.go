package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/discobox-ai/discobox/pkg/secretroute"
)

const getxWarning = "GETX is not a registered HTTP method; the route matches only requests that use it"

// A route row holding a method the HTTP Method Registry does not name is
// warned of on the line under the card while the cursor is on it, and the
// secret is still stored with the route as typed (ADR 26-12-02-140 §3).
func TestASecretRouteRowWarnsOfAnUnregisteredMethod(t *testing.T) {
	t.Parallel()
	m, ds := secretsFixture(t)

	send(t, m, keyPress("n"))
	typeInto(t, m, "name", "demo")
	typeInto(t, m, "token", "x")
	typeInto(t, m, secretRouteKey+"0", "GET example.com")
	if hint := ansi.Strip(m.dialog.form.hint(m.st, 200)); strings.Contains(hint, "registered") {
		t.Fatalf("hint on a GET route = %q, want no warning", hint)
	}
	clearRow(t, m, secretRouteKey+"0")
	typeInto(t, m, secretRouteKey+"0", "GETX example.com")
	if hint := ansi.Strip(m.dialog.form.hint(m.st, 200)); !strings.Contains(strings.Join(strings.Fields(hint), " "), getxWarning) {
		t.Fatalf("hint on a GETX route = %q, want %q", hint, getxWarning)
	}
	drain(t, m, submitForm(t, m), 0)
	if len(ds.createdSecrets) != 1 || len(ds.createdSecrets[0].Routes) != 1 || ds.createdSecrets[0].Routes[0].Methods[0] != "GETX" {
		t.Fatalf("created = %#v, want the GETX route stored as typed", ds.createdSecrets)
	}
}

// A secret's card shows the warning under a route naming such a method.
func TestASecretCardWarnsOfAnUnregisteredMethod(t *testing.T) {
	route, err := secretroute.Parse("GETX example.com")
	if err != nil {
		t.Fatal(err)
	}
	secs := describeSecret(Secret{Name: "demo", Type: "token", Routes: []secretroute.Route{route}}, time.Now())
	var warned bool
	for _, f := range secs[0].fields {
		if f.value == getxWarning && f.tone == toneWarn {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("fields = %#v, want the warning under the route", secs[0].fields)
	}
}

// The approval card notes the unregistered methods its routes name, an
// agent's request or an edit alike, each once and without repeating a route,
// and nothing for routes that name none.
func TestApprovalRoutesWarnOfAnUnregisteredMethod(t *testing.T) {
	for _, text := range []string{"GETX example.com", "GET,PROPFIND dav.example.com"} {
		route, err := secretroute.Parse(text)
		if err != nil {
			t.Fatal(err)
		}
		other := route
		other.Hosts = []string{"other.example.com"}
		sec := approvalRouteSection("Routes", &RequestPart{Routes: []secretroute.Route{route, other}})
		var notes []string
		for _, l := range sec.lines {
			if l.tone == toneWarn {
				notes = append(notes, l.text)
			}
		}
		want := []string(nil)
		if text == "GETX example.com" {
			want = []string{getxWarning}
		}
		if strings.Join(notes, "|") != strings.Join(want, "|") {
			t.Fatalf("%s: notes = %q, want %q", text, notes, want)
		}
	}
}
