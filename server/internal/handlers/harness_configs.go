package handlers

import (
	"context"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	services "github.com/discobox-ai/discobox/server/internal/services"
)

// ResetHarnessConfig returns a harness config to its bundle's defaults
// (ADR 26-11-02-152 §3).
func (h *Handler) ResetHarnessConfig(ctx context.Context, params serverapi.ResetHarnessConfigParams) (serverapi.ResetHarnessConfigRes, error) {
	config, err := h.services.HarnessConfigs.ResetHarnessConfig(ctx, params.ProjectId, params.HarnessConfigId, params.IncludeOverrides.Or(false))
	if err != nil {
		return apiError(err), nil
	}
	body, err := services.Convert[apimodel.HarnessConfig](config)
	if err != nil {
		return nil, err
	}
	return &body, nil
}

// ListHarnessSignInStates says whether each harness config has the login its
// harness needs (ADR 26-12-22-640 §3).
func (h *Handler) ListHarnessSignInStates(ctx context.Context, params serverapi.ListHarnessSignInStatesParams) (serverapi.ListHarnessSignInStatesRes, error) {
	states, maySignIn, err := h.services.HarnessConfigs.ListHarnessSignInStates(ctx, params.ProjectId, services.HarnessSignInStatesQuery{
		Harness: params.Harness.Or(""), Variables: params.Variable,
	})
	if err != nil {
		return apiError(err), nil
	}
	body := &serverapi.ListHarnessSignInStatesBody{States: make([]serverapi.HarnessSignInState, 0, len(states))}
	for _, state := range states {
		out := serverapi.HarnessSignInState{
			HarnessConfigId: state.Config.ID,
			State:           serverapi.HarnessSignInStateStateNotNeeded,
			Unmet:           make([]serverapi.HarnessSignInNeed, 0, len(state.Unmet)),
			ClientSignIn:    state.ClientSignIn,
			MaySignIn:       maySignIn,
		}
		switch {
		case state.SignedOut():
			out.State = serverapi.HarnessSignInStateStateSignedOut
			out.Warning = serverapi.NewOptString(state.Warning())
		case state.Needed:
			out.State = serverapi.HarnessSignInStateStateSignedIn
		}
		for _, need := range state.Unmet {
			out.Unmet = append(out.Unmet, serverapi.HarnessSignInNeed{Variables: need})
		}
		body.States = append(body.States, out)
	}
	return body, nil
}

// SignInHarnessConfig stores a login a person made from a client for one of
// a harness config's providers (ADR 26-12-15-359 §2).
func (h *Handler) SignInHarnessConfig(ctx context.Context, req *serverapi.HarnessSignInBody, params serverapi.SignInHarnessConfigParams) (serverapi.SignInHarnessConfigRes, error) {
	config, err := h.services.HarnessConfigs.SignInHarnessConfig(ctx, params.ProjectId, params.HarnessConfigId, *req)
	if err != nil {
		return apiError(err), nil
	}
	body, err := services.Convert[apimodel.HarnessConfig](config)
	if err != nil {
		return nil, err
	}
	return &body, nil
}

// SignOutHarnessConfig removes a harness config's sign-in for a provider.
func (h *Handler) SignOutHarnessConfig(ctx context.Context, params serverapi.SignOutHarnessConfigParams) (serverapi.SignOutHarnessConfigRes, error) {
	config, err := h.services.HarnessConfigs.SignOutHarnessConfig(ctx, params.ProjectId, params.HarnessConfigId, params.Provider)
	if err != nil {
		return apiError(err), nil
	}
	body, err := services.Convert[apimodel.HarnessConfig](config)
	if err != nil {
		return nil, err
	}
	return &body, nil
}

func (h *Handler) RefreshHarnessConfigImage(ctx context.Context, params serverapi.RefreshHarnessConfigImageParams) (serverapi.RefreshHarnessConfigImageRes, error) {
	config, err := h.services.HarnessConfigs.RefreshHarnessConfigImage(ctx, params.ProjectId, params.HarnessConfigId)
	if err != nil {
		return apiError(err), nil
	}
	body, err := services.Convert[apimodel.HarnessConfig](config)
	if err != nil {
		return nil, err
	}
	return &body, nil
}

