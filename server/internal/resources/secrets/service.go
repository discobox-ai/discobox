package secrets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/sync/singleflight"
	"gorm.io/gorm"

	apigen "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/pkg/agentcreds"
	"github.com/discobox-ai/discobox/pkg/bindingplan"
	"github.com/discobox-ai/discobox/pkg/hostscope"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/secretformat"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/cluster"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// defaultMaxBindingTTLSeconds is the limit a secret gets when its creator
// names none: an hour, which is short enough that forgetting to think about it
// is not the same as binding forever.
const defaultMaxBindingTTLSeconds = 3600

type Service struct {
	store *store.Store
	// renewing collapses concurrent resolves of the same OAuth secret onto a single upstream renewal, so a rotating refresh token is
	// spent once.
	renewing singleflight.Group
	// members extends that to the servers sharing the database: a renewal
	// runs only while this server holds the secret's renewal lease (ADR
	// 26-12-08-417 §3).
	members *cluster.Member
	// personTokens renews the OAuth secrets whose token address a person set.
	personTokens *http.Client
	// lifeMu guards stopped; work counts the renewals running detached from
	// the callers that started them, which Stop waits for. See renew.
	lifeMu  sync.Mutex
	stopped bool
	work    sync.WaitGroup
	// renewals is, per secret ID, the value generation a rejection last forced
	// a renewal of and when, which bounds how often a refused value may spend
	// a refresh token. See renewedRecently.
	// backoffs is, per secret ID, the backoff its value is under after a
	// renewal that got no verdict. See backingOff. Both maps share renewalsMu.
	renewalsMu sync.Mutex
	renewals   map[string]spentRenewal
	backoffs   map[string]renewalBackoff
	// holders marks the sentinel delivery of the discoboxes a change reaches,
	// in the transaction that makes it, so each is sent the result.
	holders SecretHolders
}

// SecretHolders marks the sentinel delivery of discoboxes for reconcile,
// inside the caller's transaction, so what a change gives or takes away
// reaches each of them (ADR 26-10-27-880 §2), and so an answer reaches the
// discobox that asked. The sandbox service is one; it
// is set after construction because it is built from this service.
type SecretHolders interface {
	// MarkSecretHoldersDirtyTx marks every discobox holding a secret, in the
	// transaction that changed its routes or removed it.
	MarkSecretHoldersDirtyTx(ctx context.Context, txStore *store.Store, txDB *gorm.DB, projectID, secretID string) error
	// MarkBindingHoldersDirtyTx marks every discobox the bindings' targets
	// cover, in the transaction that made, changed or removed them.
	MarkBindingHoldersDirtyTx(ctx context.Context, txStore *store.Store, txDB *gorm.DB, projectID string, bindings []model.SecretBinding) error
	// MarkRequestAnsweredTx marks the discobox that made a request, in the
	// transaction that answers it, so one that went down waiting on the
	// answer is started again (ADR 26-12-02-054 §4).
	MarkRequestAnsweredTx(ctx context.Context, txStore *store.Store, txDB *gorm.DB, projectID, sandboxID string) error
}

func NewService(store *store.Store, members *cluster.Member, endpoints sandbox.EndpointPolicy) *Service {
	if members == nil {
		panic("secrets: a cluster member is required")
	}
	return &Service{store: store, members: members, personTokens: newTokenHTTPClient(endpoints.Transport())}
}

// SetSecretHolders gives the service what marks a secret's holders for
// reconcile when its routes change.
func (s *Service) SetSecretHolders(holders SecretHolders) {
	s.holders = holders
}

// routesFrom reads the routes a body names (ADR 26-10-27-880 §4, ADR
// 26-10-27-939). A route secretroute.Normalize refuses is refused rather than
// dropped: a person who wrote one meant somewhere.
func routesFrom(input []apigen.SecretRouteInput) ([]model.SecretRoute, error) {
	normalized, err := model.NormalizeRoutes(services.SecretRoutesToModel(input))
	if err != nil {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, err.Error())
	}
	return normalized, nil
}

// replaceRoutes writes the routes a create or update names onto sec.
func replaceRoutes(sec *model.Secret, input []apigen.SecretRouteInput) (bool, error) {
	routes, err := routesFrom(input)
	if err != nil {
		return false, err
	}
	changed, err := sec.ReplaceRoutes(routes)
	if err != nil {
		return false, apperrors.NewStatusError(http.StatusBadRequest, err.Error())
	}
	if err := checkSecretRouteKinds(sec); err != nil {
		return false, err
	}
	return changed, nil
}

// checkSecretRouteKinds refuses routes a secret of its type can never be
// used on: an SSH key is used only where a route says ssh=auth, and an SSH
// route is no use to anything but an SSH key. Every binding is held to the
// same rule (checkSecretPlaces), so a key stored with an HTTP route would be
// one no binding could use, and nobody told so until a box asked for it.
// A route naming no host allows nothing, and fits either.
func checkSecretRouteKinds(sec *model.Secret) error {
	sshKey := sec.Type == model.SecretTypeSSHKey
	for _, route := range sec.Routes {
		if len(route.Hosts) == 0 || (route.SSH != nil) == sshKey {
			continue
		}
		if sshKey {
			return apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf(
				"an SSH key is used only on SSH routes, which end in ssh=auth (as in 'github.com ssh=auth'); %q is not one", secretroute.Format(route)))
		}
		return apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf(
			"only an SSH key is used on an SSH route; %q is one, so store an SSH key (type ssh-key) for it", secretroute.Format(route)))
	}
	return nil
}

func (s *Service) ListSecrets(ctx context.Context, projectID string) ([]model.Secret, error) {
	if _, err := s.store.GetProject(ctx, projectID); err != nil {
		return nil, apperrors.NotFound(err, "project not found")
	}
	// A discobox sees only the secrets it was delegated: the ones it may hand
	// on, and so the only ones it may name (ADR 26-10-27-880 §3).
	var options []store.SecretListOption
	if principal, ok := auth.PrincipalFromContext(ctx); ok && principal.Type == auth.PrincipalTypeSandbox {
		sandbox, err := s.store.GetSandbox(ctx, projectID, principal.SandboxID)
		if err != nil {
			return nil, apperrors.NotFound(err, "sandbox not found")
		}
		options = append(options, store.DelegatedTo(store.SandboxBindingTargets(sandbox)))
	}
	secrets, err := s.store.ListSecrets(ctx, projectID, options...)
	if err != nil {
		return nil, err
	}
	plans, err := s.store.SecretPlans(ctx, projectID)
	if err != nil {
		return nil, err
	}
	for i := range secrets {
		if plan, ok := plans[secrets[i].ID]; ok {
			describePlanUsage(&secrets[i], &plan)
		}
		s.describeOAuth(ctx, &secrets[i])
		describeStaleness(&secrets[i])
		withholdRenewalFromSandbox(ctx, &secrets[i])
		withholdAccountMetadata(ctx, &secrets[i])
	}
	return secrets, nil
}

// describePlanUsage serves the plan windows a response that spent the secret
// reported, when that response spent its current value. An observation from
// before the value was replaced describes the login it replaced, which may be
// another account's, and a pool's proxy sends its newest observation again on
// every report, so the stale row is passed over here rather than deleted. A
// renewal in place keeps the value's write time, and the windows with it.
func describePlanUsage(sec *model.Secret, plan *model.SecretPlan) {
	if plan != nil && !plan.ObservedAt.Before(sec.ValueWrittenAt()) {
		sec.PlanUsage = plan
	}
}

// describeOAuth fills in what an OAuth credential is, for a caller that may not
// see what it is: where it renews, which client it belongs to, what it may do,
// and when the access token goes stale.
//
// It reads the encrypted value to do it, because that is where the metadata was
// captured with the tokens. Nothing it copies out could be used as the
// credential — a failure to decrypt leaves the summary empty rather than
// failing the read, since a secret whose key has moved on is still a row worth
// listing.
func (s *Service) describeOAuth(ctx context.Context, secret *model.Secret) {
	if secret == nil || secret.Type != model.SecretTypeOAuth {
		return
	}
	value, err := s.store.OpenSecretValue(ctx, secret)
	if err != nil || value == nil {
		return
	}
	secret.OAuth = &model.SecretOAuth{
		TokenURL:             value.TokenURL,
		ClientID:             value.ClientID,
		Scopes:               value.Scopes,
		SubscriptionType:     value.SubscriptionType,
		AccessTokenExpiresAt: value.AccessTokenExpiresAt,
		Refreshable:          value.RefreshToken != "" && value.TokenURL != "",
	}
}

// normalizeHost is the one reading of a destination host in this package:
// lowercased and without a port, as the proxy reports the host it observed.
func normalizeHost(host string) string { return hostscope.Normalize(host) }

