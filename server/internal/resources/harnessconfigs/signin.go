package harnessconfigs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
	"github.com/discobox-ai/x/id"
)

// A sign-in is a login a person made from a client for one of a config's
// providers (ADR 26-12-15-359 §2): a project secret marked with the config
// and provider, bound to the config at the provider's variable. Only
// SignInHarnessConfig and SignOutHarnessConfig write one; reset and delete
// sign out, a project copy leaves it out, and a re-snapshot only narrows its
// routes.

// Servers is the cluster membership a sign-in asks before it is stored.
type Servers interface {
	MembersBelow(ctx context.Context, level int) ([]string, error)
}

// SignInHarnessConfig stores a login a person made from a client for one of the config's
// providers, under the config revision they read, and binds it to the config
// at the provider's variable. The token URL, client, encoding and routes come
// from the config's snapshot of the provider's declaration, never from the
// request, so a later bundle refresh cannot change where its refresh token is
// sent. A sign-in already standing for the provider is replaced in place,
// keeping its sentinel; any other sign-in of its variable's oneOfGroup is
// signed out.
func (s *Service) SignInHarnessConfig(ctx context.Context, projectID, configID string, input services.HarnessSignInBody) (*model.HarnessConfig, error) {
	config, err := s.signIn(ctx, projectID, configID, input)
	logSignIn(ctx, "sign in to a harness config's provider", projectID, configID, input.Provider, err)
	return config, err
}

// SignOutHarnessConfig removes the config's sign-in for provider: its secret, with every
// binding of it, and from the config's saved credential documents each entry
// that references its variable, so a new box never installs an entry for a
// variable nothing binds. The binding the sign-in replaced, and a sign-in it signed out,
// stay gone.
func (s *Service) SignOutHarnessConfig(ctx context.Context, projectID, configID, provider string) (*model.HarnessConfig, error) {
	config, err := s.signOut(ctx, projectID, configID, provider)
	logSignIn(ctx, "sign out of a harness config's provider", projectID, configID, provider, err)
	return config, err
}

// logSignIn records who signed in or out of what, and why it was refused. It
// never logs the request: only the IDs and the refusal's own message, which
// names no credential.
func logSignIn(ctx context.Context, msg, projectID, configID, provider string, err error) {
	attrs := []any{"actor", auth.ActorFromContext(ctx), "project", projectID, "harnessConfig", configID, "provider", provider}
	if err == nil {
		slog.InfoContext(ctx, msg, attrs...)
		return
	}
	var status interface{ StatusCode() int }
	if errors.As(err, &status) {
		attrs = append(attrs, "status", status.StatusCode(), "reason", err.Error())
	} else {
		attrs = append(attrs, "reason", "internal error")
	}
	slog.WarnContext(ctx, msg+" refused", attrs...)
}

// refuseIndirectCaller allows only a person this server signed in itself:
// the operator, or someone a people issuer named. A discobox, a pool, a
// workload and a person another service vouched for are refused, as a reveal
// is (ADR 26-11-19-219 §2).
func refuseIndirectCaller(ctx context.Context) error {
	principal, _ := auth.PrincipalFromContext(ctx)
	if !principal.Person() || principal.Asserted() {
		return apperrors.NewStatusError(http.StatusForbidden, "only a person signed in to this server directly signs in to a harness")
	}
	return nil
}

// maySignIn is whether the caller may sign a harness config in: what the
// sign-in route's role and refuseIndirectCaller ask of them together.
func maySignIn(ctx context.Context) bool {
	principal, _ := auth.PrincipalFromContext(ctx)
	return refuseIndirectCaller(ctx) == nil && !principal.Lacks(model.ProjectRoleAdmin)
}

