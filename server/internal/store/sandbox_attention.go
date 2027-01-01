package store

import (
	"cmp"
	"context"
	"slices"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// What raises a console band on a sandbox, besides its own row (ADR
// 26-12-02-358): the approval requests it filed that wait on a person, and
// the refused credentials shown on it. Both live in their own tables, so an
// event's projection reads them for the sandboxes its batch noted, in one
// query a table whatever the batch's size, and every writer of those tables
// notes the sandboxes its write moves (attentionChanged, noteRejectionsTx).

// sandboxAttention is a sandbox's share of those tables.
type sandboxAttention struct {
	approvals  []model.SandboxEventApproval
	rejections []model.SandboxEventRejection
}

// attentionPage bounds the IDs one statement names, under SQLite's limit on
// bound parameters.
const attentionPage = 500

// approvalSources are the tables the approval inbox reads, each with the
// column naming the sandbox that asked and its own status for a request still
// waiting. A kind the inbox lists and this does not would never reach the
// stream (TestEveryApprovalKindIsProjected).
var approvalSources = []struct {
	kind    string
	model   any
	column  string
	pending string
}{
	{model.ApprovalKindCredential, &model.SecretRequest{}, "sandbox_id", model.SecretRequestStatusPending},
	{model.ApprovalKindTrust, &model.HostTrustRequest{}, "sandbox_id", model.HostTrustRequestStatusPending},
	{model.ApprovalKindRefresh, &model.SecretRefreshRequest{}, "sandbox_id", model.SecretRefreshStatusPending},
	{model.ApprovalKindAdoption, &model.AdoptionRequest{}, "requester_sandbox_id", model.SecretRequestStatusPending},
	{model.ApprovalKindAPIAccess, &model.APIAccessRequest{}, "requester_sandbox_id", model.SecretRequestStatusPending},
}

// loadSandboxAttention reads the pending approvals and the shown refusals of
// every sandbox given. A sandbox with neither has no entry.
func loadSandboxAttention(db *gorm.DB, sandboxes []*model.Sandbox) (map[string]sandboxAttention, error) {
	out := map[string]sandboxAttention{}
	if len(sandboxes) == 0 {
		return out, nil
	}
	ids := make([]string, 0, len(sandboxes))
	var projects []string
	for _, sandbox := range sandboxes {
		ids = append(ids, sandbox.ID)
		if !slices.Contains(projects, sandbox.ProjectID) {
			projects = append(projects, sandbox.ProjectID)
		}
	}
	for start := 0; start < len(ids); start += attentionPage {
		page := ids[start:min(start+attentionPage, len(ids))]
		for _, source := range approvalSources {
			var rows []struct {
				ID        string
				SandboxID string
			}
			if err := db.Model(source.model).Select("id, "+source.column+" AS sandbox_id").
				Where(source.column+" IN ? AND status = ?", page, source.pending).
				Scan(&rows).Error; err != nil {
				return nil, err
			}
			for _, row := range rows {
				attention := out[row.SandboxID]
				attention.approvals = append(attention.approvals, model.SandboxEventApproval{ID: row.ID, Kind: source.kind})
				out[row.SandboxID] = attention
			}
		}
	}
	for id, attention := range out {
		slices.SortFunc(attention.approvals, func(a, b model.SandboxEventApproval) int { return cmp.Compare(a.ID, b.ID) })
		out[id] = attention
	}

	rejections, owners, err := projectRejections(db, projects)
	if err != nil {
		return nil, err
	}
	for _, sandbox := range sandboxes {
		var shown []model.SandboxEventRejection
		for _, rejection := range rejections[sandbox.ProjectID] {
			owned := owners[sandbox.ProjectID][rejection.SecretID]
			if !rejectionShownOn(rejection, owned, sandbox) {
				continue
			}
			var owner string
			if len(owned) > 0 {
				owner = *sandbox.HarnessConfigID
			}
			shown = append(shown, model.SandboxEventRejection{
				SecretID: rejection.SecretID, Host: rejection.Host,
				FirstSeen: rejection.FirstSeenAt.UTC(), HarnessConfigID: owner,
			})
		}
		if len(shown) == 0 {
			continue
		}
		slices.SortFunc(shown, func(a, b model.SandboxEventRejection) int {
			return cmp.Or(cmp.Compare(a.SecretID, b.SecretID), cmp.Compare(a.Host, b.Host))
		})
		attention := out[sandbox.ID]
		attention.rejections = shown
		out[sandbox.ID] = attention
	}
	return out, nil
}

// rejectionShownOn is the console's rule (rejectionsFor): a refusal of a
// credential harness configs own shows on every sandbox running one of them,
// and any other on the sandbox that last hit it. Only on a live sandbox: one
// archived or being deleted has no band to raise, and its archive and
// unarchive are writes that note it.
func rejectionShownOn(rejection model.SecretRejection, owners []string, sandbox *model.Sandbox) bool {
	if sandbox.DesiredState != model.DesiredStatePresent {
		return false
	}
	if len(owners) > 0 {
		return sandbox.HarnessConfigID != nil && slices.Contains(owners, *sandbox.HarnessConfigID)
	}
	return rejection.SandboxID != "" && rejection.SandboxID == sandbox.ID
}

// projectRejections reads the refusals standing in each project, and which
// harness configs own each refused secret (harnessSecretOwners).
func projectRejections(db *gorm.DB, projects []string) (map[string][]model.SecretRejection, map[string]map[string][]string, error) {
	var rejections []model.SecretRejection
	if err := db.Select("project_id", "secret_id", "host", "sandbox_id", "first_seen_at").
		Where("project_id IN ?", projects).Find(&rejections).Error; err != nil {
		return nil, nil, err
	}
	byProject := map[string][]model.SecretRejection{}
	for _, rejection := range rejections {
		byProject[rejection.ProjectID] = append(byProject[rejection.ProjectID], rejection)
	}
	if len(rejections) == 0 {
		return byProject, nil, nil
	}
	owners, err := harnessSecretOwners(db, projects)
	return byProject, owners, err
}

// SecretHarnessOwners is the harness configs that own each secret of a
// project, oldest config first: every config with a use binding of the
// secret at a variable that config declares for a credential, and the
// config a sign-in names (ADR 26-12-18-506 §4). A key shared by a harness and
// its variants is owned by each, a hand-bound one as much as a sign-in. It
// is the one derivation of a refusal's owners: the rejection listing names
// an owner from it, and an event shows the refusal on the sandboxes running
// any of them.
func (s *Store) SecretHarnessOwners(ctx context.Context, projectID string) (map[string][]string, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	owners, err := harnessSecretOwners(read, []string{projectID})
	if err != nil {
		return nil, err
	}
	if owned := owners[projectID]; owned != nil {
		return owned, nil
	}
	return map[string][]string{}, nil
}

// harnessSecretOwners is SecretHarnessOwners for each project given.
func harnessSecretOwners(db *gorm.DB, projects []string) (map[string]map[string][]string, error) {
	var configs []model.HarnessConfig
	if err := db.Select("id", "project_id", "secrets", "providers").
		Where("project_id IN ?", projects).Order("created_at ASC").Order("id ASC").Find(&configs).Error; err != nil {
		return nil, err
	}
	var bindings []model.SecretBinding
	if err := db.Select("secret_id", "target_id", "env_name").
		Where("project_id IN ? AND target_kind = ? AND use", projects, model.SecretBindingTargetHarnessConfig).
		Find(&bindings).Error; err != nil {
		return nil, err
	}
	var signIns []model.Secret
	if err := db.Select("id", "sign_in_harness_config_id").
		Where("project_id IN ? AND sign_in_harness_config_id <> ''", projects).Find(&signIns).Error; err != nil {
		return nil, err
	}
	signedIn := map[string]string{}
	for _, secret := range signIns {
		signedIn[secret.ID] = secret.SignInHarnessConfigID
	}
	bound := map[string][]model.SecretBinding{}
	for _, binding := range bindings {
		bound[binding.TargetID] = append(bound[binding.TargetID], binding)
	}
	owners := map[string]map[string][]string{}
	own := func(config *model.HarnessConfig, secretID string) {
		if owners[config.ProjectID] == nil {
			owners[config.ProjectID] = map[string][]string{}
		}
		if !slices.Contains(owners[config.ProjectID][secretID], config.ID) {
			owners[config.ProjectID][secretID] = append(owners[config.ProjectID][secretID], config.ID)
		}
	}
	for i := range configs {
		config := &configs[i]
		for _, binding := range bound[config.ID] {
			if _, declared := config.CredentialVariable(binding.EnvName); declared || signedIn[binding.SecretID] == config.ID {
				own(config, binding.SecretID)
			}
		}
		for secretID, configID := range signedIn {
			if configID == config.ID {
				own(config, secretID)
			}
		}
	}
	return owners, nil
}

// attentionChanged notes a sandbox whose approvals or refusals this
// transaction may have moved. An empty ID, a request no sandbox filed, notes
// nothing.
func (s *Store) attentionChanged(sandboxIDs ...string) {
	for _, sandboxID := range sandboxIDs {
		if sandboxID != "" {
			s.sandboxChanged(sandboxID)
		}
	}
}

// noteRejectionsTx notes the sandboxes that show any of the refusals given. A
// writer calls it with the rows it is about to add or remove, once it holds
// those sandboxes (lockSecrets).
func (s *Store) noteRejectionsTx(tx *gorm.DB, rejections []model.SecretRejection) error {
	_, shown, err := rejectionsShownOn(tx, rejections)
	if err != nil {
		return err
	}
	s.attentionChanged(shown...)
	return nil
}

// rejectionsShownOn is the sandboxes that show any of the refusals given, and
// the harness configs that own one's secret: every live sandbox on such a
// harness config, or the sandbox that last hit a refusal no harness config
// owns.
func rejectionsShownOn(tx *gorm.DB, rejections []model.SecretRejection) (harnesses, shown []string, err error) {
	if len(rejections) == 0 {
		return nil, nil, nil
	}
	var projects []string
	for _, rejection := range rejections {
		if !slices.Contains(projects, rejection.ProjectID) {
			projects = append(projects, rejection.ProjectID)
		}
	}
	owners, err := harnessSecretOwners(tx, projects)
	if err != nil {
		return nil, nil, err
	}
	for _, rejection := range rejections {
		if owned := owners[rejection.ProjectID][rejection.SecretID]; len(owned) > 0 {
			for _, owner := range owned {
				if !slices.Contains(harnesses, owner) {
					harnesses = append(harnesses, owner)
				}
			}
			continue
		}
		if rejection.SandboxID != "" {
			shown = append(shown, rejection.SandboxID)
		}
	}
	if len(harnesses) == 0 {
		return nil, shown, nil
	}
	var running []string
	if err := tx.Model(&model.Sandbox{}).Where("project_id IN ? AND harness_config_id IN ? AND desired_state = ?", projects, harnesses, model.DesiredStatePresent).
		Order("id ASC").Pluck("id", &running).Error; err != nil {
		return nil, nil, err
	}
	return harnesses, append(shown, running...), nil
}