func (s *Service) CreateSecret(ctx context.Context, projectID string, input services.CreateSecretBody) (*model.Secret, error) {
	if _, err := s.store.GetProject(ctx, projectID); err != nil {
		return nil, apperrors.NotFound(err, "project not found")
	}
	name := strings.TrimSpace(input.Name)
	if name == "" {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "secret name is required")
	}
	if err := services.CheckName("secret", name); err != nil {
		return nil, err
	}
	secretType := string(input.Type)
	if !validSecretType(secretType) {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "invalid secret type")
	}
	input.Value = canonicalSSHKey(secretType, input.Value)
	valueBytes, err := marshalSecretValue(input.Value)
	if err != nil {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "invalid secret value")
	}
	// An explicit zero is honored, unlike every other unset field here: zero is
	// the meaningful value "no limit", and a caller who types it is saying
	// bindings of this credential may live forever.
	ttl := int64(defaultMaxBindingTTLSeconds)
	if v, ok := input.MaxBindingTTLSeconds.Get(); ok {
		if v < 0 {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, "a binding limit is a number of seconds; 0 allows bindings that never expire")
		}
		ttl = v
	}
	if err := checkOAuthValue(secretType, input.Value); err != nil {
		return nil, err
	}
	if err := checkTokenValue(secretType, input.Value); err != nil {
		return nil, err
	}
	format, formatSet, err := sentinelFormat(input.Format, input.Value.Token.Or(""))
	if err != nil {
		return nil, err
	}
	allowRaw := input.AllowRaw.Or(false)
	if err := guardAllowRaw(ctx, allowRaw); err != nil {
		return nil, err
	}
	if err := guardAccountMetadata(ctx, input.Account.IsSet() || input.Plan.IsSet()); err != nil {
		return nil, err
	}
	sec := &model.Secret{
		Account:        input.Account.Or(""),
		Plan:           input.Plan.Or(""),
		ProjectID:      projectID,
		Name:           name,
		Type:           secretType,
		Format:         format,
		FormatSet:      formatSet,
		MaxBindingTTL:  ttl,
		AllowRaw:       allowRaw,
		EncryptedValue: valueBytes,
	}
	if err := setSSHPublicKey(sec, input.Value.Token.Or("")); err != nil {
		return nil, err
	}
	sec.ValueWritten(time.Now().UTC(), nil)
	// A secret with no routes is sent nowhere (ADR 26-10-27-880 §1); `*` is how a person says anywhere.
	if routes, ok := input.Routes.Get(); ok {
		if _, err := replaceRoutes(sec, routes); err != nil {
			return nil, err
		}
	}
	if err := createLifetime(input).apply(sec, true); err != nil {
		return nil, err
	}
	if err := s.store.CreateSecret(ctx, sec); err != nil {
		return nil, secretCollision(err, sec)
	}
	// Through the service's own read, so a create and an update answer with the
	// same summary a get does rather than a bare row.
	return s.GetSecret(ctx, projectID, sec.ID)
}

func (s *Service) GetSecret(ctx context.Context, projectID, secretID string) (*model.Secret, error) {
	sec, err := s.store.GetSecret(ctx, projectID, secretID)
	if err != nil {
		return nil, apperrors.NotFound(err, "secret not found")
	}
	plan, err := s.store.SecretPlan(ctx, projectID, secretID)
	if err != nil {
		return nil, err
	}
	describePlanUsage(sec, plan)
	s.describeOAuth(ctx, sec)
	describeStaleness(sec)
	withholdRenewalFromSandbox(ctx, sec)
	withholdAccountMetadata(ctx, sec)
	return sec, nil
}

// lockSecret locks a secret that a transaction is about to write, with the
// harness configs and discoboxes the write affects (store.LockSecrets), and
// reads it. It is the first thing the transaction does, and
// store.RestartingTransaction opens it.
func lockSecret(ctx context.Context, txStore *store.Store, projectID, secretID string) (*model.Secret, error) {
	found, err := txStore.GetSecret(ctx, projectID, secretID)
	if err != nil {
		return nil, apperrors.NotFound(err, "secret not found")
	}
	if err := txStore.LockSecrets(ctx, projectID, store.SecretLocks{SecretIDs: []string{found.ID}}); err != nil {
		return nil, err
	}
	sec, err := txStore.GetSecret(ctx, projectID, found.ID)
	if err != nil {
		return nil, apperrors.NotFound(err, "secret not found")
	}
	return sec, nil
}

func (s *Service) UpdateSecret(ctx context.Context, projectID, secretID string, input services.UpdateSecretBody) (*model.Secret, error) {
	// Read locked, in the write's transaction: the routes it replaces decide
	// whether the edit strands a binding, and a harness writer's constraint
	// committed in between would otherwise be both misjudged and written over.
	if err := s.store.RestartingTransaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		sec, err := lockSecret(ctx, txStore, projectID, secretID)
		if err != nil {
			return err
		}
		// A binding limit, a lifetime or a refresh command would end or
		// stall a sign-in that only signing in again or out may change.
		if input.Value.IsSet() || input.Routes.IsSet() || input.AllowRaw.IsSet() ||
			input.MaxBindingTTLSeconds.IsSet() || input.TtlSeconds.IsSet() || input.RefreshCommand.IsSet() || input.ValueExpiresAt.IsSet() {
			if err := refuseSignIn(sec, "its value, routes, raw opt-in, binding limit, lifetime, refresh command or value expiry"); err != nil {
				return err
			}
		}
		if nameVal, ok := input.Name.Get(); ok {
			name := strings.TrimSpace(nameVal)
			if name == "" {
				return apperrors.NewStatusError(http.StatusBadRequest, "secret name is required")
			}
			if err := services.CheckName("secret", name); err != nil {
				return err
			}
			sec.Name = name
		}
		if input.Format.IsSet() {
			// The format is checked against the value it will stand for: the
			// one this update writes, or else the one already stored. Cleared,
			// there is nothing to check, and the store reads the shape from the
			// value again on this write, the way it does for a value nobody
			// described.
			token := ""
			if strings.TrimSpace(input.Format.Or("")) != "" {
				if token, err = updatedToken(ctx, txStore, sec, input.Value); err != nil {
					return err
				}
			}
			if sec.Format, sec.FormatSet, err = sentinelFormat(input.Format, token); err != nil {
				return err
			}
		}
		if ttl, ok := input.MaxBindingTTLSeconds.Get(); ok {
			if ttl < 0 {
				return apperrors.NewStatusError(http.StatusBadRequest, "a binding limit is a number of seconds; 0 allows bindings that never expire")
			}
			// Lowering the limit binds the bindings made after it, not the ones
			// already standing: a live binding is an authorization somebody made,
			// and it is removed deliberately rather than shortened behind their
			// back.
			sec.MaxBindingTTL = ttl
		}
		if err := updateLifetime(input).apply(sec, input.Value.IsSet()); err != nil {
			return err
		}
		rawRevoked := false
		if allowRaw, ok := input.AllowRaw.Get(); ok {
			if err := guardAllowRaw(ctx, allowRaw); err != nil {
				return err
			}
			rawRevoked = sec.AllowRaw && !allowRaw
			sec.AllowRaw = allowRaw
		}
		routesChanged := false
		prior := *sec
		if routes, ok := input.Routes.Get(); ok {
			if routesChanged, err = replaceRoutes(sec, routes); err != nil {
				return err
			}
		}
		if err := guardAccountMetadata(ctx, input.Account.IsSet() || input.Plan.IsSet()); err != nil {
			return err
		}
		if valueVal, ok := input.Value.Get(); ok {
			if err := checkTokenValue(sec.Type, valueVal); err != nil {
				return err
			}
			valueVal = canonicalSSHKey(sec.Type, valueVal)
			valueBytes, err := marshalSecretValue(valueVal)
			if err != nil {
				return apperrors.NewStatusError(http.StatusBadRequest, "invalid secret value")
			}
			if err := setSSHPublicKey(sec, valueVal.Token.Or("")); err != nil {
				return err
			}
			sec.EncryptedValue = valueBytes
			// A new credential is not labeled with the old one's account and
			// plan unless the caller says so (ADR 26-11-19-219 §3); the value
			// already stored, handed back, is no new credential.
			_, replaced, err := txStore.SecretValueReplaced(ctx, sec)
			if err != nil {
				return err
			}
			if replaced {
				sec.Account, sec.Plan = "", ""
			}
		}
		if input.Account.IsSet() {
			sec.Account = input.Account.Or("")
		}
		if input.Plan.IsSet() {
			sec.Plan = input.Plan.Or("")
		}
		// A replaced value retracts what was recorded about the credential it
		// replaced (ADR 0132 §4). The store does it, for every writer at once —
		// this one and harness save-back's update-in-place — rather than
		// each of them remembering to.
		//
		// A running discobox's proxy holds its swaps to the routes it was last
		// handed, and keeps the value it last resolved, so a change to either
		// marks the sentinel delivery of every discobox holding the secret in the
		// same transaction: each is sent the routes as written and the value's new
		// generation, which drops the value its pool holds (#1022), and one that
		// cannot be reached now is retried.
		if routesChanged {
			if err := refuseStrandingBindingsTx(ctx, txStore, &prior, sec); err != nil {
				return err
			}
		}
		// The bindings come before what the store's write of the secret
		// answers and retracts, in the lock order.
		if rawRevoked {
			if err := s.deleteRawBindingsTx(ctx, txStore, txDB, sec); err != nil {
				return err
			}
		}
		generation := sec.ValueGeneration()
		if err := txStore.UpdateSecret(ctx, sec); err != nil {
			return secretCollision(err, sec)
		}
		valueReplaced := sec.ValueGeneration() != generation
		if (routesChanged || valueReplaced) && s.holders != nil {
			return s.holders.MarkSecretHoldersDirtyTx(ctx, txStore, txDB, projectID, sec.ID)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	// Through the service's own read, so a create and an update answer with the
	// same summary a get does rather than a bare row.
	return s.GetSecret(ctx, projectID, secretID)
}

// refuseSignIn refuses a change to a sign-in made from a client (ADR
// 26-12-15-359 §2): only signing in again or signing out changes what it is,
// where it renews or where it goes, or removes it, so none of those is left
// to a generic edit that could point its refresh token somewhere else.
func refuseSignIn(sec *model.Secret, what string) error {
	if !sec.SignIn() {
		return nil
	}
	return apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf(
		"secret %s is the %s sign-in of harness config %s: sign in again or sign out of it there to change %s",
		sec.Name, sec.SignInProvider, sec.SignInHarnessConfigID, what))
}

