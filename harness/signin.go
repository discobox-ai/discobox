package harness

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// SignIn is how a client outside any box signs in to a provider (ADR
// 26-11-19-641 §2, ADR 26-12-15-359 §1): the public half of the grant,
// naming the endpoint, client and encoding it is renewed with. It is
// data for a client implementing one of the fixed protocols SignInFlow
// names. It carries no secret and no per-attempt material, and listing it
// never calls any URL in it.
//
// Whether a client may send a person to these endpoints is the client's
// trust policy, never the bundle's (641 §3): this is only checked for format.
type SignIn struct {
	// Account is what the person signs in with, as a button says it: "Sign
	// in with <Account>".
	Account  string `json:"account"`
	ClientID string `json:"clientId"`
	// TokenURL is the final exchange endpoint, or for the standard device
	// grant the endpoint it polls, and the endpoint a refresh token is
	// renewed at.
	TokenURL string `json:"tokenUrl"`
	// Encoding is the body encoding of pkce-paste's code exchange and of
	// every renewal: SignInEncodingJSON or SignInEncodingForm. A wrong one
	// can spend a rotating refresh token, so it is declared, never guessed.
	// codex-device-code fixes its own exchange's.
	Encoding string `json:"encoding"`
	// Scopes are requested in order, each its own string.
	Scopes []string   `json:"scopes,omitempty"`
	Flow   SignInFlow `json:"flow"`
	// Claims are values the harness's CLI needs beside the token, by name.
	// The one named ClaimSubscriptionType is the login's plan.
	Claims map[string]Claim `json:"claims,omitempty"`
}

// The encodings a SignIn's token requests take.
const (
	SignInEncodingJSON = "json"
	SignInEncodingForm = "form"
)

// ClaimSubscriptionType names the claim that is a sign-in's plan, its
// subscriptionType, as a saved login carries one.
const ClaimSubscriptionType = "subscriptionType"

// MaxClaimBytes is the longest a claim's value may be. A claim is an
// identifier or a plan, and it travels into every box in plain text.
const MaxClaimBytes = 256

// ClaimCarriesCredential reports whether a claim's value may not travel into
// a box: it is longer than MaxClaimBytes, or holds one of the login's
// credentials. A bundle declares where a claim is read, so it could point
// one at a token; the sentinel is the only form a credential reaches a box
// in.
func ClaimCarriesCredential(value string, credentials ...string) bool {
	if len(value) > MaxClaimBytes {
		return true
	}
	for _, credential := range credentials {
		if credential != "" && strings.Contains(value, credential) {
			return true
		}
	}
	return false
}

// The sources a Claim is read from.
const (
	// ClaimFromTokenResponse reads Path in the token response's JSON.
	ClaimFromTokenResponse = "token-response"
	// ClaimFromJWT reads Path in the payload of the JWT the token
	// response's top-level Field holds (Codex's id_token). The client
	// reads it unverified: the token came straight from TokenURL.
	ClaimFromJWT = "jwt"
	// ClaimFromURL reads Path in the JSON a GET of URL answers, sent the
	// access token as a bearer token.
	ClaimFromURL = "url"
)

// Claim is one value a client reads at sign-in and the server stores with
// it. The server never fetches one (ADR 26-12-15-359 §2).
type Claim struct {
	Source string `json:"source"`
	// Field is the token response's field holding the JWT (jwt only).
	Field string `json:"field,omitempty"`
	// URL is fetched with the access token (url only).
	URL string `json:"url,omitempty"`
	// Path is the value's keys from the document's root, one segment each:
	// a key may hold dots or slashes ("https://api.openai.com/auth").
	Path []string `json:"path"`
}

// The protocols a SignInFlow names. A client that implements none of a
// provider's leaves its login to the box.
const (
	// SignInPKCEPaste is a browser authorization with S256 PKCE and a state
	// per attempt, whose callback result the person pastes back into the
	// client that started it (Claude Code).
	SignInPKCEPaste = "pkce-paste"
	// SignInDeviceCode is RFC 8628 device authorization, polled at TokenURL
	// (GitHub Copilot).
	SignInDeviceCode = "device-code"
	// SignInCodexDeviceCode is the Codex CLI's own device protocol: a user
	// code from DeviceAuthorizationURL, polled at PollURL for an
	// authorization code, exchanged at TokenURL with the verifier the poll
	// returns and RedirectURI.
	SignInCodexDeviceCode = "codex-device-code"
)

