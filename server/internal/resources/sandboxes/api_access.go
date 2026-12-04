package sandboxes

import (
	"context"
	"net/http"
	"strings"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/services"
)

func (s *Service) CreateAPIAccessRequest(ctx context.Context, projectID string, input services.CreateAPIAccessRequestBody) (*model.APIAccessRequest, error) {
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok || principal.Type != auth.PrincipalTypeSandbox || principal.ProjectID != projectID {
		return nil, apperrors.NewStatusError(http.StatusForbidden, "only a sandbox may request API access")
	}
	if strings.TrimSpace(input.Justification) == "" || len(input.Justification) > 8192 {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "a justification of at most 8192 bytes is required")
	}
	req := &model.APIAccessRequest{ProjectID: projectID, RequesterSandboxID: principal.SandboxID, Justification: input.Justification, Status: model.SecretRequestStatusPending}
	if err := s.store.CreateAPIAccessRequest(ctx, req); err != nil {
		return nil, err
	}
	return req, nil
}
func (s *Service) ListAPIAccessRequests(ctx context.Context, projectID, status string) ([]model.APIAccessRequest, error) {
	requester := ""
	if p, ok := auth.PrincipalFromContext(ctx); ok && p.Type == auth.PrincipalTypeSandbox {
		requester = p.SandboxID
	}
	return s.store.ListAPIAccessRequests(ctx, projectID, status, requester)
}
func (s *Service) GetAPIAccessRequest(ctx context.Context, projectID, requestID string) (*model.APIAccessRequest, error) {
	req, err := s.store.GetAPIAccessRequest(ctx, projectID, requestID)
	if err != nil {
		return nil, apperrors.NotFound(err, "API access request not found")
	}
	if p, ok := auth.PrincipalFromContext(ctx); ok && p.Type == auth.PrincipalTypeSandbox && req.RequesterSandboxID != p.SandboxID {
		return nil, apperrors.NewStatusError(http.StatusForbidden, "this API access request belongs to another sandbox")
	}
	return req, nil
}

// ApproveAPIAccessRequest answers a request yes. Only a person may.
func (s *Service) ApproveAPIAccessRequest(ctx context.Context, projectID, requestID string) (*model.APIAccessRequest, error) {
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok || principal.Type != auth.PrincipalTypeUser {
		return nil, apperrors.NewStatusError(http.StatusForbidden, "only a person may answer API access requests")
	}
	result, err := s.store.ApproveAPIAccessRequest(ctx, projectID, requestID, principal.UserID)
	return result, apperrors.NotFound(err, "API access request not found")
}

// DenyAPIAccessRequest answers a request no, with the person's message to the
// box that asked, if any (ADR 26-12-04-993). Only a person may.
func (s *Service) DenyAPIAccessRequest(ctx context.Context, projectID, requestID, message string) (*model.APIAccessRequest, error) {
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok || principal.Type != auth.PrincipalTypeUser {
		return nil, apperrors.NewStatusError(http.StatusForbidden, "only a person may answer API access requests")
	}
	message, err := services.DenialMessage(message)
	if err != nil {
		return nil, err
	}
	result, err := s.store.DenyAPIAccessRequest(ctx, projectID, requestID, principal.UserID, message)
	return result, apperrors.NotFound(err, "API access request not found")
}
