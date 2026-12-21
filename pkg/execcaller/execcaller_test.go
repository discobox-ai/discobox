package execcaller

import (
	"encoding/json"
	"testing"
)

func TestMatches(t *testing.T) {
	box := Caller{Kind: KindSandbox, ID: "sb_1", User: "user-default", Reason: "exec create"}
	key := Caller{Kind: KindUser, ID: "user-default", Credential: SSHKeyCredential("key_1"), Reason: "ssh"}
	for _, tc := range []struct {
		name   string
		caller Caller
		filter string
		want   bool
	}{
		{"kind", box, "sandbox", true},
		{"id", box, "sb_1", true},
		{"another box", box, "sb_2", false},
		{"the user a box acts for", box, "user-default", false},
		{"the reason", box, "exec create", false},
		{"credential", key, "ssh-key:key_1", true},
		{"the key without its prefix", key, "key_1", false},
		{"the operator", key, "user-default", true},
		{"a known caller is not unknown", box, Unknown, false},
		{"the agent", Agent("service web"), "agent", true},
		{"nobody recorded", Caller{}, Unknown, true},
		{"nobody recorded is not the agent", Caller{}, "agent", false},
		{"an empty filter selects nothing", Caller{}, "", false},
		{"an empty filter does not match an empty ID", Agent("x"), "", false},
	} {
		if got := tc.caller.Matches(tc.filter); got != tc.want {
			t.Errorf("%s: Matches(%q) = %v, want %v", tc.name, tc.filter, got, tc.want)
		}
	}
}

func TestValidateClaimRefusesWhatNoServerSigns(t *testing.T) {
	for _, c := range []Caller{{}, {ID: "sb_1"}, Agent("primary terminal"), {Kind: Unknown}} {
		if c.ValidateClaim() == nil {
			t.Errorf("claim %#v was accepted", c)
		}
	}
	for _, c := range []Caller{Server("save-back"), {Kind: KindUser, ID: "u"}, {Kind: "added-later", ID: "x"}} {
		if err := c.ValidateClaim(); err != nil {
			t.Errorf("claim %#v: %v", c, err)
		}
	}
}

func TestCallerEncodesOnlyWhatItHas(t *testing.T) {
	got, err := json.Marshal(Agent("primary terminal"))
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"kind":"agent","reason":"primary terminal"}`; string(got) != want {
		t.Fatalf("encoded %s, want %s", got, want)
	}
}

func TestCredentials(t *testing.T) {
	if id, ok := PeerID(PeerCredential("p1")); !ok || id != "p1" {
		t.Fatalf("peer: %q, %v", id, ok)
	}
	if key, ok := SSHKey(SSHKeyCredential("SHA256:abc")); !ok || key != "SHA256:abc" {
		t.Fatalf("ssh key: %q, %v", key, ok)
	}
	if _, ok := PeerID(SSHKeyCredential("k")); ok {
		t.Fatal("an SSH key read as a peer")
	}
}
