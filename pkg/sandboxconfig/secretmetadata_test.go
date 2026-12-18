package sandboxconfig

import "testing"

// A sign-in withholds its own variable, those it displaces, and every
// numbered form of either from the box's credential documents.
func TestWithheldCoversASignInAndWhatItDisplaces(t *testing.T) {
	metadata := map[string]SecretMetadata{
		"OAUTH": {SignIn: &SecretSignIn{Provider: "p", Type: "oauth", Displaces: []string{"KEY"}}},
		"OTHER": {Scopes: []string{"a"}},
	}
	for env, want := range map[string]bool{
		"OAUTH": true, "OAUTH_2": true, "KEY": true, "KEY_12": true,
		"OTHER": false, "KEY_1": false, "KEY_02": false, "KEY_X": false, "OAUTHX": false,
	} {
		if got := Withheld(metadata, env); got != want {
			t.Errorf("Withheld(%s) = %v, want %v", env, got, want)
		}
	}
	if Withheld(nil, "OAUTH") {
		t.Error("withheld with no metadata")
	}
}
