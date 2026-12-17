package harnessconfigs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"

	"github.com/discobox-ai/discobox/pkg/harnesscapture"
	"github.com/discobox-ai/discobox/pkg/hostscope"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/sandboxagentclient"
	"github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
	"github.com/discobox-ai/x/id"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func captureConflict() error {
	return apperrors.NewStatusError(http.StatusConflict, "harness assignment or candidate no longer matches; capture the local configuration again")
}

func captureDefinitionConflict() error {
	return apperrors.NewStatusError(http.StatusConflict, "harness definition changed; upgrade or recreate the sandbox and capture the local configuration again")
}

// captureRequest never includes the agent's error body in an error: capture is
// a credential-bearing transport and even a malformed response is private.
func (s *Service) captureRequest(ctx context.Context, projectID, sandboxID, method, suffix string, input, output any) error {
	if principal, _ := auth.PrincipalFromContext(ctx); !principal.Person() {
		return apperrors.NewStatusError(http.StatusForbidden, "authenticated user is required")
	}
	if s.sandboxes == nil {
		return apperrors.NewStatusError(http.StatusServiceUnavailable, "sandbox runtime unavailable")
	}
	scope := harnesscapture.ScopeWrite
	if method == http.MethodGet {
		scope = harnesscapture.ScopeRead
	} else if suffix == "/harness-config-capture" {
		scope = harnesscapture.ScopeCapture
	}
	use := services.SandboxAction("save harness configuration")
	if method == http.MethodGet {
		// The console reads previews automatically. Observation must not undo
		// a stop that raced the listing, or repair a box just to show an offer.
		use = services.SandboxObserve
	}
	lease, box, err := s.sandboxes.AcquireSandboxHTTPClient(ctx, projectID, sandboxID, []string{scope}, use)
	if err != nil {
		return err
	}
	defer lease.Release()
	return s.sendCaptureRequest(ctx, projectID, sandboxID, method, suffix, input, output, lease, box)
}

func (s *Service) sendCaptureRequest(ctx context.Context, projectID, sandboxID, method, suffix string, input, output any, lease *services.HTTPClientLease, box *model.Sandbox) error {
	payload, err := json.Marshal(input)
	if err != nil {
		return err
	}
	target, err := sandboxagentclient.TargetURL(lease.BaseURL, box.ProjectID, box.PoolID, box.ID, suffix)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, target.String(), bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := sandboxagentclient.HTTPClient(lease).Do(req)
	if err != nil {
		return apperrors.NewStatusError(http.StatusBadGateway, "harness capture transport failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusPreconditionFailed {
		return captureDefinitionConflict()
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return apperrors.NewStatusError(resp.StatusCode, "harness capture request was refused")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, harnesscapture.MaxBytes+1))
	if err != nil || len(data) > harnesscapture.MaxBytes {
		return apperrors.NewStatusError(http.StatusBadGateway, "invalid harness capture response")
	}
	if err := json.Unmarshal(data, output); err != nil {
		return apperrors.NewStatusError(http.StatusBadGateway, "invalid harness capture response")
	}
	if preview, ok := output.(*harnesscapture.Preview); ok {
		if err := s.validateCapturePreview(ctx, projectID, sandboxID, preview); err != nil {
			return err
		}
		if err := s.describeCaptureLifetimes(ctx, projectID, sandboxID, preview); err != nil {
			return err
		}
		return s.describeCapturePreview(ctx, projectID, sandboxID, preview)
	}
	return nil
}

// describeCaptureLifetimes says, on a pending preview, how long a save would
// keep each login bound (loginTarget). A sandbox's own claim is dropped.
func (s *Service) describeCaptureLifetimes(ctx context.Context, projectID, sandboxID string, p *harnesscapture.Preview) error {
	for i := range p.Credentials {
		p.Credentials[i].BindingTTLSeconds = nil
	}
	if p.State != "pending" || len(p.Credentials) == 0 {
		return nil
	}
	box, err := s.store.GetSandbox(ctx, projectID, sandboxID)
	if err != nil {
		return err
	}
	if box.HarnessConfigID == nil {
		return captureConflict()
	}
	cfg, err := s.store.GetHarnessConfig(ctx, projectID, *box.HarnessConfigID)
	if err != nil {
		return err
	}
	bindings, err := s.store.ListTargetUseBindings(ctx, projectID, model.SecretBindingTargetHarnessConfig, cfg.ID)
	if err != nil {
		return err
	}
	// Read once: the box chose how many credentials the preview lists.
	saved, err := savedLogins(ctx, s.store, cfg)
	if err != nil {
		return err
	}
	for i := range p.Credentials {
		_, limit := loginTarget(cfg, bindings, saved, p.Credentials[i].EnvName)
		p.Credentials[i].BindingTTLSeconds = &limit
	}
	return nil
}

