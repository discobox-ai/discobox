package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/discobox-ai/discobox/pkg/modelusage"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// SandboxModelUsageReport is what a pool's proxy counted for one sandbox, as
// its resource report carried it (ADR 26-12-01-953 §5): the running total per
// model in the proxy's series, and the task since the sandbox's latest send.
type SandboxModelUsageReport struct {
	SeriesID string
	Models   []modelusage.ModelCounts
	Task     *modelusage.Task
	// PlanSecretIDs are the secrets the sandbox's responses reported plan
	// windows for: its logins. The windows themselves are kept on each secret
	// (RecordSecretPlan).
	PlanSecretIDs []string
	ReportedAt    time.Time
}

// RecordSandboxModelUsage stores the running total poolID reported for a
// sandbox, replacing what that pool's series held, and writes the sandbox's
// usage: every series it has summed per model, with the reported task. Like
// the resource report it is an observation, so it goes through no generation
// check.
//
// It answers ErrNotFound for a sandbox that pool does not host. The sandbox
// row is locked before any usage row is written, so a report racing the
// sandbox's delete either finds it gone or is deleted with it, and takes its
// locks in DeleteSandbox's order (the sandbox, then its usage rows): the two
// cannot deadlock.
func (s *Store) RecordSandboxModelUsage(ctx context.Context, projectID, poolID, sandboxID string, report SandboxModelUsageReport) error {
	reportedAt := report.ReportedAt.UTC()
	return s.Transaction(ctx, func(_ *Store, tx *gorm.DB) error {
		var hosted []model.Sandbox
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "model_usage").
			Where("project_id = ? AND id = ? AND pool_id = ?", projectID, sandboxID, poolID).
			Limit(1).Find(&hosted).Error; err != nil {
			return err
		}
		if len(hosted) == 0 {
			return ErrNotFound
		}
		seriesID := strings.TrimSpace(report.SeriesID)
		if seriesID != "" {
			// The report is the series' whole running total: a model it no
			// longer names (its records cleared when a route was no longer
			// declared) is gone from it, not kept at its last count.
			reported := make([]string, 0, len(report.Models))
			for _, m := range report.Models {
				reported = append(reported, m.Model)
			}
			drop := tx.Where("sandbox_id = ? AND series_id = ?", sandboxID, seriesID)
			if len(reported) > 0 {
				drop = drop.Where("model NOT IN ?", reported)
			}
			if err := drop.Delete(&model.SandboxModelUsage{}).Error; err != nil {
				return err
			}
		}
		if seriesID != "" && len(report.Models) > 0 {
			rows := make([]model.SandboxModelUsage, 0, len(report.Models))
			for _, m := range report.Models {
				rows = append(rows, model.SandboxModelUsage{
					SandboxID:        sandboxID,
					SeriesID:         seriesID,
					Model:            m.Model,
					ProjectID:        projectID,
					Requests:         m.Requests,
					InputTokens:      m.Input,
					CacheReadTokens:  m.CacheRead,
					CacheWriteTokens: m.CacheWrite,
					OutputTokens:     m.Output,
					ReasoningTokens:  m.Reasoning,
					ReportedAt:       reportedAt,
				})
			}
			if err := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "sandbox_id"}, {Name: "series_id"}, {Name: "model"}},
				DoUpdates: clause.AssignmentColumns([]string{"project_id", "requests", "input_tokens", "cache_read_tokens", "cache_write_tokens", "output_tokens", "reasoning_tokens", "reported_at"}),
			}).Create(&rows).Error; err != nil {
				return err
			}
		}
		var rows []model.SandboxModelUsage
		if err := tx.Where("sandbox_id = ?", sandboxID).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 && report.Task == nil {
			// Nothing is counted: the usage is absent, which is what tells
			// "no count reported" from a count of zero. One held from before
			// (its series emptied when a route was no longer declared) is
			// cleared, or the box would keep showing tokens it no longer has.
			if len(hosted[0].ModelUsage) == 0 {
				return nil
			}
			return tx.Model(&model.Sandbox{}).
				Where("project_id = ? AND id = ?", projectID, sandboxID).
				UpdateColumn(sandboxModelUsageColumn, nil).Error
		}
		// Only secrets delivered to the sandbox are named
		// (deliveredSecretsTx): a pool's report is no say over what the
		// sandbox's usage points at.
		var logins []string
		if len(report.PlanSecretIDs) > 0 {
			if err := deliveredSecretsTx(tx, projectID, sandboxID, report.PlanSecretIDs).
				Order("secret_id ASC").Pluck("secret_id", &logins).Error; err != nil {
				return err
			}
		}
		usage := modelusage.Usage{Models: sumSeries(rows), Task: report.Task, PlanSecretIDs: logins, ReportedAt: reportedAt}
		usage.Total = modelusage.Sum(usage.Models)
		if usage.Task != nil {
			usage.Task.Total = modelusage.Sum(usage.Task.Models)
		}
		document, err := json.Marshal(usage)
		if err != nil {
			return fmt.Errorf("encode sandbox model usage: %w", err)
		}
		return tx.Model(&model.Sandbox{}).
			Where("project_id = ? AND id = ?", projectID, sandboxID).
			UpdateColumn(sandboxModelUsageColumn, model.RawJSON(document)).Error
	})
}

