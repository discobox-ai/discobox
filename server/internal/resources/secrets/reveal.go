package secrets

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	apigen "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
)

func withholdAccountMetadata(ctx context.Context, secret *model.Secret) {
	if _, ok := auth.DirectUser(ctx); !ok {
		secret.Account, secret.Plan = "", ""
		secret.AllowReveal = false
	}
}

func (s *Service) RevealSecret(ctx context.Context, projectID, secretID string) (apigen.SecretReveal, error) {
	var result apigen.SecretReveal
	actor, direct := auth.DirectUser(ctx)
	if !direct {
		return result, apperrors.NewStatusError(http.StatusForbidden, "direct user authentication required")
	}
	secret, err := s.store.GetSecret(ctx, projectID, secretID)
	if err != nil {
		return result, apperrors.NotFound(err, "secret not found")
	}
	if !secret.AllowReveal {
		return result, apperrors.NewStatusError(http.StatusForbidden, "secret does not allow reveal")
	}
	unavailable := apperrors.NewStatusError(http.StatusConflict, "secret has no usable token")
	value, err := s.store.OpenSecretValue(ctx, secret)
	if err != nil {
		return result, unavailable
	}
	if renews(secret.Type) && needsRenewal(secret.Type, value, time.Now().UTC()) {
		// Reload the persisted snapshot even if renewal failed or lost a race.
		_, _ = s.ensureFresh(ctx, secret, value, "")
		secret, err = s.store.GetSecret(ctx, projectID, secretID)
		if err != nil {
			return result, apperrors.NotFound(err, "secret not found")
		}
		if !secret.AllowReveal {
			return result, apperrors.NewStatusError(http.StatusForbidden, "secret does not allow reveal")
		}
		value, err = s.store.OpenSecretValue(ctx, secret)
		if err != nil {
			return result, unavailable
		}
	}
	if value == nil || strings.TrimSpace(value.Token) == "" {
		return result, unavailable
	}
	var expiry *time.Time
	if stale, known := secret.StaleTime(); known {
		expiry = &stale
	}
	if renews(secret.Type) {
		expiry = tokenResolutionExpiry(expiry, value)
	}
	if expiry != nil {
		if !time.Now().Before(*expiry) {
			return result, unavailable
		}
		result.ExpiresAt = apigen.NewOptDateTime(*expiry)
	}
	result.Token = value.Token
	result.Revision = secret.Revision
	slog.WarnContext(ctx, "secret revealed", "actor", actor.Actor(), "projectId", projectID, "secretId", secretID, "revision", result.Revision)
	return result, nil
}