// SignInFlow is the protocol a SignIn runs and the endpoints only it uses.
// Kind discriminates; a field another kind uses is refused, so a
// declaration says nothing its protocol does not read.
type SignInFlow struct {
	Kind                   string `json:"kind"`
	AuthorizeURL           string `json:"authorizeUrl,omitempty"`
	RedirectURI            string `json:"redirectUri,omitempty"`
	DeviceAuthorizationURL string `json:"deviceAuthorizationUrl,omitempty"`
	VerificationURL        string `json:"verificationUrl,omitempty"`
	PollURL                string `json:"pollUrl,omitempty"`
}

const (
	// MaxURLLength bounds every URL a bundle declares for a client to open
	// or call.
	MaxURLLength = 2048
	// MaxAccountLength bounds SignIn.Account, in characters.
	MaxAccountLength = 64
	// MaxClientIDLength and MaxScopes bound the grant's public identity.
	MaxClientIDLength = 256
	MaxScopes         = 32
	MaxScopeLength    = 256
	// MaxClaims and MaxClaimPath bound a sign-in's claims; a claim's name
	// and each path segment are at most MaxClaimSegmentLength characters.
	MaxClaims             = 16
	MaxClaimPath          = 16
	MaxClaimSegmentLength = 256
)

// claimNamePattern and tokenFieldPattern are a claim's name and a token
// response's top-level field: identifiers, which a writer and a launcher
// can use as they are.
var (
	claimNamePattern  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,63}$`)
	tokenFieldPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
)

// scopeTokenPattern is RFC 6749 §3.3's scope-token: printable ASCII but
// space, double quote and backslash.
var scopeTokenPattern = regexp.MustCompile(`^[\x21\x23-\x5B\x5D-\x7E]+$`)

// Validate checks the declaration's format: bounded text, the fields its
// flow needs and none it does not, and every URL an absolute HTTPS URL.
func (s SignIn) Validate() error {
	if s.Account == "" {
		return errors.New("sign-in requires an account")
	}
	if err := ValidatePlainText(s.Account, MaxAccountLength); err != nil {
		return fmt.Errorf("sign-in account: %w", err)
	}
	if s.ClientID == "" || len(s.ClientID) > MaxClientIDLength || !scopeTokenPattern.MatchString(s.ClientID) {
		return errors.New("sign-in requires a client ID of printable characters, without spaces")
	}
	if err := ValidatePublicURL(s.TokenURL); err != nil {
		return fmt.Errorf("sign-in tokenUrl: %w", err)
	}
	if s.Encoding != SignInEncodingJSON && s.Encoding != SignInEncodingForm {
		return fmt.Errorf("sign-in encoding must be %q or %q", SignInEncodingJSON, SignInEncodingForm)
	}
	if len(s.Scopes) > MaxScopes {
		return fmt.Errorf("sign-in declares more than %d scopes", MaxScopes)
	}
	seen := map[string]bool{}
	for _, scope := range s.Scopes {
		if len(scope) > MaxScopeLength || !scopeTokenPattern.MatchString(scope) {
			return fmt.Errorf("sign-in scope %q must be one scope token, without spaces", scope)
		}
		if seen[scope] {
			return fmt.Errorf("sign-in scope %q is declared twice", scope)
		}
		seen[scope] = true
	}
	if err := s.Flow.validate(); err != nil {
		return err
	}
	if len(s.Claims) > MaxClaims {
		return fmt.Errorf("sign-in declares more than %d claims", MaxClaims)
	}
	for name, claim := range s.Claims {
		if !claimNamePattern.MatchString(name) {
			return fmt.Errorf("sign-in claim %q must be a name of letters and digits", name)
		}
		if err := claim.validate(); err != nil {
			return fmt.Errorf("sign-in claim %s: %w", name, err)
		}
	}
	return nil
}

func (c Claim) validate() error {
	if len(c.Path) == 0 || len(c.Path) > MaxClaimPath {
		return fmt.Errorf("requires a path of 1 to %d keys", MaxClaimPath)
	}
	for _, key := range c.Path {
		if key == "" {
			return errors.New("path has an empty key")
		}
		if err := ValidatePlainText(key, MaxClaimSegmentLength); err != nil {
			return fmt.Errorf("path key: %w", err)
		}
	}
	switch c.Source {
	case ClaimFromTokenResponse:
		if c.Field != "" || c.URL != "" {
			return errors.New("a token-response claim names no field or url")
		}
	case ClaimFromJWT:
		if !tokenFieldPattern.MatchString(c.Field) || c.URL != "" {
			return errors.New("a jwt claim names the token response field holding the JWT, and no url")
		}
	case ClaimFromURL:
		if c.Field != "" {
			return errors.New("a url claim names no field")
		}
		if err := ValidatePublicURL(c.URL); err != nil {
			return fmt.Errorf("url: %w", err)
		}
	default:
		return fmt.Errorf("unsupported claim source %q", c.Source)
	}
	return nil
}

func (f SignInFlow) validate() error {
	urls := map[string]string{
		"authorizeUrl":           f.AuthorizeURL,
		"redirectUri":            f.RedirectURI,
		"deviceAuthorizationUrl": f.DeviceAuthorizationURL,
		"verificationUrl":        f.VerificationURL,
		"pollUrl":                f.PollURL,
	}
	var wants []string
	switch f.Kind {
	case SignInPKCEPaste:
		wants = []string{"authorizeUrl", "redirectUri"}
	case SignInDeviceCode:
		wants = []string{"deviceAuthorizationUrl"}
	case SignInCodexDeviceCode:
		wants = []string{"deviceAuthorizationUrl", "verificationUrl", "pollUrl", "redirectUri"}
	case "":
		return errors.New("sign-in flow requires a kind")
	default:
		return fmt.Errorf("unsupported sign-in flow kind %q", f.Kind)
	}
	for _, name := range wants {
		if urls[name] == "" {
			return fmt.Errorf("sign-in flow %s requires %s", f.Kind, name)
		}
		if err := ValidatePublicURL(urls[name]); err != nil {
			return fmt.Errorf("sign-in flow %s: %s: %w", f.Kind, name, err)
		}
		delete(urls, name)
	}
	for name, value := range urls {
		if value != "" {
			return fmt.Errorf("sign-in flow %s does not use %s", f.Kind, name)
		}
	}
	return nil
}

// ValidatePlainText reports whether s is one line of at most limit
// characters, with no control or format characters: text a client shows as
// text, which cannot reorder or hide what is around it.
func ValidatePlainText(s string, limit int) error {
	if !utf8.ValidString(s) {
		return errors.New("is not valid UTF-8")
	}
	if n := utf8.RuneCountInString(s); n > limit {
		return fmt.Errorf("is %d characters, more than %d", n, limit)
	}
	if strings.TrimSpace(s) != s {
		return errors.New("has leading or trailing space")
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf) {
			return fmt.Errorf("contains control or format character %U", r)
		}
	}
	return nil
}

// ValidatePublicURL reports whether raw is an absolute HTTPS URL naming a
// host, with no user information or fragment, as every URL a bundle
// declares for a client must be (ADR 26-11-19-641 §3). It is format alone:
// whether a client may send anything to that host is the client's policy.
func ValidatePublicURL(raw string) error {
	if len(raw) > MaxURLLength {
		return fmt.Errorf("URL is longer than %d bytes", MaxURLLength)
	}
	if strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, " \t\r\n\\") {
		return fmt.Errorf("URL %q contains whitespace or a backslash", raw)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("URL %q does not parse", raw)
	}
	if u.Scheme != "https" || u.Opaque != "" || u.Hostname() == "" {
		return fmt.Errorf("URL %q must be an absolute https URL with a host", raw)
	}
	if u.User != nil {
		return fmt.Errorf("URL %q must not carry user information", raw)
	}
	if strings.Contains(raw, "#") {
		return fmt.Errorf("URL %q must not carry a fragment", raw)
	}
	return nil
}
