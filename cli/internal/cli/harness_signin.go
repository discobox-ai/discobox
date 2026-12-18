package cli

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/signin"
	"github.com/discobox-ai/discobox/cli/internal/tui"
	"github.com/discobox-ai/discobox/harness"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// A sign-in from here (ADR 26-12-15-359 §2): the login runs in this process
// as the harness's bundle declares it, and the server stores what it returns,
// bound to the harness config.

func (a *App) newHarnessLoginCommand() *cobra.Command {
	var useKey, keyStdin bool
	cmd := &cobra.Command{
		Use:   "login HARNESS [PROVIDER]",
		Short: "Sign in to one of a harness's providers from here",
		Long: `Sign in to one of a harness's providers from here, with an API key or the
provider's own login, and give that login to every discobox on the harness.

The login is stored as a secret of the project and bound to the harness config
at the provider's variable. In a discobox it wins over any other login of the
provider: one saved from a discobox, one made inside it, and a secret bound to
the discobox or the project at that variable. A discobox that has the harness
attached gets it too, unless its own harness, or one attached before this
one, binds a variable of the provider's alternatives or a numbered form of
one: then that binding applies. A running discobox uses it from its next
harness launch.

Before anything is opened or sent, the account and every host the login
reaches are shown for you to confirm. A provider that only takes an API key
asks for one; --key asks for one from a provider that also has a login, and
--key-stdin reads it from standard input. A provider with no fixed destination
is not signed in to here: bind a secret of yours to it with
'discobox admin secret bind SECRET --harness HARNESS --as VARIABLE'.

Signing in replaces the harness config's binding at that variable and signs
out any other sign-in it is an alternative to. 'discobox admin harness logout'
signs out.`,
		Args:              cobra.RangeArgs(1, 2),
		ValidArgsFunction: a.completeHarnessConfigs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if keyStdin {
				useKey = true
			}
			projectID, harnessID, client, err := a.harnessRequest(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			cfg, err := getHarnessConfig(cmd.Context(), client, projectID, harnessID)
			if err != nil {
				return err
			}
			provider, err := a.pickSignInProvider(cmd, client, projectID, cfg, args[1:], useKey)
			if err != nil {
				return err
			}
			signedIn, err := signInHarnessProvider(cmd.Context(), client, projectID, cfg, provider, useKey, keyStdin, cmd.InOrStdin(), cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			if a.output == "json" {
				return a.writeHarness(cmd, signedIn)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Signed in to %s on %s. Each discobox on it uses this login from its next harness launch.\n",
				terminalSafe(provider.ID), terminalSafe(harnessDisplayName(*signedIn)))
			return err
		},
	}
	cmd.Flags().BoolVar(&useKey, "key", false, "Sign in with an API key, for a provider that also has a login")
	cmd.Flags().BoolVar(&keyStdin, "key-stdin", false, "Read the API key from standard input")
	return cmd
}

func (a *App) newHarnessLogoutCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "logout HARNESS PROVIDER",
		Short: "Sign out of a harness's provider",
		Long: `Sign out of a harness's provider: remove the login 'discobox admin harness login'
stored, its binding, and the entries of the harness's saved credential files
for its variable. Each discobox on the harness takes the login out of its CLI
at its next harness launch.

The binding the sign-in replaced, and any sign-in it signed out, are not
restored; a secret bound to a discobox or the project at that variable applies
again.`,
		Args:              cobra.ExactArgs(2),
		ValidArgsFunction: a.completeHarnessConfigs,
		RunE: func(cmd *cobra.Command, args []string) error {
			projectID, harnessID, client, err := a.harnessRequest(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			cfg, err := signOutHarnessProvider(cmd.Context(), client, projectID, harnessID, args[1])
			if err != nil {
				return err
			}
			if a.output == "json" {
				return a.writeHarness(cmd, cfg)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Signed out of %s on %s.\n", terminalSafe(args[1]), terminalSafe(harnessDisplayName(*cfg)))
			return err
		},
	}
}

// signInHarnessProvider signs the harness config in to provider: with an API
// key when useKey is set or the provider has no login of its own, otherwise
// with the login its bundle declares. It asks on in and out, a terminal
// unless the key comes from in.
func signInHarnessProvider(ctx context.Context, client *apiclientgen.Client, projectID string, cfg *apimodel.HarnessConfig, provider apimodel.HarnessProvider,
	useKey, keyFromIn bool, in io.Reader, out io.Writer,
) (*apimodel.HarnessConfig, error) {
	if provider.ManualRoutes.IsSet() {
		return nil, manualRoutesError(cfg, provider)
	}
	body := apimodel.HarnessSignInBody{Revision: cfg.Revision.Or(0), Provider: provider.ID}
	declared, hasSignIn := provider.SignIn.Get()
	takesKey := slices.Contains(provider.Types, "token")
	switch {
	case !takesKey && !hasSignIn:
		return nil, fmt.Errorf("%s takes no API key and declares no login to sign in with from here", provider.ID)
	case (useKey || keyFromIn) && !takesKey:
		return nil, fmt.Errorf("%s takes no API key; sign in without --key", provider.ID)
	case useKey || keyFromIn || !hasSignIn:
		key, err := readSignInKey(in, out, provider.ID, keyFromIn)
		if err != nil {
			return nil, err
		}
		body.Key = apiclientgen.NewOptString(key)
	default:
		ui, err := newSignInUI(in, out)
		if err != nil {
			return nil, err
		}
		tokens, err := runSignIn(ctx, declared, ui)
		if err != nil {
			return nil, err
		}
		body.OAuth = apiclientgen.NewOptHarnessSignInTokens(tokens)
	}
	res, err := client.SignInHarnessConfig(ctx, &body, apiclientgen.SignInHarnessConfigParams{ProjectId: projectID, HarnessConfigId: cfg.ID})
	if err != nil {
		return nil, err
	}
	return expectResponse[apimodel.HarnessConfig](res)
}

// signOutHarnessProvider signs the harness config out of provider.
func signOutHarnessProvider(ctx context.Context, client *apiclientgen.Client, projectID, harnessID, provider string) (*apimodel.HarnessConfig, error) {
	res, err := client.SignOutHarnessConfig(ctx, apiclientgen.SignOutHarnessConfigParams{ProjectId: projectID, HarnessConfigId: harnessID, Provider: provider})
	if err != nil {
		return nil, err
	}
	return expectResponse[apimodel.HarnessConfig](res)
}

func manualRoutesError(cfg *apimodel.HarnessConfig, provider apimodel.HarnessProvider) error {
	return fmt.Errorf("%s has no fixed destination, so it is not signed in to from here: bind a secret of yours to it with 'discobox admin secret bind SECRET --harness %s --as %s'",
		provider.ID, cmp.Or(cfg.Slug, cfg.ID), provider.EnvName)
}

func getHarnessConfig(ctx context.Context, client *apiclientgen.Client, projectID, harnessID string) (*apimodel.HarnessConfig, error) {
	res, err := client.GetHarnessConfig(ctx, apiclientgen.GetHarnessConfigParams{ProjectId: projectID, HarnessConfigId: harnessID})
	if err != nil {
		return nil, err
	}
	return expectResponse[apimodel.HarnessConfig](res)
}

// signInProviders are the providers a person can sign in to from here: every
// one with a fixed destination.
func signInProviders(cfg *apimodel.HarnessConfig) []apimodel.HarnessProvider {
	return slices.DeleteFunc(slices.Clone(cfg.Providers), func(p apimodel.HarnessProvider) bool {
		return p.ManualRoutes.IsSet() || (!p.SignIn.IsSet() && !slices.Contains(p.Types, "token"))
	})
}

// pickSignInProvider is the provider named, or the one the person picks.
func (a *App) pickSignInProvider(cmd *cobra.Command, client *apiclientgen.Client, projectID string, cfg *apimodel.HarnessConfig, named []string, useKey bool) (apimodel.HarnessProvider, error) {
	if len(named) == 1 {
		i := slices.IndexFunc(cfg.Providers, func(p apimodel.HarnessProvider) bool { return p.ID == named[0] })
		if i < 0 {
			return apimodel.HarnessProvider{}, fmt.Errorf("harness %s declares no provider %q", harnessDisplayName(*cfg), named[0])
		}
		provider := cfg.Providers[i]
		if provider.ManualRoutes.IsSet() {
			return apimodel.HarnessProvider{}, manualRoutesError(cfg, provider)
		}
		return provider, nil
	}
	providers := signInProviders(cfg)
	if useKey {
		providers = slices.DeleteFunc(providers, func(p apimodel.HarnessProvider) bool { return !slices.Contains(p.Types, "token") })
	}
	signIns, err := harnessSignIns(cmd.Context(), client, projectID)
	if err != nil {
		return apimodel.HarnessProvider{}, err
	}
	signedIn := signIns[cfg.ID]
	items := make([]pickerItem, 0, len(providers))
	for _, p := range providers {
		detail := "API key"
		if s, ok := p.SignIn.Get(); ok {
			detail = "Sign in with " + s.Account
			if slices.Contains(p.Types, "token") {
				detail += ", or an API key"
			}
		}
		if slices.Contains(signedIn, p.ID) {
			detail += " (signed in)"
		}
		items = append(items, pickerItem{id: p.ID, title: p.ID, detail: detail})
	}
	id, err := pickOne(cmd, "Sign in to which provider?", items, pickerOptions{
		confirmSingle: true,
		empty:         fmt.Sprintf("harness %s declares no provider to sign in to", harnessDisplayName(*cfg)),
		ambiguous:     "name the provider to sign in to",
		kind:          "harness-sign-in",
	})
	if err != nil {
		return apimodel.HarnessProvider{}, err
	}
	return providers[slices.IndexFunc(providers, func(p apimodel.HarnessProvider) bool { return p.ID == id })], nil
}

// harnessSignIns are the providers each of the project's harness configs is
// signed in to, by config.
func harnessSignIns(ctx context.Context, client *apiclientgen.Client, projectID string) (map[string][]string, error) {
	res, err := client.ListSecrets(ctx, apiclientgen.ListSecretsParams{ProjectId: projectID})
	if err != nil {
		return nil, err
	}
	secrets, err := expectResponse[apimodel.ListSecretsBody](res)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, s := range secrets.Secrets {
		if config, ok := s.SignInHarnessConfigId.Get(); ok {
			out[config] = append(out[config], s.SignInProvider.Or(""))
		}
	}
	return out, nil
}

// readSignInKey reads an API key: all of in when fromIn, otherwise a line
// typed unechoed at the terminal in is.
func readSignInKey(in io.Reader, out io.Writer, provider string, fromIn bool) (string, error) {
	if !fromIn {
		file, ok := in.(*os.File)
		if !ok || !term.IsTerminal(int(file.Fd())) {
			return "", errors.New("an API key is read from a terminal; pass --key-stdin to read it from standard input")
		}
		fmt.Fprintf(out, "API key for %s: ", terminalSafe(provider))
		raw, err := term.ReadPassword(int(file.Fd()))
		fmt.Fprintln(out)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(raw)), nonEmptyKey(string(raw))
	}
	raw, err := io.ReadAll(io.LimitReader(in, 65537))
	if err != nil {
		return "", err
	}
	if len(raw) > 65536 {
		return "", errors.New("the API key is longer than 65536 bytes")
	}
	return strings.TrimSpace(string(raw)), nonEmptyKey(string(raw))
}