// boundSecret is the secret the harness config's binding of envName delivers,
// empty when it binds none, and whether the config owns it.
func boundSecret(cfg *model.HarnessConfig, bindings []model.SecretBinding, envName string) (string, bool) {
	var secretID string
	for _, binding := range bindings {
		if binding.EnvName == envName {
			secretID = binding.SecretID
		}
	}
	return secretID, slices.Contains(cfg.ConfiguredSecretIDs, secretID)
}

// savedLogin is one secret the config's saves made, and whether anything at
// all is bound to it.
type savedLogin struct {
	secret *model.Secret
	bound  bool
}

// savedLogins reads the config's saved secrets that still exist, oldest first.
func savedLogins(ctx context.Context, st *store.Store, cfg *model.HarnessConfig) ([]savedLogin, error) {
	var saved []savedLogin
	for _, secretID := range cfg.ConfiguredSecretIDs {
		secret, err := st.GetSecret(ctx, cfg.ProjectID, secretID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		held, err := st.ListSecretBindings(ctx, cfg.ProjectID, store.SecretBindingFilter{SecretID: secretID})
		if err != nil {
			return nil, err
		}
		saved = append(saved, savedLogin{secret: secret, bound: len(held) > 0})
	}
	return saved, nil
}

// loginTarget is where a save puts envName's new login: the secret it writes
// in place, empty when it makes one, and that secret's binding limit, which is
// the lifetime of the binding the save writes (0 is forever).
//
// The secret is the config's own bound there; else the newest login the config
// saved for the variable, if nothing at all is bound to it, as after a limited
// binding lapsed, so writing it hands the new token to nobody else. A new
// secret starts with the shortest limit on any login saved for the variable,
// so no save forgets a limit a person set.
func loginTarget(cfg *model.HarnessConfig, bindings []model.SecretBinding, saved []savedLogin, envName string) (string, int64) {
	if secretID, owned := boundSecret(cfg, bindings, envName); owned {
		for _, login := range saved {
			if login.secret.ID == secretID {
				return secretID, login.secret.MaxBindingTTL
			}
		}
	}
	var shortest int64
	newest := true
	for _, login := range slices.Backward(saved) {
		if login.secret.SavedEnvName != envName {
			continue
		}
		if newest && !login.bound {
			return login.secret.ID, login.secret.MaxBindingTTL
		}
		newest = false
		if limit := login.secret.MaxBindingTTL; limit > 0 && (shortest == 0 || limit < shortest) {
			shortest = limit
		}
	}
	return "", shortest
}

// describeCapturePreview sets each change's before and after from the stored
// configuration, so a client can show what a save changes rather than only
// what it writes. Previous is the file a box is given at the path now: a
// person's override over the saved file over the bundle's, at the current
// revision, whatever the sandbox was delivered. A save writes the saved set
// only (ADR 26-11-04-711 §2), so at a path a person overrode the change is
// Shadowed: it is kept, and boxes go on being given the override. A removal's
// after is what boxes are given once the saved file is gone (fileBeneath).
// Nothing here is applied.
func (s *Service) describeCapturePreview(ctx context.Context, projectID, sandboxID string, p *harnesscapture.Preview) error {
	if len(p.Files) == 0 {
		return nil
	}
	box, err := s.store.GetSandbox(ctx, projectID, sandboxID)
	if err != nil {
		return err
	}
	if box.HarnessConfigID == nil {
		return captureConflict()
	}
	cfg, err := s.store.GetHarnessConfig(ctx, projectID, *box.HarnessConfigID)
	if err != nil {
		return err
	}
	current, err := s.store.CaptureBaseline(ctx, projectID, cfg.ID)
	if err != nil {
		return err
	}
	visible := p.Files[:0]
	for i := range p.Files {
		change := &p.Files[i]
		change.Previous = nil
		if n := slices.IndexFunc(current.Files, func(f harnesscapture.File) bool { return f.Path == change.Path }); n >= 0 {
			previous := current.Files[n]
			change.Previous = &previous
		}
		change.Shadowed = slices.ContainsFunc(cfg.FileOverrides, func(f model.HarnessConfigFile) bool { return f.Path == change.Path })
		if change.Remove {
			change.File = nil
			if f, ok := fileBeneath(cfg, change.Path); ok {
				change.File = &harnesscapture.File{Path: f.Path, Content: f.Content, CreateOnly: f.CreateOnly}
			}
		}
		// Compare the set a save owns at overridden paths: an equal visible
		// override must not hide a real change to the saved file beneath it.
		before, after := change.Previous, change.File
		if change.Shadowed {
			before = nil
			for _, set := range [][]model.HarnessConfigFile{cfg.Files, cfg.ConfiguredFiles} {
				if n := slices.IndexFunc(set, func(f model.HarnessConfigFile) bool { return f.Path == change.Path }); n >= 0 {
					f := set[n]
					before = &harnesscapture.File{Path: f.Path, Content: f.Content, CreateOnly: f.CreateOnly}
				}
			}
			if change.Remove {
				after = nil
				if n := slices.IndexFunc(cfg.Files, func(f model.HarnessConfigFile) bool { return f.Path == change.Path }); n >= 0 {
					f := cfg.Files[n]
					after = &harnesscapture.File{Path: f.Path, Content: f.Content, CreateOnly: f.CreateOnly}
				}
			}
		}
		if !captureFilesEqual(before, after) {
			visible = append(visible, *change)
		}
	}
	p.Files = visible
	return nil
}

// captureFilesEqual ignores JSON layout, as exporters serialize settings
// rather than preserving the bundle's formatting. Compact JSON preserves exact
// numeric values and key order, matching the client's empty-diff comparison.
// File presence and create-only behavior matter even with no textual diff.
func captureFilesEqual(a, b *harnesscapture.File) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.CreateOnly != b.CreateOnly {
		return false
	}
	if a.Content == b.Content {
		return true
	}
	var left, right bytes.Buffer
	if json.Compact(&left, []byte(a.Content)) != nil || json.Compact(&right, []byte(b.Content)) != nil {
		return false
	}
	return bytes.Equal(left.Bytes(), right.Bytes())
}

