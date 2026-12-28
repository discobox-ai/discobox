package secrets

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	apigen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// Bindings are the authorization (ADR 26-10-27-880 §1). A person makes,
// changes and removes them here; an approval (ApproveSecretRequest) and a
// create (PrepareSandboxBindings) make them too. Every write marks the
// discoboxes the binding's target covers in its transaction, so each is
// materialized again and its pool sent the result.

// refuseSandboxPrincipal keeps the binding routes a person's: a discobox
// hands a credential on only through an approval or a create, under a
// delegate binding, never by writing a binding.
func refuseSandboxPrincipal(ctx context.Context) error {
	if principal, ok := auth.PrincipalFromContext(ctx); ok && principal.Type == auth.PrincipalTypeSandbox {
		return apperrors.NewStatusError(http.StatusForbidden, "bindings are a person's to make, change and remove")
	}
	return nil
}

// ListSecretBindings lists a project's bindings, live or not.
func (s *Service) ListSecretBindings(ctx context.Context, projectID string, query services.SecretBindingQuery) ([]model.SecretBinding, error) {
	if _, err := s.store.GetProject(ctx, projectID); err != nil {
		return nil, apperrors.NotFound(err, "project not found")
	}
	filter := store.SecretBindingFilter{TargetKind: query.TargetKind, ParentID: strings.TrimSpace(query.ParentID)}
	if ref := strings.TrimSpace(query.Secret); ref != "" {
		secret, err := s.lookupSecret(ctx, projectID, ref)
		if err != nil {
			return nil, err
		}
		filter.SecretID = secret.ID
	}
	if ref := strings.TrimSpace(query.Target); ref != "" || query.TargetKind == model.SecretBindingTargetProject {
		if query.TargetKind == "" {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, "a target is named with its kind")
		}
		targetID, err := s.lookupTarget(ctx, projectID, query.TargetKind, ref)
		if err != nil {
			return nil, err
		}
		filter.TargetID = targetID
	}
	bindings, err := s.store.ListSecretBindings(ctx, projectID, filter)
	if err != nil {
		return nil, err
	}
	s.nameBindings(ctx, projectID, bindings)
	return bindings, nil
}

// GetSecretBinding reads one binding by ID or ID prefix.
func (s *Service) GetSecretBinding(ctx context.Context, projectID, bindingID string) (*model.SecretBinding, error) {
	binding, err := s.store.GetSecretBinding(ctx, projectID, bindingID)
	if err != nil {
		return nil, apperrors.NotFound(err, "secret binding not found")
	}
	if secret, err := s.store.GetSecret(ctx, projectID, binding.SecretID); err == nil {
		binding.SecretName = secret.Name
	}
	return binding, nil
}

// CreateSecretBinding binds a secret at a target: to use it in a variable,
// to delegate it, or both. Its lifetime defaults to the secret's limit and is
// held to it. On a discobox, a variable its own binding of another secret
// holds is refused unless replaces names that binding: the person then
// rebinds it (rebind, ADR 26-11-19-927), taking over a binding handed on
// under a delegation or one handing over the value, which an approval does
// not.
func (s *Service) CreateSecretBinding(ctx context.Context, projectID string, input services.CreateSecretBindingBody) (*model.SecretBinding, error) {
	if err := refuseSandboxPrincipal(ctx); err != nil {
		return nil, err
	}
	if _, err := s.store.GetProject(ctx, projectID); err != nil {
		return nil, apperrors.NotFound(err, "project not found")
	}
	secret, err := s.lookupSecret(ctx, projectID, input.Secret)
	if err != nil {
		return nil, err
	}
	kind := string(input.TargetKind)
	targetID, err := s.lookupTarget(ctx, projectID, kind, input.Target.Or(""))
	if err != nil {
		return nil, err
	}
	delegate := input.Delegate.Or(false)
	use := input.Use.Or(!delegate)
	routes, err := routesFrom(input.Routes)
	if err != nil {
		return nil, err
	}
	binding := &model.SecretBinding{
		ProjectID:  projectID,
		SecretID:   secret.ID,
		SecretName: secret.Name,
		TargetKind: kind,
		TargetID:   targetID,
		Use:        use,
		Delegate:   delegate,
		Routes:     routes,
		Raw:        string(input.Raw.Or("")),
		// Passing the value on raw is the delegation's own, apart from
		// whether its holder holds it raw (ADR 26-12-09-907 §1).
		DelegateRaw: input.DelegateRaw.Or(false),
	}
	ShapeUse(binding, secret.Type, input.EnvVar.Or(""))
	if err := checkBindingShape(binding); err != nil {
		return nil, err
	}
	if err := refuseSignInBinding(binding, secret); err != nil {
		return nil, err
	}
	replaces, rebinding := input.Replaces.Get()
	if rebinding && (kind != model.SecretBindingTargetSandbox || !use) {
		return nil, apperrors.NewStatusError(http.StatusBadRequest,
			"a rebind is of one discobox's variable: replaces needs targetKind sandbox and use")
	}
	if rebinding && binding.SSHIdentity {
		return nil, apperrors.NewStatusError(http.StatusBadRequest,
			"an SSH identity fills a slot of its own key, which no binding of another secret holds, so there is nothing to replace")
	}
	ttl, named := input.TtlSeconds.Get()
	if !named {
		ttl = secret.MaxBindingTTL
	}
	if ttl < 0 {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "a binding's lifetime is a number of seconds; 0 is forever")
	}
	if err := guardBindingTTL(secret, ttl); err != nil {
		return nil, err
	}
	principal, _ := auth.PrincipalFromContext(ctx)
	binding.CreatedBy = principal.Actor()
	binding.ExpiresAt = expiryAt(time.Now().UTC(), ttl)
	if err := s.store.Transaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		// Checked on the secret read locked here, not the one looked up above:
		// a route edit or allow-raw taken away locks it FOR UPDATE and judges
		// the bindings standing then, so one of the two always sees the other
		// (#1171).
		locked, err := shareBindingSecret(ctx, txStore, binding)
		if err != nil {
			return err
		}
		if err := checkRawBinding(binding, locked); err != nil {
			return err
		}
		if err := checkSecretPlaces(binding, locked, nil); err != nil {
			return err
		}
		change := store.BindingChange{Actor: binding.CreatedBy}
		var touched []model.SecretBinding
		if kind == model.SecretBindingTargetSandbox && use {
			if change.Replaced, touched, err = s.rebind(ctx, txStore, binding, replaces, rebindDirect, change); err != nil {
				return err
			}
		}
		if err := txStore.CreateSecretBinding(ctx, binding, change); err != nil {
			return bindingConflict(err)
		}
		return s.markBindingHolders(ctx, txStore, txDB, append(touched, *binding)...)
	}); err != nil {
		return nil, err
	}
	return binding, nil
}

