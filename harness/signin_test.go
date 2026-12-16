package harness

import (
	"strings"
	"testing"
)

func pkceSignIn() *SignIn {
	// #nosec G101 -- synthetic public client metadata, no credential.
	return &SignIn{
		Account: "Vendor", ClientID: "client", TokenURL: "https://auth.vendor.example/token", Encoding: SignInEncodingJSON,
		Scopes: []string{"user:profile", "user:inference"},
		Flow:   SignInFlow{Kind: SignInPKCEPaste, AuthorizeURL: "https://vendor.example/authorize", RedirectURI: "https://vendor.example/callback"},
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
		"token over http":  func(s *SignIn) { s.TokenURL = "http://auth.vendor.example/token" },
		"no encoding":      func(s *SignIn) { s.Encoding = "" },
		"unknown encoding": func(s *SignIn) { s.Encoding = "multipart" },
	} {
		s := pkceSignIn()
		mutate(s)
		if err := s.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// A claim names one source and what only that source reads, and a path of
// keys that may hold dots and slashes.
func TestSignInClaims(t *testing.T) {
	auth := []string{"https://api.openai.com/auth", "chatgpt_account_id"}
	for name, claim := range map[string]Claim{
		"token response": {Source: ClaimFromTokenResponse, Path: []string{"account", "uuid"}},
		"jwt":            {Source: ClaimFromJWT, Field: "id_token", Path: auth},
		"url":            {Source: ClaimFromURL, URL: "https://api.vendor.example/profile", Path: []string{"plan"}},
	} {
		s := pkceSignIn()
		s.Claims = map[string]Claim{"accountId": claim}
		if err := s.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, claim := range map[string]Claim{
		"no source":          {Path: []string{"a"}},
		"unknown source":     {Source: "header", Path: []string{"a"}},
		"no path":            {Source: ClaimFromTokenResponse},
		"empty key":          {Source: ClaimFromTokenResponse, Path: []string{""}},
		"control in key":     {Source: ClaimFromTokenResponse, Path: []string{"a\n"}},
		"jwt without field":  {Source: ClaimFromJWT, Path: auth},
		"jwt field not name": {Source: ClaimFromJWT, Field: "id token", Path: auth},
		"jwt with url":       {Source: ClaimFromJWT, Field: "id_token", URL: "https://v.example/p", Path: auth},
		"response with url":  {Source: ClaimFromTokenResponse, URL: "https://v.example/p", Path: auth},
		"url without url":    {Source: ClaimFromURL, Path: auth},
		"url over http":      {Source: ClaimFromURL, URL: "http://v.example/p", Path: auth},
		"url with field":     {Source: ClaimFromURL, URL: "https://v.example/p", Field: "id_token", Path: auth},
		"long path":          {Source: ClaimFromTokenResponse, Path: make([]string, MaxClaimPath+1)},
	} {
		s := pkceSignIn()
		s.Claims = map[string]Claim{"accountId": claim}
		if err := s.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	s := pkceSignIn()
	s.Claims = map[string]Claim{"account-id": {Source: ClaimFromTokenResponse, Path: []string{"a"}}}
	if err := s.Validate(); err == nil {
		t.Error("accepted a claim name that is not an identifier")
	}
}