// refuseSignInBinding refuses a binding of a sign-in on its own config made,
// changed or removed by anything but signing in or out: signing in makes its
// one binding there, at the provider's variable, and signing out removes it.
// A second binding there would deliver it at a variable save-back does not
// know it covers.
func refuseSignInBinding(binding *model.SecretBinding, sec *model.Secret) error {
	if !sec.SignIn() || binding.TargetKind != model.SecretBindingTargetHarnessConfig || binding.TargetID != sec.SignInHarnessConfigID {
		return nil
	}
	return apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf(
		"secret %s is the %s sign-in of harness config %s, bound there only by signing in: sign in again or sign out of it there instead",
		sec.Name, sec.SignInProvider, sec.SignInHarnessConfigID))
}

// refuseStrandingBindingsTx refuses a person's edit of a secret's routes
// that strands a standing binding: one with a route naming a body place the
// new routes allow nowhere, which the proxy would refuse on every use while it
// stood reported as granted (#1105). Whoever edits is there to read why, so
// the edit is refused, naming each binding, rather than made. Read in the
// edit's transaction, which has locked the secret's row, so a discobox's
// handoff (which locks that row) is either seen or sees the new routes.
func refuseStrandingBindingsTx(ctx context.Context, txStore *store.Store, prior, sec *model.Secret) error {
	stranded, err := txStore.StrandedPlaceBindings(ctx, prior, sec, time.Now().UTC())
	if err != nil || len(stranded) == 0 {
		return err
	}
	lines := make([]string, 0, len(stranded))
	for _, s := range stranded {
		lines = append(lines, fmt.Sprintf("binding %s on %s %s: %v", s.Binding.ID, s.Binding.TargetKind, s.Binding.TargetID, s.Reason))
	}
	return apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf(
		"secret %s's new routes would leave %d standing binding(s) the credential is never sent for (%s); keep a route naming each body place, or remove those bindings first",
		sec.Name, len(stranded), strings.Join(lines, "; ")))
}

// guardAllowRaw keeps letting a value be handed over raw a person's (ADR
// 26-10-27-840 §2): a discobox may not allow it, though it may take it away.
func guardAllowRaw(ctx context.Context, allowRaw bool) error {
	if principal, _ := auth.PrincipalFromContext(ctx); allowRaw && principal.Type == auth.PrincipalTypeSandbox {
		return apperrors.NewStatusError(http.StatusForbidden, "only a person allows a secret's value to be handed over raw")
	}
	return nil
}

// deleteRawBindingsTx removes the raw bindings of a secret that no longer
// allows raw (ADR 26-10-27-840 §1), each recorded as removed by whoever took
// raw away, and marks their holders, whose pools then drop the value. A
// delegation that passed the value on raw stays, passing on sentinels only
// (ADR 26-12-09-907 §3), its change recorded the same way.
func (s *Service) deleteRawBindingsTx(ctx context.Context, txStore *store.Store, txDB *gorm.DB, sec *model.Secret) error {
	bindings, err := txStore.ListSecretBindings(ctx, sec.ProjectID, store.SecretBindingFilter{SecretID: sec.ID})
	if err != nil {
		return err
	}
	change := store.BindingChange{Actor: auth.ActorFromContext(ctx), Cause: "raw no longer allowed on " + sec.ID}
	for _, binding := range bindings {
		if binding.Raw == "" && binding.DelegateRaw {
			// A delegation passing the value on raw keeps delegating, by
			// sentinel: its raw children go below, as any raw binding.
			binding.DelegateRaw = false
			if err := txStore.UpdateSecretBinding(ctx, &binding, change); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			continue
		}
		if binding.Raw == "" {
			continue
		}
		deleted, err := txStore.DeleteSecretBinding(ctx, sec.ProjectID, binding.ID, change)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if err := s.markBindingHolders(ctx, txStore, txDB, deleted...); err != nil {
			return err
		}
	}
	return nil
}

// DeleteSecret removes a secret with its bindings, each recorded as removed,
// and the sentinels that delivered it. Every discobox that held it is marked
// in the same transaction, so its pool stops holding a sentinel nothing
// resolves.
func (s *Service) DeleteSecret(ctx context.Context, projectID, secretID string) error {
	sec, err := s.store.GetSecret(ctx, projectID, secretID)
	if err != nil {
		return apperrors.NotFound(err, "secret not found")
	}
	if err := refuseSignIn(sec, "it"); err != nil {
		return err
	}
	return s.store.RestartingTransaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		if _, err := lockSecret(ctx, txStore, projectID, sec.ID); err != nil {
			return err
		}
		if s.holders != nil {
			if err := s.holders.MarkSecretHoldersDirtyTx(ctx, txStore, txDB, projectID, sec.ID); err != nil {
				return err
			}
		}
		if err := txStore.DeleteSecret(ctx, projectID, sec.ID); err != nil {
			return apperrors.NotFound(err, "secret not found")
		}
		return nil
	})
}

func (s *Service) ListSecretRequests(ctx context.Context, projectID, status string) ([]model.SecretRequest, error) {
	if _, err := s.store.GetProject(ctx, projectID); err != nil {
		return nil, apperrors.NotFound(err, "project not found")
	}
	// A discobox sees only the requests it owns: those filed by a discobox it
	// created (ADR 26-09-30-782 §2). The sandbox role answers whether it may
	// reach one by its ID; a listing it filters here.
	var options []store.SecretRequestListOption
	if principal, ok := auth.PrincipalFromContext(ctx); ok && principal.Type == auth.PrincipalTypeSandbox {
		options = append(options, store.OwnedBy(principal.SandboxID))
	}
	requests, err := s.store.ListSecretRequests(ctx, projectID, status, options...)
	if principal, _ := auth.PrincipalFromContext(ctx); principal.Type == auth.PrincipalTypeSandbox {
		for i := range requests {
			requests[i].Use.Receipt = nil
			requests[i].Use.Grant = nil
			requests[i].Delegate.Receipt = nil
			requests[i].Delegate.Grant = nil
		}
	}
	return requests, err
}

func (s *Service) GetSecretRequest(ctx context.Context, projectID, requestID string) (*model.SecretRequest, error) {
	req, err := s.store.GetSecretRequest(ctx, projectID, requestID)
	if err != nil {
		return nil, apperrors.NotFound(err, "secret request not found")
	}
	if principal, _ := auth.PrincipalFromContext(ctx); principal.Type == auth.PrincipalTypeSandbox {
		req.Use.Receipt = nil
		req.Use.Grant = nil
		req.Delegate.Receipt = nil
		req.Delegate.Grant = nil
	}
	return req, nil
}

// ApproveSecretRequest answers a pending request, part by part (ADR
// 26-11-02-022 §4): the answer names a decision for every part the request
// has, and no other, so a delegation is never granted by omission. An
// approved part replaces the asking discobox's own bindings of that kind for
// the secret chosen (§5, approvalWrite); a denied one changes nothing. Every
// binding, its events, the marks that deliver them and the request's decision
// are one transaction.
//
// A person may answer any request. A discobox answers only a request with no
// delegate part, from a discobox it created, and approves only under a live
// delegate binding covering it of the secret it answers with (ADR
// 26-10-27-880 §3): the binding is handed on under that one, as its child,
// and lasts no longer.
func (s *Service) ApproveSecretRequest(ctx context.Context, projectID, requestID string, input services.ApproveSecretRequestBody) (*model.SecretRequest, error) {
	req, err := s.store.GetSecretRequest(ctx, projectID, requestID)
	if err != nil {
		return nil, apperrors.NotFound(err, "secret request not found")
	}
	if req.Status != model.SecretRequestStatusPending {
		return nil, apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf("secret request is already %s", req.Status))
	}
	if req.SandboxID == "" {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "this request names no discobox to bind the credential to")
	}
	principal, _ := auth.PrincipalFromContext(ctx)
	approverIsSandbox := principal.Type == auth.PrincipalTypeSandbox
	if approverIsSandbox && req.Delegate.Asked {
		return nil, errDiscoboxAnswersDelegation
	}
	write := &approvalWrite{req: req, actor: principal.Actor()}
	if write.use, err = partDecision("use", &req.Use, input.Use); err != nil {
		return nil, err
	}
	if write.delegate, err = partDecision("delegate", &req.Delegate, input.Delegate); err != nil {
		return nil, err
	}
	// Changing which secret delivers a variable is a choice between two
	// credentials only someone seeing both makes (ADR 26-11-19-927 §1).
	if approverIsSandbox && write.use != nil && write.use.replaces != "" {
		return nil, apperrors.NewStatusError(http.StatusForbidden,
			"only a person rebinds a variable to another secret; a discobox answers in the variable as it stands, or its child asks for another variable")
	}
	if write.use == nil && write.delegate == nil {
		// Every part denied: nothing is bound, so no secret is chosen.
		return req, s.commitApproval(ctx, write)
	}
	secretRef := strings.TrimSpace(input.SecretId.Or(""))
	if approverIsSandbox {
		parents, secret, err := s.delegationsFor(ctx, projectID, principal.SandboxID, secretRef)
		if err != nil {
			return nil, err
		}
		write.secret, write.parents, write.approverID = secret, parents, principal.SandboxID
	} else {
		if secretRef == "" {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, "secret ID is required to approve a part")
		}
		if write.secret, err = s.lookupSecret(ctx, projectID, secretRef); err != nil {
			return nil, err
		}
	}
	if err := s.commitApproval(ctx, write); err != nil {
		return nil, err
	}
	if write.approverID != "" && write.use != nil {
		slog.InfoContext(ctx, "a discobox approved a request under its delegate binding",
			"projectId", projectID, "requestId", req.ID, "bindingId", req.Use.BindingID,
			"approver", write.approverID, "parentBindingId", write.use.binding.ParentID)
	}
	return req, nil
}

