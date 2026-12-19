package poolagent

import (
	"context"

	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pool-agent/proxyagent"
)

// DestinationFenceCommand is the agent's subcommand that loads the pool's
// destination rules (RunDestinationFence). The builder's unit runs it as an
// ExecStartPre and does not start when it fails: the rules match the unit's
// cgroup, which a restart makes anew.
const DestinationFenceCommand = "destination-fence"

// RunDestinationFence loads the destination rules of the pool its bootstrap
// describes. A pool that is not held to public addresses loads only the
// refusal of link-local and metadata addresses.
func RunDestinationFence(ctx context.Context) error {
	bootstrap, err := Load()
	if err != nil {
		return err
	}
	if err := bootstrap.Validate(); err != nil {
		return err
	}
	return proxyagent.FenceBuilderDestinations(ctx, layout.Container(), bootstrap.ProjectID, bootstrap.PoolID)
}
