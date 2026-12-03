package harnessconfigs

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	apigen "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/pkg/harnesscapture"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type loginDisplay struct {
	account string
	plan    string
}

func harnessLoginConflict() error {
	return apperrors.NewStatusError(http.StatusConflict, "harness config revision changed; read its current state")
}

func (s *Service) SaveHarnessLogin(ctx context.Context, projectID, configID string, input apigen.SaveHarnessLoginBody) (int64, error) {
	if _, direct := auth.DirectUser(ctx); !direct {
		return 0, apperrors.NewStatusError(http.StatusForbidden, "direct user authentication required")
	}
	if input.Revision < 1 || len(input.Credentials)+len(input.Files) == 0 {
		return 0, apperrors.NewStatusError(http.StatusBadRequest, "save requires a config revision and credentials or files")
	}
	candidate := harnesscapture.Candidate{
		ID:            "external",
		Baseline:      harnesscapture.Baseline{HarnessConfigID: configID},
		WriteRevision: input.Revision,
	}
	for _, file := range input.Files {
		candidate.Files = append(candidate.Files, harnesscapture.FileChange{
			Path: file.Path,
			File: &harnesscapture.File{Path: file.Path, Content: file.Content},
		})
	}
	metadata := make(map[string]loginDisplay, len(input.Credentials))
	for _, credential := range input.Credentials {
		value, err := json.Marshal(&credential.Value)
		if err != nil {
			return 0, apperrors.NewStatusError(http.StatusBadRequest, "invalid credential value")
		}
		candidate.Credentials = append(candidate.Credentials, harnesscapture.Credential{
			Provider: credential.Provider, EnvName: credential.EnvName, Type: string(credential.Type),
			Value: value,
		})
		metadata[credential.EnvName] = loginDisplay{account: credential.Account.Or(""), plan: credential.Plan.Or("")}
	}

	var revision int64
	err := s.store.Transaction(ctx, func(tx *store.Store, db *gorm.DB) error {
		var locked model.HarnessConfig
		if err := db.Clauses(clause.Locking{Strength: "UPDATE"}).Where("project_id = ? AND id = ?", projectID, configID).First(&locked).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return apperrors.NewStatusError(http.StatusNotFound, "harness config not found")
			}
			return err
		}
		if locked.Revision != input.Revision {
			return harnessLoginConflict()
		}
		cfg, err := tx.GetHarnessConfig(ctx, projectID, configID)
		if err != nil {
			return err
		}
		if err := s.applyCapture(ctx, tx, db, cfg, candidate, metadata); err != nil {
			return err
		}
		revision = cfg.Revision
		return nil
	})
	if err != nil {
		return 0, err
	}
	return revision, nil
}
