package harnessconfigs

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	apigen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/pkg/harnesscapture"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/services"
)

var acmePresentation = harness.Presentation{
	Description: "Acme's agent, in your terminal.", Vendor: "Acme",
	Icon: "M0 0h24v24H0z", AccentColor: "#123ABC", Homepage: "https://acme.example/agent",
}

// acmeSaveBack has a refresh-only provider, a sign-in-only token provider,
// and one declaring both for one grant.
//
//nolint:gosec // G101: synthetic public client metadata, no credential.
func acmeSaveBack() *harnesscapture.Definition {
	oauth := &harnesscapture.OAuth{TokenURL: "https://auth.acme.example/token", ClientID: "acme-cli"}
	return &harnesscapture.Definition{
		Version: harnesscapture.Version, Watch: []string{".acme/auth.json"},
		ExportCommand: []string{"/usr/bin/acme-export"}, HandoffCommand: []string{"/usr/bin/acme-handoff"},
		Providers: []harnesscapture.Provider{
			{ID: "renew", EnvName: "ACME_RENEW", Types: []string{"oauth"}, OAuth: oauth},
			{ID: "github", EnvName: "ACME_GITHUB", Types: []string{"token"}, SignIn: &harnesscapture.SignIn{
				Account: "GitHub", ClientID: "Ov23acme", TokenURL: "https://github.com/login/oauth/access_token",
				Scopes: []string{"read:user", "repo"},
				Flow:   harnesscapture.SignInFlow{Kind: harnesscapture.SignInDeviceCode, DeviceAuthorizationURL: "https://github.com/login/device/code"},
			}},
			{ID: "acme", EnvName: "ACME_TOKEN", Types: []string{"oauth"}, OAuth: oauth, SignIn: &harnesscapture.SignIn{
				Account: "Acme", ClientID: "acme-cli", TokenURL: "https://auth.acme.example/token",
				Flow: harnesscapture.SignInFlow{Kind: harnesscapture.SignInPKCEPaste, AuthorizeURL: "https://acme.example/authorize", RedirectURI: "https://acme.example/callback"},
			}},
		},
	}
}

func declarePresentation(inspector *stubInspector, bundle string, presentation harness.Presentation, saveBack *harnesscapture.Definition) {
	metadata := inspector.byImage[bundle]
	image := *metadata.Harness
	image.Presentation, image.SaveBack = presentation, saveBack
	metadata.Harness = &image
	inspector.byImage[bundle] = metadata
}

