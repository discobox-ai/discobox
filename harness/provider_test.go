package harness

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/harnesscapture"
)

func vendorRoutes() []harnesscapture.Route {
	return []harnesscapture.Route{{Hosts: []string{"api.vendor.example"}}}
}

func vendorProvider() Provider {
	return Provider{ID: "vendor", EnvName: "VENDOR_TOKEN", Types: []string{CredentialOAuth}, Routes: vendorRoutes(), SignIn: pkceSignIn()}
}

// vendorImage declares one provider in both lists, as a built-in does until
// save-back's is removed.
func vendorImage() Image {
	// #nosec G101 -- synthetic public client metadata, no credential.
	oauth := &harnesscapture.OAuth{TokenURL: "https://auth.vendor.example/token", ClientID: "client"}
	return Image{
		Providers: []Provider{vendorProvider()},
		Secrets:   []Secret{{Name: "VENDOR_TOKEN", Required: true, Routes: vendorRoutes()}},
		SaveBack: &harnesscapture.Definition{
			Version: harnesscapture.Version, Watch: []string{".vendor/auth.json"},
			ExportCommand: []string{"/bin/export"}, HandoffCommand: []string{"/bin/handoff"},
			Providers: []harnesscapture.Provider{{ID: "vendor", EnvName: "VENDOR_TOKEN", Types: []string{"oauth"}, OAuth: oauth, Routes: vendorRoutes()}},
		},
	}
}

func TestProvidersValidate(t *testing.T) {
	if err := vendorImage().ValidateProviders(); err != nil {
		t.Fatal(err)
	}
	manual := Provider{ID: "azure", EnvName: "AZURE_TOKEN", Types: []string{CredentialToken}, ManualRoutes: "Azure's endpoint is the person's own resource."}
	key := Provider{ID: "vendor-key", EnvName: "VENDOR_KEY", Types: []string{CredentialToken}, Routes: vendorRoutes()}
	if err := (Image{Providers: []Provider{manual, key}}).ValidateProviders(); err != nil {
		t.Fatalf("a key and a manual provider, no save-back: %v", err)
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
			p.TypeRoutes, p.Routes = map[string][]harnesscapture.Route{"oauth": vendorRoutes()}, nil
		},
		"type routes, other type":  func(p *Provider) { p.TypeRoutes = map[string][]harnesscapture.Route{"token": vendorRoutes()} },
		"empty type routes":        func(p *Provider) { p.TypeRoutes = map[string][]harnesscapture.Route{"oauth": {}} },
		"bad route":                func(p *Provider) { p.Routes = []harnesscapture.Route{{Hosts: []string{"bad host"}}} },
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

// Until save-back's list is removed, the two lists must say the same of one
// provider: a sign-in is renewed with the declaration's endpoint and
// encoding, a saved login with save-back's.
func TestProvidersAgreeWithSaveBackAndSecrets(t *testing.T) {
	for name, mutate := range map[string]func(*Image){
		"other variable":     func(i *Image) { i.Providers[0].EnvName = "VENDOR_OTHER" },
		"other types":        func(i *Image) { i.Providers[0].Types = []string{"token", "oauth"} },
		"other accounts":     func(i *Image) { i.Providers[0].MultipleAccounts = true },
		"other routes":       func(i *Image) { i.Providers[0].Routes = []harnesscapture.Route{{Hosts: []string{"elsewhere.example"}}} },
		"other type routes":  func(i *Image) { i.Providers[0].TypeRoutes = map[string][]harnesscapture.Route{"oauth": vendorRoutes()} },
		"other client":       func(i *Image) { i.Providers[0].SignIn.ClientID = "other" },
		"other token url":    func(i *Image) { i.Providers[0].SignIn.TokenURL = "https://elsewhere.example/token" },
		"other encoding":     func(i *Image) { i.Providers[0].SignIn.Encoding = SignInEncodingForm },
		"renewal, no signIn": func(i *Image) { i.Providers[0].SignIn = nil },
		"missing provider": func(i *Image) {
			i.Providers = []Provider{{ID: "key", EnvName: "KEY", Types: []string{"token"}, Routes: vendorRoutes()}}
		},
		"extra provider": func(i *Image) {
			i.Providers = append(i.Providers, Provider{ID: "key", EnvName: "KEY", Types: []string{"token"}, Routes: vendorRoutes()})
		},
		"secret routes differ": func(i *Image) { i.Secrets[0].Routes = []harnesscapture.Route{{Hosts: []string{"elsewhere.example"}}} },
		"secret has no routes": func(i *Image) { i.Secrets[0].Routes = nil },
	} {
		image := vendorImage()
		image.Providers[0].SignIn = pkceSignIn()
		mutate(&image)
		if err := image.ValidateProviders(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// save-back's empty encoding is JSON.
	image := vendorImage()
	image.SaveBack.Providers[0].OAuth.Encoding = "form"
	image.Providers[0].SignIn.Encoding = SignInEncodingForm
	if err := image.ValidateProviders(); err != nil {
		t.Errorf("form on both: %v", err)
	}
}

// A bundle without harness.providers registers as it did, and a sign-in its
// save-back still declares is not read: there is nowhere for it to go.
func TestImageWithoutProvidersIgnoresSaveBackSignIn(t *testing.T) {
	raw := `{"harness":{"id":"acme","name":"Acme","runCommand":["acme"],"saveBack":{"version":1,"watch":["a"],"exportCommand":["/x"],"handoffCommand":["/y"],"providers":[
	  {"id":"gh","envName":"GH","types":["token"],"signIn":{"account":"GitHub","clientId":"Ov23","tokenUrl":"https://github.com/login/oauth/access_token","flow":{"kind":"device-code","deviceAuthorizationUrl":"https://github.com/login/device/code"}}}]}}}`
	var m ImageMetadata
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	if err := m.ValidateFor("linux"); err != nil {
		t.Fatal(err)
	}
	if m.Harness.Providers != nil {
		t.Fatalf("providers = %+v", m.Harness.Providers)
	}
	out, err := json.Marshal(m.Harness.SaveBack)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "signIn") {
		t.Fatalf("save-back kept its sign-in: %s", out)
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