// sshKeyVariablePrefix begins the variable a raw-file SSH key is delivered
// in when nobody named one (ShapeUse).
const sshKeyVariablePrefix = "SSH_KEY_"

// ShapeUse is the one owner of what a binding's use delivers in, from its
// secret's type, its use and raw delivery, and the variable named for it;
// every writer of a binding calls it before checkBindingShape. A use of an
// SSH key by sentinel is an SSH identity (ADR 26-12-12-398 §4): the pool's
// proxy authenticates with the key, the discobox is given no variable, so
// none is kept, and the binding fills a slot of its own key
// (model.UseSlot). Every other use is delivered in the variable named. A
// raw-file SSH key with none named — an approval of an SSH identity
// request, which names no variable — is delivered in SSH_KEY_ and its
// secret's ID, upper-cased: one name per key, so two keys never collide.
func ShapeUse(binding *model.SecretBinding, secretType, envName string) {
	envName = strings.TrimSpace(envName)
	binding.SSHIdentity = binding.Use && binding.Raw == "" && secretType == model.SecretTypeSSHKey
	switch {
	case binding.SSHIdentity:
		binding.EnvName = ""
	case binding.Use && secretType == model.SecretTypeSSHKey && envName == "":
		binding.EnvName = sshKeyVariablePrefix + strings.ToUpper(binding.SecretID)
	default:
		binding.EnvName = envName
	}
}

// ShapeChecked shapes a binding of secret on a discobox being made (ShapeUse)
// and refuses one a create refuses (checkBindingShape, checkRawBinding): a
// create's bindings and an import's, which recreates an archive's as a create
// would, though never raw: an SSH key comes back as its SSH identity, or is
// refused (one the pool can't use), never left a sentinel nothing resolves.
func ShapeChecked(binding *model.SecretBinding, secret *model.Secret, envName string) error {
	ShapeUse(binding, secret.Type, envName)
	if err := checkBindingShape(binding); err != nil {
		return err
	}
	return checkRawBinding(binding, secret)
}

