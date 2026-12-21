package tui

import (
	"slices"
	"strings"
	"testing"
	"time"
)

var hidingCommand = []string{"touch", "/tmp/hidden\x1b[2K\rgh auth token"}

const hidingCommandShown = `/tmp/hidden\x1b[2K\rgh auth token`

// The approval card shows a command's control characters, and what runs is
// still the command as stored.
func TestTheRefreshCardShowsACommandsEscapes(t *testing.T) {
	t.Parallel()
	m, ds := sourceWithRefresh(t)
	ds.projectSecrets[0].RefreshCommand = hidingCommand
	openRefresh(t, m)
	if body := dialogText(m); !strings.Contains(body, hidingCommandShown) {
		t.Errorf("card = %q, want it to carry %q", body, hidingCommandShown)
	}
	refreshAnswer(t, m, "once")
	if len(ds.renewals) != 1 || !slices.Equal(ds.renewals[0].Command, hidingCommand) {
		t.Fatalf("renewals = %#v, want the command as stored", ds.renewals)
	}
}

func TestASecretsDetailsShowEscapes(t *testing.T) {
	t.Parallel()
	secret := Secret{ID: "sec_gh", Name: "github", Type: "token", RefreshCommand: hidingCommand, Format: "x\x1b[8m{alnum:36}", FormatSet: true}
	for _, s := range describeSecret(secret, time.Now()) {
		for _, f := range s.fields {
			if strings.ContainsAny(f.value, "\x1b\r") {
				t.Errorf("%s = %q, want its escapes visible", f.label, f.value)
			}
		}
	}
}

// Saving another field leaves a command nobody edited alone.
func TestEditingAnotherFieldKeepsACommandWithEscapes(t *testing.T) {
	t.Parallel()
	m, ds := secretsFixture(t)
	secret := Secret{ID: "sec_gc", Name: "gcloud", Type: "token", RefreshCommand: hidingCommand, ValueTTL: time.Hour}
	drain(t, m, m.editSecretForm("", secret), 0)
	m.dialog.form.choose("lasts", "0")
	send(t, m, keyPress("enter"))
	if len(ds.updated) != 1 {
		t.Fatalf("updates = %#v, dialog = %s", ds.updated, describe(m.dialog))
	}
	if got := ds.updated[0].RefreshCommand; got != nil {
		t.Errorf("update rewrites the command as %q, want it left alone", *got)
	}
}

// The same holds for a format, and text a person did type is still sent.
func TestEditingComparesWithTheTextTheCardOpenedWith(t *testing.T) {
	t.Parallel()
	m, ds := secretsFixture(t)
	secret := Secret{ID: "sec_gc", Name: "gcloud", Type: "token", RefreshCommand: hidingCommand, Format: "x\x1b[8m{alnum:36}", FormatSet: true}
	drain(t, m, m.editSecretForm("", secret), 0)
	m.dialog.form.set("command", "gh auth token")
	send(t, m, keyPress("enter"))
	if len(ds.updated) != 1 {
		t.Fatalf("updates = %#v, dialog = %s", ds.updated, describe(m.dialog))
	}
	if got := ds.updated[0].Format; got != nil {
		t.Errorf("update rewrites the format as %q, want it left alone", *got)
	}
	if got := ds.updated[0].RefreshCommand; got == nil || !slices.Equal(*got, []string{"gh", "auth", "token"}) {
		t.Errorf("update's command = %v, want the one typed", got)
	}
}

// The edit card's rows cannot show a hidden character, so it says what is
// stored and draws none of them raw.
func TestTheEditCardSaysWhatItsRowsLeaveOut(t *testing.T) {
	t.Parallel()
	m, _ := secretsFixture(t)
	secret := Secret{ID: "sec_gc", Name: "gcloud", Type: "token", RefreshCommand: []string{"touch", "a\u202eb"}, Format: "x\u202e{alnum:36}", FormatSet: true}
	drain(t, m, m.editSecretForm("", secret), 0)
	if got := m.dialog.form.value("command"); got != "touch ab" {
		t.Errorf("command row = %q", got)
	}
	body := dialogText(m)
	if strings.Contains(body, "\u202e") || !strings.Contains(body, `touch a\u202eb`) || !strings.Contains(body, `x\u202e{alnum:36}`) {
		t.Errorf("card = %q, want what is stored with its escapes visible", body)
	}
}

// An OAuth credential's fields are another member's text too: drawn escaped,
// and not taken for an edit that needs both tokens typed again.
func TestAnOAuthSecretsHiddenCharacters(t *testing.T) {
	t.Parallel()
	m, ds := secretsFixture(t)
	//nolint:gosec // G101: test fixtures, not credentials.
	secret := Secret{ID: "sec_o", Name: "claude", Type: "oauth", OAuth: &SecretOAuth{TokenURL: "https://example.com/t", ClientID: "c\x1b[2K\u202e", Scopes: []string{"a\r"}, SubscriptionType: "p\x1b"}}
	for _, s := range describeSecret(secret, time.Now()) {
		for _, f := range s.fields {
			if strings.ContainsAny(f.value, "\x1b\r\u202e") {
				t.Errorf("%s = %q, want its escapes visible", f.label, f.value)
			}
		}
	}
	drain(t, m, m.editSecretForm("", secret), 0)
	m.dialog.form.set("name", "renamed")
	send(t, m, keyPress("enter"))
	if len(ds.updated) != 1 || ds.updated[0].Value != nil {
		t.Fatalf("updates = %#v, dialog = %s", ds.updated, describe(m.dialog))
	}
}
