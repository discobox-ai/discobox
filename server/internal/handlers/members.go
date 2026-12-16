package handlers

import (
	"context"
	"net/http"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	services "github.com/discobox-ai/discobox/server/internal/services"
)

func (h *Handler) ListProjectMembers(ctx context.Context, params serverapi.ListProjectMembersParams) (serverapi.ListProjectMembersRes, error) {
	members, err := h.services.Projects.ListProjectMembers(ctx, params.ProjectId)
	if err != nil {
		return apiError(err), nil
	}
	body, err := services.Convert[apimodel.ListProjectMembersBody](struct {
		Members any `json:"members"`
	}{Members: members})
	if err != nil {
		return nil, err
	}
	return &body, nil
}

func (h *Handler) SetProjectMember(ctx context.Context, req *serverapi.SetProjectMemberBody, params serverapi.SetProjectMemberParams) (serverapi.SetProjectMemberRes, error) {
	member, err := h.services.Projects.SetProjectMember(ctx, params.ProjectId, req.UserId, string(req.Role))
	if err != nil {
		return apiError(err), nil
	}
	body, err := services.Convert[apimodel.ProjectMember](member)
	if err != nil {
		return nil, err
	}
	return &body, nil
}

func (h *Handler) RemoveProjectMember(ctx context.Context, params serverapi.RemoveProjectMemberParams) (serverapi.RemoveProjectMemberRes, error) {
	if err := h.services.Projects.RemoveProjectMember(ctx, params.ProjectId, params.UserId); err != nil {
		return apiError(err), nil
	}
	return &serverapi.RemoveProjectMemberNoContent{}, nil
}

// GetWhoAmI answers who the request is, which is how a person learns the ID a
// project's admin adds them by.
func (h *Handler) GetWhoAmI(ctx context.Context) (serverapi.GetWhoAmIRes, error) {
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok {
		return apiError(apperrors.NewStatusError(http.StatusUnauthorized, "authentication is required")), nil
	}
	out := &serverapi.WhoAmI{UserId: principal.UserID}
	switch {
	case principal.Type == auth.PrincipalTypePerson:
		out.Kind = serverapi.WhoAmIKindPerson
	case principal.Asserted():
		out.Kind = serverapi.WhoAmIKindAsserted
	case principal.Type == auth.PrincipalTypeUser:
		out.Kind = serverapi.WhoAmIKindOperator
	default:
		return apiError(apperrors.NewStatusError(http.StatusForbidden, "this caller has no identity to report")), nil
	}
	if principal.Issuer != "" {
		out.Issuer = serverapi.NewOptString(principal.Issuer)
	}
	return out, nil
}