// checkBindingShape refuses a binding that does not hold together: one that
// does nothing, a use with no valid variable or one the discobox runs on, an
// SSH identity naming one, a delegation alone naming one, or an addition
// that is not a use on a discobox, by sentinel (ADR 26-11-03-329 §1, amended
// by 26-11-04-270). An SSH identity may be an addition: it stacks on the
// plain SSH identity of its key.
func checkBindingShape(binding *model.SecretBinding) error {
	switch {
	case !binding.Use && !binding.Delegate:
		return apperrors.NewStatusError(http.StatusBadRequest, "a binding is for use, for delegation, or both")
	case binding.SSHIdentity && (!binding.Use || binding.Raw != "" || binding.EnvName != ""):
		return apperrors.NewStatusError(http.StatusBadRequest, "an SSH identity is a use of a key by the pool: it is delivered in no variable and never raw")
	case binding.Use && !binding.SSHIdentity && !services.EnvVarNamePattern.MatchString(binding.EnvName):
		return apperrors.NewStatusError(http.StatusBadRequest, "a binding for use names the environment variable the credential is delivered in")
	case !binding.Use && binding.EnvName != "":
		return apperrors.NewStatusError(http.StatusBadRequest, "a binding for delegation alone delivers nothing, so it names no environment variable")
	}
	if binding.Use && !binding.SSHIdentity {
		if err := services.RefuseRuntimeEnvVar(binding.EnvName); err != nil {
			return apperrors.NewStatusError(http.StatusBadRequest, err.Error())
		}
	}
	if !binding.Adds {
		return nil
	}
	switch {
	case !binding.Use || binding.Delegate:
		return apperrors.NewStatusError(http.StatusBadRequest, "an addition is a use alone: it adds routes beside the binding delivering its variable, and delegates nothing")
	case binding.TargetKind != model.SecretBindingTargetSandbox:
		return apperrors.NewStatusError(http.StatusBadRequest, "an addition is on a discobox, beside the binding that delivers its variable there")
	case binding.Raw != "":
		return apperrors.NewStatusError(http.StatusBadRequest, "an addition is delivered by sentinel; a raw value is handed over by a plain binding")
	}
	return nil
}

// checkRawBinding refuses a raw binding that may not be (ADR 26-10-27-840
// §1): one with no valid delivery, one not for use, and one of a secret that
// does not allow raw. A sentinel binding passes. Who may make one is the
// write's: a person, or a discobox handing it on under a delegation that
// passes the value on raw (fitDelegation, checkRawParent). It refuses as
// well a binding passing the value on raw (ADR 26-12-09-907 §1) that does
// not delegate, or is of a secret that does not allow raw.
func checkRawBinding(binding *model.SecretBinding, secret *model.Secret) error {
	if binding.Use && binding.Raw == "" && binding.SSHIdentity != (secret.Type == model.SecretTypeSSHKey) {
		return apperrors.NewStatusError(http.StatusBadRequest, "an SSH key is bound as an SSH identity, which the pool authenticates with, and only an SSH key is")
	}
	if binding.SSHIdentity && secret.SSHRawOnly {
		return apperrors.NewStatusError(http.StatusBadRequest, "this SSH key has a passphrase, so the pool cannot authenticate with it; bind it raw, in a file")
	}
	if binding.DelegateRaw {
		switch {
		case !binding.Delegate:
			return apperrors.NewStatusError(http.StatusBadRequest, "passing the value on raw is a delegation's: delegateRaw needs delegate")
		case !secret.AllowRaw:
			return apperrors.NewStatusError(http.StatusForbidden,
				fmt.Sprintf("secret %s does not allow its value to be handed over raw, so no delegation may pass it on raw; a person allows it on the secret first", secret.Name))
		}
	}
	if binding.Raw == "" {
		return nil
	}
	switch {
	case !sandboxconfig.ValidRawDelivery(binding.Raw):
		return apperrors.NewStatusError(http.StatusBadRequest, "a raw binding delivers the value in its variable (env) or in a file whose path is in it (file)")
	case secret.Type == model.SecretTypeSSHKey && binding.Raw != sandboxconfig.RawDeliveryFile:
		return apperrors.NewStatusError(http.StatusBadRequest, "a raw SSH key must be delivered in a file")
	case !binding.Use:
		return apperrors.NewStatusError(http.StatusBadRequest, "a raw binding hands the value over to use; a delegation alone delivers nothing")
	case !secret.AllowRaw:
		return apperrors.NewStatusError(http.StatusForbidden,
			fmt.Sprintf("secret %s does not allow its value to be handed over raw; a person allows it on the secret first", secret.Name))
	}
	return nil
}

// checkRawParent refuses a raw binding handed on under a delegation that does
// not pass the value on raw (ADR 26-12-09-907 §1): one a person did not set
// DelegateRaw on. What the delegation delivers to its own holder has no part
// in it.
func checkRawParent(binding, parent *model.SecretBinding) error {
	if binding.Raw == "" || parent.PassesOnRaw() {
		return nil
	}
	return errNotPassingRaw(parent)
}

func errNotPassingRaw(parent *model.SecretBinding) error {
	return apperrors.NewStatusError(http.StatusForbidden, fmt.Sprintf(
		"delegation %s does not pass the value on raw: a discobox hands the value itself on only under a delegation a person let pass it on raw (delegateRaw)", parent.ID))
}

