package sandboxes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/proxy/egress"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/resources/pools"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// destinationsStateKey records the server_state row holding the private
// addresses the operator allowed when proxy policies were last marked.
const destinationsStateKey = "proxy_policy_allowed_addresses"

// RemarkDestinations marks every present discobox's proxy policy when the
// addresses the operator allows are not the ones it was last marked under: the
// setting is read only at start, and a policy carries it. A server that has no
// record, as after an upgrade, marks them too.
func (s *Service) RemarkDestinations(ctx context.Context) error {
	if s.sandboxProviders == nil {
		return nil
	}
	allowed, err := json.Marshal(slices.Sorted(slices.Values(s.sandboxProviders.EndpointPolicy().Allowed)))
	if err != nil {
		return err
	}
	return s.store.Transaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		state := &model.ServerState{Key: destinationsStateKey, Value: allowed}
		recorded, err := txStore.GetServerState(ctx, destinationsStateKey)
		switch {
		case errors.Is(err, store.ErrNotFound):
			var created bool
			// Another server starting beside this one wrote it, and marked.
			if created, err = txStore.CreateServerStateIfAbsent(ctx, state); err == nil && !created {
				return nil
			}
		case err != nil:
			return err
		case bytes.Equal(recorded.Value, allowed):
			return nil
		default:
			err = txStore.UpdateServerState(ctx, state)
		}
		if err != nil {
			return err
		}
		projects, err := txStore.ListProjects(ctx)
		if err != nil {
			return err
		}
		for _, project := range projects {
			if err := s.MarkProxyPolicyChangedTx(ctx, txStore, txDB, project.ID, "", ""); err != nil {
				return err
			}
		}
		return nil
	})
}

// destinationRule is which addresses the pool proxy of sb may connect to
// (pools.DestinationRule).
func destinationRule(ctx context.Context, appStore *store.Store, providers *ProviderManager, sb *model.Sandbox) (egress.Destinations, error) {
	if sb.PoolID == "" {
		return egress.Destinations{}, nil
	}
	pool, err := appStore.GetPool(ctx, sb.ProjectID, sb.PoolID)
	if errors.Is(err, store.ErrNotFound) {
		return egress.Destinations{}, nil
	}
	if err != nil {
		return egress.Destinations{}, err
	}
	return pools.DestinationRule(ctx, appStore, providers, pool)
}