// errDiscoboxAnswersDelegation refuses a discobox answering a request with a
// delegate part, either way: handing on the power to hand on is a person's,
// and one answer is never split between two answerers (ADR 26-11-02-022 §4).
var errDiscoboxAnswersDelegation = apperrors.NewStatusError(http.StatusForbidden,
	"a request with a delegate part is a person's to answer, both parts included: handing on the power to hand on is a person's to approve")

// partDecision reads the answer's decision on one part: nil when the part is
// denied, else what approving it binds. A part the request has must be
// decided, and one it lacks must not be.
func partDecision(which string, part *model.SecretRequestPart, input apigen.OptSecretRequestPartDecision) (*partApproval, error) {
	decision, decided := input.Get()
	switch {
	case part.Asked && !decided:
		return nil, apperrors.NewStatusError(http.StatusBadRequest,
			fmt.Sprintf("the request has a %s part: the answer names a decision for it, approve or deny", which))
	case !part.Asked && decided:
		return nil, apperrors.NewStatusError(http.StatusBadRequest,
			fmt.Sprintf("the request has no %s part to decide", which))
	case !part.Asked:
		return nil, nil
	}
	switch decision.Decision {
	case apigen.SecretRequestPartDecisionDecisionDeny:
		if decision.Routes != nil || decision.TtlSeconds.Set || decision.Raw.Set || decision.As.Set || decision.Scope.Set || decision.Replaces.Set {
			return nil, apperrors.NewStatusError(http.StatusBadRequest,
				fmt.Sprintf("the %s part is denied, so it takes no routes, lifetime, delivery, way of granting it or binding to replace", which))
		}
		return nil, nil
	case apigen.SecretRequestPartDecisionDecisionApprove:
	default:
		return nil, apperrors.NewStatusError(http.StatusBadRequest,
			fmt.Sprintf("the %s part's decision is approve or deny, not %q", which, decision.Decision))
	}
	scope := decision.Scope.Or(apigen.SecretRequestPartDecisionScopeRoutes)
	approval := &partApproval{delegate: which == "delegate", routes: part.Routes, scope: string(scope)}
	switch scope {
	case apigen.SecretRequestPartDecisionScopeRoutes:
	case apigen.SecretRequestPartDecisionScopeHosts:
		hosts := secretroute.RouteHosts(part.Routes)
		if len(hosts) == 0 {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, "requested hosts scope requires an open requested host")
		}
		approval.routes = []model.SecretRoute{{Hosts: hosts}}
	case apigen.SecretRequestPartDecisionScopeAnywhere:
		approval.routes = nil
	default:
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "approval scope must be routes, hosts or anywhere")
	}
	if scope != apigen.SecretRequestPartDecisionScopeRoutes && decision.Routes != nil {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "route overrides require routes scope")
	}
	if decision.Routes != nil {
		routes, err := routesFrom(decision.Routes)
		if err != nil {
			return nil, err
		}
		approval.routes = routes
	}
	approval.ttl, approval.ttlNamed = decision.TtlSeconds.Get()
	if approval.ttlNamed && approval.ttl < 0 {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "a binding's lifetime is a number of seconds; 0 is forever")
	}
	// The value itself is the approver's choice, never the ask's (ADR
	// 26-10-27-840 §2), and a use's delivery: a delegation delivers nothing.
	if raw, ok := decision.Raw.Get(); ok {
		if approval.delegate {
			return nil, apperrors.NewStatusError(http.StatusBadRequest,
				"the value itself is the use part's delivery; a delegation delivers nothing")
		}
		approval.raw = string(raw)
	}
	// How a use part is granted is the ask's unless the approver says
	// otherwise (ADR 26-11-03-329 §4); a delegate part always replaces.
	approval.adds = part.Add
	if as, ok := decision.As.Get(); ok {
		if approval.delegate {
			return nil, apperrors.NewStatusError(http.StatusBadRequest,
				"a delegate part is granted as the discobox's whole delegation of the secret; only a use part may be granted as an addition")
		}
		approval.adds = as == apigen.SecretRequestPartDecisionAsAdd
	}
	if approval.adds && approval.raw != "" {
		return nil, apperrors.NewStatusError(http.StatusBadRequest,
			"an addition is delivered by sentinel; grant the value itself as a replacement")
	}
	// The binding of another secret a person's approval rebinds the
	// variable from, as the preview showed it (ADR 26-11-19-927 §2).
	if replaces, ok := decision.Replaces.Get(); ok {
		switch {
		case approval.delegate:
			return nil, apperrors.NewStatusError(http.StatusBadRequest,
				"a delegation delivers nothing, so it replaces no variable's binding; only a use part names one")
		case approval.adds:
			return nil, apperrors.NewStatusError(http.StatusBadRequest,
				"an addition never applies beside another secret; rebind the variable by granting the use part as a replacement")
		case strings.TrimSpace(replaces) == "":
			return nil, apperrors.NewStatusError(http.StatusBadRequest, "replaces names the binding the variable is rebound from")
		}
		approval.replaces = strings.TrimSpace(replaces)
	}
	return approval, nil
}

// approvalWrite is one answer to a request, as its transaction makes it. use
// and delegate are the approved parts; nil is a part denied or not asked.
type approvalWrite struct {
	req           *model.SecretRequest
	secret        *model.Secret
	use, delegate *partApproval
	actor         string
	// parents are, for a discobox's approval, the delegate bindings it may
	// hand the secret on under, longest-lived first; approverID is the
	// discobox.
	parents    []model.SecretBinding
	approverID string
}

// partApproval is one part approved: the routes and lifetime the approver
// chose, and for the use part the delivery. binding is what the approval
// made or replaced.
type partApproval struct {
	scope    string
	delegate bool
	routes   []model.SecretRoute
	// raw is the delivery the approver chose for the value itself, empty for
	// a sentinel (ADR 26-10-27-840 §2).
	raw string
	// ttl is the lifetime the approver named, read only when ttlNamed.
	ttl      int64
	ttlNamed bool
	// adds grants a use part as an addition beside what the discobox
	// holds, replacing nothing (ADR 26-11-03-329 §4).
	adds bool
	// replaces is the discobox's own binding of another secret a person's
	// approval rebinds the variable from (ADR 26-11-19-927 §2).
	replaces string
	binding  *model.SecretBinding
}

// commitApproval makes every write an answer makes as one act: each approved
// part's binding, replacing the discobox's own of that kind, with their
// events, the marks that deliver them, and the request decided part by part.
// A refusal anywhere — a variable already holding another credential, a
// binding it may not take over, a delegate binding gone, the request answered
// concurrently — leaves none of them behind.
func (s *Service) commitApproval(ctx context.Context, a *approvalWrite) error {
	req, projectID := a.req, a.req.ProjectID
	err := s.store.Transaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		now := time.Now().UTC()
		if principal, _ := auth.PrincipalFromContext(ctx); principal.Type == auth.PrincipalTypeSandbox {
			if err := lockHandoff(ctx, txStore, projectID, principal.SandboxID, req.SandboxID); err != nil {
				return err
			}
		}
		// The sandbox that asked is locked first, and then the secret with
		// those of the bindings the approval may replace, so an archive, a
		// route edit or allow-raw taken away comes wholly before or after it
		// (#1171, #3117).
		var secret *model.Secret
		if a.use != nil || a.delegate != nil {
			if err := txStore.LockBindings(ctx, projectID, model.SecretBindingTargetSandbox, req.SandboxID, a.secret.ID); err != nil {
				return apperrors.NotFound(err, "secret not found")
			}
			var err error
			if secret, err = txStore.GetSecret(ctx, projectID, a.secret.ID); err != nil {
				return apperrors.NotFound(err, "secret not found")
			}
		}
		change := store.BindingChange{Actor: a.actor, Cause: req.ID}
		for _, part := range []struct {
			approval *partApproval
			asked    *model.SecretRequestPart
		}{{a.use, &req.Use}, {a.delegate, &req.Delegate}} {
			if !part.asked.Asked {
				continue
			}
			if part.approval == nil {
				part.asked.Outcome = model.SecretRequestPartDenied
				continue
			}
			binding, err := a.binding(ctx, txStore, secret, part.approval, now)
			if err != nil {
				return err
			}
			var made *model.SecretBinding
			switch {
			case part.approval.adds:
				made, err = s.addBinding(ctx, txStore, txDB, binding, now, change)
			case binding.Use && a.approverID == "":
				// A person's: the variable is rebound when they named the
				// binding of another secret holding it, and refused naming
				// it when they did not.
				rebound := change
				var touched []model.SecretBinding
				if rebound.Replaced, touched, err = s.rebind(ctx, txStore, binding, part.approval.replaces, rebindApproval, change); err != nil {
					return err
				}
				if err := s.markBindingHolders(ctx, txStore, txDB, touched...); err != nil {
					return err
				}
				made, err = s.replaceBindings(ctx, txStore, txDB, binding, part.approval.raw, rebound)
			default:
				made, err = s.replaceBindings(ctx, txStore, txDB, binding, part.approval.raw, change)
			}
			if err != nil {
				return err
			}
			part.approval.binding = made
			part.asked.Outcome = model.SecretRequestPartApproved
			part.asked.BindingID = made.ID
			part.asked.ApprovedScope = part.approval.scope
			grant, err := approvalGrant(ctx, txStore, secret, made)
			if err != nil {
				return err
			}
			part.asked.Grant = grant

			part.asked.Receipt = made.Receipt
			if !part.approval.delegate {
				part.asked.ApprovedAs = model.SecretRequestApprovedAsReplace
				if part.approval.adds {
					part.asked.ApprovedAs = model.SecretRequestApprovedAsAdd
				}
			}
			req.SecretID = secret.ID
		}
		req.Status = model.SecretRequestStatusDenied
		if req.Use.Outcome == model.SecretRequestPartApproved || req.Delegate.Outcome == model.SecretRequestPartApproved {
			req.Status = model.SecretRequestStatusApproved
		}
		req.DecidedBy = a.actor
		decidedAt := time.Now().UTC()
		req.DecidedAt = &decidedAt
		if err := txStore.UpdateSecretRequestIfPending(ctx, req); err != nil {
			return err
		}
		return s.markAnsweredTx(ctx, txStore, txDB, projectID, req.SandboxID)
	})
	if errors.Is(err, store.ErrGenerationConflict) {
		return apperrors.NewStatusError(http.StatusConflict, "secret request status changed concurrently; refresh and try again")
	}
	return err
}