// dropRawChildrenTx removes, each with its event, the raw bindings handed on
// under a delegation that, as just written, no longer passes the value on raw
// (ADR 26-12-09-907 §3): its delegateRaw turned off. Its sentinel children
// stay; one whose delegation went takes all its children elsewhere.
// It goes by the binding as written alone, never by a read of it before the
// write, and deletes whatever raw children stand in the write's transaction,
// one a lead's handoff committed while the write waited included. It returns
// what it deleted, whose holders the caller marks, so their pools drop the
// value.
func dropRawChildrenTx(ctx context.Context, txStore *store.Store, after *model.SecretBinding) ([]model.SecretBinding, error) {
	if after.PassesOnRaw() || !after.Delegate {
		return nil, nil
	}
	return txStore.DeleteChildBindings(ctx, after.ProjectID, after.ID, true)
}

// checkSecretPlaces refuses a binding with a route naming a body or message
// place some other list it is held to (store.RouteLists: its secret's routes, each
// route constraint, and its parent's, when parent is given) allows nowhere on
// that route's hosts and methods. Every list is held at once and `*` grants
// no body or message place, so such a binding is one the proxy refuses on every use:
// whoever writes it, a person or a discobox, is told now, rather than told it
// is granted (#1097). The binding's own list is among them, and always
// allows its own places.
func checkSecretPlaces(binding *model.SecretBinding, secret *model.Secret, parent *model.SecretBinding) error {
	for _, route := range binding.Routes {
		if (route.SSH != nil) != (secret.Type == model.SecretTypeSSHKey) {
			return apperrors.NewStatusError(http.StatusBadRequest, "SSH routes and SSH keys must be used together")
		}
	}
	i, err := store.PlaceRefusal(binding.Routes, store.RouteLists(secret, binding, parent))
	if err == nil {
		return nil
	}
	switch {
	case i == 0:
		return apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf(
			"secret %s's routes: %v, so the credential would never be sent there; the secret needs a route naming that place first", secret.Name, err))
	case i <= len(secret.RouteConstraints):
		return apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf(
			"secret %s's harness route constraints: %v, so the credential would never be sent there", secret.Name, err))
	default:
		return apperrors.NewStatusError(http.StatusBadRequest, fmt.Sprintf(
			"the delegation this is handed on under (%s): %v, so the credential would never be sent there", parent.ID, err))
	}
}

// shareBindingSecret reads a person's binding's target and then its secret
// FOR SHARE, in the write's transaction (store.ShareBindingSecret). A writer
// that changes what the secret allows (UpdateSecret's routes and allow-raw, a
// harness writer's route constraints) locks it FOR UPDATE and judges the
// bindings standing then, so a binding checked against this row is either
// seen by that writer or sees its change (#1171). A read made before the
// transaction lets a binding written beside the edit slip past both checks.
// A discobox's handoff locks the secret itself (fitDelegation).
func shareBindingSecret(ctx context.Context, txStore *store.Store, binding *model.SecretBinding) (*model.Secret, error) {
	secret, err := txStore.ShareBindingSecret(ctx, binding.ProjectID, binding.SecretID, binding.TargetKind, binding.TargetID)
	if err != nil {
		return nil, apperrors.NotFound(err, "the binding's secret or target was not found")
	}
	return secret, nil
}