// fileBeneath is what a box is given at path once a save-back removal takes
// the saved file out: a person's override, which a save never touches, else
// the bundle's file.
func fileBeneath(cfg *model.HarnessConfig, path string) (model.HarnessConfigFile, bool) {
	at := func(f model.HarnessConfigFile) bool { return f.Path == path }
	for _, set := range [][]model.HarnessConfigFile{cfg.FileOverrides, cfg.Files} {
		if n := slices.IndexFunc(set, at); n >= 0 {
			return set[n], true
		}
	}
	return model.HarnessConfigFile{}, false
}

func (s *Service) GetSandboxHarnessConfigChanges(ctx context.Context, p, b string) (harnesscapture.Preview, error) {
	var out harnesscapture.Preview
	err := s.captureRequest(ctx, p, b, http.MethodGet, "/harness-config-changes", nil, &out)
	return out, err
}
func (s *Service) DiscardSandboxHarnessConfigChanges(ctx context.Context, p, b string, r harnesscapture.CandidateRequest) (harnesscapture.Preview, error) {
	var out harnesscapture.Preview
	err := s.captureRequest(ctx, p, b, http.MethodPost, "/harness-config-changes/discard", r, &out)
	return out, err
}
func (s *Service) ReconsiderSandboxHarnessConfigChanges(ctx context.Context, p, b string, r harnesscapture.Selection) (harnesscapture.Preview, error) {
	var out harnesscapture.Preview
	box, err := s.store.GetSandbox(ctx, p, b)
	if err != nil {
		return out, err
	}
	if box.HarnessConfigID == nil {
		return out, captureConflict()
	}
	baseline, err := s.store.CaptureBaseline(ctx, p, *box.HarnessConfigID)
	if err != nil {
		return out, err
	}
	err = s.captureRequest(ctx, p, b, http.MethodPost, "/harness-config-reconsider", harnesscapture.Reconsideration{Selection: r, Current: baseline}, &out)
	return out, err
}
func (s *Service) SaveSandboxHarnessConfigChanges(ctx context.Context, p, b string, r harnesscapture.CandidateRequest) (harnesscapture.SaveResult, error) {
	// Saving changes the project's harness.
	if principal, _ := auth.PrincipalFromContext(ctx); !principal.Person() || principal.Lacks(model.ProjectRoleAdmin) {
		return harnesscapture.SaveResult{}, apperrors.NewStatusError(http.StatusForbidden, "saving a harness change takes a person who is project_admin")
	}
	box, err := s.store.GetSandbox(ctx, p, b)
	if err != nil {
		return harnesscapture.SaveResult{}, err
	}
	if box.HarnessConfigID == nil {
		return harnesscapture.SaveResult{}, captureConflict()
	}
	configID := *box.HarnessConfigID
	receipt, err := s.store.GetHarnessCaptureReceipt(ctx, p, b, configID, r.CandidateID)
	if errors.Is(err, store.ErrNotFound) {
		var candidate harnesscapture.Candidate
		if err = s.captureRequest(ctx, p, b, http.MethodPost, "/harness-config-capture", harnesscapture.CandidateRequest{CandidateID: r.CandidateID}, &candidate); err != nil {
			return harnesscapture.SaveResult{}, err
		}
		if candidate.ID != r.CandidateID || candidate.ID == "" {
			return harnesscapture.SaveResult{}, captureConflict()
		}
		receipt, err = s.commitCapture(ctx, p, b, configID, candidate)
	}
	if err != nil {
		return harnesscapture.SaveResult{}, err
	}
	result := harnesscapture.SaveResult{CandidateID: r.CandidateID, HarnessConfigID: configID, ConfigRevision: receipt.Baseline.ConfigRevision, State: "saved"}
	state, ackErr := s.deliverCaptureAcknowledgment(ctx, receipt)
	if ackErr != nil {
		result.State = "saved-handoff-pending"
	} else {
		result.State = state
	}

	return result, nil
}

