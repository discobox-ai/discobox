package harness

import (
	"strings"
	"testing"
)

func vendorRoutes() []Route {
	return []Route{{Hosts: []string{"api.vendor.example"}}}
}

func vendorProvider() Provider {
	return Provider{ID: "vendor", EnvName: "VENDOR_TOKEN", Types: []string{CredentialOAuth}, Routes: vendorRoutes(), SignIn: pkceSignIn()}
}

// vendorImage declares one provider, and the secret at its variable.
func vendorImage() Image {
	return Image{
		Providers: []Provider{vendorProvider()},
		Secrets:   []Secret{{Name: "VENDOR_TOKEN", Required: true, Routes: vendorRoutes()}},
	}
}

func TestProvidersValidate(t *testing.T) {
	if err := vendorImage().ValidateProviders(); err != nil {
		t.Fatal(err)
	}
	manual := Provider{ID: "azure", EnvName: "AZURE_TOKEN", Types: []string{CredentialToken}, ManualRoutes: "Azure's endpoint is the person's own resource."}
	key := Provider{ID: "vendor-key", EnvName: "VENDOR_KEY", Types: []string{CredentialToken}, Routes: vendorRoutes()}
	if err := (Image{Providers: []Provider{manual, key}}).ValidateProviders(); err != nil {
		t.Fatalf("a key and a manual provider: %v", err)
	}
	for name, mutate := range map[string]func(*Provider){
		"no id":              func(p *Provider) { p.ID = "" },
		"id not a slug":      func(p *Provider) { p.ID = "Vendor/1" },
		"lowercase variable": func(p *Provider) { p.EnvName = "vendor_token" },
		"no types":           func(p *Provider) { p.Types = nil },
		"unknown type":       func(p *Provider) { p.Types = []string{"cookie"} },
		"type twice":         func(p *Provider) { p.Types = []string{"oauth", "oauth"} },
		"no routes":          func(p *Provider) { p.Routes = nil },
		"type routes alone": func(p *Provider) {
			p.TypeRoutes, p.Routes = map[string][]Route{"oauth": vendorRoutes()}, nil
		},
		"type routes, other type":  func(p *Provider) { p.TypeRoutes = map[string][]Route{"token": vendorRoutes()} },
		"empty type routes":        func(p *Provider) { p.TypeRoutes = map[string][]Route{"oauth": {}} },
		"bad route":                func(p *Provider) { p.Routes = []Route{{Hosts: []string{"bad host"}}} },
		"manual with routes":       func(p *Provider) { p.ManualRoutes = "why" },
		"manual with sign-in":      func(p *Provider) { p.Routes, p.ManualRoutes = nil, "why" },
		"manual text not one line": func(p *Provider) { p.Routes, p.SignIn, p.ManualRoutes = nil, nil, "a\nb" },
		"manual text too long": func(p *Provider) {
			p.Routes, p.SignIn, p.ManualRoutes = nil, nil, strings.Repeat("a", MaxManualRoutesLength+1)
		},
		"sign-in without encoding":  func(p *Provider) { p.SignIn.Encoding = "" },
		"sign-in with bad endpoint": func(p *Provider) { p.SignIn.TokenURL = "http://auth.vendor.example/token" },
	} {
		p := vendorProvider()
		mutate(&p)
		if err := (Image{Providers: []Provider{p}}).ValidateProviders(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	twice := Image{Providers: []Provider{key, key}}
	if err := twice.ValidateProviders(); err == nil {
		t.Error("accepted a provider declared twice")
	}
	other := key
	other.ID = "other"
	if err := (Image{Providers: []Provider{key, other}}).ValidateProviders(); err == nil {
		t.Error("accepted two providers on one variable")
	}
}

// A secret at a provider's variable declares the provider's routes: both
// say where one login may be sent.
func TestProvidersAgreeWithSecrets(t *testing.T) {
	for name, mutate := range map[string]func(*Image){
		"secret routes differ": func(i *Image) { i.Secrets[0].Routes = []Route{{Hosts: []string{"elsewhere.example"}}} },
		"secret has no routes": func(i *Image) { i.Secrets[0].Routes = nil },
	} {
		image := vendorImage()
		mutate(&image)
		if err := image.ValidateProviders(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// A layer that declares providers declares them all; one that declares
// none keeps the image's beneath.
func TestLayerProviders(t *testing.T) {
	base := &Image{ID: "vendor", Providers: []Provider{vendorProvider()}}
	if merged := mergeHarness(base, &Image{Name: "Vendor"}); len(merged.Providers) != 1 {
		t.Fatalf("a layer declaring none dropped the providers: %+v", merged.Providers)
	}
	key := Provider{ID: "key", EnvName: "KEY", Types: []string{"token"}, Routes: vendorRoutes()}
	merged := mergeHarness(base, &Image{Providers: []Provider{key}})
	if len(merged.Providers) != 1 || merged.Providers[0].ID != "key" {
		t.Fatalf("providers = %+v", merged.Providers)
	}
}