// ListHarnessSignInStates answers, for each of the project's harness configs
// or the one query names, whether a discobox the caller creates on it would
// have the login its harness needs (ADR 26-12-22-640 §3). It reads
// current rows, never a lagging replica: a client reads it again right after a
// sign-in.
func (s *Service) ListHarnessSignInStates(ctx context.Context, projectID string, query services.HarnessSignInStatesQuery) ([]services.HarnessSignIn, bool, error) {
	current := s.store.OnCurrentRead()
	if _, err := current.GetProject(ctx, projectID); err != nil {
		return nil, false, apperrors.NotFound(err, "project not found")
	}
	var configs []model.HarnessConfig
	if selector := strings.TrimSpace(query.Harness); selector != "" {
		config, err := current.GetHarnessConfigBySelector(ctx, projectID, selector)
		if err != nil {
			return nil, false, apperrors.NotFound(err, "harness config not found")
		}
		configs = append(configs, *config)
	} else {
		var err error
		if configs, err = current.ListHarnessConfigs(ctx, projectID); err != nil {
			return nil, false, err
		}
	}
	principal, _ := auth.PrincipalFromContext(ctx)
	mayHoldRaw := !principal.Lacks(model.ProjectRoleAdmin)
	now := time.Now()
	// Bindings are read only for the configs that still need one, and once for
	// all of them: the console polls this.
	states := make([]services.HarnessSignIn, 0, len(configs))
	var unmet []model.HarnessConfig
	for i := range configs {
		state := services.JudgeHarnessSignIn(&configs[i], query.Variables)
		states = append(states, state)
		if state.SignedOut() {
			unmet = append(unmet, configs[i])
		}
	}
	resolved, err := current.ResolveHarnessConfigBindings(ctx, projectID, unmet, now)
	if err != nil {
		return nil, false, err
	}
	for i := range states {
		if !states[i].SignedOut() {
			continue
		}
		delivered := append(services.DeliveredVariables(resolved[0], mayHoldRaw), query.Variables...)
		states[i], resolved = services.JudgeHarnessSignIn(&configs[i], delivered), resolved[1:]
	}
	return states, maySignIn(ctx), nil
}