func (h *Handler) ListHarnessConfigs(ctx context.Context, params serverapi.ListHarnessConfigsParams) (serverapi.ListHarnessConfigsRes, error) {
	configs, err := h.services.HarnessConfigs.ListHarnessConfigs(ctx, params.ProjectId)
	if err != nil {
		return apiError(err), nil
	}
	for i := range configs {
		configs[i] = *services.HarnessConfigFor(ctx, &configs[i])
	}
	body, err := services.Convert[apimodel.ListHarnessConfigsBody](struct {
		HarnessConfigs any `json:"harnessConfigs"`
	}{HarnessConfigs: configs})
	if err != nil {
		return nil, err
	}
	return &body, nil
}

func (h *Handler) CreateHarnessConfig(ctx context.Context, req *apimodel.CreateHarnessConfigBody, params serverapi.CreateHarnessConfigParams) (serverapi.CreateHarnessConfigRes, error) {
	config, err := h.services.HarnessConfigs.CreateHarnessConfig(ctx, params.ProjectId, *req)
	if err != nil {
		return apiError(err), nil
	}
	body, err := services.Convert[apimodel.HarnessConfig](config)
	if err != nil {
		return nil, err
	}
	return &body, nil
}

func (h *Handler) GetHarnessConfig(ctx context.Context, params serverapi.GetHarnessConfigParams) (serverapi.GetHarnessConfigRes, error) {
	config, err := h.services.HarnessConfigs.GetHarnessConfig(ctx, params.ProjectId, params.HarnessConfigId)
	if err != nil {
		return apiError(err), nil
	}
	body, err := services.Convert[apimodel.HarnessConfig](services.HarnessConfigFor(ctx, config))
	if err != nil {
		return nil, err
	}
	return &body, nil
}

func (h *Handler) UpdateHarnessConfig(ctx context.Context, req *apimodel.UpdateHarnessConfigBody, params serverapi.UpdateHarnessConfigParams) (serverapi.UpdateHarnessConfigRes, error) {
	config, err := h.services.HarnessConfigs.UpdateHarnessConfig(ctx, params.ProjectId, params.HarnessConfigId, *req)
	if err != nil {
		return apiError(err), nil
	}
	body, err := services.Convert[apimodel.HarnessConfig](config)
	if err != nil {
		return nil, err
	}
	return &body, nil
}

func (h *Handler) SetDefaultHarnessConfig(ctx context.Context, params serverapi.SetDefaultHarnessConfigParams) (serverapi.SetDefaultHarnessConfigRes, error) {
	project, err := h.services.HarnessConfigs.SetDefaultHarnessConfig(ctx, params.ProjectId, params.HarnessConfigId)
	if err != nil {
		return apiError(err), nil
	}
	body, err := services.Convert[apimodel.Project](project)
	if err != nil {
		return nil, err
	}
	return &body, nil
}

func (h *Handler) UnsetDefaultHarnessConfig(ctx context.Context, params serverapi.UnsetDefaultHarnessConfigParams) (serverapi.UnsetDefaultHarnessConfigRes, error) {
	project, err := h.services.HarnessConfigs.UnsetDefaultHarnessConfig(ctx, params.ProjectId, params.HarnessConfigId)
	if err != nil {
		return apiError(err), nil
	}
	body, err := services.Convert[apimodel.Project](project)
	if err != nil {
		return nil, err
	}
	return &body, nil
}

func (h *Handler) DeleteHarnessConfig(ctx context.Context, params serverapi.DeleteHarnessConfigParams) (serverapi.DeleteHarnessConfigRes, error) {
	if err := h.services.HarnessConfigs.DeleteHarnessConfig(ctx, params.ProjectId, params.HarnessConfigId); err != nil {
		return apiError(err), nil
	}
	return &serverapi.DeleteHarnessConfigNoContent{}, nil
}