// markAnsweredTx marks the discobox that made a request, in the transaction
// that answers it (SecretHolders.MarkRequestAnsweredTx).
func (s *Service) markAnsweredTx(ctx context.Context, txStore *store.Store, txDB *gorm.DB, projectID, sandboxID string) error {
	if s.holders == nil {
		return nil
	}
	return s.holders.MarkRequestAnsweredTx(ctx, txStore, txDB, projectID, sandboxID)
}

// approvalGrant snapshots the independent authorization lists, never the value.
func approvalGrant(ctx context.Context, st *store.Store, secret *model.Secret, binding *model.SecretBinding) (*model.SecretRequestGrant, error) {
	grant := &model.SecretRequestGrant{SecretID: secret.ID, SecretRevision: secret.Revision,
		ParentBindingID: binding.ParentID, ExpiresAt: binding.ExpiresAt, Delivery: "sentinel", Mode: "replace"}
	if binding.Delegate {
		grant.Delivery = "none"
	}
	if binding.Raw != "" {
		grant.Delivery = binding.Raw
	}
	if binding.Adds {
		grant.Mode = "add"
	}
	grant.RouteLists = append(grant.RouteLists, model.SecretRequestGrantRouteList{Source: agentcreds.RouteSourceSecret, SourceID: secret.ID, Routes: secret.Routes})
	for _, routes := range secret.RouteConstraints {
		grant.RouteLists = append(grant.RouteLists, model.SecretRequestGrantRouteList{Source: agentcreds.RouteSourceConstraint, SourceID: secret.ID, Routes: routes})
	}
	grant.RouteLists = append(grant.RouteLists, model.SecretRequestGrantRouteList{Source: agentcreds.RouteSourceBinding, SourceID: binding.ID, Routes: binding.Routes})
	if binding.ParentID != "" {
		parent, err := st.GetSecretBinding(ctx, binding.ProjectID, binding.ParentID)
		if err != nil {
			return nil, err
		}
		grant.RouteLists = append(grant.RouteLists, model.SecretRequestGrantRouteList{Source: agentcreds.RouteSourceParent, SourceID: parent.ID, Routes: parent.Routes})
	}
	// Empty restrictions are meaningful and must encode as arrays, not null.
	for i := range grant.RouteLists {
		if grant.RouteLists[i].Routes == nil {
			grant.RouteLists[i].Routes = []model.SecretRoute{}
		}
	}
	return grant, nil
}

// binding is the binding approving one part asks for: on the discobox that
// asked, of the secret chosen, for that part's kind, with the lifetime the
// approver named — else the ask's — fitted, for a discobox approving, to the
// delegate binding it hands it on under.
func (a *approvalWrite) binding(ctx context.Context, txStore *store.Store, secret *model.Secret, part *partApproval, now time.Time) (*model.SecretBinding, error) {
	ttl := part.ttl
	if !part.ttlNamed {
		ttl = defaultApprovalTTL(a.req, secret)
	}
	binding := &model.SecretBinding{
		ProjectID:  a.req.ProjectID,
		SecretID:   secret.ID,
		TargetKind: model.SecretBindingTargetSandbox,
		TargetID:   a.req.SandboxID,
		Use:        !part.delegate,
		Delegate:   part.delegate,
		Routes:     part.routes,
		Raw:        part.raw,
		Adds:       part.adds,
		RequestID:  a.req.ID,
		CreatedBy:  a.actor,
	}
	if binding.Use {
		if a.req.SSHIdentity != (secret.Type == model.SecretTypeSSHKey) {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, "an SSH identity request needs an SSH key")
		}
		ShapeUse(binding, secret.Type, a.req.EnvName)
	}
	if a.approverID != "" {
		if err := binding.BeforeCreate(nil); err != nil {
			return nil, err
		}
		current, fitted, err := fitDelegation(ctx, txStore, a.approverID, binding, a.parents, ttl, part.ttlNamed)
		if err != nil {
			return nil, err
		}
		ttl = fitted
		*secret = *current
	}
	if err := guardBindingTTL(secret, ttl); err != nil {
		return nil, err
	}
	if err := checkRawBinding(binding, secret); err != nil {
		return nil, err
	}
	if a.approverID == "" {
		if err := checkSecretPlaces(binding, secret, nil); err != nil {
			return nil, err
		}
		binding.ExpiresAt = expiryAt(now, ttl)
	}
	if err := checkBindingShape(binding); err != nil {
		return nil, err
	}
	return binding, nil
}

// addBinding stores want, an addition, beside the discobox's bindings and
// touches none of them (ADR 26-11-03-329 §4): it stacks on the binding that
// delivers its variable. A variable delivered by a binding of another secret
// is refused, as a replacement refuses it, since the addition would never
// apply there. So is one whose binding hands over the value itself: the
// proxy holds that value to its sentinel's grants, so an addition would widen
// where the value goes on a sentinel ask nobody read as one (ADR
// 26-11-03-329 Deferred; checkReplaced's raw refusal).
func (s *Service) addBinding(ctx context.Context, txStore *store.Store, txDB *gorm.DB, want *model.SecretBinding, now time.Time, change store.BindingChange) (*model.SecretBinding, error) {
	sandbox, err := txStore.GetSandbox(ctx, want.ProjectID, want.TargetID)
	if err != nil {
		return nil, apperrors.NotFound(err, "sandbox not found")
	}
	effective, err := txStore.ResolveSandboxBindingsBeneathSignIns(ctx, sandbox, now)
	if err != nil {
		return nil, err
	}
	if applied, ok := effective.UseFor(want.UseSlot()); ok {
		if applied.Binding.SecretID != want.SecretID {
			return nil, apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf(
				"%s already holds another credential in this discobox, so an addition of this one would never apply there; approve with that secret, or ask for another variable", want.EnvName))
		}
		if applied.Binding.Raw != "" {
			return nil, apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf(
				"%s holds this credential's value itself in this discobox (binding %s), and an addition would widen where that value may go; grant the value again as a replacement, or change the binding", want.EnvName, applied.Binding.ID))
		}
	}
	if err := txStore.CreateSecretBinding(ctx, want, change); err != nil {
		return nil, bindingConflict(err)
	}
	return want, s.markBindingHolders(ctx, txStore, txDB, *want)
}

