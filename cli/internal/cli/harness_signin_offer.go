package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
)

// harnessSignInStates is whether each of the project's harnesses has the
// login it needs, by harness config ID. harness names one of them, as
// --harness does, and variables those a create is about to set itself.
func harnessSignInStates(ctx context.Context, client *apiclientgen.Client, projectID, harness string, variables []string) (map[string]sandboxcreate.SignInState, error) {
	params := apiclientgen.ListHarnessSignInStatesParams{ProjectId: projectID, Variable: variables}
	if harness != "" {
		params.Harness = apiclientgen.NewOptString(harness)
	}
	res, err := client.ListHarnessSignInStates(ctx, params)
	if err != nil {
		return nil, err
	}
	body, err := expectResponse[apimodel.ListHarnessSignInStatesBody](res)
	if err != nil {
		return nil, err
	}
	states := make(map[string]sandboxcreate.SignInState, len(body.States))
	for _, s := range body.States {
		state := sandboxcreate.SignInState{
			State: sandboxcreate.SignInStatus(s.State), ClientSignIn: s.ClientSignIn, MaySignIn: s.MaySignIn, Warning: s.Warning.Or(""),
		}
		for _, need := range s.Unmet {
			// They are the bundle's own words, drawn on a terminal by both clients.
			variables := make([]string, 0, len(need.Variables))
			for _, name := range need.Variables {
				variables = append(variables, terminalSafe(name))
			}
			state.Unmet = append(state.Unmet, variables)
		}
		states[s.HarnessConfigId] = state
	}
	return states, nil
}

// launchSignIn is the harness a create lands on and whether it has the login
// it needs: harness as --harness names it, or the project's default. A
// harness that is not signed out comes back as its state alone.
func (a *App) launchSignIn(ctx context.Context, client *apiclientgen.Client, projectID, harness string, variables []string) (*apimodel.HarnessConfig, sandboxcreate.SignInState, error) {
	if harness == "" {
		var err error
		if harness, err = a.defaultHarnessConfigID(ctx, client, projectID); err != nil || harness == "" {
			return nil, sandboxcreate.SignInState{}, err
		}
	}
	states, err := harnessSignInStates(ctx, client, projectID, harness, variables)
	if err != nil {
		return nil, sandboxcreate.SignInState{}, err
	}
	for id, state := range states {
		if !state.SignedOut() {
			return nil, state, nil
		}
		cfg, err := getHarnessConfig(ctx, client, projectID, id)
		return cfg, state, err
	}
	return nil, sandboxcreate.SignInState{}, nil
}

// offerSignIn asks about a sign-in before a create on a harness that is
// signed out (ADR 26-12-22-640 §4), and returns once the create may go on. It
// answers with the warning the person has already been told of, which the
// create need not repeat, and with errPickCanceled when nothing is to be
// created. A server that does not say whether the harness is signed in is one
// with nothing to offer.
func (a *App) offerSignIn(cmd *cobra.Command, client *apiclientgen.Client, projectID string, status *statusLine, opts sandboxcreate.PromptOptions) (string, error) {
	ctx := cmd.Context()
	variables, err := sandboxcreate.LaunchVariables(ctx, client, projectID, opts.Env, opts.Secret, opts.Bindings)
	if err != nil {
		return "", err
	}
	defer status.suspend()()
	for {
		cfg, state, err := a.launchSignIn(ctx, client, projectID, opts.Harness, variables)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err != nil || !state.SignedOut() {
			return "", nil
		}
		question := sandboxcreate.AskToSignIn(terminalSafe(harnessDisplayName(*cfg)), cfg.Slug, state)
		items := make([]pickerItem, 0, len(question.Choices))
		for _, choice := range question.Choices {
			items = append(items, pickerItem{id: string(choice.Answer), title: choice.Label, detail: choice.Detail})
		}
		answer, err := pickOne(cmd, question.Title+"\n"+ansi.Wordwrap(question.Body, 76, ""), items, pickerOptions{hideIDs: true})
		if err != nil {
			return "", err
		}
		switch sandboxcreate.SignInAnswer(answer) {
		case sandboxcreate.AnswerLaunch:
			return state.Warning, nil
		case sandboxcreate.AnswerSignIn:
			// A sign-in that ends short asks again, with why on the terminal.
			if err := a.signInToLaunch(cmd, client, projectID, cfg, state); err != nil {
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				if !errors.Is(err, errPickCanceled) {
					fmt.Fprintf(cmd.ErrOrStderr(), "not signed in: %v\n", err)
				}
			}
		default:
			return "", errPickCanceled
		}
	}
}

// signInToLaunch is `admin harness login` for a provider that meets a need the
// launch has. There is no --key to give here, so a provider that takes a login
// or an API key is two choices, as it is in the console. One choice is not
// asked about.
func (a *App) signInToLaunch(cmd *cobra.Command, client *apiclientgen.Client, projectID string, cfg *apimodel.HarnessConfig, state sandboxcreate.SignInState) error {
	type way struct {
		provider apimodel.HarnessProvider
		key      bool
	}
	var ways []way
	var items []pickerItem
	add := func(w way, how, detail string) {
		items = append(items, pickerItem{id: w.provider.ID + " " + how, title: w.provider.ID, detail: detail})
		ways = append(ways, w)
	}
	for _, p := range signInProviders(cfg) {
		if !state.Needs(p.EnvName) {
			continue
		}
		if s, ok := p.SignIn.Get(); ok {
			add(way{provider: p}, "login", "Sign in with "+s.Account)
		}
		if slices.Contains(p.Types, "token") {
			add(way{provider: p, key: true}, "key", "API key")
		}
	}
	id, err := pickOne(cmd, "Sign in to which provider?", items, pickerOptions{
		empty:   fmt.Sprintf("harness %s declares no provider to sign in to", harnessDisplayName(*cfg)),
		hideIDs: true,
	})
	if err != nil {
		return err
	}
	picked := ways[slices.IndexFunc(items, func(item pickerItem) bool { return item.id == id })]
	_, err = signInHarnessProvider(cmd.Context(), client, projectID, cfg, picked.provider, picked.key, false, cmd.InOrStdin(), cmd.ErrOrStderr())
	return err
}