func nonEmptyKey(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return errors.New("no API key given")
	}
	return nil
}

// runSignIn runs the provider's declared login and makes the server's body
// of what it returned.
func runSignIn(ctx context.Context, declared apimodel.HarnessSignIn, ui signin.UI) (apimodel.HarnessSignInTokens, error) {
	s, err := declaredSignIn(declared)
	if err != nil {
		return apimodel.HarnessSignInTokens{}, err
	}
	result, err := signin.Run(ctx, s, ui, signin.Options{})
	if err != nil {
		// A provider's answer is outside text, and the CLI and the console
		// both print this error raw.
		return apimodel.HarnessSignInTokens{}, errors.New(terminalSafe(err.Error()))
	}
	tokens := apimodel.HarnessSignInTokens{AccessToken: result.AccessToken, Scopes: result.Scopes}
	if result.RefreshToken != "" {
		tokens.RefreshToken = apiclientgen.NewOptString(result.RefreshToken)
	}
	if !result.ExpiresAt.IsZero() {
		tokens.ExpiresAt = apiclientgen.NewOptDateTime(result.ExpiresAt)
	}
	if len(result.Claims) > 0 {
		tokens.Claims = apiclientgen.NewOptHarnessSignInTokensClaims(result.Claims)
	}
	return tokens, nil
}

