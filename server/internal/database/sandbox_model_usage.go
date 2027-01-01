package database

import (
	"encoding/json"
	"fmt"
	"log"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// moveSandboxModelUsageToTotals moves each sandbox's model usage out of the
// retired sandboxes.model_usage column and into sandbox_model_usage_totals,
// and empties the column. The usage is written on every pool report, and in
// the sandboxes row each write rewrote and locked that wide row.
//
// It keeps the column. While servers are upgraded one at a time, a server of
// a release that has the column (first shipped in v0.21.0-rc.2) still names it
// in every sandbox it creates and every usage it records. That server may also
// record a usage after a newer server's start has emptied the column, so this
// runs on every start and keeps whichever usage was reported later. It may
// delete a sandbox too, without the total it does not know of, so each start
// also deletes the totals whose sandbox is gone.
//
// A usage that does not decode is moved only to a sandbox with no total, and
// is served as absent, as it was before.
func moveSandboxModelUsageToTotals(db *gorm.DB) error {
	if !db.Migrator().HasColumn("sandboxes", "model_usage") {
		return nil
	}
	if err := db.Where("NOT EXISTS (SELECT 1 FROM sandboxes WHERE sandboxes.id = sandbox_model_usage_totals.sandbox_id)").
		Delete(&model.SandboxModelUsageTotal{}).Error; err != nil {
		return fmt.Errorf("delete the model usage of deleted sandboxes: %w", err)
	}
	var ids []string
	if err := db.Table("sandboxes").Where("model_usage IS NOT NULL").Order("id ASC").Pluck("id", &ids).Error; err != nil {
		return fmt.Errorf("list sandboxes with a model usage: %w", err)
	}
	for _, id := range ids {
		if err := db.Transaction(func(tx *gorm.DB) error { return moveSandboxModelUsageTx(tx, id) }); err != nil {
			return fmt.Errorf("move the model usage of sandbox %s: %w", id, err)
		}
	}
	if len(ids) > 0 {
		log.Printf("database: moved the model usage of %d sandboxes out of their rows", len(ids))
	}
	return nil
}

// moveSandboxModelUsageTx moves one sandbox's usage. It locks the sandbox and
// then its total, the order the sandbox's delete takes them in.
func moveSandboxModelUsageTx(tx *gorm.DB, sandboxID string) error {
	locking := clause.Locking{Strength: "UPDATE"}
	var stored []model.RawJSON
	if err := tx.Table("sandboxes").Clauses(locking).Where("id = ? AND model_usage IS NOT NULL", sandboxID).Pluck("model_usage", &stored).Error; err != nil {
		return err
	}
	if len(stored) == 0 {
		return nil
	}
	var totals []model.SandboxModelUsageTotal
	if err := tx.Clauses(locking).Where("sandbox_id = ?", sandboxID).Find(&totals).Error; err != nil {
		return err
	}
	if len(stored[0]) > 0 && (len(totals) == 0 || usageReportedAt(stored[0]).After(usageReportedAt(totals[0].Usage))) {
		if err := tx.Save(&model.SandboxModelUsageTotal{SandboxID: sandboxID, Usage: stored[0]}).Error; err != nil {
			return err
		}
	}
	return tx.Table("sandboxes").Where("id = ?", sandboxID).UpdateColumn("model_usage", nil).Error
}

// usageReportedAt is when a stored usage was reported, zero for one that does
// not say.
func usageReportedAt(usage model.RawJSON) time.Time {
	var document struct {
		ReportedAt time.Time `json:"reportedAt"`
	}
	if err := json.Unmarshal(usage, &document); err != nil {
		return time.Time{}
	}
	return document.ReportedAt
}