func (s *Service) signIn(ctx context.Context, projectID, configID string, input services.HarnessSignInBody) (*model.HarnessConfig, error) {
	if err := refuseIndirectCaller(ctx); err != nil {
		return nil, err
	}
	if _, err := s.store.GetHarnessConfig(ctx, projectID, configID); err != nil {
		return nil, apperrors.NotFound(err, "harness config not found")
	}
	// A server from before sign-ins would let save-back replace one, or a
	// secret edit rewrite where it renews, for good; one from before a
	// sign-in won at its variable would deliver a box the binding it beats.
	older, err := s.servers.MembersBelow(ctx, model.ServerLevelSignInsWin)
	if err != nil {
		return nil, err
	}
	if len(older) > 0 {
		return nil, apperrors.NewStatusError(http.StatusConflict, "upgrade every server sharing this database first; still on an older release: "+strings.Join(older, ", "))
	}
	oauth, hasOAuth := input.OAuth.Get()
	key, hasKey := input.Key.Get()
	if hasOAuth == hasKey {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "a sign-in carries either a key or the tokens an OAuth login returned")
	}
	err = s.store.Transaction(ctx, func(tx *store.Store, db *gorm.DB) error {
		cfg, err := lockHarnessConfig(ctx, tx, projectID, configID)
		if err != nil {
			return err
		}
		if cfg.Revision != input.Revision {
			return apperrors.NewStatusError(http.StatusConflict, "harness configuration changed; reload it, and sign in again, before saving")
		}
		provider, ok := configProvider(cfg, input.Provider)
		if !ok {
			return apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf("harness config %s declares no provider %q", cfg.Slug, input.Provider))
		}
		if provider.ManualRoutes != "" {
			return apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf("provider %q has no fixed destination: create a secret with the routes it may go to, and bind it to the harness config", provider.ID))
		}
		value, kind, claims, err := signInValue(provider, key, hasKey, oauth)
		if err != nil {
			return err
		}
		if err := refuseSentinels(db, projectID, value.Token, value.RefreshToken); err != nil {
			return err
		}
		//nolint:gosec // Credential bytes go directly to the sealing store, never to clients or logs.
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		routes := make([]model.SecretRoute, 0, len(provider.CredentialRoutes(kind)))
		for _, route := range provider.CredentialRoutes(kind) {
			routes = append(routes, model.SecretRoute(route))
		}
		bindings, err := tx.ListTargetUseBindings(ctx, projectID, model.SecretBindingTargetHarnessConfig, cfg.ID)
		if err != nil {
			return err
		}
		signIns, err := tx.ListSignIns(ctx, projectID, cfg.ID)
		if err != nil {
			return err
		}
		// Where the value renews is the bundle's to say, so whose address it
		// is is whoever named the bundle, not whoever signed in (ADR
		// 26-12-14-049 §5).
		ctx := model.AsServerWork(ctx)
		if cfg.PersonSet {
			ctx = model.WithPersonWrite(ctx)
		}
		var secret *model.Secret
		for i := range signIns {
			other := &signIns[i]
			envs := signInVariables(cfg, bindings, other)
			if other.SignInProvider == provider.ID {
				// Locked, as its routes are replaced and judge what they strand.
				if secret, err = tx.LockSecret(ctx, projectID, other.ID); err != nil {
					return err
				}
				// Bound again at the provider's variable alone: a binding a
				// bundle's rename left at the old one is removed.
				if err := s.unbindSignInElsewhereTx(ctx, tx, db, cfg, secret, envs, provider.EnvName); err != nil {
					return err
				}
				continue
			}
			if slices.ContainsFunc(envs, func(env string) bool { return cfg.SignInCovers(provider.EnvName, env) }) {
				if err := s.signOutTx(ctx, tx, db, cfg, other); err != nil {
					return err
				}
			}
		}
		if secret == nil {
			newID, err := id.New(id.PrefixSecret)
			if err != nil {
				return err
			}
			scoped := *s
			scoped.store = tx
			name, err := scoped.freeSecretName(ctx, cfg, provider.EnvName)
			if err != nil {
				return err
			}
			secret = &model.Secret{
				ID: newID, ProjectID: projectID, Name: name,
				SignInHarnessConfigID: cfg.ID, SignInProvider: provider.ID,
				Type: kind, EncryptedValue: raw, Claims: claims,
			}
			if _, err := secret.ReplaceRoutes(routes); err != nil {
				return apperrors.NewStatusError(http.StatusBadRequest, "the provider's routes are invalid")
			}
			if err := tx.CreateSecret(ctx, secret); err != nil {
				return err
			}
		} else {
			if err := s.replaceSignInTx(ctx, tx, db, secret, kind, raw, claims, routes); err != nil {
				return err
			}
		}
		if err := s.bindHarnessSecret(ctx, tx, db, cfg, provider.EnvName, secret); err != nil {
			return err
		}
		// Claimed, so a replay of the same request against the same
		// revision conflicts rather than storing a spent refresh token again.
		return tx.UpdateHarnessConfig(ctx, cfg)
	})
	if err != nil {
		if errors.Is(err, store.ErrGenerationConflict) {
			return nil, apperrors.NewStatusError(http.StatusConflict, "harness configuration changed; reload it, and sign in again, before saving")
		}
		return nil, err
	}
	return s.store.GetHarnessConfig(ctx, projectID, configID)
}

// replaceSignInTx writes a new login over the sign-in standing for the same
// provider, keeping its secret, binding and every holder's sentinel. Its
// routes become the declaration's as it is now, with no constraint a
// refresh added under an older one, and every holder is marked: its pool is
// sent the value's new generation and drops the value it holds.
func (s *Service) replaceSignInTx(ctx context.Context, tx *store.Store, db *gorm.DB, secret *model.Secret, kind string, raw []byte, claims map[string]string, routes []model.SecretRoute) error {
	prior := *secret
	secret.Type = kind
	secret.EncryptedValue = raw
	secret.Claims = claims
	if _, replaced, err := tx.SecretValueReplaced(ctx, secret); err != nil {
		return err
	} else if replaced {
		secret.Account, secret.Plan = "", ""
	}
	secret.RouteConstraints = nil
	if _, err := secret.ReplaceRoutes(routes); err != nil {
		return apperrors.NewStatusError(http.StatusBadRequest, "the provider's routes are invalid")
	}
	if err := tx.UpdateSecret(ctx, secret); err != nil {
		return err
	}
	if err := s.removeStrandedBindingsTx(ctx, tx, db, &prior, secret, "the routes of a new "+secret.SignInProvider+" sign-in"); err != nil {
		return err
	}
	if s.sandboxes == nil {
		return nil
	}
	return s.sandboxes.MarkSecretHoldersDirtyTx(ctx, tx, db, secret.ProjectID, secret.ID)
}

