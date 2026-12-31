package pools

import (
	"context"
	"slices"

	"github.com/discobox-ai/discobox/proxy/egress"
	"github.com/discobox-ai/discobox/server/internal/model"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// DestinationRule is which addresses pool may connect to for its sandboxes, and
// to export its own telemetry (ADR 26-12-14-049 §6, ADR 26-12-30-975 §5). On a
// provider whose pools run on the server's machine, a pool of a project where a
// person holds a role, and every pool on a provider copied from a default,
// reaches only public addresses and what the operator allows: without it a
// person would reach the server's network through the pool.
func DestinationRule(ctx context.Context, appStore *store.Store, providers *sandbox.ProviderManager, pool *model.Pool) (egress.Destinations, error) {
	if providers == nil {
		return egress.Destinations{}, nil
	}
	provider, err := appStore.GetSandboxProviderInstance(ctx, pool.ProjectID, pool.ProviderInstanceID)
	if err != nil {
		return egress.Destinations{}, err
	}
	if !providers.RunsOnServerHost(provider.Type) {
		return egress.Destinations{}, nil
	}
	if !provider.CopiedDefault {
		members, err := appStore.ListProjectMembers(ctx, pool.ProjectID)
		if err != nil {
			return egress.Destinations{}, err
		}
		if !slices.ContainsFunc(members, func(member model.ProjectMember) bool { return model.IsPersonID(member.UserID) }) {
			return egress.Destinations{}, nil
		}
	}
	return egress.Destinations{
		PublicOnly:    true,
		Allowed:       providers.EndpointPolicy().Allowed,
		CheckUpstream: pool.PersonSetProxy,
	}, nil
}
