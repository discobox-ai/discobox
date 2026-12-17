package harness

import (
	"errors"
	"fmt"
	"regexp"
	"slices"

	"github.com/discobox-ai/discobox/pkg/harnesscapture"
	"github.com/discobox-ai/discobox/pkg/secretroute"
)

// Provider is one credential provider a harness signs in to, as its bundle
// declares it in harness.providers (ADR 26-12-15-359 §1): the variable a
// login is delivered at, the types it comes as, where it may be sent, and
// how a client outside any box signs in to it. A ManualRoutes entry has no
// fixed destination: a person binds it with routes of their own, and it
// takes no sign-in. Any other entry whose types include token takes an API
// key, and one with SignIn offers an OAuth login.
//
// harness.secrets stays what a harness asks to have bound, and the only
// source of oneOfGroup and delivery. A server snapshots this list onto the
// config and publishes it; no pool or box is ever sent it.
type Provider struct {
	ID               string   `json:"id"`
	EnvName          string   `json:"envName"`
	Types            []string `json:"types"`
	MultipleAccounts bool     `json:"multipleAccounts,omitempty"`
	// Routes are where the credential may be sent; TypeRoutes overrides
	// them for one delivered type.
	Routes     []harnesscapture.Route            `json:"routes,omitempty"`
	TypeRoutes map[string][]harnesscapture.Route `json:"typeRoutes,omitempty"`
	// ManualRoutes says why the provider has no fixed destination.
	ManualRoutes string  `json:"manualRoutes,omitempty"`
	SignIn       *SignIn `json:"signIn,omitempty"`
}

// The credential types a Provider delivers.
const (
	CredentialToken = "token"
	CredentialOAuth = "oauth"
)

const (
	// MaxProviders bounds harness.providers; omp's, the longest, has 27.
	MaxProviders = 64
	// MaxManualRoutesLength bounds a ManualRoutes explanation, in characters.
	MaxManualRoutesLength = 512
)