// replaceBindings makes want the discobox's one sandbox-level binding of its
// kind for its secret (ADR 26-11-02-022 §5), and returns it as stored. A
// request states the whole access of that kind, so approving it never adds to
// what stands:
//
//   - Use: of the discobox's use bindings of the secret, the use-only one in
//     the asked variable — else the oldest — is updated in place; the other
//     use-only ones are deleted, their sentinels with them; a binding that
//     also delegates loses only its use side and is never deleted, so its
//     delegation and everything handed on under it stay. With no use-only
//     binding left to update, want is made, and takes over the variable — and
//     so the sentinel — a split binding delivered it in.
//   - Delegate: the delegate binding of the secret is updated in place,
//     keeping its ID, so what was handed on under it stays and is held to its
//     new routes. One that also uses keeps its ID as the delegate binding, and
//     its use side splits off into a new use binding in its variable, with the
//     routes and lifetime the use side had.
//
// Bindings on the discobox's harness config and project are not its own and
// are not touched. Every binding this would update, split or delete is
// checked first (checkReplaced); any refusal refuses the whole approval.
// change.Replaced, set when the approval rebinds the variable from another
// secret, is recorded on the binding the use part leaves in the variable
// alone (ADR 26-11-19-927 §8).
func (s *Service) replaceBindings(ctx context.Context, txStore *store.Store, txDB *gorm.DB, want *model.SecretBinding, raw string, change store.BindingChange) (*model.SecretBinding, error) {
	standing, err := txStore.ListSecretBindings(ctx, want.ProjectID, store.SecretBindingFilter{TargetKind: want.TargetKind, TargetID: want.TargetID})
	if err != nil {
		return nil, err
	}
	// Which standing binding is kept, which go and which lose a side is
	// bindingplan's rule, the one the CLI and the console show before a
	// person approves; every binding it touches is checked here first. The
	// use part is applied before the delegate part, each on the bindings as
	// they then stand, which is bindingplan.Answer.
	byID := map[string]*model.SecretBinding{}
	var mine []bindingplan.Binding
	for i := range standing {
		binding := &standing[i]
		// A person's approval has rebound the variable, or been refused,
		// by now (rebind); this is a discobox's, which never rebinds (ADR
		// 26-11-19-927 §1).
		if want.Use && binding.Use && binding.SecretID != want.SecretID && binding.UseSlot() == want.UseSlot() {
			return nil, apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf(
				"%s already holds another credential in this discobox (binding %s), and only a person rebinds a variable to another secret; approve the request with that secret, or ask for another variable", want.EnvName, binding.ID))
		}
		if binding.SecretID != want.SecretID {
			continue
		}
		byID[binding.ID] = binding
		mine = append(mine, planBinding(binding))
	}
	var plan bindingplan.Plan
	if want.Use {
		plan = bindingplan.Use(mine, want.EnvName)
	} else {
		plan = bindingplan.Delegate(mine)
	}
	for _, step := range plan.Steps {
		if err := checkReplaced(byID[step.Binding.ID], want, raw); err != nil {
			return nil, err
		}
	}
	var touched []model.SecretBinding
	others := store.BindingChange{Actor: change.Actor, Cause: change.Cause}
	// Clear and delete first, so the variable want takes is free.
	for _, step := range plan.Steps {
		binding := byID[step.Binding.ID]
		switch step.Fate {
		case bindingplan.LosesUse:
			before := *binding
			binding.ClearUse()
			if err := txStore.UpdateSecretBinding(ctx, binding, others); err != nil {
				return nil, bindingConflict(err)
			}
			touched = append(touched, before)
		case bindingplan.Deleted:
			deleted, err := txStore.DeleteSecretBinding(ctx, binding.ProjectID, binding.ID, others)
			if err != nil {
				return nil, err
			}
			touched = append(touched, deleted...)
		}
	}
	if keep := byID[plan.Keep]; keep != nil && want.Use {
		before := *keep
		keep.EnvName, keep.SSHIdentity, keep.Routes, keep.ExpiresAt, keep.Raw = want.EnvName, want.SSHIdentity, want.Routes, want.ExpiresAt, want.Raw
		keep.Receipt = want.Receipt
		if keep.Receipt != nil {
			keep.Receipt.BindingID = keep.ID
		}
		if err := txStore.UpdateSecretBinding(ctx, keep, change); err != nil {
			return nil, bindingConflict(err)
		}
		return keep, s.markBindingHolders(ctx, txStore, txDB, append(touched, before, *keep)...)
	} else if keep != nil {
		before := *keep
		if before.Use {
			// The split: the standing binding stays the delegation, and
			// its use side becomes a binding of its own in its variable.
			keep.ClearUse()
		}
		keep.Routes, keep.ExpiresAt = want.Routes, want.ExpiresAt
		if err := txStore.UpdateSecretBinding(ctx, keep, change); err != nil {
			return nil, bindingConflict(err)
		}
		touched = append(touched, before, *keep)
		if before.Use {
			split := &model.SecretBinding{
				ProjectID:   before.ProjectID,
				SecretID:    before.SecretID,
				TargetKind:  before.TargetKind,
				TargetID:    before.TargetID,
				Use:         true,
				EnvName:     before.EnvName,
				SSHIdentity: before.SSHIdentity,
				Routes:      before.Routes,
				ExpiresAt:   before.ExpiresAt,
				ParentID:    before.ParentID,
				RequestID:   before.RequestID,
				CreatedBy:   before.CreatedBy,
			}
			if err := txStore.CreateSecretBinding(ctx, split, change); err != nil {
				return nil, bindingConflict(err)
			}
			touched = append(touched, *split)
		}
		return keep, s.markBindingHolders(ctx, txStore, txDB, touched...)
	}
	if err := txStore.CreateSecretBinding(ctx, want, change); err != nil {
		return nil, bindingConflict(err)
	}
	return want, s.markBindingHolders(ctx, txStore, txDB, append(touched, *want)...)
}

// checkReplaced refuses an approval that would update, split or delete a
// binding it may not (ADR 26-11-02-022 §5): one held under another parent —
// a person's, or one handed on under another delegation — is not taken over;
// one holding the value itself is renewed or removed only by a grant of the
// value again, as a person chose it (ADR 26-10-27-840 §2), and one that also
// delegates is not split at all.
func checkReplaced(standing, want *model.SecretBinding, raw string) error {
	if standing.ParentID != want.ParentID {
		return apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf(
			"this discobox already holds that credential under another binding (%s); remove it first", standing.ID))
	}
	if standing.Raw == "" {
		return nil
	}
	if standing.Use && standing.Delegate {
		return apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf(
			"binding %s holds this credential's value itself and also delegates it; change that binding (admin binding update) rather than approving over it", standing.ID))
	}
	if standing.Raw != raw {
		return apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf(
			"%s holds this credential's value itself in this discobox (binding %s); renew it by granting the value again (raw %s), or on the binding", standing.EnvName, standing.ID, standing.Raw))
	}
	return nil
}

// markBindingHolders marks the discoboxes bindings cover, when the service
// knows what marks them.
func (s *Service) markBindingHolders(ctx context.Context, txStore *store.Store, txDB *gorm.DB, bindings ...model.SecretBinding) error {
	if s.holders == nil || len(bindings) == 0 {
		return nil
	}
	return s.holders.MarkBindingHoldersDirtyTx(ctx, txStore, txDB, bindings[0].ProjectID, bindings)
}

// DenySecretRequest denies every part of a pending request, with the
// answerer's message to the discobox that asked, if any (ADR 26-12-04-993). A
// discobox denies only a request with no delegate part, as it approves only
// one: a request that has one is a person's to answer (ADR 26-11-02-022 §4).
func (s *Service) DenySecretRequest(ctx context.Context, projectID, requestID, message string) error {
	message, err := services.DenialMessage(message)
	if err != nil {
		return err
	}
	req, err := s.store.GetSecretRequest(ctx, projectID, requestID)
	if err != nil {
		return apperrors.NotFound(err, "secret request not found")
	}
	if req.Status != model.SecretRequestStatusPending {
		return apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf("secret request is already %s", req.Status))
	}
	principal, _ := auth.PrincipalFromContext(ctx)
	if principal.Type == auth.PrincipalTypeSandbox && req.Delegate.Asked {
		return errDiscoboxAnswersDelegation
	}
	req.Message = message
	return s.commitApproval(ctx, &approvalWrite{req: req, actor: principal.Actor()})
}

// ResolveSandboxSecret resolves a sentinel injected into a sandbox. The
// sentinel names the binding that delivered it; the value is handed out only
// while that binding stands — live, of this secret, on a level covering the
// sandbox, and under a live parent when it was handed on — and only for a
// host some grant the sentinel is held to allows, in every one of that
// grant's route lists (ADR 26-10-27-880 §4, ADR 26-11-03-329 §3): the
// binding's own, or an addition's stacking on it. The pool may hold the
// value until the latest of the grants allowing the host lapses. Anything
// else is refused: no request is opened, since a sentinel exists only because
// a binding does. A non-zero sshPort asks for an SSH identity's key, for an
// SSH authentication to host at that port, which a grant's SSH routes must
// open (ADR 26-12-12-398 §5); zero is an HTTP request's value.
func (s *Service) ResolveSandboxSecret(ctx context.Context, poolID, sandboxID, sentinel, host string, sshPort int) (*model.SandboxSecretResolution, error) {
	sshAuth := sshPort != 0
	r, err := s.resolution(ctx, poolID, sandboxID, sentinel)
	if err != nil {
		return nil, err
	}
	// A raw binding's sentinel is the pool's handle for the value, never
	// swapped: its value is handed out only by ResolveSandboxRawSecret.
	if !r.ok || r.assignment.Raw != "" || r.binding.Raw != "" || sshAuth != r.assignment.SSHIdentity || sshAuth != (r.secret.Type == model.SecretTypeSSHKey) || (sshAuth && r.secret.SSHRawOnly) {
		return deniedResolution(), nil
	}
	now := time.Now().UTC()
	grants, err := s.store.SentinelGrantsFor(ctx, r.sandbox, r.assignment, now)
	if err != nil {
		return nil, err
	}
	var allowing []secretroute.Grant
	if sshAuth {
		for _, grant := range grants {
			if allowed, _ := secretroute.DecideGrants([]secretroute.Grant{grant}, now, secretroute.Request{Host: host, Port: sshPort, SSH: true}); allowed {
				allowing = append(allowing, grant)
			}
		}
	} else {
		allowing = secretroute.GrantsAllowingHost(grants, now, normalizeHost(host))
	}
	if len(allowing) == 0 {
		return deniedResolution(), nil
	}
	r.expiresAt = secretroute.LatestExpiry(allowing)
	out, err := s.handOut(ctx, r)
	if err != nil {
		return nil, err
	}
	if sshAuth {
		out.BindingID = r.binding.ID
		return out, nil
	}
	if out.ReportScope, err = s.reportScope(ctx, r.sandbox, r.assignment.EnvName); err != nil {
		return nil, err
	}
	return out, nil
}

