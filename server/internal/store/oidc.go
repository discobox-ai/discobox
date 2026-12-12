package store

import (
	"context"

	"github.com/discobox-ai/discobox/server/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (s *Store) CreateOIDCIssuer(ctx context.Context, issuer *model.OIDCIssuer) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	result := write.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "url"}}, DoNothing: true}).Create(issuer)
	if result.Error == nil && result.RowsAffected == 0 {
		return gorm.ErrDuplicatedKey
	}
	return result.Error
}

func (s *Store) OIDCIssuerByURL(ctx context.Context, url string) (model.OIDCIssuer, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return model.OIDCIssuer{}, err
	}
	var issuer model.OIDCIssuer
	err = read.Where("url = ?", url).Take(&issuer).Error
	return issuer, err
}

func (s *Store) OIDCIssuerByID(ctx context.Context, id string) (model.OIDCIssuer, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return model.OIDCIssuer{}, err
	}
	var issuer model.OIDCIssuer
	err = read.Where("id = ?", id).Take(&issuer).Error
	return issuer, mapNotFound(err)
}

func (s *Store) UpdateOIDCIssuer(ctx context.Context, issuer *model.OIDCIssuer) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	result := write.Model(issuer).Select("Audience", "Algorithms", "JWKS", "Label").Updates(issuer)
	if result.Error == nil && result.RowsAffected == 0 {
		return ErrNotFound
	}
	return result.Error
}

func (s *Store) ListOIDCIssuers(ctx context.Context) ([]model.OIDCIssuer, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var issuers []model.OIDCIssuer
	err = read.Order("url").Find(&issuers).Error
	return issuers, err
}

func (s *Store) DeleteOIDCIssuer(ctx context.Context, id string) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	return deleteOIDC(write.Where("id = ?", id).Delete(&model.OIDCIssuer{}))
}

func (s *Store) CreateOIDCRule(ctx context.Context, rule *model.OIDCRule) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	err = write.Create(rule).Error
	// The server's GORM config preserves native errors. Translate at this
	// boundary where an invalid foreign key is an operator input error.
	if translator, ok := write.Dialector.(gorm.ErrorTranslator); ok && err != nil {
		return translator.Translate(err)
	}
	return err
}

func (s *Store) ListOIDCRules(ctx context.Context, issuerID string) ([]model.OIDCRule, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	if issuerID != "" {
		read = read.Where("issuer_id = ?", issuerID)
	}
	var rules []model.OIDCRule
	err = read.Order("id").Find(&rules).Error
	return rules, err
}

func (s *Store) DeleteOIDCRule(ctx context.Context, id string) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	return deleteOIDC(write.Where("id = ?", id).Delete(&model.OIDCRule{}))
}

func deleteOIDC(result *gorm.DB) error {
	if result.Error == nil && result.RowsAffected == 0 {
		return ErrNotFound
	}
	return result.Error
}