func (s *Service) commitCapture(ctx context.Context, p, b, configID string, c harnesscapture.Candidate) (*model.HarnessCaptureReceipt, error) {
	var receipt *model.HarnessCaptureReceipt
	err := s.store.Transaction(ctx, func(tx *store.Store, db *gorm.DB) error {
		// Serialize writes against current rows. Saving applies the chosen patch
		// even when config edits or credential renewals followed its capture.
		if err := tx.LockHarnessConfig(ctx, p, configID); err != nil {
			return err
		}
		if previous, err := tx.GetHarnessCaptureReceipt(ctx, p, b, configID, c.ID); err == nil {
			receipt = previous
			return nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		cfg, err := tx.GetHarnessConfig(ctx, p, configID)
		if err != nil {
			return err
		}
		box, err := tx.GetSandbox(ctx, p, b)
		if err != nil {
			return err
		}
		if box.HarnessConfigID == nil || *box.HarnessConfigID != configID {
			return captureConflict()
		}
		bindings, err := tx.ListTargetUseBindings(ctx, p, model.SecretBindingTargetHarnessConfig, configID)
		if err != nil {
			return err
		}
		// Every secret bound here or saved here, locked in ID order: a person's binding
		// write and a sync of configured routes lock secrets in that order
		// too, so none waits on another in the opposite order.
		secretIDs := make([]string, 0, len(bindings))
		for _, binding := range bindings {
			secretIDs = append(secretIDs, binding.SecretID)
		}
		// A save may write a saved login nothing is bound to; holding its lock
		// keeps it that way until the save commits.
		secretIDs = append(secretIDs, cfg.ConfiguredSecretIDs...)
		slices.Sort(secretIDs)
		for _, secretID := range slices.Compact(secretIDs) {
			var sec model.Secret
			err := db.Clauses(clause.Locking{Strength: "UPDATE"}).Where("project_id = ? AND id = ?", p, secretID).First(&sec).Error
			// A person may have deleted a secret the config saved.
			if errors.Is(err, gorm.ErrRecordNotFound) && slices.Contains(cfg.ConfiguredSecretIDs, secretID) {
				continue
			}
			if err != nil {
				return err
			}
		}
		if c.Baseline.ManifestDigest != cfg.ManifestDigest {
			return captureDefinitionConflict()
		}
		if c.Baseline.HarnessConfigID != configID {
			return captureConflict()
		}
		if cfg.SaveBack == nil {
			return apperrors.NewStatusError(http.StatusBadRequest, "harness does not support configuration capture")
		}
		if err := cfg.SaveBack.ValidateCandidate(c); err != nil {
			return apperrors.NewStatusError(http.StatusBadRequest, "invalid harness configuration candidate")
		}
		files := make([]harnesscapture.File, 0, len(c.Files))
		for _, change := range c.Files {
			if change.File != nil {
				files = append(files, *change.File)
			}
		}
		references, err := cfg.SaveBack.ReferencedSecrets(files)
		if err != nil {
			return apperrors.NewStatusError(http.StatusBadRequest, "invalid credential template")
		}
		available := map[string]bool{}
		for _, binding := range bindings {
			available[binding.EnvName] = true
		}
		for _, credential := range c.Credentials {
			if !credential.Keep {
				available[credential.EnvName] = true
			}
		}
		for _, env := range references {
			if !available[env] {
				return apperrors.NewStatusError(http.StatusBadRequest, "credential template references an unbound secret")
			}
		}
		// A sign-in made from a client wins over a login saved from a box
		// (ADR 26-12-15-359 §3): none is saved for a variable a sign-in
		// covers. The config's lock keeps a sign-in from landing meanwhile.
		signIns, err := tx.ListSignIns(ctx, p, configID)
		if err != nil {
			return err
		}
		for _, env := range signedInVariables(cfg, bindings, signIns) {
			for _, credential := range c.Credentials {
				if !credential.Keep && cfg.SignInCovers(env, credential.EnvName) {
					return apperrors.NewStatusError(http.StatusConflict, fmt.Sprintf(
						"%s is signed in from a client, so a login made in a discobox is not saved for %s; sign out of it on the harness config first", env, credential.EnvName))
				}
			}
		}
		// The config and secret rows remain locked. Every write below rolls back
		// together if validation or delivery preparation fails.
		//
		// A save patches the saved set at every path and never a person's
		// override (ADR 26-11-04-711 §2): what a box wrote stays what a plain
		// reset takes back, and at a path an override holds it is shadowed.
		for _, change := range c.Files {
			index := slices.IndexFunc(cfg.ConfiguredFiles, func(f model.HarnessConfigFile) bool { return f.Path == change.Path })
			if change.Remove {
				if index >= 0 {
					cfg.ConfiguredFiles = slices.Delete(cfg.ConfiguredFiles, index, index+1)
				}
				continue
			}
			f := change.File
			file := model.HarnessConfigFile{Path: f.Path, Content: f.Content, CreateOnly: f.CreateOnly}
			if index >= 0 {
				cfg.ConfiguredFiles[index] = file
			} else {
				cfg.ConfiguredFiles = append(cfg.ConfiguredFiles, file)
			}
		}
		for _, credential := range c.Credentials {
			if err := s.applyCapturedCredential(ctx, tx, db, cfg, bindings, credential); err != nil {
				return err
			}
		}
		if err := s.syncConfiguredSecretRoutes(ctx, tx, db, cfg); err != nil {
			return err
		}

		if err := tx.UpdateHarnessConfig(ctx, cfg); err != nil {
			return err
		}
		baseline, err := tx.CaptureBaseline(ctx, p, configID)
		if err != nil {
			return err
		}
		// The sandboxes running the config were marked by each binding
		// written; the one that saved is given what they deliver now, so its
		// acknowledgment carries their sentinels.
		if s.sandboxes != nil {
			if err := s.sandboxes.MaterializeSandboxSecretsTx(ctx, tx, p, b); err != nil {
				return err
			}
		}
		receipt = &model.HarnessCaptureReceipt{ProjectID: p, SandboxID: b, HarnessConfigID: configID, CandidateID: c.ID, Baseline: baseline}
		if err := tx.CreateHarnessCaptureReceipt(ctx, receipt); err != nil {
			return err
		}
		if s.dirtier == nil {
			return errors.New("harness capture requires the reconcile engine")
		}
		return s.dirtier.MarkDirtyTx(ctx, db, HarnessConfigResourceType, configID)
	})
	return receipt, err
}

func (s *Service) applyCapturedCredential(ctx context.Context, tx *store.Store, db *gorm.DB, cfg *model.HarnessConfig, bindings []model.SecretBinding, c harnesscapture.Credential) error {
	provider, ok := cfg.SaveBack.Provider(c.Provider, c.EnvName)
	if !ok {
		return captureConflict()
	}
	// Where the value renews is the bundle's to say, so whose address it is is
	// whoever named the bundle, not whoever signed in (ADR 26-12-14-049 §5).
	ctx = model.AsServerWork(ctx)
	if cfg.PersonSet {
		ctx = model.WithPersonWrite(ctx)
	}
	if c.Keep {
		if existingID, _ := boundSecret(cfg, bindings, c.EnvName); existingID == "" {
			return apperrors.NewStatusError(http.StatusConflict, "credential binding no longer exists; capture the local configuration again")
		}
		return nil
	}
	if provider.ManualRoutes != "" {
		return apperrors.NewStatusError(http.StatusBadRequest, "this provider requires explicit endpoint routes; create a secret with those routes and bind it to the harness config")
	}
	var value model.SecretValue
	if err := json.Unmarshal(c.Value, &value); err != nil {
		return apperrors.NewStatusError(http.StatusBadRequest, "invalid credential value")
	}
	// Including a copied sentinel that the originating sandbox does not own.
	if err := refuseSentinels(db, cfg.ProjectID, value.Token, value.RefreshToken); err != nil {
		return err
	}
	if c.Type == "oauth" {
		if provider.OAuth == nil {
			return captureConflict()
		}
		value.TokenURL = provider.OAuth.TokenURL
		value.ClientID = provider.OAuth.ClientID
		value.TokenRequestEncoding = provider.OAuth.Encoding
	}
	//nolint:gosec // Credential bytes go directly to the sealing store, never to clients or logs.
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	saved, err := savedLogins(ctx, tx, cfg)
	if err != nil {
		return err
	}
	existingID, limit := loginTarget(cfg, bindings, saved, c.EnvName)
	owned := existingID != ""
	scoped := *s
	scoped.store = tx
	var secret *model.Secret
	if owned {
		// Locked, as its routes are written back and judge what they strand.
		secret, err = tx.LockSecret(ctx, cfg.ProjectID, existingID)
		if err != nil {
			return err
		}
	} else {
		newID, err := id.New(id.PrefixSecret)
		if err != nil {
			return err
		}
		name, err := scoped.freeSecretName(ctx, cfg, c.EnvName)
		if err != nil {
			return err
		}
		secret = &model.Secret{ID: newID, ProjectID: cfg.ProjectID, Name: name, MaxBindingTTL: limit}
	}
	secret.SavedEnvName = c.EnvName
	secret.Type = c.Type
	secret.EncryptedValue = raw
	// A different login saved over this one is not labeled with the old
	// account and plan (ADR 26-11-19-219 §3); the same token saved again keeps
	// them.
	if _, replaced, err := tx.SecretValueReplaced(ctx, secret); err != nil {
		return err
	} else if replaced {
		secret.Account, secret.Plan = "", ""
	}
	// Registered policy initializes a new secret and independently narrows an
	// existing one, preserving all prior denials (ADR 26-11-04-772). Old
	// third-party metadata without routes keeps its explicit host/anywhere
	// fallback; built-ins must declare policy or refuse automatic capture.
	routes := make([]model.SecretRoute, 0, len(provider.CredentialRoutes(c.Type)))
	for _, route := range provider.CredentialRoutes(c.Type) {
		routes = append(routes, model.SecretRoute(route))
	}
	if len(routes) == 0 && !owned {
		routes = configuredRoutes(cfg, c.EnvName, hostscope.Normalize(provider.Host))
	}
	routesChanged := false
	prior := *secret
	if len(routes) > 0 {
		if owned {
			routesChanged, err = secret.RestrictRoutes(routes)
		} else {
			routesChanged, err = secret.ReplaceRoutes(routes)
		}
		if err != nil {
			return apperrors.NewStatusError(http.StatusBadRequest, "invalid credential routes")
		}
	}
	if owned {
		// A login saved over the one stored keeps its secret, binding and
		// sentinel, so every discobox holding it — this one included — is
		// marked: its pool is sent the value's new generation and drops the
		// value it holds, which would otherwise be what the next request
		// spends (#1022).
		generation := secret.ValueGeneration()
		if err := tx.UpdateSecret(ctx, secret); err != nil {
			return err
		}
		if routesChanged {
			if err := s.removeStrandedBindingsTx(ctx, tx, db, &prior, secret, "the routes a saved "+c.Provider+" login declares"); err != nil {
				return err
			}
		}
		if (routesChanged || secret.ValueGeneration() != generation) && s.sandboxes != nil {
			if err := s.sandboxes.MarkSecretHoldersDirtyTx(ctx, tx, db, cfg.ProjectID, secret.ID); err != nil {
				return err
			}
		}
	} else {
		if err := tx.CreateSecret(ctx, secret); err != nil {
			return err
		}
		cfg.ConfiguredSecretIDs = append(cfg.ConfiguredSecretIDs, secret.ID)
	}
	return s.bindHarnessSecret(ctx, tx, db, cfg, c.EnvName, secret)
}

// A preview crosses the same untrusted boundary as a candidate. Validate file
// contents before returning them and replace free-form exporter diagnostics;
// an exporter must not turn its error text into a credential disclosure.
func (s *Service) validateCapturePreview(ctx context.Context, projectID, sandboxID string, p *harnesscapture.Preview) error {
	box, err := s.store.GetSandbox(ctx, projectID, sandboxID)
	if err != nil {
		return err
	}
	if box.HarnessConfigID == nil {
		return captureConflict()
	}
	cfg, err := s.store.GetHarnessConfig(ctx, projectID, *box.HarnessConfigID)
	if err != nil {
		return err
	}
	invalid := func() error {
		return apperrors.NewStatusError(http.StatusBadGateway, "invalid harness configuration preview")
	}
	if cfg.SaveBack == nil {
		if len(p.Files) > 0 || len(p.Credentials) > 0 {
			return invalid()
		}
	} else {
		files := []harnesscapture.File{}
		for _, change := range p.Files {
			if change.File != nil {
				if change.File.Path != change.Path || change.Remove {
					return invalid()
				}
				files = append(files, *change.File)
			} else if !change.Remove {
				return invalid()
			}
		}
		if err := cfg.SaveBack.ValidateFiles(files); err != nil {
			return invalid()
		}
		for _, credential := range p.Credentials {
			provider, ok := cfg.SaveBack.Provider(credential.Provider, credential.EnvName)
			if !ok || !slices.Contains(provider.Types, credential.Type) {
				return invalid()
			}
		}

	}
	if p.State == "superseded" {
		p.Diagnostics = []harnesscapture.Diagnostic{{Code: "capture-superseded", Message: "Saved credentials or harness delivery changed remotely; refresh the sandbox delivery and log in again."}}
		return nil
	}
	for i := range p.Diagnostics {
		original := p.Diagnostics[i]
		diagnostic := harnesscapture.Diagnostic{Code: "capture-warning", Message: "The harness reported unsupported local configuration; inspect it locally."}
		// Only registered paths and fixed messages cross this boundary. A
		// harness's free-form error or invented path may contain a credential.
		if cfg.SaveBack != nil && (slices.Contains(cfg.SaveBack.Watch, original.Path) || slices.Contains(cfg.SaveBack.CredentialFiles, original.Path)) {
			diagnostic.Path = original.Path
		}
		switch original.Code {
		case "partial":
			diagnostic.Code = "capture-incomplete"
			diagnostic.Message = "Configuration is incomplete, unreadable, or invalid. Check the local file; it has been retained unchanged."
		case "endpoint-policy":
			diagnostic.Code = "capture-endpoint-policy"
			diagnostic.Message = "This login needs explicit endpoint routes. Create a secret with those routes and bind it to the harness config; the local login has been retained unchanged."
		case "unsupported":
			diagnostic.Code = "capture-unsupported"
			diagnostic.Message = "The harness cannot export this configuration or login format. Check the local file; it has been retained unchanged."
		}
		p.Diagnostics[i] = diagnostic
	}
	return nil
}