// ResolveSandboxRawSecret hands a sandbox's pool the value of one of its raw
// bindings (ADR 26-10-27-840 §3), by the sentinel that is its handle: to hand
// the sandbox, and to watch its requests for. It is the second door cleartext
// leaves by, and the only one with no host: the value goes to the sandbox
// itself. It answers only for a row and a binding that are raw, of a secret
// that still allows raw, from a binding that stands — one handed on, only
// while its parent still passes the value on raw (ADR 26-12-09-907 §3) —
// and records the
// binding's delivered event in the same transaction that reads the row and
// the binding again: one removed or made a sentinel in between is denied, and
// the pool drops the value.
func (s *Service) ResolveSandboxRawSecret(ctx context.Context, poolID, sandboxID, sentinel string) (*model.SandboxSecretResolution, error) {
	r, err := s.resolution(ctx, poolID, sandboxID, sentinel)
	if err != nil {
		return nil, err
	}
	if !r.ok || r.assignment.Raw == "" || r.binding.Raw != r.assignment.Raw || !r.secret.AllowRaw || (r.parent != nil && !r.parent.PassesOnRaw()) {
		return deniedResolution(), nil
	}
	// The value itself never reaches a discobox of, or led by, a person who
	// is not the project's admin, checked at each handover.
	if mayHold, err := s.store.WithPrimaryRead().MayHoldRawValue(ctx, r.sandbox); err != nil {
		return nil, err
	} else if !mayHold {
		return deniedResolution(), nil
	}
	out, err := s.handOut(ctx, r)
	if err != nil {
		return nil, err
	}
	if out.Value == nil || out.Value.Token == "" {
		return deniedResolution(), nil
	}
	if err := s.store.RecordRawDelivery(ctx, r.assignment, r.binding.ID, out.Revision); errors.Is(err, store.ErrNotFound) {
		return deniedResolution(), nil
	} else if err != nil {
		return nil, err
	}
	out.BindingID = r.binding.ID
	return out, nil
}

// resolved is what a pool's resolve of a sentinel stands on, read once for
// both doors: the row, its sandbox, the secret and the binding it was
// delivered under. ok is false when that binding no longer stands.
type resolved struct {
	assignment *model.SandboxSecret
	sandbox    *model.Sandbox
	secret     *model.Secret
	binding    *model.SecretBinding
	parent     *model.SecretBinding
	ok         bool
	// expiresAt is how long the value may be held for what it resolves:
	// the binding's expiry, or for a swap the latest of the grants allowing
	// its host (ADR 26-11-03-329 §3).
	expiresAt *time.Time
}

func deniedResolution() *model.SandboxSecretResolution {
	return &model.SandboxSecretResolution{Status: model.SecretRequestStatusDenied}
}

// resolution reads what a resolve of sentinel stands on, refusing a sandbox
// the calling pool does not hold.
func (s *Service) resolution(ctx context.Context, poolID, sandboxID, sentinel string) (resolved, error) {
	assignment, err := s.store.GetSandboxSecretBySentinel(ctx, sandboxID, sentinel)
	if err != nil {
		return resolved{}, apperrors.NotFound(err, "sandbox secret not found")
	}
	// The calling pool agent must own the sandbox the sentinel belongs to.
	sandbox, err := s.store.GetSandbox(ctx, assignment.ProjectID, assignment.SandboxID)
	if err != nil {
		return resolved{}, apperrors.NotFound(err, "sandbox not found")
	}
	if strings.TrimSpace(sandbox.PoolID) != strings.TrimSpace(poolID) {
		return resolved{}, apperrors.NewStatusError(http.StatusNotFound, "sandbox secret not found")
	}
	secret, err := s.store.GetSecret(ctx, assignment.ProjectID, assignment.SecretID)
	if err != nil {
		return resolved{}, apperrors.NotFound(err, "secret not found")
	}
	binding, parent, ok, err := s.standingBinding(ctx, sandbox, assignment, time.Now().UTC())
	if err != nil {
		return resolved{}, err
	}
	// Nothing is resolved for a discobox whose creator was removed from the
	// project (ADR 26-12-14-049 §3).
	if ok {
		if ok, err = s.store.WithPrimaryRead().CreatorMayResolve(ctx, sandbox); err != nil {
			return resolved{}, err
		}
	}
	r := resolved{assignment: assignment, sandbox: sandbox, secret: secret, binding: binding, parent: parent, ok: ok}
	if ok {
		r.expiresAt = store.BindingExpiry(binding, parent)
	}
	return r, nil
}

// handOut is the value a standing binding resolves to, renewed first when it
// renews, with how long the pool may hold it: r.expiresAt, capped by the
// token's own and by its staleness. Revision is the secret's revision the
// value is of.
func (s *Service) handOut(ctx context.Context, r resolved) (*model.SandboxSecretResolution, error) {
	secret := r.secret
	val, err := s.store.OpenSecretValue(ctx, secret)
	if err != nil {
		return nil, fmt.Errorf("decrypt secret: %w", err)
	}
	expiresAt := r.expiresAt
	if renews(secret.Type) {
		// Renew a near-expired token before handing it out, and cap the
		// cache lifetime the proxy honors by the token's own expiry so it
		// re-resolves — and renews again — as the token ages out.
		renewed, err := s.ensureFresh(ctx, secret, val, r.sandbox.ID)
		if err != nil {
			return nil, err
		}
		if renewed != val {
			// Renewed under its own read of the secret: the revision the
			// value is of is the one it wrote.
			if current, err := s.store.GetSecret(ctx, secret.ProjectID, secret.ID); err == nil {
				secret = current
			}
		}
		val = renewed
		expiresAt = tokenResolutionExpiry(expiresAt, val)
	}
	if secret.Renewable() {
		expiresAt = s.renewableResolution(ctx, secret, r.sandbox.ID, expiresAt)
	}
	return &model.SandboxSecretResolution{Status: model.SecretRequestStatusApproved, Value: val, ExpiresAt: expiresAt, SecretID: secret.ID, Revision: secret.Revision, ValueGeneration: secret.ValueGeneration()}, nil
}

// standingBinding is the binding a sentinel was delivered under and its
// parent, when it still stands for the sandbox at now: present, a use of the
// sentinel's secret, on a level covering the sandbox, live, in a variable the
// discobox does not run on, and under a live parent when it has one.
func (s *Service) standingBinding(ctx context.Context, sandbox *model.Sandbox, assignment *model.SandboxSecret, now time.Time) (*model.SecretBinding, *model.SecretBinding, bool, error) {
	if assignment.BindingID == "" {
		return nil, nil, false, nil
	}
	binding, err := s.store.SecretBindingByExactID(ctx, sandbox.ProjectID, assignment.BindingID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, false, nil
	}
	if err != nil {
		return nil, nil, false, err
	}
	// A binding in a variable the discobox runs on, stored before one was
	// refused, never applies (#1545): a row a discobox still holds for one
	// resolves nothing while it waits to be materialized away.
	if !binding.Use || binding.SecretID != assignment.SecretID || !binding.Live(now) || !store.Covers(store.SandboxBindingTargets(sandbox), binding, false) ||
		sandboxconfig.RuntimeEnvVar(binding.EnvName) {
		return nil, nil, false, nil
	}
	if binding.ParentID == "" {
		return binding, nil, true, nil
	}
	parent, err := s.store.SecretBindingByExactID(ctx, sandbox.ProjectID, binding.ParentID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, false, nil
	}
	if err != nil {
		return nil, nil, false, err
	}
	if !parent.Live(now) {
		return nil, nil, false, nil
	}
	return binding, parent, true, nil
}

// guardBindingTTL refuses a binding that would outlive what the secret
// allows.
//
// The limit is the one place a credential says how long consent to it may
// last, and it has to bite where a binding is made: the lifetime arrives from
// an approval, a person's binding, or a create, and a rule enforced in one of
// those is a rule the others walk around. A secret with no limit is
// unconstrained on purpose — that is what zero says — and there the binding
// keeps whatever lifetime it was given, forever included.
func guardBindingTTL(secret *model.Secret, ttlSeconds int64) error {
	limit := secret.MaxBindingTTL
	if limit <= 0 || (ttlSeconds > 0 && ttlSeconds <= limit) {
		return nil
	}
	if ttlSeconds <= 0 {
		return apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf(
			"a binding of secret %s may live at most %s, so it cannot be made forever; make it for less, or lift the limit with `discobox secret update %s --max-binding-ttl 0`",
			secret.Name, formatTTL(limit), secret.Name))
	}
	return apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf(
		"a binding of secret %s may live at most %s, and %s was asked for; make it for less, or raise the limit with `discobox secret update %s --max-binding-ttl %d`",
		secret.Name, formatTTL(limit), formatTTL(ttlSeconds), secret.Name, ttlSeconds))
}

// defaultApprovalTTL is the lifetime of an approval that names none: what the
// request asked for, else agentcreds.DefaultGrantTTL, and never past the
// secret's limit — a default is an answer nobody chose, so it is fitted to the
// limit rather than refused by it.
func defaultApprovalTTL(req *model.SecretRequest, secret *model.Secret) int64 {
	ttl := int64(agentcreds.AskedGrantTTL(req.TTL) / time.Second)
	if ttl == 0 {
		ttl = int64(agentcreds.DefaultGrantTTL / time.Second)
	}
	if secret.MaxBindingTTL > 0 && ttl > secret.MaxBindingTTL {
		ttl = secret.MaxBindingTTL
	}
	return ttl
}