// apiConfig is the config as the list and get responses carry it.
func apiConfig(t *testing.T, cfg *model.HarnessConfig) map[string]any {
	t.Helper()
	body, err := services.Convert[apimodel.HarnessConfig](cfg)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := body.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// A newly registered bundle's presentation and sign-in reach the API's
// config, beside the config's own name, from the stored snapshot alone.
func TestRegisteredBundlePublishesPresentationAndSignIn(t *testing.T) {
	ctx := context.Background()
	svc, inspector := bundleService(t)
	declarePresentation(inspector, "example.com/acme:v1", acmePresentation, acmeSaveBack())
	created := variantRoot(t, svc)
	if created.Presentation != acmePresentation {
		t.Fatalf("presentation = %+v", created.Presentation)
	}
	listed, err := svc.ListHarnessConfigs(ctx, "project-1")
	if err != nil || len(listed) != 1 {
		t.Fatalf("list = %v, %v", listed, err)
	}
	got := apiConfig(t, &listed[0])
	for field, want := range map[string]string{
		"name": "Acme", "description": acmePresentation.Description, "vendor": "Acme",
		"icon": acmePresentation.Icon, "accentColor": "#123ABC", "homepage": "https://acme.example/agent",
	} {
		if got[field] != want {
			t.Errorf("%s = %v, want %q", field, got[field], want)
		}
	}
	providers := got["saveBack"].(map[string]any)["providers"].([]any)
	if _, ok := providers[0].(map[string]any)["signIn"]; ok {
		t.Error("refresh-only provider has a sign-in")
	}
	signIn := providers[1].(map[string]any)["signIn"].(map[string]any)
	if signIn["account"] != "GitHub" || signIn["flow"].(map[string]any)["kind"] != "device-code" {
		t.Errorf("token provider sign-in = %v", signIn)
	}
	if _, ok := providers[1].(map[string]any)["oauth"]; ok {
		t.Error("sign-in-only provider grew a refresh definition")
	}
	if providers[2].(map[string]any)["signIn"].(map[string]any)["flow"].(map[string]any)["authorizeUrl"] != "https://acme.example/authorize" {
		t.Errorf("pkce provider = %v", providers[2])
	}
}

// A bundle declaring none of it — every bundle before this — registers, and
// its config carries none of the fields.
func TestOlderBundleHasNoPresentation(t *testing.T) {
	svc, _ := bundleService(t)
	got := apiConfig(t, variantRoot(t, svc))
	for _, field := range []string{"description", "vendor", "icon", "accentColor", "homepage", "saveBack"} {
		if _, ok := got[field]; ok {
			t.Errorf("%s present: %v", field, got[field])
		}
	}
}

// A refresh takes the bundle's new declaration and clears what it no longer
// declares; a child following the config takes the same.
func TestRefreshReplacesPresentationAndChildFollows(t *testing.T) {
	ctx := context.Background()
	svc, inspector := bundleService(t)
	declarePresentation(inspector, "example.com/acme:v1", acmePresentation, acmeSaveBack())
	parent := variantRoot(t, svc)
	child := newVariant(t, svc, parent, "acme-work")
	if child.Presentation != acmePresentation || child.Name == parent.Name {
		t.Fatalf("child = %q %+v", child.Name, child.Presentation)
	}
	svc.sandboxes = &stubSandboxRuntime{}
	declarePresentation(inspector, "example.com/acme:v1", harness.Presentation{Description: "Renamed."}, nil)
	refreshed, err := svc.RefreshHarnessConfigImage(ctx, parent.ProjectID, parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := harness.Presentation{Description: "Renamed."}
	if refreshed.Presentation != want || refreshed.SaveBack != nil {
		t.Fatalf("refreshed = %+v %+v", refreshed.Presentation, refreshed.SaveBack)
	}
	got, err := svc.store.GetHarnessConfig(ctx, child.ProjectID, child.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Presentation != want || got.SaveBack != nil || got.Name != child.Name {
		t.Fatalf("child = %q %+v %+v", got.Name, got.Presentation, got.SaveBack)
	}
}

// Metadata outside its format refuses the registration and the refresh,
// and a refused refresh leaves the stored snapshot as it was.
func TestInvalidPresentationOrSignInIsRefused(t *testing.T) {
	ctx := context.Background()
	for name, declare := range map[string]func(*stubInspector){
		"markup icon": func(i *stubInspector) {
			declarePresentation(i, "example.com/acme:v1", harness.Presentation{Icon: `<svg onload="x"/>`}, nil)
		},
		"http homepage": func(i *stubInspector) {
			declarePresentation(i, "example.com/acme:v1", harness.Presentation{Homepage: "http://acme.example"}, nil)
		},
		"drifted grant": func(i *stubInspector) {
			saveBack := acmeSaveBack()
			saveBack.Providers[2].SignIn.ClientID = "other"
			declarePresentation(i, "example.com/acme:v1", harness.Presentation{}, saveBack)
		},
	} {
		t.Run(name, func(t *testing.T) {
			svc, inspector := bundleService(t)
			declarePresentation(inspector, "example.com/acme:v1", acmePresentation, nil)
			cfg := variantRoot(t, svc)
			declare(inspector)
			if _, err := svc.RefreshHarnessConfigImage(ctx, cfg.ProjectID, cfg.ID); err == nil {
				t.Fatal("refresh accepted")
			}
			got, err := svc.store.GetHarnessConfig(ctx, cfg.ProjectID, cfg.ID)
			if err != nil || got.Presentation != acmePresentation {
				t.Fatalf("snapshot disturbed: %+v %v", got.Presentation, err)
			}
			if _, err := svc.CreateHarnessConfig(ctx, "project-1", services.CreateHarnessConfigBody{
				Bundle: apigen.NewOptString("example.com/acme:v1"), Slug: apigen.NewOptString("acme-2"), Name: apigen.NewOptString("Acme 2"),
			}); err == nil {
				t.Fatal("registration accepted")
			}
		})
	}
}

// A built-in snapshotted by a server that kept no presentation picks its
// bundle's up at the same pin, with the child that follows it, and a pass
// with nothing new writes nothing.
func TestSeedingFillsPresentationAtTheSamePin(t *testing.T) {
	ctx := context.Background()
	svc, inspector := bundleService(t)
	svc.harnesses = bundleReferences(map[string]string{"shell": "example.com/acme:v1"})
	declarePresentation(inspector, "example.com/acme:v1", acmePresentation, acmeSaveBack())
	if err := svc.SeedBuiltIns(ctx, "project-1"); err != nil {
		t.Fatal(err)
	}
	builtIn, err := svc.store.GetHarnessConfigBySlug(ctx, "project-1", "shell")
	if err != nil {
		t.Fatal(err)
	}
	child := newVariant(t, svc, builtIn, "shell-work")
	// What an older server stored: the same pin and manifest, no
	// presentation, and save-back decoded without its sign-ins.
	for _, cfg := range []*model.HarnessConfig{builtIn, child} {
		cfg, err := svc.store.GetHarnessConfig(ctx, cfg.ProjectID, cfg.ID)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Presentation = harness.Presentation{}
		for i := range cfg.SaveBack.Providers {
			cfg.SaveBack.Providers[i].SignIn = nil
		}
		if err := svc.store.UpdateHarnessConfig(ctx, cfg); err != nil {
			t.Fatal(err)
		}
	}
	svc.sandboxes = &stubSandboxRuntime{}
	if err := svc.SeedBuiltIns(ctx, "project-1"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{builtIn.ID, child.ID} {
		got, err := svc.store.GetHarnessConfig(ctx, "project-1", id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Presentation != acmePresentation || got.SaveBack.Providers[1].SignIn == nil {
			t.Fatalf("%s not refilled: %+v", got.Slug, got.Presentation)
		}
	}
	before, _ := svc.store.GetHarnessConfig(ctx, "project-1", builtIn.ID)
	if err := svc.SeedBuiltIns(ctx, "project-1"); err != nil {
		t.Fatal(err)
	}
	after, _ := svc.store.GetHarnessConfig(ctx, "project-1", builtIn.ID)
	if after.Revision != before.Revision {
		t.Fatal("an unchanged pass rewrote the snapshot")
	}
	if !strings.HasPrefix(after.Icon, "M") {
		t.Fatalf("icon = %q", after.Icon)
	}
}