// declaredSignIn is the declaration as the API carries it, in the bundle's
// own form the sign-in flows read.
func declaredSignIn(declared apimodel.HarnessSignIn) (harness.SignIn, error) {
	var s harness.SignIn
	raw, err := declared.MarshalJSON()
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(raw, &s)
}

// signInUI asks on the terminal: questions and pages on stderr, answers
// from stdin.
type signInUI struct {
	in  *bufio.Reader
	out io.Writer
}

func newSignInUI(in io.Reader, out io.Writer) (*signInUI, error) {
	if !isTerminalStream(in) || !isTerminalStream(out) {
		return nil, errors.New("signing in asks you to confirm where it goes and to open a page, so it runs in a terminal; an API key can be given with --key-stdin")
	}
	return &signInUI{in: bufio.NewReader(in), out: out}, nil
}

func (u *signInUI) Confirm(ctx context.Context, question string) (bool, error) {
	answer, err := u.Ask(ctx, terminalSafe(question)+" [y/N] ")
	if err != nil {
		return false, err
	}
	answer = strings.ToLower(strings.TrimSpace(answer))
	return answer == "y" || answer == "yes", nil
}

func (u *signInUI) Show(text string) { fmt.Fprintf(u.out, "\n%s\n\n", terminalSafeMultiline(text)) }

func (u *signInUI) Ask(ctx context.Context, prompt string) (string, error) {
	fmt.Fprint(u.out, prompt)
	type line struct {
		text string
		err  error
	}
	read := make(chan line, 1)
	go func() {
		text, err := u.in.ReadString('\n')
		read <- line{text, err}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case l := <-read:
		if l.err != nil && l.text == "" {
			return "", l.err
		}
		return strings.TrimSpace(l.text), nil
	}
}

func (u *signInUI) Open(rawURL string) {
	// Best effort: the page is on the screen to open by hand.
	_ = tui.OpenURL(context.Background(), rawURL)
}
