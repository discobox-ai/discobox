package handlers

import (
	"context"

	api "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/services"
)

func (h *Handler) ListOidcIssuers(ctx context.Context) (api.ListOidcIssuersRes, error) {
	rows, err := h.services.OIDC.ListOIDCIssuers(ctx)
	if err != nil {
		return apiError(err), nil
	}
	items, err := services.Convert[[]api.OIDCIssuer](rows)
	if err != nil {
		return nil, err
	}
	return &api.ListOIDCIssuersBody{Items: items}, nil
}

func (h *Handler) CreateOidcIssuer(ctx context.Context, input *api.CreateOIDCIssuerBody) (api.CreateOidcIssuerRes, error) {
	row, err := h.services.OIDC.CreateOIDCIssuer(ctx, *input)
	if err != nil {
		return apiError(err), nil
	}
	body, err := services.Convert[api.OIDCIssuer](row)
	if err != nil {
		return nil, err
	}
	return &body, nil
}

func (h *Handler) UpdateOidcIssuer(ctx context.Context, input *api.UpdateOIDCIssuerBody, params api.UpdateOidcIssuerParams) (api.UpdateOidcIssuerRes, error) {
	row, err := h.services.OIDC.UpdateOIDCIssuer(ctx, params.IssuerId, *input)
	if err != nil {
		return apiError(err), nil
	}
	body, err := services.Convert[api.OIDCIssuer](row)
	if err != nil {
		return nil, err
	}
	return &body, nil
}

func (h *Handler) DeleteOidcIssuer(ctx context.Context, params api.DeleteOidcIssuerParams) (api.DeleteOidcIssuerRes, error) {
	if err := h.services.OIDC.DeleteOIDCIssuer(ctx, params.IssuerId); err != nil {
		return apiError(err), nil
	}
	return &api.DeleteOidcIssuerNoContent{}, nil
}

func (h *Handler) ListOidcRules(ctx context.Context) (api.ListOidcRulesRes, error) {
	rows, err := h.services.OIDC.ListOIDCRules(ctx)
	if err != nil {
		return apiError(err), nil
	}
	items, err := services.Convert[[]api.OIDCRule](rows)
	if err != nil {
		return nil, err
	}
	return &api.ListOIDCRulesBody{Items: items}, nil
}

func (h *Handler) CreateOidcRule(ctx context.Context, input *api.CreateOIDCRuleBody) (api.CreateOidcRuleRes, error) {
	row, err := h.services.OIDC.CreateOIDCRule(ctx, *input)
	if err != nil {
		return apiError(err), nil
	}
	body, err := services.Convert[api.OIDCRule](row)
	if err != nil {
		return nil, err
	}
	return &body, nil
}

func (h *Handler) DeleteOidcRule(ctx context.Context, params api.DeleteOidcRuleParams) (api.DeleteOidcRuleRes, error) {
	if err := h.services.OIDC.DeleteOIDCRule(ctx, params.RuleId); err != nil {
		return apiError(err), nil
	}
	return &api.DeleteOidcRuleNoContent{}, nil
}
