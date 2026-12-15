// Package oidc manages the server's workload trust records.
package oidc

import (
	"context"
	"errors"
	"net/http"
	"strings"

	api "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
	"github.com/discobox-ai/x/id"
	"gorm.io/gorm"
)

type Service struct {
	Store         *store.Store
	Authenticator *auth.OIDCAuthenticator
}

func (s *Service) ListOIDCIssuers(ctx context.Context) ([]model.OIDCIssuer, error) {
	return s.Store.ListOIDCIssuers(ctx)
}

func (s *Service) CreateOIDCIssuer(ctx context.Context, input api.CreateOIDCIssuerBody) (*model.OIDCIssuer, error) {
	recordID, err := id.New("oidci")
	if err != nil {
		return nil, err
	}
	issuer := &model.OIDCIssuer{
		ID: recordID, URL: input.URL, Audience: input.Audience, Algorithms: input.Algorithms,
		JWKS: input.Jwks.Or(""), Label: input.Label.Or(""),
	}
	if input.Jwks.IsSet() && issuer.JWKS == "" {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "static OIDC JWKS must not be empty")
	}
	publish, err := s.Authenticator.PrepareIssuer(ctx, issuer)
	if err != nil {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, err.Error())
	}
	if err := s.Store.CreateOIDCIssuer(ctx, issuer); err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) {
			return nil, apperrors.NewStatusError(http.StatusConflict, "OIDC issuer URL is already trusted")
		}
		return nil, err
	}
	publish()
	return issuer, nil
}

func (s *Service) UpdateOIDCIssuer(ctx context.Context, id string, input api.UpdateOIDCIssuerBody) (*model.OIDCIssuer, error) {
	issuer, err := s.Store.OIDCIssuerByID(ctx, id)
	if err != nil {
		return nil, apperrors.NotFound(err, "OIDC issuer not found")
	}
	issuer.Audience = input.Audience
	issuer.Algorithms = input.Algorithms
	issuer.JWKS = input.Jwks.Or("")
	issuer.Label = input.Label.Or("")
	if input.Jwks.IsSet() && issuer.JWKS == "" {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "static OIDC JWKS must not be empty")
	}
	publish, err := s.Authenticator.PrepareIssuer(ctx, &issuer)
	if err != nil {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, err.Error())
	}
	if err := s.Store.UpdateOIDCIssuer(ctx, &issuer); err != nil {
		return nil, apperrors.NotFound(err, "OIDC issuer not found")
	}
	publish()
	return &issuer, nil
}

func (s *Service) DeleteOIDCIssuer(ctx context.Context, id string) error {
	if err := s.Store.DeleteOIDCIssuer(ctx, id); err != nil {
		return apperrors.NotFound(err, "OIDC issuer not found")
	}
	s.Authenticator.ForgetIssuer(id)
	return nil
}

func (s *Service) ListOIDCRules(ctx context.Context) ([]model.OIDCRule, error) {
	return s.Store.ListOIDCRules(ctx, "")
}

func (s *Service) CreateOIDCRule(ctx context.Context, input api.CreateOIDCRuleBody) (*model.OIDCRule, error) {
	specific := false
	for name := range input.Claims {
		if strings.TrimSpace(name) == "" {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, "OIDC claim name is empty")
		}
		switch name {
		case "iss", "aud", "exp", "nbf", "iat", "jti":
		default:
			specific = true
		}
	}
	if !specific {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "an OIDC rule needs a matcher beyond iss, aud, exp, nbf, iat and jti")
	}
	recordID, err := id.New("oidcr")
	if err != nil {
		return nil, err
	}
	rule := &model.OIDCRule{ID: recordID, IssuerID: input.IssuerId,
		ProjectID: input.ProjectId, Claims: input.Claims, Label: input.Label.Or("")}
	if err := s.Store.CreateOIDCRule(ctx, rule); err != nil {
		if errors.Is(err, gorm.ErrForeignKeyViolated) || errors.Is(err, store.ErrNotFound) {
			return nil, apperrors.NewStatusError(http.StatusBadRequest, "OIDC rule requires an existing issuer and project ID")
		}
		return nil, err
	}
	return rule, nil
}

func (s *Service) DeleteOIDCRule(ctx context.Context, id string) error {
	return apperrors.NotFound(s.Store.DeleteOIDCRule(ctx, id), "OIDC rule not found")
}
