package harnesscapture

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// SignIn is how a client outside any box starts a provider's login (ADR
// 26-11-19-641 §2): the public half of the grant whose renewal OAuth
// declares. It is data for a client implementing one of the fixed protocols
// SignInFlow names, and confers nothing on the server: no refresh, capture
// or route follows from it. It carries no secret and no per-attempt
// material, and listing it never calls any URL in it.
//
// Whether a client may send a person to these endpoints is the client's
// trust policy, never the bundle's (§3): this is only checked for format.
type SignIn struct {
	// Account is what the person signs in with, as a button says it: "Sign
	// in with <Account>".
	Account  string `json:"account"`
	ClientID string `json:"clientId"`
	// TokenURL is the final exchange endpoint, or for the standard device
	// grant the endpoint it polls.
	TokenURL string `json:"tokenUrl"`
	// Scopes are requested in order, each its own string.
	Scopes []string   `json:"scopes,omitempty"`
	Flow   SignInFlow `json:"flow"`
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
	return s.Flow.validate()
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

// ForBox is d as a box and its pool are given it: with no provider's sign-in
// and no OAuth client secret. Both are for the control plane and clients
// outside any box, and confer nothing in one: sign-in starts a login, and the
// client secret authenticates the server's renewal. A pool's protocol has
// no field for either, so a pool agent of any release refuses a definition
// that carries one.
func (d *Definition) ForBox() *Definition {
	if d == nil {
		return nil
	}
	out := *d
	out.Providers = slices.Clone(d.Providers)
	for i := range out.Providers {
		out.Providers[i].SignIn = nil
		if oauth := out.Providers[i].OAuth; oauth != nil && oauth.ClientSecret != "" {
			stripped := *oauth
			stripped.ClientSecret = ""
			out.Providers[i].OAuth = &stripped
		}
	}
	return &out
}
