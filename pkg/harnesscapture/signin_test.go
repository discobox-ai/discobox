package harnesscapture

import (
	"encoding/json"
	"strings"
	"testing"
)

func signInDefinition(p Provider) Definition {
	return Definition{
		Version: Version, Watch: []string{".vendor/auth.json"},
		ExportCommand: []string{"/bin/export"}, HandoffCommand: []string{"/bin/handoff"},
		Providers: []Provider{p},
	}
}

func pkceSignIn() *SignIn {
	// #nosec G101 -- synthetic public client metadata, no credential.
	return &SignIn{
		Account: "Vendor", ClientID: "client", TokenURL: "https://auth.vendor.example/token",
		Scopes: []string{"user:profile", "user:inference"},
		Flow:   SignInFlow{Kind: SignInPKCEPaste, AuthorizeURL: "https://vendor.example/authorize", RedirectURI: "https://vendor.example/callback"},
	}
}

// A provider declares sign-in, renewal, both naming one grant, or neither;
// sign-in alone on a token provider is how a non-renewing login is started.
func TestSignInIsIndependentOfRenewal(t *testing.T) {
	// #nosec G101 -- synthetic provider metadata, no credential.
	oauth := &OAuth{TokenURL: "https://auth.vendor.example/token", ClientID: "client"}
	for name, p := range map[string]Provider{
		"refresh only":         {ID: "v", EnvName: "TOKEN", Types: []string{"oauth"}, OAuth: oauth},
		"sign-in only (token)": {ID: "v", EnvName: "TOKEN", Types: []string{"token"}, SignIn: pkceSignIn()},
		"both, one grant":      {ID: "v", EnvName: "TOKEN", Types: []string{"oauth"}, OAuth: oauth, SignIn: pkceSignIn()},
	} {
		if err := signInDefinition(p).Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	drifted := pkceSignIn()
	drifted.ClientID = "other"
	if err := signInDefinition(Provider{ID: "v", EnvName: "TOKEN", Types: []string{"oauth"}, OAuth: oauth, SignIn: drifted}).Validate(); err == nil {
		t.Error("accepted a sign-in whose client differs from the renewal's")
	}
	drifted = pkceSignIn()
	drifted.TokenURL = "https://elsewhere.example/token"
	if err := signInDefinition(Provider{ID: "v", EnvName: "TOKEN", Types: []string{"oauth"}, OAuth: oauth, SignIn: drifted}).Validate(); err == nil {
		t.Error("accepted a sign-in whose token URL differs from the renewal's")
	}
	// Sign-in confers no renewal: an oauth-typed provider still needs one.
	if err := signInDefinition(Provider{ID: "v", EnvName: "TOKEN", Types: []string{"oauth"}, SignIn: pkceSignIn()}).Validate(); err == nil {
		t.Error("accepted an oauth capture provider with a sign-in and no refresh definition")
	}
}

func TestSignInFlowsRequireTheirOwnFields(t *testing.T) {
	valid := map[string]SignInFlow{
		SignInPKCEPaste:  {Kind: SignInPKCEPaste, AuthorizeURL: "https://v.example/a", RedirectURI: "https://v.example/cb"},
		SignInDeviceCode: {Kind: SignInDeviceCode, DeviceAuthorizationURL: "https://v.example/device/code"},
		SignInCodexDeviceCode: {Kind: SignInCodexDeviceCode, DeviceAuthorizationURL: "https://v.example/usercode",
			VerificationURL: "https://v.example/device", PollURL: "https://v.example/poll", RedirectURI: "https://v.example/cb"},
	}
	for kind, flow := range valid {
		s := pkceSignIn()
		s.Flow = flow
		if err := s.Validate(); err != nil {
			t.Errorf("%s: %v", kind, err)
		}
	}
	for name, flow := range map[string]SignInFlow{
		"no kind":             {AuthorizeURL: "https://v.example/a", RedirectURI: "https://v.example/cb"},
		"unknown kind":        {Kind: "implicit", AuthorizeURL: "https://v.example/a"},
		"pkce missing":        {Kind: SignInPKCEPaste, AuthorizeURL: "https://v.example/a"},
		"pkce with a poll":    {Kind: SignInPKCEPaste, AuthorizeURL: "https://v.example/a", RedirectURI: "https://v.example/cb", PollURL: "https://v.example/poll"},
		"device missing":      {Kind: SignInDeviceCode},
		"device with a redir": {Kind: SignInDeviceCode, DeviceAuthorizationURL: "https://v.example/d", RedirectURI: "https://v.example/cb"},
		"codex missing poll":  {Kind: SignInCodexDeviceCode, DeviceAuthorizationURL: "https://v.example/u", VerificationURL: "https://v.example/d", RedirectURI: "https://v.example/cb"},
		"http endpoint":       {Kind: SignInDeviceCode, DeviceAuthorizationURL: "http://v.example/d"},
		"userinfo":            {Kind: SignInDeviceCode, DeviceAuthorizationURL: "https://u:p@v.example/d"}, // #nosec G101 -- the refused userinfo is the case under test.
		"fragment":            {Kind: SignInDeviceCode, DeviceAuthorizationURL: "https://v.example/d#x"},
		"empty fragment":      {Kind: SignInDeviceCode, DeviceAuthorizationURL: "https://v.example/d#"},
		"no host":             {Kind: SignInDeviceCode, DeviceAuthorizationURL: "https:///d"},
		"relative":            {Kind: SignInDeviceCode, DeviceAuthorizationURL: "/device/code"},
		"javascript":          {Kind: SignInDeviceCode, DeviceAuthorizationURL: "javascript:alert(1)"},
		"too long":            {Kind: SignInDeviceCode, DeviceAuthorizationURL: "https://v.example/" + strings.Repeat("a", MaxURLLength)},
	} {
		s := pkceSignIn()
		s.Flow = flow
		if err := s.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSignInBoundsItsText(t *testing.T) {
	for name, mutate := range map[string]func(*SignIn){
		"no account":         func(s *SignIn) { s.Account = "" },
		"long account":       func(s *SignIn) { s.Account = strings.Repeat("a", MaxAccountLength+1) },
		"control in account": func(s *SignIn) { s.Account = "Vendor\n" },
		"bidi in account":    func(s *SignIn) { s.Account = "Ven\u202edor" },
		"no client":          func(s *SignIn) { s.ClientID = "" },
		"client with space":  func(s *SignIn) { s.ClientID = "a b" },
		"scope with space":   func(s *SignIn) { s.Scopes = []string{"a b"} },
		"empty scope":        func(s *SignIn) { s.Scopes = []string{""} },
		"duplicate scope":    func(s *SignIn) { s.Scopes = []string{"a", "a"} },
		"too many scopes": func(s *SignIn) {
			s.Scopes = nil
			for i := 0; i <= MaxScopes; i++ {
				s.Scopes = append(s.Scopes, "s"+strings.Repeat("x", i))
			}
		},
		"token over http": func(s *SignIn) { s.TokenURL = "http://auth.vendor.example/token" },
	} {
		s := pkceSignIn()
		mutate(s)
		if err := s.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// A bundle written before sign-in existed decodes and validates unchanged,
// and one declaring it round-trips the declaration.
func TestSignInDecodesFromBundleMetadata(t *testing.T) {
	var d Definition
	raw := `{"version":1,"watch":["a"],"exportCommand":["/x"],"handoffCommand":["/y"],"providers":[
	  {"id":"old","envName":"OLD","types":["oauth"],"oauth":{"tokenUrl":"https://t.example/token","clientId":"c"}},
	  {"id":"gh","envName":"GH","types":["token"],"signIn":{"account":"GitHub","clientId":"Ov23","tokenUrl":"https://github.com/login/oauth/access_token","scopes":["repo"],"flow":{"kind":"device-code","deviceAuthorizationUrl":"https://github.com/login/device/code"}}}]}`
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		t.Fatal(err)
	}
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	if d.Providers[0].SignIn != nil {
		t.Fatal("refresh-only provider grew a sign-in")
	}
	if got := d.Providers[1].SignIn; got == nil || got.Flow.Kind != SignInDeviceCode || got.Scopes[0] != "repo" {
		t.Fatalf("sign-in = %+v", got)
	}
}
