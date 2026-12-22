package cli

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
	"github.com/discobox-ai/discobox/cli/internal/tui"
)

// The launcher's harnesses screen, on this side of the seam. What the window
// calls a harness is the control plane's harness config, and everything here is
// the same API and the same flows the `admin harness` subcommands run, so what
// the screen does is reproducible from a shell.

// Harnesses is one server's harness configs, oldest first, which is the order
// they were registered in — the built-ins the server ships lead, and anything
// registered by hand follows.
func (d *apiDataSource) Harnesses(ctx context.Context, server string) ([]tui.Harness, error) {
	d, err := d.on(ctx, server)
	if err != nil {
		return nil, err
	}
	configs, err := d.app.listHarnessConfigs(ctx, d.client, d.projectID)
	if err != nil {
		return nil, err
	}
	// The default is a property of the project rather than of the harness, so
	// it takes a request of its own.
	defaultID, err := d.app.defaultHarnessConfigID(ctx, d.client, d.projectID)
	if err != nil {
		return nil, err
	}
	signIns, err := harnessSignIns(ctx, d.client, d.projectID)
	if err != nil {
		return nil, err
	}
	// Best effort: a server from before it could say leaves the harnesses
	// unmarked, and nothing is offered on the strength of it.
	states, _ := harnessSignInStates(ctx, d.client, d.projectID, "", nil)
	harnesses := make([]tui.Harness, 0, len(configs))
	for _, cfg := range configs {
		harness := toTUIHarness(cfg, defaultID, signIns[cfg.ID])
		harness.SignIn = states[cfg.ID]
		harnesses = append(harnesses, harness)
	}
	return harnesses, nil
}

// CreateHarnessVariant uses the same create contract as harness create --extends.
func (d *apiDataSource) CreateHarnessVariant(ctx context.Context, server string, variant tui.NewHarnessVariant) (tui.Harness, error) {
	d, err := d.on(ctx, server)
	if err != nil {
		return tui.Harness{}, err
	}
	res, err := d.client.CreateHarnessConfig(ctx, &apimodel.CreateHarnessConfigBody{
		Extends: apiclientgen.NewOptString(variant.ParentID),
		Name:    apiclientgen.NewOptString(variant.Name),
		Slug:    apiclientgen.NewOptString(variant.Slug),
	}, apiclientgen.CreateHarnessConfigParams{ProjectId: d.projectID})
	if err != nil {
		return tui.Harness{}, err
	}
	cfg, err := expectResponse[apimodel.HarnessConfig](res)
	if err != nil {
		return tui.Harness{}, err
	}
	return toTUIHarness(*cfg, "", nil), nil
}

// toTUIHarness is cfg as the console lists it; signedIn are the providers
// it is signed in to.
func toTUIHarness(cfg apimodel.HarnessConfig, defaultID string, signedIn []string) tui.Harness {
	harness := tui.Harness{
		Parent:   cfg.Extends.Or(""),
		ID:       cfg.ID,
		Name:     terminalSafe(strings.TrimSpace(cfg.Name)),
		Slug:     strings.TrimSpace(cfg.Slug),
		Default:  cfg.ID == defaultID,
		BuiltIn:  cfg.BuiltIn,
		Bundle:   terminalSafe(cfg.Bundle.Or("")),
		Digest:   cfg.BundleDigest.Or(""),
		Run:      cfg.RunCommand,
		Relaunch: cfg.RelaunchCommand.Or(nil),
		Updated:  cfg.UpdatedAt,

		EnvOverrides: len(cfg.EnvOverrides.Or(nil)),
	}
	for _, secret := range cfg.Secrets.Or(nil) {
		harness.Secrets = append(harness.Secrets, tui.HarnessSecret{
			Name:     secret.Name,
			Required: secret.Required.Or(false),
			OneOf:    secret.OneOfGroup.Or(""),
			Declared: true,
		})
	}
	for _, p := range cfg.Providers {
		harness.Providers = append(harness.Providers, tui.HarnessProvider{
			ID:       terminalSafe(p.ID),
			EnvName:  p.EnvName,
			Account:  terminalSafe(p.SignIn.Or(apimodel.HarnessSignIn{}).Account),
			Key:      slices.Contains(p.Types, "token"),
			Manual:   p.ManualRoutes.IsSet(),
			SignedIn: slices.Contains(signedIn, p.ID),
		})
	}
	// Each path once, as a discobox is given it: a person's files lead, then
	// the bundle's.
	for _, file := range harnessEffectiveFiles(&cfg) {
		harness.Files = append(harness.Files, tui.HarnessFile{
			Path:       file.Path,
			Content:    file.Content,
			Source:     file.Source,
			Shadows:    file.Shadows,
			CreateOnly: file.CreateOnly.Or(false),
		})
	}
	return harness
}