// UpdateSecretBinding changes a binding's routes, lifetime, variable, or what
// it is for. A lifetime named runs from now, held to the secret's limit and,
// for a binding handed on, to its parent's. Turning use off takes the variable
// away, and its sentinel with it; turning use on needs a free variable.
// A delivery named makes it raw or a sentinel again (checkRawBinding; one
// handed on is raw only under a parent passing the value on raw,
// checkRawParent); use off makes it a sentinel. Turning delegateRaw off
// removes the raw bindings handed on under it (dropRawChildrenTx); what the
// binding's own use delivers has no part in that. Turning delegate off,
// which turns delegateRaw off with it, removes every binding handed
// on under this one, each
// with its event; turning it on is refused for a binding handed on itself,
// since no chain grows from a discobox (ADR 26-10-27-880 §3). A binding left
// for neither is refused: remove it instead.
func (s *Service) UpdateSecretBinding(ctx context.Context, projectID, bindingID string, input services.UpdateSecretBindingBody) (*model.SecretBinding, error) {
	if err := refuseSandboxPrincipal(ctx); err != nil {
		return nil, err
	}
	binding, err := s.store.GetSecretBinding(ctx, projectID, bindingID)
	if err != nil {
		return nil, apperrors.NotFound(err, "secret binding not found")
	}
	secret, err := s.store.GetSecret(ctx, projectID, binding.SecretID)
	if err != nil {
		return nil, apperrors.NotFound(err, "secret not found")
	}
	if err := refuseSignInBinding(binding, secret); err != nil {
		return nil, err
	}
	previous := *binding
	if input.Routes != nil {
		if binding.Routes, err = routesFrom(input.Routes); err != nil {
			return nil, err
		}
	}
	envName := binding.EnvName
	if use, ok := input.Use.Get(); ok {
		if !use {
			binding.ClearUse()
			envName = ""
		}
		binding.Use = use
	}
	if raw, ok := input.Raw.Get(); ok {
		binding.Raw = string(raw)
		if raw == apigen.UpdateSecretBindingBodyRawNone {
			binding.Raw = ""
		}
	}
	if env, ok := input.EnvVar.Get(); ok {
		envName = env
	}
	ShapeUse(binding, secret.Type, envName)
	if delegate, ok := input.Delegate.Get(); ok {
		if delegate && !binding.Delegate && binding.ParentID != "" {
			return nil, apperrors.NewStatusError(http.StatusBadRequest,
				"a binding handed on under a delegation may not delegate in turn: no chain grows from a discobox")
		}
		binding.Delegate = delegate
		if !delegate {
			binding.DelegateRaw = false
		}
	}
	if delegateRaw, ok := input.DelegateRaw.Get(); ok {
		binding.DelegateRaw = delegateRaw
	}
	if !binding.Use && !binding.Delegate {
		return nil, apperrors.NewStatusError(http.StatusBadRequest,
			"a binding for neither use nor delegation does nothing; remove it instead")
	}
	now := time.Now().UTC()
	ttl, setTTL := input.TtlSeconds.Get()
	if setTTL {
		if ttl < 0 {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, "a binding's lifetime is a number of seconds; 0 is forever")
		}
		if err := guardBindingTTL(secret, ttl); err != nil {
			return nil, err
		}
		binding.ExpiresAt = expiryAt(now, ttl)
	}
	if err := checkBindingShape(binding); err != nil {
		return nil, err
	}
	change := store.BindingChange{Actor: auth.ActorFromContext(ctx)}
	if err := s.store.Transaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		// Checked on the secret read locked here (#1171), as a create is.
		locked, err := shareBindingSecret(ctx, txStore, binding)
		if err != nil {
			return err
		}
		if err := checkRawBinding(binding, locked); err != nil {
			return err
		}
		// The parent is read locked here, so a person making it a sentinel
		// at the same moment either drops this child after it is written, or
		// is seen here and refuses it raw: never a raw child left standing
		// under a parent that no longer passes the value on raw.
		var parent *model.SecretBinding
		if binding.ParentID != "" {
			if parent, err = txStore.LockSecretBinding(ctx, projectID, binding.ParentID); err != nil {
				return apperrors.NotFound(err, "the delegate binding this was handed on under is gone")
			}
			if err := checkRawParent(binding, parent); err != nil {
				return err
			}
			if setTTL {
				if _, err := fitToParent(parent, ttl, true, now); err != nil {
					return err
				}
			}
		}
		if input.Routes != nil {
			if err := checkSecretPlaces(binding, locked, parent); err != nil {
				return err
			}
		}
		// A child's sentinel is held to its parent's routes as one of its
		// lists, so a change to a parent reaches its children's holders too.
		// A shortened parent shortens nothing on its own: its children keep
		// their expiry, and lapse with it when it lapses (ResolveBindings).
		children, err := txStore.ListSecretBindings(ctx, projectID, store.SecretBindingFilter{ParentID: binding.ID})
		if err != nil {
			return err
		}
		if err := txStore.UpdateSecretBinding(ctx, binding, change); err != nil {
			return bindingConflict(apperrors.NotFound(err, "secret binding not found"))
		}
		if previous.Delegate && !binding.Delegate {
			if _, err := txStore.DeleteChildBindings(ctx, projectID, binding.ID, false); err != nil {
				return err
			}
		}
		dropped, err := dropRawChildrenTx(ctx, txStore, binding)
		if err != nil {
			return err
		}
		return s.markBindingHolders(ctx, txStore, txDB, append(append([]model.SecretBinding{previous, *binding}, children...), dropped...)...)
	}); err != nil {
		return nil, err
	}
	binding.SecretName = secret.Name
	return binding, nil
}

// DeleteSecretBinding removes a binding and every binding handed on under it
// (ADR 26-10-27-880 §3), returning their IDs, the one asked for first.
func (s *Service) DeleteSecretBinding(ctx context.Context, projectID, bindingID string) ([]string, error) {
	if err := refuseSandboxPrincipal(ctx); err != nil {
		return nil, err
	}
	principal, _ := auth.PrincipalFromContext(ctx)
	var ids []string
	err := s.store.Transaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		binding, err := txStore.GetSecretBinding(ctx, projectID, bindingID)
		if err != nil {
			return apperrors.NotFound(err, "secret binding not found")
		}
		secret, err := txStore.GetSecret(ctx, projectID, binding.SecretID)
		if err != nil {
			return apperrors.NotFound(err, "secret not found")
		}
		if err := refuseSignInBinding(binding, secret); err != nil {
			return err
		}
		deleted, err := txStore.DeleteSecretBinding(ctx, projectID, bindingID, store.BindingChange{Actor: principal.Actor()})
		if err != nil {
			return apperrors.NotFound(err, "secret binding not found")
		}
		for _, binding := range deleted {
			ids = append(ids, binding.ID)
		}
		return s.markBindingHolders(ctx, txStore, txDB, deleted...)
	})
	return ids, err
}