var (
	// providerIDPattern is an ID a sign-in's URL can carry as it is.
	providerIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	envNamePattern    = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,127}$`)
)

// ValidateProviders reports whether the providers the image declares are
// well formed, and agree with what its save-back and its secrets say about
// the same provider and variable.
func (i Image) ValidateProviders() error {
	if len(i.Providers) > MaxProviders {
		return fmt.Errorf("declares more than %d providers", MaxProviders)
	}
	ids, envs := map[string]bool{}, map[string]bool{}
	for _, p := range i.Providers {
		if err := p.validate(); err != nil {
			return fmt.Errorf("provider %q: %w", p.ID, err)
		}
		if ids[p.ID] {
			return fmt.Errorf("provider %q is declared twice", p.ID)
		}
		if envs[p.EnvName] {
			return fmt.Errorf("provider %q: variable %s is another provider's", p.ID, p.EnvName)
		}
		ids[p.ID], envs[p.EnvName] = true, true
		for _, secret := range i.Secrets {
			if secret.Name == p.EnvName && !sameRoutes(secret.Routes, p.Routes) {
				return fmt.Errorf("provider %q: secret %s declares other routes", p.ID, p.EnvName)
			}
		}
	}
	return i.providersAgreeWithSaveBack()
}

// providersAgreeWithSaveBack refuses a bundle whose two provider lists
// disagree on an entry, until save-back's is removed: a server renews a
// saved login with save-back's OAuth and a sign-in with the declaration's,
// and a different encoding or endpoint for one grant can spend a rotating
// refresh token. A bundle declaring only one of the lists has nothing to
// agree with.
func (i Image) providersAgreeWithSaveBack() error {
	if i.SaveBack == nil || len(i.Providers) == 0 {
		return nil
	}
	if len(i.SaveBack.Providers) != len(i.Providers) {
		return errors.New("providers and saveBack.providers must declare the same providers")
	}
	for _, saved := range i.SaveBack.Providers {
		p, ok := i.Provider(saved.ID)
		if !ok {
			return fmt.Errorf("saveBack provider %q is not in providers", saved.ID)
		}
		if saved.EnvName != p.EnvName || !slices.Equal(saved.Types, p.Types) || saved.MultipleAccounts != p.MultipleAccounts {
			return fmt.Errorf("provider %q: providers and saveBack.providers disagree on its variable, types or accounts", p.ID)
		}
		if !sameRoutes(saved.Routes, p.Routes) || saved.ManualRoutes != p.ManualRoutes || len(saved.TypeRoutes) != len(p.TypeRoutes) {
			return fmt.Errorf("provider %q: providers and saveBack.providers disagree on its routes", p.ID)
		}
		for kind, routes := range saved.TypeRoutes {
			if !sameRoutes(routes, p.TypeRoutes[kind]) {
				return fmt.Errorf("provider %q: providers and saveBack.providers disagree on its %s routes", p.ID, kind)
			}
		}
		if saved.OAuth == nil {
			continue
		}
		encoding := saved.OAuth.Encoding
		if encoding == "" {
			encoding = SignInEncodingJSON
		}
		if p.SignIn == nil || p.SignIn.ClientID != saved.OAuth.ClientID || p.SignIn.TokenURL != saved.OAuth.TokenURL || p.SignIn.Encoding != encoding {
			return fmt.Errorf("provider %q: its signIn must name saveBack's OAuth clientId, tokenUrl and encoding", p.ID)
		}
	}
	return nil
}

// Provider is the image's provider with id.
func (i Image) Provider(id string) (Provider, bool) {
	for _, p := range i.Providers {
		if p.ID == id {
			return p, true
		}
	}
	return Provider{}, false
}

// CredentialRoutes are where a credential of the provider delivered as kind
// may be sent: its TypeRoutes for kind, else its Routes. A ManualRoutes
// provider has none.
func (p Provider) CredentialRoutes(kind string) []harnesscapture.Route {
	if p.ManualRoutes != "" {
		return nil
	}
	if routes, ok := p.TypeRoutes[kind]; ok {
		return routes
	}
	return p.Routes
}

func (p Provider) validate() error {
	if !providerIDPattern.MatchString(p.ID) {
		return errors.New("id must be lowercase letters, digits and hyphens")
	}
	if !envNamePattern.MatchString(p.EnvName) {
		return fmt.Errorf("envName %q must be an uppercase environment variable name", p.EnvName)
	}
	if len(p.Types) == 0 {
		return errors.New("declares no types")
	}
	for i, kind := range p.Types {
		if kind != CredentialToken && kind != CredentialOAuth {
			return fmt.Errorf("unsupported type %q", kind)
		}
		if slices.Contains(p.Types[:i], kind) {
			return fmt.Errorf("type %q is declared twice", kind)
		}
	}
	if p.ManualRoutes != "" {
		if len(p.Routes) > 0 || len(p.TypeRoutes) > 0 {
			return errors.New("a manualRoutes provider declares no routes")
		}
		if err := ValidatePlainText(p.ManualRoutes, MaxManualRoutesLength); err != nil {
			return fmt.Errorf("manualRoutes: %w", err)
		}
		if p.SignIn != nil {
			return errors.New("a manualRoutes provider takes no sign-in: it has no fixed destination")
		}
		return nil
	}
	if len(p.Routes) == 0 {
		return errors.New("requires routes or manualRoutes")
	}
	policies := [][]harnesscapture.Route{p.Routes}
	for kind, routes := range p.TypeRoutes {
		if !slices.Contains(p.Types, kind) {
			return fmt.Errorf("typeRoutes names type %q, which it does not declare", kind)
		}
		if len(routes) == 0 {
			return fmt.Errorf("typeRoutes %s is empty", kind)
		}
		policies = append(policies, routes)
	}
	for _, routes := range policies {
		for _, route := range routes {
			if _, err := secretroute.Normalize(secretroute.Route(route)); err != nil {
				return fmt.Errorf("route: %w", err)
			}
		}
	}
	if p.SignIn != nil {
		if err := p.SignIn.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// sameRoutes reports whether two route lists say the same, in the same
// order.
func sameRoutes(a, b []harnesscapture.Route) bool {
	return slices.EqualFunc(a, b, func(x, y harnesscapture.Route) bool {
		return secretroute.Format(secretroute.Route(x)) == secretroute.Format(secretroute.Route(y))
	})
}