// HarnessSecrets is what actually answers each environment variable the harness
// needs: the image's declarations resolved against the project's secret
// bindings, plus the bindings the image never declared, which are the ones
// somebody bound by hand.
func (d *apiDataSource) HarnessSecrets(ctx context.Context, server, harnessID string) ([]tui.HarnessSecret, error) {
	d, err := d.on(ctx, server)
	if err != nil {
		return nil, err
	}
	res, err := d.client.GetHarnessConfig(ctx, apiclientgen.GetHarnessConfigParams{ProjectId: d.projectID, HarnessConfigId: harnessID})
	if err != nil {
		return nil, err
	}
	cfg, err := expectResponse[apimodel.HarnessConfig](res)
	if err != nil {
		return nil, err
	}
	bindings, secretsByID, err := d.app.harnessSecretAssignments(ctx, d.client, d.projectID, harnessID)
	if err != nil {
		return nil, err
	}
	return harnessSecrets(*cfg, bindings, secretsByID), nil
}

func harnessSecrets(cfg apimodel.HarnessConfig, bindings []apimodel.SecretBinding, secretsByID map[string]apimodel.Secret) []tui.HarnessSecret {
	boundByEnv := make(map[string]string, len(bindings))
	for _, binding := range bindings {
		if env := binding.EnvVar.Or(""); env != "" {
			boundByEnv[env] = binding.SecretId
		}
	}

	out := make([]tui.HarnessSecret, 0, len(bindings))
	declared := map[string]bool{}
	for _, secret := range cfg.Secrets.Or(nil) {
		declared[secret.Name] = true
		out = append(out, resolveHarnessSecret(tui.HarnessSecret{
			Name:     secret.Name,
			Required: secret.Required.Or(false),
			OneOf:    secret.OneOfGroup.Or(""),
			Declared: true,
		}, boundByEnv[secret.Name], secretsByID))
	}
	// A binding for a variable the image never declared still answers one, so
	// it is listed too rather than silently dropped.
	for _, binding := range bindings {
		env := binding.EnvVar.Or("")
		if env == "" || declared[env] {
			continue
		}
		out = append(out, resolveHarnessSecret(tui.HarnessSecret{Name: terminalSafe(env)}, binding.SecretId, secretsByID))
	}
	return out
}

func resolveHarnessSecret(out tui.HarnessSecret, secretID string, secretsByID map[string]apimodel.Secret) tui.HarnessSecret {
	if secretID == "" {
		return out
	}
	out.SecretID = secretID
	// The secret itself is only describable when the project can see it, which
	// is the usual case but not the guaranteed one.
	if secret, ok := secretsByID[secretID]; ok {
		out.SecretType = string(secret.Type)
		out.SecretName = terminalSafe(strings.TrimSpace(secret.Name))
		out.Anonymous = secret.Anonymous.Or(false)
	}
	return out
}

// DoHarness runs one of the harness verbs against the API.
func (d *apiDataSource) DoHarness(ctx context.Context, server string, verb tui.HarnessVerb, harnessID string) error {
	d, err := d.on(ctx, server)
	if err != nil {
		return err
	}
	switch verb {
	case tui.HarnessSetDefault:
		return d.app.setDefaultHarnessConfig(ctx, d.client, d.projectID, harnessID)

	case tui.HarnessReset, tui.HarnessResetOverrides:
		res, err := d.client.ResetHarnessConfig(ctx, apiclientgen.ResetHarnessConfigParams{
			ProjectId: d.projectID, HarnessConfigId: harnessID,
			IncludeOverrides: apiclientgen.NewOptBool(verb == tui.HarnessResetOverrides),
		})
		if err != nil {
			return err
		}
		_, err = expectResponse[apimodel.HarnessConfig](res)
		return err

	default:
		return fmt.Errorf("unknown harness action %q", verb)
	}
}