// ListSecretBindingEvents reads a project's binding history, newest first.
func (s *Service) ListSecretBindingEvents(ctx context.Context, projectID string, query services.SecretBindingEventQuery) ([]model.SecretBindingEvent, error) {
	if _, err := s.store.GetProject(ctx, projectID); err != nil {
		return nil, apperrors.NotFound(err, "project not found")
	}
	filter := store.SecretBindingEventFilter{BindingID: strings.TrimSpace(query.BindingID), Since: query.Since, Limit: query.Limit}
	if ref := strings.TrimSpace(query.Secret); ref != "" {
		secret, err := s.lookupSecret(ctx, projectID, ref)
		if err != nil {
			return nil, err
		}
		filter.SecretID = secret.ID
	}
	events, err := s.store.ListSecretBindingEvents(ctx, projectID, filter)
	if err != nil {
		return nil, err
	}
	// An event written before its snapshot carried the secret's name takes
	// the name it has now.
	names := map[string]string{}
	for i := range events {
		if events[i].Binding.SecretName != "" {
			continue
		}
		name, ok := names[events[i].SecretID]
		if !ok {
			if secret, err := s.store.GetSecret(ctx, projectID, events[i].SecretID); err == nil {
				name = secret.Name
			}
			names[events[i].SecretID] = name
		}
		events[i].Binding.SecretName = name
	}
	return events, nil
}