// expiryAt is when a binding of ttlSeconds made at now lapses; nil, forever,
// for zero.
func expiryAt(now time.Time, ttlSeconds int64) *time.Time {
	if ttlSeconds <= 0 {
		return nil
	}
	expires := now.Add(time.Duration(ttlSeconds) * time.Second)
	return &expires
}

// formatTTL says a lifetime the way a person reads one, so a refusal compares
// two durations rather than two integers.
func formatTTL(seconds int64) string {
	return (time.Duration(seconds) * time.Second).String()
}

// lookupSecret reads a project's secret by ID, ID prefix or name.
func (s *Service) lookupSecret(ctx context.Context, projectID, ref string) (*model.Secret, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "a secret is named")
	}
	if secret, err := s.store.GetSecretByName(ctx, projectID, ref); err == nil {
		return secret, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	secret, err := s.store.GetSecret(ctx, projectID, ref)
	if err != nil {
		return nil, apperrors.NotFound(err, fmt.Sprintf("secret %s not found", ref))
	}
	return secret, nil
}

// marshalSecretValue converts a generated SecretValue to JSON plaintext for encryption.
func marshalSecretValue(val apigen.SecretValue) ([]byte, error) {
	mv := model.SecretValue{
		Token:                val.Token.Or(""),
		RefreshToken:         val.RefreshToken.Or(""),
		TokenURL:             strings.TrimSpace(val.TokenUrl.Or("")),
		ClientID:             strings.TrimSpace(val.ClientId.Or("")),
		ClientSecret:         val.ClientSecret.Or(""),
		AccessTokenExpiresAt: val.AccessTokenExpiresAt.Or(0),
		SubscriptionType:     strings.TrimSpace(val.SubscriptionType.Or("")),
		TokenRequestEncoding: string(val.TokenRequestEncoding.Or("")),
	}
	if scopes, ok := val.Scopes.Get(); ok {
		mv.Scopes = scopes
	}
	//nolint:gosec // Secret values are intentionally marshaled before store encryption.
	return json.Marshal(mv)
}

// checkOAuthValue holds the two types apart. An oauth secret is one that can
// renew itself: the control plane spends the refresh token at the token URL as
// the access token ages out (ADR 0011). Without both, what has been handed over
// is a token that will expire and stay expired, and calling it oauth would
// promise a refresh nothing can perform.
func checkOAuthValue(secretType string, val apigen.SecretValue) error {
	if secretType != model.SecretTypeOAuth {
		return nil
	}
	if strings.TrimSpace(val.RefreshToken.Or("")) == "" || strings.TrimSpace(val.TokenUrl.Or("")) == "" {
		return apperrors.NewStatusError(http.StatusBadRequest,
			"an oauth secret is one that renews itself: give it a refreshToken and a tokenUrl, or store it as a token")
	}
	return nil
}

// checkTokenValue refuses a token secret with no value. The value is what the
// proxy swaps in for the sentinel a sandbox holds; with none there is nothing
// to swap, the resolve answers pending, and the proxy sends the request with
// the sentinel in place (proxy/DESIGN.md "Sentinel Secret Swapping"). Refused
// at create and at update alike, as an empty refresh output already is. Rows
// already holding an empty token (a retired exchange secret) are left alone.
func checkTokenValue(secretType string, val apigen.SecretValue) error {
	if secretType != model.SecretTypeToken {
		return nil
	}
	if strings.TrimSpace(val.Token.Or("")) == "" {
		return apperrors.NewStatusError(http.StatusBadRequest,
			"a token secret needs a value: give the token, or use a refresh command that prints it")
	}
	return nil
}

// canonicalSSHKey ends an SSH key's value with the newline its PEM armor ends
// in. A key given as "$(cat key)" has lost it, and OpenSSH refuses to load a
// key file without it: a raw file delivery of the key is that file, which
// the box's SSH offers itself. Every other value is kept as given.
func canonicalSSHKey(secretType string, val apigen.SecretValue) apigen.SecretValue {
	if token, ok := val.Token.Get(); ok && secretType == model.SecretTypeSSHKey && token != "" && !strings.HasSuffix(token, "\n") {
		val.Token.SetTo(token + "\n")
	}
	return val
}

func setSSHPublicKey(secret *model.Secret, value string) error {
	if secret.Type != model.SecretTypeSSHKey {
		return nil
	}
	if len(value) > 64<<10 || !strings.HasPrefix(strings.TrimSpace(value), "-----BEGIN OPENSSH PRIVATE KEY-----") {
		return apperrors.NewStatusError(http.StatusBadRequest, "provide an OpenSSH private key")
	}
	signer, err := ssh.ParsePrivateKey([]byte(value))
	var public ssh.PublicKey
	secret.SSHRawOnly = false
	if err == nil {
		public = signer.PublicKey()
	} else {
		var passphrase *ssh.PassphraseMissingError
		if !errors.As(err, &passphrase) || passphrase.PublicKey == nil {
			return apperrors.NewStatusError(http.StatusBadRequest, "provide a valid OpenSSH private key")
		}
		if !secret.AllowRaw {
			return apperrors.NewStatusError(http.StatusBadRequest, "passphrase-protected SSH keys require raw file delivery")
		}
		public = passphrase.PublicKey
		secret.SSHRawOnly = true
	}
	switch public.Type() {
	case ssh.KeyAlgoED25519, ssh.KeyAlgoRSA, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521:
		secret.PublicKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(public)))
		return nil
	default:
		return apperrors.NewStatusError(http.StatusBadRequest, "this SSH key type is unsupported")
	}
}

func validSecretType(t string) bool {
	return t == model.SecretTypeToken || t == model.SecretTypeOAuth || t == model.SecretTypeSSHKey
}

// isGenerationConflict reports whether err is the store's optimistic-concurrency
// signal, used by the OAuth refresh to detect that another writer rotated first.
func isGenerationConflict(err error) bool {
	return errors.Is(err, store.ErrGenerationConflict)
}

// secretCollision turns the uniqueness constraint into an answer. A name
// already taken is something the caller can fix; a driver's constraint text
// reaching the client as a 500 is neither readable nor true — nothing failed
// on the server's side.
func secretCollision(err error, sec *model.Secret) error {
	if err == nil || !isUniqueViolation(err) {
		return err
	}
	return apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf(
		"this project already has a secret named %q; pick another name, or update the one it has", sec.Name))
}

// isUniqueViolation reports whether err is a uniqueness constraint refusing a
// write.
func isUniqueViolation(err error) bool {
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "unique constraint") || strings.Contains(text, "duplicate key")
}

// sentinelFormat is the format a person asked for, and whether they asked for
// one: empty means "read it from the value", which is also what an update
// setting it to empty goes back to. A template that does not parse is refused
// here rather than stored, since the minter would quietly fall back to the
// default shape and the person would never learn their template was ignored.
// A format is stored in the clear, so one that copies the token's bytes past
// its prefix is refused too (secretformat.CheckValue), for every client the
// way the console refuses it; CheckValue's warning, a format the value itself
// does not fit, stays the console's hint.
func sentinelFormat(in apigen.OptString, token string) (string, bool, error) {
	format := strings.TrimSpace(in.Or(""))
	if format == "" {
		return "", false, nil
	}
	tmpl, err := secretformat.ParseChosen(format)
	if err != nil {
		return "", false, apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf("invalid format: %v", err))
	}
	if _, err := secretformat.CheckValue(tmpl, token); err != nil {
		return "", false, apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf("invalid format: %v", err))
	}
	return format, true, nil
}

// updatedToken is the token a secret holds once an update is written: the
// update's own when it sets a value, otherwise the one stored.
func updatedToken(ctx context.Context, txStore *store.Store, sec *model.Secret, value apigen.OptSecretValue) (string, error) {
	if v, ok := value.Get(); ok {
		return v.Token.Or(""), nil
	}
	stored, err := txStore.OpenSecretValue(ctx, sec)
	if err != nil {
		return "", fmt.Errorf("decrypt secret: %w", err)
	}
	if stored == nil {
		return "", nil
	}
	return stored.Token, nil
}

// planBinding is a binding as bindingplan reads it.
func planBinding(binding *model.SecretBinding) bindingplan.Binding {
	return bindingplan.Binding{ID: binding.ID, Use: binding.Use, Delegate: binding.Delegate, Adds: binding.Adds, EnvName: binding.EnvName, Created: binding.CreatedAt,
		Parented: binding.ParentID != "", Raw: binding.Raw != ""}
}

// withholdAccountMetadata limits display fields to directly authenticated
// users. Every create, update and refresh answers through GetSecret, so this
// holds for their responses too.
func withholdAccountMetadata(ctx context.Context, secret *model.Secret) {
	if _, ok := auth.DirectUser(ctx); !ok {
		secret.Account, secret.Plan = "", ""
	}
}

// guardAccountMetadata refuses account and plan from an audience that may not
// read them back. Replacing a value still clears them, whoever replaces it.
func guardAccountMetadata(ctx context.Context, set bool) error {
	if _, ok := auth.DirectUser(ctx); set && !ok {
		return apperrors.NewStatusError(http.StatusForbidden, "only a person signed in to this server sets a secret's account and plan")
	}
	return nil
}
