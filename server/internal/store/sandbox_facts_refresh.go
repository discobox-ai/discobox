package store

import (
	"errors"
	"fmt"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// RefreshHiddenNameFacts computes the facts again, from its agent report, for
// every sandbox whose recorded name is not shown (sandboxmeta.Shown): a name
// spelled as an ID, recorded before names were refused for it. A server from
// before Sandbox.Named counted such a name as a name and stored the facts
// without the window title, and a stopped sandbox sends no report to put it
// back, so it would be listed by its handle until it ran again (store
// REVIEW.md). database.Migrate runs it at every start, before
// BackfillSandboxEvents reads the facts; a sandbox whose facts already hold
// the title writes nothing.
//
// A sandbox whose reports have not moved has its facts computed as it is read,
// so only moved ones are written.
func RefreshHiddenNameFacts(db *gorm.DB) error {
	s := New(db, db)
	var errs []error
	for after := ""; ; {
		var page []struct {
			ID       string
			MetaName string
		}
		if err := db.Model(&model.Sandbox{}).Select("id, meta_name").
			Where("id > ? AND meta_name IS NOT NULL AND meta_name <> ''", after).
			Order("id").Limit(reportPage).Scan(&page).Error; err != nil {
			return errors.Join(append(errs, err)...)
		}
		for _, row := range page {
			if sandboxmeta.Shown(row.MetaName) {
				continue
			}
			if err := s.refreshAgentFacts(db, row.ID); err != nil && !errors.Is(err, ErrNotFound) {
				errs = append(errs, fmt.Errorf("sandbox %s: %w", row.ID, err))
			}
		}
		if len(page) < reportPage {
			return errors.Join(errs...)
		}
		after = page[len(page)-1].ID
	}
}

// refreshAgentFacts writes a moved sandbox's facts as its agent report and
// its name now give them, when they differ from what the row holds.
func (s *Store) refreshAgentFacts(db *gorm.DB, sandboxID string) error {
	return s.Transaction(db.Statement.Context, func(txStore *Store, tx *gorm.DB) error {
		moved, err := lockSandboxReportsTx(tx, sandboxID)
		if err != nil || !moved {
			return err
		}
		sandbox, _, err := lockReportColumnsTx(tx, sandboxID)
		if err != nil {
			return err
		}
		held := map[string]model.SandboxReports{}
		if err := readMovedReports(tx, []string{sandboxID}, held); err != nil {
			return err
		}
		written := map[string]any{}
		if err := addFactsColumn(written, sandbox.AgentFacts, model.SandboxAgentFactsOf(held[sandboxID].Agent.Status, sandbox.Named())); err != nil {
			return err
		}
		if len(written) == 0 {
			return nil
		}
		if err := tx.Model(&model.SandboxReportColumns{}).Where("id = ?", sandboxID).UpdateColumns(written).Error; err != nil {
			return err
		}
		txStore.sandboxChanged(sandboxID)
		return nil
	})
}