// ListBoundSecrets resolves what applies at a target (ADR 26-10-27-880 §2):
// per variable the use binding on the narrowest level that has one, followed
// by each addition stacking on it (ADR 26-11-03-329 §2), and every live
// delegate binding, each with the route lists a request carrying it must
// pass; then the bindings that do not apply, with why: additions beside
// another secret or a raw value, and uses in a variable the discobox runs on.
func (s *Service) ListBoundSecrets(ctx context.Context, projectID, targetKind, target string) ([]services.BoundSecret, error) {
	if _, err := s.store.GetProject(ctx, projectID); err != nil {
		return nil, apperrors.NotFound(err, "project not found")
	}
	targetID, err := s.lookupTarget(ctx, projectID, targetKind, target)
	if err != nil {
		return nil, err
	}
	targets := store.BindingTargetsAt(projectID, targetKind, targetID)
	if targetKind == model.SecretBindingTargetSandbox {
		sandbox, err := s.store.GetSandbox(ctx, projectID, targetID)
		if err != nil {
			return nil, apperrors.NotFound(err, "sandbox not found")
		}
		targets = store.SandboxBindingTargets(sandbox)
	}
	effective, err := s.store.ResolveBindings(ctx, projectID, targets, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	var listed []store.EffectiveBinding
	for _, applied := range effective.Use {
		listed = append(listed, applied)
		listed = append(listed, applied.Additions...)
	}
	listed = append(listed, effective.Delegate...)
	var out []services.BoundSecret
	seen := map[string]int{}
	add := func(applied store.EffectiveBinding, notApplied string) {
		if at, ok := seen[applied.Binding.ID]; ok {
			// A delegate binding in a variable the discobox runs on is
			// listed once, delegating, with why its use does not apply.
			if notApplied != "" {
				out[at].NotApplied = notApplied
			}
			return
		}
		secret, err := s.store.GetSecret(ctx, projectID, applied.Binding.SecretID)
		if err != nil {
			return
		}
		seen[applied.Binding.ID] = len(out)
		out = append(out, services.BoundSecret{Binding: applied.Binding, SecretName: secret.Name,
			RouteLists: store.RouteLists(secret, &applied.Binding, applied.Parent),
			ExpiresAt:  store.BindingExpiry(&applied.Binding, applied.Parent),
			NotApplied: notApplied})
	}
	for _, applied := range listed {
		add(applied, "")
	}
	for _, unapplied := range effective.Unapplied {
		add(unapplied, unapplied.NotApplied)
	}
	return out, nil
}

// lookupTarget resolves a binding target named by name or ID to its ID. A
// project target is the project itself, and names nothing else.
func (s *Service) lookupTarget(ctx context.Context, projectID, kind, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	switch kind {
	case model.SecretBindingTargetProject:
		if ref != "" && ref != projectID {
			return "", apperrors.NewStatusError(http.StatusBadRequest, "a project binding is on its own project, and names no other target")
		}
		return projectID, nil
	case model.SecretBindingTargetHarnessConfig:
		if ref == "" {
			return "", apperrors.NewStatusError(http.StatusBadRequest, "a harness config binding names its harness config")
		}
		for _, lookup := range []func(context.Context, string, string) (*model.HarnessConfig, error){
			s.store.GetHarnessConfigBySlug, s.store.GetHarnessConfigByName, s.store.GetHarnessConfig,
		} {
			if config, err := lookup(ctx, projectID, ref); err == nil {
				return config.ID, nil
			} else if !errors.Is(err, store.ErrNotFound) {
				return "", err
			}
		}
		return "", apperrors.NewStatusError(http.StatusNotFound, fmt.Sprintf("harness config %s not found", ref))
	case model.SecretBindingTargetSandbox:
		if ref == "" {
			return "", apperrors.NewStatusError(http.StatusBadRequest, "a discobox binding names its discobox")
		}
		if sandbox, err := s.store.GetSandboxByName(ctx, projectID, ref); err == nil {
			return sandbox.ID, nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return "", err
		}
		sandbox, err := s.store.GetSandbox(ctx, projectID, ref)
		if err != nil {
			return "", apperrors.NotFound(err, fmt.Sprintf("discobox %s not found", ref))
		}
		return sandbox.ID, nil
	}
	return "", apperrors.NewStatusError(http.StatusBadRequest, "a binding's target is project, harnessConfig or sandbox")
}

// nameBindings fills in each binding's secret name.
func (s *Service) nameBindings(ctx context.Context, projectID string, bindings []model.SecretBinding) {
	names := map[string]string{}
	for i := range bindings {
		name, ok := names[bindings[i].SecretID]
		if !ok {
			if secret, err := s.store.GetSecret(ctx, projectID, bindings[i].SecretID); err == nil {
				name = secret.Name
			}
			names[bindings[i].SecretID] = name
		}
		bindings[i].SecretName = name
	}
}

// bindingConflict turns a uniqueness constraint on bindings into an answer.
func bindingConflict(err error) error {
	if err == nil || !isUniqueViolation(err) {
		return apperrors.NotFound(err, "the binding's target was not found")
	}
	return apperrors.NewStatusError(http.StatusConflict,
		"that target already has a plain binding for this variable, or already delegates this secret; change or remove that one")
}

// SandboxBindings are the bindings a discobox is created with, built and
// checked but not yet stored: they are stored in the transaction that stores
// the discobox (StoreSandboxBindingsTx), so a create whose bindings cannot all
// be made creates nothing.
type SandboxBindings struct {
	Bindings []*model.SecretBinding
	// Parents are, when a discobox makes them, the delegate bindings each may
	// be handed on under, by index, longest-lived first; nil when a person
	// makes them.
	Parents [][]model.SecretBinding
	// Grantor is the discobox making them, when one is.
	Grantor string
	// Actor is who the events record.
	Actor string
	// named records, by index, whether the lifetime was named.
	named []bool
	ttls  []int64
}

// PrepareSandboxBindings checks the bindings a discobox is being created with
// (ADR 26-10-27-880 §5) and builds them on it. A person may bind any secret,
// for use or delegation. A discobox may bind on the discoboxes it creates only
// what it was delegated, for use alone: each is handed on under a live
// delegate binding covering it of the same secret, and a lifetime it did not
// name is fitted to that.
func (s *Service) PrepareSandboxBindings(ctx context.Context, projectID string, sandbox *model.Sandbox, requested []apimodel.SandboxBindingInput) (SandboxBindings, error) {
	var out SandboxBindings
	if len(requested) == 0 {
		return out, nil
	}
	principal, _ := auth.PrincipalFromContext(ctx)
	out.Actor = principal.Actor()
	byDiscobox := principal.Type == auth.PrincipalTypeSandbox
	if byDiscobox {
		out.Grantor = principal.SandboxID
	}
	bound := map[model.UseSlot]bool{}
	delegated := map[string]bool{}
	for _, in := range requested {
		delegate := in.Delegate.Or(false)
		binding := &model.SecretBinding{
			ProjectID:  projectID,
			TargetKind: model.SecretBindingTargetSandbox,
			TargetID:   sandbox.ID,
			Use:        in.Use.Or(!delegate),
			Delegate:   delegate,
			Raw:        string(in.Raw.Or("")),
			CreatedBy:  out.Actor,
		}
		var err error
		if binding.Routes, err = routesFrom(in.Routes); err != nil {
			return SandboxBindings{}, err
		}
		var secret *model.Secret
		var parents []model.SecretBinding
		if byDiscobox {
			if binding.Delegate {
				return SandboxBindings{}, apperrors.NewStatusError(http.StatusForbidden,
					"a discobox never delegates: handing on the power to hand on is a person's")
			}
			if parents, secret, err = s.delegationsFor(ctx, projectID, principal.SandboxID, strings.TrimSpace(in.Secret)); err != nil {
				return SandboxBindings{}, err
			}
			binding.ParentID = parents[0].ID
		} else if secret, err = s.lookupSecret(ctx, projectID, in.Secret); err != nil {
			return SandboxBindings{}, err
		}
		binding.SecretID, binding.SecretName = secret.ID, secret.Name
		if err := ShapeChecked(binding, secret, in.EnvVar.Or("")); err != nil {
			return SandboxBindings{}, err
		}
		if err := checkSecretPlaces(binding, secret, nil); err != nil {
			return SandboxBindings{}, err
		}
		if binding.Use {
			if bound[binding.UseSlot()] {
				if binding.SSHIdentity {
					return SandboxBindings{}, apperrors.NewStatusError(http.StatusBadRequest,
						fmt.Sprintf("%s is given twice as an SSH identity", secret.Name))
				}
				return SandboxBindings{}, apperrors.NewStatusError(http.StatusBadRequest,
					fmt.Sprintf("%s is given two credentials; one environment variable carries one", binding.EnvName))
			}
			bound[binding.UseSlot()] = true
		}
		if binding.Delegate {
			if delegated[secret.ID] {
				return SandboxBindings{}, apperrors.NewStatusError(http.StatusBadRequest,
					fmt.Sprintf("%s is delegated twice", secret.Name))
			}
			delegated[secret.ID] = true
		}
		ttl, named := in.TtlSeconds.Get()
		if !named {
			ttl = secret.MaxBindingTTL
		}
		if ttl < 0 {
			return SandboxBindings{}, apperrors.NewStatusError(http.StatusBadRequest, "a binding's lifetime is a number of seconds; 0 is forever")
		}
		if !byDiscobox || named {
			if err := guardBindingTTL(secret, ttl); err != nil {
				if byDiscobox {
					return SandboxBindings{}, apperrors.NewStatusError(http.StatusForbidden, "the requested lifetime exceeds the secret's limit")
				}
				return SandboxBindings{}, err
			}
		}
		out.Bindings = append(out.Bindings, binding)
		out.Parents = append(out.Parents, parents)
		out.named = append(out.named, named)
		out.ttls = append(out.ttls, ttl)
	}
	return out, nil
}

// StoreSandboxBindingsTx stores the bindings a create gives the new
// discobox, in the transaction that stores it. Made by a discobox, each is
// held again to a delegate binding still covering it, and its lifetime fitted
// to it then: a delegate binding removed since the bindings were prepared
// refuses the create, which then creates nothing.
func StoreSandboxBindingsTx(ctx context.Context, txStore *store.Store, prepared SandboxBindings) error {
	now := time.Now().UTC()
	// Every secret is locked once, in ID order, before any binding is
	// checked or stored: a harness writer holds several FOR UPDATE in that
	// order too, so none waits on another in the opposite order. A
	// discobox's are locked FOR UPDATE after its handoff's sandboxes, as
	// fitDelegation locks them again below; a person's FOR SHARE after the
	// target, and checked again on that row, since PrepareSandboxBindings
	// read it before this transaction (#1171).
	order := make([]*model.SecretBinding, 0, len(prepared.Bindings))
	for _, binding := range prepared.Bindings {
		if !slices.ContainsFunc(order, func(b *model.SecretBinding) bool { return b.SecretID == binding.SecretID }) {
			order = append(order, binding)
		}
	}
	slices.SortFunc(order, func(a, b *model.SecretBinding) int { return strings.Compare(a.SecretID, b.SecretID) })
	if prepared.Grantor != "" && len(order) > 0 {
		if err := lockHandoff(ctx, txStore, order[0].ProjectID, prepared.Grantor, order[0].TargetID); err != nil {
			return err
		}
	}
	locked := map[string]*model.Secret{}
	for _, binding := range order {
		var secret *model.Secret
		var err error
		if prepared.Grantor != "" {
			secret, err = txStore.LockSecret(ctx, binding.ProjectID, binding.SecretID)
		} else {
			secret, err = txStore.ShareBindingSecret(ctx, binding.ProjectID, binding.SecretID, binding.TargetKind, binding.TargetID)
		}
		if err != nil {
			return apperrors.NotFound(err, "the binding's secret or target was not found")
		}
		locked[secret.ID] = secret
	}
	for i, binding := range prepared.Bindings {
		ttl := prepared.ttls[i]
		if prepared.Grantor != "" {
			if err := lockHandoff(ctx, txStore, binding.ProjectID, prepared.Grantor, binding.TargetID); err != nil {
				return err
			}
			if err := binding.BeforeCreate(nil); err != nil {
				return err
			}
			_, fitted, err := fitDelegation(ctx, txStore, prepared.Grantor, binding, prepared.Parents[i], ttl, prepared.named[i])
			if err != nil {
				return err
			}
			ttl = fitted
		}
		if prepared.Grantor == "" {
			secret := locked[binding.SecretID]
			if err := checkRawBinding(binding, secret); err != nil {
				return err
			}
			if err := checkSecretPlaces(binding, secret, nil); err != nil {
				return err
			}
			binding.ExpiresAt = expiryAt(now, ttl)
		}
		if err := txStore.CreateSecretBinding(ctx, binding, store.BindingChange{Actor: prepared.Actor}); err != nil {
			return bindingConflict(err)
		}
	}
	return nil
}