func (s *Service) signOut(ctx context.Context, projectID, configID, providerID string) (*model.HarnessConfig, error) {
	if err := refuseIndirectCaller(ctx); err != nil {
		return nil, err
	}
	if _, err := s.store.GetHarnessConfig(ctx, projectID, configID); err != nil {
		return nil, apperrors.NotFound(err, "harness config not found")
	}
	err := s.store.Transaction(ctx, func(tx *store.Store, db *gorm.DB) error {
		cfg, err := lockHarnessConfig(ctx, tx, projectID, configID)
		if err != nil {
			return err
		}
		signIns, err := tx.ListSignIns(ctx, projectID, cfg.ID)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(signIns, func(s model.Secret) bool { return s.SignInProvider == providerID })
		if i < 0 {
			return apperrors.NewStatusError(http.StatusNotFound, fmt.Sprintf("harness config %s has no sign-in for provider %q", cfg.Slug, providerID))
		}
		if err := s.signOutTx(ctx, tx, db, cfg, &signIns[i]); err != nil {
			return err
		}
		return tx.UpdateHarnessConfig(ctx, cfg)
	})
	if err != nil {
		return nil, err
	}
	return s.store.GetHarnessConfig(ctx, projectID, configID)
}

// signOutTx deletes a sign-in's secret, its bindings and its sentinels,
// marking the sandboxes that held it first. It edits no file the config
// delivers: since save-back's removal the config holds no document a sign-in
// wrote (ADR 26-12-18-506 §3). Every path that ends a sign-in comes through
// here.
func (s *Service) signOutTx(ctx context.Context, tx *store.Store, db *gorm.DB, cfg *model.HarnessConfig, signIn *model.Secret) error {
	if s.sandboxes != nil {
		if err := s.sandboxes.MarkSecretHoldersDirtyTx(ctx, tx, db, cfg.ProjectID, signIn.ID); err != nil {
			return err
		}
	}
	if err := tx.DeleteSecret(ctx, cfg.ProjectID, signIn.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return nil
}

// unbindSignInElsewhereTx removes the sign-in's bindings on cfg at every
// variable of envs but keep.
func (s *Service) unbindSignInElsewhereTx(ctx context.Context, tx *store.Store, db *gorm.DB, cfg *model.HarnessConfig, signIn *model.Secret, envs []string, keep string) error {
	for _, env := range envs {
		if env == keep {
			continue
		}
		removed, err := tx.DeleteTargetUseBinding(ctx, cfg.ProjectID, model.SecretBindingTargetHarnessConfig, cfg.ID, env, store.BindingChange{Actor: auth.ActorFromContext(ctx), Cause: "sign-in:" + signIn.SignInProvider})
		if err != nil {
			return err
		}
		if s.sandboxes != nil && len(removed) > 0 {
			if err := s.sandboxes.MarkBindingHoldersDirtyTx(ctx, tx, db, cfg.ProjectID, removed); err != nil {
				return err
			}
		}
	}
	return nil
}

// lockHarnessConfig reads the config, with its bound secrets, after taking
// its row FOR UPDATE in the caller's transaction (store.LockHarnessConfig).
func lockHarnessConfig(ctx context.Context, tx *store.Store, projectID, configID string) (*model.HarnessConfig, error) {
	if err := tx.LockHarnessConfig(ctx, projectID, configID); err != nil {
		return nil, apperrors.NotFound(err, "harness config not found")
	}
	cfg, err := tx.GetHarnessConfig(ctx, projectID, configID)
	if err != nil {
		return nil, apperrors.NotFound(err, "harness config not found")
	}
	return cfg, nil
}

// configProvider is the config's provider with id, as its bundle declared it
// when last snapshotted.
func configProvider(cfg *model.HarnessConfig, providerID string) (harness.Provider, bool) {
	for _, provider := range cfg.Providers {
		if provider.ID == providerID {
			return provider, true
		}
	}
	return harness.Provider{}, false
}

// signInVariables are the variables a sign-in is judged at: each its
// bindings on the config deliver it at, never only the first, so a binding
// at a second variable is judged too. Its provider's variable counts only
// when no binding delivers it: after a bundle renames that variable, the sign-in is
// delivered at the old one until it signs in again
// (unbindSignInElsewhereTx), and the new one may hold a person's own.
func signInVariables(cfg *model.HarnessConfig, bindings []model.SecretBinding, signIn *model.Secret) []string {
	var envs []string
	for _, binding := range bindings {
		if binding.SecretID == signIn.ID && binding.EnvName != "" && !slices.Contains(envs, binding.EnvName) {
			envs = append(envs, binding.EnvName)
		}
	}
	if len(envs) > 0 {
		return envs
	}
	if provider, ok := configProvider(cfg, signIn.SignInProvider); ok {
		return []string{provider.EnvName}
	}
	return nil
}

// signInValue is the sealed value, type and claims a sign-in is stored with.
// A key is a token. An OAuth login with a refresh token is an oauth secret,
// renewed at the declaration's token URL with its client and encoding; one
// without, such as Copilot's, is a token that is not renewed. Either type
// must be one the provider declares, and each claim one its sign-in names.
func signInValue(provider harness.Provider, key string, hasKey bool, tokens services.HarnessSignInTokens) (model.SecretValue, string, map[string]string, error) {
	declares := func(kind string) error {
		if !slices.Contains(provider.Types, kind) {
			return apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf("provider %q takes no %s credential", provider.ID, kind))
		}
		return nil
	}
	if hasKey {
		if err := declares(harness.CredentialToken); err != nil {
			return model.SecretValue{}, "", nil, err
		}
		return model.SecretValue{Token: key}, harness.CredentialToken, nil, nil
	}
	if provider.SignIn == nil {
		return model.SecretValue{}, "", nil, apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf("provider %q declares no sign-in", provider.ID))
	}
	var claims map[string]string
	if set, ok := tokens.Claims.Get(); ok && len(set) > 0 {
		claims = make(map[string]string, len(set))
		for name, value := range set {
			if _, declared := provider.SignIn.Claims[name]; !declared {
				return model.SecretValue{}, "", nil, apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf("provider %q's sign-in declares no claim %q", provider.ID, name))
			}
			if harness.ClaimCarriesCredential(value, tokens.AccessToken, tokens.RefreshToken.Or("")) {
				return model.SecretValue{}, "", nil, apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf("provider %q's claim %q is longer than %d bytes or holds the login's token; a claim goes into every discobox as it is, so it never carries a credential", provider.ID, name, harness.MaxClaimBytes))
			}
			claims[name] = value
		}
	}
	refresh := tokens.RefreshToken.Or("")
	if refresh == "" {
		if err := declares(harness.CredentialToken); err != nil {
			return model.SecretValue{}, "", nil, apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf("provider %q's login returned no refresh token, and the provider takes only a login the server renews", provider.ID))
		}
		return model.SecretValue{Token: tokens.AccessToken}, harness.CredentialToken, claims, nil
	}
	if err := declares(harness.CredentialOAuth); err != nil {
		return model.SecretValue{}, "", nil, err
	}
	value := model.SecretValue{
		Token:            tokens.AccessToken,
		RefreshToken:     refresh,
		TokenURL:         provider.SignIn.TokenURL,
		ClientID:         provider.SignIn.ClientID,
		Scopes:           tokens.Scopes,
		SubscriptionType: claims[harness.ClaimSubscriptionType],
	}
	if provider.SignIn.Encoding == harness.SignInEncodingForm {
		value.TokenRequestEncoding = model.OAuthTokenRequestForm
	}
	if expires, ok := tokens.ExpiresAt.Get(); ok {
		value.AccessTokenExpiresAt = expires.UnixMilli()
	}
	return value, harness.CredentialOAuth, claims, nil
}

// refuseSentinels refuses a credential that is one of the project's
// sentinels. Sentinels are deliberately indistinguishable from real tokens by
// shape, so the exact placeholders issued anywhere in the project are
// compared.
func refuseSentinels(db *gorm.DB, projectID string, values ...string) error {
	var placeholders []model.SandboxSecret
	if err := db.Select("sentinel").Where("project_id = ?", projectID).Find(&placeholders).Error; err != nil {
		return err
	}
	for _, placeholder := range placeholders {
		if placeholder.Sentinel != "" && slices.Contains(values, placeholder.Sentinel) {
			return apperrors.NewStatusError(http.StatusBadRequest, "credential is a sentinel placeholder")
		}
	}
	return nil
}
