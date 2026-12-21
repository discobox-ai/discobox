// Package oidc manages the server's workload trust records.
package oidc

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	api "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
	"github.com/discobox-ai/x/id"
	"gorm.io/gorm"
)

type Service struct {
	Store         *store.Store
	Authenticator *auth.OIDCAuthenticator
	// Servers answers which other servers sharing the database are too old
	// to hold a person to their role.
	Servers Servers
	// AuthRequired and IrohEndpoint are what this server's configuration
	// has to say before it accepts people.
	AuthRequired bool
	IrohEndpoint bool
	// RolesChanged ends what people signed in by a removed issuer hold open.
	RolesChanged func()
}

// Servers is the cluster membership the version check reads.
type Servers interface {
	MembersBelow(ctx context.Context, level int) ([]string, error)
}

// CheckInterval is how often a server with a people issuer checks that every
// server sharing its database can hold a person to their role.
const CheckInterval = time.Minute

func (s *Service) ListOIDCIssuers(ctx context.Context) ([]model.OIDCIssuer, error) {
	issuers, err := s.Store.ListOIDCIssuers(ctx)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(issuers, func(i model.OIDCIssuer) bool { return i.People() }) {
		return issuers, nil
	}
	older, err := s.olderServers(ctx)
	if err != nil {
		return nil, err
	}
	for i := range issuers {
		if issuers[i].People() && len(older) > 0 {
			issuers[i].Impaired = "a server sharing this database is too old to hold signed-in people to their roles: " + strings.Join(older, ", ")
		}
	}
	return issuers, nil
}

// CheckServers logs, while a people issuer exists, each server sharing the
// database that does not hold people to their roles. A server from before
// people cannot be refused by code it does not have, so this is what says so
// (ADR 26-12-14-049 §8).
func (s *Service) CheckServers(ctx context.Context) {
	issuers, err := s.ListOIDCIssuers(ctx)
	if err != nil {
		slog.WarnContext(ctx, "check the servers against the people issuers", "error", err)
		return
	}
	for i := range issuers {
		if issuers[i].Impaired != "" {
			older, err := s.olderServers(ctx)
			if err != nil {
				slog.WarnContext(ctx, "check the servers against the people issuers", "error", err)
				return
			}
			slog.ErrorContext(ctx, "a server sharing this database is too old to hold signed-in people to their roles; upgrade it, or delete the people issuer", "issuer", issuers[i].URL, "servers", strings.Join(older, ", "))
		}
	}
}

func (s *Service) olderServers(ctx context.Context) ([]string, error) {
	return s.Servers.MembersBelow(ctx, model.ServerLevelPeople)
}

// allowPeople refuses a people issuer this server, or another sharing its
// database, could not hold to the rules.
func (s *Service) allowPeople(ctx context.Context) error {
	switch {
	case !s.AuthRequired:
		return apperrors.NewStatusError(http.StatusBadRequest, "people sign in only to a server with authRequired on: without it every request with no other credential is the operator's")
	case !s.IrohEndpoint:
		return apperrors.NewStatusError(http.StatusBadRequest, "add an iroh endpoint to listen first: the operator connects over it once people sign in with tokens")
	}
	older, err := s.olderServers(ctx)
	if err != nil {
		return err
	}
	if len(older) > 0 {
		return apperrors.NewStatusError(http.StatusConflict, "upgrade every server sharing this database first; still on an older release: "+strings.Join(older, ", "))
	}
	return nil
}

func (s *Service) CreateOIDCIssuer(ctx context.Context, input api.CreateOIDCIssuerBody) (*model.OIDCIssuer, error) {
	if err := services.CheckName("OIDC issuer", input.Label.Or("")); err != nil {
		return nil, err
	}
	recordID, err := id.New("oidci")
	if err != nil {
		return nil, err
	}
	issuer := &model.OIDCIssuer{
		ID: recordID, URL: input.URL, Audience: input.Audience, Algorithms: input.Algorithms,
		JWKS: input.Jwks.Or(""), Label: input.Label.Or(""),
		Kind: string(input.Kind.Or(api.CreateOIDCIssuerBodyKindWorkload)),
	}
	if issuer.People() {
		if err := s.allowPeople(ctx); err != nil {
			return nil, err
		}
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
	if err := services.CheckName("OIDC issuer", input.Label.Or("")); err != nil {
		return nil, err
	}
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
	if s.RolesChanged != nil {
		s.RolesChanged()
	}
	return nil
}

func (s *Service) ListOIDCRules(ctx context.Context) ([]model.OIDCRule, error) {
	return s.Store.ListOIDCRules(ctx, "")
}

func (s *Service) CreateOIDCRule(ctx context.Context, input api.CreateOIDCRuleBody) (*model.OIDCRule, error) {
	if err := services.CheckName("OIDC rule", input.Label.Or("")); err != nil {
		return nil, err
	}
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
	issuer, err := s.Store.OIDCIssuerByID(ctx, input.IssuerId)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "OIDC rule requires an existing issuer and project ID")
	case err != nil:
		return nil, err
	case issuer.People():
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "an issuer that signs people in takes no rules; a project's admins give each person a role")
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