// sumSeries is a sandbox's total per model: each series' latest running
// total, summed, in model order.
func sumSeries(rows []model.SandboxModelUsage) []modelusage.ModelCounts {
	byModel := map[string]*modelusage.ModelCounts{}
	for _, row := range rows {
		m := byModel[row.Model]
		if m == nil {
			m = &modelusage.ModelCounts{Model: row.Model}
			byModel[row.Model] = m
		}
		m.Requests += row.Requests
		m.Counts = m.Add(modelusage.Counts{
			Input:      row.InputTokens,
			CacheRead:  row.CacheReadTokens,
			CacheWrite: row.CacheWriteTokens,
			Output:     row.OutputTokens,
			Reasoning:  row.ReasoningTokens,
		})
	}
	models := make([]modelusage.ModelCounts, 0, len(byModel))
	for _, m := range byModel {
		models = append(models, *m)
	}
	slices.SortFunc(models, func(a, b modelusage.ModelCounts) int { return strings.Compare(a.Model, b.Model) })
	return models
}

// planClockTolerance is how far ahead of the server's clock a pool's plan
// observation may be dated and still be kept: pools' clocks drift by seconds,
// not by this.
const planClockTolerance = time.Minute

// deliveredSecretsTx is the sandbox's sentinel rows for the secrets named:
// the ones delivered to it, which are the only ones its pool's proxy can
// swap in, and so the only ones a report about it may speak for. A secret
// deleted takes its rows with it (DeleteSecret), and one no longer bound
// loses its row at the sandbox's next sentinel reconcile, which is also when
// its pool stops being able to spend it.
func deliveredSecretsTx(tx *gorm.DB, projectID, sandboxID string, secretIDs []string) *gorm.DB {
	return tx.Model(&model.SandboxSecret{}).Distinct("secret_id").
		Where("project_id = ? AND sandbox_id = ? AND secret_id IN ?", projectID, sandboxID, secretIDs)
}

// RecordSecretPlan keeps a secret's plan windows, as a report about sandboxID
// carried them, when they are newer than the ones held (ADR 26-12-01-953 §8):
// pools report the same account's windows at their own cadence, and an older
// one must not replace a newer. A secret not delivered to the sandbox is
// skipped (deliveredSecretsTx): a pool may not write the figures of a secret
// none of its responses could have spent, its project's or another's.
func (s *Store) RecordSecretPlan(ctx context.Context, projectID, sandboxID string, plan modelusage.Plan) error {
	secretID := strings.TrimSpace(plan.SecretID)
	if secretID == "" || len(plan.Windows) == 0 {
		return nil
	}
	return s.Transaction(ctx, func(_ *Store, tx *gorm.DB) error {
		var held int64
		if err := deliveredSecretsTx(tx, projectID, sandboxID, []string{secretID}).Count(&held).Error; err != nil {
			return err
		}
		if held == 0 {
			return nil
		}
		// A pool's clock decides which observation is newest, and a pool
		// sends its last one again on every report, so one dated ahead of
		// the server's clock (beyond planClockTolerance) is skipped: kept,
		// or taken as now, it would win over every other pool's until that
		// time came.
		observedAt := plan.ObservedAt.UTC()
		if observedAt.After(time.Now().UTC().Add(planClockTolerance)) {
			return nil
		}
		row := model.SecretPlanObservation{SecretID: secretID, ProjectID: projectID, ObservedAt: observedAt, Windows: plan.Windows}
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "secret_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"observed_at", "windows"}),
			Where:     clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: "secret_plan_observations.observed_at < excluded.observed_at"}}},
		}).Create(&row).Error
	})
}

// SecretPlans returns the plan windows held for a project's secrets, by
// secret ID.
func (s *Store) SecretPlans(ctx context.Context, projectID string) (map[string]model.SecretPlan, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var rows []model.SecretPlanObservation
	if err := read.WithContext(ctx).Where("project_id = ?", projectID).Find(&rows).Error; err != nil {
		return nil, err
	}
	plans := make(map[string]model.SecretPlan, len(rows))
	for _, row := range rows {
		plans[row.SecretID] = model.SecretPlan{ObservedAt: row.ObservedAt, Windows: row.Windows}
	}
	return plans, nil
}

// SecretPlan returns the plan windows held for one secret, or nil when no
// response that spent it reported any.
func (s *Store) SecretPlan(ctx context.Context, projectID, secretID string) (*model.SecretPlan, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var rows []model.SecretPlanObservation
	if err := read.WithContext(ctx).Where("project_id = ? AND secret_id = ?", projectID, secretID).Limit(1).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &model.SecretPlan{ObservedAt: rows[0].ObservedAt, Windows: rows[0].Windows}, nil
}
