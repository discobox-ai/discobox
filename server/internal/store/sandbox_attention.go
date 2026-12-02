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
			owner := owners[sandbox.ProjectID][rejection.SecretID]
			if !rejectionShownOn(rejection, owner, sandbox) {
				continue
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
// credential a harness config owns shows on every sandbox running that
// config, and any other on the sandbox that last hit it. Only on a live
// sandbox: one archived or being deleted has no band to raise, and its
// archive and unarchive are writes that note it.
func rejectionShownOn(rejection model.SecretRejection, owner string, sandbox *model.Sandbox) bool {
	if sandbox.DesiredState != model.DesiredStatePresent {
		return false
	}
	if owner != "" {
		return sandbox.HarnessConfigID != nil && *sandbox.HarnessConfigID == owner
	}
	return rejection.SandboxID != "" && rejection.SandboxID == sandbox.ID
}

// projectRejections reads the refusals standing in each project, and which
// harness config owns each refused secret (harnessSecretOwners).
func projectRejections(db *gorm.DB, projects []string) (map[string][]model.SecretRejection, map[string]map[string]string, error) {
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

// SecretHarnessOwners is the harness config that owns each secret of a
// project that a config created (its configured secret IDs), the later config
// winning a secret two name. It is the one derivation of a refusal's owner:
// the rejection listing names the owner from it, and an event shows the
// refusal on the sandboxes running that config.
func (s *Store) SecretHarnessOwners(ctx context.Context, projectID string) (map[string]string, error) {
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
	return map[string]string{}, nil
}

// harnessSecretOwners is SecretHarnessOwners for each project given.
func harnessSecretOwners(db *gorm.DB, projects []string) (map[string]map[string]string, error) {
	var configs []model.HarnessConfig
	if err := db.Select("id", "project_id", "configured_secret_ids").
		Where("project_id IN ?", projects).Order("created_at ASC").Order("id ASC").Find(&configs).Error; err != nil {
		return nil, err
	}
	owners := map[string]map[string]string{}
	for _, config := range configs {
		for _, secretID := range config.ConfiguredSecretIDs {
			if owners[config.ProjectID] == nil {
				owners[config.ProjectID] = map[string]string{}
			}
			owners[config.ProjectID][secretID] = config.ID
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

// noteRejectionsTx notes the sandboxes that show any of the refusals given:
// every live sandbox on the harness config that owns the secret, or the
// sandbox that last hit it. A writer calls it with the rows it is about to add or
// remove, read before the write.
func (s *Store) noteRejectionsTx(tx *gorm.DB, rejections []model.SecretRejection) error {
	if len(rejections) == 0 {
		return nil
	}
	var projects []string
	for _, rejection := range rejections {
		if !slices.Contains(projects, rejection.ProjectID) {
			projects = append(projects, rejection.ProjectID)
		}
	}
	owners, err := harnessSecretOwners(tx, projects)
	if err != nil {
		return err
	}
	var harnesses []string
	for _, rejection := range rejections {
		if owner := owners[rejection.ProjectID][rejection.SecretID]; owner != "" {
			if !slices.Contains(harnesses, owner) {
				harnesses = append(harnesses, owner)
			}
			continue
		}
		s.attentionChanged(rejection.SandboxID)
	}
	if len(harnesses) == 0 {
		return nil
	}
	var running []string
	if err := tx.Model(&model.Sandbox{}).Where("project_id IN ? AND harness_config_id IN ? AND desired_state = ?", projects, harnesses, model.DesiredStatePresent).
		Order("id ASC").Pluck("id", &running).Error; err != nil {
		return err
	}
	s.attentionChanged(running...)
	return nil
}