// EditHarnessFile opens one of the harness's files in the user's editor and
// saves what it wrote back. The config is re-read first, so the editor opens on
// what the file is now rather than on what the listing said it was.
func (d *apiDataSource) EditHarnessFile(ctx context.Context, server, harnessID, path string, create bool, stdin io.Reader, stdout, stderr io.Writer) (bool, error) {
	d, err := d.on(ctx, server)
	if err != nil {
		return false, err
	}
	res, err := d.client.GetHarnessConfig(ctx, apiclientgen.GetHarnessConfigParams{ProjectId: d.projectID, HarnessConfigId: harnessID})
	if err != nil {
		return false, err
	}
	cfg, err := expectResponse[apimodel.HarnessConfig](res)
	if err != nil {
		return false, err
	}
	return d.app.editHarnessFile(ctx, d.client, d.projectID, cfg, path, create, stdin, stdout, stderr)
}

// EditHarnessEnv opens the environment variables a person set on the harness
// in the user's editor and saves what it wrote back, as `admin harness update
// --env` and `--remove-env` would.
func (d *apiDataSource) EditHarnessEnv(ctx context.Context, server, harnessID string, stdin io.Reader, stdout, stderr io.Writer) (bool, error) {
	d, err := d.on(ctx, server)
	if err != nil {
		return false, err
	}
	cfg, err := getHarnessConfig(ctx, d.client, d.projectID, harnessID)
	if err != nil {
		return false, err
	}
	return editHarnessEnv(ctx, d.client, d.projectID, cfg, stdin, stdout, stderr)
}

// LaunchHarness is the harness req lands on, and whether its discobox would
// have the login the harness needs.
func (d *apiDataSource) LaunchHarness(ctx context.Context, req tui.RunRequest) (tui.Harness, error) {
	d, err := d.on(ctx, req.Server)
	if err != nil {
		return tui.Harness{}, err
	}
	bindings, err := sandboxcreate.ParseBindings(req.Bind, req.Delegate)
	if err != nil {
		return tui.Harness{}, err
	}
	variables, err := sandboxcreate.LaunchVariables(ctx, d.client, d.projectID, req.Env, req.Secret, bindings)
	if err != nil {
		return tui.Harness{}, err
	}
	cfg, state, err := d.app.launchSignIn(ctx, d.client, d.projectID, strings.TrimSpace(req.Harness), variables)
	if err != nil {
		return tui.Harness{}, err
	}
	var harness tui.Harness
	if cfg != nil {
		harness = toTUIHarness(*cfg, "", nil)
	}
	harness.SignIn = state
	return harness, nil
}

// SignInHarness runs `admin harness login` for one provider, on the terminal
// the window handed over.
func (d *apiDataSource) SignInHarness(ctx context.Context, server, harnessID, provider string, key bool, stdin io.Reader, _, stderr io.Writer) error {
	d, err := d.on(ctx, server)
	if err != nil {
		return err
	}
	cfg, err := getHarnessConfig(ctx, d.client, d.projectID, harnessID)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(cfg.Providers, func(p apimodel.HarnessProvider) bool { return p.ID == provider })
	if i < 0 {
		return fmt.Errorf("%s no longer declares %s", harnessDisplayName(*cfg), provider)
	}
	_, err = signInHarnessProvider(ctx, d.client, d.projectID, cfg, cfg.Providers[i], key, false, stdin, stderr)
	return err
}

// SignOutHarness runs `admin harness logout`.
func (d *apiDataSource) SignOutHarness(ctx context.Context, server, harnessID, provider string) error {
	d, err := d.on(ctx, server)
	if err != nil {
		return err
	}
	_, err = signOutHarnessProvider(ctx, d.client, d.projectID, harnessID, provider)
	return err
}
